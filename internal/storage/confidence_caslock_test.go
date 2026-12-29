package storage

import (
	"context"
	"testing"
	"time"
)

// TestUpdateConfidenceWithContradiction_SerializesWithCAS asserts
// UpdateConfidenceWithContradiction takes the same per-engram stripe lock that
// CompareAndSet and DeleteEngram hold across their read-modify-write. Without
// it, the function's GetEngram → batch.Commit RMW can interleave with a
// concurrent CAS or delete: a CAS that loses the race can have its state change
// clobbered when UpdateConfidenceWithContradiction writes the whole engram
// back, and the function can commit after a DeleteEngram — resurrecting a
// record the caller believes is gone. Holding the lock in the test stands in
// for an in-flight CAS: a correct UpdateConfidenceWithContradiction must block
// until it is released. Mirrors TestDeleteEngramSerializesWithCompareAndSet.
func TestUpdateConfidenceWithContradiction_SerializesWithCAS(t *testing.T) {
	store, cleanup := newTestStoreHelper(t)
	defer cleanup()
	ctx := context.Background()
	ws := store.VaultPrefix("conf-caslock")
	id := writeLeaseTestEngram(t, store, ws)

	mu := store.casLocks.For(id[:])
	mu.Lock()

	done := make(chan error, 1)
	go func() {
		// Delta-based API (#559): method now returns (prior, newConf, err).
		_, _, err := store.UpdateConfidenceWithContradiction(ctx, ws, id, 0.5, id, false)
		done <- err
	}()

	select {
	case <-done:
		mu.Unlock()
		t.Fatal("UpdateConfidenceWithContradiction completed while the engram's CAS stripe lock was held; " +
			"it does not serialize with CompareAndSet/DeleteEngram and can resurrect deleted records")
	case <-time.After(100 * time.Millisecond):
		// Expected: blocked on the stripe lock.
	}

	mu.Unlock()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("UpdateConfidenceWithContradiction: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("UpdateConfidenceWithContradiction did not complete after releasing the stripe lock")
	}
}
