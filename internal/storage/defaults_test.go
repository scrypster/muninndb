package storage_test

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestWriteEngramDefaults(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	eng := &storage.Engram{
		Concept: "test concept",
		Content: "test content body",
		Tags:    []string{"tag1"},
	}

	id, err := store.WriteEngram(ctx, ws, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	stored, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}

	if stored.Confidence != 1.0 {
		t.Errorf("Confidence = %v, want 1.0", stored.Confidence)
	}

	if stored.Stability <= 0 {
		t.Errorf("Stability = %v, want > 0", stored.Stability)
	}

	if stored.LastAccess.IsZero() {
		t.Errorf("LastAccess is zero, want it set to CreatedAt")
	}

	if stored.CreatedAt.IsZero() {
		t.Errorf("CreatedAt is zero")
	}

	if stored.LastAccess.Before(stored.CreatedAt) {
		t.Errorf("LastAccess %v is before CreatedAt %v", stored.LastAccess, stored.CreatedAt)
	}
}

func TestWriteEngramExplicitValues(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	eng := &storage.Engram{
		Concept:    "test",
		Content:    "explicit values test",
		Confidence: 0.7,
		Stability:  14.0,
	}

	id, err := store.WriteEngram(ctx, ws, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	stored, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}

	if stored.Confidence != 0.7 {
		t.Errorf("Confidence = %v, want 0.7", stored.Confidence)
	}

	if stored.Stability != 14.0 {
		t.Errorf("Stability = %v, want 14.0", stored.Stability)
	}
}
