package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func TestResolveForkReplicatedCommit(t *testing.T) {
	ps := openTestStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("default")
	write := func(content string) ULID {
		t.Helper()
		id, err := ps.WriteEngram(ctx, ws, &Engram{Concept: content, Content: content})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	root, keep, rival := write("first"), write("second"), write("third")
	link := func(src ULID, rel RelType, weight float32) {
		t.Helper()
		if err := ps.WriteAssociation(ctx, ws, src, root, &Association{TargetID: root, RelType: rel, Weight: weight}); err != nil {
			t.Fatal(err)
		}
	}
	link(keep, RelSupersedes, 1)
	link(rival, RelSupersedes, 1)
	link(rival, RelSupersedes, 0.6)
	link(rival, RelSupports, 0.8)
	ps.DrainProvenance()
	failed := errors.New("replication refused")
	plan := ForkResolution{Root: root, Keep: keep, Rivals: []ULID{rival}, Retire: true}
	ps.repLogCommit = func(_ *pebble.Batch, commit func() error) error { return failed }
	if err := ps.ResolveFork(ctx, ws, plan); !errors.Is(err, failed) {
		t.Fatalf("replication failure: %v", err)
	}
	if ids, err := ps.SupersedersOf(ctx, ws, root); err != nil || len(ids) != 2 {
		t.Fatalf("edges after refusal: %v, %v", ids, err)
	}
	if eng, err := ps.GetEngram(ctx, ws, rival); err != nil || eng.State != StateActive || !eng.ValidUntil.IsZero() {
		t.Fatalf("rival after refusal: %+v, %v", eng, err)
	}
	commits := 0
	ps.repLogCommit = func(_ *pebble.Batch, commit func() error) error { commits++; return commit() }
	if err := ps.ResolveFork(ctx, ws, plan); err != nil {
		t.Fatal(err)
	}
	if commits != 1 {
		t.Fatalf("commits: %d", commits)
	}
	if ids, err := ps.SupersedersOf(ctx, ws, root); err != nil || len(ids) != 1 || ids[0] != keep {
		t.Fatalf("successors: %v, %v", ids, err)
	}
	edges, err := ps.GetAssociations(ctx, ws, []ULID{rival}, 0)
	if err != nil || len(edges[rival]) != 1 || edges[rival][0].RelType != RelSupports {
		t.Fatalf("remaining edges: %+v, %v", edges, err)
	}
	if w, err := ps.GetAssocWeight(ctx, ws, rival, root); err != nil || w != 0.8 {
		t.Fatalf("remaining weight: %v, %v", w, err)
	}
	if eng, err := ps.GetEngram(ctx, ws, rival); err != nil || eng.State != StateSoftDeleted || eng.ValidUntil.IsZero() {
		t.Fatalf("rival: %+v, %v", eng, err)
	}
}

func TestForkRetirementPreservesInlineDataAndSameTickAudit(t *testing.T) {
	ps := openTestStore(t)
	ctx := t.Context()
	ws := ps.VaultPrefix("default")
	ps.decayNow = func() time.Time { return time.Unix(1900000000, 0) }
	write := func(name string) ULID {
		t.Helper()
		id, err := ps.WriteEngram(ctx, ws, &Engram{Concept: name, Content: name})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	root, keep, rival := write("first"), write("second"), write("third")
	seedInline := func(id ULID) {
		t.Helper()
		eng, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		eng.Embedding = []float32{1, 0, 0}
		eng.Associations = []Association{{TargetID: keep, RelType: RelSupports, Weight: 1}}
		raw, err := encodeRecordV1(eng)
		if err != nil {
			t.Fatal(err)
		}
		if err := ps.db.Set(keys.EngramKey(ws, id), raw, pebble.Sync); err != nil {
			t.Fatal(err)
		}
	}
	checkInline := func(id ULID) {
		t.Helper()
		got, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil || len(got.Embedding) != 3 || got.Embedding[0] != 1 || len(got.Associations) != 1 || got.Associations[0].TargetID != keep {
			t.Errorf("retired record: %+v, %v", got, err)
		}
	}
	seedInline(rival)
	link := func(id ULID) {
		t.Helper()
		if err := ps.WriteAssociation(ctx, ws, id, root, &Association{TargetID: root, RelType: RelSupersedes, Weight: 1}); err != nil {
			t.Fatal(err)
		}
	}
	link(keep)
	for _, retire := range []bool{false, true} {
		link(rival)
		if err := ps.ResolveFork(ctx, ws, ForkResolution{Root: root, Keep: keep, Rivals: []ULID{rival}, Retire: retire}); err != nil {
			t.Fatal(err)
		}
	}
	checkInline(rival)
	batched := write("fourth")
	seedInline(batched)
	batch := ps.NewBatch()
	defer batch.Discard()
	if err := batch.SupersedeEngram(ctx, ws, batched, ps.now()); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(); err != nil {
		t.Fatal(err)
	}
	checkInline(batched)
	entries, err := ps.ProvenanceStore().Get(ctx, ws, rival)
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, entry := range entries {
		if entry.Operation == "resolve-fork" {
			notes = append(notes, entry.Note)
		}
	}
	if len(notes) != 2 || !strings.HasPrefix(notes[0], "unlink") || !strings.HasPrefix(notes[1], "retire_other") {
		t.Fatalf("audit: %v", notes)
	}
}

func TestResolveForkRejectsMovedOrExpiredKeptHead(t *testing.T) {
	ps := openTestStore(t)
	ctx := t.Context()
	ws := ps.VaultPrefix("default")
	var ids []ULID
	for _, name := range []string{"root", "keep", "rival", "head"} {
		id, err := ps.WriteEngram(ctx, ws, &Engram{Concept: name, Content: name})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	root, keep, rival, head := ids[0], ids[1], ids[2], ids[3]
	link := func(src, dst ULID) {
		t.Helper()
		if err := ps.WriteAssociation(ctx, ws, src, dst, &Association{TargetID: dst, RelType: RelSupersedes, Weight: 1}); err != nil {
			t.Fatal(err)
		}
	}
	link(keep, root)
	link(rival, root)
	req := ForkResolution{Root: root, Keep: keep, Rivals: []ULID{rival}, Retire: true}
	link(head, keep)
	if err := ps.ResolveFork(ctx, ws, req); !errors.Is(err, ErrForkChanged) {
		t.Fatalf("moved head: %v", err)
	}
	req.KeepDescendants = []ULID{head}
	ps.decayNow = func() time.Time { return time.Unix(1900000001, 0) }
	if _, err := ps.StampValidUntil(ctx, ws, head, time.Unix(1900000000, 0), false); err != nil {
		t.Fatal(err)
	}
	if err := ps.ResolveFork(ctx, ws, req); !errors.Is(err, ErrForkChanged) {
		t.Fatalf("expired head: %v", err)
	}
	if got, err := ps.GetEngramUncached(ctx, ws, rival); err != nil || got.State != StateActive {
		t.Fatalf("rival after refusal: %+v, %v", got, err)
	}
}
