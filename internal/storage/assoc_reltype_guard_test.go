package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestWriteAssociation_RelTypeCollisionRefused is the #771 reproduction: two
// link() calls between the same (src, dst) pair at the same weight collide on
// the same 0x03/0x04 key (RelType lives only in the value), so the second
// write silently REPLACES the first RelType instead of coexisting with it.
// The "honest first increment" (#771) is a write-path guard that refuses the
// second write instead of destroying the first declaration silently.
func TestWriteAssociation_RelTypeCollisionRefused(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("reltype-collision")

	src, dst := NewULID(), NewULID()
	seedEndpoints(t, store, ws, src, dst)

	now := time.Now()
	contradicts := &Association{
		TargetID: dst, RelType: RelContradicts, Weight: 1.0,
		Confidence: 1.0, CreatedAt: now,
	}
	if err := store.WriteAssociation(ctx, ws, src, dst, contradicts); err != nil {
		t.Fatalf("write contradicts: %v", err)
	}

	supersedes := &Association{
		TargetID: dst, RelType: RelSupersedes, Weight: 1.0, // SAME weight
		Confidence: 1.0, CreatedAt: now,
	}
	err := store.WriteAssociation(ctx, ws, src, dst, supersedes)
	if err == nil {
		t.Fatal("WriteAssociation: want an error refusing the collision, got nil — " +
			"the contradicts edge was silently replaced by supersedes (#771)")
	}
	if !errors.Is(err, ErrAssocRelTypeCollision) {
		t.Fatalf("WriteAssociation err = %v, want ErrAssocRelTypeCollision", err)
	}

	// The original declaration must survive untouched.
	assocs, gerr := store.GetAssociations(ctx, ws, []ULID{src}, 0)
	if gerr != nil {
		t.Fatalf("GetAssociations: %v", gerr)
	}
	got := assocs[src]
	if len(got) != 1 || got[0].RelType != RelContradicts {
		t.Fatalf("edges after refused collision: got %+v, want exactly one RelContradicts edge", got)
	}
}

// TestWriteAssociation_SameRelTypeSameWeightIsIdempotent: re-writing the SAME
// RelType at the SAME weight (e.g. to bump confidence) is not a collision and
// must still succeed.
func TestWriteAssociation_SameRelTypeSameWeightIsIdempotent(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("reltype-idempotent")

	src, dst := NewULID(), NewULID()
	seedEndpoints(t, store, ws, src, dst)

	now := time.Now()
	first := &Association{TargetID: dst, RelType: RelSupports, Weight: 0.7, Confidence: 0.5, CreatedAt: now}
	if err := store.WriteAssociation(ctx, ws, src, dst, first); err != nil {
		t.Fatalf("first write: %v", err)
	}

	second := &Association{TargetID: dst, RelType: RelSupports, Weight: 0.7, Confidence: 0.9, CreatedAt: now}
	if err := store.WriteAssociation(ctx, ws, src, dst, second); err != nil {
		t.Fatalf("same-RelType re-write at the same weight must not be refused: %v", err)
	}
}

// TestWriteAssociation_DifferentWeightNoCollision: the classic case of two
// distinct RelTypes at DIFFERENT weights never collides — this is what the
// #764 conflict-corpus tests already rely on (their own comment names this as
// the workaround for #771).
func TestWriteAssociation_DifferentWeightNoCollision(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("reltype-distinct-weight")

	src, dst := NewULID(), NewULID()
	seedEndpoints(t, store, ws, src, dst)

	now := time.Now()
	contradicts := &Association{TargetID: dst, RelType: RelContradicts, Weight: 1.0, Confidence: 1.0, CreatedAt: now}
	if err := store.WriteAssociation(ctx, ws, src, dst, contradicts); err != nil {
		t.Fatalf("write contradicts: %v", err)
	}
	supersedes := &Association{TargetID: dst, RelType: RelSupersedes, Weight: 0.9, Confidence: 1.0, CreatedAt: now}
	if err := store.WriteAssociation(ctx, ws, src, dst, supersedes); err != nil {
		t.Fatalf("distinct-weight write must not be refused: %v", err)
	}
}

func TestQueuedAssociationCollisions(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	ws := store.VaultPrefix("ceramics")
	dst := writeRMWFixture(t, store, ws, "sample")
	first := Association{TargetID: dst, RelType: RelSupports, Weight: 1}
	other := Association{TargetID: dst, RelType: RelDependsOn, Weight: 2}
	for _, kind := range []string{"single", "bulk", "inline and explicit", "explicit pair"} {
		t.Run(kind, func(t *testing.T) {
			eng := &Engram{ID: NewULID(), Concept: "schedule", Content: "glaze", Associations: []Association{first, other}}
			var err error
			switch kind {
			case "single":
				_, err = store.WriteEngram(ctx, ws, eng)
			case "bulk":
				_, errs := store.WriteEngramBatch(ctx, []EngramBatchItem{{WSPrefix: ws, Engram: eng}, {WSPrefix: ws, Engram: &Engram{Concept: "neighbor", Content: "safe"}}})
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
			if !errors.Is(err, ErrAssocRelTypeCollision) {
				t.Errorf("expected collision, got %v", err)
			}
			if _, err := store.GetEngramUncached(ctx, ws, eng.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("conflicting write committed source %s", eng.ID)
			}
		})
	}
}

func TestInlineWritesHonorExistingTypesAndEvictWarmLists(t *testing.T) {
	for _, mode := range []string{"single", "bulk", "atomic"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := newTestStore(t)
			ws := store.VaultPrefix("ceramics")
			dst := writeRMWFixture(t, store, ws, "target")
			src := writeRMWFixture(t, store, ws, "source")
			anchor := writeRMWFixture(t, store, ws, "anchor")
			if err := store.WriteAssociation(ctx, ws, src, anchor, &Association{RelType: RelRelatesTo, Weight: 0.3}); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteAssociation(ctx, ws, anchor, dst, &Association{RelType: RelRelatesTo, Weight: 0.3}); err != nil {
				t.Fatal(err)
			}
			checkLists := func(n int) {
				t.Helper()
				if fwd, err := store.GetAssociations(ctx, ws, []ULID{src}, 10); err != nil || len(fwd[src]) != n {
					t.Errorf("forward want %d, got %v, %v", n, fwd[src], err)
				}
				if rev, err := store.GetRankingNeighbors(ctx, ws, []ULID{dst}, 10); err != nil || len(rev[dst]) != n {
					t.Errorf("reverse want %d, got %v, %v", n, rev, err)
				}
			}
			write := func(typ RelType) error {
				eng := &Engram{ID: src, Concept: "source", Content: "sample", Associations: []Association{{TargetID: dst, RelType: typ, Weight: 0.8}}}
				switch mode {
				case "single":
					_, err := store.WriteEngram(ctx, ws, eng)
					return err
				case "bulk":
					_, errs := store.WriteEngramBatch(ctx, []EngramBatchItem{{WSPrefix: ws, Engram: eng}})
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
			if err := write(RelRelatesTo); err != nil {
				t.Fatal(err)
			}
			checkLists(2)
			if err := write(RelContradicts); !errors.Is(err, ErrAssocRelTypeCollision) {
				t.Errorf("conflict with stored relation: %v", err)
			}
			if err := write(RelRelatesTo); err != nil {
				t.Fatalf("same relation refused: %v", err)
			}
		})
	}
}

func TestBulkRepeatSourceSeparatesVaultsAndRejectsConflict(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	ws, other := store.VaultPrefix("ceramics"), store.VaultPrefix("glass")
	src, dst := NewULID(), NewULID()
	item := func(vault [8]byte, kind RelType) EngramBatchItem {
		return EngramBatchItem{WSPrefix: vault, Engram: &Engram{ID: src, Concept: "sample", Associations: []Association{{TargetID: dst, RelType: kind, Weight: 0.8}}}}
	}
	_, errs := store.WriteEngramBatch(ctx, []EngramBatchItem{
		{WSPrefix: ws, Engram: &Engram{ID: dst, Concept: "first"}},
		{WSPrefix: other, Engram: &Engram{ID: dst, Concept: "second"}},
		item(ws, RelSupports), item(other, RelContradicts), item(ws, RelContradicts),
	})
	for i, err := range errs[:4] {
		if err != nil {
			t.Errorf("item %d: %v", i, err)
		}
	}
	if !errors.Is(errs[4], ErrAssocRelTypeCollision) {
		t.Errorf("accepted overlapping source and key: %v", errs)
	}
	conflicts := []EngramBatchItem{item(other, RelSupports), item(ws, RelContradicts)}
	for _, conflict := range conflicts {
		eng := conflict.Engram
		eng.Associations = append(eng.Associations, Association{TargetID: dst, RelType: RelSupports, Weight: 0.3})
	}
	_, errs = store.WriteEngramBatch(ctx, conflicts)
	for i, err := range errs {
		if !errors.Is(err, ErrAssocRelTypeCollision) {
			t.Errorf("item %d conflicts with a stored edge, got %v", i, err)
		}
	}
	for vault, want := range map[[8]byte]RelType{ws: RelSupports, other: RelContradicts} {
		edges, err := store.GetAssociations(ctx, vault, []ULID{src}, 10)
		if err != nil || len(edges[src]) != 1 || edges[src][0].RelType != want {
			t.Errorf("want %d, got %v, %v", want, edges, err)
		}
	}
}
