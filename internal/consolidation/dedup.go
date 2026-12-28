package consolidation

import (
	"context"
	"fmt"
	"log/slog"
	"math"

	"github.com/scrypster/muninndb/internal/storage"
)

func (w *Worker) runPhase2Dedup(ctx context.Context, store *storage.PebbleStore, wsPrefix [8]byte, report *ConsolidationReport, vault string) error {
	_, candidates, err := scanDedupVault(ctx, store, wsPrefix, vault)
	if err != nil {
		return err
	}
	return w.deduplicate(ctx, wsPrefix, report, candidates)
}

func (w *Worker) deduplicate(ctx context.Context, wsPrefix [8]byte, report *ConsolidationReport, candidates []*storage.Engram) error {
	similarityThreshold := float32(0.95)
	if w.DedupThreshold > 0 {
		similarityThreshold = w.DedupThreshold
	}

	if len(candidates) < 2 {
		slog.Debug("consolidation phase 2 (dedup): not enough engrams with embeddings", "count", len(candidates))
		return nil
	}

	clusters, err := findDuplicateClusters(ctx, candidates, similarityThreshold)
	if err != nil {
		return err
	}
	report.DedupClusters = len(clusters)

	// Process each cluster: keep representative, archive others
	for _, members := range clusters {
		if err := ctx.Err(); err != nil {
			return err
		}

		// Cap at MaxDedup pairs per run
		if report.MergedEngrams >= w.MaxDedup {
			slog.Debug("consolidation phase 2: reached max dedup limit", "limit", w.MaxDedup)
			break
		}

		// Elect representative: highest relevance * confidence
		var representative *storage.Engram
		maxScore := float64(-1)
		for _, member := range members {
			score := float64(member.Relevance) * float64(member.Confidence)
			if score > maxScore {
				maxScore = score
				representative = member
			}
		}

		if representative == nil {
			continue
		}

		cluster := storage.DuplicateCluster{Survivor: representative.ID}
		remaining := w.MaxDedup - report.MergedEngrams
		for _, member := range members {
			if member.ID == representative.ID {
				continue
			}
			if divergesOnLoadBearingToken(representative, member) {
				report.DedupSeparated++
				continue
			}
			if len(cluster.Duplicates) < remaining {
				cluster.Duplicates = append(cluster.Duplicates, member.ID)
			}
		}
		if len(cluster.Duplicates) == 0 {
			continue
		}
		if w.DryRun {
			report.MergedEngrams += len(cluster.Duplicates)
			continue
		}

		merged, err := w.Engine.MergeDuplicates(ctx, report.Vault, wsPrefix, cluster)
		report.MergedEngrams += merged
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("consolidation phase 2: failed to merge cluster", "id", cluster.Survivor, "error", err)
			report.Errors = append(report.Errors, fmt.Sprintf("dedup: merge into %s: %v", cluster.Survivor, err))
		}
	}

	slog.Debug("consolidation phase 2 (dedup) completed", "clusters", report.DedupClusters, "merged", report.MergedEngrams)
	return nil
}

type measuredVector struct {
	values    []float32
	magnitude float64
}

func measureVector(values []float32) measuredVector {
	var squared float64
	for _, x := range values {
		squared += float64(x) * float64(x)
	}
	return measuredVector{values: values, magnitude: math.Sqrt(squared)}
}

func (a measuredVector) cosine(b measuredVector) float32 {
	if len(a.values) != len(b.values) || a.magnitude == 0 || b.magnitude == 0 {
		return 0
	}
	var dot float64
	for i, x := range a.values {
		dot += float64(x) * float64(b.values[i])
	}
	return float32(dot / (a.magnitude * b.magnitude))
}

const cosineSampleStride = 8

func (a measuredVector) canReach(b measuredVector, threshold float32) bool {
	if len(a.values) != len(b.values) || a.magnitude == 0 || b.magnitude == 0 {
		return false
	}
	scaleA, scaleB := 1/a.magnitude, 1/b.magnitude
	var partialDistanceSquared float64
	for i := 0; i < len(a.values); i += cosineSampleStride {
		d := float64(a.values[i])*scaleA - float64(b.values[i])*scaleB
		partialDistanceSquared += d * d
	}
	maxCosine := 1 - partialDistanceSquared/2
	cosineRoundingMargin := float64(math.Nextafter32(1, 2) - 1)
	return maxCosine+cosineRoundingMargin >= float64(threshold)
}

func findDuplicateClusters(ctx context.Context, candidates []*storage.Engram, threshold float32) ([][]*storage.Engram, error) {
	vectors := make([]measuredVector, len(candidates))
	for i, candidate := range candidates {
		vectors[i] = measureVector(candidate.Embedding)
	}

	assigned := make([]bool, len(candidates))
	var clusters [][]*storage.Engram
	for i, anchor := range vectors {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if assigned[i] {
			continue
		}

		var members []*storage.Engram
		consecutiveFullComparisons := 0
		for j := i + 1; j < len(vectors); j++ {
			if assigned[j] {
				continue
			}
			if consecutiveFullComparisons < cosineSampleStride && !anchor.canReach(vectors[j], threshold) {
				consecutiveFullComparisons = 0
				continue
			}
			consecutiveFullComparisons++
			if anchor.cosine(vectors[j]) >= threshold {
				if members == nil {
					members = []*storage.Engram{candidates[i], candidates[j]}
				} else {
					members = append(members, candidates[j])
				}
				assigned[j] = true
			}
		}
		if len(members) > 0 {
			clusters = append(clusters, members)
		}
	}
	return clusters, nil
}
