package embed

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/embedlane"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
)

type captureHandler struct {
	mu      sync.Mutex
	records []string
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Level.String()+": "+r.Message)
	h.mu.Unlock()
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) hasWarning() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if strings.HasPrefix(r, "WARN:") {
			return true
		}
	}
	return false
}

func TestFinishProbe_FourWayClassification(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		wantClass   provider.ErrorClass
		wantAuthMsg bool
	}{
		{"401 unauthorized", http.StatusUnauthorized, provider.ErrorClassOperatorAction, true},
		{"403 forbidden", http.StatusForbidden, provider.ErrorClassOperatorAction, true},
		{"402 payment required", http.StatusPaymentRequired, provider.ErrorClassOperatorAction, false},
		{"404 model missing", http.StatusNotFound, provider.ErrorClassOperatorAction, false},
		{"429 rate limited", http.StatusTooManyRequests, provider.ErrorClassRateLimited, false},
		{"503 unavailable", http.StatusServiceUnavailable, provider.ErrorClassTransient, false},
		{"500 internal error", http.StatusInternalServerError, provider.ErrorClassTransient, false},
		{"408 timeout", http.StatusRequestTimeout, provider.ErrorClassTransient, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"upstream failure"}`))
			}))
			defer srv.Close()

			p := &OpenAIProvider{}
			defer p.Close()
			_, err := p.Init(context.Background(), ProviderHTTPConfig{
				BaseURL: srv.URL,
				Model:   "text-embedding-3-small",
				APIKey:  "test-api-key",
			})
			if err == nil {
				t.Fatalf("expected error for HTTP %d", tc.status)
			}
			cls := provider.ClassifyProbeError(err)
			if cls.Class != tc.wantClass {
				t.Fatalf("HTTP %d classified as %v, want %v (err=%v)", tc.status, cls.Class, tc.wantClass, err)
			}
			isAuthMsg := strings.Contains(err.Error(), "API authentication failed")
			if isAuthMsg != tc.wantAuthMsg {
				t.Fatalf("HTTP %d auth message=%v, want %v (err=%v)", tc.status, isAuthMsg, tc.wantAuthMsg, err)
			}
		})
	}
}

func TestEmbedService_2560DimAcceptedWithoutWarning(t *testing.T) {
	vec := make([]float32, 2560)
	vec[0] = 1.0
	payload, err := json.Marshal(map[string]any{
		"data": []map[string]any{
			{"embedding": vec, "index": 0},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	h := &captureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	defer slog.SetDefault(prev)

	svc, err := NewEmbedService("openai://qwen3-embedding-4b?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	if err := svc.Init(context.Background(), plugin.PluginConfig{APIKey: "test-key"}); err != nil {
		t.Fatalf("Init 2560-dim failed: %v", err)
	}
	if svc.Dimension() != 2560 {
		t.Fatalf("dim = %d, want 2560", svc.Dimension())
	}
	if h.hasWarning() {
		t.Fatalf("unexpected WARN logged for valid 2560-dim model: %v", h.records)
	}
}

func TestValidateEmbeddingVectorAndBounds(t *testing.T) {
	if err := ValidateDimension(0); err == nil {
		t.Error("expected error for dim=0")
	}
	if err := ValidateDimension(MaxEmbedDim + 1); err == nil {
		t.Error("expected error for dim=65536")
	}
	if err := ValidateDimension(2560); err != nil {
		t.Errorf("2560 dim should be valid: %v", err)
	}
	if err := ValidateDimension(MaxEmbedDim); err != nil {
		t.Errorf("65535 dim should be valid: %v", err)
	}
	if err := ValidateEmbeddingVector([]float32{0, 0, 0}); err == nil {
		t.Error("expected error for all-zero vector")
	}
	if err := ValidateEmbeddingVector([]float32{float32(math.NaN()), 1}); err == nil {
		t.Error("expected error for NaN vector")
	}
	if err := ValidateEmbeddingVector([]float32{float32(math.Inf(1)), 1}); err == nil {
		t.Error("expected error for +Inf vector")
	}
	if _, err := CheckedFlatLen(math.MaxInt/2, 4); err == nil {
		t.Error("expected overflow error from CheckedFlatLen")
	}
}

func TestOllamaProvider_NonZeroTimeoutAndStrictContextBound(t *testing.T) {
	block := make(chan struct{})
	defer close(block)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/api/embed" {
			var req ollamaBatchEmbedRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.Input) == 1 && req.Input[0] == dimensionProbe {
				_, _ = w.Write([]byte(`{"embeddings":[[1,0,0]]}`))
				return
			}
			select {
			case <-block:
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	p := &OllamaProvider{}
	if _, err := p.Init(context.Background(), ProviderHTTPConfig{BaseURL: srv.URL, Model: "nomic"}); err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if p.client.Timeout <= 0 {
		t.Fatalf("Ollama HTTP client Timeout = %v, want > 0", p.client.Timeout)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.EmbedBatch(ctx, []string{"hung query"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error on hung Ollama request")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("hung Ollama call took %v, want bounded by 60ms ctx", elapsed)
	}
}

func TestEmbedService_InitSupervised_BootFailurePromotesLive(t *testing.T) {
	var up atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.6,0.8],"index":0}]}`))
	}))
	defer srv.Close()

	svc, err := NewEmbedService("openai://text-embedding-3-small?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	mgr, initErr := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "test-key"}, nil, nil)
	if initErr == nil {
		t.Fatal("expected initial boot probe error while server returns 503")
	}
	if mgr == nil {
		t.Fatal("expected non-nil provider.Manager on transient boot failure")
	}
	if mgr.State() != provider.StateDegradedTransient {
		t.Fatalf("initial state = %v, want degraded_transient", mgr.State())
	}

	if _, err := svc.Embed(context.Background(), []string{"hello"}); !provider.IsStateError(err) {
		t.Fatalf("Embed while degraded = %v, want StateError", err)
	}

	up.Store(true)
	if err := mgr.Probe(context.Background()); err != nil {
		t.Fatalf("recovery Probe failed: %v", err)
	}
	if mgr.State() != provider.StateHealthy {
		t.Fatalf("state after recovery = %v, want healthy", mgr.State())
	}
	if svc.Dimension() != 2 {
		t.Fatalf("dim after live promotion = %d, want 2", svc.Dimension())
	}
	vecs, err := svc.Embed(context.Background(), []string{"hello"})
	if err != nil || len(vecs) != 2 {
		t.Fatalf("Embed after live promotion = (%v, %v), want 2-dim vector", vecs, err)
	}
}

func TestEmbedService_ZeroVectorReturnsErrZeroVector(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if len(req.Input) == 1 && req.Input[0] == dimensionProbe {
			_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0],"index":0}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0,0],"index":0}]}`))
	}))
	defer srv.Close()

	svc, err := NewEmbedService("openai://text-embedding-3-small?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	if err := svc.Init(context.Background(), plugin.PluginConfig{APIKey: "test-key"}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	_, err = svc.Embed(context.Background(), []string{"zero-query"})
	if !errors.Is(err, provider.ErrZeroVector) {
		t.Fatalf("Embed zero vector err = %v, want errors.Is(_, provider.ErrZeroVector)", err)
	}
}

func TestEmbedService_QueryNotStarvedByBackfillRateLimiter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.6,0.8],"index":0}]}`))
	}))
	defer srv.Close()

	p := &OpenAIProvider{}
	if _, err := p.Init(context.Background(), ProviderHTTPConfig{BaseURL: srv.URL, Model: "m", APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	batchLimiter := NewTokenBucketLimiter(0.01, 1)
	queryLimiter := NewTokenBucketLimiter(100, 100)
	if err := batchLimiter.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}

	batcher := NewBatchEmbedder(p, batchLimiter, nil)
	batcher.SetQueryLimiter(queryLimiter)

	qctx, cancel := context.WithTimeout(embedlane.WithQuery(context.Background()), 500*time.Millisecond)
	defer cancel()
	vecs, err := batcher.Embed(qctx, []string{"interactive query"})
	if err != nil || len(vecs) != 2 {
		t.Fatalf("query embed starved by batch limiter: vecs=%v err=%v", vecs, err)
	}

	bctx, bcancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer bcancel()
	if _, err := batcher.Embed(bctx, []string{"backfill item"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("backfill embed should still wait on depleted batch limiter, got err=%v", err)
	}
}

func TestEmbedService_InitSupervised_SkipsStartupProbeOnPersistedPauseOrThrottle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		persisted provider.PersistedState
		wantState provider.State
	}{
		{
			name: "persisted 402 pause",
			persisted: provider.PersistedState{
				State:      provider.StatePausedOperatorAction,
				StatusCode: http.StatusPaymentRequired,
				Reason:     "HTTP 402 operator action required",
			},
			wantState: provider.StatePausedOperatorAction,
		},
		{
			name: "persisted unexpired 429 throttle",
			persisted: provider.PersistedState{
				State:          provider.StateThrottled,
				StatusCode:     http.StatusTooManyRequests,
				Reason:         "HTTP 429 rate limited",
				RetryNotBefore: time.Now().Add(time.Minute),
			},
			wantState: provider.StateThrottled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0],"index":0}]}`))
			}))
			defer srv.Close()

			store := provider.NewMemoryStateStore()
			backend := provider.BackendID{
				Endpoint:      srv.URL,
				CredentialRef: provider.CredentialRef("test-key"),
				Model:         "text-embedding-3-small",
				Purpose:       "embed",
			}
			if err := store.Save(backend, tc.persisted); err != nil {
				t.Fatal(err)
			}

			svc, err := NewEmbedService("openai://text-embedding-3-small?base_url=" + srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			svc.SetStateStore(store)

			mgr, initErr := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "test-key"}, nil, nil)
			if !provider.IsStateError(initErr) {
				t.Fatalf("initErr = %v, want StateError", initErr)
			}
			if mgr == nil || mgr.State() != tc.wantState {
				t.Fatalf("state = %v, want %v", mgr.State(), tc.wantState)
			}
			if hits.Load() != 0 {
				t.Fatalf("startup made %d HTTP requests despite persisted state, want 0", hits.Load())
			}
		})
	}
}

func TestEmbedService_ConcurrentEmbedAndRecoveryProbeRaceFree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.6,0.8],"index":0}]}`))
	}))
	defer srv.Close()

	svc, err := NewEmbedService("openai://text-embedding-3-small?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "test-key"}, nil, nil)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_, _ = svc.Embed(context.Background(), []string{"hello"})
				_ = svc.Dimension()
				_ = svc.MaxBatchSize()
			}
		}()
	}
	for i := 0; i < 10; i++ {
		if err := mgr.Probe(context.Background()); err != nil {
			t.Fatalf("Probe %d: %v", i, err)
		}
	}
	wg.Wait()
	if svc.Dimension() != 2 {
		t.Fatalf("dim = %d, want 2", svc.Dimension())
	}
}

type fixedEmbedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fixedEmbedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedEmbedClock) NewTimer(d time.Duration) provider.Timer {
	return provider.SystemClock().NewTimer(d)
}

func (c *fixedEmbedClock) After(d time.Duration) <-chan time.Time {
	return provider.SystemClock().After(d)
}

func TestRetroactiveEmbed_SingleHeaderless429AdvancesBackoffOnce(t *testing.T) {
	var itemCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Input) == 1 && req.Input[0] == dimensionProbe {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"embedding":[0.6,0.8],"index":0}]}`))
			return
		}
		itemCalls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer srv.Close()

	clk := &fixedEmbedClock{now: time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)}
	svc, err := NewEmbedService("openai://text-embedding-3-small?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	ctx := context.Background()
	mgr, err := svc.InitSupervised(ctx, plugin.PluginConfig{APIKey: "sk-r6-5-embed"}, nil, clk)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}
	if got := mgr.Generation(); got != 1 {
		t.Fatalf("initial generation = %d, want 1", got)
	}

	db, err := pebble.Open("r6-5-embed-worker-429", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 64})
	defer store.Close()

	ws := store.ResolveVaultPrefix("r6-5-embed-vault")
	if _, err := store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "embed-429-once",
		Content: "single headerless 429",
	}); err != nil {
		t.Fatal(err)
	}

	reg := hnswpkg.NewRegistry(db)
	defer reg.Close()

	rp := plugin.NewRetroactiveProcessor(plugin.NewStoreAdapter(store, reg), svc, plugin.DigestEmbed)
	workerCtx, cancelWorker := context.WithCancel(ctx)
	rp.Start(workerCtx)
	defer func() {
		cancelWorker()
		rp.Stop()
	}()
	rp.Notify()

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rp.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	if got := itemCalls.Load(); got != 1 {
		t.Fatalf("item HTTP requests = %d, want 1", got)
	}
	if mgr.State() != provider.StateThrottled {
		t.Fatalf("manager state = %v, want throttled", mgr.State())
	}
	if got := mgr.Generation(); got != 2 {
		t.Fatalf("manager generation = %d, want 2 (reported once)", got)
	}
	delay := mgr.Status().RetryNotBefore.Sub(clk.Now())
	if delay < time.Second || delay > 1250*time.Millisecond {
		t.Fatalf("step-1 backoff delay = %v, want in [1s, 1.25s]", delay)
	}
}
