package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage/keys"
)

// TestSTO12_BatchWriteAssociationAcceptsSameBatchEngram pins the exception the
// batch variant must make. RememberChild and Evolve queue WriteEngram and
// WriteAssociation into the SAME uncommitted batch so they land atomically —
// the engram's 0x01 key is not readable from Pebble until Commit, so a
// DB-read-only guard would reject every atomic child-append and every evolve.
func TestSTO12_BatchWriteAssociationAcceptsSameBatchEngram(t *testing.T) {
	ps := newTestStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("sto31-batch")

	parent := NewULID()
	seedEndpoints(t, ps, ws, parent)

	child := NewULID()
	batch := ps.NewBatch()
	defer batch.Discard()
	if err := batch.WriteEngram(ctx, ws, &Engram{ID: child, Concept: "child", Content: "child content"}); err != nil {
		t.Fatalf("batch WriteEngram: %v", err)
	}
	if err := batch.WriteAssociation(ctx, ws, child, parent, &Association{
		TargetID: parent, RelType: RelIsPartOf, Weight: 1, Confidence: 1, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("batch WriteAssociation for an engram queued in the same batch must succeed, got %v", err)
	}

	// A target that exists nowhere is still refused.
	if err := batch.WriteAssociation(ctx, ws, child, NewULID(), &Association{
		TargetID: NewULID(), RelType: RelRelatesTo, Weight: 0.3, Confidence: 1, CreatedAt: time.Now(),
	}); !errors.Is(err, ErrDanglingEndpoint) {
		t.Fatalf("want ErrDanglingEndpoint for a target in neither the batch nor the DB, got %v", err)
	}

	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if w, _ := ps.GetAssocWeight(ctx, ws, child, parent); w == 0 {
		t.Fatal("the atomic child->parent edge was not committed")
	}
}

// TestSTO12_DeleteEngramCascadesArchivedEdges pins the 0x25 cascade in both
// directions. Before this fix DeleteEngram scanned 0x03 and 0x04 only.
//
// THIS TEST IS THE ONLY PIN ON THAT CASCADE. Do not assume the engine-level
// table covers it: ablating BOTH PrefixIterator loops in DeleteEngram leaves
// ./internal/engine entirely green, including
// TestSTO12_NoDanglingAssociationEdges' "archived edge whose target is
// hard-deleted" case — because RestoreArchivedEdges reaps the unrestorable 0x25
// row per target on the way past, so the end-to-end census comes back clean
// even with the cascade removed. The layer is pinned; the table case is not its
// pin. Same masking shape as the FTS cascade, which is why
// TestSTO12_HardDeletePathsCleanTheSearchIndexes exists separately.
func TestSTO12_DeleteEngramCascadesArchivedEdges(t *testing.T) {
	ps := newTestStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("sto31-archive-cascade")

	victim, other := NewULID(), NewULID()
	seedEndpoints(t, ps, ws, victim, other)

	now := time.Now()
	lastAct := int32(now.Add(-24 * time.Hour).Unix())
	av := encodeArchiveValue(RelSupports, 0.9, now.Add(-72*time.Hour), lastAct, 0.9, 10, 0)
	// victim as archive SOURCE and as archive TARGET.
	if err := ps.db.Set(keys.ArchiveAssocKey(ws, [16]byte(victim), [16]byte(other)), av[:], nil); err != nil {
		t.Fatal(err)
	}
	if err := ps.db.Set(keys.ArchiveAssocKey(ws, [16]byte(other), [16]byte(victim)), av[:], nil); err != nil {
		t.Fatal(err)
	}

	if _, err := ps.DeleteEngram(ctx, ws, victim); err != nil {
		t.Fatalf("DeleteEngram: %v", err)
	}

	for _, k := range [][]byte{
		keys.ArchiveAssocKey(ws, [16]byte(victim), [16]byte(other)),
		keys.ArchiveAssocKey(ws, [16]byte(other), [16]byte(victim)),
	} {
		if _, closer, err := ps.db.Get(k); err == nil {
			_ = closer.Close()
			t.Errorf("0x25 archive row survived the hard delete of one of its endpoints: %x", k)
		}
	}
}

// TestSTO12_RestoreArchivedEdgesDoesNotResurrectDeadTargets pins the third
// creator. A restore stamps restoredAt, and GCArchivedEdges requires
// restoredAt == 0 — so a restored-then-re-archived dangling edge would be
// PERMANENTLY exempt from collection.
func TestSTO12_RestoreArchivedEdgesDoesNotResurrectDeadTargets(t *testing.T) {
	ps := newTestStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("sto31-restore")

	src, deadDst := NewULID(), NewULID()
	seedEndpoints(t, ps, ws, src)

	now := time.Now()
	av := encodeArchiveValue(RelSupports, 0.9, now.Add(-72*time.Hour),
		int32(now.Add(-24*time.Hour).Unix()), 0.9, 10, 0)
	if err := ps.db.Set(keys.ArchiveAssocKey(ws, [16]byte(src), [16]byte(deadDst)), av[:], nil); err != nil {
		t.Fatal(err)
	}
	ps.archiveBloom.Add([16]byte(src))

	restored, err := ps.RestoreArchivedEdges(ctx, ws, [16]byte(src), 10)
	if err != nil {
		t.Fatalf("RestoreArchivedEdges: %v", err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored %d edge(s) to an engram that does not exist", len(restored))
	}
	if w, _ := ps.GetAssocWeight(ctx, ws, src, deadDst); w != 0 {
		t.Fatalf("a dangling live edge was written by the restore path: w=%v", w)
	}
	// The unrecoverable archive row is reaped, not left to be rescanned on
	// every future recall.
	if _, closer, gerr := ps.db.Get(keys.ArchiveAssocKey(ws, [16]byte(src), [16]byte(deadDst))); gerr == nil {
		_ = closer.Close()
		t.Error("archive row whose target can never exist again was left in place")
	}
}
