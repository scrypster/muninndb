package plugin

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
)

// openTestStore returns a PebbleStore backed by a temp directory.
// It registers t.Cleanup to close and remove the directory.
func openTestStore(t *testing.T) *storage.PebbleStore {
	t.Helper()
	dir, err := os.MkdirTemp("", "muninndb-plugin-test-*")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	db, err := storage.OpenPebble(dir, storage.DefaultOptions())
	if err != nil {
		os.RemoveAll(dir)
		t.Fatalf("open pebble: %v", err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 100})
	t.Cleanup(func() {
		store.Close()
		os.RemoveAll(dir)
	})
	return store
}

func TestStoreAdapter_Methods(t *testing.T) {
	store := openTestStore(t)
	adapter := &pluginStoreAdapter{store: store}
	ctx := context.Background()

	ws := store.VaultPrefix("test-vault")
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		Concept: "test concept",
		Content: "test content",
	})
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	ref := EngramRef{WS: ws, ID: id}

	// UpsertEntity should store an entity record.
	if err := adapter.UpsertEntity(ctx, ref, ExtractedEntity{Name: "PostgreSQL", Type: "database", Confidence: 0.9}); err != nil {
		t.Errorf("UpsertEntity should return nil, got %v", err)
	}

	// Verify the entity was stored.
	record, err := store.GetEntityRecord(ctx, ws, "postgresql")
	if err != nil {
		t.Fatalf("GetEntityRecord: %v", err)
	}
	if record == nil {
		t.Fatal("entity record should not be nil after UpsertEntity")
	}
	if record.Name != "PostgreSQL" {
		t.Errorf("entity name = %q, want %q", record.Name, "PostgreSQL")
	}

	// LinkEngramToEntity should link a real engram.
	if err := adapter.LinkEngramToEntity(ctx, ref, "PostgreSQL"); err != nil {
		t.Errorf("LinkEngramToEntity should return nil, got %v", err)
	}

	// UpsertRelationship should store a relationship record.
	if err := adapter.UpsertRelationship(ctx, ref, ExtractedRelation{FromEntity: "payment-service", ToEntity: "PostgreSQL", RelType: "uses", Weight: 0.9}); err != nil {
		t.Errorf("UpsertRelationship should return nil, got %v", err)
	}

	// UpdateDigest should update engram fields.
	result := &EnrichmentResult{
		Summary:    "PostgreSQL is used for payments",
		KeyPoints:  []string{"database", "payments"},
		MemoryType: "task",
		TypeLabel:  "database_task",
	}
	if err := adapter.UpdateDigest(ctx, ref, result); err != nil {
		t.Errorf("UpdateDigest should return nil, got %v", err)
	}

	// Verify digest was updated.
	eng, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	if eng.Summary != "PostgreSQL is used for payments" {
		t.Errorf("engram Summary = %q, want %q", eng.Summary, "PostgreSQL is used for payments")
	}
	if eng.MemoryType != storage.TypeTask {
		t.Errorf("engram MemoryType = %v, want %v", eng.MemoryType, storage.TypeTask)
	}
	if eng.TypeLabel != "database_task" {
		t.Errorf("engram TypeLabel = %q, want %q", eng.TypeLabel, "database_task")
	}
	flags, err := store.GetDigestFlags(ctx, id)
	if err != nil {
		t.Fatalf("GetDigestFlags: %v", err)
	}
	if flags&DigestSummarized == 0 {
		t.Fatalf("expected DigestSummarized flag to be set, flags=%08b", flags)
	}
	if flags&DigestClassified == 0 {
		t.Fatalf("expected DigestClassified flag to be set, flags=%08b", flags)
	}
}

func TestStoreAdapter_RejectsClearedEngram(t *testing.T) {
	ctx := t.Context()
	store, registry, _ := openTestStoreWithHNSW(t)
	t.Cleanup(registry.Close)
	adapter := NewStoreAdapter(store, registry)
	ws := store.VaultPrefix("cleared")
	id, err := store.WriteEngram(ctx, ws, &Engram{Concept: "original"})
	if err != nil {
		t.Fatal(err)
	}
	ref := EngramRef{WS: ws, ID: id}
	if err := adapter.CheckEmbedDim(ctx, ref, 384); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClearVault(ctx, ws); err != nil {
		t.Fatal(err)
	}
	other := store.VaultPrefix("other")
	if _, err := store.WriteEngram(ctx, other, &Engram{ID: id, Concept: "unrelated"}); err != nil {
		t.Fatal(err)
	}
	if err := adapter.UpdateEmbedding(ctx, ref, guardTestVec(384)); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("UpdateEmbedding after clear: %v", err)
	}
	if err := adapter.LinkEngramToEntity(ctx, ref, "queue"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("LinkEngramToEntity after clear: %v", err)
	}
	if err := adapter.UpsertRelationship(ctx, ref, ExtractedRelation{FromEntity: "queue", ToEntity: "database"}); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("UpsertRelationship after clear: %v", err)
	}
	for _, vault := range [][8]byte{ws, other} {
		if vec, err := store.GetEmbedding(ctx, vault, id); err != nil || vec != nil {
			t.Errorf("vault %x has vector %v after clear: %v", vault, vec, err)
		}
	}
}

func TestStoreAdapter_UpdateDigest_NilResult(t *testing.T) {
	store := openTestStore(t)
	adapter := &pluginStoreAdapter{store: store}

	if err := adapter.UpdateDigest(context.Background(), EngramRef{}, nil); err == nil {
		t.Fatal("expected error for nil enrichment result")
	}
}

func TestNewStoreAdapter(t *testing.T) {
	adapter := NewStoreAdapter(nil, nil)
	if adapter == nil {
		t.Fatal("NewStoreAdapter returned nil")
	}
}

func TestStoreAdapter_ScanWithoutFlagNilStore(t *testing.T) {
	// Verify the interface compliance.
	var _ PluginStore = &pluginStoreAdapter{}
}
