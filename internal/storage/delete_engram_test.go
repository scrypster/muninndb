package storage

import (
	"testing"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/stretchr/testify/require"
)

func TestDeleteEngram_UnreadableRecordPreservesGraph(t *testing.T) {
	store := newTestStore(t)
	ctx := t.Context()
	ws := store.VaultPrefix("delete")
	id, err := store.WriteEngram(ctx, ws, &Engram{
		Concept: "service", Content: "uses a database", Embedding: []float32{0.25, 0.75},
	})
	require.NoError(t, err)
	require.NoError(t, store.UpsertEntityRecord(ctx, ws, EntityRecord{Name: "service"}, "test"))
	require.NoError(t, store.WriteEntityEngramLink(ctx, ws, id, "service"))
	require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, id, RelationshipRecord{
		FromEntity: "service", ToEntity: "database", RelType: "uses",
	}))

	_, err = store.GetEngram(ctx, ws, id)
	require.NoError(t, err)
	key := keys.EngramKey(ws, id)
	record, found := mustGet(t, store, key)
	require.True(t, found)
	require.NoError(t, store.db.Set(key, record[:3], nil))
	store.DrainProvenance()
	store.FlushCounters()
	before := allKeys(t, store)
	var batches int
	store.repLogAppend = func(uint8, []byte, []byte) error {
		batches++
		return nil
	}

	_, err = store.DeleteEngram(ctx, ws, id)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)
	require.Zero(t, batches)
	require.Equal(t, before, allKeys(t, store))
	require.EqualValues(t, 1, store.GetVaultCount(ctx, ws))
	entity, err := store.GetEntityRecord(ctx, ws, "service")
	require.NoError(t, err)
	require.NotNil(t, entity)
	require.EqualValues(t, 1, entity.MentionCount)

	require.NoError(t, store.db.Set(key, record, nil))
	removed, err := store.DeleteEngram(ctx, ws, id)
	require.NoError(t, err)
	require.NotNil(t, removed)
	require.Equal(t, "uses a database", removed.Content)
	require.Equal(t, 1, batches)
	require.Zero(t, store.GetVaultCount(ctx, ws))
	for _, kind := range []byte{prefix.Engram, prefix.Embedding, prefix.LastAccess, prefix.Relationship, prefix.RelEntityIndex} {
		require.Zero(t, vaultKeysUnder(t, store, kind, ws), "remaining rows under 0x%02x", kind)
	}
}

func TestDeleteEngram_PartialScanAbortsBatch(t *testing.T) {
	store := newTestStore(t)
	ctx := t.Context()
	ws := store.VaultPrefix("delete")
	id, first, last := NewULID(), NewULID(), NewULID()
	seedEndpoints(t, store, ws, id, first, last)
	for _, peer := range []ULID{first, last} {
		require.NoError(t, store.WriteAssociation(ctx, ws, id, peer, danglingProbeAssoc(peer)))
		require.NoError(t, store.WriteAssociation(ctx, ws, peer, id, danglingProbeAssoc(id)))
	}
	seedArchiveRow(t, store, ws, first, id)
	seedArchiveRow(t, store, ws, id, last)
	require.NoError(t, store.WriteOrdinal(ctx, ws, first, id, 1))
	require.NoError(t, store.WriteOrdinal(ctx, ws, id, last, 1))
	store.DrainProvenance()
	store.FlushCounters()
	before := allKeys(t, store)
	for _, kind := range []byte{prefix.AssocFwd, prefix.AssocRev, prefix.ArchiveAssoc, prefix.Ordinal} {
		store.iterFault = func(p []byte, it scanIterator) scanIterator {
			if p[0] == kind {
				return &truncatingIter{scanIterator: it, remaining: 1}
			}
			return nil
		}
		_, err := store.DeleteEngram(ctx, ws, id)
		require.ErrorIs(t, err, errInjectedScan, "scan 0x%02x", kind)
		require.Equal(t, before, allKeys(t, store))
		require.EqualValues(t, 3, store.GetVaultCount(ctx, ws))
	}
	store.iterFault = nil
	removed, err := store.DeleteEngram(ctx, ws, id)
	require.NoError(t, err)
	require.NotNil(t, removed)
	require.Equal(t, id, removed.ID)
	removed, err = store.DeleteEngram(ctx, ws, id)
	require.NoError(t, err)
	require.Nil(t, removed)
	require.EqualValues(t, 2, store.GetVaultCount(ctx, ws))
	for _, kind := range []byte{prefix.AssocFwd, prefix.AssocRev, prefix.AssocWeightIndex, prefix.ArchiveAssoc, prefix.Ordinal} {
		require.Zero(t, vaultKeysUnder(t, store, kind, ws), "remaining rows under 0x%02x", kind)
	}
}

func TestDeleteEngram_UsesStoredWeightForMirror(t *testing.T) {
	store := newTestStore(t)
	ws := store.VaultPrefix("delete")
	src, dst := NewULID(), NewULID()
	seedEndpoints(t, store, ws, src, dst)
	weight := [4]byte{0x80}
	forward := rawAssocKey(prefix.AssocFwd, ws, src, weight, dst)
	reverse := rawAssocKey(prefix.AssocRev, ws, dst, weight, src)
	require.NoError(t, store.db.Set(forward, nil, nil))
	require.NoError(t, store.db.Set(reverse, nil, nil))
	_, err := store.DeleteEngram(t.Context(), ws, src)
	require.NoError(t, err)
	_, found := mustGet(t, store, reverse)
	require.False(t, found)
}
