package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	plugincfg "github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
)

func TestBuildEmbedder_TransientBootFailurePromotesLiveWithoutModelSubstitution(t *testing.T) {
	clearEmbedEnv(t)
	var up atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"embeddings": [][]float32{{0.6, 0.8}},
		})
	}))
	defer srv.Close()

	cfg := plugincfg.PluginConfig{
		EmbedProvider: "ollama",
		EmbedURL:      "ollama://" + srv.Listener.Addr().String() + "/qwen3-embedding",
	}

	embedder, plug, err := buildEmbedder(context.Background(), cfg, t.TempDir())
	if err != nil {
		t.Fatalf("buildEmbedder failed on transient boot outage: %v", err)
	}
	if plug == nil {
		t.Fatal("configured embedder must remain attached behind supervisor, got nil plugin")
	}
	defer plug.Close()

	if activation.IsNoopEmbedder(embedder) {
		t.Fatal("must not permanently bind NoopEmbedder when configured provider is transiently unreachable")
	}
	if plug.Name() != "embed-ollama" {
		t.Fatalf("plugin name = %q, want embed-ollama (must never substitute local model)", plug.Name())
	}

	sp, ok := plug.(plugin.SupervisedPlugin)
	if !ok || sp.ProviderManager() == nil {
		t.Fatal("configured embed plugin must expose provider.Manager")
	}
	if got := sp.ProviderManager().State(); got != provider.StateDegradedTransient {
		t.Fatalf("initial supervisor state = %v, want degraded_transient", got)
	}

	reg := plugin.NewRegistry()
	if err := reg.Register(plug); err != nil {
		t.Fatal(err)
	}
	if reg.HasEmbed() {
		t.Fatal("HasEmbed must be false while degraded")
	}

	up.Store(true)
	if err := sp.ProviderManager().Probe(context.Background()); err != nil {
		t.Fatalf("live recovery probe failed: %v", err)
	}
	if !reg.HasEmbed() {
		t.Fatal("HasEmbed must flip to true automatically on live promotion")
	}
	vec, err := embedder.Embed(context.Background(), []string{"hello"})
	if err != nil || len(vec) != 2 {
		t.Fatalf("Embed after live promotion = (%v, %v), want 2-dim vector", vec, err)
	}
}

func TestBuildEnricher_PausedAtBootReportsStatusAndPromotesLive(t *testing.T) {
	t.Setenv("MUNINN_ENRICH_URL", "openai://gpt-4o-mini")
	t.Setenv("MUNINN_ENRICH_API_KEY", "test-key")
	t.Setenv("MUNINN_ANTHROPIC_KEY", "")
	t.Setenv("MUNINN_GOOGLE_KEY", "")

	var funded atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !funded.Load() {
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"summary\":\"promoted\",\"key_points\":[\"ok\"]}"}}]}`))
	}))
	defer srv.Close()
	t.Setenv("MUNINN_OPENAI_URL", srv.URL)

	plug, initErr := buildEnricher(context.Background(), plugincfg.PluginConfig{EnrichMode: "light"})
	if plug == nil || initErr == nil {
		t.Fatalf("expected attached supervised enricher + recorded initErr on boot 402, got plug=%v initErr=%v", plug, initErr)
	}
	defer plug.Close()

	sp, ok := plug.(plugin.SupervisedPlugin)
	if !ok || sp.ProviderManager() == nil {
		t.Fatal("configured enricher must expose provider.Manager")
	}
	if got := sp.ProviderManager().State(); got != provider.StatePausedOperatorAction {
		t.Fatalf("state = %v, want paused_operator_action", got)
	}

	reg := plugin.NewRegistry()
	if err := reg.Register(plug); err != nil {
		t.Fatal(err)
	}
	if reg.HasEnrich() {
		t.Fatal("HasEnrich must be false while paused")
	}

	funded.Store(true)
	if err := sp.ProviderManager().Retry(context.Background()); err != nil {
		t.Fatalf("operator Retry after billing restored failed: %v", err)
	}
	if !reg.HasEnrich() {
		t.Fatal("HasEnrich must flip to true after live recovery")
	}
	res, err := plug.Enrich(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "body"}, plugin.DigestSummarized)
	if err != nil || res == nil || res.Summary != "promoted" {
		t.Fatalf("Enrich after promotion = (%+v, %v)", res, err)
	}
}

type slogCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *slogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *slogCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.records = append(c.records, r.Clone())
	c.mu.Unlock()
	return nil
}
func (c *slogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *slogCapture) WithGroup(string) slog.Handler      { return c }

func (c *slogCapture) countAtOrAbove(lvl slog.Level) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.records {
		if r.Level >= lvl {
			n++
		}
	}
	return n
}

func TestBuildEmbedder_MissingCloudAPIKeyReturnsErrConfigInvalid(t *testing.T) {
	clearEmbedEnv(t)
	cfg := plugincfg.PluginConfig{
		EmbedProvider: "openai",
		EmbedAPIKey:   "",
	}
	_, _, err := buildEmbedder(context.Background(), cfg, t.TempDir())
	if !errors.Is(err, provider.ErrConfigInvalid) {
		t.Fatalf("missing OpenAI API key err = %v, want errors.Is(_, provider.ErrConfigInvalid)", err)
	}
}

func TestBuildEnricher_MissingCloudAPIKeyReturnsErrConfigInvalid(t *testing.T) {
	t.Setenv("MUNINN_ENRICH_URL", "openai://gpt-4o-mini")
	t.Setenv("MUNINN_ENRICH_API_KEY", "")
	t.Setenv("MUNINN_ANTHROPIC_KEY", "")
	t.Setenv("MUNINN_GOOGLE_KEY", "")

	plug, failure := buildEnricher(context.Background(), plugincfg.PluginConfig{})
	if plug != nil || failure == nil || !errors.Is(failure.err, provider.ErrConfigInvalid) {
		t.Fatalf("missing enrich API key = (%v, %+v), want nil plugin and ErrConfigInvalid", plug, failure)
	}
}

func TestSanitizeProviderURLForLog_RedactsAllSchemes(t *testing.T) {
	httpsWithCreds := (&neturl.URL{
		Scheme:   "https",
		User:     neturl.UserPassword("testuser", "redactedval"),
		Host:     "api.example.com",
		Path:     "/v1",
		RawQuery: "api_key=tok123",
		Fragment: "frag",
	}).String()
	ollamaWithCreds := (&neturl.URL{
		Scheme:   "ollama",
		User:     neturl.UserPassword("testuser", "redactedpass"),
		Host:     "localhost:11434",
		Path:     "/llama3",
		RawQuery: "token=abc",
	}).String()
	cases := []struct {
		raw  string
		want string
	}{
		{httpsWithCreds, "https://api.example.com/v1"},
		{ollamaWithCreds, "ollama://localhost:11434/llama3"},
		{"openai://text-embedding-3-small?base_url=https://proxy.example.com?key=xyz", "openai://text-embedding-3-small"},
	}
	for _, tc := range cases {
		got := sanitizeProviderURLForLog(tc.raw)
		if got != tc.want {
			t.Errorf("sanitizeProviderURLForLog(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if strings.Contains(got, "redactedval") || strings.Contains(got, "redactedpass") || strings.Contains(got, "tok123") || strings.Contains(got, "abc") || strings.Contains(got, "xyz") {
			t.Errorf("credential leaked in %q", got)
		}
	}
}

func TestBuildEmbedderAndEnricher_PersistedPauseSkipsStartupProbeAcrossRestart(t *testing.T) {
	clearEmbedEnv(t)
	var embedHits, enrichHits atomic.Int32

	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		embedHits.Add(1)
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	defer embedSrv.Close()

	enrichSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		enrichHits.Add(1)
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	defer enrichSrv.Close()

	db, err := storage.OpenPebble(t.TempDir()+"/db", storage.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stateStore := provider.NewPebbleStateStore(db)

	embedCfg := plugincfg.PluginConfig{
		EmbedProvider: "openai",
		EmbedURL:      embedSrv.URL,
		EmbedAPIKey:   "sk-restart-embed-key",
	}
	_, plug1, err := buildEmbedderWithStateStore(context.Background(), embedCfg, t.TempDir(), stateStore)
	if err != nil || plug1 == nil {
		t.Fatalf("first boot embedder = (%v, %v)", plug1, err)
	}
	_ = plug1.Close()

	t.Setenv("MUNINN_ENRICH_URL", "openai://gpt-4o-mini?base_url="+enrichSrv.URL)
	t.Setenv("MUNINN_ENRICH_API_KEY", "sk-restart-enrich-key")
	t.Setenv("MUNINN_OPENAI_URL", "")
	enrich1, _ := buildEnricherWithStateStore(context.Background(), plugincfg.PluginConfig{EnrichMode: "light"}, stateStore)
	if enrich1 == nil {
		t.Fatal("first boot enricher returned nil")
	}
	_ = enrich1.Close()

	if embedHits.Load() != 1 || enrichHits.Load() != 1 {
		t.Fatalf("first boot hits = (embed=%d, enrich=%d), want (1, 1)", embedHits.Load(), enrichHits.Load())
	}

	_, plug2, err := buildEmbedderWithStateStore(context.Background(), embedCfg, t.TempDir(), stateStore)
	if err != nil || plug2 == nil {
		t.Fatalf("second boot embedder = (%v, %v)", plug2, err)
	}
	defer plug2.Close()
	enrich2, _ := buildEnricherWithStateStore(context.Background(), plugincfg.PluginConfig{EnrichMode: "light"}, stateStore)
	if enrich2 == nil {
		t.Fatal("second boot enricher returned nil")
	}
	defer enrich2.Close()

	if embedHits.Load() != 1 || enrichHits.Load() != 1 {
		t.Fatalf("restart sent startup probe despite persisted 402 pause: hits=(embed=%d, enrich=%d), want (1, 1)", embedHits.Load(), enrichHits.Load())
	}
}

func TestBuildEmbedder_Startup401EmitsSingleErrorLog(t *testing.T) {
	clearEmbedEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	cap := &slogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(cap))
	defer slog.SetDefault(prev)

	cfg := plugincfg.PluginConfig{
		EmbedProvider: "openai",
		EmbedURL:      srv.URL,
		EmbedAPIKey:   "bad-key",
	}
	_, plug, err := buildEmbedder(context.Background(), cfg, t.TempDir())
	if err != nil || plug == nil {
		t.Fatalf("buildEmbedder = (%v, %v)", plug, err)
	}
	defer plug.Close()

	if got := cap.countAtOrAbove(slog.LevelError); got != 1 {
		t.Fatalf("startup 401 emitted %d ERROR logs, want exactly 1", got)
	}
}

func TestBuildEmbedderAndEnricher_InvalidLocalConfigReturnsErrConfigInvalid(t *testing.T) {
	t.Run("invalid saved OpenAI embed URL", func(t *testing.T) {
		clearEmbedEnv(t)
		t.Setenv("MUNINN_LOCAL_EMBED", "0")
		cfg := plugincfg.PluginConfig{
			EmbedProvider: "openai",
			EmbedURL:      "ftp://localhost:8080",
			EmbedAPIKey:   "sk-test",
		}
		_, _, err := buildEmbedder(context.Background(), cfg, t.TempDir())
		if !errors.Is(err, provider.ErrConfigInvalid) {
			t.Fatalf("invalid saved OpenAI embed URL err = %v, want ErrConfigInvalid", err)
		}
	})

	t.Run("invalid MUNINN_OPENAI_URL override with OpenAI embedder", func(t *testing.T) {
		clearEmbedEnv(t)
		t.Setenv("MUNINN_OPENAI_KEY", "sk-test")
		t.Setenv("MUNINN_OPENAI_URL", "ftp://localhost:8080")
		_, _, err := buildEmbedder(context.Background(), plugincfg.PluginConfig{}, t.TempDir())
		if !errors.Is(err, provider.ErrConfigInvalid) {
			t.Fatalf("invalid MUNINN_OPENAI_URL err = %v, want ErrConfigInvalid", err)
		}
	})

	t.Run("invalid enrich_mode", func(t *testing.T) {
		t.Setenv("MUNINN_ENRICH_URL", "openai://gpt-4o-mini")
		t.Setenv("MUNINN_ENRICH_API_KEY", "sk-test")
		plug, failure := buildEnricher(context.Background(), plugincfg.PluginConfig{EnrichMode: "typo"})
		if plug != nil || failure == nil || !errors.Is(failure.err, provider.ErrConfigInvalid) {
			t.Fatalf("invalid enrich_mode = (%v, %+v), want nil plugin and ErrConfigInvalid", plug, failure)
		}
	})

	t.Run("malformed enrich URL", func(t *testing.T) {
		t.Setenv("MUNINN_ENRICH_URL", "invalid://bad-provider")
		plug, failure := buildEnricher(context.Background(), plugincfg.PluginConfig{})
		if plug != nil || failure == nil || !errors.Is(failure.err, provider.ErrConfigInvalid) {
			t.Fatalf("malformed enrich URL = (%v, %+v), want nil plugin and ErrConfigInvalid", plug, failure)
		}
	})
}

func TestInitServerProviders_OneSaved402BlocksSiblingSharedAccountStartupProbe(t *testing.T) {
	for _, savedPurpose := range []string{"enrich", "embed"} {
		t.Run("saved_"+savedPurpose+"_402_blocks_both_probes", func(t *testing.T) {
			clearEmbedEnv(t)
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			db, err := storage.OpenPebble(t.TempDir()+"/db", storage.DefaultOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			stateStore := provider.NewPebbleStateStore(db)

			const sharedKey = "sk-shared-account-402"
			model := "gpt-4o-mini"
			if savedPurpose == "embed" {
				model = "text-embedding-3-small"
			}
			if err := stateStore.Save(provider.BackendID{
				Endpoint:      srv.URL,
				CredentialRef: provider.CredentialRef(sharedKey),
				Model:         model,
				Purpose:       savedPurpose,
			}, provider.PersistedState{
				State:      provider.StatePausedOperatorAction,
				StatusCode: http.StatusPaymentRequired,
				Reason:     "openai HTTP 402",
				Generation: 2,
			}); err != nil {
				t.Fatalf("save persisted 402: %v", err)
			}

			t.Setenv("MUNINN_ENRICH_URL", "openai://gpt-4o-mini?base_url="+srv.URL)
			t.Setenv("MUNINN_ENRICH_API_KEY", sharedKey)
			t.Setenv("MUNINN_ANTHROPIC_KEY", "")
			t.Setenv("MUNINN_GOOGLE_KEY", "")
			t.Setenv("MUNINN_OPENAI_URL", "")

			cfg := plugincfg.PluginConfig{
				EmbedProvider: "openai",
				EmbedURL:      srv.URL,
				EmbedAPIKey:   sharedKey,
				EnrichMode:    "light",
			}

			provs, err := initServerProviders(context.Background(), cfg, t.TempDir(), stateStore)
			if err != nil {
				t.Fatalf("initServerProviders: %v", err)
			}
			if provs.embedPlugin != nil {
				defer provs.embedPlugin.Close()
			}
			if provs.enrichPlugin != nil {
				defer provs.enrichPlugin.Close()
			}

			if got := hits.Load(); got != 0 {
				t.Fatalf("startup sent %d probe(s) despite saved 402 on shared account, want 0", got)
			}
			embedMgr := provs.embedPlugin.(plugin.SupervisedPlugin).ProviderManager()
			enrichMgr := provs.enrichPlugin.(plugin.SupervisedPlugin).ProviderManager()
			if embedMgr.State() != provider.StatePausedOperatorAction {
				t.Fatalf("embed manager state = %v, want paused_operator_action", embedMgr.State())
			}
			if enrichMgr.State() != provider.StatePausedOperatorAction {
				t.Fatalf("enrich manager state = %v, want paused_operator_action", enrichMgr.State())
			}
		})
	}
}

func TestInitServerProviders_InvalidLocalConfigFailsStartup(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		cfg  plugincfg.PluginConfig
	}{
		{
			name: "invalid enrich_mode",
			env: map[string]string{
				"MUNINN_LOCAL_EMBED":    "0",
				"MUNINN_ENRICH_URL":     "openai://gpt-4o-mini",
				"MUNINN_ENRICH_API_KEY": "sk-test",
			},
			cfg: plugincfg.PluginConfig{EmbedProvider: "none", EnrichMode: "invalid-mode"},
		},
		{
			name: "malformed MUNINN_ENRICH_URL",
			env: map[string]string{
				"MUNINN_LOCAL_EMBED": "0",
				"MUNINN_ENRICH_URL":  "unknown://model",
			},
			cfg: plugincfg.PluginConfig{EmbedProvider: "none"},
		},
		{
			name: "malformed saved EnrichURL",
			env: map[string]string{
				"MUNINN_LOCAL_EMBED": "0",
			},
			cfg: plugincfg.PluginConfig{EmbedProvider: "none", EnrichURL: "openai://"},
		},
		{
			name: "invalid saved OpenAI embed URL",
			env: map[string]string{
				"MUNINN_LOCAL_EMBED": "0",
			},
			cfg: plugincfg.PluginConfig{EmbedProvider: "openai", EmbedURL: "ftp://bad.example.com", EmbedAPIKey: "sk-test"},
		},
		{
			name: "invalid MUNINN_OPENAI_URL env override",
			env: map[string]string{
				"MUNINN_LOCAL_EMBED": "0",
				"MUNINN_OPENAI_KEY":  "sk-test",
				"MUNINN_OPENAI_URL":  "ftp://bad.example.com",
			},
			cfg: plugincfg.PluginConfig{},
		},
		{
			name: "malformed percent-escape in saved OpenAI embed base_url",
			env: map[string]string{
				"MUNINN_LOCAL_EMBED": "0",
			},
			cfg: plugincfg.PluginConfig{
				EmbedProvider: "openai",
				EmbedURL:      "openai://model?base_url=https://gateway.invalid/%zz",
				EmbedAPIKey:   "sk-test",
			},
		},
		{
			name: "malformed percent-escape in MUNINN_ENRICH_URL base_url",
			env: map[string]string{
				"MUNINN_LOCAL_EMBED":    "0",
				"MUNINN_ENRICH_URL":     "openai://model?base_url=https://gateway.invalid/%zz",
				"MUNINN_ENRICH_API_KEY": "sk-test",
			},
			cfg: plugincfg.PluginConfig{EmbedProvider: "none"},
		},
		{
			name: "malformed percent-escape in MUNINN_OPENAI_URL injected into enrich",
			env: map[string]string{
				"MUNINN_LOCAL_EMBED":    "0",
				"MUNINN_OPENAI_URL":     "openai://model?base_url=https://gateway.invalid/%zz",
				"MUNINN_ENRICH_URL":     "openai://gpt-4o-mini",
				"MUNINN_ENRICH_API_KEY": "sk-test",
			},
			cfg: plugincfg.PluginConfig{EmbedProvider: "none"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEmbedEnv(t)
			t.Setenv("MUNINN_ENRICH_URL", "")
			t.Setenv("MUNINN_ENRICH_API_KEY", "")
			t.Setenv("MUNINN_ANTHROPIC_KEY", "")
			t.Setenv("MUNINN_GOOGLE_KEY", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			provs, err := initServerProviders(context.Background(), tc.cfg, t.TempDir(), nil)
			if provs != nil {
				if provs.embedPlugin != nil {
					_ = provs.embedPlugin.Close()
				}
				if provs.enrichPlugin != nil {
					_ = provs.enrichPlugin.Close()
				}
			}
			if !errors.Is(err, provider.ErrConfigInvalid) {
				t.Fatalf("initServerProviders err = %v, want errors.Is(_, provider.ErrConfigInvalid)", err)
			}
		})
	}
}
