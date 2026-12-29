package plugin

import (
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/types"
)

// pluginStoreAdapter wraps *storage.PebbleStore and the HNSW registry to
// implement the plugin.PluginStore interface.
type pluginStoreAdapter struct {
	store    *storage.PebbleStore
	hnsw     *hnswpkg.Registry
	source   string
	explicit bool
	locked   bool
}

// NewStoreAdapter returns a PluginStore backed by the given PebbleStore and HNSW registry.
func NewStoreAdapter(store *storage.PebbleStore, hnsw *hnswpkg.Registry) PluginStore {
	return &pluginStoreAdapter{store: store, hnsw: hnsw, source: "plugin:enrich"}
}

func NewEnrichmentStore(store *storage.PebbleStore, source string) EnrichmentStore {
	return &pluginStoreAdapter{store: store, source: source}
}

func PersistManualEnrichment(ctx context.Context, store *storage.PebbleStore, ref EngramRef, source string, result *EnrichmentResult) error {
	unlock := store.LockEngram(storage.ULID(ref.ID))
	defer unlock()
	return PersistManualEnrichmentLocked(ctx, store, ref, source, result)
}

func PersistManualEnrichmentLocked(ctx context.Context, store *storage.PebbleStore, ref EngramRef, source string, result *EnrichmentResult) error {
	if result == nil {
		return fmt.Errorf("enrich returned nil result")
	}
	if source == "" {
		source = "mcp_agent"
	}
	stages := result.CompletedStages()
	w := storage.ManualEnrichmentWrite{
		Summary:          result.Summary,
		KeyPoints:        result.KeyPoints,
		MemoryType:       result.MemoryType,
		TypeLabel:        result.TypeLabel,
		Source:           source,
		StageFlags:       uint16(stages),
		BumpStages:       uint16(stages),
		ExplicitEntities: true,
	}
	if len(result.Entities) > 0 {
		w.Entities = make([]storage.EntityRecord, len(result.Entities))
		for i, entity := range result.Entities {
			w.Entities[i] = storage.EntityRecord{Name: entity.Name, Type: entity.Type, Confidence: entity.Confidence}
		}
	}
	if len(result.Relationships) > 0 {
		w.Relationships = make([]storage.RelationshipRecord, len(result.Relationships))
		for i, rel := range result.Relationships {
			w.Relationships[i] = storage.RelationshipRecord{
				FromEntity: rel.FromEntity,
				ToEntity:   rel.ToEntity,
				RelType:    rel.RelType,
				Weight:     rel.Weight,
				Source:     source,
			}
		}
	}
	_, _, _, err := store.ApplyManualEnrichmentLocked(ctx, ref.WS, storage.ULID(ref.ID), w)
	return err
}

func (a *pluginStoreAdapter) ApplyEnrichmentAtomic(ctx context.Context, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult) error {
	if result == nil {
		return fmt.Errorf("enrich returned nil result")
	}
	stages &= result.CompletedStages()
	if stages == 0 {
		return nil
	}
	apply := func() error {
		curFlags, _, flagsErr := a.store.GetDigestState(ctx, ref.WS, storage.ULID(ref.ID))
		if flagsErr != nil && !errors.Is(flagsErr, pebble.ErrNotFound) {
			return fmt.Errorf("read digest state: %w", flagsErr)
		}
		if !a.explicit {
			stages &^= EnrichmentStages(curFlags)
			if stages == 0 {
				return nil
			}
		}
		w := storage.ManualEnrichmentWrite{
			Source:           a.source,
			StageFlags:       uint16(stages),
			BumpStages:       uint16(stages),
			ExplicitEntities: a.explicit,
		}
		if stages&DigestSummarized != 0 {
			w.Summary = result.Summary
			w.KeyPoints = result.KeyPoints
		}
		if stages&DigestClassified != 0 {
			w.MemoryType = result.MemoryType
			w.TypeLabel = result.TypeLabel
		}
		if stages&DigestEntities != 0 && len(result.Entities) > 0 {
			w.Entities = make([]storage.EntityRecord, len(result.Entities))
			for i, entity := range result.Entities {
				w.Entities[i] = storage.EntityRecord{Name: entity.Name, Type: entity.Type, Confidence: entity.Confidence}
			}
		}
		if stages&DigestRelationships != 0 && len(result.Relationships) > 0 {
			w.Relationships = make([]storage.RelationshipRecord, len(result.Relationships))
			for i, rel := range result.Relationships {
				w.Relationships[i] = storage.RelationshipRecord{
					FromEntity: rel.FromEntity,
					ToEntity:   rel.ToEntity,
					RelType:    rel.RelType,
					Weight:     rel.Weight,
					Source:     a.source,
				}
			}
		}
		_, _, _, err := a.store.ApplyManualEnrichmentLocked(ctx, ref.WS, storage.ULID(ref.ID), w)
		return err
	}
	if a.locked {
		return apply()
	}
	unlock := a.store.LockEngram(storage.ULID(ref.ID))
	defer unlock()
	return apply()
}

func (a *pluginStoreAdapter) PendingEngrams(ctx context.Context, exclude uint16, limit int) (storage.PendingWork, error) {
	return a.store.PendingEngrams(ctx, exclude, limit)
}

func (a *pluginStoreAdapter) ScanPending(ctx context.Context, span storage.PendingRange) EngramIterator {
	return a.store.ScanPending(ctx, span)
}

func (a *pluginStoreAdapter) SetDigestFlag(ctx context.Context, ref EngramRef, flag uint16) error {
	if a.locked {
		return a.store.SetDigestFlagLocked(ctx, ref.WS, ref.ID, flag)
	}
	return a.store.SetDigestFlag(ctx, ref.WS, ref.ID, flag)
}

func (a *pluginStoreAdapter) GetDigestFlags(ctx context.Context, ref EngramRef) (uint16, error) {
	return a.store.GetDigestFlags(ctx, ref.WS, ref.ID)
}

func (a *pluginStoreAdapter) UpdateEmbedding(ctx context.Context, ref EngramRef, vec []float32) error {
	if err := types.CheckDim(a.hnsw.CachedVaultDim(ref.WS), len(vec)); err != nil {
		return err
	}
	return a.store.UpdateExistingEmbedding(ctx, ref.WS, ref.ID, vec)
}

// CheckEmbedDim implements PluginStore (issue #582).
func (a *pluginStoreAdapter) CheckEmbedDim(_ context.Context, ref EngramRef, dim int) error {
	if err := a.store.RequireEngram(ref.WS, ref.ID); err != nil {
		return err
	}
	return a.store.CheckEmbeddingDim(ref.WS, a.hnsw.CachedVaultDim(ref.WS), dim)
}

func (a *pluginStoreAdapter) UpdateDigest(ctx context.Context, ref EngramRef, result *EnrichmentResult) error {
	if result == nil {
		return fmt.Errorf("UpdateDigest: nil enrichment result")
	}
	if a.locked {
		return a.store.UpdateDigestLocked(ctx, ref.WS, ref.ID, result.Summary, result.KeyPoints, result.MemoryType, result.TypeLabel)
	}
	return a.store.UpdateDigest(ctx, ref.WS, ref.ID, result.Summary, result.KeyPoints, result.MemoryType, result.TypeLabel)
}

func (a *pluginStoreAdapter) StoreEntities(ctx context.Context, ref EngramRef, entities []ExtractedEntity) error {
	records := make([]storage.EntityRecord, len(entities))
	for i, entity := range entities {
		records[i] = storage.EntityRecord{Name: entity.Name, Type: entity.Type, Confidence: entity.Confidence}
	}
	stage := storage.EntityStage{Records: records, Source: a.source, Explicit: a.explicit}
	if a.locked {
		return a.store.ApplyEntityStageLocked(ctx, ref.WS, ref.ID, stage)
	}
	return a.store.ApplyEntityStage(ctx, ref.WS, ref.ID, stage)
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
		Source:     a.source,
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
