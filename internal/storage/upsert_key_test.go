package storage_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetUpsertKey_Hit(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("upserts")
	hash := [32]byte{0xBB}
	want := writeRMWFixture(t, store, ws, "upsert")
	id, err := store.GetUpsertKey(t.Context(), ws, hash)
	require.NoError(t, err)
	require.Zero(t, id)
	batch := store.NewBatch()
	batch.RepointUpsertKey(ws, hash, want)
	require.NoError(t, batch.Commit())
	id, err = store.GetUpsertKey(t.Context(), ws, hash)
	require.NoError(t, err)
	require.Equal(t, want, id)
}
