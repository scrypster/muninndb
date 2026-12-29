package storage_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestBatchCommit_OppositeOrderMutationsDoNotDeadlock(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("trail-order")
	var a, b storage.ULID
	a = writeRMWFixture(t, ps, ws, "upper switchback marker")
	b = writeRMWFixture(t, ps, ws, "lower switchback marker")
	const rounds = 300
	run := func(first, second storage.ULID, errs chan<- error) {
		for i := 0; i < rounds; i++ {
			batch := ps.NewBatch()
			st := []storage.LifecycleState{storage.StateActive, storage.StatePaused}[i%2]
			if err := batch.UpdateEngramState(ctx, ws, first, st); err != nil {
				errs <- err
				return
			}
			if err := batch.UpdateEngramState(ctx, ws, second, st); err != nil {
				errs <- err
				return
			}
			if err := batch.Commit(); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); run(a, b, errs) }()
	go func() { defer wg.Done(); run(b, a, errs) }()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("two batches mutating the same two engrams in opposite order deadlocked")
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}
