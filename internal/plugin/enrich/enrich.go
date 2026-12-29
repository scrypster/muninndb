package enrich

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/engine/circuit"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/plugin/llmstats"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
)

type LLMProvider interface {
	Name() string
	Init(ctx context.Context, cfg LLMProviderConfig) error
	Complete(ctx context.Context, system, user string) (string, error)
	Close() error
}

type LLMProviderConfig struct {
	BaseURL     string
	Model       string
	APIKey      string
	MaxTokens   int
	Temperature float32
}

const (
	breakerMaxFails    = 5
	breakerResetAfter  = 30 * time.Second
	providerBackoffMin = time.Second
	providerBackoffMax = time.Minute
)

type enrichRuntime struct {
	provider LLMProvider
	pipeline *EnrichmentPipeline
	limiter  *TokenBucketLimiter
}

type EnrichService struct {
	runtime     atomic.Pointer[enrichRuntime]
	cfg         plugin.PluginConfig
	enrichCfg   *pipelineSettings
	name        string
	provCfg     *plugin.ProviderConfig
	newProvider func(*plugin.ProviderConfig) (LLMProvider, error)
	manager     *provider.Manager
	stateStore  provider.StateStore
	stats       llmstats.LLMCallStats
	mu          sync.Mutex
	closed      bool

	breaker *circuit.Breaker

	backpressureMu    sync.Mutex
	retryNotBefore    time.Time
	retryableFailures int
	backpressureGen   uint64
	nowFn             func() time.Time
	waitFn            func(context.Context, time.Duration) error
	jitterFn          func(time.Duration) time.Duration
}

func newEnrichProvider(provCfg *plugin.ProviderConfig) (LLMProvider, error) {
	if provCfg == nil {
		return nil, fmt.Errorf("missing enrich provider configuration")
	}
	switch provCfg.Scheme {
	case plugin.SchemeOllama:
		return NewOllamaLLMProvider(), nil
	case plugin.SchemeOpenAI:
		return NewOpenAILLMProvider(), nil
	case plugin.SchemeAnthropic:
		return NewAnthropicLLMProvider(), nil
	case plugin.SchemeGoogle:
		return NewGoogleLLMProvider(), nil
	default:
		return nil, fmt.Errorf("unsupported enrich provider scheme: %q", provCfg.Scheme)
	}
}

func NewEnrichService(providerURL string) (*EnrichService, error) {
	provCfg, err := plugin.ParseProviderURL(providerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse provider URL: %w", err)
	}
	prov, err := newEnrichProvider(provCfg)
	if err != nil {
		return nil, err
	}

	es := &EnrichService{
		provCfg:  provCfg,
		name:     fmt.Sprintf("enrich-%s", provCfg.Scheme),
		breaker:  circuit.New(breakerMaxFails, breakerResetAfter),
		nowFn:    time.Now,
		waitFn:   waitContext,
		jitterFn: addBackoffJitter,
	}
	es.runtime.Store(&enrichRuntime{provider: prov})
	return es, nil
}

func (s *EnrichService) SetStateStore(store provider.StateStore) {
	s.mu.Lock()
	s.stateStore = store
	s.mu.Unlock()
}

func (s *EnrichService) Name() string {
	return s.name
}

func (s *EnrichService) Tier() plugin.PluginTier {
	return plugin.TierEnrich
}

func (s *EnrichService) Init(ctx context.Context, cfg plugin.PluginConfig) error {
	return s.initAndPublish(ctx, cfg)
}

func (s *EnrichService) initAndPublish(ctx context.Context, cfg plugin.PluginConfig) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fmt.Errorf("enrich service is closed")
	}
	provCfg := s.provCfg
	enrichCfg := s.enrichCfg
	factory := s.newProvider
	s.mu.Unlock()
	if factory == nil {
		factory = newEnrichProvider
	}

	provHTTPCfg := LLMProviderConfig{
		BaseURL:     provCfg.BaseURL,
		Model:       provCfg.Model,
		APIKey:      cfg.APIKey,
		MaxTokens:   TokensSummaryV1,
		Temperature: 0.0,
	}

	slog.Info("initializing enrich provider",
		"name", s.name,
		"base_url", provider.RedactEndpoint(provHTTPCfg.BaseURL),
		"model", provHTTPCfg.Model,
	)

	freshProv, err := factory(provCfg)
	if err != nil {
		return fmt.Errorf("provider init failed: %w", err)
	}

	if err := freshProv.Init(ctx, provHTTPCfg); err != nil {
		_ = freshProv.Close()
		return fmt.Errorf("provider init failed: %w", err)
	}

	limiter := s.createRateLimiter(provCfg.Scheme)
	pipeline := newPipelineWithStats(freshProv, limiter, &s.stats)
	if enrichCfg != nil {
		pipeline.settings.Store(enrichCfg)
	}

	rt := &enrichRuntime{
		provider: freshProv,
		pipeline: pipeline,
		limiter:  limiter,
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = freshProv.Close()
		return fmt.Errorf("enrich service is closed")
	}
	if s.enrichCfg != nil && s.enrichCfg != enrichCfg {
		rt.pipeline.settings.Store(s.enrichCfg)
	}
	prev := s.runtime.Swap(rt)
	s.cfg = cfg
	s.mu.Unlock()

	if prev != nil && prev.provider != nil && prev.provider != freshProv {
		_ = prev.provider.Close()
	}

	slog.Info("enrich provider initialized", "name", s.name)
	return nil
}

func (s *EnrichService) PrepareSupervised(cfg plugin.PluginConfig, accounts *provider.AccountCoordinator, clk provider.Clock) (*provider.Manager, error) {
	if s.provCfg != nil && s.provCfg.Scheme != plugin.SchemeOllama && cfg.APIKey == "" {
		return nil, fmt.Errorf("%w: %s provider requires API key", provider.ErrConfigInvalid, s.provCfg.Scheme)
	}

	backend := provider.BackendID{
		Endpoint:      s.provCfg.BaseURL,
		CredentialRef: provider.CredentialRef(cfg.APIKey),
		Model:         s.provCfg.Model,
		Purpose:       "enrich",
	}

	s.mu.Lock()
	s.cfg = cfg
	stateStore := s.stateStore
	s.mu.Unlock()

	mgr := provider.NewManager(provider.ManagerConfig{
		Name:         s.name,
		Backend:      backend,
		InitialState: provider.StateInitializing,
		Clock:        clk,
		Jitter:       s.jitterFn,
		Accounts:     accounts,
		StateStore:   stateStore,
		Probe: func(pctx context.Context) error {
			return s.initAndPublish(pctx, cfg)
		},
		CanaryWithShape: func(cctx context.Context, shape string) error {
			return s.probeCanary(cctx, shape)
		},
	})

	s.mu.Lock()
	s.manager = mgr
	s.mu.Unlock()
	return mgr, nil
}

func (s *EnrichService) RunStartupProbe(ctx context.Context) error {
	s.mu.Lock()
	mgr := s.manager
	cfg := s.cfg
	s.mu.Unlock()
	if mgr == nil {
		return s.initAndPublish(ctx, cfg)
	}
	if mgr.ShouldSkipStartupProbe() {
		snap := mgr.Status()
		return &provider.StateError{
			Name:       s.name,
			State:      snap.State,
			StatusCode: snap.StatusCode,
			Reason:     snap.LastError,
		}
	}
	epoch := mgr.AdmissionEpoch()
	initErr := s.initAndPublish(ctx, cfg)
	if initErr != nil && errors.Is(initErr, provider.ErrConfigInvalid) {
		mgr.Stop()
		s.mu.Lock()
		if s.manager == mgr {
			s.manager = nil
		}
		s.mu.Unlock()
		return initErr
	}
	mgr.RecordProbeOutcomeAtEpoch(epoch.StateEpoch, epoch.AccountEpoch, initErr)
	return initErr
}

func (s *EnrichService) InitSupervised(ctx context.Context, cfg plugin.PluginConfig, accounts *provider.AccountCoordinator, clk provider.Clock) (*provider.Manager, error) {
	mgr, err := s.PrepareSupervised(cfg, accounts, clk)
	if err != nil {
		return nil, err
	}
	initErr := s.RunStartupProbe(ctx)
	if initErr != nil && errors.Is(initErr, provider.ErrConfigInvalid) {
		return nil, initErr
	}
	return mgr, initErr
}

func (s *EnrichService) probeCanary(ctx context.Context, shape string) error {
	s.mu.Lock()
	closed := s.closed
	cfg := s.cfg
	s.mu.Unlock()
	if closed {
		return fmt.Errorf("enrich service is closed")
	}
	rt := s.runtime.Load()
	if rt == nil || rt.pipeline == nil {
		if err := s.initAndPublish(ctx, cfg); err != nil {
			return err
		}
		rt = s.runtime.Load()
	}
	if rt == nil || rt.provider == nil {
		return fmt.Errorf("enrich provider not configured")
	}
	stageName, maxTokens := plugin.ParseStageCanaryShape(shape)
	schema := SchemaForStage(stageName)
	if maxTokens <= 0 {
		maxTokens = schema.MaxTokens
	}
	if sp, ok := rt.provider.(StructuredLLMProvider); ok {
		_, err := sp.CompleteStructured(ctx, CompletionRequest{
			System:    "You are a connectivity probe. Respond with valid JSON matching the schema.",
			User:      "ok",
			MaxTokens: maxTokens,
			Schema:    schema,
		})
		return err
	}
	_, err := rt.provider.Complete(ctx, "You are a connectivity probe. Respond with valid JSON only.", "ok")
	return err
}

func (s *EnrichService) ProviderManager() *provider.Manager {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.manager
}

func (s *EnrichService) SetEnrichConfig(cfg *config.PluginConfig) {
	resolved := resolveSettings(cfg)
	s.mu.Lock()
	s.enrichCfg = resolved
	s.mu.Unlock()
	if rt := s.runtime.Load(); rt != nil && rt.pipeline != nil {
		rt.pipeline.settings.Store(resolved)
	}
}

func (s *EnrichService) EnabledStages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enrichCfg == nil {
		return (&config.PluginConfig{}).EnrichStages()
	}
	return slices.Clone(s.enrichCfg.stages)
}

func (s *EnrichService) SetBreakerStateChangeHook(registry interface {
	SetHealthy(name string, healthy bool)
	SetUnhealthy(name string, err error)
}) {
	pluginName := s.name
	providerName := string(s.provCfg.Scheme)
	s.breaker.OnStateChange = func(ev circuit.StateChangeEvent) {
		switch ev.To {
		case circuit.StateOpen:
			slog.Warn("enrich: circuit breaker opened — LLM provider unhealthy",
				"plugin", pluginName,
				"provider", providerName,
				"failure_count", ev.FailureCount,
				"state", "open",
			)
			registry.SetUnhealthy(pluginName, fmt.Errorf("circuit breaker open after %d consecutive failures", ev.FailureCount))
		case circuit.StateClosed:
			slog.Info("enrich: circuit breaker recovered — LLM provider healthy",
				"plugin", pluginName,
				"provider", providerName,
				"failure_count", ev.FailureCount,
				"state", "closed",
				"outage_duration", ev.OutageDuration.Round(time.Second).String(),
			)
			registry.SetHealthy(pluginName, true)
		}
	}
	s.mu.Lock()
	mgr := s.manager
	s.mu.Unlock()
	if mgr != nil {
		mgr.AddStateListener(func(ev provider.StateChangeEvent) {
			if ev.To == provider.StateHealthy {
				registry.SetHealthy(pluginName, true)
				return
			}
			registry.SetUnhealthy(pluginName, &provider.StateError{
				Name:       pluginName,
				State:      ev.To,
				StatusCode: ev.StatusCode,
				Reason:     ev.Reason,
			})
		})
	}
}

func (s *EnrichService) Enrich(ctx context.Context, eng *storage.Engram, stages plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, fmt.Errorf("enrich service is closed")
	}
	mgr := s.manager
	s.mu.Unlock()

	if eng == nil {
		return nil, fmt.Errorf("enrich: nil engram")
	}

	var epoch provider.AdmissionEpoch
	runCtx := ctx
	if mgr != nil {
		var cancel context.CancelFunc
		var admitErr error
		epoch, runCtx, cancel, admitErr = mgr.Admit(ctx)
		if admitErr != nil {
			return nil, admitErr
		}
		defer cancel()
	}

	rt := s.runtime.Load()
	if rt == nil || rt.pipeline == nil {
		return nil, fmt.Errorf("enrich service not initialized")
	}
	if rt.pipeline.stagesFor(eng, stages) == 0 {
		return nil, ErrNothingToEnrich
	}
	admissionGen, err := s.waitForProvider(runCtx)
	if err != nil {
		return nil, err
	}

	var result *plugin.EnrichmentResult
	if mgr != nil || s.breaker == nil {
		result, err = rt.pipeline.Run(runCtx, eng, stages)
	} else {
		err = s.breaker.DoIgnoring(func() error {
			var runErr error
			result, runErr = rt.pipeline.Run(runCtx, eng, stages)
			return runErr
		}, ignoreProviderOutcome)
	}
	s.recordProviderOutcome(err, admissionGen)
	if mgr != nil && err != nil {
		if topErr, cls, ok := provider.SelectHighestPriorityProviderError(err); ok {
			if cls.Class == provider.ErrorClassOperatorAction ||
				cls.Class == provider.ErrorClassRateLimited ||
				(cls.Class == provider.ErrorClassTransient && !errors.Is(ctx.Err(), context.Canceled)) {
				outcome := mgr.ObserveItemError(runCtx, epoch, eng.ID.String(), topErr)
				err = provider.MarkObserved(mgr, outcome, err)
			}
		}
	}
	return result, err
}

func ignoreProviderOutcome(err error) bool {
	return errors.Is(err, ErrNothingToEnrich) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (s *EnrichService) waitForProvider(ctx context.Context) (uint64, error) {
	for {
		s.backpressureMu.Lock()
		now := s.now()
		wait := s.retryNotBefore.Sub(now)
		generation := s.backpressureGen
		s.backpressureMu.Unlock()
		if wait <= 0 {
			return generation, nil
		}
		if err := s.wait(ctx, wait); err != nil {
			return 0, err
		}
	}
}

func findRetryableProviderError(err error) *plugin.ProviderError {
	if err == nil {
		return nil
	}
	var best *plugin.ProviderError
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
		var pe *plugin.ProviderError
		if errors.As(cur, &pe) && pe.Retryable {
			if best == nil || (pe.HasRetryAfter && (!best.HasRetryAfter || pe.RetryAfter > best.RetryAfter)) {
				best = pe
			}
		}
	}
	walk(err)
	return best
}

func (s *EnrichService) recordProviderOutcome(err error, admissionGen uint64) {
	if err == nil {
		s.backpressureMu.Lock()
		if admissionGen == s.backpressureGen {
			s.retryableFailures = 0
			s.retryNotBefore = time.Time{}
		}
		s.backpressureMu.Unlock()
		return
	}

	providerErr := findRetryableProviderError(err)
	if providerErr == nil {
		return
	}

	s.backpressureMu.Lock()
	defer s.backpressureMu.Unlock()
	s.backpressureGen++
	s.retryableFailures++
	delay := time.Duration(0)
	if providerErr.HasRetryAfter && providerErr.RetryAfter > 0 {
		delay = providerErr.RetryAfter
	} else {
		delay = exponentialProviderBackoff(s.retryableFailures)
		delay = s.jitter(delay)
		if delay > providerBackoffMax {
			delay = providerBackoffMax
		}
	}
	until := s.now().Add(delay)
	if until.After(s.retryNotBefore) {
		s.retryNotBefore = until
	}
}

func exponentialProviderBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	shift := attempt - 1
	if shift > 6 {
		shift = 6
	}
	delay := providerBackoffMin * time.Duration(1<<shift)
	if delay > providerBackoffMax {
		return providerBackoffMax
	}
	return delay
}

func addBackoffJitter(delay time.Duration) time.Duration {
	return delay + time.Duration(rand.Float64()*0.25*float64(delay))
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *EnrichService) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *EnrichService) wait(ctx context.Context, delay time.Duration) error {
	if s.waitFn != nil {
		return s.waitFn(ctx, delay)
	}
	return waitContext(ctx, delay)
}

func (s *EnrichService) jitter(delay time.Duration) time.Duration {
	if s.jitterFn != nil {
		return s.jitterFn(delay)
	}
	return addBackoffJitter(delay)
}

func (s *EnrichService) LLMStats() llmstats.Snapshot {
	return s.stats.Snapshot()
}

func (s *EnrichService) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	mgr := s.manager
	s.mu.Unlock()

	if mgr != nil {
		mgr.Stop()
	}
	if rt := s.runtime.Load(); rt != nil && rt.provider != nil {
		return rt.provider.Close()
	}
	return nil
}

func (s *EnrichService) createRateLimiter(scheme plugin.ProviderScheme) *TokenBucketLimiter {
	switch scheme {
	case plugin.SchemeOllama:
		return NewTokenBucketLimiter(1000.0, 1000.0)
	case plugin.SchemeOpenAI:
		return NewTokenBucketLimiter(10.0, 10.0)
	case plugin.SchemeAnthropic:
		return NewTokenBucketLimiter(8.0, 8.0)
	case plugin.SchemeGoogle:
		return NewTokenBucketLimiter(10.0, 10.0)
	default:
		return NewTokenBucketLimiter(5.0, 5.0)
	}
}
