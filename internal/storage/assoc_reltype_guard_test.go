package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

// TestWriteAssociation_RelTypeCollisionRefused is the #771 reproduction: two
// link() calls between the same (src, dst) pair at the same weight collide on
// the same 0x03/0x04 key (RelType lives only in the value), so the second
// write silently REPLACES the first RelType instead of coexisting with it.
// The "honest first increment" (#771) is a write-path guard that refuses the
// second write instead of destroying the first declaration silently.
func TestWriteAssociation_RelTypeCollisionRefused(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("reltype-collision")

	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	now := time.Now()
	contradicts := &storage.Association{
		TargetID: dst, RelType: storage.RelContradicts, Weight: 1.0,
		Confidence: 1.0, CreatedAt: now,
	}
	if err := store.WriteAssociation(ctx, ws, src, dst, contradicts); err != nil {
		t.Fatalf("write contradicts: %v", err)
	}

	supersedes := &storage.Association{
		TargetID: dst, RelType: storage.RelSupersedes, Weight: 1.0, // SAME weight
		Confidence: 1.0, CreatedAt: now,
	}
	err := store.WriteAssociation(ctx, ws, src, dst, supersedes)
	if err == nil {
		t.Fatal("WriteAssociation: want an error refusing the collision, got nil — " +
			"the contradicts edge was silently replaced by supersedes (#771)")
	}
	if !errors.Is(err, storage.ErrAssocRelTypeCollision) {
		t.Fatalf("WriteAssociation err = %v, want ErrAssocRelTypeCollision", err)
	}

	// The original declaration must survive untouched.
	assocs, gerr := store.GetAssociations(ctx, ws, []storage.ULID{src}, 0)
	if gerr != nil {
		t.Fatalf("GetAssociations: %v", gerr)
	}
	got := assocs[src]
	if len(got) != 1 || got[0].RelType != storage.RelContradicts {
		t.Fatalf("edges after refused collision: got %+v, want exactly one RelContradicts edge", got)
	}
}

// TestWriteAssociation_SameRelTypeSameWeightIsIdempotent: re-writing the SAME
// RelType at the SAME weight (e.g. to bump confidence) is not a collision and
// must still succeed.
func TestWriteAssociation_SameRelTypeSameWeightIsIdempotent(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("reltype-idempotent")

	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	now := time.Now()
	first := &storage.Association{TargetID: dst, RelType: storage.RelSupports, Weight: 0.7, Confidence: 0.5, CreatedAt: now}
	if err := store.WriteAssociation(ctx, ws, src, dst, first); err != nil {
		t.Fatalf("first write: %v", err)
	}

	second := &storage.Association{TargetID: dst, RelType: storage.RelSupports, Weight: 0.7, Confidence: 0.9, CreatedAt: now}
	if err := store.WriteAssociation(ctx, ws, src, dst, second); err != nil {
		t.Fatalf("same-RelType re-write at the same weight must not be refused: %v", err)
	}
}

// TestWriteAssociation_DifferentWeightNoCollision: the classic case of two
// distinct RelTypes at DIFFERENT weights never collides — this is what the
// #764 conflict-corpus tests already rely on (their own comment names this as
// the workaround for #771).
func TestWriteAssociation_DifferentWeightNoCollision(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("reltype-distinct-weight")

	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	now := time.Now()
	contradicts := &storage.Association{TargetID: dst, RelType: storage.RelContradicts, Weight: 1.0, Confidence: 1.0, CreatedAt: now}
	if err := store.WriteAssociation(ctx, ws, src, dst, contradicts); err != nil {
		t.Fatalf("write contradicts: %v", err)
	}
	supersedes := &storage.Association{TargetID: dst, RelType: storage.RelSupersedes, Weight: 0.9, Confidence: 1.0, CreatedAt: now}
	if err := store.WriteAssociation(ctx, ws, src, dst, supersedes); err != nil {
		t.Fatalf("distinct-weight write must not be refused: %v", err)
	}
}

func TestQueuedAssociationCollisions(t *testing.T) {
	ctx := t.Context()
	store := newV2Store(t)
	ws := store.VaultPrefix("ceramics")
	dst := writeRMWFixture(t, store, ws, "sample")
	first := storage.Association{TargetID: dst, RelType: storage.RelSupports, Weight: 1}
	other := storage.Association{TargetID: dst, RelType: storage.RelDependsOn, Weight: 2}
	for _, kind := range []string{"single", "bulk", "inline and explicit", "explicit pair"} {
		t.Run(kind, func(t *testing.T) {
			eng := &storage.Engram{ID: storage.NewULID(), Concept: "schedule", Content: "glaze", Associations: []storage.Association{first, other}}
			var err error
			switch kind {
			case "single":
				_, err = store.WriteEngram(ctx, ws, eng)
			case "bulk":
				_, errs := store.WriteEngramBatch(ctx, []storage.EngramBatchItem{{WSPrefix: ws, Engram: eng}, {WSPrefix: ws, Engram: &storage.Engram{Concept: "neighbor", Content: "safe"}}})
				err = errs[0]
				if errs[1] != nil {
					t.Errorf("unrelated bulk item: %v", errs[1])
				}
			default:
				b := store.NewBatch()
				defer b.Discard()
				eng.Associations = eng.Associations[:1]
				if kind == "explicit pair" {
					eng.Associations = nil
				}
				if err := b.WriteEngram(ctx, ws, eng); err != nil {
					t.Fatal(err)
				}
				if kind == "explicit pair" {
					if err := b.WriteAssociation(ctx, ws, eng.ID, dst, &first); err != nil {
						t.Fatal(err)
					}
				}
				err = b.WriteAssociation(ctx, ws, eng.ID, dst, &other)
				if err == nil {
					err = b.Commit()
				}
			}
			if !errors.Is(err, storage.ErrAssocRelTypeCollision) {
				t.Errorf("expected collision, got %v", err)
			}
			if _, err := store.GetEngramUncached(ctx, ws, eng.ID); !errors.Is(err, storage.ErrNotFound) {
				t.Errorf("conflicting write committed source %s", eng.ID)
			}
		})
	}
}

func TestInlineWritesHonorExistingTypesAndEvictWarmLists(t *testing.T) {
	for _, mode := range []string{"single", "bulk", "atomic"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := newV2Store(t)
			ws := store.VaultPrefix("ceramics")
			dst := writeRMWFixture(t, store, ws, "target")
			src := writeTestEngram(t, store, ws, "source", "sample")
			anchor := writeRMWFixture(t, store, ws, "anchor")
			if err := store.WriteAssociation(ctx, ws, src, anchor, &storage.Association{RelType: storage.RelRelatesTo, Weight: 0.3}); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteAssociation(ctx, ws, anchor, dst, &storage.Association{RelType: storage.RelRelatesTo, Weight: 0.3}); err != nil {
				t.Fatal(err)
			}
			checkLists := func(n int) {
				t.Helper()
				if fwd, err := store.GetAssociations(ctx, ws, []storage.ULID{src}, 10); err != nil || len(fwd[src]) != n {
					t.Errorf("forward want %d, got %v, %v", n, fwd[src], err)
				}
				if rev, err := store.GetRankingNeighbors(ctx, ws, []storage.ULID{dst}, 10); err != nil || len(rev[dst]) != n {
					t.Errorf("reverse want %d, got %v, %v", n, rev, err)
				}
			}
			write := func(typ storage.RelType) error {
				eng := &storage.Engram{ID: src, Concept: "source", Content: "sample", Associations: []storage.Association{{TargetID: dst, RelType: typ, Weight: 0.8}}}
				switch mode {
				case "single":
					_, err := store.WriteEngram(ctx, ws, eng)
					return err
				case "bulk":
					_, errs := store.WriteEngramBatch(ctx, []storage.EngramBatchItem{{WSPrefix: ws, Engram: eng}})
					return errs[0]
				default:
					batch := store.NewBatch()
					defer batch.Discard()
					if err := batch.WriteEngram(ctx, ws, eng); err != nil {
						return err
					}
					return batch.Commit()
				}
			}
			checkLists(1)
			if err := write(storage.RelRelatesTo); err != nil {
				t.Fatal(err)
			}
			checkLists(2)
			if err := write(storage.RelContradicts); !errors.Is(err, storage.ErrAssocRelTypeCollision) {
				t.Errorf("conflict with stored relation: %v", err)
			}
			if err := write(storage.RelRelatesTo); err != nil {
				t.Fatalf("same relation refused: %v", err)
			}
		})
	}
}

func TestBulkRepeatSourceSeparatesVaultsAndRejectsConflict(t *testing.T) {
	ctx := t.Context()
	store := newV2Store(t)
	ws, other := store.VaultPrefix("ceramics"), store.VaultPrefix("glass")
	src, dst := storage.NewULID(), storage.NewULID()
	item := func(vault [8]byte, kind storage.RelType) storage.EngramBatchItem {
		return storage.EngramBatchItem{WSPrefix: vault, Engram: &storage.Engram{ID: src, Concept: "sample", Associations: []storage.Association{{TargetID: dst, RelType: kind, Weight: 0.8}}}}
	}
	_, errs := store.WriteEngramBatch(ctx, []storage.EngramBatchItem{
		{WSPrefix: ws, Engram: &storage.Engram{ID: dst, Concept: "first"}},
		{WSPrefix: other, Engram: &storage.Engram{ID: dst, Concept: "second"}},
		item(ws, storage.RelSupports), item(other, storage.RelContradicts), item(ws, storage.RelContradicts),
	})
	for i, err := range errs[:4] {
		if err != nil {
			t.Errorf("item %d: %v", i, err)
		}
	}
	if !errors.Is(errs[4], storage.ErrAssocRelTypeCollision) {
		t.Errorf("accepted overlapping source and key: %v", errs)
	}
	conflicts := []storage.EngramBatchItem{item(other, storage.RelSupports), item(ws, storage.RelContradicts)}
	for _, conflict := range conflicts {
		eng := conflict.Engram
		eng.Associations = append(eng.Associations, storage.Association{TargetID: dst, RelType: storage.RelSupports, Weight: 0.3})
	}
	_, errs = store.WriteEngramBatch(ctx, conflicts)
	for i, err := range errs {
		if !errors.Is(err, storage.ErrAssocRelTypeCollision) {
			t.Errorf("item %d conflicts with a stored edge, got %v", i, err)
		}
	}
	for vault, want := range map[[8]byte]storage.RelType{ws: storage.RelSupports, other: storage.RelContradicts} {
		edges, err := store.GetAssociations(ctx, vault, []storage.ULID{src}, 10)
		if err != nil || len(edges[src]) != 1 || edges[src][0].RelType != want {
			t.Errorf("want %d, got %v, %v", want, edges, err)
		}
	}
}
