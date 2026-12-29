package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

// A supersedes edge through the real engine: association decay must never move
// it, archive it or erase it, because the fork guard, Link and every inline
// supersedes read it to know the target is taken. When decay did, the target
// looked free, a rival was linked, and a recall's lazy restore then gave the
// target two successors for good.
//
// Fixtures are invented (an orchard).

type decayEnv struct {
	t     *testing.T
	eng   *Engine
	store storage.EngineStore
	as    *auth.Store

	ctx context.Context
	ws  [8]byte
}

func newDecayEnv(t *testing.T) (*decayEnv, func()) {
	t.Helper()
	db := v2test.New(t)
	store := v2bridge.New(db, policy.NewSystemClock())
	as := auth.NewV2Store(db, policy.NewSystemClock())
	ftsIdx := fts.NewV2Index(store)
	embedder := &noopEmbedder{}

	eng := NewEngine(EngineConfig{
		Store: store, AuthStore: as, FTSIndex: ftsIdx, Embedder: embedder,
		ActivationEngine: activation.New(store, &ftsAdapter{ftsIdx}, nil, embedder),
		TriggerSystem:    trigger.New(store, &ftsTrigAdapter{ftsIdx}, nil, embedder),
	})

	return &decayEnv{t: t, eng: eng, store: store, as: as, ctx: context.Background(), ws: store.ResolveVaultPrefix("default")},
		func() {
			eng.Stop()
			store.Close()
		}
}

func (d *decayEnv) write(content string) storage.ULID {
	d.t.Helper()
	r, err := d.eng.Write(d.ctx, &mbp.WriteRequest{Vault: "default", Concept: "orchard rule", Content: content})
	if err != nil {
		d.t.Fatal(err)
	}
	id, _ := storage.ParseULID(r.ID)
	return id
}

// declared writes what a supersedes link leaves (the target's stamp and the
// edge), with the edge's last activation idle in the past: the state an
// ordinary store reaches months after the link.
func (d *decayEnv) declared(src, dst storage.ULID, rel storage.RelType, w float32, idle time.Duration) {
	d.t.Helper()
	last := time.Now().Add(-idle)
	if rel == storage.RelSupersedes {
		if _, err := d.store.StampValidUntil(d.ctx, d.ws, dst, last, true); err != nil {
			d.t.Fatal(err)
		}
	}
	if err := d.store.WriteAssociation(d.ctx, d.ws, src, dst, &storage.Association{
		TargetID: dst, RelType: rel, Weight: w, Confidence: 1, CreatedAt: last, LastActivated: int32(last.Unix()),
	}); err != nil {
		d.t.Fatal(err)
	}
}

func (d *decayEnv) decay() {
	d.t.Helper()
	d.eng.decayAllVaults(d.ctx, []string{"default"})
}

func (d *decayEnv) superseders(id storage.ULID) []storage.ULID {
	d.t.Helper()
	s, err := d.store.SupersedersOf(d.ctx, d.ws, id)
	if err != nil {
		d.t.Fatal(err)
	}
	return s
}

func (d *decayEnv) rivalRefused(target storage.ULID) {
	d.t.Helper()
	rival := d.write("A rival note that claims to replace the old orchard rule.")
	_, err := d.eng.Link(d.ctx, &mbp.LinkRequest{Vault: "default", SourceID: rival.String(), TargetID: target.String(), RelType: uint16(storage.RelSupersedes), Weight: 0.8})
	if !errors.Is(err, ErrEvolveTargetSuperseded) {
		d.t.Errorf("a rival supersedes link onto the taken target: err = %v, want ErrEvolveTargetSuperseded", err)
	}
}

// TestDecay_ASupersedesLinkOutlivesDecay (the refute's probe B, end to end): a
// supersedes link declared just above the floor and idle a day was ARCHIVED by
// one decay pass. The target then had no successor, a rival link was admitted,
// and a recall of the first successor restored the archived edge: two
// successors, permanently.
//
// RED on develop: SupersedersOf is empty after the pass, the rival is linked,
// and the restore forks the target.
func TestDecay_ASupersedesLinkOutlivesDecay(t *testing.T) {
	eng, as, store, cleanup := testEnvWithAuth(t)
	d := &decayEnv{t: t, eng: eng, store: store, as: as, ctx: t.Context(), ws: store.ResolveVaultPrefix("default")}
	defer cleanup()
	target := d.write("Apples are picked when the seeds turn brown.")
	succ := d.write("Apples are picked when the starch test reads six.")
	d.declared(succ, target, storage.RelSupersedes, 0.051, 24*time.Hour+time.Minute)

	d.decay()
	if got := d.superseders(target); len(got) != 1 || got[0] != succ {
		t.Fatalf("after one decay pass SupersedersOf(target) = %v, want [%s]", got, succ)
	}
	d.rivalRefused(target)
	if _, err := d.store.RestoreArchivedEdgesTransitive(d.ctx, d.ws, succ, 10, 5); err != nil {
		t.Fatal(err)
	}
	if got := d.superseders(target); len(got) != 1 || got[0] != succ {
		t.Errorf("after a recall's restore SupersedersOf(target) = %v, want only %s", got, succ)
	}
}

// archivedSupersedes writes the 0x25 row an older binary's decay pass left for
// a supersedes edge it archived (layout: relType(2) | confidence(4) |
// createdAt(8) | lastActivated(4) | peakWeight(4) | coActivationCount(4) |
// restoredAt(4)), and the target's stamp the original link made.
func TestHebbian_NeverErasesASupersedesEdgeOnItsPair(t *testing.T) {
	eng, as, store, hw, cleanup := hebbianReadOnlyEnv(t)
	defer cleanup()
	ctx := withMode(auth.ModeFull)
	const vault = "studio"
	if err := as.SetVaultConfig(auth.VaultConfig{Name: vault, Public: true}); err != nil {
		t.Fatal(err)
	}
	write := func(c string) storage.ULID {
		r, err := eng.Write(ctx, &mbp.WriteRequest{Vault: vault, Concept: "glaze recipe", Content: c})
		if err != nil {
			t.Fatal(err)
		}
		id, _ := storage.ParseULID(r.ID)
		return id
	}
	older := write("glaze recipe celadon: two percent iron oxide in the base")
	newer := write("glaze recipe celadon: one percent iron oxide in the base")
	if string(older[:]) > string(newer[:]) {
		older, newer = newer, older
	}
	if _, err := eng.Link(ctx, &mbp.LinkRequest{Vault: vault, SourceID: older.String(), TargetID: newer.String(), RelType: uint16(storage.RelSupersedes), Weight: 1.0}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Link(ctx, &mbp.LinkRequest{Vault: vault, SourceID: older.String(), TargetID: newer.String(), RelType: uint16(storage.RelRelatesTo), Weight: 0.95}); err != nil {
		t.Fatal(err)
	}
	both := 0
	for i := 0; i < 80; i++ {
		eng.waitWriteTimeIdle()
		resp, err := eng.Activate(ctx, &mbp.ActivateRequest{Vault: vault, Context: []string{"glaze recipe celadon iron oxide"}, MaxResults: 10, IncludeInvalid: true})
		if err != nil {
			t.Fatal(err)
		}
		var o, n bool
		for _, a := range resp.Activations {
			o = o || a.ID == older.String()
			n = n || a.ID == newer.String()
		}
		if o && n {
			both++
		}
	}
	hw.Stop() // drains: every co-activation the recalls produced is applied
	if both == 0 {
		t.Fatal("no recall returned both memories: the Hebbian worker never saw the pair, so this test proves nothing")
	}
	ws := store.ResolveVaultPrefix(vault)
	if s, _ := store.SupersedersOf(context.Background(), ws, newer); len(s) != 1 || s[0] != older {
		t.Errorf("after %d co-activating recalls SupersedersOf(newer) = %v, want [older]", both, s)
	}
	rival := write("glaze recipe celadon: a rival note")
	_, err := eng.Link(ctx, &mbp.LinkRequest{Vault: vault, SourceID: rival.String(), TargetID: newer.String(), RelType: uint16(storage.RelSupersedes), Weight: 0.8})
	if !errors.Is(err, ErrEvolveTargetSuperseded) {
		t.Errorf("a rival supersedes link onto newer: err = %v, want ErrEvolveTargetSuperseded", err)
	}
}
