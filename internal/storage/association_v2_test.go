package storage_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestUpdateAssocWeightBatch_SingleUpdate(t *testing.T) {
	dir := t.TempDir()
	store := v2bridge.New(v2test.Open(t, v2.Options{Path: dir}), policy.NewSystemClock())

	ctx := context.Background()
	ws := store.VaultPrefix("batch-update-single")

	idA := storage.NewULID()
	idB := storage.NewULID()
	seedEndpoints(t, store, ws, idA, idB)

	if err := store.WriteAssociation(ctx, ws, idA, idB, &storage.Association{
		TargetID: idB,
		Weight:   0.5,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	updates := []storage.AssocWeightUpdate{
		{WS: ws, Src: idA, Dst: idB, Weight: 0.8},
	}
	if err := store.UpdateAssocWeightBatch(ctx, updates); err != nil {
		t.Fatalf("UpdateAssocWeightBatch: %v", err)
	}

	w, err := store.GetAssocWeight(ctx, ws, idA, idB)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if w < 0.79 || w > 0.81 {
		t.Errorf("GetAssocWeight after batch update: got %v, want ~0.8", w)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	fresh := v2bridge.New(v2test.Open(t, v2.Options{Path: dir}), policy.NewSystemClock())
	defer fresh.Close()
	results, err := fresh.GetAssociations(ctx, ws, []storage.ULID{idA}, 10)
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

func TestUpdateAssocWeightBatch_EmptyInput(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	if err := store.UpdateAssocWeightBatch(ctx, []storage.AssocWeightUpdate{}); err != nil {
		t.Fatalf("UpdateAssocWeightBatch with empty input: %v", err)
	}
}

func TestGetContradictions_Empty(t *testing.T) {
	store := newV2Store(t)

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

func TestGetContradictions_WithPairs(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	ws := store.VaultPrefix("contra-pairs")

	idA := storage.NewULID()
	idB := storage.NewULID()
	idC := storage.NewULID()

	if _, err := store.FlagContradiction(ctx, ws, idA, idB); err != nil {
		t.Fatalf("FlagContradiction(A,B): %v", err)
	}
	if _, err := store.FlagContradiction(ctx, ws, idA, idC); err != nil {
		t.Fatalf("FlagContradiction(A,C): %v", err)
	}
	if _, err := store.FlagContradiction(ctx, ws, idB, idA); err != nil {
		t.Fatalf("FlagContradiction(B,A): %v", err)
	}

	pairs, err := store.GetContradictions(ctx, ws)
	if err != nil {
		t.Fatalf("GetContradictions: %v", err)
	}
	if len(pairs) != 2 {
		t.Fatalf("expected 2 contradiction pairs, got %d: %v", len(pairs), pairs)
	}

	type pairKey [32]byte
	seen := make(map[pairKey]bool)
	for _, p := range pairs {
		if storage.CompareULIDs(p[0], p[1]) > 0 {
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

	canonPair := func(a, b storage.ULID) pairKey {
		if storage.CompareULIDs(a, b) > 0 {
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

func TestResolveContradiction(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-resolve")

	idA := storage.NewULID()
	idB := storage.NewULID()
	idC := storage.NewULID()

	if _, err := store.FlagContradiction(ctx, ws, idA, idB); err != nil {
		t.Fatalf("FlagContradiction(A,B): %v", err)
	}
	if _, err := store.FlagContradiction(ctx, ws, idA, idC); err != nil {
		t.Fatalf("FlagContradiction(A,C): %v", err)
	}

	if err := store.ResolveContradiction(ctx, ws, idA, idB); err != nil {
		t.Fatalf("ResolveContradiction(A,B): %v", err)
	}

	pairs, err := store.GetContradictions(ctx, ws)
	if err != nil {
		t.Fatalf("GetContradictions: %v", err)
	}
	if len(pairs) != 1 {
		t.Fatalf("expected 1 pair after resolve, got %d: %v", len(pairs), pairs)
	}
}

func TestResolveContradiction_BothDirections(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-resolve-dir")

	idA := storage.NewULID()
	idB := storage.NewULID()

	if _, err := store.FlagContradiction(ctx, ws, idA, idB); err != nil {
		t.Fatalf("FlagContradiction: %v", err)
	}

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
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("children-test")

	parent := storage.NewULID()
	child1 := storage.NewULID()
	child2 := storage.NewULID()
	other := storage.NewULID()
	seedEndpoints(t, store, ws, parent, child1, child2, other)

	if err := store.WriteAssociation(ctx, ws, child1, parent, &storage.Association{
		TargetID: parent, Weight: 0.9, RelType: storage.RelIsPartOf,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteAssociation(ctx, ws, child2, parent, &storage.Association{
		TargetID: parent, Weight: 0.9, RelType: storage.RelIsPartOf,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteAssociation(ctx, ws, other, parent, &storage.Association{
		TargetID: parent, Weight: 0.9, RelType: storage.RelSupports,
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
	got := map[storage.ULID]bool{children[0]: true, children[1]: true}
	if !got[child1] || !got[child2] {
		t.Errorf("missing expected children")
	}
	if got[other] {
		t.Error("GetChildrenByParent must not return non-is_part_of edges")
	}
}

func TestWriteAssociationGetAssociationsRoundtrip(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-roundtrip")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	now := time.Now().Truncate(time.Millisecond)
	assoc := &storage.Association{
		TargetID:      dst,
		RelType:       storage.RelSupports,
		Weight:        0.65,
		Confidence:    0.9,
		CreatedAt:     now,
		LastActivated: int32(now.Unix()),
	}

	if err := store.WriteAssociation(ctx, ws, src, dst, assoc); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	results, err := store.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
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
	if a.RelType != storage.RelSupports {
		t.Errorf("RelType: got %v, want %v", a.RelType, storage.RelSupports)
	}
	if a.Weight < 0.64 || a.Weight > 0.66 {
		t.Errorf("Weight: got %v, want ~0.65", a.Weight)
	}
	if a.Confidence < 0.89 || a.Confidence > 0.91 {
		t.Errorf("Confidence: got %v, want ~0.9", a.Confidence)
	}
}

func TestDecayAssocWeightsReducesBelowThreshold(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	ws := store.VaultPrefix("decay-roundtrip")

	pairs := [][2]storage.ULID{
		{storage.NewULID(), storage.NewULID()}, // weight 0.8 — stays after 50% decay (0.4 > 0.3), no floor needed
		{storage.NewULID(), storage.NewULID()}, // weight 0.5 — decays to 0.25 < 0.3, floor = 0.5*0.05 = 0.025
		{storage.NewULID(), storage.NewULID()}, // weight 0.1 — decays to 0.05 < 0.3, floor = 0.1*0.05 = 0.005
	}
	weights := []float32{0.8, 0.5, 0.1}

	for _, p := range pairs {
		seedEndpoints(t, store, ws, p[0], p[1])
	}

	lastAct := int32(time.Now().Add(-24 * time.Hour).Unix())
	for i, p := range pairs {
		if err := store.WriteAssociation(ctx, ws, p[0], p[1], &storage.Association{
			TargetID:      p[1],
			Weight:        weights[i],
			LastActivated: lastAct,
		}); err != nil {
			t.Fatalf("WriteAssociation[%d]: %v", i, err)
		}
	}

	removed, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.3, 0.0)
	if err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}
	if removed != 0 {
		t.Errorf("expected 0 removed (edges clamped to floor), got %d", removed)
	}

	w0, err := store.GetAssocWeight(ctx, ws, pairs[0][0], pairs[0][1])
	if err != nil {
		t.Fatalf("GetAssocWeight[0]: %v", err)
	}
	if w0 < 0.35 || w0 > 0.45 {
		t.Errorf("surviving weight: got %v, want ~0.4", w0)
	}

	w1, err := store.GetAssocWeight(ctx, ws, pairs[1][0], pairs[1][1])
	if err != nil {
		t.Fatalf("GetAssocWeight[1]: %v", err)
	}
	wantFloor1 := float32(0.5 * 0.05)
	if w1 < wantFloor1-0.001 || w1 > wantFloor1+0.001 {
		t.Errorf("clamped weight for pairs[1]: got %v, want ~%.4f (floor)", w1, wantFloor1)
	}

	w2, err := store.GetAssocWeight(ctx, ws, pairs[2][0], pairs[2][1])
	if err != nil {
		t.Fatalf("GetAssocWeight[2]: %v", err)
	}
	wantFloor2 := float32(0.1 * 0.05)
	if w2 < wantFloor2-0.001 || w2 > wantFloor2+0.001 {
		t.Errorf("clamped weight for pairs[2]: got %v, want ~%.4f (floor)", w2, wantFloor2)
	}
}

func TestGetAssociationsMultipleSourceIDs(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-batch")

	srcA := storage.NewULID()
	srcB := storage.NewULID()
	dst1 := storage.NewULID()
	dst2 := storage.NewULID()
	dst3 := storage.NewULID()
	seedEndpoints(t, store, ws, srcA, srcB, dst1, dst2, dst3)

	_ = store.WriteAssociation(ctx, ws, srcA, dst1, &storage.Association{TargetID: dst1, Weight: 0.7})
	_ = store.WriteAssociation(ctx, ws, srcA, dst2, &storage.Association{TargetID: dst2, Weight: 0.5})
	_ = store.WriteAssociation(ctx, ws, srcB, dst3, &storage.Association{TargetID: dst3, Weight: 0.9})

	results, err := store.GetAssociations(ctx, ws, []storage.ULID{srcA, srcB}, 10)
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

func TestGetAssociations_ReturnsCopy(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-copy")

	src := storage.NewULID()
	dst1 := storage.NewULID()
	dst2 := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst1, dst2)

	_ = store.WriteAssociation(ctx, ws, src, dst1, &storage.Association{TargetID: dst1, Weight: 0.7})
	_ = store.WriteAssociation(ctx, ws, src, dst2, &storage.Association{TargetID: dst2, Weight: 0.5})

	results1, err := store.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (first): %v", err)
	}
	assocs1 := results1[src]
	if len(assocs1) != 2 {
		t.Fatalf("expected 2 associations, got %d", len(assocs1))
	}

	fakeAssoc := storage.Association{
		TargetID: storage.NewULID(),
		Weight:   0.99,
	}
	assocs1 = append(assocs1, fakeAssoc)

	results2, err := store.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (second): %v", err)
	}
	assocs2 := results2[src]
	if len(assocs2) != 2 {
		t.Errorf("after mutation, expected 2 associations in fresh call, got %d", len(assocs2))
	}

	seen := make(map[storage.ULID]bool)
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

func TestGetReverseAssociations(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("reverse-assoc-test")

	idA := storage.NewULID()
	idB := storage.NewULID()
	seedEndpoints(t, store, ws, idA, idB)

	assoc := &storage.Association{
		TargetID:   idB,
		Weight:     0.9,
		RelType:    storage.RelSupersedes,
		Confidence: 1.0,
		CreatedAt:  time.Now(),
	}
	if err := store.WriteAssociation(ctx, ws, idA, idB, assoc); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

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
	if results[0].RelType != storage.RelSupersedes {
		t.Errorf("RelType = %v, want RelSupersedes", results[0].RelType)
	}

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
			store := newV2Store(t)
			ws := store.VaultPrefix("weights")
			src, dst := storage.NewULID(), storage.NewULID()
			seedEdge(t, store, ws, src, dst, storage.RelSupports, 0)
			changes := []storage.AssocWeightUpdate{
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
			forward, err := store.GetAssociations(ctx, ws, []storage.ULID{src}, 0)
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
			for _, edge := range []storage.Association{forward[src][0], reverse[0]} {
				if edge.Weight != .5 || edge.RelType != storage.RelSupports || edge.Confidence != .9 || edge.PeakWeight != .9 || edge.CoActivationCount != 10 || edge.CreatedAt.IsZero() {
					t.Errorf("lost metadata moving a link through weight zero: %+v", edge)
				}
			}
		})
	}
}

func TestAssocWeightBatchContinuesFromLastAcceptedChange(t *testing.T) {
	ctx := t.Context()
	store := newV2Store(t)
	ws := store.VaultPrefix("weights")
	src, dst := storage.NewULID(), storage.NewULID()
	seedEdge(t, store, ws, src, dst, storage.RelSupersedes, .8)
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{TargetID: dst, RelType: storage.RelSupports, Weight: .3}); err != nil {
		t.Fatal(err)
	}
	err := store.UpdateAssocWeightBatch(ctx, []storage.AssocWeightUpdate{
		{WS: ws, Src: src, Dst: dst, Weight: .7, CountDelta: 2},
		{WS: ws, Src: src, Dst: dst, Weight: .8, CountDelta: 30},
		{WS: ws, Src: src, Dst: dst, Weight: .5, CountDelta: 4},
	})
	var skipped *storage.AssocBatchSkipError
	if !errors.As(err, &skipped) || skipped.Applied != 2 || !slices.Equal(skipped.CollisionSkips(), []int{1}) {
		t.Fatalf("want two applied changes and a collision at index 1, got %v", err)
	}
	edges, err := store.GetAssociations(ctx, ws, []storage.ULID{src}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := edges[src]
	if len(got) != 2 || got[0].RelType != storage.RelSupersedes || got[0].Weight != .8 || got[1].RelType != storage.RelSupports || got[1].Weight != .5 || got[1].PeakWeight != .7 || got[1].CoActivationCount != 7 {
		t.Fatalf("want original supersedes link and one moved supports link with seven activations: %+v", got)
	}
}

func TestInferAssociationOnlyOneWriterCreatesPair(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("inference")
	src, dst := storage.NewULID(), storage.NewULID()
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
	rows, err := store.GetAssociations(t.Context(), ws, []storage.ULID{src}, 0)
	if err != nil {
		t.Fatal(err)
	}
	edges := 0
	for _, a := range rows[src] {
		if a.TargetID == dst {
			edges++
		}
	}
	if accepted != 1 || edges != 1 {
		t.Fatalf("accepted %d proposals and stored %d edges, want one of each", accepted, edges)
	}
}
