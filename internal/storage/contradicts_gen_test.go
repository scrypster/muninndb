package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestContradictsWriteGen_BumpsOnEveryAssociationWritePath(t *testing.T) {
	ctx := context.Background()

	t.Run("WriteAssociation", func(t *testing.T) {
		store := newV2Store(t)
		ws := store.VaultPrefix("gen-write-assoc")
		a, b := storage.NewULID(), storage.NewULID()
		seedEndpoints(t, store, ws, a, b)
		before := store.ContradictsWriteGen(ws)
		if err := store.WriteAssociation(ctx, ws, a, b, &storage.Association{
			TargetID: b, RelType: storage.RelContradicts, Weight: 0.8, Confidence: 1, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if got := store.ContradictsWriteGen(ws); got == before {
			t.Errorf("WriteAssociation(contradicts) did not bump the generation (%d) — a debt cache would never see this declaration", got)
		}
	})

	t.Run("batch WriteAssociation", func(t *testing.T) {
		store := newV2Store(t)
		ws := store.VaultPrefix("gen-batch-assoc")
		a, b := storage.NewULID(), storage.NewULID()
		seedEndpoints(t, store, ws, a, b)
		before := store.ContradictsWriteGen(ws)
		batch := store.NewBatch()
		if err := batch.WriteAssociation(ctx, ws, a, b, &storage.Association{
			TargetID: b, RelType: storage.RelContradicts, Weight: 0.8, Confidence: 1, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := batch.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := store.ContradictsWriteGen(ws); got == before {
			t.Errorf("batch WriteAssociation(contradicts) did not bump the generation (%d)", got)
		}
	})

	t.Run("inline associations on WriteEngram", func(t *testing.T) {
		store := newV2Store(t)
		ws := store.VaultPrefix("gen-inline-assoc")
		target, err := store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "waterbar spacing", Content: "waterbars sit 8 metres apart", Confidence: 1, Stability: 30})
		if err != nil {
			t.Fatal(err)
		}
		before := store.ContradictsWriteGen(ws)
		if _, err := store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "waterbar spacing revised", Content: "waterbars sit 12 metres apart",
			Confidence: 1, Stability: 30,
			Associations: []storage.Association{{TargetID: target, RelType: storage.RelContradicts, Weight: 0.8, Confidence: 1, CreatedAt: time.Now()}},
		}); err != nil {
			t.Fatal(err)
		}
		if got := store.ContradictsWriteGen(ws); got == before {
			t.Errorf("an inline contradicts association on WriteEngram did not bump the generation (%d)", got)
		}
	})
}

// TestContradictsWriteGen_IgnoresOtherRelations is the other half, and it is the
// reason the counter is usable at all: the Hebbian co-activation worker writes
// RelCoActivated on a hot path, so a counter that bumped on ANY association
// write would invalidate the debt cache on essentially every recall and the
// cache would never hold.
func TestContradictsWriteGen_IgnoresOtherRelations(t *testing.T) {
	ctx := context.Background()
	store := newV2Store(t)
	ws := store.VaultPrefix("gen-other-relations")
	a, b, c := storage.NewULID(), storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, a, b, c)

	before := store.ContradictsWriteGen(ws)
	for _, rel := range []storage.RelType{storage.RelSupports, storage.RelCoActivated, storage.RelRelatesTo, storage.RelSupersedes} {
		dst := storage.NewULID()
		seedEndpoints(t, store, ws, dst)
		if err := store.WriteAssociation(ctx, ws, a, dst, &storage.Association{
			TargetID: dst, RelType: rel, Weight: 0.5, Confidence: 1, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("rel %v: %v", rel, err)
		}
	}
	if got := store.ContradictsWriteGen(ws); got != before {
		t.Errorf("non-contradicts association writes bumped the generation (%d -> %d) — the debt scan cache would be invalidated by ordinary Hebbian churn", before, got)
	}
}

// TestContradictsWriteGen_IsPerVault — one vault's declaration must not
// invalidate another's cached scan.
func TestContradictsWriteGen_IsPerVault(t *testing.T) {
	ctx := context.Background()
	store := newV2Store(t)
	wsA := store.VaultPrefix("gen-vault-one")
	wsB := store.VaultPrefix("gen-vault-two")
	a, b := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, wsA, a, b)
	seedEndpoints(t, store, wsB, a, b)

	beforeB := store.ContradictsWriteGen(wsB)
	if err := store.WriteAssociation(ctx, wsA, a, b, &storage.Association{
		TargetID: b, RelType: storage.RelContradicts, Weight: 0.8, Confidence: 1, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if store.ContradictsWriteGen(wsA) == 0 {
		t.Error("the declaring vault's generation did not move")
	}
	if got := store.ContradictsWriteGen(wsB); got != beforeB {
		t.Errorf("an unrelated vault's generation moved (%d -> %d)", beforeB, got)
	}
}
