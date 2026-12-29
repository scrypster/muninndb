package storage_test

import (
	"fmt"
	"testing"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

func TestInitializeVaults(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("legacy-vault")
	for i := range 3 {
		_, err := store.WriteEngram(t.Context(), ws, &storage.Engram{Concept: "legacy", Content: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	for range 2 {
		require.NoError(t, store.InitializeVaults(func() ([]string, error) { return nil, nil }))
		total, err := store.TotalEngramCount(t.Context())
		require.NoError(t, err)
		require.Equal(t, int64(3), total)
		names, err := store.ListVaultNames()
		require.NoError(t, err)
		require.Len(t, names, 1)
		got, registered, err := store.ResolveVault(names[0])
		require.NoError(t, err)
		require.True(t, registered)
		require.Equal(t, ws, got)
	}
}

func TestWriteVaultNameListVaultNamesRoundtrip(t *testing.T) {
	store := newV2Store(t)

	ws := store.VaultPrefix("my-vault")

	if err := store.WriteVaultName(ws, "my-vault"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	names, err := store.ListVaultNames()
	if err != nil {
		t.Fatalf("ListVaultNames: %v", err)
	}

	found := false
	for _, n := range names {
		if n == "my-vault" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("vault name %q not found in ListVaultNames; got %v", "my-vault", names)
	}
}

func TestWriteVaultNameIdempotent(t *testing.T) {
	store := newV2Store(t)

	ws := store.VaultPrefix("idem-vault")

	for i := 0; i < 5; i++ {
		if err := store.WriteVaultName(ws, "idem-vault"); err != nil {
			t.Fatalf("WriteVaultName (call %d): %v", i, err)
		}
	}

	names, err := store.ListVaultNames()
	if err != nil {
		t.Fatalf("ListVaultNames: %v", err)
	}

	count := 0
	for _, n := range names {
		if n == "idem-vault" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 entry for idem-vault, got %d", count)
	}
}

func TestResolveVaultPrefixReturnsCorrectPrefix(t *testing.T) {
	store := newV2Store(t)

	vaultName := "resolve-test-vault"
	ws := store.VaultPrefix(vaultName)

	if err := store.WriteVaultName(ws, vaultName); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	resolved := store.ResolveVaultPrefix(vaultName)
	if resolved != ws {
		t.Errorf("ResolveVaultPrefix: got %x, want %x", resolved, ws)
	}
}

func TestResolveVaultPrefixColdPath(t *testing.T) {
	opts := v2.Options{Path: t.TempDir(), FS: vfs.Default, Clock: policy.NewSystemClock()}
	db := v2test.Open(t, opts)
	first := bridgeStore(t, db, opts.Clock)
	const name = "cold-path-vault"
	ws := first.VaultPrefix(name)
	require.NoError(t, first.WriteVaultName(ws, name))
	require.NoError(t, first.Close())
	require.NoError(t, db.Close())
	second := bridgeStore(t, v2test.Open(t, opts), opts.Clock)
	resolved, registered, err := second.ResolveVault(name)
	require.NoError(t, err)
	require.True(t, registered)
	require.Equal(t, ws, resolved)
	require.Equal(t, ws, second.ResolveVaultPrefix(name))
}

func TestVaultNameExists(t *testing.T) {
	store := newV2Store(t)

	ws := store.VaultPrefix("exists-vault")
	if err := store.WriteVaultName(ws, "exists-vault"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	if !store.VaultNameExists("exists-vault") {
		t.Error("expected VaultNameExists to return true for registered vault")
	}
	if store.VaultNameExists("no-such-vault") {
		t.Error("expected VaultNameExists to return false for unregistered vault")
	}
}

func TestRenameVault_Collision(t *testing.T) {
	store := newV2Store(t)

	wsA := store.VaultPrefix("vault-a")
	if err := store.WriteVaultName(wsA, "vault-a"); err != nil {
		t.Fatalf("WriteVaultName(a): %v", err)
	}
	wsB := store.VaultPrefix("vault-b")
	if err := store.WriteVaultName(wsB, "vault-b"); err != nil {
		t.Fatalf("WriteVaultName(b): %v", err)
	}

	err := store.RenameVault(t.Context(), "vault-a", "vault-b")
	if err == nil {
		t.Fatal("expected error when renaming to existing name, got nil")
	}
}

func TestRenameVault_NotFound(t *testing.T) {
	store := newV2Store(t)

	ws := store.VaultPrefix("real-vault")
	if err := store.WriteVaultName(ws, "real-vault"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	err := store.RenameVault(t.Context(), "wrong-name", "new-name")
	if err == nil {
		t.Fatal("expected error when oldName doesn't match, got nil")
	}
}

func TestListVaultNamesMultipleVaults(t *testing.T) {
	store := newV2Store(t)

	vaults := []string{"vault-alpha", "vault-beta", "vault-gamma"}
	for _, name := range vaults {
		ws := store.VaultPrefix(name)
		if err := store.WriteVaultName(ws, name); err != nil {
			t.Fatalf("WriteVaultName(%s): %v", name, err)
		}
	}

	names, err := store.ListVaultNames()
	if err != nil {
		t.Fatalf("ListVaultNames: %v", err)
	}

	nameSet := make(map[string]bool)
	for _, n := range names {
		nameSet[n] = true
	}

	for _, expected := range vaults {
		if !nameSet[expected] {
			t.Errorf("vault %q missing from ListVaultNames; got %v", expected, names)
		}
	}
}
