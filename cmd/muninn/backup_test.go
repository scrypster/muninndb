package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func TestBackupCommand_OfflineCheckpoint(t *testing.T) {
	dataDir := t.TempDir()
	pebbleDir := filepath.Join(dataDir, "pebble-v2")
	walDir := filepath.Join(dataDir, "wal")

	if err := os.MkdirAll(walDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(walDir, "segment-001"), []byte("wal-data"), 0600); err != nil {
		t.Fatal(err)
	}

	secretPath := filepath.Join(dataDir, "auth_secret")
	if err := os.WriteFile(secretPath, []byte("s3cret"), 0600); err != nil {
		t.Fatal(err)
	}

	db, err := storage.Open(storage.Options{Clock: policy.NewSystemClock(), Path: pebbleDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := v2bridge.New(db, policy.NewSystemClock()).CreateVault(t.Context(), "orchard"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "plugin_config.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	db.Close()

	outputDir := filepath.Join(t.TempDir(), "backup-out")

	out := captureStdout(func() {
		runBackup([]string{"--output", outputDir, "--data-dir", dataDir})
	})

	if !strings.Contains(out, "Backup complete") {
		t.Fatalf("expected success message, got: %q", out)
	}

	_, checkpoint, err := openReadOnlyStore(outputDir)
	if err != nil {
		t.Fatal(err)
	}
	defer checkpoint.Close()
	if !checkpoint.VaultNameExists("orchard") {
		t.Fatal("missing vault")
	}
	if b, err := os.ReadFile(filepath.Join(outputDir, "plugin_config.json")); err != nil || string(b) != "{}" {
		t.Fatalf("missing plugin configuration: %v", err)
	}
	// Verify WAL was copied.
	walCopy := filepath.Join(outputDir, "wal", "segment-001")
	data, err := os.ReadFile(walCopy)
	if err != nil {
		t.Fatalf("wal file not copied: %v", err)
	}
	if string(data) != "wal-data" {
		t.Fatalf("wal data mismatch: got %q", string(data))
	}

	// Verify auth_secret was copied.
	secretCopy := filepath.Join(outputDir, "auth_secret")
	data, err = os.ReadFile(secretCopy)
	if err != nil {
		t.Fatalf("auth_secret not copied: %v", err)
	}
	if string(data) != "s3cret" {
		t.Fatalf("auth_secret mismatch: got %q", string(data))
	}
}

func TestVerifyCheckpoint_Valid(t *testing.T) {
	dir := t.TempDir()
	db, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("k"), []byte("v"), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	db.Close()

	if err := verifyCheckpoint(dir); err != nil {
		t.Fatalf("expected valid checkpoint, got error: %v", err)
	}
}

func TestVerifyCheckpoint_InvalidDir(t *testing.T) {
	err := verifyCheckpoint(filepath.Join(t.TempDir(), "nonexistent"))
	if err == nil {
		t.Fatal("expected error for nonexistent checkpoint dir")
	}
}

func TestBackupCommand_OutputDirRequired(t *testing.T) {
	exitCode := -1
	origExit := osExit
	osExit = func(code int) { exitCode = code }
	defer func() { osExit = origExit }()

	stderr := captureStderr(func() {
		runBackup([]string{})
	})

	if exitCode != 1 {
		t.Fatalf("expected exit code 1, got %d", exitCode)
	}
	if !strings.Contains(stderr, "--output is required") {
		t.Fatalf("expected --output is required error, got: %q", stderr)
	}
}

func TestBackupCommand_OutputDirExists(t *testing.T) {
	dataDir := t.TempDir()
	pebbleDir := filepath.Join(dataDir, "pebble-v2")

	db, err := storage.Open(storage.Options{Clock: policy.NewSystemClock(), Path: pebbleDir})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	outputDir := t.TempDir() // already exists

	exitCode := -1
	origExit := osExit
	osExit = func(code int) { exitCode = code }
	defer func() { osExit = origExit }()

	stderr := captureStderr(func() {
		runBackup([]string{"--output", outputDir, "--data-dir", dataDir})
	})

	if exitCode != 1 {
		t.Fatalf("expected exit code 1, got %d", exitCode)
	}
	if !strings.Contains(stderr, "already exists") {
		t.Fatalf("expected 'already exists' error, got: %q", stderr)
	}
}

func TestBackupLegacyOnlyDoesNotCreateV2(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pebble"), 0700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "backup")
	oldExit := osExit
	defer func() { osExit = oldExit }()
	code := 0
	osExit = func(rc int) { code = rc }
	message := captureStderr(func() { runBackup([]string{"--data-dir", dir, "--output", dst}) })
	if code != 1 || !strings.Contains(message, "upgrade a legacy database") {
		t.Fatalf("legacy backup: exit %d, %s", code, message)
	}
	for _, path := range []string{dst, filepath.Join(dir, "pebble-v2")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected backup side effect at %s: %v", path, err)
		}
	}
}
