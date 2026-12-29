package storage_test

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeTestEngram(content string) *storage.Engram {
	return &storage.Engram{
		ID:      storage.NewULID(),
		Concept: "test",
		Content: content,
	}
}

func TestDeleteEngram_CleansEntityLinks(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("delete-entity-links")

	eng := makeTestEngram("entity cleanup test")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	require.NoError(t, store.WriteInlineEntity(ctx, ws, eng.ID, storage.EntityRecord{
		Name: "PostgreSQL", Type: "database", Confidence: 0.9,
	}))

	var before []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "PostgreSQL", func(_ [8]byte, id storage.ULID) error {
		before = append(before, id)
		return nil
	}))
	require.Len(t, before, 1)

	_, err = store.DeleteEngram(ctx, ws, eng.ID)
	require.NoError(t, err)

	var after []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "PostgreSQL", func(_ [8]byte, id storage.ULID) error {
		after = append(after, id)
		return nil
	}))
	assert.Empty(t, after, "0x23 reverse link must be removed after DeleteEngram")

	var entities []string
	require.NoError(t, store.ScanEngramEntities(ctx, ws, eng.ID, func(name string) error {
		entities = append(entities, name)
		return nil
	}))
	assert.Empty(t, entities, "0x20 forward link must be removed after DeleteEngram")
}

func TestDeleteEngram_DecrementsAndDeletesOrphanedEntity(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("delete-orphan-entity")

	eng := makeTestEngram("orphan entity test")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	require.NoError(t, store.WriteInlineEntity(ctx, ws, eng.ID, storage.EntityRecord{
		Name: "Orphan", Type: "test", Confidence: 0.5,
	}))

	_, err = store.DeleteEngram(ctx, ws, eng.ID)
	require.NoError(t, err)

	got, err := store.GetEntityRecord(ctx, ws, "Orphan")
	require.NoError(t, err)
	assert.Nil(t, got, "entity with no remaining references must be deleted after hard delete")
}

func TestDeleteEngram_PreservesEntityReferencedByOtherEngram(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("delete-shared-entity")

	eng1 := makeTestEngram("first engram")
	eng2 := makeTestEngram("second engram")
	_, err := store.WriteEngram(ctx, ws, eng1)
	require.NoError(t, err)
	_, err = store.WriteEngram(ctx, ws, eng2)
	require.NoError(t, err)

	for _, eng := range []*storage.Engram{eng1, eng2} {
		require.NoError(t, store.WriteInlineEntity(ctx, ws, eng.ID, storage.EntityRecord{Name: "Shared", Type: "test", Confidence: 0.8}))
	}
	_, err = store.DeleteEngram(ctx, ws, eng1.ID)
	require.NoError(t, err)

	got, err := store.GetEntityRecord(ctx, ws, "Shared")
	require.NoError(t, err)
	assert.NotNil(t, got, "entity referenced by a surviving engram must not be deleted")
}

func TestDeleteEngram_CleansRelationshipRecords(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("delete-relationships")

	eng := makeTestEngram("relationship cleanup test")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng.ID, storage.RelationshipRecord{
		FromEntity: "payment-service",
		ToEntity:   "PostgreSQL",
		RelType:    "uses",
		Weight:     0.9,
		Source:     "test",
	}))

	var before []storage.RelationshipRecord
	require.NoError(t, store.ScanRelationships(ctx, ws, func(r storage.RelationshipRecord) error {
		before = append(before, r)
		return nil
	}))
	require.Len(t, before, 1)

	_, err = store.DeleteEngram(ctx, ws, eng.ID)
	require.NoError(t, err)

	var after []storage.RelationshipRecord
	require.NoError(t, store.ScanRelationships(ctx, ws, func(r storage.RelationshipRecord) error {
		after = append(after, r)
		return nil
	}))
	assert.Empty(t, after, "0x21 relationship record must be removed after DeleteEngram")
}

func TestDeleteEngram_CleansCoOccurrence(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("delete-cooccurrence")

	eng := makeTestEngram("co-occurrence cleanup test")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	for _, name := range []string{"Go", "PostgreSQL"} {
		require.NoError(t, store.WriteInlineEntity(ctx, ws, eng.ID, storage.EntityRecord{
			Name: name, Type: "technology", Confidence: 0.8,
		}))
	}
	var initialPairs int
	require.NoError(t, store.ScanEntityClusters(ctx, ws, 1, func(a, b string, count int) error { initialPairs++; require.Equal(t, 1, count); return nil }))
	require.Equal(t, 1, initialPairs)

	_, err = store.DeleteEngram(ctx, ws, eng.ID)
	require.NoError(t, err)

	var pairs []struct{ a, b string }
	require.NoError(t, store.ScanEntityClusters(ctx, ws, 1, func(a, b string, _ int) error {
		pairs = append(pairs, struct{ a, b string }{a, b})
		return nil
	}))
	assert.Empty(t, pairs, "0x24 co-occurrence key must be removed after DeleteEngram")
}

func TestSoftDelete_PreservesEntityLinks(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("softdelete-preserve-links")

	eng := makeTestEngram("soft delete entity preservation")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	require.NoError(t, store.WriteInlineEntity(ctx, ws, eng.ID, storage.EntityRecord{
		Name: "SoftEntity", Type: "test", Confidence: 0.7,
	}))

	require.NoError(t, store.SoftDelete(ctx, ws, eng.ID))

	var found []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "SoftEntity", func(_ [8]byte, id storage.ULID) error {
		found = append(found, id)
		return nil
	}))
	assert.Len(t, found, 1, "0x23 reverse link must survive SoftDelete (needed for Restore)")

	got, err := store.GetEntityRecord(ctx, ws, "SoftEntity")
	require.NoError(t, err)
	assert.NotNil(t, got, "entity record must survive SoftDelete")
}

func TestUpsertEntityRecord_UnmergeToActive(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("entity-cleanup")

	require.NoError(t, store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
		Name: "OldFoo", Type: "test", Confidence: 0.8,
		State: "merged", MergedInto: "CanonicalFoo",
	}, "test"))

	require.NoError(t, store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
		Name: "OldFoo", Type: "test", Confidence: 0.8,
		State: "active",
	}, "test"), "transitioning merged entity back to active must succeed")

	got, err := store.GetEntityRecord(ctx, ws, "OldFoo")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "active", got.State)
	assert.Empty(t, got.MergedInto, "MergedInto must be cleared when transitioning to active")
}
