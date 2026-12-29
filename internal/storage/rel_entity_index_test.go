package storage

import (
	"testing"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// DeleteEngram — 0x26 index cleanup
// ---------------------------------------------------------------------------

func TestDeleteEngram_CleansRelEntityIndex(t *testing.T) {
	for _, mode := range []string{"normal", "missing record"} {
		t.Run(mode, func(t *testing.T) {
			store := newTestStore(t)
			ctx := t.Context()
			ws := store.VaultPrefix("rel-index-cleanup")
			eng := makeTestEngram("relationship cleanup test")
			_, err := store.WriteEngram(ctx, ws, eng)
			require.NoError(t, err)
			require.NoError(t, store.UpsertRelationshipRecord(ctx, ws, eng.ID, RelationshipRecord{
				FromEntity: "service", ToEntity: "platform", RelType: "deployed_on",
			}))
			if mode == "missing record" {
				require.NoError(t, store.db.Delete(keys.EngramKey(ws, eng.ID), nil))
			}

			index := append([]byte{prefix.RelEntityIndex}, ws[:]...)
			require.Equal(t, 2, countRowsUnder(t, store, index))
			_, err = store.DeleteEngram(ctx, ws, eng.ID)
			require.NoError(t, err)
			assert.Zero(t, countRowsUnder(t, store, keys.RelationshipEngramPrefix(ws, eng.ID)))
			assert.Zero(t, countRowsUnder(t, store, index))
		})
	}
}

// ---------------------------------------------------------------------------
// RelinkEntityEngramLink
// ---------------------------------------------------------------------------

func TestDeleteEngram_InvalidRelationshipAbortsCleanup(t *testing.T) {
	store := newTestStore(t)
	ws := store.VaultPrefix("cleanup")
	eng := makeTestEngram("invalid relationship")
	_, err := store.WriteEngram(t.Context(), ws, eng)
	require.NoError(t, err)
	rec := RelationshipRecord{FromEntity: "service", ToEntity: "platform", RelType: "uses"}
	require.NoError(t, store.UpsertRelationshipRecord(t.Context(), ws, eng.ID, rec))
	rows := keys.RelationshipEngramPrefix(ws, eng.ID)
	require.NoError(t, store.db.Set(append(rows, 1), nil, nil))
	_, err = store.DeleteEngram(t.Context(), ws, eng.ID)
	require.Error(t, err)
	_, err = store.GetEngramUncached(t.Context(), ws, eng.ID)
	require.NoError(t, err)
	require.Equal(t, 2, countRowsUnder(t, store, rows))
	require.Equal(t, 2, countRowsUnder(t, store, append([]byte{prefix.RelEntityIndex}, ws[:]...)))
}
