package enrich

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/plugin/llmstats"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
)

var ErrNothingToEnrich = plugin.ErrNothingToEnrich

type EnrichmentPipeline struct {
	provider LLMProvider
	prompts  *Prompts
	limiter  *TokenBucketLimiter
	settings atomic.Pointer[pipelineSettings]
	stats    *llmstats.LLMCallStats
}

type pipelineSettings struct {
	stages  []string
	mask    plugin.EnrichmentStages
	verbose bool
}

func NewPipeline(provider LLMProvider, limiter *TokenBucketLimiter) *EnrichmentPipeline {
	return newPipelineWithStats(provider, limiter, &llmstats.LLMCallStats{})
}

func newPipelineWithStats(provider LLMProvider, limiter *TokenBucketLimiter, stats *llmstats.LLMCallStats) *EnrichmentPipeline {
	if stats == nil {
		stats = &llmstats.LLMCallStats{}
	}
	p := &EnrichmentPipeline{
		provider: provider,
		prompts:  DefaultPrompts(),
		limiter:  limiter,
		stats:    stats,
	}
	p.SetConfig(nil)
	return p
}

func (p *EnrichmentPipeline) SetConfig(cfg *config.PluginConfig) {
	p.settings.Store(resolveSettings(cfg))
}

func resolveSettings(cfg *config.PluginConfig) *pipelineSettings {
	if cfg == nil {
		cfg = &config.PluginConfig{}
	}
	stages := cfg.EnrichStages()
	var mask plugin.EnrichmentStages
	for _, stage := range stages {
		mask |= plugin.EnrichmentStage(stage)
	}
	return &pipelineSettings{
		stages:  stages,
		mask:    mask,
		verbose: cfg.LLMVerboseLogs != nil && *cfg.LLMVerboseLogs,
	}
}

func (p *EnrichmentPipeline) LLMStats() llmstats.Snapshot {
	return p.stats.Snapshot()
}

func (p *EnrichmentPipeline) recordParseError(ctx context.Context, callType string, err error) {
	if err == nil {
		return
	}
	p.stats.TotalErrors.Add(1)
	if llmstats.VerboseEnabledBool(p.settings.Load().verbose) {
		attrs := []any{
			"source", "llm",
			"subsystem", "enrich",
			"call_type", callType,
			"error", err.Error(),
		}
		var pe *ParseError
		if errors.As(err, &pe) {
			attrs = append(attrs, "category", string(pe.Category), "response_bytes", pe.Bytes)
		}
		slog.InfoContext(ctx, "llm.parse_error", attrs...)
	}
}

func (p *EnrichmentPipeline) recordComplete(ctx context.Context, callType string, latMs int64, err error) {
	p.stats.TotalCalls.Add(1)
	p.stats.TotalLatencyMs.Add(latMs)
	if err != nil {
		p.stats.TotalErrors.Add(1)
	}
	if llmstats.VerboseEnabledBool(p.settings.Load().verbose) {
		attrs := []any{
			"source", "llm",
			"subsystem", "enrich",
			"call_type", callType,
			"provider", p.provider.Name(),
			"latency_ms", latMs,
		}
		if err != nil {
			attrs = append(attrs, "error", err.Error())
		}
		slog.InfoContext(ctx, "llm.complete", attrs...)
	}
}

func (p *EnrichmentPipeline) stagesFor(eng *storage.Engram, requested plugin.EnrichmentStages) plugin.EnrichmentStages {
	return requested.MissingFrom(eng) & p.settings.Load().mask
}

func (p *EnrichmentPipeline) Run(ctx context.Context, eng *storage.Engram, requested plugin.EnrichmentStages) (result *plugin.EnrichmentResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("enrich pipeline panic: %v", r)
			slog.Error("enrich: panic recovered", "panic", r)
		}
	}()

	stages := p.stagesFor(eng, requested)
	if stages == 0 {
		return nil, ErrNothingToEnrich
	}
	result = &plugin.EnrichmentResult{}
	var stageErrors []error
	var abort bool
	fail := func(stageFlag plugin.EnrichmentStages, err error) {
		stageName := plugin.EnrichmentStageName(stageFlag)
		maxTokens := 0
		var budgetErr *requestBudgetError
		if errors.As(err, &budgetErr) {
			maxTokens = budgetErr.maxTokens
		}
		stageErr := &plugin.StageError{Stage: stageFlag, MaxTokens: maxTokens, Err: err}
		stageErrors = append(stageErrors, stageErr)
		abort = shouldAbortPipeline(err)
		if !abort {
			slog.Warn("enrich: stage failed", "id", eng.ID.String(), "stage", stageName, "err", err)
		}
	}

	if stages&(plugin.DigestEntities|plugin.DigestRelationships) != 0 {
		var entities []plugin.ExtractedEntity
		var entErr error
		if stages&plugin.DigestEntities != 0 {
			entities, entErr = p.extractEntities(ctx, eng)
			if entErr != nil {
				fail(plugin.DigestEntities, entErr)
			} else {
				result.Entities = entities
			}
		} else if committed, ok := plugin.CommittedEntitiesFromContext(ctx); ok {
			entities = make([]plugin.ExtractedEntity, len(committed))
			for i, name := range committed {
				entities[i] = plugin.ExtractedEntity{Name: name}
			}
		} else {
			entities, entErr = p.extractEntities(ctx, eng)
			if entErr != nil {
				fail(plugin.DigestEntities, entErr)
			}
		}
		if entErr == nil && !abort && stages&plugin.DigestRelationships != 0 {
			rels, err := p.extractRelationships(ctx, eng, entities)
			if err != nil {
				fail(plugin.DigestRelationships, err)
			} else {
				result.Relationships = rels
			}
		}
	}

	if !abort && stages&plugin.DigestClassified != 0 {
		memType, typeLabel, category, subcategory, _, err := p.classify(ctx, eng)
		if err != nil {
			fail(plugin.DigestClassified, err)
		} else {
			mt, _ := resolveClassification(memType, typeLabel)
			result.MemoryType = mt.String()
			result.TypeLabel = typeLabel
			if category != "" && subcategory != "" {
				result.Classification = category + "/" + subcategory
			}
		}
	}

	if !abort && stages&plugin.DigestSummarized != 0 {
		summary, keyPoints, err := p.summarize(ctx, eng)
		if err != nil {
			fail(plugin.DigestSummarized, err)
		} else {
			result.Summary = summary
			result.KeyPoints = keyPoints
		}
	}

	if result.CompletedStages() == 0 {
		result = nil
	}
	return result, errors.Join(stageErrors...)
}

func shouldAbortPipeline(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || provider.IsStateError(err) {
		return true
	}
	if _, cls, ok := provider.SelectHighestPriorityProviderError(err); ok {
		return cls.Class != provider.ErrorClassPermanentContent && cls.Class != provider.ErrorClassNone
	}
	return false
}

var memoryTypeNames = map[string]storage.MemoryType{
	"fact":        storage.TypeFact,
	"decision":    storage.TypeDecision,
	"observation": storage.TypeObservation,
	"preference":  storage.TypePreference,
	"issue":       storage.TypeIssue,
	"bugfix":      storage.TypeIssue,
	"bug_report":  storage.TypeIssue,
	"task":        storage.TypeTask,
	"procedure":   storage.TypeProcedure,
	"event":       storage.TypeEvent,
	"experience":  storage.TypeEvent,
	"goal":        storage.TypeGoal,
	"constraint":  storage.TypeConstraint,
	"identity":    storage.TypeIdentity,
	"reference":   storage.TypeReference,
}

func resolveClassification(memType, typeLabel string) (storage.MemoryType, string) {
	mt, ok := memoryTypeNames[memType]
	if !ok {
		mt = storage.TypeFact
	}
	if typeLabel != "" {
		return mt, typeLabel
	}
	return mt, memType
}

func (p *EnrichmentPipeline) callLLM(ctx context.Context, callType string, req CompletionRequest) (CompletionResponse, error) {
	if err := p.limiter.Wait(ctx); err != nil {
		return CompletionResponse{}, err
	}
	start := time.Now()
	if sp, ok := p.provider.(StructuredLLMProvider); ok {
		resp, err := sp.CompleteStructured(ctx, req)
		p.recordComplete(ctx, callType, time.Since(start).Milliseconds(), err)
		return resp, err
	}
	if req.ConsumeCall != nil {
		if err := req.ConsumeCall(); err != nil {
			return CompletionResponse{}, err
		}
	}
	text, err := p.provider.Complete(ctx, req.System, req.User)
	p.recordComplete(ctx, callType, time.Since(start).Milliseconds(), err)
	if err != nil {
		return CompletionResponse{}, err
	}
	return CompletionResponse{Content: text, FinishReason: FinishReasonUnknown}, nil
}

type requestBudgetError struct {
	maxTokens int
	err       error
}

func (e *requestBudgetError) Error() string { return e.err.Error() }
func (e *requestBudgetError) Unwrap() error { return e.err }

func retryTokenBudget(base int) int {
	doubled := base * 2
	if doubled > MaxRetryOutputTokens {
		return MaxRetryOutputTokens
	}
	return doubled
}

func completeStageWithRetry[T any](
	ctx context.Context,
	p *EnrichmentPipeline,
	callType string,
	system string,
	user string,
	schema *StageSchema,
	callsUsed *int,
	parseFn func(string) (T, error),
) (T, bool, error) {
	var zero T
	if *callsUsed >= MaxCallsPerStage {
		return zero, false, truncatedOutputError(callType, 0)
	}

	attempt := func(maxTokens int) (T, bool, bool, error) {
		var zeroVal T
		beforeCalls := *callsUsed
		consumed := false
		consume := func() error {
			if *callsUsed >= MaxCallsPerStage {
				return truncatedOutputError(callType, 0)
			}
			*callsUsed++
			consumed = true
			return nil
		}
		resp, err := p.callLLM(ctx, callType, CompletionRequest{
			System:      system,
			User:        user,
			MaxTokens:   maxTokens,
			Schema:      schema,
			ConsumeCall: consume,
		})
		if !consumed && *callsUsed == beforeCalls {
			*callsUsed++
		}
		if err != nil {
			if maxTokens > 0 {
				return zeroVal, false, false, &requestBudgetError{maxTokens: maxTokens, err: err}
			}
			return zeroVal, false, false, err
		}
		if resp.FinishReason == FinishReasonRefusal {
			perr := refusalOutputError(callType, len(resp.Content))
			p.recordParseError(ctx, callType, perr)
			return zeroVal, false, false, perr
		}
		if resp.FinishReason == FinishReasonLength {
			perr := truncatedOutputError(callType, len(resp.Content))
			p.recordParseError(ctx, callType, perr)
			return zeroVal, true, false, perr
		}
		parsed, parseErr := parseFn(resp.Content)
		if parseErr != nil {
			p.recordParseError(ctx, callType, parseErr)
			if looksLikeTruncatedJSON(resp.Content) {
				return zeroVal, true, false, parseErr
			}
			return zeroVal, false, false, parseErr
		}
		return parsed, false, true, nil
	}

	val, truncated, ok, err := attempt(schema.MaxTokens)
	if ok || !truncated {
		return val, truncated, err
	}
	if *callsUsed >= MaxCallsPerStage {
		return zero, true, err
	}
	val2, truncated2, ok2, err2 := attempt(retryTokenBudget(schema.MaxTokens))
	if ok2 {
		return val2, false, nil
	}
	return zero, truncated2, err2
}

func (p *EnrichmentPipeline) extractEntities(ctx context.Context, eng *storage.Engram) ([]plugin.ExtractedEntity, error) {
	callsUsed := 0
	userMsg := fmt.Sprintf("Concept: %s\n\nContent: %s", eng.Concept, eng.Content)
	entities, truncated, err := completeStageWithRetry(
		ctx, p, "entities", p.prompts.EntitiesSystem, userMsg, SchemaEntitiesV1, &callsUsed, ParseEntityResponse,
	)
	if err == nil {
		return entities, nil
	}
	if !truncated || len(eng.Content) <= SplitTextThreshold || shouldAbortPipeline(err) {
		return nil, err
	}

	remainingCalls := MaxCallsPerStage - callsUsed
	if remainingCalls < 2 {
		return nil, err
	}
	chunks := splitSentences(eng.Content, max(SplitTextThreshold/2, len(eng.Content)/remainingCalls), remainingCalls)
	if len(chunks) <= 1 {
		return nil, err
	}

	var merged []plugin.ExtractedEntity
	for _, chunk := range chunks {
		if callsUsed >= MaxCallsPerStage {
			return nil, truncatedOutputError("entities", len(eng.Content))
		}
		chunkUser := fmt.Sprintf("Concept: %s\n\nContent: %s", eng.Concept, chunk)
		part, _, chunkErr := completeStageWithRetry(
			ctx, p, "entities", p.prompts.EntitiesSystem, chunkUser, SchemaEntitiesV1, &callsUsed, ParseEntityResponse,
		)
		if chunkErr != nil {
			return nil, chunkErr
		}
		merged = append(merged, part...)
	}
	res, err := validateAndDedupeEntitiesStrict(merged)
	if err != nil {
		return nil, newParseError("entities", len(eng.Content), err)
	}
	return res, nil
}

func (p *EnrichmentPipeline) extractRelationships(ctx context.Context, eng *storage.Engram, entities []plugin.ExtractedEntity) ([]plugin.ExtractedRelation, error) {
	if len(entities) == 0 {
		return []plugin.ExtractedRelation{}, nil
	}

	type entityPromptItem struct {
		Name       string  `json:"name"`
		Type       string  `json:"type"`
		Confidence float32 `json:"confidence"`
	}
	items := make([]entityPromptItem, len(entities))
	for i, e := range entities {
		items[i] = entityPromptItem{Name: e.Name, Type: e.Type, Confidence: e.Confidence}
	}
	entitiesBytes, _ := json.Marshal(items)

	userMsg := fmt.Sprintf("Entities: %s\n\nConcept: %s\n\nContent: %s",
		string(entitiesBytes), eng.Concept, eng.Content)
	callsUsed := 0
	rels, _, err := completeStageWithRetry(
		ctx, p, "relationships", p.prompts.RelationshipsSystem, userMsg, SchemaRelationshipsV1, &callsUsed, ParseRelationshipResponse,
	)
	if err != nil {
		return nil, err
	}
	return filterRelationshipsByEntities(rels, entities), nil
}

type classifyResult struct {
	memType     string
	typeLabel   string
	category    string
	subcategory string
	tags        []string
}

func (p *EnrichmentPipeline) classify(ctx context.Context, eng *storage.Engram) (memType, typeLabel, category, subcategory string, tags []string, err error) {
	userMsg := fmt.Sprintf("Concept: %s\n\nContent: %s", eng.Concept, eng.Content)
	callsUsed := 0
	res, _, err := completeStageWithRetry(
		ctx, p, "classification", p.prompts.ClassifySystem, userMsg, SchemaClassifyV1, &callsUsed,
		func(raw string) (classifyResult, error) {
			mt, tl, cat, sub, tgs, parseErr := ParseClassificationResponse(raw)
			if parseErr != nil {
				return classifyResult{}, parseErr
			}
			return classifyResult{
				memType:     mt,
				typeLabel:   tl,
				category:    cat,
				subcategory: sub,
				tags:        tgs,
			}, nil
		},
	)
	if err != nil {
		return "", "", "", "", nil, err
	}
	return res.memType, res.typeLabel, res.category, res.subcategory, res.tags, nil
}

type summaryResult struct {
	summary   string
	keyPoints []string
}

func (p *EnrichmentPipeline) summarize(ctx context.Context, eng *storage.Engram) (summary string, keyPoints []string, err error) {
	callsUsed := 0
	parseSummary := func(raw string) (summaryResult, error) {
		s, kp, parseErr := ParseSummarizeResponse(raw)
		if parseErr != nil {
			return summaryResult{}, parseErr
		}
		return summaryResult{summary: s, keyPoints: kp}, nil
	}

	userMsg := fmt.Sprintf("Concept: %s\n\nContent: %s", eng.Concept, eng.Content)
	res, truncated, err := completeStageWithRetry(
		ctx, p, "summary", p.prompts.SummarizeSystem, userMsg, SchemaSummaryV1, &callsUsed, parseSummary,
	)
	if err == nil {
		return res.summary, res.keyPoints, nil
	}
	if !truncated || len(eng.Content) <= SplitTextThreshold || shouldAbortPipeline(err) {
		return "", nil, err
	}

	remainingCalls := MaxCallsPerStage - callsUsed
	if remainingCalls < 2 {
		return "", nil, err
	}
	chunks := splitSentences(eng.Content, max(SplitTextThreshold/2, len(eng.Content)/remainingCalls), remainingCalls)
	if len(chunks) <= 1 {
		return "", nil, err
	}

	var summaries []string
	var mergedPoints []string
	seenPoints := make(map[string]struct{})
	for _, chunk := range chunks {
		if callsUsed >= MaxCallsPerStage {
			return "", nil, truncatedOutputError("summary", len(eng.Content))
		}
		chunkUser := fmt.Sprintf("Concept: %s\n\nContent: %s", eng.Concept, chunk)
		part, _, chunkErr := completeStageWithRetry(
			ctx, p, "summary", p.prompts.SummarizeSystem, chunkUser, SchemaSummaryV1, &callsUsed, parseSummary,
		)
		if chunkErr != nil {
			return "", nil, chunkErr
		}
		if part.summary != "" {
			summaries = append(summaries, part.summary)
		}
		for _, kp := range part.keyPoints {
			if len(mergedPoints) >= MaxKeyPoints {
				break
			}
			if _, dup := seenPoints[kp]; dup {
				continue
			}
			seenPoints[kp] = struct{}{}
			mergedPoints = append(mergedPoints, kp)
		}
	}
	combined := truncateUTF8(strings.Join(summaries, " "), MaxSummaryBytes)
	return combined, mergedPoints, nil
}
