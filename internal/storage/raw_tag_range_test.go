package storage_test

import (
	"context"
	"testing"

	v2 "github.com/scrypster/muninndb/internal/v2/storage"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/stretchr/testify/require"
)

func TestRawTagRange_RejectsNulInValue(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("nul-reject-test")

	badTag := "due:2026\x0007-01" // NUL embedded in the value
	_, err := store.WriteEngram(ctx, ws, &storage.Engram{
		Concept:    "bad tag engram",
		Content:    "content",
		Tags:       []string{badTag},
		Confidence: 1.0,
		Stability:  30,
	})
	if err == nil {
		t.Fatal("expected WriteEngram to reject a tag value containing a NUL byte, got nil error")
	}
	require.ErrorIs(t, err, v2.ErrInvalidTagValue)

	require.Zero(t, store.GetVaultCount(ctx, ws))
}
func TestWriteEngramBatch_NulTag_NoPartialCommit(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("batch-nul-test")

	good := &storage.Engram{Concept: "good", Content: "good sibling", Tags: []string{"due:2026-07-20"}, Confidence: 1.0, Stability: 30}
	bad := &storage.Engram{Concept: "bad", Content: "nul tag victim", Tags: []string{"due:2026\x0007-27"}, Confidence: 1.0, Stability: 30}

	ids, errs := store.WriteEngramBatch(ctx, []storage.EngramBatchItem{
		{WSPrefix: ws, Engram: good},
		{WSPrefix: ws, Engram: bad},
	})

	if errs[1] == nil {
		t.Fatal("expected item 1 (NUL tag) to be reported failed, got nil error")
	}
	require.ErrorIs(t, errs[1], v2.ErrInvalidTagValue)
	if errs[0] != nil {
		t.Errorf("item 0 (good) should commit, got error: %v", errs[0])
	}

	// The good sibling must be retrievable.
	if ids[0] == (storage.ULID{}) {
		t.Error("item 0 should have a committed storage.ULID")
	} else if _, err := store.GetEngram(ctx, ws, ids[0]); err != nil {
		t.Errorf("good item not retrievable after batch: %v", err)
	}

	require.EqualValues(t, 1, store.GetVaultCount(ctx, ws))
}

func TestRawTagRange_ClearVaultRemoves(t *testing.T) {
	s := newV2Store(t)
	ws := s.VaultPrefix("dates")
	lower := keys.RawTagRangePrefix(ws, keys.Hash("due"))
	upper := keys.PrefixUpperBound(lower)
	check := func(want ...storage.ULID) {
		t.Helper()
		got, err := s.ScanRawTagRange(t.Context(), ws, "due", lower, upper, 0)
		require.NoError(t, err)
		require.ElementsMatch(t, want, got)
	}
	write := func(date string) storage.ULID {
		t.Helper()
		id, err := s.WriteEngram(t.Context(), ws, &storage.Engram{Concept: date, Content: "due date", Tags: []string{"due:" + date}})
		require.NoError(t, err)
		return id
	}
	check(write("2026-07-01"))
	_, err := s.ClearVault(t.Context(), ws)
	require.NoError(t, err)
	check()
	check(write("2030-12-31"))
}
