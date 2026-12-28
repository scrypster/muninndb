package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// PersistEnrichmentResult writes an enrichment result and marks per-stage flags
// only after the corresponding stage data has been stored successfully.
func PersistEnrichmentResult(ctx context.Context, store EnrichmentStore, ref EngramRef, stages EnrichmentStages, result *EnrichmentResult) error {
	if result == nil {
		return fmt.Errorf("enrich returned nil result")
	}
	var digest EnrichmentResult
	if stages&DigestSummarized != 0 {
		digest.Summary, digest.KeyPoints = result.Summary, result.KeyPoints
	}
	if stages&DigestClassified != 0 {
		digest.MemoryType, digest.TypeLabel = result.MemoryType, result.TypeLabel
	}
	if digest.Summary != "" || len(digest.KeyPoints) > 0 || digest.MemoryType != "" || digest.TypeLabel != "" {
		if err := store.UpdateDigest(ctx, ref, &digest); err != nil {
			return fmt.Errorf("persist enriched digest: %w", err)
		}
	}

	var entitiesErr, relationshipsErr error
	if stages&DigestEntities != 0 && result.Entities != nil {
		entitiesErr = persistEntityStage(ctx, store, ref, result.Entities)
	}
	if stages&DigestRelationships != 0 && result.Relationships != nil {
		relationshipsErr = persistRelationshipStage(ctx, store, ref, result.Relationships)
	}
	return errors.Join(entitiesErr, relationshipsErr)
}

func persistEntityStage(ctx context.Context, store EnrichmentStore, ref EngramRef, entities []ExtractedEntity) error {
	var linkedEntityNames []string
	var errs []string

	for _, entity := range entities {
		if err := store.UpsertEntity(ctx, ref, entity); err != nil {
			slog.Warn("enrich: failed to upsert entity", "id", ref.ID.String(), "name", entity.Name, "err", err)
			errs = append(errs, fmt.Sprintf("upsert entity %q: %v", entity.Name, err))
			continue
		}
		if err := store.LinkEngramToEntity(ctx, ref, entity.Name); err != nil {
			slog.Warn("enrich: failed to link engram to entity", "id", ref.ID.String(), "name", entity.Name, "err", err)
			errs = append(errs, fmt.Sprintf("link entity %q: %v", entity.Name, err))
			continue
		}
		linkedEntityNames = append(linkedEntityNames, entity.Name)
	}

	for i := 0; i < len(linkedEntityNames); i++ {
		for j := i + 1; j < len(linkedEntityNames); j++ {
			if err := store.IncrementEntityCoOccurrence(ctx, ref, linkedEntityNames[i], linkedEntityNames[j]); err != nil {
				slog.Warn("enrich: failed to increment entity co-occurrence",
					"id", ref.ID.String(),
					"name_a", linkedEntityNames[i],
					"name_b", linkedEntityNames[j],
					"err", err)
				errs = append(errs, fmt.Sprintf("increment entity co-occurrence %q/%q: %v", linkedEntityNames[i], linkedEntityNames[j], err))
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("entities: %s", strings.Join(errs, "; "))
	}
	if err := store.SetDigestFlag(ctx, ref.ID, DigestEntities); err != nil {
		return fmt.Errorf("set DigestEntities flag: %w", err)
	}
	return nil
}

func persistRelationshipStage(ctx context.Context, store EnrichmentStore, ref EngramRef, relationships []ExtractedRelation) error {
	var errs []string
	for _, rel := range relationships {
		if err := store.UpsertRelationship(ctx, ref, rel); err != nil {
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
	if err := store.SetDigestFlag(ctx, ref.ID, DigestRelationships); err != nil {
		return fmt.Errorf("set DigestRelationships flag: %w", err)
	}
	return nil
}
