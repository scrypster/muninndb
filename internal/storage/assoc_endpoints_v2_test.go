package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestSTO12_SoftDeletedAndArchivedEndpointsKeepTheirEdges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply func(t *testing.T, ps *v2bridge.Store, ws [8]byte, id storage.ULID)
	}{
		{"soft-deleted", func(t *testing.T, ps *v2bridge.Store, ws [8]byte, id storage.ULID) {
			if err := ps.SoftDelete(context.Background(), ws, id); err != nil {
				t.Fatalf("SoftDelete: %v", err)
			}
		}},
		{"archived", func(t *testing.T, ps *v2bridge.Store, ws [8]byte, id storage.ULID) {
			eng, err := ps.GetEngram(context.Background(), ws, id)
			if err != nil {
				t.Fatalf("GetEngram: %v", err)
			}
			batch := ps.NewBatch()
			defer batch.Discard()
			if err := batch.UpdateEngramState(t.Context(), ws, eng.ID, storage.StateArchived); err != nil {
				t.Fatal(err)
			}
			if err := batch.Commit(); err != nil {
				t.Fatalf("archive: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ps := newV2Store(t)
			ctx := context.Background()
			ws := ps.VaultPrefix("sto31-" + tc.name)
			src, dst := storage.NewULID(), storage.NewULID()
			seedEndpoints(t, ps, ws, src, dst)

			tc.apply(t, ps, ws, dst)

			if row, err := ps.GetEngramUncached(ctx, ws, dst); err != nil || row == nil {
				t.Fatalf("%s engram must still be present — it is restorable", tc.name)
			}
			if err := ps.WriteAssociation(ctx, ws, src, dst, &storage.Association{
				TargetID: dst, RelType: storage.RelSupports, Weight: 0.4, Confidence: 1, CreatedAt: time.Now(),
			}); err != nil {
				t.Fatalf("WriteAssociation to a %s endpoint must be allowed, got %v", tc.name, err)
			}
			w, err := ps.GetAssocWeight(ctx, ws, src, dst)
			if err != nil || w == 0 {
				t.Fatalf("edge to a %s endpoint was not written: w=%v err=%v", tc.name, w, err)
			}
		})
	}
}

func TestSTO12_WriteAssociationRefusesDeadEndpoints(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("sto31-refuse")

	live, dead := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, ps, ws, live)

	for _, tc := range []struct {
		name     string
		src, dst storage.ULID
	}{
		{"dead target", live, dead},
		{"dead source", dead, live},
		{"both dead", dead, storage.NewULID()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ps.WriteAssociation(ctx, ws, tc.src, tc.dst, &storage.Association{
				TargetID: tc.dst, RelType: storage.RelRelatesTo, Weight: 0.3, Confidence: 1, CreatedAt: time.Now(),
			})
			if !errors.Is(err, storage.ErrDanglingEndpoint) {
				t.Fatalf("want ErrDanglingEndpoint, got %v", err)
			}
			if weight, err := ps.GetAssocWeight(ctx, ws, tc.src, tc.dst); err != nil || weight != 0 {
				t.Fatalf("refused weight = %v, err=%v", weight, err)
			}
			rows, err := ps.GetAssociations(ctx, ws, []storage.ULID{tc.src}, 0)
			if err != nil || len(rows[tc.src]) != 0 {
				t.Fatalf("refused association left rows %v, err=%v", rows, err)
			}
		})
	}
}

func TestSTO12_UpdateAssocWeightBatchRefusesDeadEndpoints(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("sto31-hebbian")
	src, dst := storage.NewULID(), storage.NewULID()

	err := ps.UpdateAssocWeightBatch(ctx, []storage.AssocWeightUpdate{
		{WS: ws, Src: [16]byte(src), Dst: [16]byte(dst), Weight: 0.42, CountDelta: 1},
	})
	var skip *storage.AssocBatchSkipError
	if !errors.As(err, &skip) {
		t.Fatalf("want *AssocBatchSkipError, got %v", err)
	}
	if skip.Applied != 0 || len(skip.Skipped) != 1 {
		t.Fatalf("want 1 skipped / 0 applied, got %d skipped / %d applied", len(skip.Skipped), skip.Applied)
	}
	if !errors.Is(err, storage.ErrDanglingEndpoint) {
		t.Fatalf("skip cause should name the dangling endpoint, got %v", err)
	}
	if w, _ := ps.GetAssocWeight(ctx, ws, src, dst); w != 0 {
		t.Fatalf("an edge was created between two ULIDs with no engram record: w=%v", w)
	}
}

func TestSTO12_DeleteEngramInvalidatesTheAssocCacheOfItsSources(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("sto12-assoccache")

	src, victim := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, ps, ws, src, victim)
	if err := ps.WriteAssociation(ctx, ws, src, victim, &storage.Association{
		TargetID: victim, RelType: storage.RelSupports, Weight: 0.6, Confidence: 1, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	got, err := ps.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (warm): %v", err)
	}
	if len(got[src]) != 1 {
		t.Fatalf("precondition: src should have 1 association, got %d", len(got[src]))
	}

	if _, err := ps.DeleteEngram(ctx, ws, victim); err != nil {
		t.Fatalf("DeleteEngram: %v", err)
	}

	got, err = ps.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (post-delete): %v", err)
	}
	for _, a := range got[src] {
		if a.TargetID == victim {
			t.Fatal("the association cache still serves an edge to a hard-deleted engram")
		}
	}
}

func TestUpdateAssocWeightPersistsCorrectly(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-update")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst,
		Weight:   0.2,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	results, err := store.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (initial): %v", err)
	}
	if got := results[src]; len(got) != 1 || got[0].Weight < 0.19 || got[0].Weight > 0.21 {
		t.Fatalf("initial weight unexpected: %+v", results[src])
	}

	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.85, 0); err != nil {
		t.Fatalf("UpdateAssocWeight: %v", err)
	}

	w, err := store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if w < 0.84 || w > 0.86 {
		t.Errorf("GetAssocWeight after update: got %v, want ~0.85", w)
	}

	store2 := bridgeStore(t, db, policy.NewSystemClock())
	results2, err := store2.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations (fresh store): %v", err)
	}
	got2 := results2[src]
	if len(got2) != 1 {
		t.Fatalf("expected 1 assoc after update in fresh store, got %d", len(got2))
	}
	if got2[0].Weight < 0.84 || got2[0].Weight > 0.86 {
		t.Errorf("persisted weight wrong: got %v, want ~0.85", got2[0].Weight)
	}
}

func TestSupersedersOf_UsesTheRecallSnapshot(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("supersession")
	head, old := storage.NewULID(), storage.NewULID()
	mustWriteAssoc(t, store, ws, head, old, 1, storage.RelReferences)
	ctx, snapshot, err := store.ReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()

	mustWriteAssoc(t, store, ws, head, old, 0.8, storage.RelSupersedes)
	if got, err := store.SupersedersOf(ctx, ws, old); err != nil || len(got) != 0 {
		t.Errorf("pinned recall saw a later declaration %v, err %v", got, err)
	}
	if got, err := store.SupersedersOf(t.Context(), ws, old); err != nil || len(got) != 1 || got[0] != head {
		t.Errorf("expected live successor %s, got %v, err %v", head, got, err)
	}
	for _, id := range []storage.ULID{old, head} {
		if ok, err := store.InSupersessionChain(ctx, ws, id); err != nil || ok {
			t.Errorf("pinned recall saw a later declaration for %s, err %v", id, err)
		}
		if ok, err := store.InSupersessionChain(t.Context(), ws, id); err != nil || !ok {
			t.Errorf("missing live declaration for %s, err %v", id, err)
		}
	}
}

func TestDeleteEngram_WithAssociations(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("deleteengram-assoc")

	idA := writeTestEngram(t, store, ws, "engram-A", "content-A")
	idB := writeTestEngram(t, store, ws, "engram-B", "content-B")

	assoc := &storage.Association{
		TargetID: idB,
		Weight:   0.7,
	}
	if err := store.WriteAssociation(ctx, ws, idA, idB, assoc); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	pre, err := store.GetAssociations(ctx, ws, []storage.ULID{idA}, 10)
	if err != nil {
		t.Fatalf("GetAssociations before delete: %v", err)
	}
	if len(pre[idA]) == 0 {
		t.Fatal("expected A->B association before delete, found none")
	}

	if _, err := store.DeleteEngram(ctx, ws, idA); err != nil {
		t.Fatalf("DeleteEngram(A): %v", err)
	}

	if _, err := store.GetEngram(ctx, ws, idA); err == nil {
		t.Error("expected error from GetEngram(A) after delete, got nil")
	}

	freshStore := bridgeStore(t, db, policy.NewSystemClock())
	post, err := freshStore.GetAssociations(ctx, ws, []storage.ULID{idA}, 10)
	if err != nil {
		t.Fatalf("GetAssociations after delete (fresh store): %v", err)
	}
	if len(post[idA]) != 0 {
		t.Errorf("expected 0 associations from A after delete, got %d", len(post[idA]))
	}
}
