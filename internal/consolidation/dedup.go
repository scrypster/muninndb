package consolidation

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func (w *Worker) runPhase2Dedup(ctx context.Context, store *storage.PebbleStore, wsPrefix [8]byte, report *ConsolidationReport, vault string) error {
	_, candidates, err := scanDedupVault(ctx, store, wsPrefix, vault)
	if err != nil {
		return err
	}
	return w.deduplicate(ctx, store, wsPrefix, report, vault, candidates)
}

func (w *Worker) deduplicate(ctx context.Context, store *storage.PebbleStore, wsPrefix [8]byte, report *ConsolidationReport, vault string, candidates []*storage.Engram) error {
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

		// Pattern-separation guard, applied BEFORE any absorption: a high embedding
		// similarity is not proof of duplication. A member that differs from the
		// survivor on a load-bearing token (a number, a date, a negation) is a
		// DISTINCT fact — an update or a contradiction — and must be neither
		// archived NOR have its tags/frequency folded into the survivor (which would
		// cross-label a fact the guard just declared distinct). Partition first so
		// only true duplicates are absorbed; recall's supersedes-aware ranking /
		// contradiction surfacing handle the separated pair.
		absorbable := make([]*storage.Engram, 0, len(members))
		for _, member := range members {
			if member.ID == representative.ID {
				continue
			}
			if divergesOnLoadBearingToken(representative, member) {
				report.DedupSeparated++
				slog.Debug("consolidation phase 2: separation guard refused merge",
					"survivor", representative.ID, "kept", member.ID)
				continue
			}
			absorbable = append(absorbable, member)
		}

		// #728: MaxDedup is a HARD per-run cap, not a per-cluster one — trim
		// this cluster's absorbable set to whatever budget remains BEFORE
		// tags/frequency are folded from it, so a single cluster larger than
		// the remaining budget cannot make report.MergedEngrams overshoot
		// w.MaxDedup. The top-of-loop check above only stops the NEXT
		// cluster from starting; without this trim, a cluster already in
		// progress always finished in full regardless of the cap (the
		// mechanism a large duplicate cluster — e.g. many-times-repeated
		// auto-ingest captures — could exceed the configured rate limit by
		// its own size). The untrimmed members are left live, exactly as if
		// their cluster had not been visited yet: the next run re-scans,
		// reclusters them (the already-archived siblings are gone from
		// allEngrams by then), and finishes the merge — nothing is lost,
		// only deferred across runs. Pinned by TestDedup_RespectsMaxDedupCap
		// (exact-equality hard-cap assertion) and
		// TestDedup_MaxDedupCapDefersRestOfClusterToNextRun.
		if remaining := w.MaxDedup - report.MergedEngrams; remaining < len(absorbable) {
			if remaining < 0 {
				remaining = 0
			}
			absorbable = absorbable[:remaining]
		}
		if len(absorbable) == 0 {
			continue
		}

		// Merge tags from the survivor + only the ABSORBABLE (true-duplicate)
		// members — never from a separation-skipped member.
		tagSet := make(map[string]bool)
		for _, tag := range representative.Tags {
			tagSet[tag] = true
		}
		for _, member := range absorbable {
			for _, tag := range member.Tags {
				tagSet[tag] = true
			}
		}
		mergedTags := make([]string, 0, len(tagSet))
		for tag := range tagSet {
			mergedTags = append(mergedTags, tag)
		}

		// Archive the absorbable duplicates and count them so the representative can
		// absorb their frequency signal. Without this bump, semantic-duplicate
		// write-only engrams (e.g. daily auto-ingest captures from agent harnesses)
		// would never reach the recall path that auto-increments AccessCount in
		// storage/cache/domain.go — losing the "this content recurred N times"
		// signal that downstream skills currently emulate via per-vault feedback
		// cron jobs.
		archivedCount := uint32(0)
		for _, member := range absorbable {
			if !w.DryRun {
				// Archive the member (soft delete)
				if err := w.Engine.UpdateLifecycleState(ctx, vault, member.ID.String(), "archived"); err != nil {
					slog.Warn("consolidation phase 2: failed to archive engram", "id", member.ID, "error", err)
					continue
				}
			}

			archivedCount++
			report.MergedEngrams++
		}

		tagsChanged := len(mergedTags) != len(representative.Tags)
		if !w.DryRun && archivedCount > 0 {
			if err := store.AddAccessCount(ctx, wsPrefix, representative.ID, archivedCount); err != nil {
				slog.Warn("consolidation phase 2: failed to update representative metadata", "id", representative.ID, "error", err)
				report.Errors = append(report.Errors, fmt.Sprintf("dedup: AddAccessCount %s: %v", representative.ID, err))
			}
		}
		if !w.DryRun && tagsChanged {
			// Persist merged tags — the access-count patch touches only
			// fixed-size metadata fields, not the variable-length tag list.
			if err := store.UpdateTags(ctx, wsPrefix, representative.ID, mergedTags); err != nil {
				slog.Warn("consolidation phase 2: failed to update representative tags", "id", representative.ID, "error", err)
				report.Errors = append(report.Errors, fmt.Sprintf("dedup: UpdateTags %s: %v", representative.ID, err))
			}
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

// scanAllEngramIDs scans all engram IDs in a vault using pagination
func scanAllEngramIDs(ctx context.Context, store *storage.PebbleStore, wsPrefix [8]byte) ([]storage.ULID, error) {
	var allIDs []storage.ULID
	var offset int
	const pageSize = 500

	// Use EngramsByCreatedSince with epoch start time to get all engrams
	for {
		engrams, err := store.EngramsByCreatedSince(ctx, wsPrefix, time.Unix(0, 0), offset, pageSize)
		if err != nil {
			return nil, err
		}

		if len(engrams) == 0 {
			break // no more engrams
		}

		for _, eng := range engrams {
			if eng != nil {
				allIDs = append(allIDs, eng.ID)
			}
		}

		if len(engrams) < pageSize {
			break // last page
		}

		offset += pageSize
	}

	return allIDs, nil
}
