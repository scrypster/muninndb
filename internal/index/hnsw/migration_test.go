package hnsw

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

// watchdog is a FAILURE DETECTOR, never a timing assertion: it turns a hang
// (the defect) into a failure instead of a stuck test binary. Every wait it
// bounds is event-driven (a stage hook closing a channel, a context being
// cancelled), so it only has to be longer than any real repair. It was 20s,
// and a full repair of the 400-vector fixture under -race -cover on a 4-vCPU
// runner took 15-27s: the guard tests failed with "repair never reached stage"
// while the repair was still making progress. Two minutes still ends a real
// hang well inside the package's 300s timeout.
const watchdog = 2 * time.Minute

// oldRuleFixture is a corpus the old (nearest-only) rule islands on every
// seed and vault measured: 320 topic vectors plus one cluster of 80
// near-identical ones, dim 64 (old-rule graphs: 120–339 closed nodes; new
// rule: 0). Small, because the migration tests build it many times and CI
// runs them under -race.
func oldRuleFixture(seed int64) *corpus { return makeCorpus("dup80", 64, 400, seed) }

func persistCorpus(t *testing.T, c *corpus, db *pebble.DB, ws [8]byte, legacy bool) *Index {
	t.Helper()
	return buildCorpus(t, c, db, ws, func(idx *Index) { idx.legacy = legacy })
}

func graphKeys(t *testing.T, db *pebble.DB, ws [8]byte) map[string][]byte {
	t.Helper()
	lo := append([]byte{0x07}, ws[:]...)
	wsPlus, err := keys.IncrementWSPrefix(ws)
	if err != nil {
		t.Fatal(err)
	}
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: append([]byte{0x07}, wsPlus[:]...)})
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	out := map[string][]byte{}
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) >= 26 && k[25] == 0xFF {
			continue
		}
		out[string(k)] = append([]byte(nil), it.Value()...)
	}
	return out
}

func sameGraphKeys(a, b map[string][]byte) (missing, extra, changed int) {
	for k, v := range a {
		w, ok := b[k]
		if !ok {
			missing++
		} else if !bytes.Equal(v, w) {
			changed++
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			extra++
		}
	}
	return
}

func sameStructure(a, b *Index) int {
	x, y := a.base.Load(), b.base.Load()
	if x.entry != y.entry || !slices.Equal(x.ids, y.ids) || !slices.Equal(x.levels, y.levels) {
		return max(len(x.ids), len(y.ids))
	}
	differ := 0
	for i, level := range x.levels {
		for l := 0; l <= int(level); l++ {
			if !slices.Equal(x.neighbors(uint32(i), l), y.neighbors(uint32(i), l)) {
				differ++
				break
			}
		}
	}
	return differ
}

// stageGate blocks a repair at one named stage until released, and reports
// when the repair reached it.
type stageGate struct {
	stage   string
	reached chan struct{}
	release chan struct{}
}

func newStageGate(stage string) *stageGate {
	return &stageGate{stage: stage, reached: make(chan struct{}), release: make(chan struct{})}
}

func (g *stageGate) hook(_ [8]byte, stage string) {
	if stage == g.stage {
		close(g.reached)
		<-g.release
	}
}

func (g *stageGate) wait(t *testing.T) {
	t.Helper()
	select {
	case <-g.reached:
	case <-time.After(watchdog):
		t.Fatal("repair never reached stage " + g.stage)
	}
}

func searchAll(t *testing.T, reg *Registry, ws [8]byte, qs []query, k int) [][][16]byte {
	t.Helper()
	out := make([][][16]byte, len(qs))
	for i, q := range qs {
		r, err := reg.Search(context.Background(), ws, q.q, k)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range r {
			out[i] = append(out[i], x.ID)
		}
	}
	return out
}

func countSame(a, b [][][16]byte) int {
	n := 0
	for i := range a {
		if sameIDs(a[i], b[i]) {
			n++
		}
	}
	return n
}

func meanRecall(c *corpus, qs []query, got [][][16]byte) float64 {
	sum := 0.0
	for i, q := range qs {
		want, _ := exactTopK(c, q.q, 10, nil)
		var g []ScoredID
		for _, id := range got[i] {
			g = append(g, ScoredID{ID: id})
		}
		sum += recallStrict(g, want)
	}
	return sum / float64(len(qs))
}

func TestMigration_ExactUntilGenerationPublishedOnce(t *testing.T) {
	// Hermetic (its own seeded corpus, store and index; no package state), so it
	// runs in parallel and its -race cost overlaps the package's other heavy tests.
	t.Parallel()
	for _, tc := range []struct {
		name string
		seed int64
		want string
	}{
		{"seed-3", 3, "full"},
		{"seed-7", 7, "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := oldRuleFixture(tc.seed)
			qs := makeQueries(c, 100, 21)
			db := memPebble(t)
			defer db.Close()
			var ws [8]byte
			copy(ws[:], "MIGRATE1")
			persistCorpus(t, c, db, ws, true)
			before := graphKeys(t, db, ws)

			probe := graphIndex(db, ws)
			_, err := probe.load()
			if err != nil {
				t.Fatal(err)
			}
			if !probe.needsBuild() {
				t.Fatal("legacy generation accepted")
			}
			var oldAnswers [][][16]byte
			for _, q := range qs {
				oldAnswers = append(oldAnswers, topIDs(t, probe, q.q, 10))
			}

			gate := newStageGate("built")
			reg := graphRegistry(db)
			reg.repairHook = gate.hook
			first := searchAll(t, reg, ws, qs, 10)
			gate.wait(t)
			during := searchAll(t, reg, ws, qs, 10)
			if s := reg.RebuildStatus(ws); s == nil || s.State != "running" || s.Kind != tc.want {
				t.Errorf("status during repair = %+v, want running %s", s, tc.want)
			}
			if n := countSame(oldAnswers, first); n != len(qs) {
				t.Errorf("before the swap, %d of %d answers equal the loaded graph's", n, len(qs))
			}
			if n := countSame(first, during); n != len(qs) {
				t.Errorf("while the repair ran, %d of %d repeated searches were identical", n, len(qs))
			}
			close(gate.release)
			reg.WaitRepairs()
			if s := reg.RebuildStatus(ws); s == nil || s.State != "done" {
				t.Fatalf("status after repair = %+v, want done", s)
			}
			idx := reg.get(ws)
			if n := closedAgainstEntry(idx); n != 0 {
				t.Errorf("%d closed nodes after the repair", n)
			}
			after := searchAll(t, reg, ws, qs, 10)
			rOld, rNew := meanRecall(c, qs, first), meanRecall(c, qs, after)
			t.Logf("recall@10 against exact: exact fallback %.3f, repaired %.3f", rOld, rNew)
			if rNew < 0.95 {
				t.Errorf("repaired graph recall@10 %.3f < 0.95", rNew)
			}
			if _, _, changed := sameGraphKeys(before, graphKeys(t, db, ws)); changed == 0 {
				t.Error("repair swapped in memory but persisted nothing")
			}
			defer reg.Close()

			// Next start: the persisted graph IS the repaired one.
			reg2 := graphRegistry(db)
			again := searchAll(t, reg2, ws, qs, 10)
			reg2.WaitRepairs()
			if s := reg2.RebuildStatus(ws); s != nil {
				t.Errorf("second load started a repair (%+v): the repair did not persist a healthy graph", s)
			}
			if d := sameStructure(idx, reg2.get(ws)); d != 0 {
				t.Errorf("reloaded graph differs from the swapped-in graph at %d nodes (stale or missing lists)", d)
			}
			if n := countSame(after, again); n != len(qs) {
				t.Errorf("after a restart %d of %d answers equal the repaired graph's", n, len(qs))
			}
			reg2.Close()
		})
	}
}

// TestMigration_OldRuleBootLoopEnds: the trunk rebuilt an islanded vault with
// the same rule on every load, re-creating the islands each time. One repair
// must end it.
func TestMigration_OldRuleBootLoopEnds(t *testing.T) {
	c := oldRuleFixture(3)
	db := memPebble(t)
	defer db.Close()
	var ws [8]byte
	copy(ws[:], "BOOTLOOP")
	persistCorpus(t, c, db, ws, true)
	for boot := 1; boot <= 3; boot++ {
		idx := graphIndex(db, ws)
		if err := idx.LoadFromPebble(); err != nil {
			t.Fatal(err)
		}
		if (idx.RebuildStatus() != nil) != (boot == 1) {
			t.Errorf("boot %d: unexpected repair status %+v", boot, idx.RebuildStatus())
		}
		if closedAgainstEntry(idx) != 0 || reachableCount(idx) != len(c.vecs) {
			t.Fatal("disconnected graph after restart")
		}
		idx.Close()
	}
}

func TestMigration_CancelledRepairWritesNothing(t *testing.T) {
	c := oldRuleFixture(7)
	db := memPebble(t)
	defer db.Close()
	var ws [8]byte
	copy(ws[:], "CANCEL01")
	persistCorpus(t, c, db, ws, true)
	before := graphKeys(t, db, ws)

	gate := newStageGate("built")
	reg := graphRegistry(db)
	reg.repairHook = gate.hook
	_ = reg.VaultVectors(ws)
	gate.wait(t)
	// Mid-repair, the scratch graph is fully built: nothing of it may be on
	// disk yet.
	if missing, extra, changed := sameGraphKeys(before, graphKeys(t, db, ws)); missing+extra+changed != 0 {
		t.Errorf("before the commit the persisted graph already differs: %d missing, %d extra, %d changed keys (a crash here would leave a mix)",
			missing, extra, changed)
	}
	// Cancel first — exactly what Close and ResetVault do before waiting —
	// and only then let the repair continue, so it meets the cancellation
	// deterministically instead of racing it to the commit.
	idx := reg.get(ws)
	idx.repair.mu.Lock()
	cancel := idx.repair.cancel
	idx.repair.mu.Unlock()
	cancel()
	close(gate.release)
	stopped := make(chan struct{})
	go func() { reg.Close(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(watchdog):
		t.Fatal("Close did not stop the repair")
	}
	if missing, extra, changed := sameGraphKeys(before, graphKeys(t, db, ws)); missing+extra+changed != 0 {
		t.Errorf("a cancelled repair changed the persisted graph: %d missing, %d extra, %d changed keys", missing, extra, changed)
	}
	if s := reg.RebuildStatus(ws); s == nil || s.State != "cancelled" {
		t.Errorf("status = %+v, want cancelled", s)
	}

	reg2 := graphRegistry(db)
	_ = reg2.VaultVectors(ws)
	reg2.WaitRepairs()
	if s := reg2.RebuildStatus(ws); s == nil || s.State != "done" {
		t.Fatalf("restarted repair status = %+v, want done", s)
	}
	if n := closedAgainstEntry(reg2.get(ws)); n != 0 {
		t.Errorf("%d closed nodes after the restarted repair", n)
	}
	reg2.Close()
}

func TestMigration_InsertsDuringRepairSurvive(t *testing.T) {
	c := oldRuleFixture(7)
	db := memPebble(t)
	defer db.Close()
	var ws [8]byte
	copy(ws[:], "INSERT01")
	persistCorpus(t, c, db, ws, true)

	gate := newStageGate("built")
	reg := graphRegistry(db)
	reg.repairHook = gate.hook
	_ = reg.VaultVectors(ws)
	gate.wait(t)

	r := newRand(99)
	type nv struct {
		id  [16]byte
		vec []float32
	}
	var added []nv
	for i := 0; i < 20; i++ {
		var id [16]byte
		r.Read(id[:])
		v := cNear(r, c.vecs[r.Intn(len(c.vecs))], 0.2)
		if err := reg.Insert(context.Background(), ws, id, v); err != nil {
			t.Fatal(err)
		}
		added = append(added, nv{id, v})
	}
	findable := func(reg *Registry, label string) {
		t.Helper()
		miss := 0
		for _, a := range added {
			res, err := reg.Search(context.Background(), ws, a.vec, 10)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, x := range res {
				found = found || x.ID == a.id
			}
			if !found {
				miss++
			}
		}
		if miss > 0 {
			t.Errorf("%s: %d of %d vectors inserted during the repair not findable by their own vector", label, miss, len(added))
		}
	}
	close(gate.release)
	reg.WaitRepairs()
	findable(reg, "after the swap")
	if n := reg.VaultVectors(ws); n != len(c.vecs)+len(added) {
		t.Errorf("index holds %d vectors after the swap, want %d", n, len(c.vecs)+len(added))
	}
	reg.Close()
	reg2 := graphRegistry(db)
	findable(reg2, "after a restart")
	reg2.WaitRepairs()
	if s := reg2.RebuildStatus(ws); s != nil {
		t.Errorf("restart after the swap started a repair: %+v", s)
	}
	reg2.Close()
}

// TestMigration_RepairDoesNotHoldRegistryLock: while one vault's repair runs,
// another vault's first access (load) and searches proceed.
func TestMigration_RepairDoesNotHoldRegistryLock(t *testing.T) {
	db := memPebble(t)
	defer db.Close()
	var wsOld, wsOther [8]byte
	copy(wsOld[:], "LOCKOLD1")
	copy(wsOther[:], "LOCKNEW1")
	persistCorpus(t, oldRuleFixture(7), db, wsOld, true)
	other := makeCorpus("uniform", 32, 200, 8)
	persistCorpus(t, other, db, wsOther, false)

	gate := newStageGate("built")
	reg := graphRegistry(db)
	reg.repairHook = gate.hook
	go func() { _ = reg.VaultVectors(wsOld) }()
	gate.wait(t)
	got := make(chan int, 1)
	go func() {
		res, _ := reg.Search(context.Background(), wsOther, other.vecs[0], 5)
		got <- len(res)
	}()
	select {
	case n := <-got:
		if n == 0 {
			t.Error("search on the other vault returned nothing")
		}
	case <-time.After(watchdog):
		t.Error("another vault's first search waited for this vault's repair (registry lock held)")
	}
	close(gate.release)
	reg.WaitRepairs()
	reg.Close()
}

func TestFormat_BothRulesRecoverFromAuthoritativeVectors(t *testing.T) {
	c := oldRuleFixture(13)
	for _, legacy := range []bool{true, false} {
		db := memPebble(t)
		ws := [8]byte{3}
		persistCorpus(t, c, db, ws, legacy)
		reader := graphIndex(db, ws)
		reader.legacy = !legacy
		if err := reader.LoadFromPebble(); err != nil {
			t.Fatal(err)
		}
		if s := reader.RebuildStatus(); s == nil || s.State != "done" {
			t.Fatalf("wrong selection arm reused: %+v", s)
		}
		if len(reader.base.Load().ids) != len(c.ids) {
			t.Fatal("lost vectors switching arm")
		}
		reader.Close()
		db.Close()
	}
}

func TestMigration_OrphansRelinkedInBackground(t *testing.T) {
	c := makeCorpus("uniform", 16, 60, 620)
	db := memPebble(t)
	defer db.Close()
	var ws [8]byte
	copy(ws[:], "ORPHANBG")
	persistCorpus(t, c, db, ws, false)
	probe := graphIndex(db, ws)
	if _, err := probe.load(); err != nil {
		t.Fatal(err)
	}
	victims := map[[16]byte]bool{}
	for _, id := range c.ids {
		if g := probe.base.Load(); len(victims) < 3 && g.slots[id] != g.entry && g.levels[g.slots[id]] == 0 {
			victims[id] = true
		}
	}
	stripInEdges(t, db, ws, victims)

	reg := graphRegistry(db)
	_ = reg.VaultVectors(ws)
	reg.WaitRepairs()
	s := reg.RebuildStatus(ws)
	if s == nil || s.Kind != "full" || s.State != "done" || s.Total != len(c.vecs) {
		t.Fatalf("status = %+v, want a complete rebuild", s)
	}
	idx := reg.get(ws)
	if got := reachableCount(idx); got != len(c.vecs) {
		t.Errorf("reachable %d of %d after the re-link", got, len(c.vecs))
	}
	reg.Close()
	reg2 := graphRegistry(db)
	_ = reg2.VaultVectors(ws)
	reg2.WaitRepairs()
	if s := reg2.RebuildStatus(ws); s != nil {
		t.Errorf("restart after the re-link started another repair: %+v", s)
	}
	reg2.Close()
}

// TestMeasure_MigrationCost measures, on a real-disk store of old-rule graphs
// (the realistic mix, dim 384): first access to the vault (load; the repair
// is not on this path), the background rebuild's duration and throughput,
// the extra heap it holds at its peak (the scratch graph, measured when it is
// complete, plus the commit batch), and the second start.
//
//	HNSW_HARNESS=1 [HNSW_STORE_DIR=dir] go test -tags localassets -run TestMeasure_MigrationCost -v ./internal/index/hnsw/
func TestMeasure_MigrationCost(t *testing.T) {
	if os.Getenv("HNSW_HARNESS") == "" {
		t.Skip("set HNSW_HARNESS=1")
	}
	dir := os.Getenv("HNSW_STORE_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	var ws [8]byte
	copy(ws[:], "MEASURE1")
	for _, n := range []int{11500, 16500} {
		src := filepath.Join(dir, fmt.Sprintf("old-%d", n))
		if _, err := os.Stat(src); err != nil {
			db, err := pebble.Open(src, &pebble.Options{})
			if err != nil {
				t.Fatal(err)
			}
			persistCorpus(t, makeCorpus("mix", 384, n, 99), db, ws, true)
			db.Close()
		}
		work := filepath.Join(t.TempDir(), "work")
		if out, err := exec.Command("cp", "-R", src, work).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		db, err := pebble.Open(work, &pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		var m runtime.MemStats
		heap := func() int64 { runtime.GC(); runtime.ReadMemStats(&m); return int64(m.HeapAlloc) }

		h0 := heap()
		probe := graphIndex(db, ws)
		_, err = probe.load()
		if err != nil {
			t.Fatal(err)
		}
		loaded := heap() - h0
		runtime.KeepAlive(probe)
		probe = nil

		h0 = heap()
		var atBuilt int64
		reg := graphRegistry(db)
		reg.repairHook = func(_ [8]byte, stage string) {
			if stage == "built" {
				atBuilt = heap()
			}
		}
		runtime.ReadMemStats(&m)
		alloc0 := m.TotalAlloc
		st := time.Now()
		_ = reg.VaultVectors(ws)
		first := time.Since(st)
		reg.WaitRepairs()
		runtime.ReadMemStats(&m)
		s := reg.RebuildStatus(ws)
		if s == nil || s.State != "done" {
			t.Fatalf("N=%d: status %+v", n, s)
		}
		idx := reg.get(ws)
		var batch int64
		for _, v := range graphKeys(t, db, ws) {
			batch += int64(len(v))
		}
		fmt.Printf("MIGRATE N=%d first_access=%.3fs rebuild=%.1fs (%.0f vectors/s) served_graph=%.1fMB scratch_graph_extra=%.1fMB chunks=%.1fMB alloc_during=%.0fMB closed_after=%d\n",
			n, first.Seconds(), s.DurationSeconds, float64(s.Vectors)/s.DurationSeconds, float64(loaded)/1e6, float64(atBuilt-h0-loaded)/1e6, float64(batch)/1e6, float64(m.TotalAlloc-alloc0)/1e6, closedAgainstEntry(idx))
		reg.Close()

		for boot := 2; boot <= 3; boot++ {
			reg2 := graphRegistry(db)
			st = time.Now()
			_ = reg2.VaultVectors(ws)
			el := time.Since(st)
			reg2.WaitRepairs()
			fmt.Printf("MIGRATE N=%d boot=%d first_access=%.3fs repair=%v\n", n, boot, el.Seconds(), reg2.RebuildStatus(ws) != nil)
			reg2.Close()
		}
		db.Close()
	}
}

func TestRegistry_RebuildVaultOnDemand(t *testing.T) {
	c := makeCorpus("uniform", 32, 300, 31)
	db := memPebble(t)
	defer db.Close()
	var ws [8]byte
	copy(ws[:], "ONDEMAND")
	old := persistCorpus(t, c, db, ws, false)
	before := old.manifest(db)
	reg := graphRegistry(db)
	_ = reg.VaultVectors(ws)
	reg.WaitRepairs()
	if s := reg.RebuildStatus(ws); s != nil {
		t.Fatalf("setup: the old-rule graph was repaired at load: %+v", s)
	}
	if err := reg.RebuildVault(ws); err != nil {
		t.Fatal(err)
	}
	if err := reg.RebuildVault(ws); err != nil && err != ErrRebuildInProgress {
		t.Errorf("second request: %v", err)
	}
	reg.WaitRepairs()
	if s := reg.RebuildStatus(ws); s == nil || s.State != "done" || s.Kind != "full" {
		t.Fatalf("status after the requested rebuild = %+v", s)
	}
	if old.manifest(db).Generation <= before.Generation || sameStructure(old, reg.get(ws)) != 0 {
		t.Error("on-demand build must publish a new deterministic generation")
	}
	rebuilt := reg.get(ws)
	defer reg.Close()
	reg2 := graphRegistry(db)
	_ = reg2.VaultVectors(ws)
	reg2.WaitRepairs()
	if s := reg2.RebuildStatus(ws); s != nil {
		t.Errorf("restart after the rebuild repaired again: %+v", s)
	}
	if d := sameStructure(rebuilt, reg2.get(ws)); d != 0 {
		t.Errorf("reloaded graph differs from the rebuilt one at %d nodes", d)
	}
	reg2.Close()
}
