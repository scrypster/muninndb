package storage_test

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestStoreBatch_CommitWritesTwoEngrams(t *testing.T) {
	ctx := context.Background()
	store := newV2Store(t)
	ws := store.VaultPrefix("batch-test")

	eng1 := &storage.Engram{Concept: "Alpha", Content: "first"}
	eng2 := &storage.Engram{Concept: "Beta", Content: "second"}

	batch := store.NewBatch()
	defer batch.Discard()

	if err := batch.WriteEngram(ctx, ws, eng1); err != nil {
		t.Fatalf("WriteEngram eng1: %v", err)
	}
	if err := batch.WriteEngram(ctx, ws, eng2); err != nil {
		t.Fatalf("WriteEngram eng2: %v", err)
	}
	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Verify both engrams are readable.
	got1, err := store.GetEngram(ctx, ws, eng1.ID)
	if err != nil {
		t.Fatalf("GetEngram eng1: %v", err)
	}
	if got1 == nil {
		t.Fatal("eng1 not found after commit")
	}
	if got1.Concept != "Alpha" {
		t.Errorf("eng1 concept: got %q want %q", got1.Concept, "Alpha")
	}

	got2, err := store.GetEngram(ctx, ws, eng2.ID)
	if err != nil {
		t.Fatalf("GetEngram eng2: %v", err)
	}
	if got2 == nil {
		t.Fatal("eng2 not found after commit")
	}
	if got2.Concept != "Beta" {
		t.Errorf("eng2 concept: got %q want %q", got2.Concept, "Beta")
	}
}

func TestStoreBatch_DiscardWritesNothing(t *testing.T) {
	ctx := context.Background()
	store := newV2Store(t)
	ws := store.VaultPrefix("discard-test")

	eng := &storage.Engram{Concept: "Ephemeral", Content: "never committed"}

	batch := store.NewBatch()
	if err := batch.WriteEngram(ctx, ws, eng); err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}
	// Discard without committing.
	batch.Discard()

	// Verify the engram was NOT written.
	// eng.ID is zero if WriteEngram never assigned one; that would also not exist.
	if eng.ID != (storage.ULID{}) {
		got, err := store.GetEngram(ctx, ws, eng.ID)
		// GetEngram returns an error ("engram not found") or nil engram when absent.
		if err == nil && got != nil {
			t.Fatal("engram found after Discard — expected no write")
		}
	}
}

func TestStoreBatch_DiscardAfterCommit_IsIdempotent(t *testing.T) {
	ctx := context.Background()
	store := newV2Store(t)
	ws := store.VaultPrefix("idempotent-test")

	eng := &storage.Engram{Concept: "Safe", Content: "committed then discarded"}

	batch := store.NewBatch()
	if err := batch.WriteEngram(ctx, ws, eng); err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}
	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	// Calling Discard after Commit must be a no-op (should not panic).
	batch.Discard()

	got, err := store.GetEngram(ctx, ws, eng.ID)
	if err != nil {
		t.Fatalf("GetEngram after double-discard: %v", err)
	}
	if got == nil {
		t.Fatal("engram not found after Commit + Discard")
	}
}

func TestStoreBatch_DefaultsApplied(t *testing.T) {
	ctx := context.Background()
	store := newV2Store(t)
	ws := store.VaultPrefix("defaults-test")

	eng := &storage.Engram{Concept: "Defaulted", Content: "check defaults"}

	batch := store.NewBatch()
	defer batch.Discard()

	if err := batch.WriteEngram(ctx, ws, eng); err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}
	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	got, err := store.GetEngram(ctx, ws, eng.ID)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	if got.State != storage.StateActive {
		t.Errorf("state: got %v want storage.StateActive", got.State)
	}
	if got.Confidence != 1.0 {
		t.Errorf("confidence: got %v want 1.0", got.Confidence)
	}
	if got.Stability != 30.0 {
		t.Errorf("stability: got %v want 30.0", got.Stability)
	}
	if got.CreatedAt.IsZero() {
		t.Error("CreatedAt should not be zero")
	}
}

func TestStoreBatch_WriteEngramOp_RecordsRealOperation(t *testing.T) {
	ctx := context.Background()
	store := newV2Store(t)
	ws := store.VaultPrefix("batch-op-test")

	eng := &storage.Engram{Concept: "Successor", Content: "evolved content"}

	batch := store.NewBatch()
	defer batch.Discard()

	if err := batch.WriteEngramOp(ctx, ws, eng, "evolve"); err != nil {
		t.Fatalf("WriteEngramOp: %v", err)
	}
	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// provWork.Submit is async (non-blocking channel send) — drain before reading.

	entries, err := store.HistoryStore().Get(ctx, ws, [16]byte(eng.ID))
	if err != nil {
		t.Fatalf("ProvenanceStore().Get: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 provenance entry, got %d", len(entries))
	}
	if entries[0].Operation != "evolve" {
		t.Errorf("Operation = %q, want %q (the batch write must record the real originating verb, not a hardcoded \"create\")", entries[0].Operation, "evolve")
	}
}

func TestStoreBatch_WriteEngram_StillRecordsCreate(t *testing.T) {
	ctx := context.Background()
	store := newV2Store(t)
	ws := store.VaultPrefix("batch-op-test-create")

	eng := &storage.Engram{Concept: "Child", Content: "created content"}

	batch := store.NewBatch()
	defer batch.Discard()

	if err := batch.WriteEngram(ctx, ws, eng); err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}
	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	entries, err := store.HistoryStore().Get(ctx, ws, [16]byte(eng.ID))
	if err != nil {
		t.Fatalf("ProvenanceStore().Get: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 provenance entry, got %d", len(entries))
	}
	if entries[0].Operation != "create" {
		t.Errorf("Operation = %q, want %q", entries[0].Operation, "create")
	}
}

func TestStoreBatch_Commit_Replicates(t *testing.T) {
	r := v2test.NewReplicas(t)
	leader := bridgeStore(t, r.Leader, r.Clock)
	follower := bridgeStore(t, r.Follower, r.Clock)
	ws := leader.VaultPrefix("batch")
	follower.VaultPrefix("batch")
	require.NoError(t, leader.WriteVaultName(ws, "batch"))
	r.Sync(t, nil)
	batch := leader.NewBatch()
	a, b := &storage.Engram{Concept: "first"}, &storage.Engram{Concept: "second"}
	for _, row := range []*storage.Engram{a, b} {
		require.NoError(t, batch.WriteEngram(t.Context(), ws, row))
	}
	require.NoError(t, batch.Commit())
	entries := 0
	r.Sync(t, func(codec.ReplicationEntry) { entries++ })
	require.Equal(t, 1, entries)
	for _, row := range []*storage.Engram{a, b} {
		got, err := follower.GetEngram(t.Context(), ws, row.ID)
		require.NoError(t, err)
		require.Equal(t, row.Concept, got.Concept)
	}
}
