package plugin

import (
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage"
)

type EnrichmentStages uint16

const AllEnrichmentStages EnrichmentStages = DigestEntities | DigestRelationships | DigestClassified | DigestSummarized

func EnrichmentStage(name string) EnrichmentStages {
	switch name {
	case "entities":
		return DigestEntities
	case "relationships":
		return DigestRelationships
	case "classification":
		return DigestClassified
	case "summary":
		return DigestSummarized
	}
	return 0
}

func (stages EnrichmentStages) MissingFrom(eng *Engram) EnrichmentStages {
	if eng.Summary != "" {
		stages &^= DigestSummarized
	}
	if eng.MemoryType != storage.TypeFact || eng.TypeLabel != "" {
		stages &^= DigestClassified
	}
	return stages
}

func (r *EnrichmentResult) CompletedStages() EnrichmentStages {
	var completed EnrichmentStages
	if r.Entities != nil {
		completed |= DigestEntities
	}
	if r.Relationships != nil {
		completed |= DigestRelationships
	}
	if r.MemoryType != "" || r.TypeLabel != "" {
		completed |= DigestClassified
	}
	if r.Summary != "" || len(r.KeyPoints) != 0 {
		completed |= DigestSummarized
	}
	return completed
}

func PendingEnrichmentStages(ctx context.Context, store EnrichmentStore, ref EngramRef, eng *Engram) (EnrichmentStages, error) {
	flags, err := store.GetDigestFlags(ctx, ref)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return 0, fmt.Errorf("read enrichment flags: %w", err)
	}
	return AllEnrichmentStages.MissingFrom(eng) &^ EnrichmentStages(flags), nil
}

func RetryEnrichment(ctx context.Context, store EnrichmentStore, provider EnrichPlugin, ref EngramRef, eng *Engram) error {
	pending, err := PendingEnrichmentStages(ctx, store, ref, eng)
	if err != nil {
		return err
	}
	if pending == 0 {
		return ErrNothingToEnrich
	}
	result, err := provider.Enrich(ctx, eng, pending)
	if result == nil && err != nil {
		return err
	}
	return errors.Join(err, PersistEnrichmentResult(ctx, store, ref, pending, result))
}
