package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage/keys"
)

// ---------------------------------------------------------------------------
// associationsForOne tests
// ---------------------------------------------------------------------------

// TestAssociationsForOne_CacheMiss verifies that associationsForOne reads from
// Pebble (cache miss path) and returns the written edge.
func TestAssociationsForOne_CacheMiss(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-for-one-miss")

	idA := NewULID()
	idB := NewULID()
	seedEndpoints(t, store, ws, idA, idB)

	// Write an engram and an association A → B.
	_, err := store.WriteEngram(ctx, ws, &Engram{Concept: "A", Content: "a"})
	if err != nil {
		t.Fatalf("WriteEngram A: %v", err)
	}
	if err := store.WriteAssociation(ctx, ws, idA, idB, &Association{
		TargetID: idB,
		Weight:   0.75,
		RelType:  RelSupports,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Use a fresh store so the assoc cache is cold.
	fresh := newFreshStore(t, store.db)

	assocs, err := fresh.associationsForOne(ws, idA, 50)
	if err != nil {
		t.Fatalf("associationsForOne: %v", err)
	}
	if len(assocs) != 1 {
		t.Fatalf("expected 1 association, got %d", len(assocs))
	}
	got := assocs[0]
	if got.TargetID != idB {
		t.Errorf("TargetID: got %v, want %v", got.TargetID, idB)
	}
	if got.Weight < 0.74 || got.Weight > 0.76 {
		t.Errorf("Weight: got %v, want ~0.75", got.Weight)
	}
}

// TestAssociationsForOne_NoEdges verifies that associationsForOne returns an
// empty (non-nil) slice for an engram with no outbound edges.
func TestAssociationsForOne_NoEdges(t *testing.T) {
	store := newTestStore(t)

	ws := store.VaultPrefix("assoc-for-one-empty")
	idA := NewULID()

	assocs, err := store.associationsForOne(ws, idA, 50)
	if err != nil {
		t.Fatalf("associationsForOne: %v", err)
	}
	if len(assocs) != 0 {
		t.Errorf("expected 0 associations, got %d", len(assocs))
	}
}

// ---------------------------------------------------------------------------
// UpdateAssocWeightBatch tests
// ---------------------------------------------------------------------------

// TestUpdateAssocWeightBatch_SingleUpdate verifies that a batch update of a
// single edge is reflected via GetAssociations.
func TestUpdateAssocWeightBatch_SingleUpdate(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("batch-update-single")

	idA := NewULID()
	idB := NewULID()
	seedEndpoints(t, store, ws, idA, idB)

	// Write initial edge with weight 0.5.
	if err := store.WriteAssociation(ctx, ws, idA, idB, &Association{
		TargetID: idB,
		Weight:   0.5,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Batch-update the edge weight to 0.8.
	updates := []AssocWeightUpdate{
		{WS: ws, Src: idA, Dst: idB, Weight: 0.8},
	}
	if err := store.UpdateAssocWeightBatch(ctx, updates); err != nil {
		t.Fatalf("UpdateAssocWeightBatch: %v", err)
	}

	// Verify via GetAssocWeight (O(1) index path).
	w, err := store.GetAssocWeight(ctx, ws, idA, idB)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if w < 0.79 || w > 0.81 {
		t.Errorf("GetAssocWeight after batch update: got %v, want ~0.8", w)
	}

	// Verify via GetAssociations on a fresh (cold-cache) store.
	fresh := newFreshStore(t, store.db)
	results, err := fresh.GetAssociations(ctx, ws, []ULID{idA}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}
	got := results[idA]
	if len(got) != 1 {
		t.Fatalf("expected 1 association after update, got %d", len(got))
	}
	if got[0].Weight < 0.79 || got[0].Weight > 0.81 {
		t.Errorf("GetAssociations weight after batch update: got %v, want ~0.8", got[0].Weight)
	}
}

// TestUpdateAssocWeightBatch_EmptyInput verifies that an empty batch is a no-op
// and returns no error.
func TestUpdateAssocWeightBatch_EmptyInput(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	if err := store.UpdateAssocWeightBatch(ctx, []AssocWeightUpdate{}); err != nil {
		t.Fatalf("UpdateAssocWeightBatch with empty input: %v", err)
	}
}

// ---------------------------------------------------------------------------
// GetContradictions tests
// ---------------------------------------------------------------------------

// TestGetContradictions_Empty verifies that a fresh vault returns an empty slice.
func TestGetContradictions_Empty(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("contra-empty")

	pairs, err := store.GetContradictions(ctx, ws)
	if err != nil {
		t.Fatalf("GetContradictions: %v", err)
	}
	if len(pairs) != 0 {
		t.Errorf("expected 0 contradiction pairs, got %d", len(pairs))
	}
}

// TestGetContradictions_WithPairs verifies that after flagging contradictions via
// FlagContradiction, GetContradictions returns the deduplicated pairs.
func TestGetContradictions_WithPairs(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("contra-pairs")

	idA := NewULID()
	idB := NewULID()
	idC := NewULID()

	// Flag two distinct contradiction pairs.
	if _, err := store.FlagContradiction(ctx, ws, idA, idB); err != nil {
		t.Fatalf("FlagContradiction(A,B): %v", err)
	}
	if _, err := store.FlagContradiction(ctx, ws, idA, idC); err != nil {
		t.Fatalf("FlagContradiction(A,C): %v", err)
	}
	// Flag the same pair again in reverse order — should NOT produce a duplicate.
	if _, err := store.FlagContradiction(ctx, ws, idB, idA); err != nil {
		t.Fatalf("FlagContradiction(B,A): %v", err)
	}

	pairs, err := store.GetContradictions(ctx, ws)
	if err != nil {
		t.Fatalf("GetContradictions: %v", err)
	}
	// Expect exactly 2 unique pairs: (A,B) and (A,C).
	if len(pairs) != 2 {
		t.Fatalf("expected 2 contradiction pairs, got %d: %v", len(pairs), pairs)
	}

	type pairKey [32]byte
	seen := make(map[pairKey]bool)
	for _, p := range pairs {
		// Each pair must have canonical order (smaller first).
		if CompareULIDs(p[0], p[1]) > 0 {
			t.Errorf("pair not in canonical order: %v > %v", p[0], p[1])
		}
		var k pairKey
		copy(k[:16], p[0][:])
		copy(k[16:], p[1][:])
		if seen[k] {
			t.Errorf("duplicate pair returned: %v", p)
		}
		seen[k] = true
	}

	// Both idA–idB and idA–idC must be present.
	canonPair := func(a, b ULID) pairKey {
		if CompareULIDs(a, b) > 0 {
			a, b = b, a
		}
		var k pairKey
		copy(k[:16], a[:])
		copy(k[16:], b[:])
		return k
	}
	if !seen[canonPair(idA, idB)] {
		t.Error("pair (A,B) not found in GetContradictions result")
	}
	if !seen[canonPair(idA, idC)] {
		t.Error("pair (A,C) not found in GetContradictions result")
	}
}

// TestResolveContradiction verifies that ResolveContradiction removes both
// directions of the contradiction marker and GetContradictions no longer returns the pair.
func TestResolveContradiction(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-resolve")

	idA := NewULID()
	idB := NewULID()
	idC := NewULID()

	// Flag two pairs.
	if _, err := store.FlagContradiction(ctx, ws, idA, idB); err != nil {
		t.Fatalf("FlagContradiction(A,B): %v", err)
	}
	if _, err := store.FlagContradiction(ctx, ws, idA, idC); err != nil {
		t.Fatalf("FlagContradiction(A,C): %v", err)
	}

	// Resolve the (A,B) pair.
	if err := store.ResolveContradiction(ctx, ws, idA, idB); err != nil {
		t.Fatalf("ResolveContradiction(A,B): %v", err)
	}

	pairs, err := store.GetContradictions(ctx, ws)
	if err != nil {
		t.Fatalf("GetContradictions: %v", err)
	}
	// Only (A,C) should remain.
	if len(pairs) != 1 {
		t.Fatalf("expected 1 pair after resolve, got %d: %v", len(pairs), pairs)
	}
}

// TestResolveContradiction_BothDirections verifies that ResolveContradiction works
// regardless of which direction (a,b) or (b,a) the caller passes.
func TestResolveContradiction_BothDirections(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-resolve-dir")

	idA := NewULID()
	idB := NewULID()

	if _, err := store.FlagContradiction(ctx, ws, idA, idB); err != nil {
		t.Fatalf("FlagContradiction: %v", err)
	}

	// Resolve using (b,a) order — must still remove both directions.
	if err := store.ResolveContradiction(ctx, ws, idB, idA); err != nil {
		t.Fatalf("ResolveContradiction(B,A): %v", err)
	}

	pairs, err := store.GetContradictions(ctx, ws)
	if err != nil {
		t.Fatalf("GetContradictions: %v", err)
	}
	if len(pairs) != 0 {
		t.Fatalf("expected 0 pairs after resolve, got %d: %v", len(pairs), pairs)
	}
}

func TestGetChildrenByParent_IsPartOf(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("children-test")

	parent := NewULID()
	child1 := NewULID()
	child2 := NewULID()
	other := NewULID()
	seedEndpoints(t, store, ws, parent, child1, child2, other)

	// child1 → parent (is_part_of)
	if err := store.WriteAssociation(ctx, ws, child1, parent, &Association{
		TargetID: parent, Weight: 0.9, RelType: RelIsPartOf,
	}); err != nil {
		t.Fatal(err)
	}
	// child2 → parent (is_part_of)
	if err := store.WriteAssociation(ctx, ws, child2, parent, &Association{
		TargetID: parent, Weight: 0.9, RelType: RelIsPartOf,
	}); err != nil {
		t.Fatal(err)
	}
	// other → parent (RelSupports — must be excluded)
	if err := store.WriteAssociation(ctx, ws, other, parent, &Association{
		TargetID: parent, Weight: 0.9, RelType: RelSupports,
	}); err != nil {
		t.Fatal(err)
	}

	children, err := store.GetChildrenByParent(ctx, ws, parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 {
		t.Fatalf("expected 2 children (is_part_of only), got %d", len(children))
	}
	got := map[ULID]bool{children[0]: true, children[1]: true}
	if !got[child1] || !got[child2] {
		t.Errorf("missing expected children")
	}
	if got[other] {
		t.Error("GetChildrenByParent must not return non-is_part_of edges")
	}
}

func TestEncodeArchiveValue_RoundTrip(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	relType := RelSupports
	confidence := float32(0.85)
	createdAt := now.Add(-24 * time.Hour)
	lastActivated := int32(now.Unix())
	peakWeight := float32(0.92)
	coActivationCount := uint32(42)
	restoredAt := int32(now.Unix())

	val := encodeArchiveValue(relType, confidence, createdAt, lastActivated, peakWeight, coActivationCount, restoredAt)
	if len(val) != 30 {
		t.Fatalf("expected 30 bytes, got %d", len(val))
	}

	gotRelType, gotConf, gotCreated, gotLastAct, gotPeak, gotCoAct, gotRestored := decodeAssocValue(val[:])
	if gotRelType != relType {
		t.Errorf("relType: got %v, want %v", gotRelType, relType)
	}
	if gotConf < 0.84 || gotConf > 0.86 {
		t.Errorf("confidence: got %v, want ~0.85", gotConf)
	}
	if gotCreated.Unix() != createdAt.Unix() {
		t.Errorf("createdAt: got %v, want %v", gotCreated, createdAt)
	}
	if gotLastAct != lastActivated {
		t.Errorf("lastActivated: got %v, want %v", gotLastAct, lastActivated)
	}
	if gotPeak < 0.91 || gotPeak > 0.93 {
		t.Errorf("peakWeight: got %v, want ~0.92", gotPeak)
	}
	if gotCoAct != coActivationCount {
		t.Errorf("coActivationCount: got %v, want %v", gotCoAct, coActivationCount)
	}
	if gotRestored != restoredAt {
		t.Errorf("restoredAt: got %v, want %v", gotRestored, restoredAt)
	}
}

func TestDecodeAssocValue_26Bytes_RestoredAtZero(t *testing.T) {
	val := encodeAssocValue(RelSupports, 0.9, time.Now(), 100, 0.8, 5)
	_, _, _, _, _, _, restoredAt := decodeAssocValue(val[:])
	if restoredAt != 0 {
		t.Errorf("restoredAt from 26-byte value: got %v, want 0", restoredAt)
	}
}

// newTestStore creates a PebbleStore backed by a temp dir.
// store.Close() drains background goroutines, closes the DB, and removes the dir.
//
// Do NOT use openTestPebble here: PebbleStore.Close() already calls
// db.Close() internally. A second db.Close() from openTestPebble's cleanup
// would cause pebble to panic with "pebble: closed".
func newTestStore(t *testing.T) *PebbleStore {
	t.Helper()
	return openTestStore(t)
}

// TestWriteAssociationGetAssociationsRoundtrip verifies that WriteAssociation persists
// the edge and GetAssociations retrieves it with the correct fields.
func TestWriteAssociationGetAssociationsRoundtrip(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-roundtrip")

	src := NewULID()
	dst := NewULID()
	seedEndpoints(t, store, ws, src, dst)

	now := time.Now().Truncate(time.Millisecond)
	assoc := &Association{
		TargetID:      dst,
		RelType:       RelSupports,
		Weight:        0.65,
		Confidence:    0.9,
		CreatedAt:     now,
		LastActivated: int32(now.Unix()),
	}

	if err := store.WriteAssociation(ctx, ws, src, dst, assoc); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	results, err := store.GetAssociations(ctx, ws, []ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}

	got, ok := results[src]
	if !ok {
		t.Fatal("no associations returned for src")
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got))
	}

	a := got[0]
	if a.TargetID != dst {
		t.Errorf("TargetID: got %v, want %v", a.TargetID, dst)
	}
	if a.RelType != RelSupports {
		t.Errorf("RelType: got %v, want %v", a.RelType, RelSupports)
	}
	if a.Weight < 0.64 || a.Weight > 0.66 {
		t.Errorf("Weight: got %v, want ~0.65", a.Weight)
	}
	if a.Confidence < 0.89 || a.Confidence > 0.91 {
		t.Errorf("Confidence: got %v, want ~0.9", a.Confidence)
	}
}

// TestUpdateAssocWeightPersistsCorrectly verifies that after UpdateAssocWeight the new
// weight is reflected in GetAssociations (not just the index key).
func TestUpdateAssocWeightPersistsCorrectly(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-update")

	src := NewULID()
	dst := NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write initial association.
	if err := store.WriteAssociation(ctx, ws, src, dst, &Association{
		TargetID: dst,
		Weight:   0.2,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Verify initial weight via GetAssociations.
	results, err := store.GetAssociations(ctx, ws, []ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (initial): %v", err)
	}
	if got := results[src]; len(got) != 1 || got[0].Weight < 0.19 || got[0].Weight > 0.21 {
		t.Fatalf("initial weight unexpected: %+v", results[src])
	}

	// Update weight.
	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.85, 0); err != nil {
		t.Fatalf("UpdateAssocWeight: %v", err)
	}

	// Verify updated weight via GetAssocWeight (O(1) index path).
	w, err := store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if w < 0.84 || w > 0.86 {
		t.Errorf("GetAssocWeight after update: got %v, want ~0.85", w)
	}

	// Force a cache miss by creating a fresh store backed by the same DB.
	store2 := newFreshStore(t, store.db)
	results2, err := store2.GetAssociations(ctx, ws, []ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (fresh store): %v", err)
	}
	got2 := results2[src]
	if len(got2) != 1 {
		t.Fatalf("expected 1 assoc after update in fresh store, got %d", len(got2))
	}
	if got2[0].Weight < 0.84 || got2[0].Weight > 0.86 {
		t.Errorf("persisted weight wrong: got %v, want ~0.85", got2[0].Weight)
	}
}

// TestDecayAssocWeightsReducesBelowThreshold verifies that DecayAssocWeights
// clamps associations to PeakWeight*0.05 floor (rather than deleting) when weight
// falls below minWeight. The dynamic floor preserves earned associations.
func TestDecayAssocWeightsReducesBelowThreshold(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("decay-roundtrip")

	// Write three associations with different weights.
	// PeakWeight is seeded from Weight at write time.
	pairs := [][2]ULID{
		{NewULID(), NewULID()}, // weight 0.8 — stays after 50% decay (0.4 > 0.3), no floor needed
		{NewULID(), NewULID()}, // weight 0.5 — decays to 0.25 < 0.3, floor = 0.5*0.05 = 0.025
		{NewULID(), NewULID()}, // weight 0.1 — decays to 0.05 < 0.3, floor = 0.1*0.05 = 0.005
	}
	weights := []float32{0.8, 0.5, 0.1}

	for _, p := range pairs {
		seedEndpoints(t, store, ws, p[0], p[1])
	}

	lastAct := int32(time.Now().Add(-24 * time.Hour).Unix())
	for i, p := range pairs {
		if err := store.WriteAssociation(ctx, ws, p[0], p[1], &Association{
			TargetID:      p[1],
			Weight:        weights[i],
			LastActivated: lastAct,
		}); err != nil {
			t.Fatalf("WriteAssociation[%d]: %v", i, err)
		}
	}

	// One half-life of elapsed time (dt = H = 1 day) = exactly 50% decay, the
	// same reduction the old per-pass factor 0.5 produced.
	// Dynamic floor: edges below minWeight are clamped, NOT deleted — removed=0.
	removed, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.3, 0.0)
	if err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}
	if removed != 0 {
		t.Errorf("expected 0 removed (edges clamped to floor), got %d", removed)
	}

	// pairs[0] should survive with weight ~0.4 (above minWeight, no clamping).
	w0, err := store.GetAssocWeight(ctx, ws, pairs[0][0], pairs[0][1])
	if err != nil {
		t.Fatalf("GetAssocWeight[0]: %v", err)
	}
	if w0 < 0.35 || w0 > 0.45 {
		t.Errorf("surviving weight: got %v, want ~0.4", w0)
	}

	// pairs[1] should be clamped to floor: 0.5 * 0.05 = 0.025.
	w1, err := store.GetAssocWeight(ctx, ws, pairs[1][0], pairs[1][1])
	if err != nil {
		t.Fatalf("GetAssocWeight[1]: %v", err)
	}
	wantFloor1 := float32(0.5 * 0.05)
	if w1 < wantFloor1-0.001 || w1 > wantFloor1+0.001 {
		t.Errorf("clamped weight for pairs[1]: got %v, want ~%.4f (floor)", w1, wantFloor1)
	}

	// pairs[2] should be clamped to floor: 0.1 * 0.05 = 0.005.
	w2, err := store.GetAssocWeight(ctx, ws, pairs[2][0], pairs[2][1])
	if err != nil {
		t.Fatalf("GetAssocWeight[2]: %v", err)
	}
	wantFloor2 := float32(0.1 * 0.05)
	if w2 < wantFloor2-0.001 || w2 > wantFloor2+0.001 {
		t.Errorf("clamped weight for pairs[2]: got %v, want ~%.4f (floor)", w2, wantFloor2)
	}
}

// TestGetAssociationsMultipleSourceIDs verifies batch retrieval works correctly
// for multiple source IDs in a single call.
func TestGetAssociationsMultipleSourceIDs(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-batch")

	srcA := NewULID()
	srcB := NewULID()
	dst1 := NewULID()
	dst2 := NewULID()
	dst3 := NewULID()
	seedEndpoints(t, store, ws, srcA, srcB, dst1, dst2, dst3)

	_ = store.WriteAssociation(ctx, ws, srcA, dst1, &Association{TargetID: dst1, Weight: 0.7})
	_ = store.WriteAssociation(ctx, ws, srcA, dst2, &Association{TargetID: dst2, Weight: 0.5})
	_ = store.WriteAssociation(ctx, ws, srcB, dst3, &Association{TargetID: dst3, Weight: 0.9})

	results, err := store.GetAssociations(ctx, ws, []ULID{srcA, srcB}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}

	if len(results[srcA]) != 2 {
		t.Errorf("srcA: expected 2 associations, got %d", len(results[srcA]))
	}
	if len(results[srcB]) != 1 {
		t.Errorf("srcB: expected 1 association, got %d", len(results[srcB]))
	}
	if results[srcB][0].TargetID != dst3 {
		t.Errorf("srcB target: got %v, want %v", results[srcB][0].TargetID, dst3)
	}
}

// TestGetAssociations_ReturnsCopy verifies that GetAssociations returns an
// independent copy of associations. Modifying the returned slice does not
// affect subsequent GetAssociations calls (mutation doesn't corrupt cache).
func TestGetAssociations_ReturnsCopy(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-copy")

	src := NewULID()
	dst1 := NewULID()
	dst2 := NewULID()
	seedEndpoints(t, store, ws, src, dst1, dst2)

	// Write two associations from src.
	_ = store.WriteAssociation(ctx, ws, src, dst1, &Association{TargetID: dst1, Weight: 0.7})
	_ = store.WriteAssociation(ctx, ws, src, dst2, &Association{TargetID: dst2, Weight: 0.5})

	// First call: get associations.
	results1, err := store.GetAssociations(ctx, ws, []ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (first): %v", err)
	}
	assocs1 := results1[src]
	if len(assocs1) != 2 {
		t.Fatalf("expected 2 associations, got %d", len(assocs1))
	}

	// Mutate the returned slice: append a fake association.
	fakeAssoc := Association{
		TargetID: NewULID(),
		Weight:   0.99,
	}
	assocs1 = append(assocs1, fakeAssoc)

	// Second call: verify the original data is unchanged (the cache was not corrupted).
	results2, err := store.GetAssociations(ctx, ws, []ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (second): %v", err)
	}
	assocs2 := results2[src]
	if len(assocs2) != 2 {
		t.Errorf("after mutation, expected 2 associations in fresh call, got %d", len(assocs2))
	}

	// Verify the data is correct (not the fake association).
	seen := make(map[ULID]bool)
	for _, a := range assocs2 {
		if a.TargetID == fakeAssoc.TargetID {
			t.Error("fake association appeared in fresh call; cache was corrupted by mutation")
		}
		seen[a.TargetID] = true
	}
	if !seen[dst1] || !seen[dst2] {
		t.Error("original associations missing in fresh call")
	}
}

// TestRestoredAt_ClearedAfterReestablishment verifies that restoredAt is cleared
// when an edge accumulates 3+ co-activations post-restore.
func TestRestoredAt_ClearedAfterReestablishment(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("restored-clear")

	src := NewULID()
	dst := NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write a restored edge (simulate via archive value written to live keys).
	now := int32(time.Now().Unix())
	restoreWeight := float32(0.25)
	val := encodeArchiveValue(RelSupports, 0.9, time.Now().Add(-72*time.Hour), now, 1.0, 5, now)
	fwdKey := keys.AssocFwdKey(ws, [16]byte(src), restoreWeight, [16]byte(dst))
	store.db.Set(fwdKey, val[:], nil)
	revKey := keys.AssocRevKey(ws, [16]byte(dst), restoreWeight, [16]byte(src))
	store.db.Set(revKey, val[:], nil)
	var wiBuf [4]byte
	binary.BigEndian.PutUint32(wiBuf[:], math.Float32bits(restoreWeight))
	store.db.Set(keys.AssocWeightIndexKey(ws, [16]byte(src), [16]byte(dst)), wiBuf[:], nil)

	// Update weight 3 times (3 co-activations post-restore).
	for i := 0; i < 3; i++ {
		if err := store.UpdateAssocWeight(ctx, ws, src, dst, restoreWeight+float32(i)*0.01, 1); err != nil {
			t.Fatalf("UpdateAssocWeight[%d]: %v", i, err)
		}
	}

	// Read back and verify restoredAt is cleared.
	edge, found, err := store.getAssocValueFull(ws, src, dst)
	if err != nil || !found {
		t.Fatalf("getAssocValueFull: found=%t, err=%v", found, err)
	}
	if edge.RestoredAt != 0 {
		t.Errorf("restoredAt should be cleared after 3 co-activations, got %v", edge.RestoredAt)
	}
}

// TestDecayAssocWeights_ArchivesStrongEdge verifies that an edge whose
// consolidation score exceeds archiveThreshold is moved to the 0x25 archive
// namespace instead of being clamped to the dynamic floor.
func TestDecayAssocWeights_ArchivesStrongEdge(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("decay-archive")

	src := NewULID()
	dst := NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write edge: weight=0.8, will get peakWeight=0.8, coActivationCount=1 seeded.
	// consolidation score = peakWeight(0.8) * coActivationCount(1) / max(daysSince,1)
	// Set lastActivated to 2 days ago so daysSince=2: score = 0.8*1/2 = 0.4 > 0.05 => archive.
	if err := store.WriteAssociation(ctx, ws, src, dst, &Association{
		TargetID:      dst,
		Weight:        0.8,
		RelType:       RelSupports,
		LastActivated: int32(time.Now().Add(-48 * time.Hour).Unix()),
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// H=1 day, dt=2 days → ceiling = 0.8*0.25 = 0.2 < minWeight 0.3, so the
	// edge hits the floor branch; archiveThreshold=0.05.
	_, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.3, 0.05)
	if err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}

	// Edge should be gone from live weight index.
	w, _ := store.GetAssocWeight(ctx, ws, src, dst)
	if w > 0 {
		t.Errorf("live weight should be 0 after archive, got %v", w)
	}

	// Edge should exist in archive (0x25).
	archiveKey := keys.ArchiveAssocKey(ws, [16]byte(src), [16]byte(dst))
	val, closer, err := store.db.Get(archiveKey)
	if err != nil {
		t.Fatalf("archived edge not found in 0x25 namespace: %v", err)
	}
	defer closer.Close()
	if len(val) != 30 {
		t.Fatalf("archive value should be 30 bytes, got %d", len(val))
	}
}

func TestSupersedersOf_UsesTheRecallSnapshot(t *testing.T) {
	store := newTestStore(t)
	ws := store.VaultPrefix("supersession")
	head, old := NewULID(), NewULID()
	mustWriteAssoc(t, store, ws, head, old, 1, RelReferences)
	ctx, snapshot := store.NewSnapshotContext(t.Context())
	defer snapshot.Close()

	mustWriteAssoc(t, store, ws, head, old, 0.8, RelSupersedes)
	if got, err := store.SupersedersOf(ctx, ws, old); err != nil || len(got) != 0 {
		t.Errorf("pinned recall saw a later declaration %v, err %v", got, err)
	}
	if got, err := store.SupersedersOf(t.Context(), ws, old); err != nil || len(got) != 1 || got[0] != head {
		t.Errorf("expected live successor %s, got %v, err %v", head, got, err)
	}
	for _, id := range []ULID{old, head} {
		if ok, err := store.InSupersessionChain(ctx, ws, id); err != nil || ok {
			t.Errorf("pinned recall saw a later declaration for %s, err %v", id, err)
		}
		if ok, err := store.InSupersessionChain(t.Context(), ws, id); err != nil || !ok {
			t.Errorf("missing live declaration for %s, err %v", id, err)
		}
	}
}

func TestGetReverseAssociations(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("reverse-assoc-test")

	idA := NewULID()
	idB := NewULID()
	seedEndpoints(t, store, ws, idA, idB)

	assoc := &Association{
		TargetID:   idB,
		Weight:     0.9,
		RelType:    RelSupersedes,
		Confidence: 1.0,
		CreatedAt:  time.Now(),
	}
	if err := store.WriteAssociation(ctx, ws, idA, idB, assoc); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// GetReverseAssociations on B — should return A with RelSupersedes.
	results, err := store.GetReverseAssociations(ctx, ws, idB, 10)
	if err != nil {
		t.Fatalf("GetReverseAssociations: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 reverse association, got %d", len(results))
	}
	if results[0].TargetID != idA {
		t.Errorf("TargetID = %v, want idA", results[0].TargetID)
	}
	if results[0].RelType != RelSupersedes {
		t.Errorf("RelType = %v, want RelSupersedes", results[0].RelType)
	}

	// GetReverseAssociations on A — should return nothing (A is the source).
	resultsA, err := store.GetReverseAssociations(ctx, ws, idA, 10)
	if err != nil {
		t.Fatalf("GetReverseAssociations on A: %v", err)
	}
	if len(resultsA) != 0 {
		t.Errorf("expected 0 reverse associations on A (it's the source), got %d", len(resultsA))
	}
}

func TestAssocWeightRelocationPreservesZeroWeightLinks(t *testing.T) {
	for _, mode := range []string{"single", "batch", "repeated-pair"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := newTestStore(t)
			ws := store.VaultPrefix("weights")
			src, dst := NewULID(), NewULID()
			seedEdge(t, store, ws, src, dst, 0)
			changes := []AssocWeightUpdate{
				{WS: ws, Src: src, Dst: dst, Weight: .9, CountDelta: 2},
				{WS: ws, Src: src, Dst: dst, Weight: 0, CountDelta: 3},
				{WS: ws, Src: src, Dst: dst, Weight: .5, CountDelta: 4},
			}
			switch mode {
			case "single":
				for _, change := range changes {
					if err := store.UpdateAssocWeight(ctx, ws, src, dst, change.Weight, change.CountDelta); err != nil {
						t.Fatal(err)
					}
				}
			case "batch":
				for i := range changes {
					if err := store.UpdateAssocWeightBatch(ctx, changes[i:i+1]); err != nil {
						t.Fatal(err)
					}
				}
			case "repeated-pair":
				if err := store.UpdateAssocWeightBatch(ctx, changes); err != nil {
					t.Fatal(err)
				}
			}
			forward, err := store.GetAssociations(ctx, ws, []ULID{src}, 0)
			if err != nil {
				t.Fatal(err)
			}
			reverse, err := store.GetReverseAssociations(ctx, ws, dst, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(forward[src]) != 1 || len(reverse) != 1 {
				t.Fatalf("got %d forward and %d reverse links, want one each", len(forward[src]), len(reverse))
			}
			for _, edge := range []Association{forward[src][0], reverse[0]} {
				if edge.Weight != .5 || edge.RelType != RelSupersedes || edge.Confidence != .9 || edge.PeakWeight != .9 || edge.CoActivationCount != 10 || edge.CreatedAt.IsZero() {
					t.Errorf("lost metadata moving a link through weight zero: %+v", edge)
				}
			}
		})
	}
}

func TestAssocWeightBatchContinuesFromLastAcceptedChange(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	ws := store.VaultPrefix("weights")
	src, dst := NewULID(), NewULID()
	seedEdge(t, store, ws, src, dst, .8)
	if err := store.WriteAssociation(ctx, ws, src, dst, &Association{TargetID: dst, RelType: RelSupports, Weight: .3}); err != nil {
		t.Fatal(err)
	}
	err := store.UpdateAssocWeightBatch(ctx, []AssocWeightUpdate{
		{WS: ws, Src: src, Dst: dst, Weight: .7, CountDelta: 2},
		{WS: ws, Src: src, Dst: dst, Weight: .8, CountDelta: 30},
		{WS: ws, Src: src, Dst: dst, Weight: .5, CountDelta: 4},
	})
	var skipped *AssocBatchSkipError
	if !errors.As(err, &skipped) || skipped.Applied != 2 || !slices.Equal(skipped.CollisionSkips(), []int{1}) {
		t.Fatalf("want two applied changes and a collision at index 1, got %v", err)
	}
	edges, err := store.GetAssociations(ctx, ws, []ULID{src}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := edges[src]
	if len(got) != 2 || got[0].RelType != RelSupersedes || got[0].Weight != .8 || got[1].RelType != RelSupports || got[1].Weight != .5 || got[1].PeakWeight != .7 || got[1].CoActivationCount != 7 {
		t.Fatalf("want original supersedes link and one moved supports link with seven activations: %+v", got)
	}
}

func TestInferAssociationOnlyOneWriterCreatesPair(t *testing.T) {
	store := newTestStore(t)
	ws := store.VaultPrefix("inference")
	src, dst := NewULID(), NewULID()
	seedEndpoints(t, store, ws, src, dst)
	ctx := t.Context()
	var proposals [32]bool
	var writers sync.WaitGroup
	start := make(chan struct{})
	for i := range proposals {
		writers.Go(func() {
			<-start
			var err error
			proposals[i], err = store.InferAssociation(ctx, ws, src, dst, float32(i+1)/float32(len(proposals)), false)
			if err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	writers.Wait()

	accepted := 0
	for _, added := range proposals {
		if added {
			accepted++
		}
	}
	if edges := countLiveEdges(t, store, ws, src, dst); accepted != 1 || edges != 1 {
		t.Fatalf("accepted %d proposals and stored %d edges, want one of each", accepted, edges)
	}
}
