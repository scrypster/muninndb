package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/engine/circuit"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
)

// maxReplayFails is the number of consecutive enrichment failures after which
// an engram is silently skipped by ReplayEnrichment for the remainder of the
// server session. Prevents a broken engram from blocking every replay call.
const maxReplayFails = 3

// ErrEnrichmentConflict is returned when an explicit enrichment apply request
// targets an engram that changed after the caller fetched it.
var ErrEnrichmentConflict error = typedSentinelError{msg: "enrichment conflict", conflict: true}

// ReplayEnrichmentResult holds the outcome of a replay enrichment run.
type ReplayEnrichmentResult struct {
	Processed int
	Skipped   int
	Failed    int
	Remaining int
	StagesRun []string
	DryRun    bool
}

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
	InputRev      uint64
	StageRevs     map[string]uint64
}

type EnrichmentApplyEntity = plugin.ExtractedEntity

type EnrichmentApplyRelationship = plugin.ExtractedRelation

type EnrichmentApplyRequest struct {
	ID                string
	ExpectedUpdatedAt time.Time
	ExpectedInputRev  *uint64
	ExpectedStageRev  *uint64
	Summary           string
	MemoryType        string
	TypeLabel         string
	Entities          []EnrichmentApplyEntity
	Relationships     []EnrichmentApplyRelationship
	StagesCompleted   []string
	Source            string
}

type replayFailKey struct {
	ref       plugin.EngramRef
	stage     plugin.EnrichmentStages
	inputHash [32]byte
}

var allReplayStageBits = []plugin.EnrichmentStages{
	plugin.DigestEntities,
	plugin.DigestRelationships,
	plugin.DigestClassified,
	plugin.DigestSummarized,
}

type EnrichmentApplyResult struct {
	ID                   storage.ULID
	AppliedStages        []string
	AppliedRelationships int
	SkippedRelationships int
	UpdatedAt            time.Time
	DigestFlags          uint16
	InputRev             uint64
	StageRevs            map[string]uint64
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

	ids, err := e.store.ListByState(context.WithoutCancel(ctx), ws, storage.StateActive, limit)
	if err != nil {
		return nil, fmt.Errorf("replay enrichment: list active engrams: %w", err)
	}

	out := &ReplayEnrichmentResult{StagesRun: validStages, DryRun: dryRun}
	if ctx.Err() != nil {
		out.Remaining = len(ids)
		return out, nil
	}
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
	var mgr *provider.Manager
	if sp, ok := e.enrichPlugin.(plugin.SupervisedPlugin); ok {
		mgr = sp.ProviderManager()
	}
	pending400Keys := make(map[string]replayFailKey)
	var flushEpoch provider.AdmissionEpoch
	hasFlushEpoch := false
	stoppedEarly := false
	now := time.Now()
	for i, eng := range engrams {
		if eng == nil {
			out.Skipped++
			continue
		}
		if ctx.Err() != nil {
			out.Remaining = countNonNilEngrams(engrams[i:])
			break
		}
		if !eng.ValidUntil.IsZero() && !eng.ValidUntil.After(now) {
			out.Skipped++
			continue
		}

		preFlags, preRevs, flagsErr := e.store.GetDigestState(ctx, ws, eng.ID)
		if flagsErr != nil && !errors.Is(flagsErr, pebble.ErrNotFound) {
			return nil, fmt.Errorf("replay enrichment: read enrichment flags: %w", flagsErr)
		}
		pending := (plugin.AllEnrichmentStages.MissingFrom(eng) &^ plugin.EnrichmentStages(preFlags)) & stageMask
		if pending == 0 {
			out.Skipped++
			continue
		}

		ref := plugin.EngramRef{WS: ws, ID: eng.ID}
		inputHash := storage.EnrichmentInputHash(eng)
		e.replayFailMu.Lock()
		for _, bit := range allReplayStageBits {
			if pending&bit != 0 && e.replayFailCounts[replayFailKey{ref: ref, stage: bit, inputHash: inputHash}] >= maxReplayFails {
				pending &^= bit
			}
		}
		e.replayFailMu.Unlock()
		if pending == 0 {
			slog.Debug("replay enrichment: skipping persistently failing engram stages", "id", eng.ID.String())
			out.Skipped++
			continue
		}

		if pending&plugin.DigestEntities == 0 && pending&plugin.DigestRelationships != 0 {
			if preFlags&uint16(plugin.DigestEntities) == 0 {
				pending &^= plugin.DigestRelationships
			}
		}
		if pending == 0 {
			out.Skipped++
			continue
		}

		if dryRun {
			out.Processed++
			continue
		}

		enrichCtx, relReady, err := plugin.EnrichContextWithCommittedEntities(ctx, store, ref, pending)
		if err != nil {
			return nil, fmt.Errorf("replay enrichment: %w", err)
		}
		if !relReady {
			pending &^= plugin.DigestRelationships
			if pending == 0 {
				out.Skipped++
				continue
			}
		}
		var enrichCancel context.CancelFunc
		if e.replayEnrichTimeout > 0 {
			enrichCtx, enrichCancel = context.WithTimeout(enrichCtx, e.replayEnrichTimeout)
		}
		var epoch provider.AdmissionEpoch
		if mgr != nil {
			epoch = mgr.AdmissionEpoch()
		}
		result, enrichErr := e.enrichPlugin.Enrich(enrichCtx, eng, pending)
		if enrichCancel != nil {
			enrichCancel()
		}
		appliedAny := false
		if result != nil || enrichErr == nil {
			applied, pErr := e.commitReplayEnrichment(ctx, vault, eng.ID, pending, inputHash, preRevs, result)
			if pErr != nil {
				slog.Warn("replay enrichment: persist failed", "id", eng.ID.String(), "err", errors.Join(pErr, enrichErr))
				out.Failed++
				continue
			}
			appliedAny = applied
		}
		var completedStages plugin.EnrichmentStages
		if result != nil {
			completedStages = result.CompletedStages()
			if completedStages != 0 {
				e.clearReplayStageFailures(ref, completedStages, inputHash)
			}
		}
		if enrichErr != nil {
			if errors.Is(enrichErr, plugin.ErrNothingToEnrich) {
				slog.Debug("replay enrichment: nothing to enrich, skipping", "id", eng.ID.String())
				out.Skipped++
				continue
			}
			if topErr, cls, ok := provider.SelectHighestPriorityProviderError(enrichErr); ok &&
				(provider.IsStateError(topErr) || cls.Class == provider.ErrorClassOperatorAction) {
				clear(pending400Keys)
				hasFlushEpoch = false
				slog.Warn("replay enrichment: stopping early due to unavailable provider",
					"id", eng.ID.String(), "err", enrichErr)
				out.Remaining = countNonNilEngrams(engrams[i:])
				stoppedEarly = true
				break
			}
			split := plugin.SplitEnrichmentErrors(enrichErr, pending)
			if split.SystemicErr != nil || isProviderOutageError(enrichErr) {
				clear(pending400Keys)
				hasFlushEpoch = false
				slog.Warn("replay enrichment: provider error, leaving engram eligible",
					"id", eng.ID.String(), "err", enrichErr)
				out.Failed++
				continue
			}
			if split.PermStageMask != 0 {
				maxCount := e.incrementReplayStageFailures(ref, split.PermStageMask, inputHash)
				slog.Warn("replay enrichment: enrich failed, skipping",
					"id", eng.ID.String(), "err", enrichErr, "fail_count", maxCount)
			}
			if len(split.HTTP400) > 0 {
				if hasFlushEpoch && flushEpoch != epoch {
					clear(pending400Keys)
					hasFlushEpoch = false
				}
				for _, se := range split.HTTP400 {
					st := se.Stage
					if st == 0 {
						st = pending
					}
					pending400Keys[plugin.EnrichmentItemKey(ref, uint16(st))] = replayFailKey{
						ref:       ref,
						stage:     st,
						inputHash: inputHash,
					}
				}
				obs := plugin.ObserveEnrichmentHTTP400(ctx, mgr, epoch, ref, split.HTTP400, pending)
				if mgr == nil && obs.ConfirmedStages != 0 {
					e.incrementReplayStageFailures(ref, obs.ConfirmedStages, inputHash)
				} else if len(obs.ConfirmedItems) > 0 {
					e.incrementReplayConfirmedKeys(obs.ConfirmedItems, pending400Keys)
				}
				switch obs.Disposition {
				case provider.DispositionOperatorAction:
					clear(pending400Keys)
					hasFlushEpoch = false
					slog.Warn("replay enrichment: stopping early due to systemic HTTP 400",
						"id", eng.ID.String(), "err", obs.Err)
					out.Remaining = countNonNilEngrams(engrams[i:])
					stoppedEarly = true
				case provider.DispositionRateLimited, provider.DispositionTransient:
					clear(pending400Keys)
					hasFlushEpoch = false
					out.Failed++
				default:
					if obs.HasDeferred {
						flushEpoch = obs.DeferredEpoch
						hasFlushEpoch = true
					} else if len(pending400Keys) == 0 {
						hasFlushEpoch = false
					}
					out.Failed++
				}
				if stoppedEarly {
					break
				}
				continue
			}
			if split.PermStageMask == 0 {
				failedMask := failedStageMaskFromError(enrichErr)
				if failedMask == 0 {
					failedMask = pending &^ completedStages
				}
				if failedMask == 0 {
					failedMask = pending
				}
				maxCount := e.incrementReplayStageFailures(ref, failedMask, inputHash)
				slog.Warn("replay enrichment: enrich failed, skipping",
					"id", eng.ID.String(), "err", enrichErr, "fail_count", maxCount)
			}
			out.Failed++
			continue
		}
		e.clearReplayStageFailures(ref, pending, inputHash)
		if !appliedAny {
			out.Skipped++
			continue
		}
		out.Processed++
	}
	if !dryRun && !stoppedEarly && ctx.Err() == nil && mgr != nil && len(pending400Keys) > 0 && hasFlushEpoch {
		flush := mgr.FlushPending400(ctx, flushEpoch)
		if len(flush.ConfirmedItems) > 0 {
			e.incrementReplayConfirmedKeys(flush.ConfirmedItems, pending400Keys)
		}
	}
	return out, nil
}

func (e *Engine) commitReplayEnrichment(ctx context.Context, vault string, id storage.ULID, pending plugin.EnrichmentStages, inputHash [32]byte, preRevs storage.DigestStageRevs, result *plugin.EnrichmentResult) (bool, error) {
	if result == nil {
		return false, fmt.Errorf("enrich returned nil result")
	}
	candidateStages := pending & result.CompletedStages()
	if candidateStages == 0 {
		return false, nil
	}

	ws, release, err := e.vaults.BeginWrite(vault)
	if err != nil {
		return false, err
	}
	defer release()

	unlock := e.store.LockEngram(id)
	defer unlock()

	persistCtx := context.WithoutCancel(ctx)
	liveEng, err := e.store.GetEngramUncached(persistCtx, ws, id)
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) || errors.Is(err, storage.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("replay enrichment: get engram: %w", err)
	}
	if storage.EnrichmentInputHash(liveEng) != inputHash {
		return false, nil
	}

	liveFlags, liveRevs, flagsErr := e.store.GetDigestState(persistCtx, ws, id)
	if flagsErr != nil && !errors.Is(flagsErr, pebble.ErrNotFound) {
		return false, fmt.Errorf("replay enrichment: get digest state: %w", flagsErr)
	}

	var applicable plugin.EnrichmentStages
	for _, stage := range []struct {
		bit  plugin.EnrichmentStages
		pre  uint64
		live uint64
	}{
		{plugin.DigestEntities, preRevs.Entities, liveRevs.Entities},
		{plugin.DigestRelationships, preRevs.Relationships, liveRevs.Relationships},
		{plugin.DigestClassified, preRevs.Classification, liveRevs.Classification},
		{plugin.DigestSummarized, preRevs.Summary, liveRevs.Summary},
	} {
		if candidateStages&stage.bit == 0 {
			continue
		}
		if stage.live != stage.pre || liveFlags&uint16(stage.bit) != 0 {
			continue
		}
		applicable |= stage.bit
	}
	if applicable == 0 {
		return false, nil
	}

	ref := plugin.EngramRef{WS: ws, ID: id}
	opts := plugin.AtomicEnrichmentOptions{RequireLive: true, ExpectedInputHash: inputHash}
	outcome, err := plugin.PersistEnrichmentLocked(persistCtx, e.store, ref, "replay:enrich", false, applicable, result, opts)
	if errors.Is(err, plugin.ErrEnrichmentSupersededDeleted) {
		return false, nil
	}
	return outcome.AppliedStages != 0, err
}

func (e *Engine) incrementReplayConfirmedKeys(confirmedItems []string, pending map[string]replayFailKey) {
	for _, itemKey := range confirmedItems {
		fk, ok := pending[itemKey]
		if !ok {
			continue
		}
		delete(pending, itemKey)
		e.incrementReplayStageFailures(fk.ref, fk.stage, fk.inputHash)
	}
}

func isProviderOutageError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, circuit.ErrOpen) {
		return true
	}
	if _, cls, ok := provider.SelectHighestPriorityProviderError(err); ok {
		return cls.Class != provider.ErrorClassPermanentContent && cls.Class != provider.ErrorClassNone
	}
	return false
}

func failedStageMaskFromError(err error) plugin.EnrichmentStages {
	if err == nil {
		return 0
	}
	var mask plugin.EnrichmentStages
	var walk func(error)
	walk = func(cur error) {
		if cur == nil {
			return
		}
		if multi, ok := cur.(interface{ Unwrap() []error }); ok {
			for _, sub := range multi.Unwrap() {
				walk(sub)
			}
			return
		}
		var stageErr *plugin.StageError
		if errors.As(cur, &stageErr) && stageErr.Stage != 0 {
			mask |= stageErr.Stage
		}
	}
	walk(err)
	return mask
}

func (e *Engine) incrementReplayStageFailures(ref plugin.EngramRef, mask plugin.EnrichmentStages, inputHash [32]byte) int {
	e.replayFailMu.Lock()
	defer e.replayFailMu.Unlock()
	maxCount := 0
	for _, bit := range allReplayStageBits {
		if mask&bit == 0 {
			continue
		}
		k := replayFailKey{ref: ref, stage: bit, inputHash: inputHash}
		e.replayFailCounts[k]++
		if e.replayFailCounts[k] > maxCount {
			maxCount = e.replayFailCounts[k]
		}
	}
	return maxCount
}

func (e *Engine) clearReplayStageFailures(ref plugin.EngramRef, mask plugin.EnrichmentStages, inputHash [32]byte) {
	e.replayFailMu.Lock()
	defer e.replayFailMu.Unlock()
	for _, bit := range allReplayStageBits {
		if mask&bit == 0 {
			continue
		}
		delete(e.replayFailCounts, replayFailKey{ref: ref, stage: bit, inputHash: inputHash})
	}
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
		now := time.Now()
		for _, id := range ids {
			if len(candidates) >= limit {
				hitLimit = true
				break
			}
			eng := engramMap[id]
			if eng == nil || (!eng.ValidUntil.IsZero() && !eng.ValidUntil.After(now)) {
				lastCheckedID = id
				continue
			}
			flags, revs, _ := e.store.GetDigestState(ctx, ws, eng.ID)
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
				InputRev:      enrichmentInputRev(eng),
				StageRevs:     enrichmentStageRevs(revs),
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
	hasRevCAS := req.ExpectedInputRev != nil || req.ExpectedStageRev != nil
	if req.ExpectedUpdatedAt.IsZero() && !hasRevCAS {
		return nil, fmt.Errorf("apply enrichment: expected_updated_at or (expected_input_rev, expected_stage_rev) is required")
	}
	if hasRevCAS && (req.ExpectedInputRev == nil || req.ExpectedStageRev == nil) {
		return nil, fmt.Errorf("apply enrichment: expected_input_rev and expected_stage_rev must be provided together")
	}

	id, err := storage.ParseULID(req.ID)
	if err != nil {
		return nil, fmt.Errorf("apply enrichment: parse id: %w", err)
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

	ws, release, err := e.vaults.BeginWrite(vault)
	if err != nil {
		return nil, err
	}
	defer release()

	unlock := e.store.LockEngram(id)
	defer unlock()

	eng, err := e.store.GetEngramUncached(ctx, ws, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, plugin.ErrEnrichmentSupersededDeleted
	}
	if err != nil {
		return nil, fmt.Errorf("apply enrichment: get engram: %w", err)
	}
	if !storage.EnrichmentTargetLive(eng, time.Now()) {
		return nil, plugin.ErrEnrichmentSupersededDeleted
	}
	_, currentRevs, flagsErr := e.store.GetDigestState(ctx, ws, id)
	if flagsErr != nil && !errors.Is(flagsErr, pebble.ErrNotFound) {
		return nil, fmt.Errorf("apply enrichment: get digest flags: %w", flagsErr)
	}

	if !req.ExpectedUpdatedAt.IsZero() && !eng.UpdatedAt.UTC().Equal(req.ExpectedUpdatedAt.UTC()) {
		return nil, fmt.Errorf("%w: engram updated at %s, expected %s",
			ErrEnrichmentConflict,
			eng.UpdatedAt.UTC().Format(time.RFC3339Nano),
			req.ExpectedUpdatedAt.UTC().Format(time.RFC3339Nano))
	}
	if req.ExpectedInputRev != nil {
		curInputRev := enrichmentInputRev(eng)
		if curInputRev != *req.ExpectedInputRev {
			return nil, fmt.Errorf("%w: engram input_rev %d, expected %d",
				ErrEnrichmentConflict, curInputRev, *req.ExpectedInputRev)
		}
	}
	if req.ExpectedStageRev != nil {
		for _, name := range stageNames(defaultReplayStages, applied) {
			curStageRev := stageRevFor(currentRevs, plugin.EnrichmentStage(name))
			if curStageRev != *req.ExpectedStageRev {
				return nil, fmt.Errorf("%w: stage %s rev %d, expected %d",
					ErrEnrichmentConflict, name, curStageRev, *req.ExpectedStageRev)
			}
		}
	}

	ref := plugin.EngramRef{WS: ws, ID: id}
	opts := plugin.AtomicEnrichmentOptions{
		RequireLive:       true,
		ExpectedUpdatedAt: req.ExpectedUpdatedAt,
		ExtraDigestFlags:  uint16(completed &^ produced),
	}
	outcome, err := plugin.PersistEnrichmentLocked(ctx, e.store, ref, req.Source, true, produced, result, opts)
	if err != nil {
		return nil, fmt.Errorf("apply enrichment: %w", err)
	}

	return &EnrichmentApplyResult{
		ID:                   id,
		AppliedStages:        stageNames(defaultReplayStages, plugin.EnrichmentStages(outcome.AppliedStages)),
		AppliedRelationships: outcome.AppliedRelationships,
		SkippedRelationships: outcome.SkippedRelationships,
		UpdatedAt:            outcome.UpdatedAt,
		DigestFlags:          outcome.DigestFlags,
		InputRev:             enrichmentInputRev(eng),
		StageRevs:            enrichmentStageRevs(outcome.StageRevs),
	}, nil
}

func (e *Engine) RetryEnrichment(ctx context.Context, vault string, id storage.ULID, store plugin.EnrichmentStore, enricher plugin.EnrichPlugin) error {
	if err := e.refuseWrite(ctx); err != nil {
		return err
	}
	if enricher == nil {
		enricher = e.enrichPlugin
	}
	if enricher == nil {
		return errors.New("no enrich plugin configured")
	}
	if store == nil {
		store = plugin.NewEnrichmentStore(e.store, "plugin:enrich")
	}

	ws, releaseRead, err := e.vaults.Begin(vault)
	if err != nil {
		return err
	}
	ref := plugin.EngramRef{WS: ws, ID: id}
	eng, err := e.store.GetEngramUncached(ctx, ref.WS, ref.ID)
	if err != nil {
		releaseRead()
		return fmt.Errorf("get engram: %w", err)
	}
	releaseRead()
	return plugin.RetryEnrichmentWithCommit(ctx, store, enricher, ref, eng, func(stages plugin.EnrichmentStages, result *plugin.EnrichmentResult, opts plugin.AtomicEnrichmentOptions) error {
		currentWS, releaseWrite, err := e.vaults.BeginWrite(vault)
		if err != nil {
			return err
		}
		defer releaseWrite()
		if currentWS != ref.WS {
			return plugin.ErrEnrichmentSupersededDeleted
		}
		return plugin.PersistEnrichmentResultWithOptions(ctx, store, ref, stages, result, opts)
	})
}

func enrichmentInputRev(eng *storage.Engram) uint64 {
	if eng == nil {
		return 0
	}
	h := sha256.New()
	h.Write([]byte(eng.Concept))
	h.Write([]byte{0})
	h.Write([]byte(eng.Content))
	sum := h.Sum(nil)
	rev := binary.BigEndian.Uint64(sum[:8])
	if rev == 0 {
		rev = 1
	}
	return rev
}

func stageRevFor(revs storage.DigestStageRevs, stage plugin.EnrichmentStages) uint64 {
	switch stage {
	case plugin.DigestEntities:
		return revs.Entities
	case plugin.DigestRelationships:
		return revs.Relationships
	case plugin.DigestClassified:
		return revs.Classification
	case plugin.DigestSummarized:
		return revs.Summary
	default:
		return 0
	}
}

func enrichmentStageRevs(revs storage.DigestStageRevs) map[string]uint64 {
	return map[string]uint64{
		"entities":       revs.Entities,
		"relationships":  revs.Relationships,
		"classification": revs.Classification,
		"summary":        revs.Summary,
	}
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
	for k := range e.replayFailCounts {
		if k.ref.ID == id {
			delete(e.replayFailCounts, k)
		}
	}
	e.replayFailMu.Unlock()
}
