package storage

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble"

	"github.com/scrypster/muninndb/internal/storage/keys"
)

// TestGetUpsertKey_Miss: no forward-index entry → returns (ULID{}, nil),
// so the upsert orchestrator takes the create branch.
func TestGetUpsertKey_Miss(t *testing.T) {
	store := openTestStore(t)
	ws := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	hash := [32]byte{0xAA}

	id, err := store.GetUpsertKey(context.Background(), ws, hash)
	if err != nil {
		t.Fatalf("GetUpsertKey miss: unexpected error: %v", err)
	}
	if id != (ULID{}) {
		t.Errorf("expected zero ULID on miss, got %x", id[:])
	}
}

// TestGetUpsertKey_Hit: a seeded 0x30 entry resolves to the stored engram ID.
func TestGetUpsertKey_Hit(t *testing.T) {
	store := openTestStore(t)
	ws := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	hash := [32]byte{0xBB}
	want := ULID{0x01, 0x23, 0x45, 0x67, 0x89, 0xAB, 0xCD, 0xEF, 0x10, 0x20,
		0x30, 0x40, 0x50, 0x60, 0x70, 0x80}

	// Seed the forward index directly: 0x30 | ws | sha256 → engramID(16).
	if err := store.db.Set(keys.UpsertKeyKey(ws, hash), want[:], pebble.Sync); err != nil {
		t.Fatalf("seed upsert key: %v", err)
	}

	id, err := store.GetUpsertKey(context.Background(), ws, hash)
	if err != nil {
		t.Fatalf("GetUpsertKey hit: unexpected error: %v", err)
	}
	if id != want {
		t.Errorf("got %x, want %x", id[:], want[:])
	}
}

// TestGetUpsertKey_CorruptValue: a value of the wrong length is an error,
// never a silent zero (fail loud — a short/long value means the index is
// corrupted, not that the key is absent).
func TestGetUpsertKey_CorruptValue(t *testing.T) {
	store := openTestStore(t)
	ws := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	hash := [32]byte{0xCC}

	// Write a short (8-byte) value — not a valid ULID.
	if err := store.db.Set(keys.UpsertKeyKey(ws, hash), []byte("short!!!"), pebble.Sync); err != nil {
		t.Fatalf("seed corrupt value: %v", err)
	}

	_, err := store.GetUpsertKey(context.Background(), ws, hash)
	if err == nil {
		t.Fatal("expected error on corrupt (non-16-byte) value, got nil")
	}
}
