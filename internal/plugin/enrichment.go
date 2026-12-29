package plugin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/engine/circuit"
	"github.com/scrypster/muninndb/internal/provider"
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

func EnrichmentStageName(stage EnrichmentStages) string {
	switch stage {
	case DigestEntities:
		return "entities"
	case DigestRelationships:
		return "relationships"
	case DigestClassified:
		return "classification"
	case DigestSummarized:
		return "summary"
	default:
		return ""
	}
}

type StageError struct {
	Stage     EnrichmentStages
	MaxTokens int
	Err       error
}

func StageCanaryShape(stage EnrichmentStages, maxTokens int) string {
	name := EnrichmentStageName(stage)
	if name == "" {
		if maxTokens > 0 {
			return fmt.Sprintf("max_tokens=%d", maxTokens)
		}
		return ""
	}
	if maxTokens > 0 {
		return fmt.Sprintf("%s:max_tokens=%d", name, maxTokens)
	}
	return name
}

func ParseStageCanaryShape(shape string) (stageName string, maxTokens int) {
	shape = strings.TrimSpace(shape)
	if shape == "" {
		return "", 0
	}
	if stage, rest, ok := strings.Cut(shape, ":max_tokens="); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && n > 0 {
			return strings.TrimSpace(stage), n
		}
		return strings.TrimSpace(stage), 0
	}
	if rest, ok := strings.CutPrefix(shape, "max_tokens="); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && n > 0 {
			return "", n
		}
		return "", 0
	}
	return shape, 0
}

func EnrichmentItemKey(ref EngramRef, stageMask uint16) string {
	return fmt.Sprintf("%x/%s:%d", ref.WS, ref.ID.String(), stageMask)
}

type EnrichErrorSplit struct {
	SystemicErr   error
	HTTP400       []*StageError
	PermStageMask EnrichmentStages
}

func SplitEnrichmentErrors(err error, attemptedStages EnrichmentStages) EnrichErrorSplit {
	var split EnrichErrorSplit
	for _, leaf := range flattenErrors(err) {
		if errors.Is(leaf, ErrNothingToEnrich) {
			continue
		}
		var stageErr *StageError
		hasStage := errors.As(leaf, &stageErr)
		var pe *ProviderError
		hasPE := errors.As(leaf, &pe)

		if provider.IsStateError(leaf) || errors.Is(leaf, circuit.ErrOpen) || errors.Is(leaf, context.Canceled) || errors.Is(leaf, context.DeadlineExceeded) {
			if enrichSystemicPriority(leaf) > enrichSystemicPriority(split.SystemicErr) {
				split.SystemicErr = leaf
			}
			continue
		}
		if hasPE {
			if !pe.IsPermanentContent() {
				wrapped := fmt.Errorf("enrichment provider failure: %w", pe)
				if enrichSystemicPriority(wrapped) > enrichSystemicPriority(split.SystemicErr) {
					split.SystemicErr = wrapped
				}
				continue
			}
			if pe.StatusCode == http.StatusBadRequest {
				st := attemptedStages
				maxTokens := 0
				if hasStage {
					if stageErr.Stage != 0 {
						st = stageErr.Stage
					}
					maxTokens = stageErr.MaxTokens
				}
				split.HTTP400 = append(split.HTTP400, &StageError{Stage: st, MaxTokens: maxTokens, Err: pe})
				continue
			}
			if hasStage && stageErr.Stage != 0 {
				split.PermStageMask |= stageErr.Stage
			} else {
				split.PermStageMask |= attemptedStages
			}
			continue
		}
		if provider.IsProviderOrTransportError(leaf) {
			if enrichSystemicPriority(leaf) > enrichSystemicPriority(split.SystemicErr) {
				split.SystemicErr = leaf
			}
			continue
		}
		if hasStage && stageErr.Stage != 0 {
			split.PermStageMask |= stageErr.Stage
		} else {
			split.PermStageMask |= attemptedStages
		}
	}
	var obsErr *provider.ObservedError
	if split.SystemicErr != nil && errors.As(err, &obsErr) {
		split.SystemicErr = provider.MarkObserved(obsErr.Manager, obsErr.Outcome, split.SystemicErr)
	}
	return split
}

type HTTP400Observation struct {
	Disposition     provider.ItemDisposition
	ConfirmedItems  []string
	ConfirmedStages EnrichmentStages
	HasDeferred     bool
	DeferredEpoch   provider.AdmissionEpoch
	Err             error
}

func stateErrorFromOutcome(mgr *provider.Manager, outcome provider.ItemOutcome) *provider.StateError {
	snap := mgr.Status()
	se := &provider.StateError{
		Name:       mgr.Name(),
		StatusCode: outcome.Classification.StatusCode,
		Reason:     outcome.Classification.Reason,
		RetryAfter: outcome.Classification.RetryAfter,
	}
	switch outcome.Disposition {
	case provider.DispositionOperatorAction:
		se.State = provider.StatePausedOperatorAction
		if se.StatusCode == 0 {
			se.StatusCode = snap.StatusCode
		}
		if se.Reason == "" {
			se.Reason = snap.LastError
		}
	case provider.DispositionRateLimited:
		se.State = provider.StateThrottled
		if se.StatusCode == 0 {
			se.StatusCode = http.StatusTooManyRequests
		}
		if se.Reason == "" {
			se.Reason = snap.LastError
		}
	default:
		se.State = provider.StateDegradedTransient
		if se.StatusCode == 0 {
			se.StatusCode = snap.StatusCode
		}
		if se.Reason == "" {
			se.Reason = snap.LastError
		}
	}
	return se
}

func ObserveEnrichmentHTTP400(ctx context.Context, mgr *provider.Manager, epoch provider.AdmissionEpoch, ref EngramRef, http400 []*StageError, fallbackStages EnrichmentStages) HTTP400Observation {
	if len(http400) == 0 {
		return HTTP400Observation{Disposition: provider.DispositionOK}
	}
	if mgr == nil {
		var mask EnrichmentStages
		for _, se := range http400 {
			st := se.Stage
			if st == 0 {
				st = fallbackStages
			}
			mask |= st
		}
		return HTTP400Observation{
			Disposition:     provider.DispositionPermanentContent,
			ConfirmedStages: mask,
		}
	}
	var confirmedItems []string
	var confirmedStages EnrichmentStages
	hasDeferred := false
	for _, se := range http400 {
		st := se.Stage
		if st == 0 {
			st = fallbackStages
		}
		itemKey := EnrichmentItemKey(ref, uint16(st))
		shape := StageCanaryShape(st, se.MaxTokens)
		outcome := mgr.ObserveItemErrorForShape(ctx, epoch, itemKey, shape, se.Err)
		switch outcome.Disposition {
		case provider.DispositionOperatorAction, provider.DispositionRateLimited, provider.DispositionTransient:
			return HTTP400Observation{
				Disposition:     outcome.Disposition,
				ConfirmedItems:  confirmedItems,
				ConfirmedStages: confirmedStages,
				Err:             stateErrorFromOutcome(mgr, outcome),
			}
		case provider.DispositionPermanentContent:
			confirmedItems = append(confirmedItems, outcome.ConfirmedItems...)
			confirmedStages |= st
		case provider.DispositionDefer400:
			hasDeferred = true
		}
	}
	if len(confirmedItems) > 0 {
		obs := HTTP400Observation{
			Disposition:     provider.DispositionPermanentContent,
			ConfirmedItems:  confirmedItems,
			ConfirmedStages: confirmedStages,
			HasDeferred:     hasDeferred,
		}
		if hasDeferred {
			obs.DeferredEpoch = epoch
		}
		return obs
	}
	obs := HTTP400Observation{
		Disposition: provider.DispositionDefer400,
		HasDeferred: hasDeferred,
	}
	if hasDeferred {
		obs.DeferredEpoch = epoch
	}
	return obs
}

func (e *StageError) Error() string {
	if name := EnrichmentStageName(e.Stage); name != "" {
		return fmt.Sprintf("%s: %v", name, e.Err)
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "enrichment stage error"
}

func (e *StageError) Unwrap() error {
	return e.Err
}

type committedEntitiesCtxKey struct{}

func WithCommittedEntities(ctx context.Context, entities []string) context.Context {
	cp := append([]string(nil), entities...)
	return context.WithValue(ctx, committedEntitiesCtxKey{}, cp)
}

func CommittedEntitiesFromContext(ctx context.Context) ([]string, bool) {
	if ctx == nil {
		return nil, false
	}
	v, ok := ctx.Value(committedEntitiesCtxKey{}).([]string)
	return v, ok
}

type CommittedEntitiesStore interface {
	CommittedEntities(ctx context.Context, ref EngramRef) ([]string, error)
}

type StageFailureStore interface {
	MarkDigestStageFailed(ctx context.Context, ref EngramRef, stageMask uint16, expectedInputHash [32]byte, expectedUpdatedAt time.Time) error
	FailedStagesForEngram(ctx context.Context, ws [8]byte, eng *Engram) (uint16, error)
	SetDigestFlagIfLive(ctx context.Context, ref EngramRef, flag uint16, expectedInputHash [32]byte) error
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
	if err != nil && !errors.Is(err, pebble.ErrNotFound) && !errors.Is(err, storage.ErrNotFound) {
		return 0, fmt.Errorf("read enrichment flags: %w", err)
	}
	return AllEnrichmentStages.MissingFrom(eng) &^ EnrichmentStages(flags), nil
}

func EnrichContextWithCommittedEntities(ctx context.Context, store EnrichmentStore, ref EngramRef, pending EnrichmentStages) (context.Context, bool, error) {
	if pending&DigestEntities != 0 || pending&DigestRelationships == 0 {
		return ctx, true, nil
	}
	flags, err := store.GetDigestFlags(ctx, ref)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) && !errors.Is(err, storage.ErrNotFound) {
		return ctx, false, fmt.Errorf("read entity prerequisite flag: %w", err)
	}
	if flags&DigestEntities == 0 {
		return ctx, false, nil
	}
	ces, ok := store.(CommittedEntitiesStore)
	if !ok {
		return ctx, true, nil
	}
	names, err := ces.CommittedEntities(ctx, ref)
	if err != nil {
		return ctx, false, fmt.Errorf("scan committed entities: %w", err)
	}
	return WithCommittedEntities(ctx, names), true, nil
}

func RetryEnrichment(ctx context.Context, store EnrichmentStore, enricher EnrichPlugin, ref EngramRef, eng *Engram) error {
	return RetryEnrichmentWithCommit(ctx, store, enricher, ref, eng, func(stages EnrichmentStages, result *EnrichmentResult, opts AtomicEnrichmentOptions) error {
		return PersistEnrichmentResultWithOptions(ctx, store, ref, stages, result, opts)
	})
}

func RetryEnrichmentWithCommit(ctx context.Context, store EnrichmentStore, enricher EnrichPlugin, ref EngramRef, eng *Engram, commit func(EnrichmentStages, *EnrichmentResult, AtomicEnrichmentOptions) error) error {
	if !storage.EnrichmentTargetLive(eng, time.Now()) {
		return ErrEnrichmentSupersededDeleted
	}
	var mgr *provider.Manager
	if sp, ok := enricher.(SupervisedPlugin); ok {
		mgr = sp.ProviderManager()
		if mgr != nil && mgr.State() != provider.StateHealthy {
			if err := mgr.Retry(ctx); err != nil {
				snap := mgr.Status()
				return fmt.Errorf("provider %q state=%s: %w", snap.Name, snap.State, err)
			}
		}
	}
	pending, err := PendingEnrichmentStages(ctx, store, ref, eng)
	if err != nil {
		return err
	}
	if pending == 0 {
		return ErrNothingToEnrich
	}
	enrichCtx, relReady, err := EnrichContextWithCommittedEntities(ctx, store, ref, pending)
	if err != nil {
		return err
	}
	if !relReady {
		pending &^= DigestRelationships
		if pending == 0 {
			return ErrNothingToEnrich
		}
	}
	var epoch provider.AdmissionEpoch
	if mgr != nil {
		epoch = mgr.AdmissionEpoch()
	}
	result, err := enricher.Enrich(enrichCtx, eng, pending)
	if err != nil && mgr != nil {
		split := SplitEnrichmentErrors(err, pending)
		if split.SystemicErr == nil && len(split.HTTP400) > 0 {
			obs := ObserveEnrichmentHTTP400(ctx, mgr, epoch, ref, split.HTTP400, pending)
			switch obs.Disposition {
			case provider.DispositionOperatorAction, provider.DispositionRateLimited, provider.DispositionTransient:
				if obs.Err != nil {
					err = obs.Err
				}
			default:
				if obs.HasDeferred {
					flush := mgr.FlushPending400(ctx, obs.DeferredEpoch)
					switch flush.Disposition {
					case provider.DispositionOperatorAction, provider.DispositionRateLimited, provider.DispositionTransient:
						err = stateErrorFromOutcome(mgr, flush)
					}
				}
			}
		}
	}
	if result == nil && err != nil {
		return err
	}
	opts := AtomicEnrichmentOptions{
		RequireLive:       true,
		ExpectedInputHash: storage.EnrichmentInputHash(eng),
	}
	return errors.Join(err, commit(pending, result, opts))
}
