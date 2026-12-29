package hnsw

import (
	"encoding/binary"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func TestSmallVaultCompactsAfterPinnedWrites(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	reg := NewRegistry(db)
	defer reg.Close()
	ws := [8]byte{13}
	c := makeCorpus("uniform", 16, 50, 23)
	insert := func(id [16]byte, v []float32) {
		t.Helper()
		if err := reg.Insert(t.Context(), ws, id, v); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range c.ids {
		insert(id, c.vecs[i])
	}
	idx := reg.get(ws)
	q := make([]float32, c.dim)
	q[0] = 1
	pinned := idx.pin()
	insert(c.ids[0], q)
	err := idx.DeleteVector(c.ids[1])
	pinned.release()
	if err != nil {
		t.Fatal(err)
	}
	before := reg.ResidentBytes()
	for i := range 2000 {
		id := [16]byte{255}
		binary.BigEndian.PutUint32(id[12:], uint32(i))
		insert(id, q)
		if err := idx.DeleteVector(id); err != nil {
			t.Fatal(err)
		}
	}
	reg.WaitRepairs()
	if idx.delta.size > 2 || reg.ResidentBytes() > before {
		t.Errorf("after churn: %d changes, %d bytes (was %d)", idx.delta.size, reg.ResidentBytes(), before)
	}
	idx.deleted.Range(func(k, v any) bool { t.Errorf("retained deleted ID %x", k); return false })
	if err := reg.RebuildVault(ws); err != nil {
		t.Fatal(err)
	}
	reg.WaitRepairs()
	checkFlat(t, idx, 49)
	if s := reg.RebuildStatus(ws); s.State != "done" || s.Done != 49 || s.Total != 49 {
		t.Fatalf("compaction status %+v", s)
	}
	got, err := reg.Search(t.Context(), ws, q, 50)
	if err != nil || len(got) != 49 || got[0].ID != c.ids[0] || got[0].Score != 1 {
		t.Fatalf("updated ranking %v: %v", got, err)
	}
}

func checkFlat(t *testing.T, idx *Index, n int) {
	t.Helper()
	g := idx.base.Load()
	if idx.Len() != n || len(g.ids) != n || len(g.levels) != 0 || idx.delta.size != 0 {
		t.Fatalf("live=%d base=%d levels=%d changes=%d", idx.Len(), len(g.ids), len(g.levels), idx.delta.size)
	}
}

func TestShrinkReclaimsGraph(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	ws := [8]byte{12}
	c := makeCorpus("uniform", 16, 1050, 123)
	idx := persistCorpus(t, c, db, ws, false)
	defer idx.Close()
	idx.forceGraph = false
	for _, id := range c.ids[500:] {
		if err := idx.DeleteVector(id); err != nil {
			t.Fatal(err)
		}
	}
	idx.waitRepair()
	checkFlat(t, idx, 500)
}

func TestNonFiniteVectors(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	reg := NewRegistry(db)
	defer reg.Close()
	ws := [8]byte{22}
	q := []float32{1, 0}
	if err := reg.Insert(t.Context(), ws, [16]byte{9}, q); err != nil {
		t.Fatal(err)
	}
	for i, x := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		id := [16]byte{byte(i)}
		v := []float32{float32(x), 1}
		if err := reg.get(ws).Insert(id, v); err == nil {
			t.Errorf("direct insert accepted %v", x)
		}
		if err := reg.Insert(t.Context(), ws, id, v); err == nil {
			t.Errorf("insert accepted %v", x)
		}
		if _, err := Build(t.Context(), VectorSnapshot{Vectors: map[[16]byte][]float32{id: v}}, Params{}); err == nil {
			t.Errorf("build accepted %v", x)
		}
		if _, err := reg.Search(t.Context(), ws, v, 1); err == nil {
			t.Errorf("search accepted %v", x)
		}
		if _, _, _, err := reg.SearchLive(t.Context(), ws, v, 1, nil, 0); err == nil {
			t.Errorf("live search accepted %v", x)
		}
		if err := db.Set(keys.HNSWNodeKey(ws, id, 0xff), encodeVector(v), pebble.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	idx := graphIndex(db, ws)
	defer idx.Close()
	if err := idx.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	got, err := idx.Search(t.Context(), q, 4)
	if err != nil || len(got) != 4 || got[0].Score != 1 || got[0].ID != ([16]byte{9}) {
		t.Fatalf("ranking %v: %v", got, err)
	}
	for _, v := range got[1:] {
		if v.Score != 0 {
			t.Errorf("corrupt score %v", v)
		}
	}
}

func TestDiskCountsAndRecovery(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	ws := [8]byte{18}
	c := makeCorpus("uniform", 16, 120, 23)
	orig := persistCorpus(t, c, db, ws, false)
	orig.Close()
	reg := graphRegistry(db)
	defer reg.Close()
	reg.SetMaxBytes(1)
	check := func(n int) {
		t.Helper()
		count := reg.VaultVectors(ws)
		s := reg.RebuildStatus(ws)
		if count != n || reg.TotalVectors() != n || reg.VaultVectorBytes(ws) != int64(n*c.dim*4) || s == nil || s.Vectors != n {
			t.Errorf("want %d, got %d vectors, %d bytes, status %+v", n, count, reg.VaultVectorBytes(ws), s)
		}
	}
	check(120)
	idx := reg.get(ws)
	reg.TombstoneNode(ws, c.ids[1])
	reg.TombstoneNode(ws, c.ids[1])
	check(119)
	for _, id := range [][16]byte{c.ids[2], c.ids[2], {99}, {99}} {
		if err := reg.Insert(t.Context(), ws, id, c.vecs[3]); err != nil {
			t.Fatal(err)
		}
	}
	check(120)
	for range 2 {
		if err := idx.DeleteVector(c.ids[4]); err != nil {
			t.Fatal(err)
		}
	}
	check(119)
	reg.SetMaxBytes(4 << 20)
	if err := reg.RebuildVault(ws); err != nil {
		t.Fatal(err)
	}
	reg.WaitRepairs()
	check(119)
	got, _, stats, err := reg.SearchLive(t.Context(), ws, c.vecs[1], 10, nil, 0)
	if s := reg.RebuildStatus(ws); err != nil || s == nil || s.State != "done" || stats.ExactScan || idx.diskOnly || len(got) != 10 || got[0].ID == c.ids[1] {
		t.Fatalf("status %+v stats %+v hits %v error %v", s, stats, got, err)
	}
}

func TestInsertDuringTightRebuild(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	ws := [8]byte{23}
	c := makeCorpus("uniform", 16, 120, 23)
	persistCorpus(t, c, db, ws, false).Close()
	reg := graphRegistry(db)
	defer reg.Close()
	gate := newStageGate("built")
	reg.repairHook = gate.hook
	if err := reg.RebuildVault(ws); err != nil {
		t.Fatal(err)
	}
	gate.wait(t)
	idx := reg.get(ws)
	before := idx.manifest(db).Generation
	reg.SetMaxBytes(reg.ResidentBytes())
	id := [16]byte{255, 255}
	q := make([]float32, c.dim)
	q[0] = 1
	inserted := make(chan error, 1)
	go func() { inserted <- reg.Insert(t.Context(), ws, id, q) }()
	select {
	case <-idx.repair.ctx.Done():
		close(gate.release)
		if err := <-inserted; err != nil {
			t.Fatal(err)
		}
	case err := <-inserted:
		close(gate.release)
		t.Fatalf("insert returned without cancelling optional rebuild: %v", err)
	case <-time.After(watchdog):
		close(gate.release)
		<-inserted
		t.Fatal("insert blocked on optional rebuild")
	}
	reg.WaitRepairs()
	got, _, stats, err := reg.SearchLive(t.Context(), ws, q, 1, nil, 0)
	if s := reg.RebuildStatus(ws); s.State != "cancelled" || idx.manifest(db).Generation != before || stats.ExactScan || err != nil || len(got) != 1 || got[0].ID != id {
		t.Fatalf("status=%+v stats=%+v hits=%v error=%v", s, stats, got, err)
	}
}

func TestInsertAcrossSiblingPublication(t *testing.T) {
	for _, timing := range []string{"before", "after"} {
		t.Run(timing, func(t *testing.T) {
			ws, sibling := [8]byte{26}, [8]byte{27}
			reg, db, c, gate := repairAt(t, "built", ws)
			defer reg.Close()
			other := NewRegistryWithBudget(db, 0, 0, reg.budget)
			defer other.Close()
			attempted := make(chan struct{})
			signal := sync.OnceFunc(func() { close(attempted) })
			other.repairHook = func(_ [8]byte, stage string) {
				if stage == "reload" {
					signal()
				}
			}
			publish := sync.OnceFunc(func() {
				close(gate.release)
				reg.WaitRepairs()
			})
			defer publish()
			if err := other.Insert(t.Context(), sibling, c.ids[0], c.vecs[0]); err != nil {
				t.Fatal(err)
			}
			reg.SetMaxBytes(reg.ResidentBytes())
			id := [16]byte{255, 255}
			var once sync.Once
			_, _, _, err := reg.SearchLive(t.Context(), ws, c.vecs[0], 1, func([16]byte) bool {
				once.Do(func() {
					if timing == "after" {
						publish()
					}
					if err := other.Insert(t.Context(), sibling, id, c.vecs[1]); err != nil {
						t.Fatal(err)
					}
					publish()
					select {
					case <-attempted:
					case <-time.After(watchdog):
						t.Fatal("no recovery attempt while the old image was pinned")
					}
					if s := other.RebuildStatus(sibling); s.State != "deferred" {
						t.Fatalf("expected deferred recovery while the search pins the old image: %+v", s)
					}
				})
				return false
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			other.WaitRepairs()
			checkFlat(t, other.get(sibling), 2)
			got, err := other.Search(t.Context(), sibling, c.vecs[1], 1)
			if err != nil || len(got) != 1 || got[0].ID != id {
				t.Fatalf("hits=%v error=%v", got, err)
			}
		})
	}
}

func TestInsertAfterReload(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	reg := NewRegistry(db)
	defer reg.Close()
	ws := [8]byte{32}
	gate := newStageGate("reload")
	pause := sync.OnceFunc(func() { gate.hook(ws, "reload") })
	reg.repairHook = func(_ [8]byte, stage string) {
		if stage == "reload" {
			pause()
		}
	}
	reg.SetMaxBytes(1)
	if err := reg.Insert(t.Context(), ws, [16]byte{1}, []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	reg.SetMaxBytes(0)
	if err := reg.RebuildVault(ws); err != nil {
		t.Fatal(err)
	}
	gate.wait(t)
	idx := reg.get(ws)
	pinned := idx.pin()
	reg.SetMaxBytes(reg.ResidentBytes())
	err := reg.Insert(t.Context(), ws, [16]byte{2}, []float32{0, 1})
	reg.SetMaxBytes(0)
	pinned.release()
	close(gate.release)
	if err != nil {
		t.Fatal(err)
	}
	reg.WaitRepairs()
	checkFlat(t, idx, 2)
}

func TestRestoreGraphAfterSiblingRebuild(t *testing.T) {
	reg, db, _, gate := repairAt(t, "built", [8]byte{28})
	defer reg.Close()
	publish := sync.OnceFunc(func() { close(gate.release) })
	defer publish()
	ws := [8]byte{30}
	c := makeCorpus("uniform", 16, 120, 23)
	persistCorpus(t, c, db, ws, false).Close()
	other := NewRegistryWithBudget(db, 0, 0, reg.budget)
	other.forceGraph = true
	defer other.Close()
	other.VaultVectors(ws)
	limit := reg.ResidentBytes()
	reg.SetMaxBytes(limit)
	id := [16]byte{255, 255}
	q := make([]float32, c.dim)
	q[0] = 1
	err := other.Insert(t.Context(), ws, id, q)
	publish()
	if err != nil {
		t.Fatal(err)
	}
	reg.WaitRepairs()
	other.WaitRepairs()
	got, _, stats, err := other.SearchLive(t.Context(), ws, q, 1, nil, 0)
	if limit >= stagingBytes(121, c.dim) || reg.ResidentBytes() > limit || stats.ExactScan || err != nil || len(got) != 1 || got[0].ID != id {
		t.Fatalf("limit=%d status=%+v stats=%+v hits=%v error=%v", limit, other.RebuildStatus(ws), stats, got, err)
	}
}

func TestColdLoadDuringSiblingRebuild(t *testing.T) {
	for _, blocked := range []string{"flat", "graph"} {
		t.Run(blocked, func(t *testing.T) {
			reg, db, _, gate := repairAt(t, "built", [8]byte{33})
			defer reg.Close()
			publish := sync.OnceFunc(func() { close(gate.release) })
			defer publish()
			ws := [8]byte{34}
			c := makeCorpus("uniform", 16, 120, 23)
			persistCorpus(t, c, db, ws, false).Close()
			limit := reg.ResidentBytes()
			if blocked == "graph" {
				limit += flatBytes(len(c.ids), c.dim)
			}
			reg.SetMaxBytes(limit)
			if n := reg.VaultVectors(ws); n != len(c.ids) {
				t.Fatalf("loaded %d vectors, want %d", n, len(c.ids))
			}
			publish()
			reg.WaitRepairs()
			got, _, stats, err := reg.SearchLive(t.Context(), ws, c.vecs[0], 1, nil, 0)
			if limit >= stagingBytes(len(c.ids), c.dim) || reg.ResidentBytes() > limit || stats.ExactScan || err != nil || len(got) != 1 || got[0].ID != c.ids[0] {
				t.Fatalf("limit=%d status=%+v stats=%+v hits=%v error=%v", limit, reg.RebuildStatus(ws), stats, got, err)
			}
		})
	}
}

func TestLoadFromPebbleWaitsForSiblingRebuild(t *testing.T) {
	reg, db, _, gate := repairAt(t, "built", [8]byte{38})
	defer reg.Close()
	publish := sync.OnceFunc(func() { close(gate.release) })
	defer publish()
	ws := [8]byte{39}
	c := makeCorpus("uniform", 16, 120, 23)
	persistCorpus(t, c, db, ws, false).Close()
	idx := graphIndex(db, ws)
	defer idx.Close()
	idx.budget = reg.budget
	idx.hook = func(stage string) {
		if stage == "reload" {
			publish()
		}
	}
	reg.SetMaxBytes(reg.ResidentBytes())
	if err := idx.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	got, _, stats, err := idx.SearchLive(t.Context(), c.vecs[0], 1, nil, 0)
	if stats.ExactScan || err != nil || len(got) != 1 || got[0].ID != c.ids[0] {
		t.Fatalf("status=%+v stats=%+v hits=%v error=%v", idx.RebuildStatus(), stats, got, err)
	}
}

func TestInsertDuringGraphRestore(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	ws, sibling := [8]byte{35}, [8]byte{36}
	c := makeCorpus("uniform", 16, 120, 23)
	persistCorpus(t, c, db, ws, false).Close()
	reg := graphRegistry(db)
	defer reg.Close()
	other := NewRegistryWithBudget(db, 0, 0, reg.budget)
	defer other.Close()
	if err := other.Insert(t.Context(), sibling, c.ids[0], c.vecs[0]); err != nil {
		t.Fatal(err)
	}
	reg.repairHook = func(_ [8]byte, stage string) {
		if stage == "restore" {
			reg.SetMaxBytes(reg.ResidentBytes())
			if err := other.Insert(t.Context(), sibling, c.ids[1], c.vecs[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	reg.VaultVectors(ws)
	other.WaitRepairs()
	checkFlat(t, other.get(sibling), 2)
	got, err := other.Search(t.Context(), sibling, c.vecs[1], 1)
	if err != nil || len(got) != 1 || got[0].ID != c.ids[1] {
		t.Fatalf("hits=%v error=%v", got, err)
	}
}

func TestUpdateWhenSearchUnpinsAtBudget(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	reg := NewRegistry(db)
	defer reg.Close()
	ws, id := [8]byte{37}, [16]byte{1}
	gate := newStageGate("growth-blocked")
	reg.repairHook = gate.hook
	if err := reg.Insert(t.Context(), ws, id, []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	reg.SetMaxBytes(reg.ResidentBytes())
	q := []float32{0, 1}
	var writer sync.WaitGroup
	got, _, _, err := reg.SearchLive(t.Context(), ws, q, 1, func([16]byte) bool {
		writer.Go(func() {
			if err := reg.Insert(t.Context(), ws, id, q); err != nil {
				t.Error(err)
			}
		})
		select {
		case <-gate.reached:
		case <-time.After(watchdog):
			t.Error("update never reached budget limit")
		}
		return false
	}, 0)
	close(gate.release)
	writer.Wait()
	reg.WaitRepairs()
	if err != nil || len(got) != 1 || got[0].Score != 0 {
		t.Fatalf("pinned search hits=%v error=%v", got, err)
	}
	if s := reg.RebuildStatus(ws); s != nil {
		t.Fatalf("expected in-place replacement, got %+v", s)
	}
	checkFlat(t, reg.get(ws), 1)
	got, err = reg.Search(t.Context(), ws, q, 1)
	if err != nil || len(got) != 1 || got[0].ID != id || got[0].Score != 1 {
		t.Fatalf("updated hits=%v error=%v", got, err)
	}
}

func TestPersistedGraphLoadBudget(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	ws := [8]byte{25}
	c := makeCorpus("uniform", 384, 2000, 23)
	orig := persistCorpus(t, c, db, ws, false)
	orig.Close()
	for _, ef := range []int{0, EfConstruction} {
		reg := NewRegistryWithEfConstruction(db, ef)
		reg.SetMaxBytes(12 << 20)
		n := reg.VaultVectors(ws)
		reg.WaitRepairs()
		if s := reg.RebuildStatus(ws); n != 2000 || s != nil || reg.ResidentBytes() > 12<<20 || len(reg.get(ws).base.Load().levels) != 2000 {
			t.Errorf("ef=%d n=%d status=%+v bytes=%d", ef, n, s, reg.ResidentBytes())
		}
		reg.Close()
	}
}

func TestChangedNeighborsAreNotRetired(t *testing.T) {
	c := makeCorpus("uniform", 16, 2000, 44)
	idx := buildCorpus(t, c, nil, [8]byte{31}, nil)
	defer idx.Close()
	q := make([]float32, c.dim)
	q[0] = 1
	neighbors, err := idx.Search(t.Context(), q, 60)
	if err != nil || len(neighbors) != 60 {
		t.Fatalf("neighbors=%d: %v", len(neighbors), err)
	}
	for _, h := range neighbors {
		idx.Insert(h.ID, q)
	}
	got, _, stats, err := idx.SearchLive(t.Context(), q, 10, nil, 0)
	if err != nil || len(got) != 10 || stats.RetiredExpanded != 0 || stats.ExactScan {
		t.Fatalf("hits=%d stats=%+v: %v", len(got), stats, err)
	}
	for _, h := range got {
		if h.Score != 1 {
			t.Errorf("stale score %v", h)
		}
	}
}

func TestLoadCleansLegacyLayers(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	ws := [8]byte{29}
	idx := graphIndex(db, ws)
	defer idx.Close()
	for i := range 400 {
		id := [16]byte{1, byte(i >> 8), byte(i)}
		if err := idx.StoreVector(id, []float32{1, float32(i)}); err != nil {
			t.Fatal(err)
		}
		for l := range 3 {
			if err := db.Set(keys.HNSWNodeKey(ws, id, byte(l)), []byte{0, 0}, pebble.NoSync); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := idx.LoadFromPebble(); err != nil {
		t.Fatal(err)
	}
	for k := range graphKeys(t, db, ws) {
		if len(k) == 26 {
			t.Fatalf("obsolete layer %x", k)
		}
	}
	re := graphIndex(db, ws)
	defer re.Close()
	if err := re.LoadFromPebble(); err != nil || re.Len() != 400 || re.RebuildStatus() != nil {
		t.Fatalf("lost vectors or generation: n=%d status=%v err=%v", re.Len(), re.RebuildStatus(), err)
	}
}

func TestDotRejectsShortSlice(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("dot read past slice length")
		}
	}()
	dot(make([]float32, 8), make([]float32, 7, 8))
}
