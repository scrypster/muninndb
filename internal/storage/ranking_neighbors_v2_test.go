package storage_test

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

const revAssocScanCap = 64

func mustWriteAssoc(t *testing.T, store *v2bridge.Store, ws [8]byte, src, dst storage.ULID, w float32, rt storage.RelType) {
	t.Helper()
	seedEndpoints(t, store, ws, src, dst)
	if err := store.WriteAssociation(context.Background(), ws, src, dst, &storage.Association{
		TargetID: dst,
		Weight:   w,
		RelType:  rt,
	}); err != nil {
		t.Fatalf("WriteAssociation %v->%v: %v", src, dst, err)
	}
}

func targetsOf(assocs []storage.Association) []storage.ULID {
	out := make([]storage.ULID, 0, len(assocs))
	for _, a := range assocs {
		out = append(out, a.TargetID)
	}
	return out
}

func containsTarget(assocs []storage.Association, id storage.ULID) bool {
	for _, a := range assocs {
		if a.TargetID == id {
			return true
		}
	}
	return false
}

func TestGetAssociations_StaysForwardOnly(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("fwd-only-pin")

	a, b := storage.NewULID(), storage.NewULID()
	mustWriteAssoc(t, store, ws, a, b, 0.8, storage.RelRelatesTo)

	got, err := store.GetAssociations(ctx, ws, []storage.ULID{b}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}
	if len(got[b]) != 0 {
		t.Fatalf("GetAssociations(B) must stay FORWARD-ONLY, got %d edge(s): %v",
			len(got[b]), targetsOf(got[b]))
	}

	rn, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{a, b}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors: %v", err)
	}
	if !containsTarget(rn[b], a) {
		t.Fatalf("GetRankingNeighbors(B) must reach A over the reverse index, got %v", targetsOf(rn[b]))
	}
	if rn[b][0].Weight != 0.8 {
		t.Errorf("reverse edge weight = %v, want 0.8", rn[b][0].Weight)
	}
	if rn[b][0].RelType != storage.RelRelatesTo {
		t.Errorf("reverse edge relType = %v, want RelRelatesTo", rn[b][0].RelType)
	}

	if !containsTarget(rn[a], b) {
		t.Fatalf("GetRankingNeighbors(A) lost the forward edge, got %v", targetsOf(rn[a]))
	}
}

func TestGetRankingNeighbors_DirectionalExcluded(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("directional-excluded")

	newer, older := storage.NewULID(), storage.NewULID()
	mustWriteAssoc(t, store, ws, newer, older, 0.9, storage.RelSupersedes)

	got, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{older, newer}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors: %v", err)
	}
	if containsTarget(got[older], newer) {
		t.Fatalf("RelSupersedes leaked backwards: GetRankingNeighbors(predecessor) returned the successor %v", targetsOf(got[older]))
	}
	if !containsTarget(got[newer], older) {
		t.Fatalf("forward RelSupersedes edge lost, got %v", targetsOf(got[newer]))
	}

	for _, rt := range []storage.RelType{storage.RelSupports, storage.RelDependsOn, storage.RelCauses, storage.RelRefines, storage.RelBlocks} {
		src, dst := storage.NewULID(), storage.NewULID()
		mustWriteAssoc(t, store, ws, src, dst, 0.9, rt)
		m, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{dst}, 10)
		if err != nil {
			t.Fatalf("GetRankingNeighbors: %v", err)
		}
		if containsTarget(m[dst], src) {
			t.Errorf("RelType(0x%04X) leaked backwards into ranking neighbours", uint16(rt))
		}
	}
}

func TestGetRankingNeighbors_Merge(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("merge-order")

	center := storage.NewULID()
	f1, f2 := storage.NewULID(), storage.NewULID()
	r1, r2 := storage.NewULID(), storage.NewULID()

	mustWriteAssoc(t, store, ws, center, f1, 0.90, storage.RelRelatesTo)
	mustWriteAssoc(t, store, ws, center, f2, 0.30, storage.RelRelatesTo)
	mustWriteAssoc(t, store, ws, r1, center, 0.60, storage.RelRelatesTo)
	mustWriteAssoc(t, store, ws, r2, center, 0.10, storage.RelCoActivated)

	got, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{center}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors: %v", err)
	}
	if len(got[center]) != 4 {
		t.Fatalf("want 4 merged edges, got %d: %v", len(got[center]), got[center])
	}
	wantOrder := []storage.ULID{f1, r1, f2, r2}
	if !reflect.DeepEqual(targetsOf(got[center]), wantOrder) {
		t.Errorf("merge is not weight-descending across both halves.\n got: %v\nwant: %v",
			targetsOf(got[center]), wantOrder)
	}
	for i := 1; i < len(got[center]); i++ {
		if got[center][i].Weight > got[center][i-1].Weight {
			t.Fatalf("merged stream not weight-descending at %d: %v > %v",
				i, got[center][i].Weight, got[center][i-1].Weight)
		}
	}
}

func TestGetRankingNeighbors_CapIsTopNOverMerge(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("cap-top-n")

	center := storage.NewULID()
	const maxPerNode = 3

	weak := make([]storage.ULID, 4)
	for i := range weak {
		weak[i] = storage.NewULID()
		mustWriteAssoc(t, store, ws, center, weak[i], 0.0005, storage.RelCoActivated)
	}
	heavy := storage.NewULID()
	mustWriteAssoc(t, store, ws, heavy, center, 1.0, storage.RelRelatesTo)
	tie := storage.NewULID()
	mustWriteAssoc(t, store, ws, tie, center, 0.0005, storage.RelRelatesTo)

	got, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{center}, maxPerNode)
	if err != nil {
		t.Fatalf("GetRankingNeighbors: %v", err)
	}
	res := got[center]
	if len(res) != maxPerNode {
		t.Fatalf("cap not honoured: got %d edges, want %d", len(res), maxPerNode)
	}
	if res[0].TargetID != heavy {
		t.Fatalf("the 1.0-weight reverse edge was discarded by the cap; head is %v at weight %v",
			res[0].TargetID, res[0].Weight)
	}
	if containsTarget(res, tie) {
		t.Errorf("an EQUAL-weight reverse edge displaced a forward edge from the cap: %v", targetsOf(res))
	}
	for _, a := range res[1:] {
		found := false
		for _, w := range weak {
			if a.TargetID == w {
				found = true
			}
		}
		if !found {
			t.Errorf("unexpected edge %v (weight %v) in the capped result", a.TargetID, a.Weight)
		}
	}
}

func TestGetRankingNeighbors_Dedup(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("dedup")

	a, b := storage.NewULID(), storage.NewULID()
	mustWriteAssoc(t, store, ws, a, b, 0.20, storage.RelRelatesTo)
	mustWriteAssoc(t, store, ws, b, a, 0.70, storage.RelRelatesTo)

	got, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{a}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors: %v", err)
	}
	if len(got[a]) != 1 {
		t.Fatalf("pair reachable both ways must appear ONCE, got %d: %v", len(got[a]), got[a])
	}
	if got[a][0].TargetID != b {
		t.Fatalf("wrong target %v, want %v", got[a][0].TargetID, b)
	}
	if got[a][0].Weight != 0.70 {
		t.Errorf("dedup must keep the LARGER weight: got %v, want 0.70", got[a][0].Weight)
	}
}

func TestGetRankingNeighbors_SelfEdge(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("self-edge")

	a := storage.NewULID()
	mustWriteAssoc(t, store, ws, a, a, 0.5, storage.RelRelatesTo)

	got, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{a}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors: %v", err)
	}
	if len(got[a]) != 1 {
		t.Fatalf("self-edge must appear exactly once, got %d: %v", len(got[a]), targetsOf(got[a]))
	}
}

func TestGetRankingNeighbors_BatchedIsPerIDExact(t *testing.T) {
	db := v2test.New(t)
	store := v2bridge.New(db, policy.NewSystemClock())
	defer store.Close()
	ctx := context.Background()
	ws := store.VaultPrefix("batched-exact")

	const n = 20
	ids := make([]storage.ULID, n)
	for i := range ids {
		ids[i] = storage.NewULID()
	}
	ringWeight := func(i int) float32 { return float32(0.10 + 0.01*float64(i)) }
	seedEndpoints(t, store, ws, ids...)
	var ring [][2][16]byte
	for i := range ids {
		ring = append(ring, [2][16]byte{ids[(i+7)%n], ids[i]})
	}
	v2test.SeedConflict(t, db, "batched-exact", ids[0], ring...)
	for i := range ids {
		key := v2.AssociationKey{Src: ids[i], Dst: ids[(i+7)%n], RelType: codec.RelSupersedes}
		update, err := v2.PrepareUpdateAssocWeights([]v2.AssocWeightUpdate{{AssociationKey: key, Weight: .05}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Submit(ctx, ws, update); err != nil {
			t.Fatal(err)
		}
		mustWriteAssoc(t, store, ws, ids[i], ids[(i+1)%n], ringWeight(i), storage.RelRelatesTo)
	}
	expected := func(i int) []storage.ULID {
		prev := (i - 1 + n) % n
		type e struct {
			id storage.ULID
			w  float32
		}
		es := []e{
			{ids[(i+1)%n], ringWeight(i)},
			{ids[(i+7)%n], 0.05},
			{ids[prev], ringWeight(prev)},
		}
		sort.SliceStable(es, func(a, b int) bool { return es[a].w > es[b].w })
		out := make([]storage.ULID, 0, len(es))
		for _, x := range es {
			out = append(out, x.id)
		}
		return out
	}

	check := func(label string, got map[storage.ULID][]storage.Association) {
		t.Helper()
		for i, id := range ids {
			if !reflect.DeepEqual(targetsOf(got[id]), expected(i)) {
				t.Fatalf("%s: wrong neighbours for ids[%d]:\n got: %v\nwant: %v",
					label, i, targetsOf(got[id]), expected(i))
			}
		}
	}

	batch, err := store.GetRankingNeighbors(ctx, ws, ids, 10)
	if err != nil {
		t.Fatalf("batched GetRankingNeighbors: %v", err)
	}
	check("batched", batch)

	shuffled := append([]storage.ULID(nil), ids...)
	sort.Slice(shuffled, func(a, b int) bool { return shuffled[a].String() > shuffled[b].String() })
	rev, err := store.GetRankingNeighbors(ctx, ws, shuffled, 10)
	if err != nil {
		t.Fatalf("shuffled GetRankingNeighbors: %v", err)
	}
	check("descending-id-order", rev)

	one, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{ids[3]}, 10)
	if err != nil {
		t.Fatalf("single GetRankingNeighbors: %v", err)
	}
	if !reflect.DeepEqual(one[ids[3]], batch[ids[3]]) {
		t.Fatalf("single-id result differs from batched for ids[3]")
	}
}

func TestGetRankingNeighbors_VaultPrefixEndingIn0xFF(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()

	var vault string
	var ws [8]byte
	found := false
	for i := 0; i < 100000; i++ {
		name := fmt.Sprintf("sto11-probe-%d", i)
		p := store.VaultPrefix(name)
		if p[7] == 0xFF {
			vault, ws, found = name, p, true
			break
		}
	}
	if !found {
		t.Skip("no 0xFF-terminated vault prefix found in the probe space")
	}
	t.Logf("vault %q has prefix ending in 0xFF", vault)

	a, b := storage.NewULID(), storage.NewULID()
	mustWriteAssoc(t, store, ws, a, b, 0.8, storage.RelRelatesTo)

	got, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{b}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors: %v", err)
	}
	if !containsTarget(got[b], a) {
		t.Fatalf("STO-11: reverse scan returned nothing for a 0xFF-terminated vault prefix (got %v)", targetsOf(got[b]))
	}
}

func TestGetRankingNeighbors_ReverseCacheInvalidated(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("rev-cache-invalidation")

	a, b, c := storage.NewULID(), storage.NewULID(), storage.NewULID()

	mustWriteAssoc(t, store, ws, a, b, 0.3, storage.RelRelatesTo)
	got, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{b}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors (warm): %v", err)
	}
	if len(got[b]) != 1 {
		t.Fatalf("warm-up: want 1 inbound edge, got %d", len(got[b]))
	}

	mustWriteAssoc(t, store, ws, c, b, 0.9, storage.RelRelatesTo)
	got, err = store.GetRankingNeighbors(ctx, ws, []storage.ULID{b}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors (after write): %v", err)
	}
	if !containsTarget(got[b], c) {
		t.Fatalf("WriteAssociation did not evict the destination's reverse cache: %v", targetsOf(got[b]))
	}

	if err := store.UpdateAssocWeight(ctx, ws, a, b, 0.99, 1); err != nil {
		t.Fatalf("UpdateAssocWeight: %v", err)
	}
	got, err = store.GetRankingNeighbors(ctx, ws, []storage.ULID{b}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors (after update): %v", err)
	}
	if got[b][0].TargetID != a || got[b][0].Weight != 0.99 {
		t.Fatalf("UpdateAssocWeight did not evict the destination's reverse cache: head is %v at %v, want %v at 0.99",
			got[b][0].TargetID, got[b][0].Weight, a)
	}

	if err := store.UpdateAssocWeightBatch(ctx, []storage.AssocWeightUpdate{
		{WS: ws, Src: c, Dst: b, Weight: 0.999},
	}); err != nil {
		t.Fatalf("UpdateAssocWeightBatch: %v", err)
	}
	got, err = store.GetRankingNeighbors(ctx, ws, []storage.ULID{b}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors (after batch): %v", err)
	}
	if got[b][0].TargetID != c {
		t.Fatalf("UpdateAssocWeightBatch did not evict the destination's reverse cache: %v",
			targetsOf(got[b]))
	}
}

func TestGetRankingNeighbors_CacheDoesNotUnderServeALargerCap(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("rev-cache-cap")

	center := storage.NewULID()
	const inbound = revAssocScanCap + 10
	for i := 0; i < inbound; i++ {
		src := storage.NewULID()
		mustWriteAssoc(t, store, ws, src, center, float32(1.0-0.001*float64(i)), storage.RelRelatesTo)
	}

	small, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{center}, 5)
	if err != nil {
		t.Fatalf("GetRankingNeighbors(5): %v", err)
	}
	if len(small[center]) != 5 {
		t.Fatalf("want 5, got %d", len(small[center]))
	}

	big, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{center}, 40)
	if err != nil {
		t.Fatalf("GetRankingNeighbors(40): %v", err)
	}
	if len(big[center]) != 40 {
		t.Fatalf("cache under-served a larger cap: got %d edges, want 40", len(big[center]))
	}

	all, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{center}, inbound)
	if err != nil {
		t.Fatalf("GetRankingNeighbors(all): %v", err)
	}
	if len(all[center]) != inbound {
		t.Fatalf("want all %d inbound edges, got %d", inbound, len(all[center]))
	}
}

func TestRankingReverseEdges_DirectionalEdgeDoesNotConsumeCapSlot(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("directional-hub")

	hub := storage.NewULID()
	for i := 0; i < revAssocScanCap*2; i++ {
		mustWriteAssoc(t, store, ws, storage.NewULID(), hub, 0.9, storage.RelBelongsToProject)
	}
	hebbian := storage.NewULID()
	mustWriteAssoc(t, store, ws, hebbian, hub, 0.1, storage.RelCoActivated)

	got, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{hub}, 20)
	if err != nil {
		t.Fatalf("GetRankingNeighbors: %v", err)
	}
	if !containsTarget(got[hub], hebbian) {
		t.Fatalf("the one symmetric inbound edge was lost behind %d high-weight directional "+
			"edges: GetRankingNeighbors(hub) = %v. revAssocScanCap must bound ACCEPTED edges, "+
			"not keys scanned — a scanned-key budget fills with directional edges and hides "+
			"exactly the Hebbian edges this union exists to surface.",
			revAssocScanCap*2, targetsOf(got[hub]))
	}
	if len(got[hub]) != 1 {
		t.Errorf("GetRankingNeighbors(hub) returned %d edges, want exactly 1 (the symmetric one): %v",
			len(got[hub]), targetsOf(got[hub]))
	}
}

func TestGetRankingNeighbors_NoReverseEdgesDoesNotAliasTheCache(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("union-fwd-aliasing")

	src := storage.NewULID()
	dstA, dstB := storage.NewULID(), storage.NewULID()
	mustWriteAssoc(t, store, ws, src, dstA, 0.7, storage.RelRelatesTo)
	mustWriteAssoc(t, store, ws, src, dstB, 0.3, storage.RelRelatesTo)

	first, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors (cold): %v", err)
	}
	if len(first[src]) != 2 {
		t.Fatalf("cold read: want 2 forward edges, got %d", len(first[src]))
	}
	if len(first[src]) > 0 && first[src][0].Weight != 0.7 {
		t.Fatalf("UNDERPOWERED: the fixture's heaviest edge is %v, want 0.7", first[src][0].Weight)
	}

	first[src][0].Weight = -42

	second, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetRankingNeighbors (warm): %v", err)
	}
	if len(second[src]) != 2 {
		t.Fatalf("warm read: want 2 forward edges, got %d", len(second[src]))
	}
	if second[src][0].Weight != 0.7 {
		t.Fatalf("the union published a cache entry's backing array: after a caller "+
			"mutated its own copy, the next read returned weight %v, want 0.7. "+
			"mergeRankingNeighbors' len(rev) == 0 shortcut must copy too — "+
			"GetRankingNeighbors' ownership contract may not depend on whether a "+
			"node happens to have inbound edges.", second[src][0].Weight)
	}
}
