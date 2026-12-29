package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

var (
	ErrEnrichmentSupersededDeleted = storage.ErrSupersededDeleted
	ErrEnrichmentConflict          = storage.ErrEnrichmentConflict
	ErrEmbeddingIndexDeferred      = errors.New("embedding committed durably; HNSW indexing deferred")
)

type AtomicEnrichmentOptions struct {
	RequireLive       bool
	ExpectedInputHash [32]byte
	ExpectedUpdatedAt time.Time
	ExtraDigestFlags  uint16
	FailedStageFlags  uint16
}

type AtomicEnrichmentOutcome = storage.EnrichmentApplyOutcome

type AtomicEnrichmentStore interface {
	ApplyEnrichmentAtomic(ctx context.Context, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult, opts AtomicEnrichmentOptions) error
	ApplyEnrichmentAtomicWithOutcome(ctx context.Context, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult, opts AtomicEnrichmentOptions) (AtomicEnrichmentOutcome, error)
}

type AtomicEmbeddingStore interface {
	ApplyEmbeddingAtomic(ctx context.Context, ref EngramRef, vec []float32, flag uint16, expectedInputHash [32]byte) (bool, error)
}

func PersistEnrichmentResult(ctx context.Context, store EnrichmentStore, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult) error {
	return persistEnrichmentResult(ctx, store, ref, stages, result, false, AtomicEnrichmentOptions{})
}

func PersistEnrichmentResultWithOptions(ctx context.Context, store EnrichmentStore, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult, opts AtomicEnrichmentOptions) error {
	return persistEnrichmentResult(ctx, store, ref, stages, result, false, opts)
}

func persistEnrichmentResult(ctx context.Context, store EnrichmentStore, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult, failFast bool, opts AtomicEnrichmentOptions) error {
	if result == nil {
		return fmt.Errorf("enrich returned nil result")
	}
	stages &= result.CompletedStages()
	if atomicStore, ok := store.(AtomicEnrichmentStore); ok {
		return atomicStore.ApplyEnrichmentAtomic(ctx, ref, stages, result, opts)
	}

	var digest EnrichmentResult
	if stages&DigestSummarized != 0 {
		digest.Summary, digest.KeyPoints = result.Summary, result.KeyPoints
	}
	if stages&DigestClassified != 0 {
		digest.MemoryType, digest.TypeLabel = result.MemoryType, result.TypeLabel
	}
	if stages&(DigestSummarized|DigestClassified) != 0 {
		if err := store.UpdateDigest(ctx, ref, &digest); err != nil {
			return fmt.Errorf("persist enriched digest: %w", err)
		}
	}

	var entitiesErr, relationshipsErr error
	if stages&DigestEntities != 0 {
		entitiesErr = store.StoreEntities(ctx, ref, result.Entities)
		if failFast && entitiesErr != nil {
			return entitiesErr
		}
	}
	if stages&DigestRelationships != 0 {
		relationshipsErr = persistRelationshipStage(ctx, store, ref, result.Relationships, failFast)
	}
	return errors.Join(entitiesErr, relationshipsErr)
}

func persistRelationshipStage(ctx context.Context, store EnrichmentStore, ref EngramRef, relationships []ExtractedRelation, failFast bool) error {
	var errs []string
	for _, rel := range relationships {
		if err := store.UpsertRelationship(ctx, ref, rel); err != nil {
			if failFast {
				return fmt.Errorf("upsert relationship %q: %w", rel.RelType, err)
			}
			slog.Warn("enrich: failed to upsert relationship",
				"id", ref.ID.String(),
				"from", rel.FromEntity,
				"to", rel.ToEntity,
				"type", rel.RelType,
				"err", err)
			errs = append(errs, fmt.Sprintf("upsert relationship %q->%q (%s): %v", rel.FromEntity, rel.ToEntity, rel.RelType, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("relationships: %s", strings.Join(errs, "; "))
	}
	if err := store.SetDigestFlag(ctx, ref, DigestRelationships); err != nil {
		return fmt.Errorf("set DigestRelationships flag: %w", err)
	}
	return nil
}
