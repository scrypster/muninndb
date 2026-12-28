package storage

import (
	"errors"
	"testing"
)

func TestStoreBatchRejectedEngramLeavesNoWrites(t *testing.T) {
	store := newTestStore(t)
	ws := store.VaultPrefix("ceramics")
	tx := store.NewBatch()
	defer tx.Discard()
	rejected := make([]ULID, 200)
	for i := range rejected {
		bad := &Engram{ID: NewULID(), Concept: "invalid", Tags: []string{"valid", "kiln:a\x00b"}}
		if err := tx.WriteEngram(t.Context(), ws, bad); err == nil {
			t.Fatal("expected error for NUL in tag")
		}
		rejected[i] = bad.ID
	}
	good := &Engram{Concept: "accepted", Tags: []string{"kiln:test"}}
	if err := tx.WriteEngram(t.Context(), ws, good); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, id := range rejected {
		if _, err := store.GetEngramUncached(t.Context(), ws, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rejected engram %s, want not found, got %v", id, err)
		}
	}
	if got, err := store.GetEngramUncached(t.Context(), ws, good.ID); err != nil || got.Concept != good.Concept {
		t.Errorf("valid neighbor missing: %v %v", got, err)
	}
}
