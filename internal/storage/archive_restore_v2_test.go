package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/stretchr/testify/require"
)

func archiveViaDecay(t *testing.T, store *v2bridge.Store, ctx context.Context, ws [8]byte, src, dst storage.ULID, relType storage.RelType) {
	t.Helper()
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID:      dst,
		Weight:        0.8,
		RelType:       relType,
		LastActivated: int32(time.Now().Add(-48 * time.Hour).Unix()),
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}
	if _, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.3, 0.05); err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}
	if w, _ := store.GetAssocWeight(ctx, ws, src, dst); w > 0 {
		t.Fatalf("precondition failed: edge is still live (w=%v), not archived", w)
	}
}

func TestArchiveRestore_SymmetricEdgeRestorableFromEitherEndpoint(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("archive-restore-either-end")

	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	archiveViaDecay(t, store, ctx, ws, src, dst, storage.RelRelatesTo)

	restored, err := store.RestoreArchivedEdges(ctx, ws, [16]byte(dst), 10)
	if err != nil {
		t.Fatalf("RestoreArchivedEdges from destination: %v", err)
	}
	if len(restored) != 1 {
		t.Fatalf("expected 1 edge restored from the destination side, got %d", len(restored))
	}

	w, err := store.GetAssocWeight(ctx, ws, dst, src)
	if err != nil || w <= 0 {
		t.Errorf("edge not restored to live index after destination-side restore: w=%v err=%v", w, err)
	}
}

func TestArchiveRestore_DirectionalEdgeNotMirrored(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("archive-directional-not-mirrored")

	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	archiveViaDecay(t, store, ctx, ws, src, dst, storage.RelSupports)

	if archiveRowExists(t, store, ws, dst, src) {
		t.Error("directional edge must not be mirrored under ws|dst|src")
	}

	restored, err := store.RestoreArchivedEdges(ctx, ws, [16]byte(dst), 10)
	if err != nil {
		t.Fatalf("RestoreArchivedEdges from destination: %v", err)
	}
	if len(restored) != 0 {
		t.Errorf("a directional edge was restored from its non-authored endpoint: %d", len(restored))
	}
}

func TestArchiveRestore_RestoreDeletesBothArchiveRows(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("archive-restore-both-rows")

	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	archiveViaDecay(t, store, ctx, ws, src, dst, storage.RelContradicts)

	if _, err := store.RestoreArchivedEdges(ctx, ws, [16]byte(src), 10); err != nil {
		t.Fatalf("RestoreArchivedEdges: %v", err)
	}

	if archiveRowExists(t, store, ws, src, dst) {
		t.Error("primary archive row survived a restore triggered from its own side")
	}
	if archiveRowExists(t, store, ws, dst, src) {
		t.Error("mirror archive row survived restore — a stale duplicate with restoredAt==0 remains")
	}
}

func TestArchiveRestore_ConcurrentRestoreAndGC(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("archive-restore-vs-gc")

	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	archiveViaDecay(t, store, ctx, ws, src, dst, storage.RelCoActivated)

	pruned, err := store.GCArchivedEdges(ctx, ws)
	if err != nil {
		t.Fatalf("GCArchivedEdges (pre-restore): %v", err)
	}
	if pruned != 0 {
		t.Fatalf("GC pruned %d row(s) that a restore still needed", pruned)
	}

	restored, err := store.RestoreArchivedEdges(ctx, ws, [16]byte(dst), 10)
	if err != nil {
		t.Fatalf("RestoreArchivedEdges: %v", err)
	}
	if len(restored) != 1 {
		t.Fatalf("expected 1 restored edge, got %d", len(restored))
	}

	pruned, err = store.GCArchivedEdges(ctx, ws)
	if err != nil {
		t.Fatalf("GCArchivedEdges (post-restore): %v", err)
	}
	if pruned != 0 {
		t.Errorf("GC found %d row(s) to prune after both archive rows were already retired by restore", pruned)
	}

	if w, err := store.GetAssocWeight(ctx, ws, dst, src); err != nil || w <= 0 {
		t.Errorf("restored edge not live after both GC passes: w=%v err=%v", w, err)
	}
}

func archiveRowExists(t *testing.T, store *v2bridge.Store, ws [8]byte, a, b storage.ULID) bool {
	t.Helper()
	view, err := store.Pin(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	rows, err := view.ExportAuthoritative(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, src, _, dst, err := prefix.ParseArchiveAssocKey(row.Key); err == nil && src == prefix.ID16(a) && dst == prefix.ID16(b) {
			return true
		}
	}
	return false
}

func TestRestoreArchivedEdges_RestoresTopByConsolidation(t *testing.T) {
	store := newV2Store(t)
	ctx := t.Context()
	ws := store.VaultPrefix("ranked-restore")
	src, first, second, deep := storage.NewULID(), storage.NewULID(), storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, first, second, deep)
	for _, pair := range []struct {
		from, to storage.ULID
		weight   float32
	}{{src, first, 0.5}, {src, second, 0.9}, {second, deep, 0.8}} {
		require.NoError(t, store.WriteAssociation(ctx, ws, pair.from, pair.to, &storage.Association{
			TargetID: pair.to, Weight: pair.weight, RelType: storage.RelSupports, LastActivated: int32(time.Now().Add(-48 * time.Hour).Unix()),
		}))
	}
	archived, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.3, 0.05)
	require.NoError(t, err)
	require.Equal(t, 3, archived)
	restored, err := store.RestoreArchivedEdgesTransitive(ctx, ws, src, 1, 1)
	require.NoError(t, err)
	require.Equal(t, []storage.ULID{second, deep}, restored)
	weight, err := store.GetAssocWeight(ctx, ws, src, second)
	require.NoError(t, err)
	require.InDelta(t, 0.225, weight, 1e-6)
	require.True(t, archiveRowExists(t, store, ws, src, first))
	_, err = store.DeleteEngram(ctx, ws, first)
	require.NoError(t, err)
	require.False(t, archiveRowExists(t, store, ws, src, first))
	left, err := store.RestoreArchivedEdges(ctx, ws, src, 10)
	require.NoError(t, err)
	require.Empty(t, left)
}
