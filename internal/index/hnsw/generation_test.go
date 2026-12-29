package hnsw

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/require"
)

func TestBuildBoundaries(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Build(ctx, VectorSnapshot{}, Params{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !small(1024, 8192) || small(1024, 8193) {
		t.Fatal("incorrect 32 MiB boundary")
	}
	var counts [17]int
	for i := range 100000 {
		var id [16]byte
		binary.BigEndian.PutUint64(id[:], uint64(i))
		counts[levelFor(Params{Space: [8]byte{7}}, id)]++
	}
	if elevated := 100000 - counts[0]; elevated < 5900 || elevated > 6600 {
		t.Fatalf("unexpected promotion count %d", elevated)
	}
}

func exactOracle(c *corpus, q []float32) [][16]byte {
	hits := make([]ScoredID, len(c.ids))
	for i, v := range c.vecs {
		var sum, norm float64
		for j, x := range v {
			sum += float64(x) * float64(q[j])
			norm += float64(x) * float64(x)
		}
		hits[i] = ScoredID{ID: c.ids[i], Score: sum / math.Sqrt(norm)}
	}
	slices.SortFunc(hits, func(a, b ScoredID) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return 0
	})
	var ids [][16]byte
	for _, h := range hits[:10] {
		ids = append(ids, h.ID)
	}
	return ids
}

func TestDotBlockTails(t *testing.T) {
	rng := newRand(21)
	for n := range 2601 {
		a, b := cUnit(cGauss(rng, n, 1)), cUnit(cGauss(rng, n, 1))
		var expected float64
		for i, v := range a {
			expected += float64(v) * float64(b[i])
		}
		if got := dot(a, b); math.Abs(float64(got)-expected) > 1e-6 {
			t.Fatalf("width %d got %g want %g", n, got, expected)
		}
	}
}

func TestBuildAccountsForPinnedQueries(t *testing.T) {
	c := makeCorpus("uniform", 16, 250, 7)
	budget := NewMemoryBudget(1 << 20)
	p := Params{Budget: budget, ForceGraphForTest: true}
	snapshot := VectorSnapshot{Sequence: 72, Vectors: c.vecMap()}
	g, err := Build(t.Context(), snapshot, p)
	if err != nil {
		t.Fatal(err)
	}
	if g.BaseSequence() != 72 || budget.ResidentBytes() == 0 {
		t.Fatal("missing generation or memory charge")
	}
	var once sync.Once
	hits, _, _, err := g.SearchLive(t.Context(), c.vecs[0], 1, 50, func(id [16]byte) bool {
		once.Do(func() {
			g.Close()
			if budget.ResidentBytes() == 0 {
				t.Error("reader lost its memory reservation")
			}
		})
		return false
	}, 0)
	if err != nil || len(hits) != 1 || hits[0].ID != c.ids[0] || budget.ResidentBytes() != 0 {
		t.Fatalf("query %v error %v bytes %d", hits, err, budget.ResidentBytes())
	}
	p.Budget = NewMemoryBudget(1)
	if _, err := Build(t.Context(), snapshot, p); !errors.Is(err, ErrMemoryBudget) {
		t.Fatalf("budget rejection: %v", err)
	}
}

func TestMeasureGeneration(t *testing.T) {
	if os.Getenv("HNSW_HARNESS") == "" {
		t.Skip("set HNSW_HARNESS=1")
	}

	for _, shape := range []string{"topics", "uniform"} {
		t.Run(shape, func(t *testing.T) {
			c := makeCorpus(shape, 2560, 651, 13)
			qs := makeQueries(c, 100, 5)
			ctx := t.Context()
			for _, exact := range []bool{true, false} {
				g, err := Build(ctx, VectorSnapshot{Vectors: c.vecMap()}, Params{Space: [8]byte{13}, ForceGraphForTest: !exact})
				require.NoError(t, err)
				defer g.Close()
				var oracle [][][16]byte
				for _, q := range qs {
					oracle = append(oracle, exactOracle(c, q.q))
				}

				var recall float64
				var times []time.Duration
				for i, q := range qs {
					start := time.Now()
					got, _, stats, err := g.SearchLive(ctx, q.q, 10, 100, nil, 0)
					times = append(times, time.Since(start))
					if err != nil || stats.ExactScan != exact {
						t.Fatalf("unexpected search: %+v %v", stats, err)
					}
					recall += recallStrict(got, oracle[i])
				}
				slices.Sort(times)
				recall /= float64(len(qs))
				t.Logf("N=651 dim=2560 exact=%v recall@10=%.4f queries=%d p50=%v p95=%v max=%v", exact, recall, len(times), times[49], times[94], times[99])
				if recall < 0.95 || exact && recall != 1 {
					t.Fatalf("recall %.4f", recall)
				}
			}
		})
	}
}

func TestChunkBoundariesAndRestart(t *testing.T) {
	b := newVectorBackend(t)
	b.startServing()
	ws := [8]byte{8}
	p := Params{Space: ws, SpaceID: b.space, Budget: NewMemoryBudget(0)}
	snap := VectorSnapshot{Vectors: make(map[[16]byte][]float32)}
	const n = 8000
	g := &GraphImage{ids: make([][16]byte, n), dim: 1, slab: make([]float32, n)}
	for i := range g.ids {
		binary.BigEndian.PutUint32(g.ids[i][12:], uint32(i))
		g.slab[i] = 1
		snap.Vectors[g.ids[i]] = g.vector(uint32(i))
	}
	g.allocateLayers(p)
	for i := range g.ids {
		if g.levels[i] > g.levels[g.entry] {
			g.entry = uint32(i)
		}
		var neighbors [M0]uint32
		for j := range neighbors {
			neighbors[j] = uint32((i + j + 1) % n)
		}
		g.set(uint32(i), 0, neighbors[:])
	}

	r := NewV2Registry(b, p.Budget)
	defer r.Close()
	require.NoError(t, r.saveV2(t.Context(), v2.Stamp{}, b.space, g, 1))
	v, err := b.Pin(t.Context(), ws)
	require.NoError(t, err)
	defer v.Close()
	m, ok, err := v.LoadHNSWManifest(b.space)
	require.NoError(t, err)
	require.True(t, ok)
	require.GreaterOrEqual(t, m.Chunks, uint32(2))
	for i := range m.Chunks {
		chunk, ok, err := v.LoadHNSWChunk(b.space, m.Generation, i)
		require.NoError(t, err)
		require.True(t, ok)
		require.LessOrEqual(t, len(chunk), chunkLimit)
	}
	loaded, err := loadV2(t.Context(), v, m, snap, p)
	require.NoError(t, err)
	require.Equal(t, g.ids, loaded.ids)
	require.Equal(t, g.edges, loaded.edges)
	loaded.Close()
	require.Zero(t, p.Budget.ResidentBytes())
}

func TestOverlayReplacementDeletionAndRetirement(t *testing.T) {
	b := newVectorBackend(t)
	b.startServing()
	ws := [8]byte{99}
	other := []float32{0, 1}
	query := []float32{1, 0}
	replaced := b.insert(1, other)
	removed := b.insert(2, query)
	retired := b.insert(3, other)
	unchanged := b.insert(4, other)
	r := NewV2Registry(b, nil)
	defer r.Close()
	require.NoError(t, r.RebuildVault(ws))
	for _, id := range [][16]byte{replaced, retired} {
		b.submit(v2.PreparePutVector(id, b.space, codec.Vector{
			InputRev: 1, Origin: codec.VectorOriginCaller, Dim: 2,
			Codec: codec.VectorCodecRawFloat32, Float32: query,
		}, v2.PriorityInteractive))
	}
	b.submit(v2.PrepareHardDelete(removed))
	added := b.insert(5, query)
	check := func() {
		t.Helper()
		live, shadows, _, err := r.SearchLive(t.Context(), ws, query, 5, func(id [16]byte) bool {
			return id == retired
		}, 1)
		require.NoError(t, err)
		require.Len(t, shadows, 1)
		require.Equal(t, retired, shadows[0].ID)
		require.Equal(t, 1.0, shadows[0].Score)
		require.Len(t, live, 3)
		require.Equal(t, [][16]byte{added, replaced, unchanged}, [][16]byte{live[0].ID, live[1].ID, live[2].ID})
	}
	check()
	r.ResetVault(ws)
	check()
	require.NoError(t, r.RebuildVault(ws))
	check()
}
