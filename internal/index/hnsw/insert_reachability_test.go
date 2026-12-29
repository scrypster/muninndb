package hnsw

import (
	"context"
	"math"
	"math/rand"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble"
)

// unitVec returns base + eps*noise, L2-normalized. With a small eps this
// produces a tight cluster on the unit sphere; with a large eps, a point
// well outside it.
func unitVec(rng *rand.Rand, base []float32, eps float32) []float32 {
	v := make([]float32, len(base))
	var norm float64
	for i := range v {
		v[i] = base[i] + eps*(rng.Float32()*2-1)
		norm += float64(v[i]) * float64(v[i])
	}
	inv := float32(1.0 / math.Sqrt(norm))
	for i := range v {
		v[i] *= inv
	}
	return v
}

// inEdgeCount counts layer-0 edges across the graph that point at id.
func inEdgeCount(idx *Index, id [16]byte) int {
	g := idx.base.Load()
	count := 0
	for i := range g.ids {
		for _, slot := range g.neighbors(uint32(i), 0) {
			if g.ids[slot] == id {
				count++
			}
		}
	}
	return count
}

func TestInsert_DenseCluster_LateInsertsStayReachable(t *testing.T) {
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var ws [8]byte
	copy(ws[:], []byte("DENSE620"))
	idx := New(db, ws)
	defer idx.Close()
	rng := rand.New(rand.NewSource(620))
	ctx := context.Background()

	const dim = 32
	centroid := unitVec(rng, make([]float32, dim), 1.0) // random unit direction

	// A tight cluster, larger than layer-0 maxConn (M0=32), so every member's
	// layer-0 list is full of other members that are mutually far closer than
	// any late outsider.
	const clusterN = 40
	for i := 0; i < clusterN; i++ {
		var id [16]byte
		rng.Read(id[:])
		v := unitVec(rng, centroid, 0.01)
		if err := idx.StoreVector(id, v); err != nil {
			t.Fatal(err)
		}
		idx.Insert(id, v)
	}

	// Late arrivals: each in its own direction off the cluster — near enough
	// that their nearest neighbors are all cluster members, far enough that
	// they lose every distance-only prune contest at those members.
	const lateN = 20
	lateIDs := make([][16]byte, lateN)
	lateVecs := make([][]float32, lateN)
	for k := 0; k < lateN; k++ {
		var id [16]byte
		rng.Read(id[:])
		v := unitVec(rng, centroid, 0.35)
		lateIDs[k], lateVecs[k] = id, v
		if err := idx.StoreVector(id, v); err != nil {
			t.Fatal(err)
		}
		idx.Insert(id, v)

		// The just-written memory must be findable by its own embedding, now.
		res, err := idx.Search(ctx, v, 10)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range res {
			if r.ID == id {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("late insert %d: just-inserted vector not findable by its own embedding (layer-0 in-edges=%d)",
				k, inEdgeCount(idx, id))
		}
	}
	idx.ForceGraphForTest(t)
	for k, id := range lateIDs {
		if inEdgeCount(idx, id) == 0 || !slices.Contains(topIDs(t, idx, lateVecs[k], 10), id) {
			t.Errorf("late vector %d unreachable in generation", k)
		}
	}
}

func stripInEdges(t *testing.T, db *pebble.DB, ws [8]byte, victims map[[16]byte]bool) {
	t.Helper()
	probe := graphIndex(db, ws)
	if err := probe.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	g := probe.base.Load()
	for i := range g.ids {
		adj := g.neighbors(uint32(i), 0)
		keep := adj[:0]
		for _, to := range adj {
			if !victims[g.ids[to]] {
				keep = append(keep, to)
			}
		}
		g.set(uint32(i), 0, keep)
	}
	if err := probe.persistGraph(t.Context(), g); err != nil {
		t.Fatal(err)
	}
}

func TestLoadFromPebble_FewOrphans_RepairedOnLoad(t *testing.T) {
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var ws [8]byte
	copy(ws[:], []byte("ORPHAN62"))
	const n, dim = 60, 16

	_, ids, vecs := buildPersistedGraph(t, db, ws, n, dim, 620)

	// Choose three level-0 victims (nodes with no persisted upper layers), so
	// stripping their in-edges makes them fully invisible to descent + beam.
	probe := graphIndex(db, ws)
	if err := probe.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	victims := map[[16]byte]bool{}
	victimVecs := map[[16]byte][]float32{}
	for i, id := range ids {
		if len(victims) == 3 {
			break
		}
		if id == probe.base.Load().ids[probe.base.Load().entry] {
			continue
		}
		if g := probe.base.Load(); g.levels[g.slots[id]] == 0 {
			victims[id] = true
			victimVecs[id] = vecs[i]
		}
	}
	if len(victims) != 3 {
		t.Fatalf("test setup: found %d level-0 victims, want 3", len(victims))
	}

	stripInEdges(t, db, ws, victims)

	// First reload: the orphans must come back reachable and findable.
	idx2 := graphIndex(db, ws)
	if err := idx2.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	if got := reachableCount(idx2); got != n {
		t.Errorf("post-load reachable=%d/%d — small orphan set was not repaired", got, n)
	}
	ctx := context.Background()
	for id, v := range victimVecs {
		res, err := idx2.Search(ctx, v, 10)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range res {
			if r.ID == id {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("orphaned node %x not findable by its own embedding after load", id[:4])
		}
	}

	// The repair must also persist: a second, fresh load starts healthy.
	idx2.Close()
	idx3 := graphIndex(db, ws)
	defer idx3.Close()
	if err := idx3.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	if got := reachableCount(idx3); got != n {
		t.Errorf("second load reachable=%d/%d — repair was not persisted", got, n)
	}
}
