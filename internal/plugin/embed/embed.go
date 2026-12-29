package embed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/plugin/llmstats"
	"github.com/scrypster/muninndb/internal/provider"
)

// Provider is the internal interface for provider HTTP clients.
type Provider interface {
	Name() string
	Init(ctx context.Context, cfg ProviderHTTPConfig) (dimension int, err error)
	EmbedBatch(ctx context.Context, texts []string) ([]float32, error)
	MaxBatchSize() int
	Close() error
}

// ProviderHTTPConfig is the resolved configuration for an HTTP provider.
type ProviderHTTPConfig struct {
	BaseURL string
	Model   string
	APIKey  string
	DataDir string

	LocalModelPath     string
	LocalTokenizerPath string
	LocalPooling       string
	LocalMaxTokens     int
}

type embedRuntime struct {
	provider     Provider
	batcher      *BatchEmbedder
	limiter      *TokenBucketLimiter
	queryLimiter *TokenBucketLimiter
	dim          int
}

// EmbedService implements plugin.EmbedPlugin.
type EmbedService struct {
	runtime         atomic.Pointer[embedRuntime]
	cfg             plugin.PluginConfig
	provCfg         *plugin.ProviderConfig
	name            string
	stats           llmstats.LLMCallStats
	verboseLogsFlag *bool
	manager         *provider.Manager
	stateStore      provider.StateStore
	mu              sync.Mutex
	closed          bool
}

func newEmbedProvider(provCfg *plugin.ProviderConfig) (Provider, error) {
	if provCfg == nil {
		return nil, fmt.Errorf("missing embed provider configuration")
	}
	switch provCfg.Scheme {
	case plugin.SchemeLocal:
		return &LocalProvider{}, nil
	case plugin.SchemeOllama:
		return &OllamaProvider{batchSize: provCfg.BatchSize}, nil
	case plugin.SchemeOpenAI:
		return &OpenAIProvider{}, nil
	case plugin.SchemeVoyage:
		return &VoyageProvider{}, nil
	case plugin.SchemeCohere:
		return &CohereProvider{}, nil
	case plugin.SchemeGoogle:
		return &GoogleProvider{}, nil
	case plugin.SchemeJina:
		return &JinaProvider{}, nil
	case plugin.SchemeMistral:
		return &MistralProvider{}, nil
	default:
		return nil, fmt.Errorf("unsupported embed provider scheme: %q", provCfg.Scheme)
	}
}

// NewEmbedService creates an EmbedService from a parsed provider URL.
func NewEmbedService(providerURL string) (*EmbedService, error) {
	provCfg, err := plugin.ParseProviderURL(providerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse provider URL: %w", err)
	}
	prov, err := newEmbedProvider(provCfg)
	if err != nil {
		return nil, err
	}

	es := &EmbedService{
		provCfg: provCfg,
		name:    fmt.Sprintf("embed-%s", provCfg.Scheme),
	}
	es.runtime.Store(&embedRuntime{provider: prov})
	return es, nil
}

func (s *EmbedService) SetStateStore(store provider.StateStore) {
	s.mu.Lock()
	s.stateStore = store
	s.mu.Unlock()
}

func (s *EmbedService) Name() string {
	return s.name
}

func (s *EmbedService) Model() string {
	if s.provCfg == nil {
		return ""
	}
	return s.provCfg.Model
}

func (s *EmbedService) Tier() plugin.PluginTier {
	return plugin.TierEmbed
}

func (s *EmbedService) Init(ctx context.Context, cfg plugin.PluginConfig) error {
	return s.initAndPublish(ctx, cfg)
}

func (s *EmbedService) initAndPublish(ctx context.Context, cfg plugin.PluginConfig) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fmt.Errorf("embed service is closed")
	}
	provCfg := s.provCfg
	verboseFlag := s.verboseLogsFlag
	s.mu.Unlock()

	provHTTPCfg := ProviderHTTPConfig{
		BaseURL:            provCfg.BaseURL,
		Model:              provCfg.Model,
		APIKey:             cfg.APIKey,
		DataDir:            cfg.DataDir,
		LocalModelPath:     cfg.LocalModelPath,
		LocalTokenizerPath: cfg.LocalTokenizerPath,
		LocalPooling:       cfg.LocalPooling,
		LocalMaxTokens:     cfg.LocalMaxTokens,
	}

	slog.Info("initializing embed provider",
		"name", s.name,
		"base_url", provider.RedactEndpoint(provHTTPCfg.BaseURL),
		"model", provHTTPCfg.Model,
	)

	freshProv, err := newEmbedProvider(provCfg)
	if err != nil {
		return fmt.Errorf("provider init failed: %w", err)
	}

	dim, err := freshProv.Init(ctx, provHTTPCfg)
	if err != nil {
		_ = freshProv.Close()
		return fmt.Errorf("provider init failed: %w", err)
	}
	if err := ValidateDimension(dim); err != nil {
		_ = freshProv.Close()
		return fmt.Errorf("provider init failed: %w", err)
	}

	batchLimiter := s.createRateLimiter(provCfg.Scheme, cfg.Options)
	queryLimiter := s.createRateLimiter(provCfg.Scheme, cfg.Options)
	batcher := NewBatchEmbedder(freshProv, batchLimiter, &s.stats)
	batcher.SetQueryLimiter(queryLimiter)
	batcher.SetVerboseLogs(verboseFlag)

	rt := &embedRuntime{
		provider:     freshProv,
		batcher:      batcher,
		limiter:      batchLimiter,
		queryLimiter: queryLimiter,
		dim:          dim,
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = freshProv.Close()
		return fmt.Errorf("embed service is closed")
	}
	if s.verboseLogsFlag != verboseFlag {
		rt.batcher.SetVerboseLogs(s.verboseLogsFlag)
	}
	prev := s.runtime.Swap(rt)
	s.cfg = cfg
	s.mu.Unlock()

	if prev != nil && prev.provider != nil && prev.provider != freshProv {
		_ = prev.provider.Close()
	}

	slog.Info("embed provider initialized",
		"name", s.name,
		"dimension", dim,
		"max_batch_size", freshProv.MaxBatchSize(),
	)

	return nil
}

func (s *EmbedService) PrepareSupervised(cfg plugin.PluginConfig, accounts *provider.AccountCoordinator, clk provider.Clock) (*provider.Manager, error) {
	if s.provCfg != nil && s.provCfg.Scheme != plugin.SchemeLocal && s.provCfg.Scheme != plugin.SchemeOllama && cfg.APIKey == "" {
		return nil, fmt.Errorf("%w: API authentication failed — check MUNINNDB_EMBED_API_KEY", provider.ErrConfigInvalid)
	}

	backend := provider.BackendID{
		Endpoint:      s.provCfg.BaseURL,
		CredentialRef: provider.CredentialRef(cfg.APIKey),
		Model:         s.provCfg.Model,
		Purpose:       "embed",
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
		Accounts:     accounts,
		StateStore:   stateStore,
		Probe: func(pctx context.Context) error {
			return s.initAndPublish(pctx, cfg)
		},
		Canary: func(cctx context.Context) error {
			return s.probeCanary(cctx)
		},
	})

	s.mu.Lock()
	s.manager = mgr
	s.mu.Unlock()
	return mgr, nil
}

func (s *EmbedService) RunStartupProbe(ctx context.Context) error {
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

func (s *EmbedService) InitSupervised(ctx context.Context, cfg plugin.PluginConfig, accounts *provider.AccountCoordinator, clk provider.Clock) (*provider.Manager, error) {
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

func (s *EmbedService) probeCanary(ctx context.Context) error {
	s.mu.Lock()
	closed := s.closed
	cfg := s.cfg
	s.mu.Unlock()
	if closed {
		return fmt.Errorf("embed service is closed")
	}
	rt := s.runtime.Load()
	if rt == nil || rt.batcher == nil {
		return s.initAndPublish(ctx, cfg)
	}
	_, err := rt.batcher.Embed(ctx, []string{"ok"})
	return err
}

func (s *EmbedService) ProviderManager() *provider.Manager {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.manager
}

func (s *EmbedService) Embed(ctx context.Context, texts []string) ([]float32, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, fmt.Errorf("embed service is closed")
	}
	mgr := s.manager
	s.mu.Unlock()

	if mgr != nil {
		epoch, runCtx, cancel, err := mgr.Admit(ctx)
		if err != nil {
			return nil, err
		}
		defer cancel()
		rt := s.runtime.Load()
		if rt == nil || rt.batcher == nil {
			return nil, fmt.Errorf("embed service not initialized")
		}
		vecs, err := rt.batcher.Embed(runCtx, texts)
		if err != nil {
			cls := provider.ClassifyError(err)
			if cls.Class == provider.ErrorClassOperatorAction || cls.Class == provider.ErrorClassRateLimited {
				outcome := mgr.ObserveItemError(runCtx, epoch, "", err)
				err = provider.MarkObserved(mgr, outcome, err)
			}
			return nil, err
		}
		return vecs, nil
	}

	rt := s.runtime.Load()
	if rt == nil || rt.batcher == nil {
		return nil, fmt.Errorf("embed service not initialized")
	}
	return rt.batcher.Embed(ctx, texts)
}

func (s *EmbedService) Dimension() int {
	if rt := s.runtime.Load(); rt != nil {
		return rt.dim
	}
	return 0
}

func (s *EmbedService) MaxBatchSize() int {
	if rt := s.runtime.Load(); rt != nil && rt.provider != nil {
		return rt.provider.MaxBatchSize()
	}
	return 0
}

func (s *EmbedService) LLMStats() llmstats.Snapshot {
	return s.stats.Snapshot()
}

func (s *EmbedService) SetVerboseLogs(flag *bool) {
	s.mu.Lock()
	s.verboseLogsFlag = flag
	s.mu.Unlock()
	if rt := s.runtime.Load(); rt != nil && rt.batcher != nil {
		rt.batcher.SetVerboseLogs(flag)
	}
}

func (s *EmbedService) SetServerConfig(cfg *config.PluginConfig) {
	s.mu.Lock()
	if cfg != nil {
		s.verboseLogsFlag = cfg.LLMVerboseLogs
	}
	flag := s.verboseLogsFlag
	s.mu.Unlock()
	if rt := s.runtime.Load(); rt != nil && rt.batcher != nil {
		rt.batcher.SetVerboseLogs(flag)
	}
}

func (s *EmbedService) Close() error {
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

	rt := s.runtime.Load()
	if rt != nil && rt.provider != nil {
		if err := rt.provider.Close(); err != nil {
			slog.Error("error closing embed provider", "error", err)
			return err
		}
	}
	return nil
}

func (s *EmbedService) HardwareAccelerated() bool {
	if rt := s.runtime.Load(); rt != nil && rt.provider != nil {
		if h, ok := rt.provider.(plugin.HardwareAwarePlugin); ok {
			return h.HardwareAccelerated()
		}
	}
	return false
}

func (s *EmbedService) createRateLimiter(scheme plugin.ProviderScheme, options map[string]string) *TokenBucketLimiter {
	if scheme == plugin.SchemeOllama || scheme == plugin.SchemeLocal {
		return nil
	}

	var ratePerSec float64
	switch scheme {
	case plugin.SchemeOpenAI:
		ratePerSec = 50.0
	case plugin.SchemeVoyage:
		ratePerSec = 5.0
	case plugin.SchemeCohere:
		ratePerSec = 16.0
	case plugin.SchemeGoogle:
		ratePerSec = 25.0
	case plugin.SchemeJina:
		ratePerSec = 8.0
	case plugin.SchemeMistral:
		ratePerSec = 10.0
	default:
		ratePerSec = 10.0
	}

	if options != nil {
		if customRate, ok := options["rate_per_sec"]; ok {
			if parsedRate, err := time.ParseDuration(customRate); err == nil {
				ratePerSec = parsedRate.Seconds()
			}
		}
	}

	return NewTokenBucketLimiter(ratePerSec, ratePerSec*10)
}
