package storage_test

import (
	"context"
	"sync"
	"testing"
)

func TestUpdateConfidenceWithContradiction_NoLostUpdateUnderConcurrentDeltas(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("conf-lostupdate")
	id := writeLeaseTestEngram(t, store, ws)

	if err := store.UpdateConfidence(ctx, ws, id, 0.0); err != nil {
		t.Fatalf("seed UpdateConfidence: %v", err)
	}

	const N = 50
	const delta = float32(0.01)
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			_, _, _ = store.UpdateConfidenceWithContradiction(ctx, ws, id, delta, id, false)
		}()
	}
	wg.Wait()

	got, err := store.GetConfidence(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetConfidence: %v", err)
	}
	const want = float32(0.5)
	if got < 0.45 || got > want+0.01 {
		t.Fatalf("lost-update: final confidence = %v, want ≈ %v (50 × +0.01); "+
			"< 0.45 means deltas were lost (pre-fix behaviour landed ≈ 0.02)", got, want)
	}
}

func TestUpdateConfidenceWithContradiction_NoResurrectionUnderConcurrentDelete(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("conf-resurrect")

	for i := 0; i < 200; i++ {
		id := writeLeaseTestEngram(t, store, ws)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = store.DeleteEngram(ctx, ws, id)
		}()
		go func() {
			defer wg.Done()
			_, _, _ = store.UpdateConfidenceWithContradiction(ctx, ws, id, 0.5, id, false)
		}()
		wg.Wait()

		eng, err := store.GetEngram(ctx, ws, id)
		if err == nil && eng != nil {
			t.Fatalf("iter %d: engram resurrected after DeleteEngram returned: %+v", i, eng)
		}
	}
}

func TestUpdateConfidence_NoResurrectionUnderConcurrentDelete(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("conf-abs-resurrect")

	for i := 0; i < 200; i++ {
		id := writeLeaseTestEngram(t, store, ws)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = store.DeleteEngram(ctx, ws, id)
		}()
		go func() {
			defer wg.Done()
			_ = store.UpdateConfidence(ctx, ws, id, 0.5)
		}()
		wg.Wait()

		eng, err := store.GetEngram(ctx, ws, id)
		if err == nil && eng != nil {
			t.Fatalf("iter %d: engram resurrected after DeleteEngram returned via absolute UpdateConfidence: %+v", i, eng)
		}
	}
}
