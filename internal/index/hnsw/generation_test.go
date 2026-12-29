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

	"github.com/cockroachdb/pebble"
)

func TestGenerationBoundaryAndBudget(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	reg := NewRegistry(db)
	defer reg.Close()
	var ws [8]byte
	reg.SetMaxBytes(200000)
	for i := range 1025 {
		var id [16]byte
		binary.BigEndian.PutUint32(id[12:], uint32(i))
		if err := reg.Insert(t.Context(), ws, id, []float32{1, 0}); err != nil {
			t.Fatal(err)
		}
		if i == 1023 && reg.RebuildStatus(ws) != nil {
			t.Fatal("1024 vectors should not trigger a graph")
		}
	}
	reg.WaitRepairs()
	if s := reg.RebuildStatus(ws); s == nil || s.State != "deferred" {
		t.Fatalf("expected deferred build: %+v", s)
	}
	got, _, stats, err := reg.SearchLive(t.Context(), ws, []float32{1, 0}, 3, nil, 0)
	if err != nil || !stats.ExactScan || len(got) != 3 || binary.BigEndian.Uint32(got[0].ID[12:]) != 1024 {
		t.Fatalf("deferred search %v %+v %v", got, stats, err)
	}
	if reg.ResidentBytes() > 200000 {
		t.Fatal("over budget")
	}
	reg.SetMaxBytes(0)
	pinned := reg.get(ws).pin()
	if err := reg.RebuildVault(ws); err != nil {
		t.Fatal(err)
	}
	reg.WaitRepairs()
	if s := reg.RebuildStatus(ws); s.State != "done" {
		t.Fatalf("rebuild failed: %+v", s)
	}
	before := reg.ResidentBytes()
	pinned.release()
	if reg.ResidentBytes() >= before {
		t.Fatal("old image not released at last unpin")
	}
	beforeGeneration := reg.get(ws).manifest(db).Generation
	for i := range 64 {
		var id [16]byte
		binary.BigEndian.PutUint32(id[12:], uint32(i))
		if err := reg.Insert(t.Context(), ws, id, []float32{0, 1}); err != nil {
			t.Fatal(err)
		}
		if i == 62 && reg.get(ws).manifest(db).Generation != beforeGeneration {
			t.Fatal("premature rebuild")
		}
	}
	reg.WaitRepairs()
	if reg.get(ws).manifest(db).Generation != beforeGeneration+1 {
		t.Fatal("64 changes did not rotate the generation")
	}
	reg.ResetVault(ws)
	if n := reg.ResidentBytes(); n != 0 {
		t.Fatalf("leaked %d resident bytes", n)
	}
}

func TestOverlayReplacementDeletionAndRetirement(t *testing.T) {
	ws := [8]byte{99}
	reg, db, c, gate := repairAt(t, "chunks", ws)
	defer reg.Close()
	idx := reg.get(ws)
	q := make([]float32, c.dim)
	q[0] = 1
	replaced, removed, retired := c.ids[0], c.ids[1], c.ids[2]
	added := [16]byte{255, 255}
	for _, id := range [][16]byte{replaced, retired, added} {
		if err := reg.Insert(t.Context(), ws, id, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.DeleteVector(removed); err != nil {
		t.Fatal(err)
	}
	check := func(reg *Registry) {
		t.Helper()
		live, shadow, _, err := reg.SearchLive(t.Context(), ws, q, len(c.ids), func(id [16]byte) bool { return id == retired }, 1)
		if err != nil || len(live) != len(c.ids)-1 || len(shadow) != 1 || shadow[0].ID != retired || shadow[0].Score != 1 {
			t.Fatalf("live=%d shadows=%v err=%v", len(live), shadow, err)
		}
		if live[0].ID != added || live[1].ID != replaced {
			t.Fatalf("wrong merged ranking %v", live[:2])
		}
		seen := map[[16]byte]bool{}
		for _, v := range live {
			if v.ID == removed || v.ID == retired || seen[v.ID] {
				t.Fatalf("deleted, retired or repeated hit %x", v.ID)
			}
			seen[v.ID] = true
		}
	}
	close(gate.release)
	reg.WaitRepairs()
	check(reg)
	next := graphRegistry(db)
	defer next.Close()
	check(next)
	next.WaitRepairs()
	check(next)
}

func TestCorruptChunkFallsBackToSource(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	ws := [8]byte{91}
	c := makeCorpus("uniform", 32, 250, 33)
	orig := buildCorpus(t, c, db, ws, nil)
	m := orig.manifest(db)
	key := orig.chunkKey(m.Generation, 0)
	raw, closer, err := db.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	bad := slices.Clone(raw)
	closer.Close()
	bad[80] ^= 1
	if err := db.Set(key, bad, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	re := graphIndex(db, ws)
	if err := re.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	if re.manifest(db).Generation <= m.Generation || sameStructure(orig, re) != 0 {
		t.Fatal("corrupt graph not replaced from vectors")
	}
}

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

func TestMeasureGeneration(t *testing.T) {
	if os.Getenv("HNSW_HARNESS") == "" {
		t.Skip("set HNSW_HARNESS=1")
	}

	for _, shape := range []string{"topics", "uniform"} {
		t.Run(shape, func(t *testing.T) {
			c := makeCorpus(shape, 2560, 651, 13)
			qs := makeQueries(c, 100, 5)
			db, err := pebble.Open(t.TempDir(), &pebble.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			reg := NewRegistry(db)
			defer reg.Close()
			ws := [8]byte{13}
			ctx := t.Context()
			for i, id := range c.ids {
				if err := reg.Insert(ctx, ws, id, c.vecs[i]); err != nil {
					t.Fatal(err)
				}
			}
			idx := reg.get(ws)
			var oracle [][][16]byte
			for _, q := range qs {
				oracle = append(oracle, exactOracle(c, q.q))
			}
			measure := func(exact bool) {
				var recall float64
				var times []time.Duration
				for i, q := range qs {
					start := time.Now()
					got, _, stats, err := reg.SearchLive(ctx, ws, q.q, 10, nil, 0)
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
			measure(true)
			idx.forceGraph = true
			var swap time.Time
			var elapsed, read, write time.Duration
			var wg sync.WaitGroup
			idx.hook = func(stage string) {
				switch stage {
				case "committed":
					ready := make(chan struct{}, 2)
					wg.Add(2)
					go func() {
						defer wg.Done()
						start := time.Now()
						ready <- struct{}{}
						hits, err := reg.Search(ctx, ws, qs[0].q, 10)
						read = time.Since(start)
						if err != nil || len(hits) != 10 {
							t.Errorf("concurrent search %v", err)
						}
					}()
					go func() {
						defer wg.Done()
						start := time.Now()
						ready <- struct{}{}
						err := reg.Insert(ctx, ws, c.ids[0], c.vecs[0])
						write = time.Since(start)
						if err != nil {
							t.Error(err)
						}
					}()
					<-ready
					<-ready
					swap = time.Now()
				case "published":
					elapsed = time.Since(swap)
				}
			}
			start := time.Now()
			if err := reg.RebuildVault(ws); err != nil {
				t.Fatal(err)
			}
			reg.WaitRepairs()
			buildTime := time.Since(start)
			wg.Wait()
			if s := reg.RebuildStatus(ws); s.State != "done" {
				t.Fatalf("%+v", s)
			}
			t.Logf("offline build including sync=%v publication=%v concurrent Search=%v Insert=%v", buildTime, elapsed, read, write)
			measure(false)
		})
	}
}

func TestChunkBoundariesAndRestart(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	ws := [8]byte{8}
	idx := New(db, ws)
	const n = 8000
	g := &GraphImage{ids: make([][16]byte, n), dim: 1, slab: make([]float32, n)}
	for i := range g.ids {
		binary.BigEndian.PutUint32(g.ids[i][12:], uint32(i))
		g.slab[i] = 1
		if err := idx.StoreVector(g.ids[i], g.vector(uint32(i))); err != nil {
			t.Fatal(err)
		}
	}
	g.allocateLayers(Params{Space: ws})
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
	if err := idx.persistGraph(t.Context(), g); err != nil {
		t.Fatal(err)
	}
	m := idx.manifest(db)
	if m.Chunks < 2 {
		t.Fatal("expected multiple chunks")
	}
	for i := range m.Chunks {
		buf, c, err := db.Get(idx.chunkKey(m.Generation, i))
		if err != nil {
			t.Fatal(err)
		}
		size := len(buf)
		c.Close()
		if size > 1<<20 {
			t.Fatalf("chunk %d has %d bytes", i, size)
		}
	}
	reader := New(db, ws)
	if _, err := reader.load(); err != nil {
		t.Fatal(err)
	}
	if reader.needsBuild() || !slices.Equal(reader.base.Load().edges, g.edges) {
		t.Fatal("multi-chunk image did not round-trip")
	}
	ctx, cancel := context.WithCancel(t.Context())
	idx.hook = func(stage string) {
		if stage == "chunks" {
			cancel()
		}
	}
	if err := idx.persistGraph(ctx, g); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled persist: %v", err)
	}
	idx.hook = nil
	for _, id := range g.ids[100:] {
		if err := idx.DeleteVector(id); err != nil {
			t.Fatal(err)
		}
	}
	small := graphIndex(db, ws)
	defer small.Close()
	if err := small.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	next := small.manifest(db)
	if next.Chunks != 1 || next.Generation != m.Generation+1 {
		t.Fatalf("replacement manifest %+v", next)
	}
	for k := range graphKeys(t, db, ws) {
		if k != string(idx.cacheKey(2)) && k != string(idx.chunkKey(next.Generation, 0)) {
			t.Fatalf("orphan key %x", k)
		}
	}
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

func TestSharedBudgetFallsBackToDisk(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	budget := &MemoryBudget{}
	reg := NewRegistryWithBudget(db, 0, 0, budget)
	defer reg.Close()
	reg.SetMaxBytes(100)
	ws := [8]byte{1}
	id := [16]byte{2}
	if err := reg.Insert(t.Context(), ws, [16]byte{1}, []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Insert(t.Context(), ws, id, []float32{0, 1}); err != nil {
		t.Fatal(err)
	}
	next := NewRegistryWithBudget(db, 0, 0, budget)
	defer next.Close()
	for _, r := range []*Registry{reg, next} {
		got, err := r.Search(t.Context(), ws, []float32{0, 1}, 1)
		if err != nil || len(got) != 1 || got[0].ID != id {
			t.Fatalf("disk result %v %v", got, err)
		}
		if s := r.RebuildStatus(ws); s == nil || s.State != "deferred" || r.ResidentBytes() > 100 {
			t.Fatalf("bad budget status %+v bytes=%d", s, r.ResidentBytes())
		}
		r.TombstoneNode(ws, id)
		got, err = r.Search(t.Context(), ws, []float32{0, 1}, 2)
		if err != nil || len(got) != 1 || got[0].ID == id {
			t.Fatalf("disk tombstone %v %v", got, err)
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
