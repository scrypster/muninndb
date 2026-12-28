package plugin

import (
	"context"
	"fmt"

	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/storage"
)

// pluginStoreAdapter wraps *storage.PebbleStore and the HNSW registry to
// implement the plugin.PluginStore interface.
type pluginStoreAdapter struct {
	store *storage.PebbleStore
	hnsw  *hnswpkg.Registry
}

// NewStoreAdapter returns a PluginStore backed by the given PebbleStore and HNSW registry.
func NewStoreAdapter(store *storage.PebbleStore, hnsw *hnswpkg.Registry) PluginStore {
	return &pluginStoreAdapter{store: store, hnsw: hnsw}
}

func (a *pluginStoreAdapter) CountWithoutFlag(ctx context.Context, flag, skipFlags uint16) (int64, error) {
	return a.store.CountWithoutFlag(ctx, flag, skipFlags)
}

func (a *pluginStoreAdapter) ScanWithoutFlag(ctx context.Context, flag, skipFlags uint16) EngramIterator {
	iter := a.store.ScanWithoutFlag(ctx, flag, skipFlags)
	if iter == nil {
		// Prevent a typed-nil concrete pointer from being wrapped in a non-nil
		// interface value, which would cause a nil-dereference panic in the caller.
		return nil
	}
	return iter
}

func (a *pluginStoreAdapter) SetDigestFlag(ctx context.Context, id ULID, flag uint16) error {
	return a.store.SetDigestFlag(ctx, id, flag)
}

func (a *pluginStoreAdapter) GetDigestFlags(ctx context.Context, id ULID) (uint16, error) {
	return a.store.GetDigestFlags(ctx, id)
}

func (a *pluginStoreAdapter) UpdateEmbedding(ctx context.Context, ref EngramRef, vec []float32) error {
	// Refuse an embedding whose dimension differs from the vault's established
	// dimension (issue #582) — checked before the embedding is persisted, so a
	// mismatched vector is never stranded in storage. HNSWInsert has the same
	// guard, but by then the 0x18 embedding key would already be written.
	if err := a.CheckEmbedDim(ctx, ref, len(vec)); err != nil {
		return err
	}
	return a.store.UpdateEmbedding(ctx, ref.WS, ref.ID, vec)
}

// CheckEmbedDim implements PluginStore (issue #582).
func (a *pluginStoreAdapter) CheckEmbedDim(_ context.Context, ref EngramRef, dim int) error {
	if err := a.store.RequireEngram(ref.WS, ref.ID); err != nil {
		return err
	}
	want := a.hnsw.CachedVaultDim(ref.WS)
	if want == 0 {
		// Best-effort: an error here just skips the pre-check; the
		// Registry.Insert backstop still enforces the invariant.
		want, _ = a.store.VaultEmbedDimOnDisk(ref.WS)
	}
	return hnswpkg.CheckDim(want, dim)
}

func (a *pluginStoreAdapter) UpdateDigest(ctx context.Context, ref EngramRef, result *EnrichmentResult) error {
	if result == nil {
		return fmt.Errorf("UpdateDigest: nil enrichment result")
	}
	return a.store.UpdateDigest(ctx, ref.WS, ref.ID, result.Summary, result.KeyPoints, result.MemoryType, result.TypeLabel)
}

func (a *pluginStoreAdapter) UpsertEntity(ctx context.Context, ref EngramRef, entity ExtractedEntity) error {
	if err := a.store.RequireEngram(ref.WS, ref.ID); err != nil {
		return err
	}
	record := storage.EntityRecord{
		Name:       entity.Name,
		Type:       entity.Type,
		Confidence: entity.Confidence,
	}
	return a.store.UpsertEntityRecord(ctx, ref.WS, record, "plugin:enrich")
}

func (a *pluginStoreAdapter) LinkEngramToEntity(ctx context.Context, ref EngramRef, entityName string) error {
	if err := a.store.RequireEngram(ref.WS, ref.ID); err != nil {
		return err
	}
	return a.store.WriteEntityEngramLink(ctx, ref.WS, ref.ID, entityName)
}

func (a *pluginStoreAdapter) IncrementEntityCoOccurrence(ctx context.Context, ref EngramRef, nameA, nameB string) error {
	if err := a.store.RequireEngram(ref.WS, ref.ID); err != nil {
		return err
	}
	return a.store.IncrementEntityCoOccurrence(ctx, ref.WS, nameA, nameB)
}

func (a *pluginStoreAdapter) UpsertRelationship(ctx context.Context, ref EngramRef, rel ExtractedRelation) error {
	if err := a.store.RequireEngram(ref.WS, ref.ID); err != nil {
		return err
	}
	record := storage.RelationshipRecord{
		FromEntity: rel.FromEntity,
		ToEntity:   rel.ToEntity,
		RelType:    rel.RelType,
		Weight:     rel.Weight,
		Source:     "plugin:enrich",
	}
	return a.store.UpsertRelationshipRecord(ctx, ref.WS, ref.ID, record)
}

func (a *pluginStoreAdapter) HNSWInsert(ctx context.Context, ref EngramRef, vec []float32) error {
	if err := a.store.RequireEngram(ref.WS, ref.ID); err != nil {
		return err
	}
	return a.hnsw.Insert(ctx, ref.WS, ref.ID, vec)
}

func (a *pluginStoreAdapter) AutoLinkByEmbedding(ctx context.Context, ref EngramRef, vec []float32) error {
	if err := a.store.RequireEngram(ref.WS, ref.ID); err != nil {
		return nil // not a fatal error
	}
	results, err := a.hnsw.Search(ctx, ref.WS, vec, 5)
	if err != nil || len(results) == 0 {
		return nil
	}
	for _, r := range results {
		if r.ID == ref.ID {
			continue // skip self
		}
		// Write a RELATES_TO association with weight = similarity * 0.8
		weight := float32(r.Score * 0.8)
		if weight <= 0 {
			continue
		}
		assoc := &storage.Association{
			TargetID: storage.ULID(r.ID),
			RelType:  storage.RelRelatesTo,
			Weight:   weight,
		}
		_ = a.store.WriteAssociation(ctx, ref.WS, ref.ID, storage.ULID(r.ID), assoc)
	}
	return nil
}
