package fts

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// panicIndex is a stub *Index whose IndexEngram panics on the first N calls.
type panicIndex struct {
	panicCount atomic.Int64
	callCount  atomic.Int64
}

func (p *panicIndex) IndexEngram(ws [8]byte, id [16]byte, concept, createdBy, content string, tags []string) error {
	p.callCount.Add(1)
	if p.panicCount.Add(-1) >= 0 {
		panic("synthetic fts panic")
	}
	return nil
}

func TestWorkerContinuesAfterPanic(t *testing.T) {
	stub := &panicIndex{}
	stub.panicCount.Store(1)
	w := newWorkerWithIndex(stub, new(indexWrites))
	defer w.Stop()

	for i := range 200 {
		if !w.Prepare([8]byte{}, [16]byte{byte(i)}, Document{Concept: "test"}).Finish(true) {
			t.Fatalf("rejected job %d", i)
		}
		if i == 0 {
			if err := w.Flush(time.Second); err != nil {
				t.Fatal(err)
			}
		}
	}
	w.Stop()
	if calls := stub.callCount.Load(); calls != 200 {
		t.Errorf("attempted %d of 200 jobs", calls)
	}
}

// countingIndex records every engram it is asked to index.
type countingIndex struct{ indexed atomic.Int64 }

func (c *countingIndex) IndexEngram(ws [8]byte, id [16]byte, concept, createdBy, content string, tags []string) error {
	c.indexed.Add(1)
	return nil
}

func TestWorkerStopDrainsJobsSubmittedBeforeStart(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	for i := range 50 {
		stub := &countingIndex{}
		w := newWorkerWithIndex(stub, new(indexWrites))

		if !w.Prepare([8]byte{}, [16]byte{}, Document{Concept: "indexed-before-stop"}).Finish(true) {
			t.Fatalf("iteration %d: job was rejected", i)
		}
		// No sleep on purpose: Stop() must drain regardless of whether the
		// worker goroutines have run yet.
		w.Stop()

		if got := stub.indexed.Load(); got != 1 {
			t.Fatalf("iteration %d: Stop() did not drain the queue — indexed %d jobs, want 1", i, got)
		}
	}
}

// slowIndex blocks each IndexEngram call briefly so jobs are provably still in
// flight when Flush is called.
type slowIndex struct {
	indexed atomic.Int64
	delay   time.Duration
}

func (s *slowIndex) IndexEngram(ws [8]byte, id [16]byte, concept, createdBy, content string, tags []string) error {
	time.Sleep(s.delay)
	s.indexed.Add(1)
	return nil
}

// TestWorkerFlushWaitsForPendingJobs verifies Flush's contract: when it returns
// nil, every job accepted before the call has reached the indexer.
func TestWorkerFlushWaitsForPendingJobs(t *testing.T) {
	const jobs = 200
	stub := &slowIndex{delay: 50 * time.Microsecond}
	w := newWorkerWithIndex(stub, new(indexWrites))
	defer w.Stop()

	for i := range jobs {
		if !w.Prepare([8]byte{}, [16]byte{}, Document{Concept: fmt.Sprintf("job-%d", i)}).Finish(true) {
			t.Fatalf("job %d rejected", i)
		}
	}

	if err := w.Flush(10 * time.Second); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := stub.indexed.Load(); got != jobs {
		t.Errorf("Flush returned with work outstanding: indexed %d, want %d", got, jobs)
	}
}

// Flush must not block for the full timeout once the worker is stopped — Stop
// drains synchronously, so anything still pending will never be picked up.
func TestWorkerFlushReportsAfterStop(t *testing.T) {
	w := newWorkerWithIndex(&countingIndex{}, new(indexWrites))
	w.Stop()

	start := time.Now()
	err := w.Flush(5 * time.Second)
	elapsed := time.Since(start)

	// Nothing was queued, so a stopped-but-empty worker still flushes cleanly.
	if err != nil {
		t.Fatalf("Flush on a drained stopped worker should succeed, got %v", err)
	}
	if elapsed > time.Second {
		t.Errorf("Flush took %s on an empty stopped worker; should return immediately", elapsed)
	}
}

// Flush is a no-op when nothing was ever submitted.
func TestWorkerFlushNoJobs(t *testing.T) {
	w := newWorkerWithIndex(&countingIndex{}, new(indexWrites))
	defer w.Stop()
	if err := w.Flush(2 * time.Second); err != nil {
		t.Fatalf("Flush with no jobs: %v", err)
	}
}

type pausedIndex struct {
	release chan struct{}
}

func (s *pausedIndex) IndexEngram([8]byte, [16]byte, string, string, string, []string) error {
	<-s.release
	return errors.New("index failure")
}

func TestWorkerWaitsOnlyForMatchingWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		index := &pausedIndex{release: make(chan struct{})}
		w := newWorkerWithIndex(index, new(indexWrites))
		ws, id := [8]byte{1}, [16]byte{2}
		job := w.Prepare(ws, id, Document{})
		failed := w.Prepare(ws, id, Document{})
		other := w.Prepare([8]byte{3}, id, Document{})
		if failed.Finish(false) || other.Finish(false) {
			t.Fatal("indexed an aborted write")
		}
		if err := w.FlushVault(t.Context(), [8]byte{3}); err != nil {
			t.Fatal(err)
		}
		w.writes.waitForDocument(ws, [16]byte{4})
		w.writes.waitForDocument([8]byte{3}, id)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		flushed := make(chan error, 1)
		edited := make(chan struct{}, 1)
		stopped := make(chan struct{}, 1)
		go func() { canceled <- w.FlushVault(ctx, ws) }()
		go func() { flushed <- w.FlushVault(t.Context(), ws) }()
		go func() { w.writes.waitForDocument(ws, id); edited <- struct{}{} }()
		go func() { w.Stop(); stopped <- struct{}{} }()
		checkBlocked := func() {
			t.Helper()
			synctest.Wait()
			select {
			case <-stopped:
				t.Fatal("shutdown lost a prepared write")
			case <-edited:
				t.Fatal("edit passed an unfinished first index")
			case <-flushed:
				t.Fatal("vault drain passed an unfinished first index")
			default:
			}
		}
		checkBlocked()
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled vault drain: %v", err)
		}
		if !job.Finish(true) {
			t.Fatal("shutdown rejected an admitted write")
		}
		checkBlocked()
		if err := w.Flush(time.Second); err == nil {
			t.Fatal("expected timeout while indexing")
		}
		close(index.release)
		if err := <-flushed; err != nil {
			t.Fatal(err)
		}
		<-edited
		<-stopped
		if w.Prepare(ws, id, Document{}) != nil {
			t.Fatal("accepted work after shutdown")
		}
		if err := w.Flush(time.Second); err != nil {
			t.Fatal(err)
		}
	})
}
