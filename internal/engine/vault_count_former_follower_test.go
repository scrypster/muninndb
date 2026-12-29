package engine

import (
	"fmt"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

func TestReplicaCountsAfterDeletes(t *testing.T) {
	pair := v2test.NewReplicas(t)
	leader, store, stop := testEnvWithBackend(t, pair.Leader)
	defer stop()
	follower := v2bridge.New(pair.Follower, pair.Clock)
	defer follower.Close()
	const name = "tides"
	ws := follower.VaultPrefix(name)
	var ids []storage.ULID
	for i := range 8 {
		row, err := leader.Write(t.Context(), writeReq(name, "tide", fmt.Sprint(i)))
		require.NoError(t, err)
		id, err := storage.ParseULID(row.ID)
		require.NoError(t, err)
		ids = append(ids, id)
	}
	pair.Sync(t, nil)
	require.EqualValues(t, 8, follower.GetVaultCount(t.Context(), ws))
	for _, id := range ids[:3] {
		_, err := store.DeleteEngram(t.Context(), ws, id)
		require.NoError(t, err)
	}
	pair.Sync(t, nil)
	require.EqualValues(t, 5, follower.GetVaultCount(t.Context(), ws))
	for _, id := range ids[3:] {
		_, err := follower.GetEngram(t.Context(), ws, id)
		require.NoError(t, err)
	}
}
