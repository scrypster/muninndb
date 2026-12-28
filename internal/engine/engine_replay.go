package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
)

// maxReplayFails is the number of consecutive enrichment failures after which
// an engram is silently skipped by ReplayEnrichment for the remainder of the
// server session. Prevents a broken engram from blocking every replay call.
const maxReplayFails = 3

// ErrEnrichmentConflict is returned when an explicit enrichment apply request
// targets an engram that changed after the caller fetched it.
var ErrEnrichmentConflict = errors.New("enrichment conflict")

// ReplayEnrichmentResult holds the outcome of a replay enrichment run.
type ReplayEnrichmentResult struct {
	Processed int
	Skipped   int
	Failed    int
	Remaining int
	StagesRun []string
	DryRun    bool
}

// EnrichmentCandidate is one active engram that still needs enrichment.
type EnrichmentCandidate struct {
	ID            storage.ULID
	Concept       string
	Content       string
	Summary       string
	MemoryType    string
	TypeLabel     string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	MissingStages []string
	DigestFlags   uint16
}

// EnrichmentApplyEntity is one externally generated entity result.
type EnrichmentApplyEntity = plugin.ExtractedEntity

// EnrichmentApplyRelationship is one externally generated relationship result.
type EnrichmentApplyRelationship = plugin.ExtractedRelation

// EnrichmentApplyRequest contains explicit agent-generated enrichment output.
type EnrichmentApplyRequest struct {
	ID                string
	ExpectedUpdatedAt time.Time
	Summary           string
	MemoryType        string
	TypeLabel         string
	Entities          []EnrichmentApplyEntity
	Relationships     []EnrichmentApplyRelationship
	StagesCompleted   []string
	Source            string
}

// EnrichmentApplyResult is returned after explicit enrichment persistence.
type EnrichmentApplyResult struct {
	ID            storage.ULID
	AppliedStages []string
	UpdatedAt     time.Time
	DigestFlags   uint16
}

// defaultReplayStages are used when no stages param is provided.
var defaultReplayStages = []string{"entities", "relationships", "classification", "summary"}

// ReplayEnrichment re-runs the enrichment pipeline for active engrams in a
// vault that are missing one or more requested digest stage flags.
//
// Parameters:
//   - vault:  vault name
//   - stages: subset of ["entities","relationships","classification","summary"]
//   - limit:  max engrams to process in this call (1-200)
//   - dryRun: if true, scan only — count what would be processed, no writes
//
// The method requires an EnrichPlugin to be registered via SetEnrichPlugin.
// If no plugin is configured and dryRun is false, an error is returned.
func (e *Engine) ReplayEnrichment(ctx context.Context, vault string, stages []string, limit int, dryRun bool) (*ReplayEnrichmentResult, error) {
	if err := e.refuseWrite(ctx); err != nil {
		return nil, err
	}
	if reporter, ok := e.enrichPlugin.(interface{ EnabledStages() []string }); ok {
		enabled := reporter.EnabledStages()
		if len(enabled) == 0 {
			return nil, fmt.Errorf("replay enrichment: all stages are disabled by the server configuration")
		}
		if len(stages) == 0 {
			stages = enabled
		} else {
			for _, stage := range stages {
				if plugin.EnrichmentStage(stage) != 0 && !slices.Contains(enabled, stage) {
					return nil, fmt.Errorf("replay enrichment: stage %q is disabled by the server configuration", stage)
				}
			}
		}
	}
	stageMask, validStages, err := normalizeEnrichmentStages(stages)
	if err != nil {
		return nil, err
	}

	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	ws := e.store.ResolveVaultPrefix(vault)

	// Collect active engram IDs.
	ids, err := e.store.ListByState(ctx, ws, storage.StateActive, limit)
	if err != nil {
		return nil, fmt.Errorf("replay enrichment: list active engrams: %w", err)
	}

	out := &ReplayEnrichmentResult{StagesRun: validStages, DryRun: dryRun}
	if len(ids) == 0 {
		return out, nil
	}
	engrams, err := e.store.GetEngrams(ctx, ws, ids)
	if err != nil {
		return nil, fmt.Errorf("replay enrichment: get engrams: %w", err)
	}

	if !dryRun && e.enrichPlugin == nil {
		return nil, fmt.Errorf("enrichment pipeline not configured: no enrich plugin available")
	}

	store := plugin.NewEnrichmentStore(e.store, "replay:enrich")
	for i, eng := range engrams {
		if eng == nil {
			out.Skipped++
			continue
		}
		if ctx.Err() != nil {
			out.Remaining = countNonNilEngrams(engrams[i:])
			break
		}

		pending, err := plugin.PendingEnrichmentStages(ctx, store, eng)
		if err != nil {
			return nil, fmt.Errorf("replay enrichment: %w", err)
		}
		pending &= stageMask
		if pending == 0 {
			out.Skipped++
			continue
		}
		if dryRun {
			out.Processed++
			continue
		}

		// Skip engrams that have failed too many times this session.
		e.replayFailMu.Lock()
		failCount := e.replayFailCounts[eng.ID]
		e.replayFailMu.Unlock()
		if failCount >= maxReplayFails {
			slog.Debug("replay enrichment: skipping persistently failing engram",
				"id", eng.ID.String(), "fails", failCount)
			out.Skipped++
			continue
		}

		// Run enrichment for this engram, optionally with a per-engram timeout.
		enrichCtx := ctx
		var enrichCancel context.CancelFunc
		if e.replayEnrichTimeout > 0 {
			enrichCtx, enrichCancel = context.WithTimeout(ctx, e.replayEnrichTimeout)
		}
		result, enrichErr := e.enrichPlugin.Enrich(enrichCtx, eng, pending)
		if enrichCancel != nil {
			enrichCancel()
		}
		if result != nil || enrichErr == nil {
			ref := plugin.EngramRef{WS: ws, ID: eng.ID}
			if err := plugin.PersistEnrichmentResult(ctx, store, ref, pending, result); err != nil {
				slog.Warn("replay enrichment: persist failed", "id", eng.ID.String(), "err", errors.Join(err, enrichErr))
				out.Failed++
				continue
			}
		}
		if enrichErr != nil {
			if errors.Is(enrichErr, plugin.ErrNothingToEnrich) {
				slog.Debug("replay enrichment: nothing to enrich, skipping", "id", eng.ID.String())
				out.Skipped++
				continue
			}
			// Track consecutive failures; skip if threshold reached next time.
			e.replayFailMu.Lock()
			e.replayFailCounts[eng.ID]++
			newCount := e.replayFailCounts[eng.ID]
			e.replayFailMu.Unlock()
			slog.Warn("replay enrichment: enrich failed, skipping",
				"id", eng.ID.String(), "err", enrichErr, "fail_count", newCount)
			out.Failed++
			continue
		}
		e.ResetReplayFailCount(eng.ID)
		out.Processed++
	}
	return out, nil
}

// GetEnrichmentCandidates returns active engrams missing at least one requested
// stage without invoking any enrichment plugin.
//
// afterID is an exclusive cursor — pass a zero ULID to start from the beginning.
// The returned nextCursor is the last ULID examined; pass it as afterID on the
// next call to continue. A zero nextCursor means all engrams have been scanned.
//
// Adaptive batch sizing: starts at limit*4, doubles (up to 2000) if a batch
// yields 0 candidates — this converges quickly for highly-enriched vaults.
func (e *Engine) GetEnrichmentCandidates(ctx context.Context, vault string, stages []string, afterID storage.ULID, limit int) ([]EnrichmentCandidate, []string, storage.ULID, error) {
	stageMask, validStages, err := normalizeEnrichmentStages(stages)
	if err != nil {
		return nil, nil, storage.ULID{}, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	ws := e.store.ResolveVaultPrefix(vault)
	cursor := afterID
	candidates := make([]EnrichmentCandidate, 0, limit)
	batchSize := limit * 4
	if batchSize < 50 {
		batchSize = 50
	}

	for len(candidates) < limit {
		ids, err := e.store.ListByStateFrom(ctx, ws, storage.StateActive, cursor, batchSize)
		if err != nil {
			return nil, nil, storage.ULID{}, fmt.Errorf("get enrichment candidates: list active engrams: %w", err)
		}
		if len(ids) == 0 {
			// Exhausted — signal with zero cursor.
			return candidates, validStages, storage.ULID{}, nil
		}

		engramSlice, err := e.store.GetEngrams(ctx, ws, ids)
		if err != nil {
			return nil, nil, storage.ULID{}, fmt.Errorf("get enrichment candidates: get engrams: %w", err)
		}
		// Build map for O(1) lookup by ID.
		engramMap := make(map[storage.ULID]*storage.Engram, len(engramSlice))
		for _, eng := range engramSlice {
			if eng != nil {
				engramMap[eng.ID] = eng
			}
		}

		lastCheckedID := cursor
		candidatesThisBatch := 0
		hitLimit := false
		for _, id := range ids {
			if len(candidates) >= limit {
				hitLimit = true
				break
			}
			eng := engramMap[id]
			if eng == nil {
				lastCheckedID = id
				continue
			}
			flags, _ := e.store.GetDigestFlags(ctx, plugin.ULID(eng.ID))
			missing := stageMask &^ plugin.EnrichmentStages(flags)
			if missing == 0 {
				lastCheckedID = id
				continue
			}
			candidates = append(candidates, EnrichmentCandidate{
				ID:            eng.ID,
				Concept:       eng.Concept,
				Content:       eng.Content,
				Summary:       eng.Summary,
				MemoryType:    eng.MemoryType.String(),
				TypeLabel:     eng.TypeLabel,
				CreatedAt:     eng.CreatedAt,
				UpdatedAt:     eng.UpdatedAt,
				MissingStages: stageNames(validStages, missing),
				DigestFlags:   flags,
			})
			candidatesThisBatch++
			lastCheckedID = id
		}
		// cursor advances to the last ID examined in this batch.
		// When we break early (limit reached), lastCheckedID points to the
		// limit-th candidate — the next call starts strictly after it.
		cursor = lastCheckedID

		// If we hit the limit early, there may be more engrams — return a non-zero cursor.
		if hitLimit {
			break
		}

		// Adaptive sizing: double batch if no candidates found this round.
		if candidatesThisBatch == 0 {
			batchSize *= 2
			if batchSize > 2000 {
				batchSize = 2000
			}
		}
	}

	return candidates, validStages, cursor, nil
}

// ApplyEnrichment persists explicit agent-generated enrichment output.
func (e *Engine) ApplyEnrichment(ctx context.Context, vault string, req *EnrichmentApplyRequest) (*EnrichmentApplyResult, error) {
	if err := e.refuseWrite(ctx); err != nil {
		return nil, err
	}
	if req == nil {
		return nil, fmt.Errorf("apply enrichment: request is required")
	}
	if req.ID == "" {
		return nil, fmt.Errorf("apply enrichment: id is required")
	}
	if req.ExpectedUpdatedAt.IsZero() {
		return nil, fmt.Errorf("apply enrichment: expected_updated_at is required")
	}

	id, err := storage.ParseULID(req.ID)
	if err != nil {
		return nil, fmt.Errorf("apply enrichment: parse id: %w", err)
	}
	ws := e.store.ResolveVaultPrefix(vault)
	eng, err := e.store.GetEngram(ctx, ws, id)
	if err != nil {
		return nil, fmt.Errorf("apply enrichment: get engram: %w", err)
	}
	if !eng.UpdatedAt.UTC().Equal(req.ExpectedUpdatedAt.UTC()) {
		return nil, fmt.Errorf("%w: engram updated at %s, expected %s",
			ErrEnrichmentConflict,
			eng.UpdatedAt.UTC().Format(time.RFC3339Nano),
			req.ExpectedUpdatedAt.UTC().Format(time.RFC3339Nano))
	}

	var completed plugin.EnrichmentStages
	if len(req.StagesCompleted) > 0 {
		completed, _, err = normalizeEnrichmentStages(req.StagesCompleted)
		if err != nil {
			return nil, fmt.Errorf("apply enrichment: %w", err)
		}
	}
	for _, entity := range req.Entities {
		if entity.Name == "" || entity.Type == "" {
			return nil, fmt.Errorf("apply enrichment: entity name and type are required")
		}
	}
	for _, rel := range req.Relationships {
		if rel.FromEntity == "" || rel.ToEntity == "" || rel.RelType == "" {
			return nil, fmt.Errorf("apply enrichment: relationship from_entity, to_entity, and rel_type are required")
		}
	}
	result := &plugin.EnrichmentResult{Summary: req.Summary, MemoryType: req.MemoryType, TypeLabel: req.TypeLabel}
	if len(req.Entities) != 0 {
		result.Entities = req.Entities
	}
	if len(req.Relationships) != 0 {
		result.Relationships = req.Relationships
	}
	produced := result.CompletedStages()
	applied := completed | produced
	if applied == 0 {
		return nil, fmt.Errorf("apply enrichment: at least one enrichment field or completed stage is required")
	}

	ref := plugin.EngramRef{WS: ws, ID: id}
	if err := plugin.PersistManualEnrichment(ctx, e.store, ref, req.Source, result); err != nil {
		return nil, fmt.Errorf("apply enrichment: %w", err)
	}
	if empty := completed &^ produced; empty != 0 {
		if err := e.store.SetDigestFlag(ctx, id, uint16(empty)); err != nil {
			return nil, fmt.Errorf("apply enrichment: mark empty stages complete: %w", err)
		}
	}

	updated, err := e.GetEngram(ctx, vault, id)
	if err != nil {
		return nil, fmt.Errorf("apply enrichment: reload engram: %w", err)
	}
	flags, err := e.store.GetDigestFlags(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("apply enrichment: reload digest flags: %w", err)
	}

	return &EnrichmentApplyResult{
		ID:            id,
		AppliedStages: stageNames(defaultReplayStages, applied),
		UpdatedAt:     updated.UpdatedAt,
		DigestFlags:   flags,
	}, nil
}

// countNonNilEngrams returns the number of non-nil entries in a slice of engram pointers.
func countNonNilEngrams(engrams []*storage.Engram) int {
	n := 0
	for _, eng := range engrams {
		if eng != nil {
			n++
		}
	}
	return n
}

func normalizeEnrichmentStages(stages []string) (plugin.EnrichmentStages, []string, error) {
	if len(stages) == 0 {
		stages = defaultReplayStages
	}
	var mask plugin.EnrichmentStages
	valid := make([]string, 0, len(stages))
	for _, stage := range stages {
		flag := plugin.EnrichmentStage(stage)
		if flag == 0 {
			return 0, nil, fmt.Errorf("unknown enrichment stage %q: valid stages are entities, relationships, classification, summary", stage)
		}
		if mask&flag == 0 {
			mask |= flag
			valid = append(valid, stage)
		}
	}
	return mask, valid, nil
}

func stageNames(stages []string, mask plugin.EnrichmentStages) []string {
	names := make([]string, 0, len(stages))
	for _, stage := range stages {
		if mask&plugin.EnrichmentStage(stage) != 0 {
			names = append(names, stage)
		}
	}
	return names
}

// SetEnrichPlugin registers an EnrichPlugin for use by ReplayEnrichment.
// Must be called before ReplayEnrichment is used (not concurrency-safe after start).
func (e *Engine) SetEnrichPlugin(p plugin.EnrichPlugin) {
	e.enrichPlugin = p
}

// SetReplayEnrichTimeout sets a per-engram timeout applied to each Enrich() call
// inside ReplayEnrichment. A value of 0 (default) disables the extra timeout and
// lets the MCP request context govern the full run.
// Useful when the LLM backend (e.g. Ollama) can hang on cold-start.
func (e *Engine) SetReplayEnrichTimeout(d time.Duration) {
	e.replayEnrichTimeout = d
}

// ResetReplayFailCount clears the in-session failure counter for the given engram,
// allowing ReplayEnrichment to attempt it again after a manual reset.
func (e *Engine) ResetReplayFailCount(id storage.ULID) {
	e.replayFailMu.Lock()
	delete(e.replayFailCounts, id)
	e.replayFailMu.Unlock()
}
