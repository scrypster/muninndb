package storage_test

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpsertRelationshipRecord_WritesRelEntityIndex(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("rel-index-write")

	eng := makeTestEngram("relationship index write test")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng.ID, storage.RelationshipRecord{
		FromEntity: "payment-service",
		ToEntity:   "PostgreSQL",
		RelType:    "uses",
		Weight:     0.9,
		Source:     "test",
	}))

	var fromRels []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "payment-service",
		func(r storage.RelationshipRecord) error {
			fromRels = append(fromRels, r)
			return nil
		}))
	require.Len(t, fromRels, 1, "0x26 index must route fromEntity query to the record")
	assert.Equal(t, "payment-service", fromRels[0].FromEntity)
	assert.Equal(t, "PostgreSQL", fromRels[0].ToEntity)

	var toRels []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "PostgreSQL",
		func(r storage.RelationshipRecord) error {
			toRels = append(toRels, r)
			return nil
		}))
	require.Len(t, toRels, 1, "0x26 index must route toEntity query to the record")
	assert.Equal(t, "PostgreSQL", toRels[0].ToEntity)
}

func TestRelinkRelationshipEntity_UpdatesFromAndToEntries(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("relink-rel-entity")

	eng := makeTestEngram("relink relationship test")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng.ID, storage.RelationshipRecord{
		FromEntity: "Postgre SQL",
		ToEntity:   "PostgreSQL",
		RelType:    "uses",
		Weight:     0.9,
		Source:     "test",
	}))

	var before []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "Postgre SQL",
		func(r storage.RelationshipRecord) error {
			before = append(before, r)
			return nil
		}))
	require.Len(t, before, 1, "must find record before relink")

	require.NoError(t, store.RelinkRelationshipEntity(ctx, ws, "Postgre SQL", "PostgreSQL"))

	var afterOld []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "Postgre SQL",
		func(r storage.RelationshipRecord) error {
			afterOld = append(afterOld, r)
			return nil
		}))
	assert.Empty(t, afterOld, "ScanEntityRelationships for old name must return nothing after relink")

	var afterNew []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "PostgreSQL",
		func(r storage.RelationshipRecord) error {
			afterNew = append(afterNew, r)
			return nil
		}))
	require.Len(t, afterNew, 1, "ScanEntityRelationships for new name must return 1 record")
	assert.Equal(t, "PostgreSQL", afterNew[0].FromEntity, "FromEntity must be updated to new name")
	assert.Equal(t, "PostgreSQL", afterNew[0].ToEntity, "ToEntity must remain PostgreSQL")
}

func TestRelinkRelationshipEntity_ToEntitySide(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("relink-rel-to")

	eng := makeTestEngram("relink to-entity test")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng.ID, storage.RelationshipRecord{
		FromEntity: "payment-service",
		ToEntity:   "Postgre SQL",
		RelType:    "uses",
		Weight:     0.8,
		Source:     "test",
	}))

	require.NoError(t, store.RelinkRelationshipEntity(ctx, ws, "Postgre SQL", "PostgreSQL"))

	var rels []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "PostgreSQL",
		func(r storage.RelationshipRecord) error {
			rels = append(rels, r)
			return nil
		}))
	require.Len(t, rels, 1)
	assert.Equal(t, "payment-service", rels[0].FromEntity)
	assert.Equal(t, "PostgreSQL", rels[0].ToEntity, "ToEntity must be renamed")
}

func TestRelinkRelationshipEntity_NoopOnMissing(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("relink-rel-noop")
	require.NoError(t, store.RelinkRelationshipEntity(ctx, ws, "NonExistent", "Target"))
}

func TestRelinkRelationshipEntity_IdempotentOnRepeat(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("relink-rel-idempotent")

	eng := makeTestEngram("idempotent relink rel")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)

	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng.ID, storage.RelationshipRecord{
		FromEntity: "Postgre SQL",
		ToEntity:   "Redis",
		RelType:    "uses",
		Weight:     0.7,
		Source:     "test",
	}))

	require.NoError(t, store.RelinkRelationshipEntity(ctx, ws, "Postgre SQL", "PostgreSQL"))
	require.NoError(t, store.RelinkRelationshipEntity(ctx, ws, "Postgre SQL", "PostgreSQL"))

	var rels []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "PostgreSQL",
		func(r storage.RelationshipRecord) error {
			rels = append(rels, r)
			return nil
		}))
	require.Len(t, rels, 1)
	assert.Equal(t, "PostgreSQL", rels[0].FromEntity)
}

func TestScanEntityRelationships_ReturnsOnlyEntityRelationships(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("rel-index-filter")

	eng1 := makeTestEngram("engram one")
	eng2 := makeTestEngram("engram two")
	_, err := store.WriteEngram(ctx, ws, eng1)
	require.NoError(t, err)
	_, err = store.WriteEngram(ctx, ws, eng2)
	require.NoError(t, err)

	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng1.ID, storage.RelationshipRecord{
		FromEntity: "payment-service",
		ToEntity:   "PostgreSQL",
		RelType:    "uses",
		Weight:     0.9,
		Source:     "test",
	}))
	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng2.ID, storage.RelationshipRecord{
		FromEntity: "auth-service",
		ToEntity:   "Redis",
		RelType:    "uses",
		Weight:     0.8,
		Source:     "test",
	}))

	var rels []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "PostgreSQL",
		func(r storage.RelationshipRecord) error {
			rels = append(rels, r)
			return nil
		}))

	require.Len(t, rels, 1, "must only return relationships involving PostgreSQL")
	assert.Equal(t, "PostgreSQL", rels[0].ToEntity)
	assert.NotEqual(t, "Redis", rels[0].ToEntity, "unrelated Redis relationship must not appear")
}

func TestScanEntityRelationships_BothDirections(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("rel-index-directions")

	eng1 := makeTestEngram("from direction")
	eng2 := makeTestEngram("to direction")
	_, err := store.WriteEngram(ctx, ws, eng1)
	require.NoError(t, err)
	_, err = store.WriteEngram(ctx, ws, eng2)
	require.NoError(t, err)

	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng1.ID, storage.RelationshipRecord{
		FromEntity: "PostgreSQL",
		ToEntity:   "payment-service",
		RelType:    "used_by",
		Weight:     0.8,
		Source:     "test",
	}))
	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng2.ID, storage.RelationshipRecord{
		FromEntity: "auth-service",
		ToEntity:   "PostgreSQL",
		RelType:    "uses",
		Weight:     0.9,
		Source:     "test",
	}))

	var rels []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "PostgreSQL",
		func(r storage.RelationshipRecord) error {
			rels = append(rels, r)
			return nil
		}))

	require.Len(t, rels, 2, "must find records where entity is either from or to")
}

func TestScanEntityRelationships_NoopOnMissing(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("rel-index-noop")

	var rels []storage.RelationshipRecord
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "NonExistent",
		func(r storage.RelationshipRecord) error {
			rels = append(rels, r)
			return nil
		}))
	assert.Empty(t, rels, "must return empty for entity with no relationships")
}

func TestRelinkRelationshipEntity_PreservesDistinctPredicates(t *testing.T) {
	store := newV2Store(t)
	ctx := t.Context()
	ws := store.VaultPrefix("merge")
	id := writeTestEngram(t, store, ws, "note", "body")
	for _, rec := range []storage.RelationshipRecord{
		{FromEntity: "service", ToEntity: "host", RelType: "deployed_on"},
		{FromEntity: "service", ToEntity: "platform", RelType: "integrates_with"},
	} {
		require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, id, rec))
	}
	require.NoError(t, store.RelinkRelationshipEntity(ctx, ws, "host", "platform"))
	var predicates []string
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "platform", func(rec storage.RelationshipRecord) error {
		require.Equal(t, "platform", rec.ToEntity)
		predicates = append(predicates, rec.RelType)
		return nil
	}))
	require.ElementsMatch(t, []string{"deployed_on", "integrates_with"}, predicates)
	var stale int
	require.NoError(t, store.ScanEntityRelationships(ctx, ws, "host", func(storage.RelationshipRecord) error { stale++; return nil }))
	require.Zero(t, stale)
}

func TestDeleteEntityEngramLink_RemovesForwardAndReverseKeys(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("delete-entity-link")

	require.NoError(t, store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
		Name: "PostgreSQL", Type: "database", Confidence: 0.9,
	}, "test"))

	eng := makeTestEngram("test engram")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)
	require.NoError(t, store.WriteEntityEngramLink(ctx, ws, eng.ID, "PostgreSQL"))

	var before []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "PostgreSQL", func(_ [8]byte, id storage.ULID) error {
		before = append(before, id)
		return nil
	}))
	require.Len(t, before, 1)

	require.NoError(t, store.DeleteEntityEngramLink(ctx, ws, eng.ID, "PostgreSQL"))

	var after []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "PostgreSQL", func(_ [8]byte, id storage.ULID) error {
		after = append(after, id)
		return nil
	}))
	assert.Empty(t, after, "0x23 reverse link must be removed by DeleteEntityEngramLink")

	var entities []string
	require.NoError(t, store.ScanEngramEntities(ctx, ws, eng.ID, func(name string) error {
		entities = append(entities, name)
		return nil
	}))
	assert.Empty(t, entities, "0x20 forward link must be removed by DeleteEntityEngramLink")
}

func TestDeleteEntityEngramLink_NoopOnMissing(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("delete-entity-link-noop")

	id := writeTestEngram(t, store, ws, "note", "body")
	require.NoError(t, store.DeleteEntityEngramLink(ctx, ws, id, "NonExistent"))
}

func TestRelinkEntityEngramLink_AtomicMoveWritesBAndDeletesA(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("relink-entity-link")

	require.NoError(t, store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
		Name: "Postgre SQL", Type: "database", Confidence: 0.8,
	}, "test"))
	require.NoError(t, store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
		Name: "PostgreSQL", Type: "database", Confidence: 0.9,
	}, "test"))

	eng := makeTestEngram("relink test engram")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)
	require.NoError(t, store.WriteEntityEngramLink(ctx, ws, eng.ID, "Postgre SQL"))

	var beforeA, beforeB []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "Postgre SQL", func(_ [8]byte, id storage.ULID) error {
		beforeA = append(beforeA, id)
		return nil
	}))
	require.NoError(t, store.ScanEntityEngrams(ctx, "PostgreSQL", func(_ [8]byte, id storage.ULID) error {
		beforeB = append(beforeB, id)
		return nil
	}))
	require.Len(t, beforeA, 1, "entity A must have one reverse link before relink")
	require.Empty(t, beforeB, "entity B must have no reverse links before relink")

	require.NoError(t, store.RelinkEntityEngramLink(ctx, ws, eng.ID, "Postgre SQL", "PostgreSQL"))

	var afterA []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "Postgre SQL", func(_ [8]byte, id storage.ULID) error {
		afterA = append(afterA, id)
		return nil
	}))
	assert.Empty(t, afterA, "entity A 0x23 reverse link must be removed by RelinkEntityEngramLink")

	var afterB []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "PostgreSQL", func(_ [8]byte, id storage.ULID) error {
		afterB = append(afterB, id)
		return nil
	}))
	require.Len(t, afterB, 1, "entity B must have one reverse link after relink")

	var entities []string
	require.NoError(t, store.ScanEngramEntities(ctx, ws, eng.ID, func(name string) error {
		entities = append(entities, name)
		return nil
	}))
	assert.Contains(t, entities, "PostgreSQL", "0x20 forward link for B must exist after relink")
	assert.NotContains(t, entities, "Postgre SQL", "0x20 forward link for A must be gone after relink")
}

func TestRelinkEntityEngramLink_IdempotentOnRepeat(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("relink-entity-link-idempotent")

	require.NoError(t, store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
		Name: "Postgre SQL", Type: "database", Confidence: 0.8,
	}, "test"))
	require.NoError(t, store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
		Name: "PostgreSQL", Type: "database", Confidence: 0.9,
	}, "test"))

	eng := makeTestEngram("idempotent relink engram")
	_, err := store.WriteEngram(ctx, ws, eng)
	require.NoError(t, err)
	require.NoError(t, store.WriteEntityEngramLink(ctx, ws, eng.ID, "Postgre SQL"))

	require.NoError(t, store.RelinkEntityEngramLink(ctx, ws, eng.ID, "Postgre SQL", "PostgreSQL"))
	require.NoError(t, store.RelinkEntityEngramLink(ctx, ws, eng.ID, "Postgre SQL", "PostgreSQL"))

	var afterA []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "Postgre SQL", func(_ [8]byte, id storage.ULID) error {
		afterA = append(afterA, id)
		return nil
	}))
	assert.Empty(t, afterA, "entity A must have no reverse links after repeated relink")

	var afterB []storage.ULID
	require.NoError(t, store.ScanEntityEngrams(ctx, "PostgreSQL", func(_ [8]byte, id storage.ULID) error {
		afterB = append(afterB, id)
		return nil
	}))
	require.Len(t, afterB, 1, "entity B must have exactly one reverse link after repeated relink")
}
