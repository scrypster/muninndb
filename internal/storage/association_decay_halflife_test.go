package storage

import (
	"context"
	"math"
	"testing"
	"time"
)

// seedDecayEdge writes a single edge with a known weight/peak and an explicit
// lastActivated stamp, and returns the pair. Synthetic IDs and vault names only.
func seedDecayEdge(t *testing.T, store *PebbleStore, ws [8]byte, weight float32, lastActivated time.Time) (ULID, ULID) {
	t.Helper()
	src, dst := NewULID(), NewULID()
	seedEndpoints(t, store, ws, src, dst)
	var la int32
	if !lastActivated.IsZero() {
		la = int32(lastActivated.Unix())
	}
	if err := store.WriteAssociation(context.Background(), ws, src, dst, &Association{
		TargetID:      dst,
		Weight:        weight,
		RelType:       RelSupports,
		Confidence:    1.0,
		LastActivated: la,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}
	return src, dst
}

// TestDecayAssoc_FlooredEdge_NoRewriteChurn pins the write-churn half of the
// same refute finding: an edge sitting AT its dynamic floor re-entered the
// chunk on every pass — 5 keys rewritten and one batch replicated every ~65 s,
// forever, per floored edge (the refuter measured 1429/2000 edges churning
// every pass on a simulated post-#762 vault). After the first clamp to the
// floor, subsequent passes must produce ZERO decay batches.
func TestDecayAssoc_FlooredEdge_NoRewriteChurn(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	ws := store.VaultPrefix("decay-floor-churn")
	t0 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	src, dst := seedDecayEdge(t, store, ws, 0.8, t0) // dynamic floor = 0.04

	var batches int
	store.repLogAppend = func(op uint8, key, value []byte) error {
		batches++
		return nil
	}

	// Pass 1, 300 days stale: legitimately clamps to the floor — one batch.
	store.decayNow = func() time.Time { return t0.Add(300 * 24 * time.Hour) }
	if _, err := store.DecayAssocWeights(ctx, ws, 30*24*time.Hour, 0.05, 0.0); err != nil {
		t.Fatalf("DecayAssocWeights pass 1: %v", err)
	}
	if batches != 1 {
		t.Fatalf("floor clamp should commit exactly one batch: got %d", batches)
	}
	w, err := store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if math.Abs(float64(w)-0.04) > 1e-6 {
		t.Fatalf("pass 1 should clamp to the dynamic floor: got %v, want 0.04", w)
	}

	// Passes 2..21 at the real ~65 s cadence: the edge is already at its
	// floor, the ceiling stays below it, and nothing may be rewritten.
	batches = 0
	for i := 1; i <= 20; i++ {
		at := t0.Add(300*24*time.Hour + time.Duration(i)*65*time.Second)
		store.decayNow = func() time.Time { return at }
		if _, err := store.DecayAssocWeights(ctx, ws, 30*24*time.Hour, 0.05, 0.0); err != nil {
			t.Fatalf("DecayAssocWeights pass %d: %v", i+1, err)
		}
	}
	if batches != 0 {
		t.Errorf("floored edge rewritten in %d of 20 passes — 5 keys + a replicated batch per pass, forever, want 0", batches)
	}
	w, err = store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight after churn passes: %v", err)
	}
	if math.Abs(float64(w)-0.04) > 1e-6 {
		t.Errorf("floored edge moved during no-op passes: got %v, want 0.04", w)
	}
}
