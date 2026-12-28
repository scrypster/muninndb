package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWorkflowReclaimSkipsUncommittedWrite(t *testing.T) {
	store := openTestStore(t)
	const name = "wf-pending"
	ws := store.VaultPrefix(name)
	require.NoError(t, store.WriteVaultName(ws, name))
	attempted := false
	store.writeBeforeCommitForTest = func() {
		attempted = true
		batch := store.db.NewBatch()
		defer batch.Close()
		reclaimed, err := store.DeleteVaultIfEmpty(name, batch, func() (func(), error) {
			t.Fatal("started clearing while a write was in flight")
			return nil, nil
		})
		require.NoError(t, err)
		require.False(t, reclaimed)
	}
	id, err := store.WriteEngram(t.Context(), ws, &Engram{Concept: "active", Content: "in flight"})
	require.NoError(t, err)
	require.True(t, attempted)
	require.True(t, store.VaultNameExists(name))
	engram, err := store.GetEngram(t.Context(), ws, id)
	require.NoError(t, err)
	require.Equal(t, "in flight", engram.Content)
}
