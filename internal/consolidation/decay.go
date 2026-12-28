package consolidation

import (
	"context"
	"log/slog"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func (w *Worker) runPhase4DecayAcceleration(ctx context.Context, store *storage.PebbleStore, wsPrefix [8]byte, report *ConsolidationReport, now time.Time) error {
	const maxAccessCount = 2
	const maxRelevance = 0.3
	const ageThreshold = 30 * 24 * time.Hour
	candidates, err := selectRelevanceCandidates(ctx, store, wsPrefix, func(row storage.EngramFields) bool {
		return row.AccessCount < maxAccessCount && row.Relevance < maxRelevance && now.Sub(row.CreatedAt) >= ageThreshold
	})
	if err != nil {
		return err
	}

	for _, eng := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !w.DryRun {
			if err := store.UpdateRelevance(ctx, wsPrefix, eng.id, eng.relevance*0.5, eng.stability); err != nil {
				slog.Warn("consolidation phase 4: failed to decay engram", "id", eng.id, "error", err)
				continue
			}
		}
		report.DecayedEngrams++
	}
	slog.Debug("consolidation phase 4 (decay acceleration) completed", "decayed", report.DecayedEngrams)
	return nil
}
