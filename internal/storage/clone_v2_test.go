package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/stretchr/testify/require"
)

func TestCloneVaultData_AllPrefixesCopied(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()

	wsSource := store.VaultPrefix("source-vault")
	wsTarget := store.VaultPrefix("target-vault")

	eng := &storage.Engram{
		Concept: "test concept",
		Content: "test content body",
		Tags:    []string{"alpha"},
	}
	id, err := store.WriteEngram(ctx, wsSource, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	if err := store.WriteVaultName(wsTarget, "target-vault"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}
	copied, err := store.CloneVaultData(ctx, wsSource, wsTarget, nil)
	if err != nil {
		t.Fatalf("CloneVaultData: %v", err)
	}
	if copied != 1 {
		t.Errorf("expected 1 engram copied, got %d", copied)
	}

	got, err := store.GetEngram(ctx, wsTarget, id)
	if err != nil {
		t.Fatalf("GetEngram in target: %v", err)
	}
	if got.Concept != eng.Concept {
		t.Errorf("concept mismatch: got %q, want %q", got.Concept, eng.Concept)
	}
	if got.Content != eng.Content {
		t.Errorf("content mismatch: got %q, want %q", got.Content, eng.Content)
	}
}

func TestCloneVaultData_AccessCountReset(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()

	wsSource := store.VaultPrefix("src-ac")
	wsTarget := store.VaultPrefix("dst-ac")

	now := time.Date(2026, 2, 17, 15, 0, 0, 0, time.UTC)
	created := now.Add(-48 * time.Hour)
	eng := &storage.Engram{
		Concept:     "access count test",
		Content:     "some content",
		AccessCount: 42,
		LastAccess:  now,
		CreatedAt:   created,
		UpdatedAt:   created,
	}
	id, err := store.WriteEngram(ctx, wsSource, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	if err := store.WriteVaultName(wsTarget, "dst-ac"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}
	if _, err := store.CloneVaultData(ctx, wsSource, wsTarget, nil); err != nil {
		t.Fatalf("CloneVaultData: %v", err)
	}

	meta, err := store.GetMetadata(ctx, wsTarget, []storage.ULID{id})
	require.NoError(t, err)
	require.NotNil(t, meta[0])
	require.Zero(t, meta[0].AccessCount)
	require.True(t, meta[0].LastAccess.Equal(now))

	got, err := store.GetEngram(ctx, wsTarget, id)
	if err != nil {
		t.Fatalf("GetEngram target: %v", err)
	}

	if got.AccessCount != 0 {
		t.Errorf("AccessCount should be 0 after clone, got %d", got.AccessCount)
	}
	if !got.LastAccess.Equal(now) {
		t.Errorf("LastAccess should be carried over from the source, got %v want %v",
			got.LastAccess.UTC(), now.UTC())
	}
	if !got.LastAccess.After(got.CreatedAt) {
		t.Errorf("LastAccess (%v) should still be after CreatedAt (%v) — the source's relative recency must survive the clone",
			got.LastAccess.UTC(), got.CreatedAt.UTC())
	}
}

func TestMergeVaultData_AllMemoriesInTarget(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()

	wsSrc := store.VaultPrefix("merge-src")
	wsDst := store.VaultPrefix("merge-dst")

	srcIDs := make([]storage.ULID, 2)
	for i := 0; i < 2; i++ {
		id, err := store.WriteEngram(ctx, wsSrc, &storage.Engram{
			Concept: "src concept",
			Content: "src content",
		})
		if err != nil {
			t.Fatalf("WriteEngram src[%d]: %v", i, err)
		}
		srcIDs[i] = id
	}

	dstID, err := store.WriteEngram(ctx, wsDst, &storage.Engram{
		Concept: "dst concept",
		Content: "dst content",
	})
	if err != nil {
		t.Fatalf("WriteEngram dst: %v", err)
	}

	merged, err := store.MergeVaultData(ctx, wsSrc, wsDst, nil)
	if err != nil {
		t.Fatalf("MergeVaultData: %v", err)
	}
	if merged != 2 {
		t.Errorf("expected 2 engrams merged, got %d", merged)
	}

	allIDs := append(srcIDs, dstID)
	for _, id := range allIDs {
		got, err := store.GetEngram(ctx, wsDst, id)
		if err != nil {
			t.Fatalf("GetEngram target id=%v: %v", id, err)
		}
		if got == nil {
			t.Errorf("engram %v not found in target after merge", id)
		}
	}
}

func TestMergeVaultData_AccessCountPreserved(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()

	wsSrc := store.VaultPrefix("merge-ac-src")
	wsDst := store.VaultPrefix("merge-ac-dst")

	now := time.Now()
	eng := &storage.Engram{
		Concept:     "preserve access",
		Content:     "content",
		AccessCount: 17,
		LastAccess:  now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	id, err := store.WriteEngram(ctx, wsSrc, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	if _, err := store.MergeVaultData(ctx, wsSrc, wsDst, nil); err != nil {
		t.Fatalf("MergeVaultData: %v", err)
	}

	got, err := store.GetEngram(ctx, wsDst, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}

	if got.AccessCount != 17 {
		t.Errorf("AccessCount should be preserved (17) after merge, got %d", got.AccessCount)
	}
	if got.LastAccess.IsZero() {
		t.Error("LastAccess should not be zero after merge")
	}
}

func TestMergeVaultData_ULIDCollisionSkipsSource(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()

	wsSrc := store.VaultPrefix("coll-src")
	wsDst := store.VaultPrefix("coll-dst")

	srcEng := &storage.Engram{
		Concept:   "SOURCE concept",
		Content:   "source content",
		Tags:      []string{"source-only"},
		Embedding: []float32{1, 0, 0},
	}
	id, err := store.WriteEngram(ctx, wsSrc, srcEng)
	if err != nil {
		t.Fatalf("WriteEngram src: %v", err)
	}

	dstEng := &storage.Engram{
		ID:        id,
		Concept:   "TARGET concept",
		Content:   "target content",
		Embedding: []float32{0, 1, 0},
	}
	_, err = store.WriteEngram(ctx, wsDst, dstEng)
	if err != nil {
		t.Fatalf("WriteEngram dst: %v", err)
	}

	merged, err := store.MergeVaultData(ctx, wsSrc, wsDst, nil)
	if err != nil {
		t.Fatalf("MergeVaultData: %v", err)
	}

	if merged != 0 {
		t.Errorf("expected 0 engrams merged (all collisions), got %d", merged)
	}

	got, err := store.GetEngram(ctx, wsDst, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	if got.Concept != "TARGET concept" {
		t.Errorf("expected target concept to be preserved, got %q", got.Concept)
	}
	vector, err := store.GetEmbedding(ctx, wsDst, id)
	require.NoError(t, err)
	require.Equal(t, dstEng.Embedding, vector)
	ids, err := store.ListByTagInRange(ctx, wsDst, "source-only", time.Time{}, time.Time{}, 10)
	require.NoError(t, err)
	require.Empty(t, ids)
}

func TestCloneVaultData_CrossVaultIsolation(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()

	wsSrc := store.VaultPrefix("iso-src")
	wsDst := store.VaultPrefix("iso-dst")

	var srcIDs []storage.ULID
	for i := 0; i < 2; i++ {
		id, err := store.WriteEngram(ctx, wsSrc, &storage.Engram{
			Concept: "source concept",
			Content: "source content",
		})
		if err != nil {
			t.Fatalf("WriteEngram src[%d]: %v", i, err)
		}
		srcIDs = append(srcIDs, id)
	}

	srcCountBefore := store.GetVaultCount(ctx, wsSrc)

	if err := store.WriteVaultName(wsDst, "iso-dst"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}
	if _, err := store.CloneVaultData(ctx, wsSrc, wsDst, nil); err != nil {
		t.Fatalf("CloneVaultData: %v", err)
	}

	for _, id := range srcIDs {
		got, err := store.GetEngram(ctx, wsSrc, id)
		if err != nil {
			t.Fatalf("GetEngram src %v: %v", id, err)
		}
		if got == nil {
			t.Errorf("source engram %v was deleted by clone", id)
		}
	}

	srcCountAfter := store.GetVaultCount(ctx, wsSrc)
	if srcCountAfter != srcCountBefore {
		t.Errorf("source vault count changed from %d to %d after clone", srcCountBefore, srcCountAfter)
	}
}

func TestVaultCopyCarriesVectorsAndOrder(t *testing.T) {
	ctx := t.Context()
	store := newV2Store(t)
	src := store.VaultPrefix("library")
	require.NoError(t, store.WriteVaultName(src, "library"))
	spec := codec.SpaceSpec{Provider: "local", Model: "atlas-v1", Dim: 3}
	_, err := store.RegisterSpace(ctx, src, spec)
	require.NoError(t, err)
	require.NoError(t, store.SetActiveSpacePtr(ctx, src, codec.ActiveSpacePtr{ServingSpaceID: spec.SpaceID(), HasServing: true, Epoch: 1}, 0))
	parent, err := store.WriteEngram(ctx, src, &storage.Engram{Concept: "atlas", Content: "seas", Summary: "ocean maps", Embedding: []float32{1, 0, 0}})
	require.NoError(t, err)
	child, err := store.WriteEngram(ctx, src, &storage.Engram{Concept: "chart", Content: "soundings"})
	require.NoError(t, err)
	require.NoError(t, store.WriteOrdinal(ctx, src, parent, child, 8))

	episodes := store.EpisodicStore
	ep, err := episodes.CreateEpisode(ctx, src, "sailing")
	require.NoError(t, err)
	_, err = episodes.AppendFrame(ctx, src, ep.ID, parent, "reference")
	require.NoError(t, err)
	require.NoError(t, episodes.CloseEpisode(ctx, src, ep.ID))
	for _, name := range []string{"clone", "merge"} {
		t.Run(name, func(t *testing.T) {
			dst := store.VaultPrefix(name)
			copyData := store.CloneVaultData
			if name == "merge" {
				copyData = store.MergeVaultData
			}
			n, err := copyData(ctx, src, dst, nil)
			require.NoError(t, err)
			require.EqualValues(t, 2, n)
			vector, err := store.GetEmbedding(ctx, dst, parent)
			require.NoError(t, err)
			require.Equal(t, []float32{1, 0, 0}, vector)
			model, err := store.GetEmbedModel(dst)
			require.NoError(t, err)
			require.Equal(t, "atlas-v1", model)
			got, err := store.GetEngram(ctx, dst, parent)
			require.NoError(t, err)
			require.Equal(t, "ocean maps", got.Summary)
			order, ok, err := store.ReadOrdinal(ctx, dst, parent, child)
			require.NoError(t, err)
			require.True(t, ok)
			require.EqualValues(t, 8, order)
			frames, err := episodes.ListFrames(ctx, dst, ep.ID)
			require.NoError(t, err)
			require.Len(t, frames, 1)
			require.Equal(t, parent, frames[0].EngramID)
			copied, err := episodes.GetEpisode(ctx, dst, ep.ID)
			require.NoError(t, err)
			require.NotNil(t, copied.ClosedAt)
			require.Equal(t, 1, copied.FrameCount)
		})
	}
}
