package enrich

import (
	"context"
	"fmt"
	"testing"

	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
)

type mockPluginStore struct {
	upsertedEntities []plugin.ExtractedEntity
	linkedEngrams    []struct {
		ref    plugin.EngramRef
		entity string
	}
	upsertedRels []struct {
		ref plugin.EngramRef
		rel plugin.ExtractedRelation
	}
	failOnUpsertEntity bool
	failOnLink         bool
	failOnUpsertRel    bool
}

func (m *mockPluginStore) UpsertEntity(_ context.Context, _ plugin.EngramRef, e plugin.ExtractedEntity) error {
	if m.failOnUpsertEntity {
		return fmt.Errorf("upsert entity failed")
	}
	m.upsertedEntities = append(m.upsertedEntities, e)
	return nil
}

func (m *mockPluginStore) LinkEngramToEntity(_ context.Context, ref plugin.EngramRef, name string) error {
	if m.failOnLink {
		return fmt.Errorf("link failed")
	}
	m.linkedEngrams = append(m.linkedEngrams, struct {
		ref    plugin.EngramRef
		entity string
	}{ref, name})
	return nil
}

func (m *mockPluginStore) UpsertRelationship(_ context.Context, ref plugin.EngramRef, rel plugin.ExtractedRelation) error {
	if m.failOnUpsertRel {
		return fmt.Errorf("upsert relationship failed")
	}
	m.upsertedRels = append(m.upsertedRels, struct {
		ref plugin.EngramRef
		rel plugin.ExtractedRelation
	}{ref, rel})
	return nil
}

// Unused interface methods
func (m *mockPluginStore) PendingEngrams(context.Context, uint16, int) (storage.PendingWork, error) {
	return storage.PendingWork{}, nil
}
func (m *mockPluginStore) ScanPending(context.Context, storage.PendingRange) plugin.EngramIterator {
	return nil
}
func (m *mockPluginStore) SetDigestFlag(context.Context, plugin.ULID, uint16) error    { return nil }
func (m *mockPluginStore) GetDigestFlags(context.Context, plugin.ULID) (uint16, error) { return 0, nil }
func (m *mockPluginStore) UpdateEmbedding(context.Context, plugin.EngramRef, []float32) error {
	return nil
}
func (m *mockPluginStore) UpdateDigest(context.Context, plugin.EngramRef, *plugin.EnrichmentResult) error {
	return nil
}
func (m *mockPluginStore) HNSWInsert(context.Context, plugin.EngramRef, []float32) error { return nil }
func (m *mockPluginStore) CheckEmbedDim(context.Context, plugin.EngramRef, int) error    { return nil }
func (m *mockPluginStore) AutoLinkByEmbedding(context.Context, plugin.EngramRef, []float32) error {
	return nil
}
func (m *mockPluginStore) IncrementEntityCoOccurrence(context.Context, plugin.EngramRef, string, string) error {
	return nil
}

func TestStoreEntities_Success(t *testing.T) {
	store := &mockPluginStore{}
	ref := plugin.EngramRef{ID: storage.NewULID()}
	entities := []plugin.ExtractedEntity{
		{Name: "Go", Type: "language", Confidence: 0.9},
		{Name: "PostgreSQL", Type: "database", Confidence: 0.95},
	}

	err := StoreEntities(context.Background(), store, ref, entities)
	if err != nil {
		t.Fatalf("StoreEntities failed: %v", err)
	}
	if len(store.upsertedEntities) != 2 {
		t.Fatalf("expected 2 upserted entities, got %d", len(store.upsertedEntities))
	}
	if len(store.linkedEngrams) != 2 {
		t.Fatalf("expected 2 links, got %d", len(store.linkedEngrams))
	}
}

func TestStoreEntities_Empty(t *testing.T) {
	store := &mockPluginStore{}
	err := StoreEntities(context.Background(), store, plugin.EngramRef{ID: storage.NewULID()}, nil)
	if err != nil {
		t.Fatalf("StoreEntities with nil should succeed: %v", err)
	}
}

func TestStoreEntities_UpsertError(t *testing.T) {
	store := &mockPluginStore{failOnUpsertEntity: true}
	entities := []plugin.ExtractedEntity{{Name: "X", Type: "tool", Confidence: 0.5}}

	err := StoreEntities(context.Background(), store, plugin.EngramRef{ID: storage.NewULID()}, entities)
	if err == nil {
		t.Fatal("expected error from UpsertEntity failure")
	}
}

func TestStoreEntities_LinkError(t *testing.T) {
	store := &mockPluginStore{failOnLink: true}
	entities := []plugin.ExtractedEntity{{Name: "X", Type: "tool", Confidence: 0.5}}

	err := StoreEntities(context.Background(), store, plugin.EngramRef{ID: storage.NewULID()}, entities)
	if err == nil {
		t.Fatal("expected error from LinkEngramToEntity failure")
	}
}

func TestStoreRelationships_Success(t *testing.T) {
	store := &mockPluginStore{}
	ref := plugin.EngramRef{ID: storage.NewULID()}
	rels := []plugin.ExtractedRelation{
		{FromEntity: "app", ToEntity: "PostgreSQL", RelType: "uses", Weight: 0.9},
		{FromEntity: "Go", ToEntity: "app", RelType: "implements", Weight: 0.8},
	}

	err := StoreRelationships(context.Background(), store, ref, rels)
	if err != nil {
		t.Fatalf("StoreRelationships failed: %v", err)
	}
	if len(store.upsertedRels) != 2 {
		t.Fatalf("expected 2 upserted rels, got %d", len(store.upsertedRels))
	}
}

func TestStoreRelationships_Empty(t *testing.T) {
	store := &mockPluginStore{}
	err := StoreRelationships(context.Background(), store, plugin.EngramRef{ID: storage.NewULID()}, nil)
	if err != nil {
		t.Fatalf("StoreRelationships with nil should succeed: %v", err)
	}
}

func TestStoreRelationships_Error(t *testing.T) {
	store := &mockPluginStore{failOnUpsertRel: true}
	rels := []plugin.ExtractedRelation{
		{FromEntity: "a", ToEntity: "b", RelType: "uses", Weight: 0.5},
	}

	err := StoreRelationships(context.Background(), store, plugin.EngramRef{ID: storage.NewULID()}, rels)
	if err == nil {
		t.Fatal("expected error from UpsertRelationship failure")
	}
}
