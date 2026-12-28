package engine

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/stretchr/testify/require"
)

func TestStartupRecoversUnregisteredReplicaVaults(t *testing.T) {
	db := openMemPebble(t)
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{})
	defer store.Close()
	policies := auth.NewStore(db)
	for _, name := range []string{"default", "public-notes", "retired"} {
		require.NoError(t, policies.SetVaultConfig(auth.VaultConfig{Name: name, Public: true}))
	}
	token, _, err := policies.GenerateAPIKey("private-notes", "reader", auth.ModeObserve, nil)
	require.NoError(t, err)
	expiry := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	_, _, err = policies.GenerateCapability("limited-notes", "reader", auth.ModeObserve, "review", &expiry)
	require.NoError(t, err)
	ids := map[string]storage.ULID{}
	for _, name := range []string{"default", "public-notes", "private-notes", "limited-notes", "retired"} {
		id, err := store.WriteEngram(t.Context(), store.VaultPrefix(name), &storage.Engram{Concept: "marker", Content: name})
		require.NoError(t, err)
		ids[name] = id
	}
	require.NoError(t, store.WriteVaultName(store.VaultPrefix("retired"), "renamed"))
	eng := NewEngine(EngineConfig{Store: store, AuthStore: policies})
	defer eng.Stop()

	for _, name := range []string{"default", "public-notes", "private-notes", "limited-notes"} {
		t.Run(name, func(t *testing.T) {
			result, err := eng.Read(t.Context(), &mbp.ReadRequest{Vault: name, ID: ids[name].String(), ReadOnly: true})
			require.NoError(t, err)
			require.Equal(t, name, result.Content)
		})
	}
	_, err = policies.ValidateAPIKey(token)
	require.NoError(t, err)
	_, err = policies.GetVaultConfig("retired")
	require.ErrorIs(t, err, storage.ErrVaultNameCollision)
	names, err := eng.ListVaults(t.Context())
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"default", "public-notes", "private-notes", "limited-notes", "renamed"}, names)
}
