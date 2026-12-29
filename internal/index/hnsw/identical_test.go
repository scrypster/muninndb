package hnsw

// Bit-identical vectors (the same text embedded alone each time; memories that
// share a long templated opening the embedder truncates to; a caller-supplied
// embedding repeated). Every distance among them ties, so a rule that orders
// ties by id points every list at the same few copies and the rest are never
// reached.

import (
	"context"
	"errors"
	"math/rand"
	"testing"

	"github.com/scrypster/muninndb/internal/rankorder"
)

// identicalCorpus: base random vectors (dim 32) plus copies bit-identical
// copies of one vector, in shuffled insertion order.
func identicalCorpus(base, copies int, seed int64) (c *corpus, dupVec []float32, dupIDs map[[16]byte]bool) {
	r := rand.New(rand.NewSource(seed))
	c = &corpus{dim: 32, clusterTp: -1}
	for i := 0; i < base; i++ {
		c.vecs = append(c.vecs, cUnit(cGauss(r, 32, 1)))
	}
	dupVec = cUnit(cGauss(r, 32, 1))
	for i := 0; i < copies; i++ {
		c.vecs = append(c.vecs, dupVec)
	}
	c.ids = make([][16]byte, len(c.vecs))
	dupIDs = map[[16]byte]bool{}
	for i := range c.ids {
		r.Read(c.ids[i][:])
		if i >= base {
			dupIDs[c.ids[i]] = true
		}
	}
	c.inCluster = make([]bool, len(c.vecs))
	c.topic = make([]int, len(c.vecs))
	r.Shuffle(len(c.vecs), func(i, j int) {
		c.vecs[i], c.vecs[j] = c.vecs[j], c.vecs[i]
		c.ids[i], c.ids[j] = c.ids[j], c.ids[i]
	})
	return c, dupVec, dupIDs
}

func assertAllIdenticalReachable(t *testing.T, idx *GraphImage, dupVec []float32, dupIDs map[[16]byte]bool) {
	t.Helper()
	if n := closedAgainstEntry(idx); n != 0 {
		t.Errorf("%d nodes cannot reach the entry point", n)
	}

	fwd := reachable(idx, idx.entry)

	unreached := 0
	for id := range dupIDs {
		if !fwd[id] {
			unreached++
		}
	}
	if unreached > 0 {
		t.Errorf("%d of %d identical copies unreachable from the entry point", unreached, len(dupIDs))
	}
	res, _, _, err := idx.SearchLive(context.Background(), dupVec, len(dupIDs), EfSearch, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for i, r := range res {
		if dupIDs[r.ID] {
			got++
		}
		if i > 0 && res[i-1].Score == r.Score && !rankorder.Before(res[i-1].ID, r.ID) {
			t.Errorf("tied results %d and %d are not in newest-first order", i-1, i)
		}
	}
	if got != len(dupIDs) {
		t.Errorf("search for the copies with k=%d returned %d of %d", len(dupIDs), got, len(dupIDs))
	}
}

func TestIdentical_MoreThanM0CopiesAllReachable(t *testing.T) {
	// Hermetic (its own seeded corpus, store and index; no package state), so it
	// runs in parallel and its -race cost overlaps the package's other heavy tests.
	t.Parallel()
	for _, tc := range []struct {
		name         string
		base, copies int
	}{{"40-in-600", 600, 40}, {"100-in-600", 600, 100}, {"200-in-600", 600, 200}, {"vault-of-100", 0, 100}} {
		t.Run(tc.name, func(t *testing.T) {
			c, dupVec, dupIDs := identicalCorpus(tc.base, tc.copies, 41)
			var ws [8]byte
			copy(ws[:], "IDENT001")
			idx := buildCorpus(t, c, ws)
			assertAllIdenticalReachable(t, idx, dupVec, dupIDs)
		})
	}
}

func TestInsert_ReinsertEntryPointKeepsGraphSearchable(t *testing.T) {
	c := makeCorpus("uniform", 32, 300, 5)
	var ws [8]byte
	copy(ws[:], "REENTRY1")
	idx := buildCorpus(t, c, ws)
	ep := idx.ids[idx.entry]
	r := newRand(6)
	vectors := c.vecMap()
	vectors[ep] = cUnit(cGauss(r, 32, 1))
	idx = buildVectors(t, vectors, ws)
	for i := 0; i < 20; i++ {
		res, _, _, err := idx.SearchLive(context.Background(), cUnit(cGauss(r, 32, 1)), 10, EfSearch, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 10 {
			t.Fatalf("after re-inserting the entry point a search returned %d of 10", len(res))
		}
	}
}

func TestSearch_EntryWithoutVectorIsALoudError(t *testing.T) {
	idx := buildVectors(t, map[[16]byte][]float32{{1}: {1, 0, 0, 0}}, [8]byte{})
	idx.entry = 1
	_, _, _, err := idx.SearchLive(t.Context(), []float32{1, 0, 0, 0}, 5, 50, nil, 0)
	if !errors.Is(err, ErrEntryWithoutVector) {
		t.Fatal(err)
	}
}
