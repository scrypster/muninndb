package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecentActiveSnapshotCannotRefillClearedVault(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	ws, id := writeProbe(t, store, "cleared", 0.5)
	previous, snap := store.NewSnapshotContext(ctx)
	defer snap.Close()
	_, err := store.ClearVault(ctx, ws)
	require.NoError(t, err)
	ids, err := store.RecentActive(previous, ws, 10)
	require.NoError(t, err)
	require.Equal(t, []ULID{id}, ids)
	ids, err = store.RecentActive(ctx, ws, 10)
	require.NoError(t, err)
	require.Empty(t, ids)
}
