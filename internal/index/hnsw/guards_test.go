package hnsw

// One test per guard in the background repair (repair.go, registry.go): each
// fails when its guard alone is removed.

import (
	"context"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func guardFixture() *corpus { return makeCorpus("dup80", 64, 250, 7) }

// persistGuardVault persists guardFixture into ws under the old rule and
// asserts the loaded graph needs a full repair.
func persistGuardVault(t *testing.T, db *pebble.DB, ws [8]byte) *corpus {
	t.Helper()
	c := guardFixture()
	persistCorpus(t, c, db, ws, true)
	probe := graphIndex(db, ws)
	if _, err := probe.load(); err != nil {
		t.Fatal(err)
	}
	if !probe.needsBuild() {
		t.Fatal("legacy fixture needs a full rebuild")
	}
	return c
}

// repairAt starts the repair of an old-rule vault and blocks it at stage.
func repairAt(t *testing.T, stage string, ws [8]byte) (*Registry, *pebble.DB, *corpus, *stageGate) {
	t.Helper()
	db := memPebble(t)
	t.Cleanup(func() { db.Close() })
	c := persistGuardVault(t, db, ws)
	gate := newStageGate(stage)
	reg := graphRegistry(db)
	reg.repairHook = gate.hook
	_ = reg.VaultVectors(ws)
	gate.wait(t)
	return reg, db, c, gate
}

// awaitCancelled waits until idx's running repair has been cancelled.
func awaitCancelled(t *testing.T, idx *Index) {
	t.Helper()
	idx.repair.mu.Lock()
	ctx := idx.repair.ctx
	idx.repair.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-time.After(watchdog):
		t.Fatal("the repair was never cancelled")
	}
}

func wipeVault(t *testing.T, db *pebble.DB, ws [8]byte) {
	t.Helper()
	lo := append([]byte{0x07}, ws[:]...)
	wsPlus, _ := keys.IncrementWSPrefix(ws)
	if err := db.DeleteRange(lo, append([]byte{0x07}, wsPlus[:]...), pebble.Sync); err != nil {
		t.Fatal(err)
	}
}

// TestGuard_ResetVaultCancelsAndWaits: ResetVault stops a repair that is
// about to commit and returns only once it has stopped; nothing is written.
func TestGuard_ResetVaultCancelsAndWaits(t *testing.T) {
	var ws [8]byte
	copy(ws[:], "GRESET01")
	reg, db, _, gate := repairAt(t, "precommit", ws)
	idx := reg.get(ws)
	before := graphKeys(t, db, ws)
	done := make(chan struct{})
	go func() { reg.ResetVault(ws); close(done) }()
	awaitCancelled(t, idx)
	close(gate.release)
	select {
	case <-done:
	case <-time.After(watchdog):
		t.Fatal("ResetVault did not return")
	}
	idx.waitRepair()
	if s := idx.RebuildStatus(); s == nil || s.State != "cancelled" {
		t.Errorf("status = %+v, want cancelled", s)
	}
	if m, e, c := sameGraphKeys(before, graphKeys(t, db, ws)); m+e+c != 0 {
		t.Errorf("a reset repair wrote to the vault: %d missing, %d extra, %d changed keys", m, e, c)
	}
	reg.Close()
}

// TestGuard_ClearCannotInterleaveWithCommit: the clear protocol (BeginClear,
// delete, EndClear) stops the repair before the delete, so the cleared vault
// stays empty — the repair is waited for, not counted early.
func TestGuard_ClearCannotInterleaveWithCommit(t *testing.T) {
	var ws [8]byte
	copy(ws[:], "GCLEAR01")
	reg, db, c, gate := repairAt(t, "precommit", ws)
	idx := reg.get(ws)
	began := make(chan struct{})
	go func() { reg.BeginClear(ws); close(began) }()
	awaitCancelled(t, idx)
	close(gate.release)
	select {
	case <-began:
	case <-time.After(watchdog):
		t.Fatal("BeginClear did not return")
	}
	wipeVault(t, db, ws)
	// A search during the clear must not cache or repair the vault.
	_, _ = reg.Search(context.Background(), ws, c.vecs[0], 5)
	reg.EndClear(ws)
	idx.waitRepair()
	reg.WaitRepairs()
	if n := len(graphKeys(t, db, ws)); n != 0 {
		t.Errorf("%d graph keys written back into a cleared vault", n)
	}
	reg.Close()
}

func TestGuard_CommitRefusedWhenVaultWiped(t *testing.T) {
	var ws [8]byte
	copy(ws[:], "GWIPE001")
	reg, db, _, gate := repairAt(t, "precommit", ws)
	idx := reg.get(ws)
	wipeVault(t, db, ws)
	close(gate.release)
	idx.waitRepair()
	if n := len(graphKeys(t, db, ws)); n != 0 {
		t.Errorf("%d graph keys written into a wiped vault", n)
	}
	if s := idx.RebuildStatus(); s == nil || s.State != "failed" {
		t.Errorf("status = %+v, want failed", s)
	}
	reg.Close()
}

func TestGuard_CancelledBeforeCommitWritesNothing(t *testing.T) {
	var ws [8]byte
	copy(ws[:], "GCANCEL1")
	reg, db, _, gate := repairAt(t, "precommit", ws)
	idx := reg.get(ws)
	before := graphKeys(t, db, ws)
	idx.repair.mu.Lock()
	cancel := idx.repair.cancel
	idx.repair.mu.Unlock()
	cancel()
	close(gate.release)
	idx.waitRepair()
	if m, e, c := sameGraphKeys(before, graphKeys(t, db, ws)); m+e+c != 0 {
		t.Errorf("a cancelled repair committed: %d missing, %d extra, %d changed keys", m, e, c)
	}
	reg.Close()
}

func TestGuard_IncompleteChunksNeverReplaceManifest(t *testing.T) {
	ws := [8]byte{91}
	reg, db, _, gate := repairAt(t, "chunks", ws)
	idx := reg.get(ws)
	before := idx.manifest(db)
	idx.repair.mu.Lock()
	cancel := idx.repair.cancel
	idx.repair.mu.Unlock()
	cancel()
	close(gate.release)
	reg.WaitRepairs()
	if after := idx.manifest(db); before != after || !after.Legacy {
		t.Fatal("interrupted chunks replaced manifest")
	}
	reg.Close()
}

func TestGuard_ReembedDuringRepairIsReplayed(t *testing.T) {
	var ws [8]byte
	copy(ws[:], "GREEMB01")
	reg, _, c, gate := repairAt(t, "built", ws)
	r := newRand(8)
	id := c.ids[3]
	nv := cUnit(cGauss(r, c.dim, 1))
	if err := reg.Insert(context.Background(), ws, id, nv); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	reg.WaitRepairs()
	res, _ := reg.Search(context.Background(), ws, nv, 1)
	if len(res) == 0 || res[0].ID != id {
		t.Error("the re-embedded id is not the top hit for its new vector")
	}
	reg.Close()
}

func TestGuard_InsertAfterCommitSurvivesPublish(t *testing.T) {
	var ws [8]byte
	copy(ws[:], "GLATE001")
	db := memPebble(t)
	defer db.Close()
	c := persistGuardVault(t, db, ws)
	var lateID [16]byte
	r := newRand(12)
	r.Read(lateID[:])
	lateVec := cNear(r, c.vecs[0], 0.2)
	reg := graphRegistry(db)
	reg.repairHook = func(w [8]byte, stage string) {
		if stage == "committed" {
			if err := reg.Insert(context.Background(), w, lateID, lateVec); err != nil {
				t.Error(err)
			}
		}
	}
	_ = reg.VaultVectors(ws)
	reg.WaitRepairs()
	hits, err := reg.Search(t.Context(), ws, lateVec, 1)
	if err != nil || len(hits) != 1 || hits[0].ID != lateID {
		t.Fatalf("insert missing after swap: %v %v", hits, err)
	}
	reg.Close()
}

func TestGuard_InsertsDuringBuildRetainedInOverlay(t *testing.T) {
	var ws [8]byte
	copy(ws[:], "GOUTSID1")
	reg, _, c, gate := repairAt(t, "built", ws)
	r := newRand(13)
	for i := 0; i < 20; i++ {
		var id [16]byte
		r.Read(id[:])
		if err := reg.Insert(context.Background(), ws, id, cNear(r, c.vecs[i], 0.2)); err != nil {
			t.Fatal(err)
		}
	}
	close(gate.release)
	reg.WaitRepairs()
	idx := reg.get(ws)
	if s := idx.RebuildStatus(); s == nil || s.ReplayedInserts != 20 {
		t.Errorf("status = %+v, want 20 replayed inserts", s)
	}
	reg.Close()
}

// TestGuard_EnsureNavigableEndsIslandsAndOrphans: the repair's postcondition
// holds even for a graph the selection rule left broken — a closed island and
// an orphan, wired by hand — so the next load has no reason to repair again.
func TestGuard_EnsureNavigableEndsIslandsAndOrphans(t *testing.T) {
	c := makeCorpus("uniform", 16, 200, 21)
	var ws [8]byte
	copy(ws[:], "GNAVIG01")
	idx := buildCorpus(t, c, nil, ws, nil)
	g := idx.base.Load()
	var members []uint32
	for i := range g.ids {
		if uint32(i) != g.entry {
			members = append(members, uint32(i))
		}
	}
	for i, id := range members[:12] {
		g.set(id, 0, []uint32{members[(i+1)%12]})
	}
	orphan := members[150]
	for i := range g.ids {
		adj := g.neighbors(uint32(i), 0)
		keep := adj[:0]
		for _, j := range adj {
			if j != orphan {
				keep = append(keep, j)
			}
		}
		g.set(uint32(i), 0, keep)
	}
	if out, in := g.disconnected(); out == 0 || in == 0 {
		t.Fatal("expected island and orphan")
	}
	b := builder{g: g}
	before := g.escapes
	b.ensureNavigable()
	if added := g.escapes - before; added > 2 {
		t.Fatalf("added %d edges to repair one island and one orphan", added)
	}
	if out, in := g.disconnected(); out+in != 0 {
		t.Fatalf("unreachable %d, closed %d", out, in)
	}
	for i := range g.ids {
		if len(g.neighbors(uint32(i), 0)) > M0 {
			t.Fatal("degree exceeds M0")
		}
	}
}
