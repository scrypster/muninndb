package enrich

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/plugin/llmstats"
	"github.com/scrypster/muninndb/internal/storage"
)

// ErrNothingToEnrich is returned when all pipeline stages are skipped because
// the engram already has inline data (e.g., Summary set by caller during Write).
// This is distinct from a real failure where LLM/network errors caused stages to fail.
// Defined in the plugin package; aliased here for backwards compatibility.
var ErrNothingToEnrich = plugin.ErrNothingToEnrich

// EnrichmentPipeline orchestrates the LLM calls per engram.
// In full mode (default) it runs up to 4 calls: entity extraction,
// relationship extraction, classification, and summarization.
// In light mode it runs only summarization (1 call).
// Individual stages can be disabled via per-stage flags in the config.
type EnrichmentPipeline struct {
	provider LLMProvider
	prompts  *Prompts
	limiter  *TokenBucketLimiter
	settings atomic.Pointer[pipelineSettings]
	stats    llmstats.LLMCallStats
}

type pipelineSettings struct {
	stages  []string
	mask    plugin.EnrichmentStages
	verbose bool
}

// NewPipeline creates a new enrichment pipeline.
func NewPipeline(provider LLMProvider, limiter *TokenBucketLimiter) *EnrichmentPipeline {
	p := &EnrichmentPipeline{
		provider: provider,
		prompts:  DefaultPrompts(),
		limiter:  limiter,
	}
	p.SetConfig(nil)
	return p
}

// SetConfig applies server-level enrichment configuration (per-stage flags, mode).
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

// LLMStats returns a point-in-time snapshot of LLM call metrics.
func (p *EnrichmentPipeline) LLMStats() llmstats.Snapshot {
	return p.stats.Snapshot()
}

// recordParseError increments TotalErrors when a provider call succeeded but the
// structured-output parse failed. It does not touch TotalCalls or TotalLatencyMs
// since those were already recorded by recordComplete.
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
		// Lift the classification out of the message so it can be filtered on
		// without parsing prose.
		var pe *ParseError
		if errors.As(err, &pe) {
			attrs = append(attrs, "category", string(pe.Category), "response_bytes", pe.Bytes)
		}
		slog.InfoContext(ctx, "llm.parse_error", attrs...)
	}
}

// recordComplete updates aggregate stats and emits a verbose log entry when enabled.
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
	fail := func(stage string, err error) {
		if _, ok := err.(*ParseError); !ok {
			err = fmt.Errorf("%s: %w", stage, err)
		}
		stageErrors = append(stageErrors, err)
		abort = shouldAbortPipeline(err)
		if !abort {
			slog.Warn("enrich: stage failed", "id", eng.ID.String(), "stage", stage, "err", err)
		}
	}

	if stages&(plugin.DigestEntities|plugin.DigestRelationships) != 0 {
		entities, err := p.extractEntities(ctx, eng)
		if err != nil {
			fail("entities", err)
		} else if stages&plugin.DigestEntities != 0 {
			result.Entities = entities
		}
		if err == nil && stages&plugin.DigestRelationships != 0 {
			rels, err := p.extractRelationships(ctx, eng, entities)
			if err != nil {
				fail("relationships", err)
			} else {
				result.Relationships = rels
			}
		}
	}

	if !abort && stages&plugin.DigestClassified != 0 {
		memType, typeLabel, category, subcategory, _, err := p.classify(ctx, eng)
		if err != nil {
			fail("classification", err)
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
			fail("summary", err)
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
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var providerErr *plugin.ProviderError
	return errors.As(err, &providerErr)
}

// memoryTypeNames maps LLM classification output strings to storage.MemoryType values.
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

// resolveClassification maps the LLM's memory_type and type_label strings to
// the storage.MemoryType enum and a display string. The display string prefers
// type_label if present, otherwise falls back to the canonical enum name.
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

// extractEntities executes Call 1: entity extraction.
func (p *EnrichmentPipeline) extractEntities(ctx context.Context, eng *storage.Engram) ([]plugin.ExtractedEntity, error) {
	if err := p.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	userMsg := fmt.Sprintf("Concept: %s\n\nContent: %s", eng.Concept, eng.Content)
	start := time.Now()
	resp, err := p.provider.Complete(ctx, p.prompts.EntitiesSystem, userMsg)
	p.recordComplete(ctx, "entities", time.Since(start).Milliseconds(), err)
	if err != nil {
		return nil, err
	}

	entities, parseErr := ParseEntityResponse(resp)
	p.recordParseError(ctx, "entities", parseErr)
	return entities, parseErr
}

// extractRelationships executes Call 2: relationship extraction.
func (p *EnrichmentPipeline) extractRelationships(ctx context.Context, eng *storage.Engram, entities []plugin.ExtractedEntity) ([]plugin.ExtractedRelation, error) {
	if len(entities) == 0 {
		return []plugin.ExtractedRelation{}, nil
	}
	if err := p.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	// Build entities JSON for the prompt
	entitiesJSON := "["
	for i, e := range entities {
		if i > 0 {
			entitiesJSON += ", "
		}
		entitiesJSON += fmt.Sprintf(`{"name": %q, "type": %q, "confidence": %.2f}`, e.Name, e.Type, e.Confidence)
	}
	entitiesJSON += "]"

	userMsg := fmt.Sprintf("Entities: %s\n\nConcept: %s\n\nContent: %s",
		entitiesJSON, eng.Concept, eng.Content)
	start := time.Now()
	resp, err := p.provider.Complete(ctx, p.prompts.RelationshipsSystem, userMsg)
	p.recordComplete(ctx, "relationships", time.Since(start).Milliseconds(), err)
	if err != nil {
		return nil, err
	}

	rels, parseErr := ParseRelationshipResponse(resp)
	p.recordParseError(ctx, "relationships", parseErr)
	return rels, parseErr
}

// classify executes Call 3: classification.
func (p *EnrichmentPipeline) classify(ctx context.Context, eng *storage.Engram) (memType, typeLabel, category, subcategory string, tags []string, err error) {
	if err := p.limiter.Wait(ctx); err != nil {
		return "", "", "", "", nil, err
	}

	userMsg := fmt.Sprintf("Concept: %s\n\nContent: %s", eng.Concept, eng.Content)
	start := time.Now()
	resp, err := p.provider.Complete(ctx, p.prompts.ClassifySystem, userMsg)
	p.recordComplete(ctx, "classification", time.Since(start).Milliseconds(), err)
	if err != nil {
		return "", "", "", "", nil, err
	}

	mt, tl, cat, sub, tags, parseErr := ParseClassificationResponse(resp)
	p.recordParseError(ctx, "classification", parseErr)
	return mt, tl, cat, sub, tags, parseErr
}

// summarize executes Call 4: summarization.
func (p *EnrichmentPipeline) summarize(ctx context.Context, eng *storage.Engram) (summary string, keyPoints []string, err error) {
	if err := p.limiter.Wait(ctx); err != nil {
		return "", nil, err
	}

	userMsg := fmt.Sprintf("Concept: %s\n\nContent: %s", eng.Concept, eng.Content)
	start := time.Now()
	resp, err := p.provider.Complete(ctx, p.prompts.SummarizeSystem, userMsg)
	p.recordComplete(ctx, "summary", time.Since(start).Milliseconds(), err)
	if err != nil {
		return "", nil, err
	}

	summary, keyPoints, parseErr := ParseSummarizeResponse(resp)
	p.recordParseError(ctx, "summary", parseErr)
	return summary, keyPoints, parseErr
}
