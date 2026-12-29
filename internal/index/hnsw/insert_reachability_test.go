package hnsw

import (
	"context"
	"math"
	"math/rand"
	"slices"
	"testing"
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

func inEdgeCount(g *GraphImage, id [16]byte) int {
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
	var ws [8]byte
	copy(ws[:], []byte("DENSE620"))
	vectors := make(map[[16]byte][]float32)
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
		vectors[id] = v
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
		vectors[id] = v

		// The just-written memory must be findable by its own embedding, now.
		idx := buildVectors(t, vectors, ws)
		res, _, _, err := idx.SearchLive(ctx, v, 10, EfSearch, nil, 0)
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
	idx := buildVectors(t, vectors, ws)
	for k, id := range lateIDs {
		if inEdgeCount(idx, id) == 0 || !slices.Contains(topIDs(t, idx, lateVecs[k], 10), id) {
			t.Errorf("late vector %d unreachable in generation", k)
		}
	}
}
