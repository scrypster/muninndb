package consolidation

import (
	"context"
	"log/slog"
	"math"

	"github.com/scrypster/muninndb/internal/storage"
)

func (w *Worker) runPhase5TransitiveInference(ctx context.Context, store *storage.PebbleStore, wsPrefix [8]byte, report *ConsolidationReport) error {
	//   - autoassoc mints edges at 0.3;
	//   - archive restore returns them at peakWeight * 0.25;
	//   - Hebbian growth needs the dead engram to appear in a recall RESULT,
	//     which phase 6 (and recall's own filtering) prevents.
	//
	// So a dangling edge cannot climb to 0.7 and cannot seed an inference.
	const minWeight = 0.7
	const confidenceDiscount = 0.8

	if report.InferredEdges >= w.MaxTransitive {
		return nil
	}

	var allIDs []storage.ULID
	err := scanEngramFields(ctx, store, wsPrefix, func(row storage.EngramFields) {
		allIDs = append(allIDs, row.ID)
	})
	if err != nil {
		return err
	}

	if len(allIDs) == 0 {
		return nil
	}

	allAssocs, err := store.GetAssociations(ctx, wsPrefix, allIDs, 100)
	if err != nil {
		return err
	}

	eligible := func(edge storage.Association) bool {
		return max(edge.Weight, edge.PeakWeight) >= minWeight
	}
	for _, a := range allIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		seen := make(map[storage.ULID]struct{})
		for _, ab := range allAssocs[a] {
			if !eligible(ab) {
				continue
			}
			for _, bc := range allAssocs[ab.TargetID] {
				if !eligible(bc) {
					continue
				}
				c := bc.TargetID
				if _, ok := seen[c]; ok {
					continue
				}
				weight := ab.Weight * bc.Weight * confidenceDiscount
				if math.IsNaN(float64(weight)) || math.IsInf(float64(weight), 0) {
					continue
				}
				seen[c] = struct{}{}
				added, err := store.InferAssociation(ctx, wsPrefix, a, c, weight, w.DryRun)
				if err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					slog.Warn("consolidation phase 5: failed to infer association", "a", a, "c", c, "error", err)
					continue
				}
				if !added {
					continue
				}
				report.InferredEdges++
				if report.InferredEdges >= w.MaxTransitive {
					return nil
				}
			}
		}
	}
	slog.Debug("consolidation phase 5 (transitive inference) completed", "inferred", report.InferredEdges)
	return nil
}
