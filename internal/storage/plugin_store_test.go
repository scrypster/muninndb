package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/stretchr/testify/require"
)

const digestFlagAll = uint16(0xFF)

func TestPendingEngramsExcludesCompleted(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("count-without-flag-vault")

	var ids []storage.ULID
	for i := 0; i < 3; i++ {
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "concept",
			Content: "content",
		})
		if err != nil {
			t.Fatalf("WriteEngram[%d]: %v", i, err)
		}
		ids = append(ids, id)
	}

	// Flag only the first engram.
	const flag = uint16(0x01)
	if err := store.SetDigestFlag(ctx, ws, ids[0], flag); err != nil {
		t.Fatalf("SetDigestFlag: %v", err)
	}

	work, err := store.PendingEngrams(ctx, flag, 1)
	if err != nil {
		t.Fatalf("PendingEngrams: %v", err)
	}
	// 2 of 3 engrams lack the flag.
	if work.Total != 2 || len(work.Ranges) != 2 {
		t.Errorf("pending = %d in %d ranges, want two single records", work.Total, len(work.Ranges))
	}
}

func TestCountWithFlag(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("count-with-flag-vault")

	var ids []storage.ULID
	for i := 0; i < 3; i++ {
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "concept",
			Content: "content",
		})
		if err != nil {
			t.Fatalf("WriteEngram[%d]: %v", i, err)
		}
		ids = append(ids, id)
	}

	// Flag only the second engram.
	const flag = uint16(0x01)
	if err := store.SetDigestFlag(ctx, ws, ids[1], flag); err != nil {
		t.Fatalf("SetDigestFlag: %v", err)
	}

	count, err := store.CountWithFlag(ctx, flag)
	if err != nil {
		t.Fatalf("CountWithFlag: %v", err)
	}
	if count != 1 {
		t.Errorf("CountWithFlag: got %d, want 1", count)
	}
}

func TestCountEmbeddedInVault(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	wsA := store.VaultPrefix("count-embedded-vault-a")
	wsB := store.VaultPrefix("count-embedded-vault-b")
	const flag = uint16(0x02)

	var idsA []storage.ULID
	for i := 0; i < 5; i++ {
		id, err := store.WriteEngram(ctx, wsA, &storage.Engram{Concept: "a", Content: "content"})
		if err != nil {
			t.Fatalf("WriteEngram A[%d]: %v", i, err)
		}
		idsA = append(idsA, id)
	}
	var idsB []storage.ULID
	for i := 0; i < 3; i++ {
		id, err := store.WriteEngram(ctx, wsB, &storage.Engram{Concept: "b", Content: "content"})
		if err != nil {
			t.Fatalf("WriteEngram B[%d]: %v", i, err)
		}
		idsB = append(idsB, id)
	}

	// Flag 2 of vault A's 5 engrams, and 1 of vault B's 3.
	for _, id := range idsA[:2] {
		if err := store.SetDigestFlag(ctx, wsA, id, flag); err != nil {
			t.Fatalf("SetDigestFlag A: %v", err)
		}
	}
	if err := store.SetDigestFlag(ctx, wsB, idsB[0], flag); err != nil {
		t.Fatalf("SetDigestFlag B: %v", err)
	}

	countA, err := store.CountEmbeddedInVault(ctx, wsA, flag)
	if err != nil {
		t.Fatalf("CountEmbeddedInVault A: %v", err)
	}
	if countA != 2 {
		t.Errorf("CountEmbeddedInVault A: got %d, want 2", countA)
	}

	countB, err := store.CountEmbeddedInVault(ctx, wsB, flag)
	if err != nil {
		t.Fatalf("CountEmbeddedInVault B: %v", err)
	}
	if countB != 1 {
		t.Errorf("CountEmbeddedInVault B: got %d, want 1", countB)
	}

	// Sanity: the global CountWithFlag sees BOTH vaults' flagged engrams
	// (3 total), which is exactly the cross-vault leakage a caller asking
	// for one vault's coverage must NOT see.
	globalCount, err := store.CountWithFlag(ctx, flag)
	if err != nil {
		t.Fatalf("CountWithFlag: %v", err)
	}
	if globalCount != 3 {
		t.Errorf("CountWithFlag (global, for contrast): got %d, want 3", globalCount)
	}
}

func TestDimFromLen(t *testing.T) {
	cases := []struct {
		n    int
		want types.EmbedDimension
	}{
		{0, types.EmbedNone},
		{384, types.Embed384},
		{768, types.Embed768},
		{1536, types.Embed1536},
		{3072, types.Embed3072},
		{512, types.EmbedOther},
		{1, types.EmbedOther},
	}
	for _, tc := range cases {
		got := storage.DimFromLen(tc.n)
		if got != tc.want {
			t.Errorf("storage.DimFromLen(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
}

func TestUpdateEmbedding_SetsDimInERF(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-dim-test")

	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		Concept: "test concept",
		Content: "test content",
	})
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	// EmbedDim should initially be 0.
	got, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram before update: %v", err)
	}
	if got.EmbedDim != storage.EmbedNone {
		t.Errorf("initial EmbedDim = %d, want 0", got.EmbedDim)
	}

	// Update with a 384-dim vector.
	vec := make([]float32, 384)
	vec[0] = 0.1
	if err := store.UpdateEmbedding(ctx, ws, id, vec); err != nil {
		t.Fatalf("UpdateEmbedding: %v", err)
	}

	got, err = store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram after update: %v", err)
	}
	if got.EmbedDim != storage.EmbedDimension(types.Embed384) {
		t.Errorf("EmbedDim = %d, want %d (storage.Embed384)", got.EmbedDim, types.Embed384)
	}
}

func TestUpdateEmbedding_Dim3072(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-dim-3072")

	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		Concept: "gemini test",
		Content: "3072-dim embedding test",
	})
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	vec := make([]float32, 3072)
	vec[0] = 0.5
	if err := store.UpdateEmbedding(ctx, ws, id, vec); err != nil {
		t.Fatalf("UpdateEmbedding: %v", err)
	}

	got, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	if got.EmbedDim != storage.EmbedDimension(types.Embed3072) {
		t.Errorf("EmbedDim = %d, want %d (Embed3072)", got.EmbedDim, types.Embed3072)
	}
}

func TestUpdateEmbedding_MetaKeyPatched(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-meta-test")

	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		Concept: "meta test",
		Content: "meta key patch test",
	})
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	vec := make([]float32, 768)
	vec[0] = 0.3
	if err := store.UpdateEmbedding(ctx, ws, id, vec); err != nil {
		t.Fatalf("UpdateEmbedding: %v", err)
	}

	// Verify via GetMetadata (reads from 0x02 meta key / metaCache path).
	metas, err := store.GetMetadata(ctx, ws, []storage.ULID{id})
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if len(metas) != 1 || metas[0] == nil {
		t.Fatalf("GetMetadata returned unexpected results: len=%d", len(metas))
	}
	if metas[0].EmbedDim != storage.EmbedDimension(types.Embed768) {
		t.Errorf("meta EmbedDim = %d, want %d (storage.Embed768)", metas[0].EmbedDim, types.Embed768)
	}
}

func TestUpdateEmbedding_EmbedOther(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-other-test")

	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		Concept: "unknown dim",
		Content: "512-dim embedding",
	})
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	vec := make([]float32, 512) // not in known enum → EmbedOther
	vec[0] = 0.7
	if err := store.UpdateEmbedding(ctx, ws, id, vec); err != nil {
		t.Fatalf("UpdateEmbedding: %v", err)
	}

	got, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	if got.EmbedDim != storage.EmbedDimension(types.EmbedOther) {
		t.Errorf("EmbedDim = %d, want %d (EmbedOther=255)", got.EmbedDim, types.EmbedOther)
	}
}

func TestPendingEngrams_ExcludesExpiredBeforeEnrichment(t *testing.T) {
	store := newV2Store(t)
	ctx := t.Context()
	ws := store.VaultPrefix("expiry")
	expired := writeRMWFixture(t, store, ws, "expired")
	_, err := store.StampValidUntil(ctx, ws, expired, time.Now().Add(-time.Minute), false)
	require.NoError(t, err)
	live := writeRMWFixture(t, store, ws, "live")
	for range 3 {
		work, err := store.PendingEngrams(ctx, storage.DigestEnrichFlag, 10)
		require.NoError(t, err)
		require.EqualValues(t, 1, work.Total)
		require.Len(t, work.Ranges, 1)
		it := store.OpenPending(ctx, work.Ranges[0])
		var got []storage.ULID
		for it.Next() {
			got = append(got, it.Engram().ID)
		}
		require.NoError(t, it.Close())
		require.Equal(t, []storage.ULID{live}, got)
	}
}
