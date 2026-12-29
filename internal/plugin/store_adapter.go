package plugin

import (
	"context"
	"fmt"
	"time"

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

func PersistEnrichmentLocked(ctx context.Context, store *storage.PebbleStore, ref EngramRef, source string, explicit bool, stages EnrichmentStages, result *EnrichmentResult, opts AtomicEnrichmentOptions) (AtomicEnrichmentOutcome, error) {
	if source == "" {
		source = "mcp_agent"
	}
	adapter := &pluginStoreAdapter{store: store, source: source, explicit: explicit, locked: true}
	return adapter.ApplyEnrichmentAtomicWithOutcome(ctx, ref, stages, result, opts)
}

func (a *pluginStoreAdapter) ApplyEnrichmentAtomic(ctx context.Context, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult, opts AtomicEnrichmentOptions) error {
	_, err := a.ApplyEnrichmentAtomicWithOutcome(ctx, ref, stages, result, opts)
	return err
}

func (a *pluginStoreAdapter) ApplyEnrichmentAtomicWithOutcome(ctx context.Context, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult, opts AtomicEnrichmentOptions) (AtomicEnrichmentOutcome, error) {
	if result == nil {
		return AtomicEnrichmentOutcome{}, fmt.Errorf("enrich returned nil result")
	}
	bundle := storage.EnrichmentBundle{
		Source:            a.source,
		Explicit:          a.explicit,
		RequireLive:       opts.RequireLive,
		ExpectedInputHash: opts.ExpectedInputHash,
		ExpectedUpdatedAt: opts.ExpectedUpdatedAt,
		ExtraDigestFlags:  opts.ExtraDigestFlags,
		FailedStageFlags:  opts.FailedStageFlags,
	}
	if stages&DigestSummarized != 0 {
		bundle.ApplyDigest = true
		bundle.ApplySummary = true
		bundle.Summary = result.Summary
		bundle.KeyPoints = result.KeyPoints
	}
	if stages&DigestClassified != 0 {
		bundle.ApplyDigest = true
		bundle.ApplyClassify = true
		bundle.MemoryType = result.MemoryType
		bundle.TypeLabel = result.TypeLabel
	}
	if stages&DigestEntities != 0 {
		bundle.ApplyEntities = true
		bundle.Entities = make([]storage.EntityRecord, len(result.Entities))
		for i, entity := range result.Entities {
			bundle.Entities[i] = storage.EntityRecord{
				Name:       entity.Name,
				Type:       entity.Type,
				Confidence: entity.Confidence,
			}
		}
	}
	if stages&DigestRelationships != 0 {
		bundle.ApplyRelations = true
		bundle.Relationships = make([]storage.RelationshipRecord, len(result.Relationships))
		for i, rel := range result.Relationships {
			bundle.Relationships[i] = storage.RelationshipRecord{
				FromEntity: rel.FromEntity,
				ToEntity:   rel.ToEntity,
				RelType:    rel.RelType,
				Weight:     rel.Weight,
				Source:     a.source,
			}
		}
	}
	if a.locked {
		return a.store.ApplyEnrichmentAtomicLocked(ctx, ref.WS, ref.ID, bundle)
	}
	return a.store.ApplyEnrichmentAtomicWithOutcome(ctx, ref.WS, ref.ID, bundle)
}

func (a *pluginStoreAdapter) ApplyEmbeddingAtomic(ctx context.Context, ref EngramRef, vec []float32, flag uint16, expectedInputHash [32]byte) (bool, error) {
	if a.hnsw != nil {
		if err := types.CheckDim(a.hnsw.CachedVaultDim(ref.WS), len(vec)); err != nil {
			return false, err
		}
	}
	var autoLinks []storage.EmbeddingAutoLink
	if a.hnsw != nil {
		if results, err := a.hnsw.Search(ctx, ref.WS, vec, 5); err == nil && len(results) > 0 {
			autoLinks = make([]storage.EmbeddingAutoLink, 0, len(results))
			for _, r := range results {
				if r.ID == ref.ID {
					continue
				}
				weight := float32(r.Score * 0.8)
				if weight <= 0 {
					continue
				}
				autoLinks = append(autoLinks, storage.EmbeddingAutoLink{
					TargetID: storage.ULID(r.ID),
					Weight:   weight,
				})
			}
		}
	}
	applied, err := a.store.ApplyEmbeddingAtomic(ctx, ref.WS, ref.ID, vec, flag, expectedInputHash, autoLinks)
	if err != nil || !applied {
		return applied, err
	}
	if a.hnsw != nil {
		if err := a.hnsw.Insert(ctx, ref.WS, ref.ID, vec); err != nil {
			a.hnsw.ResetVault(ref.WS)
			return true, fmt.Errorf("%w: %w", ErrEmbeddingIndexDeferred, err)
		}
	}
	return true, nil
}

func (a *pluginStoreAdapter) CommittedEntities(ctx context.Context, ref EngramRef) ([]string, error) {
	var names []string
	err := a.store.ScanEngramEntities(ctx, ref.WS, ref.ID, func(name string) error {
		names = append(names, name)
		return nil
	})
	return names, err
}

func (a *pluginStoreAdapter) MarkDigestStageFailed(ctx context.Context, ref EngramRef, stageMask uint16, expectedInputHash [32]byte, expectedUpdatedAt time.Time) error {
	return a.store.MarkDigestStageFailed(ctx, ref.WS, ref.ID, stageMask, expectedInputHash, expectedUpdatedAt)
}

func (a *pluginStoreAdapter) FailedStagesForEngram(ctx context.Context, ws [8]byte, eng *Engram) (uint16, error) {
	return a.store.FailedStagesForEngram(ctx, ws, eng)
}

func (a *pluginStoreAdapter) SetDigestFlagIfLive(ctx context.Context, ref EngramRef, flag uint16, expectedInputHash [32]byte) error {
	return a.store.SetDigestFlagIfLive(ctx, ref.WS, ref.ID, flag, expectedInputHash)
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
