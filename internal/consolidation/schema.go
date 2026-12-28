package consolidation

import (
	"context"
	"log/slog"
	"slices"

	"github.com/scrypster/muninndb/internal/storage"
)

// runPhase3SchemaPromotion identifies and promotes highly-connected, high-confidence engrams
// to be schema nodes by boosting their relevance. An engram is promoted if:
// - Out-degree >= 10 (at least 10 forward associations)
// - Relevance >= 0.8
// Promotion boost: relevance = min(relevance * 1.1, 1.0)
func (w *Worker) runPhase3SchemaPromotion(ctx context.Context, store *storage.PebbleStore, wsPrefix [8]byte, report *ConsolidationReport) error {
	const minOutDegree = 10
	const minRelevance = 0.8
	const boostFactor = 1.1

	const batchSize = 500
	candidates, err := selectRelevanceCandidates(ctx, store, wsPrefix, func(row storage.EngramFields) bool {
		return row.Relevance >= minRelevance
	})
	if err != nil {
		return err
	}

	for batch := range slices.Chunk(candidates, batchSize) {
		if err := ctx.Err(); err != nil {
			return err
		}
		ids := make([]storage.ULID, len(batch))
		for i, eng := range batch {
			ids[i] = eng.id
		}
		assocs, err := store.GetAssociations(ctx, wsPrefix, ids, minOutDegree)
		if err != nil {
			return err
		}
		for _, eng := range batch {
			if len(assocs[eng.id]) < minOutDegree {
				continue
			}
			if !w.DryRun {
				newRelevance := float32(min(float64(eng.relevance)*boostFactor, 1))
				if err := store.UpdateRelevance(ctx, wsPrefix, eng.id, newRelevance, eng.stability); err != nil {
					slog.Warn("consolidation phase 3: failed to promote engram", "id", eng.id, "error", err)
					continue
				}
			}
			report.PromotedNodes++
		}
	}
	slog.Debug("consolidation phase 3 (schema promotion) completed", "promoted", report.PromotedNodes)
	return nil
}
