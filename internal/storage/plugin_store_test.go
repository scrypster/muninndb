package storage

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/stretchr/testify/require"
)

// digestFlagAll is a convenience flag covering all bits, used to identify any
// flagged engram in CountWithFlag tests.
const digestFlagAll = uint16(0xFF)

func TestPendingEngramsExcludesCompleted(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("count-without-flag-vault")

	var ids []ULID
	for i := 0; i < 3; i++ {
		id, err := store.WriteEngram(ctx, ws, &Engram{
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

// TestCountWithFlag writes 3 engrams, sets the digest flag on 1, and verifies
// CountWithFlag returns 1 (only the flagged one).
func TestCountWithFlag(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("count-with-flag-vault")

	var ids []ULID
	for i := 0; i < 3; i++ {
		id, err := store.WriteEngram(ctx, ws, &Engram{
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

// TestCountEmbeddedInVault is #802: GET /api/admin/embed/status needs a
// PER-VAULT embedded count so a multi-vault install can measure coverage for
// one vault rather than the whole store. Writes engrams to TWO vaults, flags
// a different subset of each, and verifies CountEmbeddedInVault scopes to
// only the requested vault's own engrams — unlike CountWithFlag, which scans
// the global 0x11 DigestFlags keyspace and cannot distinguish vaults at all.
func TestCountEmbeddedInVault(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	wsA := [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	wsB := store.VaultPrefix("count-embedded-vault-b")
	const flag = uint16(0x02)

	var idsA []ULID
	for i := 0; i < 5; i++ {
		id, err := store.WriteEngram(ctx, wsA, &Engram{Concept: "a", Content: "content"})
		if err != nil {
			t.Fatalf("WriteEngram A[%d]: %v", i, err)
		}
		idsA = append(idsA, id)
	}
	var idsB []ULID
	for i := 0; i < 3; i++ {
		id, err := store.WriteEngram(ctx, wsB, &Engram{Concept: "b", Content: "content"})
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
		got := DimFromLen(tc.n)
		if got != tc.want {
			t.Errorf("DimFromLen(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
}

func TestUpdateEmbedding_SetsDimInERF(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-dim-test")

	id, err := store.WriteEngram(ctx, ws, &Engram{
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
	if got.EmbedDim != EmbedNone {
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
	if got.EmbedDim != EmbedDimension(types.Embed384) {
		t.Errorf("EmbedDim = %d, want %d (Embed384)", got.EmbedDim, types.Embed384)
	}
}

func TestUpdateEmbedding_Dim3072(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-dim-3072")

	id, err := store.WriteEngram(ctx, ws, &Engram{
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
	if got.EmbedDim != EmbedDimension(types.Embed3072) {
		t.Errorf("EmbedDim = %d, want %d (Embed3072)", got.EmbedDim, types.Embed3072)
	}
}

// TestUpdateEmbedding_MetaKeyPatched verifies that UpdateEmbedding patches EmbedDim
// in the 0x02 meta key so that GetMetadata (used by list endpoints) also reflects
// the correct embedding dimension — not just the full engram read path.
func TestUpdateEmbedding_MetaKeyPatched(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-meta-test")

	id, err := store.WriteEngram(ctx, ws, &Engram{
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
	metas, err := store.GetMetadata(ctx, ws, []ULID{id})
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if len(metas) != 1 || metas[0] == nil {
		t.Fatalf("GetMetadata returned unexpected results: len=%d", len(metas))
	}
	if metas[0].EmbedDim != EmbedDimension(types.Embed768) {
		t.Errorf("meta EmbedDim = %d, want %d (Embed768)", metas[0].EmbedDim, types.Embed768)
	}
}

// TestUpdateEmbedding_MissingERF verifies that UpdateEmbedding does not return an
// error when the ERF record (0x01 key) does not exist for the given ID, and that
// the embedding key (0x18) is still written successfully.
func TestUpdateEmbedding_MissingERF(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-missing-erf")

	// Call UpdateEmbedding for an ID that was never written as an engram.
	id := NewULID()
	vec := make([]float32, 384)
	vec[0] = 0.1

	// Should not return an error even though the ERF record doesn't exist.
	if err := store.UpdateEmbedding(ctx, ws, id, vec); err != nil {
		t.Errorf("UpdateEmbedding with missing ERF should not error: %v", err)
	}

	// The embedding key should still be written (0x18 prefix).
	embedKey := keys.EmbeddingKey(ws, [16]byte(id))
	val, closer, err := store.db.Get(embedKey)
	if err != nil {
		t.Errorf("embedding key should be written even when ERF missing: %v", err)
	} else {
		closer.Close()
		// quantized: 8 bytes params + 384 bytes quantized values
		if len(val) != 8+384 {
			t.Errorf("embedding val len = %d, want %d", len(val), 8+384)
		}
	}
}

// TestUpdateEmbedding_EmbedOther verifies that a vector with an unknown dimension
// (not 384, 768, 1536, or 3072) is stored with EmbedDim = EmbedOther (255).
func TestUpdateEmbedding_EmbedOther(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-other-test")

	id, err := store.WriteEngram(ctx, ws, &Engram{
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
	if got.EmbedDim != EmbedDimension(types.EmbedOther) {
		t.Errorf("EmbedDim = %d, want %d (EmbedOther=255)", got.EmbedDim, types.EmbedOther)
	}
}

func TestClassificationCompletionPreservesConcurrentSummary(t *testing.T) {
	ps := newTestStore(t)
	ws := ps.VaultPrefix("work")
	id := writeRMWFixture(t, ps, ws, "pending")
	il := interleaver{ps: ps}
	defer il.hook(t, "SetDigestFlag", id, func() {
		if err := ps.UpdateDigest(t.Context(), ws, id, "Work completed", nil, "", ""); err != nil {
			t.Errorf("save summary: %v", err)
		}
	})()
	if err := ps.SetDigestFlag(t.Context(), ws, id, digestClassifiedFlag); err != nil {
		t.Fatal(err)
	}
	il.wait(t)
	got, err := ps.GetDigestFlags(t.Context(), ws, id)
	if err != nil || got != digestClassifiedFlag|digestSummarizedFlag {
		t.Errorf("completed stages = %#x, want classification and summary, err=%v", got, err)
	}
}

func TestPendingCountTracksScan(t *testing.T) {
	ps := newTestStore(t)
	ctx := t.Context()
	ws := ps.VaultPrefix("work")
	id := writeRMWFixture(t, ps, ws, "pending")
	if err := ps.db.Set(keys.EngramKey(ws, NewULID()), []byte("broken"), nil); err != nil {
		t.Fatal(err)
	}
	raw, closer, err := ps.db.Get(keys.EngramKey(ws, id))
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(raw)
	closer.Close()
	corrupt[len(corrupt)-1] ^= 1
	if err := ps.db.Set(keys.EngramKey(ws, NewULID()), corrupt, nil); err != nil {
		t.Fatal(err)
	}
	work, err := ps.PendingEngrams(ctx, 1, 10)
	if err != nil || work.Total != 1 || len(work.Ranges) != 1 {
		t.Fatalf("pending = %d in %d ranges, error=%v", work.Total, len(work.Ranges), err)
	}
	it := ps.ScanPending(ctx, work.Ranges[0])
	if !it.Next() || it.Engram().ID != id || it.Next() {
		t.Error("should yield only the valid pending record")
	}
	if err := it.Close(); err != nil {
		t.Error(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ps.PendingEngrams(cancelled, 1, 10); !errors.Is(err, context.Canceled) {
		t.Errorf("count error=%v", err)
	}
	it = ps.ScanPending(cancelled, work.Ranges[0])
	if it.Next() {
		t.Error("scanner processed work after cancellation")
	}
	if err := it.Close(); !errors.Is(err, context.Canceled) {
		t.Errorf("scan error=%v", err)
	}
}

func TestCountEmbeddedInVault_ReadFailureAndRetry(t *testing.T) {
	open, failReads := countFaultDB(t)
	store := NewPebbleStore(open(), PebbleStoreConfig{})
	defer store.Close()
	ctx := t.Context()
	ws := store.VaultPrefix("cove")
	id := NewULID()
	const embedded = 0x02
	require.NoError(t, store.SetDigestFlag(ctx, ws, id, embedded))
	require.NoError(t, store.db.Flush())
	seedEndpoints(t, store, ws, id)

	failReads.Store(true)
	_, err := store.CountEmbeddedInVault(ctx, ws, embedded)
	failReads.Store(false)
	require.ErrorIs(t, err, errorfs.ErrInjected)
	count, err := store.CountEmbeddedInVault(ctx, ws, embedded)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.CountEmbeddedInVault(canceled, ws, embedded)
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.CountWithFlag(canceled, embedded)
	require.ErrorIs(t, err, context.Canceled)
}
