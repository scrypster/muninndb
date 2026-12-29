package storage_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

// TestAssocMetadata_LastActivated_PreservedOnUpdate verifies that calling
// UpdateAssocWeight to change only the weight does NOT destroy the
// LastActivated field that was set on the original WriteAssociation.
//
// Currently FAILS because UpdateAssocWeight calls
// encodeAssocValue(0, 1.0, time.Time{}, 0), zeroing LastActivated.
func TestAssocMetadata_LastActivated_PreservedOnUpdate(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-meta-lastact")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	lastAct := int32(time.Now().Add(-2 * time.Hour).Unix())

	// Write association with a specific LastActivated value.
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID:      dst,
		Weight:        0.5,
		RelType:       storage.RelSupports,
		Confidence:    0.8,
		LastActivated: lastAct,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Update only the weight — all other metadata should be preserved.
	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.7, 0); err != nil {
		t.Fatalf("UpdateAssocWeight: %v", err)
	}

	// Read back on a fresh (cold-cache) store.
	fresh := bridgeStore(t, db, policy.NewSystemClock())
	results, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}

	got, ok := results[src]
	if !ok || len(got) != 1 {
		t.Fatalf("expected 1 association for src, got %d", len(got))
	}

	a := got[0]

	// The weight should have been updated.
	if a.Weight < 0.69 || a.Weight > 0.71 {
		t.Errorf("Weight: got %v, want ~0.7", a.Weight)
	}

	// LastActivated must NOT have been zeroed by UpdateAssocWeight.
	// This is the core assertion that exposes the bug.
	if a.LastActivated == 0 {
		t.Errorf("LastActivated was zeroed by UpdateAssocWeight: got 0, want %d — metadata destruction bug", lastAct)
	}
}

// TestAssocMetadata_PreservedThroughDecay verifies that DecayAssocWeights
// preserves RelType, Confidence, and LastActivated on edges that survive decay.
//
// Currently FAILS because DecayAssocWeights calls
// encodeAssocValue(0, 1.0, time.Time{}, 0) when re-writing surviving edges,
// destroying all metadata fields.
func TestAssocMetadata_PreservedThroughDecay(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-meta-decay")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	lastAct := int32(time.Now().Add(-30 * time.Minute).Unix())

	// Write association with rich metadata. dt=30min at H=197.3min → ceiling
	// = 0.8*0.9 = 0.72 > minWeight 0.05 → survives. (H chosen so one 30-minute
	// interval costs exactly the 0.9 factor this test was written around.)
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID:      dst,
		Weight:        0.8,
		RelType:       storage.RelType(5), // RelRelatesTo
		Confidence:    0.75,
		LastActivated: lastAct,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	halfLife := time.Duration(float64(30*time.Minute) * math.Ln2 / math.Log(1/0.9))
	removed, err := store.DecayAssocWeights(ctx, ws, halfLife, 0.05, 0.0)
	if err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}
	if removed != 0 {
		t.Fatalf("expected 0 removed, got %d (edge should survive)", removed)
	}

	// Read back on a fresh (cold-cache) store.
	fresh := bridgeStore(t, db, policy.NewSystemClock())
	results, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}

	got, ok := results[src]
	if !ok || len(got) != 1 {
		t.Fatalf("expected 1 surviving association, got %d", len(got))
	}

	a := got[0]

	// Weight should be decayed to ~0.72.
	if a.Weight < 0.70 || a.Weight > 0.74 {
		t.Errorf("Weight after decay: got %v, want ~0.72", a.Weight)
	}

	// RelType must be preserved through decay rewrite.
	if a.RelType != storage.RelType(5) {
		t.Errorf("RelType destroyed by DecayAssocWeights: got %v, want 5 — metadata destruction bug", a.RelType)
	}

	// Confidence must be preserved through decay rewrite.
	if a.Confidence < 0.74 || a.Confidence > 0.76 {
		t.Errorf("Confidence destroyed by DecayAssocWeights: got %v, want ~0.75 — metadata destruction bug", a.Confidence)
	}

	// LastActivated must be preserved through decay rewrite.
	if a.LastActivated == 0 {
		t.Errorf("LastActivated zeroed by DecayAssocWeights: got 0, want %d — metadata destruction bug", lastAct)
	}
}

// TestAssocPeakWeight_TrackedAcrossUpdates verifies PeakWeight records
// the historical maximum and is never reduced by subsequent lower updates.
func TestAssocPeakWeight_TrackedAcrossUpdates(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("peak-tracking")
	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write at 0.4
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst, Weight: 0.4,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Boost to 0.8 — peak becomes 0.8
	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.8, 0); err != nil {
		t.Fatalf("UpdateAssocWeight to 0.8: %v", err)
	}

	// Drop to 0.3 — peak should remain 0.8
	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.3, 0); err != nil {
		t.Fatalf("UpdateAssocWeight to 0.3: %v", err)
	}

	// Open fresh store (bypass cache) to read from Pebble directly
	fresh := bridgeStore(t, db, policy.NewSystemClock())
	assocs, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}
	got := assocs[src]
	if len(got) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got))
	}
	if got[0].PeakWeight != 0.8 {
		t.Errorf("PeakWeight: want 0.8, got %.4f (must not decrease)", got[0].PeakWeight)
	}
	if got[0].Weight != 0.3 {
		t.Errorf("Weight: want 0.3, got %.4f", got[0].Weight)
	}
}

// TestAssocPeakWeight_InitialWriteSetsPeak verifies WriteAssociation seeds PeakWeight = Weight.
func TestAssocPeakWeight_InitialWriteSetsPeak(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("peak-initial")
	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst, Weight: 0.7,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	fresh := bridgeStore(t, db, policy.NewSystemClock())
	assocs, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}
	if len(assocs[src]) != 1 {
		t.Fatalf("expected 1 association, got %d", len(assocs[src]))
	}
	if assocs[src][0].PeakWeight != 0.7 {
		t.Errorf("PeakWeight on initial write: want 0.7, got %.4f", assocs[src][0].PeakWeight)
	}
}

// TestAssocDecay_DynamicFloor verifies associations with earned PeakWeight are
// clamped to PeakWeight*0.05 floor rather than deleted when below minWeight.
func TestAssocDecay_DynamicFloor(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("dynamic-floor")
	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write at 0.8 — PeakWeight is seeded to 0.8 by WriteAssociation.
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst, Weight: 0.8,
		LastActivated: int32(time.Now().Add(-30 * 24 * time.Hour).Unix()),
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Decay aggressively — H=1 day against 30 days elapsed drives the ceiling
	// to ~0, well below minWeight=0.05. Five passes, because the result must be
	// identical however many times it is evaluated (COG-27).
	for i := 0; i < 5; i++ {
		if _, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.05, 0.0); err != nil {
			t.Fatalf("DecayAssocWeights pass %d: %v", i, err)
		}
	}

	fresh := bridgeStore(t, db, policy.NewSystemClock())
	assocs, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}
	got := assocs[src]
	if len(got) != 1 {
		t.Fatalf("edge should survive via dynamic floor (PeakWeight=0.8 → floor=0.04), got %d edges", len(got))
	}
	// Floor = 0.8 * 0.05 = 0.04
	wantFloor := float32(0.8 * 0.05)
	tolerance := float32(0.001)
	if got[0].Weight < wantFloor-tolerance || got[0].Weight > wantFloor+tolerance {
		t.Errorf("weight should be clamped to floor ~%.4f, got %.4f", wantFloor, got[0].Weight)
	}
	if got[0].PeakWeight < 0.8-tolerance {
		t.Errorf("PeakWeight should remain ~0.8, got %.4f", got[0].PeakWeight)
	}
}

// TestAssocDecay_LowPeakEdgeClampsToVeryLowFloor verifies that an edge that never earned
// a meaningful peak is clamped to its (very low) floor and
// is NOT returned by GetAssociations (below practical threshold).
// Note: After Task 5, all associations bootstrap peakWeight from oldW, so
// the "no peak" scenario is only possible for legacy zero-weight entries.
func TestAssocDecay_LowPeakEdgeClampsToVeryLowFloor(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("low-floor")
	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write at just above minWeight — peak bootstraps to this value.
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst, Weight: 0.06, // PeakWeight seeds to 0.06
		LastActivated: int32(time.Now().Add(-24 * time.Hour).Unix()),
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// dt = H = 1 day → ceiling 0.03, below minWeight — floor = 0.06 * 0.05 = 0.003
	if _, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.05, 0.0); err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}

	fresh := bridgeStore(t, db, policy.NewSystemClock())
	assocs, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}
	if len(assocs[src]) != 1 {
		t.Fatalf("expected edge to survive at floor (PeakWeight=0.06 → floor=0.003), got %d edges", len(assocs[src]))
	}
	got := assocs[src][0]
	if got.PeakWeight < 0.06-0.001 {
		t.Errorf("PeakWeight should be ~0.06, got %.4f", got.PeakWeight)
	}
	if got.Weight > 0.01 {
		t.Errorf("clamped weight should be very low (<0.01), got %.4f", got.Weight)
	}
}

// TestAssocPeakWeight_BatchUpdatePreservesPeak verifies UpdateAssocWeightBatch
// correctly tracks PeakWeight across batch weight updates.
func TestAssocPeakWeight_BatchUpdatePreservesPeak(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("peak-batch")
	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write initial association at 0.4
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst, Weight: 0.4,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Batch-update to 0.9 — peak becomes 0.9
	updates := []storage.AssocWeightUpdate{{WS: ws, Src: src, Dst: dst, Weight: 0.9}}
	if err := store.UpdateAssocWeightBatch(ctx, updates); err != nil {
		t.Fatalf("UpdateAssocWeightBatch to 0.9: %v", err)
	}

	// Batch-update back to 0.2 — peak should remain 0.9
	updates[0].Weight = 0.2
	if err := store.UpdateAssocWeightBatch(ctx, updates); err != nil {
		t.Fatalf("UpdateAssocWeightBatch to 0.2: %v", err)
	}

	// Read via fresh store to bypass cache
	fresh := bridgeStore(t, db, policy.NewSystemClock())
	assocs, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}
	got := assocs[src]
	if len(got) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got))
	}
	if got[0].PeakWeight != 0.9 {
		t.Errorf("PeakWeight after batch update: want 0.9, got %.4f", got[0].PeakWeight)
	}
	if got[0].Weight != 0.2 {
		t.Errorf("Weight after batch update: want 0.2, got %.4f", got[0].Weight)
	}
}

// TestAssocDecay_RecencySkip verifies that an edge activated very recently is
// NOT decayed, even with an aggressive half-life.
//
// Since #762 this is no longer a special-cased grace window but a consequence
// of the mechanism: elapsed time since lastActivated is ~0, so the ceiling
// equals peakWeight and the min() is a no-op. The user-visible property is
// identical; there is one less undocumented cliff behind it.
func TestAssocDecay_RecencySkip(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-recency-skip")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// LastActivated = right now — should be skipped by recency-aware decay.
	recentlyActivated := int32(time.Now().Unix())

	const initialWeight = float32(0.8)

	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID:      dst,
		Weight:        initialWeight,
		RelType:       storage.RelSupports,
		Confidence:    1.0,
		LastActivated: recentlyActivated,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Aggressive half-life (1 day) with minWeight 0.05. Elapsed time is ~0, so
	// the ceiling is peakWeight and the weight must remain at 0.8 unchanged.
	removed, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.05, 0.0)
	if err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}

	// Edge must not have been removed.
	if removed != 0 {
		t.Fatalf("recently-activated edge was removed by decay: removed=%d, want 0", removed)
	}

	// Read back the weight — it must be unchanged at ~0.8.
	w, err := store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}

	if w < 0.75 || w > 0.85 {
		t.Errorf("recently-activated edge weight was decayed: got %v, want ~%.1f", w, initialWeight)
	}
}
