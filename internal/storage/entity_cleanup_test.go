package storage

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// DecrementEntityMentionCount
// ---------------------------------------------------------------------------

func TestDecrementEntityMentionCount_Basic(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("entity-cleanup")

	require.NoError(t, store.UpsertEntityRecord(ctx, ws, EntityRecord{
		Name: "Go", Type: "language", Confidence: 0.9,
	}, "test"))
	require.NoError(t, store.UpsertEntityRecord(ctx, ws, EntityRecord{
		Name: "Go", Type: "language", Confidence: 0.9,
	}, "test"))

	got, err := store.GetEntityRecord(ctx, ws, "Go")
	require.NoError(t, err)
	require.Equal(t, int32(2), got.MentionCount)

	require.NoError(t, store.DecrementEntityMentionCount(ctx, ws, "Go"))

	got, err = store.GetEntityRecord(ctx, ws, "Go")
	require.NoError(t, err)
	require.NotNil(t, got, "entity with remaining references must still exist")
	assert.Equal(t, int32(1), got.MentionCount)
}

func TestDecrementEntityMentionCount_NoopOnMissing(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("entity-cleanup")

	// Should not error on a non-existent entity.
	require.NoError(t, store.DecrementEntityMentionCount(ctx, ws, "NonExistent"))
}

func TestDecrementEntityMentionCount_FloorAtZero(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("entity-cleanup")

	require.NoError(t, store.UpsertEntityRecord(ctx, ws, EntityRecord{
		Name: "Rust", Type: "language", Confidence: 0.8,
	}, "test"))

	// Write a live reverse link IN THE SAME VAULT so the entity is NOT orphaned.
	// The orphan check is vault-scoped since #683: a link in another vault must
	// not keep this vault's record alive.
	id := NewULID()
	require.NoError(t, store.WriteEntityEngramLink(ctx, ws, id, "Rust"))

	// Decrement twice — count should floor at 0, not go negative.
	require.NoError(t, store.DecrementEntityMentionCount(ctx, ws, "Rust"))
	require.NoError(t, store.DecrementEntityMentionCount(ctx, ws, "Rust"))

	got, err := store.GetEntityRecord(ctx, ws, "Rust")
	require.NoError(t, err)
	require.NotNil(t, got, "entity with live reverse links must survive")
	assert.Equal(t, int32(0), got.MentionCount, "count must not go below 0")
}

func TestDecrementEntityMentionCount_DeletesOrphanedEntity(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("entity-cleanup")

	// Write entity with a single mention.
	require.NoError(t, store.UpsertEntityRecord(ctx, ws, EntityRecord{
		Name: "Orphan", Type: "test", Confidence: 0.5,
	}, "test"))

	// No reverse links written — entity is orphaned once count hits 0.
	require.NoError(t, store.DecrementEntityMentionCount(ctx, ws, "Orphan"))

	got, err := store.GetEntityRecord(ctx, ws, "Orphan")
	require.NoError(t, err)
	assert.Nil(t, got, "orphaned entity (MentionCount=0, no 0x23 links) must be deleted")
}

func TestDecrementEntityMentionCount_PreservesEntityWithLiveLinks(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("entity-cleanup")

	require.NoError(t, store.UpsertEntityRecord(ctx, ws, EntityRecord{
		Name: "Shared", Type: "test", Confidence: 0.7,
	}, "test"))

	// Write a live reverse link in the same vault — entity is NOT orphaned even
	// at count==0.
	id := NewULID()
	require.NoError(t, store.WriteEntityEngramLink(ctx, ws, id, "Shared"))

	require.NoError(t, store.DecrementEntityMentionCount(ctx, ws, "Shared"))

	got, err := store.GetEntityRecord(ctx, ws, "Shared")
	require.NoError(t, err)
	assert.NotNil(t, got, "entity with live 0x23 reverse links must be preserved")
}

// ---------------------------------------------------------------------------
// DecrementEntityCoOccurrence
// ---------------------------------------------------------------------------

func TestDecrementEntityCoOccurrence_Basic(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("cooccurrence-decrement")

	require.NoError(t, store.IncrementEntityCoOccurrence(ctx, ws, "Go", "PostgreSQL"))
	require.NoError(t, store.IncrementEntityCoOccurrence(ctx, ws, "Go", "PostgreSQL"))

	require.NoError(t, store.DecrementEntityCoOccurrence(ctx, ws, "Go", "PostgreSQL"))

	var pairs []struct{ count int }
	require.NoError(t, store.ScanEntityClusters(ctx, ws, 1, func(_, _ string, count int) error {
		pairs = append(pairs, struct{ count int }{count})
		return nil
	}))
	require.Len(t, pairs, 1, "pair must still exist after one decrement")
	assert.Equal(t, 1, pairs[0].count)
}

func TestDecrementEntityCoOccurrence_DeletesAtZero(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("cooccurrence-delete")

	require.NoError(t, store.IncrementEntityCoOccurrence(ctx, ws, "Redis", "Kafka"))
	require.NoError(t, store.DecrementEntityCoOccurrence(ctx, ws, "Redis", "Kafka"))

	var pairs []struct{ a, b string }
	require.NoError(t, store.ScanEntityClusters(ctx, ws, 1, func(a, b string, _ int) error {
		pairs = append(pairs, struct{ a, b string }{a, b})
		return nil
	}))
	assert.Empty(t, pairs, "0x24 key must be deleted when count reaches 0")
}

func TestDecrementEntityCoOccurrence_SymmetricWithIncrement(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("cooccurrence-symmetric")

	// Increment with (B, A) order.
	require.NoError(t, store.IncrementEntityCoOccurrence(ctx, ws, "PostgreSQL", "Go"))
	require.NoError(t, store.IncrementEntityCoOccurrence(ctx, ws, "PostgreSQL", "Go"))

	// Decrement with (A, B) order — must hit the same canonical key.
	require.NoError(t, store.DecrementEntityCoOccurrence(ctx, ws, "Go", "PostgreSQL"))

	var pairs []struct{ count int }
	require.NoError(t, store.ScanEntityClusters(ctx, ws, 1, func(_, _ string, count int) error {
		pairs = append(pairs, struct{ count int }{count})
		return nil
	}))
	require.Len(t, pairs, 1)
	assert.Equal(t, 1, pairs[0].count, "decrement must use same canonical key regardless of argument order")
}

func TestDecrementEntityCoOccurrence_NoopOnMissing(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("cooccurrence-noop")

	// Should not error if the pair doesn't exist.
	require.NoError(t, store.DecrementEntityCoOccurrence(ctx, ws, "X", "Y"))
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func makeTestEngram(content string) *Engram {
	return &Engram{
		ID:      NewULID(),
		Concept: "test",
		Content: content,
	}
}
