package engine

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/stretchr/testify/require"
)

func TestWorkflowVaultReclaim(t *testing.T) {
	eng, as, store, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	const name = "wf-daily"
	start := time.Date(2099, 1, 5, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	after := expiry.Add(time.Second)
	old, _, err := eng.CreateWorkflowVault(ctx, name, "worker", start, expiry)
	require.NoError(t, err)
	otherExpiry := expiry.Add(24 * time.Hour)
	second, _, err := as.GenerateCapability(name, "second", auth.ModeObserve, "workflow_vault", &otherExpiry)
	require.NoError(t, err)
	neighbor, _, err := eng.CreateWorkflowVault(ctx, name+"-next", "other", start, otherExpiry)
	require.NoError(t, err)
	require.NoError(t, as.SetVaultConfig(auth.VaultConfig{Name: name}))
	ws := store.ResolveVaultPrefix(name)
	for i := range 2 {
		id := storage.NewULIDWithTime(start.Add(time.Duration(i) * time.Second))
		require.NoError(t, store.WriteRecallEvent(ctx, ws, id, &storage.RecallEvent{Context: []string{"private query"}}))
	}

	names, err := eng.ListVaults(ctx)
	require.NoError(t, err)
	eng.pruneVaults(ctx, names, expiry.Add(-time.Second))
	require.True(t, eng.VaultNameExists(name))
	eng.SetWriteGate(followerGate)
	eng.pruneVaults(ctx, names, after)
	require.True(t, eng.VaultNameExists(name))
	eng.SetWriteGate(nil)

	for _, endpoints := range []struct{ source, target string }{{"source", name}, {name, "target"}} {
		job, err := eng.jobManager.Create("merge", endpoints.source, endpoints.target)
		require.NoError(t, err)
		eng.pruneVaults(ctx, names, after)
		require.True(t, eng.VaultNameExists(name), "active merge %s to %s", endpoints.source, endpoints.target)
		eng.jobManager.Complete(job)
	}

	release, err := as.BeginVaultUse(name)
	require.NoError(t, err)
	eng.pruneVaults(ctx, names, after)
	release()
	require.True(t, eng.VaultNameExists(name))
	caps, err := as.ListCapabilities(name)
	require.NoError(t, err)
	require.Len(t, caps, 2)
	events, err := store.CountRecallEventsSince(ctx, ws, start)
	require.NoError(t, err)
	require.Equal(t, 2, events)

	eng.pruneVaults(ctx, names, after)
	require.False(t, eng.VaultNameExists(name))
	remaining, err := eng.ListVaults(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{name + "-next"}, remaining)
	configs, err := as.ListVaultConfigs()
	require.NoError(t, err)
	require.Len(t, configs, 1)
	require.Equal(t, name+"-next", configs[0].Name)
	caps, err = as.ListCapabilities(name)
	require.NoError(t, err)
	require.Empty(t, caps)
	fresh, _, err := eng.CreateWorkflowVault(ctx, name, "replacement", after, otherExpiry)
	require.NoError(t, err)
	eng.pruneVaults(ctx, names, after)
	events, err = store.CountRecallEventsSince(ctx, ws, start)
	require.NoError(t, err)
	require.Zero(t, events)
	for _, token := range []string{old, second} {
		_, err := as.ValidateCapability(token)
		require.Error(t, err)
	}
	for _, token := range []string{neighbor, fresh} {
		_, err := as.ValidateCapability(token)
		require.NoError(t, err)
	}
}

func TestWorkflowVaultPreservesOperatorAndLegacyVaults(t *testing.T) {
	eng, as, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	start := time.Date(2099, 1, 5, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	var cfg auth.VaultConfig
	require.NoError(t, json.Unmarshal([]byte(`{"name":"wf-operator","workflow_expires_at":"2000-01-01T00:00:00Z","expires_at":"2000-01-01T00:00:00Z"}`), &cfg))
	require.NoError(t, as.SetVaultConfig(cfg))
	require.NoError(t, eng.RegisterVaultName(cfg.Name))
	require.NoError(t, eng.RegisterVaultName("private"))
	require.NoError(t, eng.RenameVault(ctx, "private", "wf-renamed"))
	require.NoError(t, eng.RegisterVaultName("wf-legacy"))
	require.NoError(t, as.SetVaultConfig(auth.VaultConfig{Name: "wf-legacy", Plasticity: &auth.PlasticityConfig{Preset: "working"}}))
	legacy, _, err := as.GenerateCapability("wf-legacy", "worker", auth.ModeFull, "workflow_vault", &expiry)
	require.NoError(t, err)
	_, _, err = eng.CreateWorkflowVault(ctx, "wf-keyed", "worker", start, expiry)
	require.NoError(t, err)
	key, _, err := as.GenerateAPIKey("wf-keyed", "operator", auth.ModeFull, nil)
	require.NoError(t, err)

	names, err := eng.ListVaults(ctx)
	require.NoError(t, err)
	eng.pruneVaults(ctx, names, expiry.Add(time.Hour))
	remaining, err := eng.ListVaults(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"wf-operator", "wf-renamed", "wf-legacy", "wf-keyed"}, remaining)
	_, err = as.ValidateCapability(legacy)
	require.NoError(t, err)
	_, err = as.ValidateAPIKey(key)
	require.NoError(t, err)
}

func TestWorkflowVaultReclaimsOnlyAfterRetention(t *testing.T) {
	eng, as, store, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	const name = "wf-retain"
	start := time.Date(2099, 1, 5, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	token, _, err := eng.CreateWorkflowVault(ctx, name, "worker", start, expiry)
	require.NoError(t, err)
	ws := store.ResolveVaultPrefix(name)
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{ID: storage.NewULIDWithTime(start), CreatedAt: start, Concept: "work", Content: "preserve"})
	require.NoError(t, err)
	eng.pruneVaults(ctx, []string{name}, expiry.Add(time.Second))
	require.True(t, eng.VaultNameExists(name))
	got, err := store.GetEngram(ctx, ws, id)
	require.NoError(t, err)
	require.Equal(t, "preserve", got.Content)
	_, err = as.ValidateCapability(token)
	require.NoError(t, err)
	eng.pruneVaults(ctx, []string{name}, start.Add(8*24*time.Hour))
	require.False(t, eng.VaultNameExists(name))
}
