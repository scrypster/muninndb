package work_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/work"
)

func TestCausalDescendantsAndDeferredReporting(t *testing.T) {
	tr := work.NewTracker()

	t1 := tr.Admit()
	t2 := tr.Admit()
	if t2 <= t1 {
		t.Fatalf("tickets must be strictly monotonic: %d <= %d", t2, t1)
	}

	child1, err := tr.SpawnChild(t1)
	if err != nil {
		t.Fatalf("SpawnChild(t1): %v", err)
	}
	grandChild1, err := tr.SpawnChild(child1)
	if err != nil {
		t.Fatalf("SpawnChild(child1): %v", err)
	}
	deferredChild, err := tr.SpawnChild(t1)
	if err != nil {
		t.Fatalf("SpawnChild deferred: %v", err)
	}

	if err := tr.Complete(t1); err != nil {
		t.Fatalf("Complete(t1): %v", err)
	}
	if _, err := tr.SpawnChild(t1); !errors.Is(err, work.ErrParentNotActive) {
		t.Fatalf("expected ErrParentNotActive after parent completion, got %v", err)
	}

	if err := tr.DeferWithDetail(deferredChild, work.DeferPausedProvider, "402 billing paused"); err != nil {
		t.Fatalf("Defer: %v", err)
	}

	waitDone := make(chan work.DrainReport, 1)
	waitErr := make(chan error, 1)
	var childFinished atomic.Bool

	go func() {
		rep, err := tr.WaitIdle(context.Background(), t1)
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- rep
	}()

	if err := tr.Complete(child1); err != nil {
		t.Fatalf("Complete(child1): %v", err)
	}

	blockCtx, blockCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, blockErr := tr.WaitIdle(blockCtx, t1)
	blockCancel()
	if !errors.Is(blockErr, context.DeadlineExceeded) {
		t.Fatalf("WaitIdle(t1) returned early while grandChild1 remained active: err=%v", blockErr)
	}
	select {
	case rep := <-waitDone:
		t.Fatalf("background WaitIdle(t1) returned before grandChild1 completed: %+v", rep)
	default:
	}

	childFinished.Store(true)
	if err := tr.Complete(grandChild1); err != nil {
		t.Fatalf("Complete(grandChild1): %v", err)
	}

	select {
	case err := <-waitErr:
		t.Fatalf("WaitIdle(t1) error: %v", err)
	case rep := <-waitDone:
		if !childFinished.Load() {
			t.Fatalf("WaitIdle(t1) returned before causal descendant completed")
		}
		if rep.TargetTicket != t1 {
			t.Fatalf("TargetTicket = %d, want %d", rep.TargetTicket, t1)
		}
		if len(rep.Deferred) != 1 || rep.Deferred[0].Ticket != deferredChild || rep.Deferred[0].Reason != work.DeferPausedProvider {
			t.Fatalf("unexpected deferred report: %+v", rep.Deferred)
		}
	}

	if err := tr.Resume(deferredChild); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	resumedDone := make(chan struct{})
	go func() {
		if _, err := tr.WaitIdle(context.Background(), t1); err != nil {
			t.Errorf("WaitIdle after resume: %v", err)
		}
		close(resumedDone)
	}()
	resumeBlockCtx, resumeBlockCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, resumeBlockErr := tr.WaitIdle(resumeBlockCtx, t1)
	resumeBlockCancel()
	if !errors.Is(resumeBlockErr, context.DeadlineExceeded) {
		t.Fatalf("WaitIdle(t1) returned early while resumed deferredChild remained active: err=%v", resumeBlockErr)
	}
	if err := tr.Complete(deferredChild); err != nil {
		t.Fatalf("Complete(deferredChild): %v", err)
	}
	<-resumedDone

	if err := tr.Complete(t2); err != nil {
		t.Fatalf("Complete(t2): %v", err)
	}
	rep2, err := tr.WaitIdle(context.Background(), t2)
	if err != nil {
		t.Fatalf("WaitIdle(t2): %v", err)
	}
	if len(rep2.Deferred) != 0 {
		t.Fatalf("expected zero remaining deferred items, got %+v", rep2.Deferred)
	}
}

func TestWaitIdleContextCancellation(t *testing.T) {
	tr := work.NewTracker()
	tk := tr.Admit()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tr.WaitIdle(ctx, tk); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	_ = tr.Complete(tk)
}

func TestWaitIdleConcurrentRaceDeterminism(t *testing.T) {
	tr := work.NewTracker()
	const roots = 200
	var completed atomic.Int64
	var lastGrandDone atomic.Bool
	var wg sync.WaitGroup

	holdLast := make(chan struct{})
	lastReady := make(chan struct{})

	tickets := make([]work.Ticket, roots)
	for i := 0; i < roots; i++ {
		root := tr.Admit()
		tickets[i] = root
		child, err := tr.SpawnChild(root)
		if err != nil {
			t.Fatalf("SpawnChild: %v", err)
		}
		grand, err := tr.SpawnChild(child)
		if err != nil {
			t.Fatalf("SpawnChild grand: %v", err)
		}
		wg.Add(3)
		go func(tk work.Ticket) {
			defer wg.Done()
			completed.Add(1)
			_ = tr.Complete(tk)
		}(root)
		go func(tk work.Ticket) {
			defer wg.Done()
			completed.Add(1)
			_ = tr.Complete(tk)
		}(child)
		go func(tk work.Ticket, idx int) {
			defer wg.Done()
			if idx%20 == 0 {
				_ = tr.Defer(tk, work.DeferFutureTimer)
				return
			}
			if idx == roots-1 {
				close(lastReady)
				<-holdLast
				lastGrandDone.Store(true)
			}
			completed.Add(1)
			_ = tr.Complete(tk)
		}(grand, i)
	}

	<-lastReady
	last := tickets[roots-1]

	blockCtx, blockCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, blockErr := tr.WaitIdle(blockCtx, last)
	blockCancel()
	if !errors.Is(blockErr, context.DeadlineExceeded) {
		t.Fatalf("WaitIdle(last) returned before final runnable grandchild completed: err=%v", blockErr)
	}

	close(holdLast)
	rep, err := tr.WaitIdle(context.Background(), last)
	if err != nil {
		t.Fatalf("WaitIdle(last): %v", err)
	}
	if !lastGrandDone.Load() {
		t.Fatalf("WaitIdle(last) returned before last runnable grandchild finished")
	}
	wg.Wait()

	wantDeferred := roots / 20
	if len(rep.Deferred) != wantDeferred {
		t.Fatalf("deferred count = %d, want %d", len(rep.Deferred), wantDeferred)
	}
	wantCompleted := int64(roots*3 - wantDeferred)
	if completed.Load() != wantCompleted {
		t.Fatalf("completed = %d, want %d", completed.Load(), wantCompleted)
	}
}
