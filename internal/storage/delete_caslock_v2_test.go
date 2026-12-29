package storage_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestDeleteEngramNoResurrectionUnderConcurrentCAS(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("delete-cas-race")

	for i := 0; i < 200; i++ {
		id := writeLeaseTestEngram(t, store, ws)
		lease := storage.Lease{Owner: "hostA:sess", Heartbeat: time.Now().UnixNano(), TTLSeconds: 120}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = store.DeleteEngram(ctx, ws, id)
		}()
		go func() {
			defer wg.Done()
			_, _ = store.CompareAndSet(ctx, ws, id, storage.CASCondition{}, storage.CASMutation{Lease: &lease})
		}()
		wg.Wait()

		metas, err := store.GetMetadata(ctx, ws, []storage.ULID{id})
		if err != nil {
			t.Fatalf("iter %d GetMetadata: %v", i, err)
		}
		metaGone := len(metas) == 0 || metas[0] == nil
		gotLease, err := store.GetLease(ctx, ws, id)
		if err != nil {
			t.Fatalf("iter %d GetLease: %v", i, err)
		}
		if metaGone && !gotLease.IsZero() {
			t.Fatalf("iter %d: lease sidecar resurrected after delete removed metadata: %+v", i, gotLease)
		}
	}
}
