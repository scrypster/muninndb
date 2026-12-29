package storage

import (
	"context"
	"testing"
	"time"
)

// TestDeleteEngramSerializesWithCompareAndSet asserts DeleteEngram takes the
// same per-engram stripe lock that CompareAndSet holds across its
// read-compare-write. Without it, a delete can commit in the middle of a
// concurrent CAS and the CAS's later write resurrects the metadata/lease the
// delete just removed. Holding the lock in the test stands in for an in-flight
// CAS: a correct DeleteEngram must block until it is released.
func TestDeleteEngramSerializesWithCompareAndSet(t *testing.T) {
	store, cleanup := newTestStoreHelper(t)
	defer cleanup()
	ctx := context.Background()
	ws := store.VaultPrefix("delete-caslock")
	id := writeLeaseTestEngram(t, store, ws)

	mu := store.casLocks.For(id[:])
	mu.Lock()

	done := make(chan error, 1)
	go func() {
		_, err := store.DeleteEngram(ctx, ws, id)
		done <- err
	}()

	select {
	case <-done:
		mu.Unlock()
		t.Fatal("DeleteEngram completed while the engram's CAS stripe lock was held; " +
			"it does not serialize with CompareAndSet and can resurrect deleted records")
	case <-time.After(100 * time.Millisecond):
		// Expected: DeleteEngram is blocked on the stripe lock.
	}

	mu.Unlock()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DeleteEngram: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DeleteEngram did not complete after releasing the stripe lock")
	}

	metas, err := store.GetMetadata(ctx, ws, []ULID{id})
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if len(metas) > 0 && metas[0] != nil {
		t.Fatalf("engram metadata still present after delete")
	}
	lease, err := store.GetLease(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetLease: %v", err)
	}
	if !lease.IsZero() {
		t.Fatalf("lease sidecar resurrected after delete: %+v", lease)
	}
}
