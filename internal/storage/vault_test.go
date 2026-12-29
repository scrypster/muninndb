package storage

import (
	"testing"
	"time"
)

// TestRenameVault_Success verifies that RenameVault changes both index keys
// and that the new name resolves to the same prefix.
func TestRenameVault_Success(t *testing.T) {
	store := openTestStore(t)

	ws := store.VaultPrefix("old-vault")
	if err := store.WriteVaultName(ws, "old-vault"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	if err := store.RenameVault(ws, "old-vault", "new-vault"); err != nil {
		t.Fatalf("RenameVault: %v", err)
	}

	// New name should exist and resolve to same prefix.
	if !store.VaultNameExists("new-vault") {
		t.Error("new name not found after rename")
	}
	resolved := store.ResolveVaultPrefix("new-vault")
	if resolved != ws {
		t.Errorf("ResolveVaultPrefix(new-vault) = %x, want %x", resolved, ws)
	}

	// Old name should no longer exist.
	if store.VaultNameExists("old-vault") {
		t.Error("old name still exists after rename")
	}

	// ListVaultNames should contain new but not old.
	names, err := store.ListVaultNames()
	if err != nil {
		t.Fatalf("ListVaultNames: %v", err)
	}
	for _, n := range names {
		if n == "old-vault" {
			t.Error("old-vault still in ListVaultNames after rename")
		}
	}
	found := false
	for _, n := range names {
		if n == "new-vault" {
			found = true
		}
	}
	if !found {
		t.Error("new-vault not in ListVaultNames after rename")
	}
}

// TestRenameVault_ClosedDB_MetaKeyError verifies that RenameVault surfaces an
// error when the underlying Pebble DB is closed, exercising the db.Get(metaKey)
// error branch. Pebble v1.1.5 panics with pebble.ErrClosed on operations after
// close, so we recover from the panic and verify it occurred.
func TestRenameVault_ClosedDB_MetaKeyError(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenPebble(dir, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	store := NewPebbleStore(db, PebbleStoreConfig{CacheSize: 100})

	// Let background workers initialize before we pull the rug.
	time.Sleep(100 * time.Millisecond)

	// Write a vault name while the DB is still open.
	ws := store.VaultPrefix("old-name")
	if err := store.WriteVaultName(ws, "old-name"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	// Close the raw Pebble DB so subsequent operations panic with pebble.ErrClosed.
	if err := store.db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	// Pebble panics on Get after Close; recover and verify the panic occurred.
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				t.Logf("RenameVault panicked as expected: %v", r)
			}
		}()
		_ = store.RenameVault(ws, "old-name", "new-name")
	}()
	if !panicked {
		t.Fatal("expected RenameVault to panic on closed DB, but it did not")
	}
}

// TestVaultNameExists_ClosedDB verifies that VaultNameExists panics (rather
// than returning a stale result) when the underlying Pebble DB is closed,
// exercising the db.Get error path. Pebble v1.1.5 panics with pebble.ErrClosed
// on all operations after close.
func TestVaultNameExists_ClosedDB(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenPebble(dir, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	store := NewPebbleStore(db, PebbleStoreConfig{CacheSize: 100})

	// Let background workers initialize before we pull the rug.
	time.Sleep(100 * time.Millisecond)

	// Write a vault name while the DB is still open.
	ws := store.VaultPrefix("exists-closed")
	if err := store.WriteVaultName(ws, "exists-closed"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	// Sanity check: exists while DB is open.
	if !store.VaultNameExists("exists-closed") {
		t.Fatal("expected VaultNameExists to return true while DB is open")
	}

	// Close the raw Pebble DB.
	if err := store.db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	// Pebble panics on Get after Close; recover and verify.
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				t.Logf("VaultNameExists panicked as expected: %v", r)
			}
		}()
		_ = store.VaultNameExists("exists-closed")
	}()
	if !panicked {
		t.Fatal("expected VaultNameExists to panic on closed DB, but it did not")
	}
}
