package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/scrypster/muninndb/internal/audit"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/backup"
	"github.com/scrypster/muninndb/internal/cognitive"
	plugincfg "github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/index/fts"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/logging"
	"github.com/scrypster/muninndb/internal/mcp"
	"github.com/scrypster/muninndb/internal/metrics"
	"github.com/scrypster/muninndb/internal/metrics/latency"
	"github.com/scrypster/muninndb/internal/plugin"
	embedpkg "github.com/scrypster/muninndb/internal/plugin/embed"
	enrichpkg "github.com/scrypster/muninndb/internal/plugin/enrich"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/replication"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/migrate"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/tlsutil"
	grpcpkg "github.com/scrypster/muninndb/internal/transport/grpc"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/transport/rest"
	"github.com/scrypster/muninndb/internal/ui"
	"github.com/scrypster/muninndb/internal/wal"
	"github.com/scrypster/muninndb/internal/writetwin"
	webui "github.com/scrypster/muninndb/web"
)

const defaultMCPPort = "8750"
const defaultRESTPort = "8475"
const defaultOpenAIEmbedProviderURL = "openai://text-embedding-3-small"

const vaultUpgradeWarning = `
================================================================
NOTICE: Vault access is now fail-closed by default.

This server has existing data, but no vault access policy has
been configured. All vaults now require an API key unless
explicitly set to public.

To allow unauthenticated access to the default vault:

  curl -X POST http://HOST:PORT/api/admin/set-vault-config \
    -H "Content-Type: application/json" \
    -d '{"name":"default","public":true}'

Or generate an API key:

  muninn api-key create --vault default --label mykey

================================================================
`

// resolveEmbedInfo reads env vars and the saved plugin config to determine the
// active embed provider + model without side-effects (no network calls).
// Priority: env vars → plugin_config.json → local bundled → none.
func resolveEmbedInfo(cfg plugincfg.PluginConfig) rest.EmbedInfo {
	openAIOverride := strings.TrimSpace(os.Getenv("MUNINN_OPENAI_URL"))
	openAIOverrideValid := true
	if openAIOverride != "" {
		if _, err := resolveOpenAIEmbedProviderURL(openAIOverride); err != nil {
			openAIOverrideValid = false
		}
	}

	if rawURL := os.Getenv("MUNINN_OLLAMA_URL"); rawURL != "" {
		if provCfg, err := plugin.ParseProviderURL(rawURL); err == nil {
			return rest.EmbedInfo{Provider: "ollama", Model: provCfg.Model}
		}
		return rest.EmbedInfo{Provider: "ollama", Model: ""}
	}
	if os.Getenv("MUNINN_OPENAI_KEY") != "" {
		if openAIOverrideValid {
			if providerURL, err := resolveOpenAIEmbedProviderURL(openAIOverride); err == nil {
				if provCfg, parseErr := plugin.ParseProviderURL(providerURL); parseErr == nil {
					return rest.EmbedInfo{Provider: "openai", Model: provCfg.Model}
				}
			}
			return rest.EmbedInfo{Provider: "openai", Model: "text-embedding-3-small"}
		}
		// Explicit invalid override disables OpenAI so we don't accidentally
		// send traffic to the default OpenAI endpoint.
	}
	if os.Getenv("MUNINN_VOYAGE_KEY") != "" {
		return rest.EmbedInfo{Provider: "voyage", Model: "voyage-3"}
	}
	if os.Getenv("MUNINN_COHERE_KEY") != "" {
		return rest.EmbedInfo{Provider: "cohere", Model: "embed-v4"}
	}
	if os.Getenv("MUNINN_GOOGLE_KEY") != "" {
		return rest.EmbedInfo{Provider: "google", Model: "text-embedding-004"}
	}
	if os.Getenv("MUNINN_JINA_KEY") != "" {
		return rest.EmbedInfo{Provider: "jina", Model: "jina-embeddings-v3"}
	}
	if os.Getenv("MUNINN_MISTRAL_KEY") != "" {
		return rest.EmbedInfo{Provider: "mistral", Model: "mistral-embed"}
	}
	// Saved config fallback (env vars above take precedence).
	switch cfg.EmbedProvider {
	case "ollama":
		if cfg.EmbedURL != "" {
			if provCfg, err := plugin.ParseProviderURL(cfg.EmbedURL); err == nil {
				return rest.EmbedInfo{Provider: "ollama", Model: provCfg.Model}
			}
			return rest.EmbedInfo{Provider: "ollama", Model: ""}
		}
	case "openai":
		if !openAIOverrideValid {
			break
		}
		openaiSource := cfg.EmbedURL
		if openAIOverride != "" {
			openaiSource = openAIOverride
		}
		if providerURL, err := resolveOpenAIEmbedProviderURL(openaiSource); err == nil {
			if provCfg, parseErr := plugin.ParseProviderURL(providerURL); parseErr == nil {
				return rest.EmbedInfo{Provider: "openai", Model: provCfg.Model}
			}
			return rest.EmbedInfo{Provider: "openai", Model: "text-embedding-3-small"}
		}
		// Explicit invalid override in saved config disables OpenAI.
		if strings.TrimSpace(openaiSource) == "" {
			return rest.EmbedInfo{Provider: "openai", Model: "text-embedding-3-small"}
		}
	case "voyage":
		return rest.EmbedInfo{Provider: "voyage", Model: "voyage-3"}
	case "cohere":
		return rest.EmbedInfo{Provider: "cohere", Model: "embed-v4"}
	case "google":
		return rest.EmbedInfo{Provider: "google", Model: "text-embedding-004"}
	case "jina":
		return rest.EmbedInfo{Provider: "jina", Model: "jina-embeddings-v3"}
	case "mistral":
		return rest.EmbedInfo{Provider: "mistral", Model: "mistral-embed"}
	case "local":
		// User-supplied model (#583); the bundled default is reported below.
		if cfg.EmbedModelPath != "" && cfg.EmbedTokenizerPath != "" {
			return rest.EmbedInfo{Provider: "local", Model: filepath.Base(cfg.EmbedModelPath)}
		}
	case "none":
		return rest.EmbedInfo{Provider: "none", Model: ""}
	}
	// Bundled local embedder: on by default. Opt out with MUNINN_LOCAL_EMBED=0.
	if os.Getenv("MUNINN_LOCAL_EMBED") != "0" && embedpkg.LocalAvailable() {
		return rest.EmbedInfo{Provider: "local", Model: "bge-small-en-v1.5"}
	}
	return rest.EmbedInfo{Provider: "none", Model: ""}
}

// resolveEnrichInfo determines the LLM enrichment provider and model from
// env variables and saved plugin config. Order: env vars → saved config.
func resolveEnrichInfo(cfg plugincfg.PluginConfig) rest.EnrichInfo {
	// Env var takes precedence.
	if enrichURL := os.Getenv("MUNINN_ENRICH_URL"); enrichURL != "" {
		if provCfg, err := plugin.ParseProviderURL(enrichURL); err == nil {
			return rest.EnrichInfo{Provider: string(provCfg.Scheme), Model: provCfg.Model}
		}
		return rest.EnrichInfo{Provider: "unknown", Model: ""}
	}
	// Saved config fallback.
	if cfg.EnrichProvider != "" && cfg.EnrichProvider != "none" {
		if cfg.EnrichURL != "" {
			if provCfg, err := plugin.ParseProviderURL(cfg.EnrichURL); err == nil {
				return rest.EnrichInfo{Provider: string(provCfg.Scheme), Model: provCfg.Model}
			}
		}
		return rest.EnrichInfo{Provider: cfg.EnrichProvider, Model: ""}
	}
	return rest.EnrichInfo{}
}

// injectOpenAIBaseURL injects openAIOverride (the value of MUNINN_OPENAI_URL) as
// a base_url query param into an openai:// enrich URL, mirroring how the embed
// provider handles the same env var. No-ops when:
//   - enrichURL is not an openai:// URL
//   - enrichURL already has an explicit base_url param
//   - openAIOverride is empty or resolves to the default api.openai.com
func injectOpenAIBaseURL(enrichURL, openAIOverride string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(enrichURL), "openai://") {
		return enrichURL, nil
	}
	parsed, err := neturl.Parse(enrichURL)
	if err != nil {
		return "", err
	}
	q, err := neturl.ParseQuery(parsed.RawQuery)
	if err != nil {
		return "", fmt.Errorf("invalid openai enrich URL query: %w", err)
	}
	if _, hasBase := q["base_url"]; hasBase {
		return enrichURL, nil
	}
	if openAIOverride == "" {
		return enrichURL, nil
	}
	baseURL := openAIOverride
	if strings.HasPrefix(strings.ToLower(openAIOverride), "openai://") {
		p, err := neturl.Parse(openAIOverride)
		if err != nil {
			return "", fmt.Errorf("invalid MUNINN_OPENAI_URL: %w", err)
		}
		pq, err := neturl.ParseQuery(p.RawQuery)
		if err != nil {
			return "", fmt.Errorf("invalid MUNINN_OPENAI_URL query: %w", err)
		}
		values, hasOverrideBase := pq["base_url"]
		if !hasOverrideBase {
			return enrichURL, nil
		}
		if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
			return "", fmt.Errorf("invalid MUNINN_OPENAI_URL: base_url must be a single non-empty URL")
		}
		baseURL = strings.TrimSpace(values[0])
	}
	q.Set("base_url", baseURL)
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

// resolveOpenAIEmbedProviderURL resolves an OpenAI embed URL override into a
// provider URL that ParseProviderURL can handle. Supports both:
//   - openai://text-embedding-3-small?base_url=http://localhost:8080
//   - http://localhost:8080 (treated as base_url with default model)
func resolveOpenAIEmbedProviderURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultOpenAIEmbedProviderURL, nil
	}
	if strings.HasPrefix(strings.ToLower(raw), "openai://") {
		if _, err := plugin.ParseProviderURL(raw); err != nil {
			return "", err
		}
		return raw, nil
	}
	providerURL := defaultOpenAIEmbedProviderURL + "?base_url=" + neturl.QueryEscape(raw)
	if _, err := plugin.ParseProviderURL(providerURL); err != nil {
		return "", err
	}
	return providerURL, nil
}

func sanitizeProviderURLForLog(providerURL string) string {
	return provider.RedactEndpoint(providerURL)
}

// buildAuditLogger constructs the audit.Logger from env config and data dir.
// Returns nil only if all sinks fail to initialize.
// The file sink is enabled by default (MUNINN_AUDIT_FILE="-" to disable).
func buildAuditLogger(dataDir string) *audit.Logger {
	cfg := audit.ConfigFromEnv(dataDir)
	var sinks []audit.Sink

	if cfg.FilePath != "" {
		fs, err := audit.NewFileSink(cfg.FilePath)
		if err != nil {
			slog.Warn("audit: file sink disabled", "path", cfg.FilePath, "err", err)
		} else {
			sinks = append(sinks, fs)
			slog.Info("audit: writing to file", "path", cfg.FilePath)
		}
	}

	if cfg.Stdout {
		sinks = append(sinks, audit.NewStdoutSink())
		slog.Info("audit: stdout sink enabled")
	}

	if cfg.Syslog {
		ss, err := audit.NewSyslogSink()
		if err != nil {
			slog.Warn("audit: syslog sink disabled", "err", err)
		} else {
			sinks = append(sinks, ss)
			slog.Info("audit: syslog sink enabled")
		}
	}

	if cfg.WebhookURL != "" {
		sinks = append(sinks, audit.NewWebhookSink(cfg.WebhookURL, 0))
		slog.Info("audit: webhook sink enabled", "url", cfg.WebhookURL)
	}

	if len(sinks) == 0 {
		return nil
	}
	return audit.New(audit.Config{BufferSize: cfg.BufferSize}, sinks...)
}

func openAIEmbedLogAttrs(providerURL string) []any {
	provCfg, err := plugin.ParseProviderURL(providerURL)
	if err != nil {
		return []any{"url", sanitizeProviderURLForLog(providerURL)}
	}
	return []any{"model", provCfg.Model, "custom_base_url", provCfg.BaseURL != "https://api.openai.com"}
}

// buildEmbedder constructs an embedder. Priority (highest → lowest):
//  1. Environment variables (MUNINN_OLLAMA_URL, MUNINN_OPENAI_KEY (+ optional MUNINN_OPENAI_URL), MUNINN_VOYAGE_KEY, MUNINN_COHERE_KEY, MUNINN_GOOGLE_KEY, MUNINN_JINA_KEY, MUNINN_MISTRAL_KEY)
//  2. Saved plugin_config.json (cfg parameter)
//  3. Bundled local ONNX model — enabled by default when the binary was built
//     with embedded assets. Disable with MUNINN_LOCAL_EMBED=0.
//  4. Noop
//
// Returns both the activation.Embedder (for query embedding) and the underlying
// plugin.EmbedPlugin (for the RetroactiveProcessor), or nil for the plugin if noop.
func buildEmbedder(ctx context.Context, cfg plugincfg.PluginConfig, dataDir string) (activation.Embedder, plugin.EmbedPlugin, error) {
	return buildEmbedderWithStateStore(ctx, cfg, dataDir, nil)
}

func buildEmbedderWithStateStore(ctx context.Context, cfg plugincfg.PluginConfig, dataDir string, stateStore provider.StateStore) (activation.Embedder, plugin.EmbedPlugin, error) {
	embedder, plug, probe, err := buildEmbedderPrepared(ctx, cfg, dataDir, stateStore, nil)
	if err != nil {
		return nil, nil, err
	}
	if probe != nil {
		if probeErr := probe(ctx); probeErr != nil && errors.Is(probeErr, provider.ErrConfigInvalid) {
			if plug != nil {
				_ = plug.Close()
			}
			return nil, nil, probeErr
		}
	}
	return embedder, plug, nil
}

func buildEmbedderPrepared(ctx context.Context, cfg plugincfg.PluginConfig, dataDir string, stateStore provider.StateStore, accounts *provider.AccountCoordinator) (activation.Embedder, plugin.EmbedPlugin, func(context.Context) error, error) {
	const (
		ollamaURL  = "MUNINN_OLLAMA_URL"
		openaiKey  = "MUNINN_OPENAI_KEY"
		openaiURL  = "MUNINN_OPENAI_URL"
		voyageKey  = "MUNINN_VOYAGE_KEY"
		cohereKey  = "MUNINN_COHERE_KEY"
		googleKey  = "MUNINN_GOOGLE_KEY"
		jinaKey    = "MUNINN_JINA_KEY"
		mistralKey = "MUNINN_MISTRAL_KEY"
		localEmbed = "MUNINN_LOCAL_EMBED"
	)

	openAIEnvOverride := strings.TrimSpace(os.Getenv(openaiURL))
	var openAIEnvOverrideErr error
	if openAIEnvOverride != "" {
		if _, err := resolveOpenAIEmbedProviderURL(openAIEnvOverride); err != nil {
			openAIEnvOverrideErr = err
		}
	}

	// User-supplied local ONNX model configuration (issue #583), validated up
	// front: an explicit misconfiguration fails startup rather than being
	// silently ignored or substituted — the principle #582 established.
	// (The provider re-validates paths/pooling at Init for non-server callers;
	// the checks here are the ones that must fire before the env-provider
	// precedence chain, or that only this layer can see.)
	hasModelPaths := cfg.EmbedModelPath != "" || cfg.EmbedTokenizerPath != ""
	hasUserModelKeys := hasModelPaths || cfg.EmbedPooling != "" || cfg.EmbedMaxTokens != 0 ||
		cfg.EmbedQueryPrefix != "" || cfg.EmbedPassagePrefix != ""
	userLocalModel := hasModelPaths && cfg.EmbedProvider == "local"
	if hasUserModelKeys && cfg.EmbedProvider != "local" {
		slog.Warn("user local model settings (embed_model_path, embed_pooling, prefixes, …) are configured but embed_provider is not \"local\" — they are inactive",
			"embed_provider", cfg.EmbedProvider)
	}
	if hasUserModelKeys && !hasModelPaths && cfg.EmbedProvider == "local" {
		slog.Warn("embed_pooling, embed_max_tokens and prefix settings apply only to a user-supplied model (embed_model_path) — they are inactive for the bundled local model")
	}
	if userLocalModel {
		if cfg.EmbedModelPath == "" || cfg.EmbedTokenizerPath == "" {
			return nil, nil, nil, fmt.Errorf("%w: embed_model_path and embed_tokenizer_path must both be set (got model=%q, tokenizer=%q)", provider.ErrConfigInvalid, cfg.EmbedModelPath, cfg.EmbedTokenizerPath)
		}
		if os.Getenv(localEmbed) == "0" {
			return nil, nil, nil, fmt.Errorf("%w: %s=0 conflicts with the configured user local embed model (embed_model_path) — unset one of them", provider.ErrConfigInvalid, localEmbed)
		}
		// An env provider would silently win over the explicitly configured
		// user model (env precedence) and could quietly embed at the wrong
		// dimension — the exact failure class of #582. Explicit configurations
		// must not fight each other: fail loud.
		for _, v := range []string{ollamaURL, openaiKey, voyageKey, cohereKey, googleKey, jinaKey, mistralKey} {
			if os.Getenv(v) != "" {
				return nil, nil, nil, fmt.Errorf("%w: %s conflicts with the configured user local embed model (embed_model_path) — unset one of them", provider.ErrConfigInvalid, v)
			}
		}
	}

	tryEmbedService := func(providerURL string, pcfg plugin.PluginConfig) *embedpkg.EmbedService {
		logURL := sanitizeProviderURLForLog(providerURL)
		svc, err := embedpkg.NewEmbedService(providerURL)
		if err != nil {
			slog.Warn("embedder service creation failed", "url", logURL, "error", err)
			return nil
		}
		svc.SetServerConfig(&cfg)
		if err := svc.Init(ctx, pcfg); err != nil {
			slog.Warn("embedder init failed, trying next provider", "url", logURL, "error", err)
			_ = svc.Close()
			return nil
		}
		return svc
	}

	prepareSupervisedEmbedService := func(providerURL string, pcfg plugin.PluginConfig, providerLabel string) (*embedpkg.EmbedService, func(context.Context) error, error) {
		logURL := sanitizeProviderURLForLog(providerURL)
		svc, err := embedpkg.NewEmbedService(providerURL)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: embed provider %q URL invalid: %v", provider.ErrConfigInvalid, providerLabel, err)
		}
		if stateStore != nil {
			svc.SetStateStore(stateStore)
		}
		svc.SetServerConfig(&cfg)
		mgr, prepErr := svc.PrepareSupervised(pcfg, accounts, nil)
		if prepErr != nil {
			_ = svc.Close()
			if errors.Is(prepErr, provider.ErrConfigInvalid) {
				return nil, nil, fmt.Errorf("embed provider %q configuration invalid: %w", providerLabel, prepErr)
			}
			return nil, nil, fmt.Errorf("%w: embed provider %q configuration invalid: %v", provider.ErrConfigInvalid, providerLabel, prepErr)
		}
		probeFn := func(probeCtx context.Context) error {
			initErr := svc.RunStartupProbe(probeCtx)
			if initErr != nil {
				if errors.Is(initErr, provider.ErrConfigInvalid) {
					return fmt.Errorf("embed provider %q configuration invalid: %w", providerLabel, initErr)
				}
				if mgr.State() != provider.StatePausedOperatorAction {
					slog.Warn("configured embed provider unreachable at startup, attached behind supervisor (refusing to substitute a different model)",
						"embed_provider", providerLabel, "url", logURL, "state", mgr.State().String(), "error", initErr)
				}
				fmt.Fprintln(os.Stderr, "")
				fmt.Fprintf(os.Stderr, "  ⚠  Configured embed provider %q could not be reached at startup (state=%s).\n", providerLabel, mgr.State().String())
				fmt.Fprintln(os.Stderr, "     Semantic search is DISABLED, not silently switched to a different model —")
				fmt.Fprintln(os.Stderr, "     substituting models would split this vault into incompatible embedding spaces.")
				fmt.Fprintln(os.Stderr, "     The configured backend remains attached and will promote live on recovery.")
				fmt.Fprintln(os.Stderr, "")
			}
			return initErr
		}
		return svc, probeFn, nil
	}

	if url := os.Getenv(ollamaURL); url != "" {
		if err := plugin.ValidateOllamaURL(url); err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %s: %v", provider.ErrConfigInvalid, ollamaURL, err)
		}
		slog.Info("initializing Ollama embedder", "url", sanitizeProviderURLForLog(url))
		svc, probe, err := prepareSupervisedEmbedService(url, plugin.PluginConfig{}, "ollama")
		if err != nil {
			return nil, nil, nil, err
		}
		return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
	}

	if key := os.Getenv(openaiKey); key != "" {
		if openAIEnvOverrideErr != nil {
			return nil, nil, nil, fmt.Errorf("%w: invalid %s: %v", provider.ErrConfigInvalid, openaiURL, openAIEnvOverrideErr)
		}
		openaiProviderURL, err := resolveOpenAIEmbedProviderURL(openAIEnvOverride)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: invalid OpenAI embed URL: %v", provider.ErrConfigInvalid, err)
		}
		slog.Info("initializing OpenAI embedder", openAIEmbedLogAttrs(openaiProviderURL)...)
		svc, probe, err := prepareSupervisedEmbedService(openaiProviderURL, plugin.PluginConfig{APIKey: key}, "openai")
		if err != nil {
			return nil, nil, nil, err
		}
		return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
	}

	if key := os.Getenv(voyageKey); key != "" {
		slog.Info("initializing Voyage embedder")
		svc, probe, err := prepareSupervisedEmbedService("voyage://voyage-3", plugin.PluginConfig{APIKey: key}, "voyage")
		if err != nil {
			return nil, nil, nil, err
		}
		return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
	}

	if key := os.Getenv(cohereKey); key != "" {
		slog.Info("initializing Cohere embedder")
		svc, probe, err := prepareSupervisedEmbedService("cohere://embed-v4", plugin.PluginConfig{APIKey: key}, "cohere")
		if err != nil {
			return nil, nil, nil, err
		}
		return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
	}

	if key := os.Getenv(googleKey); key != "" {
		slog.Info("initializing Google embedder")
		svc, probe, err := prepareSupervisedEmbedService("google://text-embedding-004", plugin.PluginConfig{APIKey: key}, "google")
		if err != nil {
			return nil, nil, nil, err
		}
		return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
	}

	if key := os.Getenv(jinaKey); key != "" {
		slog.Info("initializing Jina embedder")
		svc, probe, err := prepareSupervisedEmbedService("jina://jina-embeddings-v3", plugin.PluginConfig{APIKey: key}, "jina")
		if err != nil {
			return nil, nil, nil, err
		}
		return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
	}

	if key := os.Getenv(mistralKey); key != "" {
		slog.Info("initializing Mistral embedder")
		svc, probe, err := prepareSupervisedEmbedService("mistral://mistral-embed", plugin.PluginConfig{APIKey: key}, "mistral")
		if err != nil {
			return nil, nil, nil, err
		}
		return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
	}

	// explicitExternalProvider is true when the saved config names a specific
	// non-local provider. If that provider fails to initialize below, step 3
	// must not substitute a different embedding model into a vault that may
	// already hold vectors from the configured one — silently mixing
	// dimensions/models is worse than disabling semantic search until the
	// configured provider is reachable again (issue #582).
	explicitExternalProvider := cfg.EmbedProvider != "" && cfg.EmbedProvider != "none" && cfg.EmbedProvider != "local"

	// 2. Saved config fallback
	if cfg.EmbedProvider != "" && cfg.EmbedProvider != "none" {
		switch cfg.EmbedProvider {
		case "local":
			if userLocalModel {
				svc, err := embedpkg.NewEmbedService("local://user-model")
				if err != nil {
					return nil, nil, nil, fmt.Errorf("user local embed model: %w", err)
				}
				slog.Info("initializing user-supplied local ONNX embedder from saved config",
					"model_path", cfg.EmbedModelPath, "tokenizer_path", cfg.EmbedTokenizerPath)
				svc.SetServerConfig(&cfg)
				if err := svc.Init(ctx, plugin.PluginConfig{
					DataDir:            dataDir,
					LocalModelPath:     cfg.EmbedModelPath,
					LocalTokenizerPath: cfg.EmbedTokenizerPath,
					LocalPooling:       cfg.EmbedPooling,
					LocalMaxTokens:     cfg.EmbedMaxTokens,
				}); err != nil {
					_ = svc.Close()
					// Fail loud (#583): an explicitly configured user model never
					// falls back to the bundled one — a broken path, tokenizer, or
					// probe is a deterministic configuration error the operator
					// must fix, unlike a transient provider outage (#582/#585).
					return nil, nil, nil, fmt.Errorf("user-supplied local embed model failed to initialize (refusing to fall back to the bundled model): %w", err)
				}
				// A filename hinting at the e5 family combined with e5-unsuitable
				// settings is the silent-degradation class this feature guards
				// against — warn, since a filename guess is not certain enough
				// to error on.
				if strings.Contains(strings.ToLower(filepath.Base(cfg.EmbedModelPath)), "e5") {
					if cfg.EmbedQueryPrefix == "" && cfg.EmbedPassagePrefix == "" {
						slog.Warn("model filename suggests the e5 family, which requires instruction prefixes for retrieval quality — set embed_query_prefix (e.g. \"query: \") and embed_passage_prefix (e.g. \"passage: \"), or results will look plausible but quietly degraded")
					}
					if cfg.EmbedPooling != "mean" {
						slog.Warn("model filename suggests the e5 family, which is mean-pooled — set embed_pooling to \"mean\", or results will look plausible but quietly degraded",
							"embed_pooling", cfg.EmbedPooling)
					}
				}
				return embedpkg.NewEmbedServiceAdapter(embedpkg.NewPrefixedEmbedPlugin(svc, cfg.EmbedQueryPrefix)),
					embedpkg.NewPrefixedEmbedPlugin(svc, cfg.EmbedPassagePrefix), nil, nil
			}
			if os.Getenv(localEmbed) != "0" && embedpkg.LocalAvailable() {
				slog.Info("initializing bundled local ONNX embedder from saved config", "data_dir", dataDir)
				if svc := tryEmbedService("local://bge-small-en-v1.5", plugin.PluginConfig{DataDir: dataDir}); svc != nil {
					return embedpkg.NewEmbedServiceAdapter(svc), svc, nil, nil
				}
				slog.Warn("bundled local embedder init failed (saved config), falling back")
			}
		case "ollama":
			if err := plugin.ValidateOllamaURL(cfg.EmbedURL); err != nil {
				return nil, nil, nil, fmt.Errorf("%w: embed_url: %v", provider.ErrConfigInvalid, err)
			}
			slog.Info("initializing Ollama embedder from saved config", "url", sanitizeProviderURLForLog(cfg.EmbedURL))
			svc, probe, err := prepareSupervisedEmbedService(cfg.EmbedURL, plugin.PluginConfig{}, "ollama")
			if err != nil {
				return nil, nil, nil, err
			}
			return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
		case "openai":
			if openAIEnvOverrideErr != nil {
				return nil, nil, nil, fmt.Errorf("%w: invalid %s: %v", provider.ErrConfigInvalid, openaiURL, openAIEnvOverrideErr)
			}
			openaiSource := cfg.EmbedURL
			if openAIEnvOverride != "" {
				openaiSource = openAIEnvOverride
			}
			openaiProviderURL, err := resolveOpenAIEmbedProviderURL(openaiSource)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%w: invalid OpenAI embed URL: %v", provider.ErrConfigInvalid, err)
			}
			slog.Info("initializing OpenAI embedder from saved config", openAIEmbedLogAttrs(openaiProviderURL)...)
			svc, probe, err := prepareSupervisedEmbedService(openaiProviderURL, plugin.PluginConfig{APIKey: cfg.EmbedAPIKey}, "openai")
			if err != nil {
				return nil, nil, nil, err
			}
			return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
		case "voyage":
			slog.Info("initializing Voyage embedder from saved config")
			svc, probe, err := prepareSupervisedEmbedService("voyage://voyage-3", plugin.PluginConfig{APIKey: cfg.EmbedAPIKey}, "voyage")
			if err != nil {
				return nil, nil, nil, err
			}
			return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
		case "cohere":
			slog.Info("initializing Cohere embedder from saved config")
			svc, probe, err := prepareSupervisedEmbedService("cohere://embed-v4", plugin.PluginConfig{APIKey: cfg.EmbedAPIKey}, "cohere")
			if err != nil {
				return nil, nil, nil, err
			}
			return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
		case "google":
			slog.Info("initializing Google embedder from saved config")
			svc, probe, err := prepareSupervisedEmbedService("google://text-embedding-004", plugin.PluginConfig{APIKey: cfg.EmbedAPIKey}, "google")
			if err != nil {
				return nil, nil, nil, err
			}
			return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
		case "jina":
			slog.Info("initializing Jina embedder from saved config")
			svc, probe, err := prepareSupervisedEmbedService("jina://jina-embeddings-v3", plugin.PluginConfig{APIKey: cfg.EmbedAPIKey}, "jina")
			if err != nil {
				return nil, nil, nil, err
			}
			return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
		case "mistral":
			slog.Info("initializing Mistral embedder from saved config")
			svc, probe, err := prepareSupervisedEmbedService("mistral://mistral-embed", plugin.PluginConfig{APIKey: cfg.EmbedAPIKey}, "mistral")
			if err != nil {
				return nil, nil, nil, err
			}
			return embedpkg.NewEmbedServiceAdapter(svc), svc, probe, nil
		}
	}

	// 3. Bundled local ONNX model — on by default when embedded at build time.
	// Skip if the user explicitly opts out (MUNINN_LOCAL_EMBED=0), chose "none"
	// as their provider, or explicitly configured a different provider that
	// failed to initialize above (explicitExternalProvider) — substituting a
	// different embedding model for one the user configured is never safe.
	if !explicitExternalProvider && cfg.EmbedProvider != "none" && os.Getenv(localEmbed) != "0" && embedpkg.LocalAvailable() {
		slog.Info("initializing bundled local ONNX embedder", "data_dir", dataDir)
		if svc := tryEmbedService("local://bge-small-en-v1.5", plugin.PluginConfig{DataDir: dataDir}); svc != nil {
			return embedpkg.NewEmbedServiceAdapter(svc), svc, nil, nil
		}
		slog.Warn("bundled local embedder init failed, falling back to noop")
	}

	// 4. Noop
	if explicitExternalProvider {
		slog.Error("configured embed provider unreachable at startup, refusing to substitute a different model — semantic similarity disabled",
			"embed_provider", cfg.EmbedProvider, "embed_url", sanitizeProviderURLForLog(cfg.EmbedURL))
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintf(os.Stderr, "  ⚠  Configured embed provider %q could not be reached at startup.\n", cfg.EmbedProvider)
		fmt.Fprintln(os.Stderr, "     Semantic search is DISABLED, not silently switched to a different model —")
		fmt.Fprintln(os.Stderr, "     substituting models would split this vault into incompatible embedding spaces.")
		fmt.Fprintln(os.Stderr, "     Fix the provider and restart, or run `muninn vault plasticity` / edit plugin_config.json")
		fmt.Fprintln(os.Stderr, "     to switch providers, then `muninn vault reembed <name>` if you do change models.")
		fmt.Fprintln(os.Stderr, "")
		return activation.NewNoopEmbedder(), nil, nil, nil
	}

	slog.Warn("no embedder configured, semantic similarity disabled")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  ⚠  No embedder configured — semantic search disabled.")
	fmt.Fprintln(os.Stderr, "     To use a cloud embedder: set MUNINN_OPENAI_KEY (optionally MUNINN_OPENAI_URL), MUNINN_COHERE_KEY, MUNINN_GOOGLE_KEY, etc.")
	fmt.Fprintln(os.Stderr, "     To disable this warning: set MUNINN_LOCAL_EMBED=0")
	fmt.Fprintln(os.Stderr, "")
	return activation.NewNoopEmbedder(), nil, nil, nil
}

// buildEnricher constructs an EnrichService from environment variables.
// Reads MUNINN_ENRICH_URL to select provider and model. Supported schemes:
//
//	ollama://localhost:11434/llama3.2          (local, no key required)
//	openai://gpt-4o-mini                       (MUNINN_ENRICH_API_KEY required)
//	anthropic://claude-haiku-4-5-20251001      (MUNINN_ANTHROPIC_KEY or MUNINN_ENRICH_API_KEY)
//	google://gemini-1.5-flash                  (MUNINN_GOOGLE_KEY or MUNINN_ENRICH_API_KEY)
//
// Returns nil without error if MUNINN_ENRICH_URL is not set — LLM enrichment
// is optional. Logs a warning on init failure so the server starts without
// enrichment rather than refusing to start.
// enrichInitFailure carries the details of an enrich plugin that was configured
// but failed to initialize. It is recorded in the plugin registry so the status
// endpoint (and the UI) can surface the real error instead of collapsing the
// case to "Not configured" (issue #453).
type enrichInitFailure struct {
	name string // plugin name (e.g. "enrich-google"); falls back to "enrich" if unknown
	err  error  // the init/parse error
}

// maxUnconfiguredVaultsShown bounds the names in the startup notice so one
// line stays one line on a server with hundreds of vaults.
const maxUnconfiguredVaultsShown = 20

// logUnconfiguredVaults reports, in ONE line at INFO, which vaults have no
// explicit access policy. Those vaults take the fail-closed default (an API key
// is required). That is the secure state and not a fault, so it is stated once
// with the count and the names instead of one WARN per vault on every start.
// It is WARN only when the list could not be built, because then the operator
// has been told nothing.
func logUnconfiguredVaults(listVaults func() ([]string, error), unconfigured func([]string) ([]string, error)) {
	const hint = "use muninn api-key create to grant access"
	names, err := listVaults()
	if err != nil {
		slog.Warn("vault fail-closed: could not list vaults to report which have no explicit access policy; unconfigured vaults require an API key", "err", err)
		return
	}
	locked, err := unconfigured(names)
	if err != nil {
		slog.Warn("vault fail-closed: could not read vault configs to report which vaults have no explicit access policy; unconfigured vaults require an API key", "err", err)
		return
	}
	if len(locked) == 0 {
		slog.Info("vault fail-closed: unconfigured vaults require an API key; every vault on this server has an explicit access policy", "vaults", len(names))
		return
	}
	shown := locked
	if len(shown) > maxUnconfiguredVaultsShown {
		shown = shown[:maxUnconfiguredVaultsShown]
	}
	slog.Info("vault fail-closed: unconfigured vaults require an API key; "+hint,
		"unconfigured", len(locked), "of", len(names),
		"names", strings.Join(shown, ", "), "names_not_shown", len(locked)-len(shown))
}

// buildEnricher constructs an EnrichService. Priority:
//  1. MUNINN_ENRICH_URL env var
//  2. Saved plugin_config.json (cfg parameter)
//
// Returns (nil, nil) if neither is set — LLM enrichment is optional. If an
// enrich URL is configured but the provider fails to parse or initialize,
// returns (nil, *enrichInitFailure) so the caller can record the failure in
// the plugin registry; LLM enrichment stays disabled either way.
func buildEnricher(ctx context.Context, cfg plugincfg.PluginConfig) (plugin.EnrichPlugin, *enrichInitFailure) {
	return buildEnricherWithStateStore(ctx, cfg, nil)
}

func buildEnricherWithStateStore(ctx context.Context, cfg plugincfg.PluginConfig, stateStore provider.StateStore) (plugin.EnrichPlugin, *enrichInitFailure) {
	plug, probe, failure := buildEnricherPrepared(cfg, stateStore, nil)
	if failure != nil || plug == nil {
		return plug, failure
	}
	if probe != nil {
		if probeFailure := probe(ctx); probeFailure != nil {
			if errors.Is(probeFailure.err, provider.ErrConfigInvalid) {
				_ = plug.Close()
				return nil, probeFailure
			}
			return plug, probeFailure
		}
	}
	return plug, nil
}

func buildEnricherPrepared(cfg plugincfg.PluginConfig, stateStore provider.StateStore, accounts *provider.AccountCoordinator) (plugin.EnrichPlugin, func(context.Context) *enrichInitFailure, *enrichInitFailure) {
	enrichURL := os.Getenv("MUNINN_ENRICH_URL")

	// Fall back to saved config if env var is not set.
	if enrichURL == "" && cfg.EnrichURL != "" {
		enrichURL = cfg.EnrichURL
	}

	if enrichURL == "" {
		slog.Info("no enrich plugin configured, LLM enrichment disabled")
		return nil, nil, nil
	}

	if err := cfg.ValidateEnrichMode(); err != nil {
		slog.Warn("LLM enrichment disabled", "err", err)
		return nil, nil, &enrichInitFailure{name: enrichFailureName(enrichURL), err: err}
	}
	injectedURL, err := injectOpenAIBaseURL(enrichURL, strings.TrimSpace(os.Getenv("MUNINN_OPENAI_URL")))
	if err != nil {
		wrapped := fmt.Errorf("%w: %v", provider.ErrConfigInvalid, err)
		slog.Warn("enrich plugin URL parse failed, LLM enrichment disabled", "err", wrapped)
		return nil, nil, &enrichInitFailure{name: enrichFailureName(enrichURL), err: wrapped}
	}
	enrichURL = injectedURL
	logURL := sanitizeProviderURLForLog(enrichURL)
	slog.Info("initializing enrich plugin", "url", logURL)
	svc, err := enrichpkg.NewEnrichService(enrichURL)
	if err != nil {
		wrapped := fmt.Errorf("%w: %v", provider.ErrConfigInvalid, err)
		slog.Warn("enrich plugin URL parse failed, LLM enrichment disabled", "err", wrapped)
		return nil, nil, &enrichInitFailure{name: enrichFailureName(enrichURL), err: wrapped}
	}

	// MUNINN_ANTHROPIC_KEY is an alias for MUNINN_ENRICH_API_KEY when using Anthropic.
	apiKey := os.Getenv("MUNINN_ENRICH_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("MUNINN_ANTHROPIC_KEY")
	}
	if apiKey == "" {
		apiKey = os.Getenv("MUNINN_GOOGLE_KEY")
	}
	if apiKey == "" {
		apiKey = cfg.EnrichAPIKey // saved config fallback
	}
	if stateStore != nil {
		svc.SetStateStore(stateStore)
	}
	svc.SetEnrichConfig(&cfg)
	mgr, prepErr := svc.PrepareSupervised(plugin.PluginConfig{APIKey: apiKey}, accounts, nil)
	if prepErr != nil {
		slog.Warn("enrich plugin init failed due to local configuration error, LLM enrichment disabled", "err", prepErr)
		_ = svc.Close()
		return nil, nil, &enrichInitFailure{name: svc.Name(), err: prepErr}
	}

	probeFn := func(probeCtx context.Context) *enrichInitFailure {
		initErr := svc.RunStartupProbe(probeCtx)
		if initErr != nil {
			if errors.Is(initErr, provider.ErrConfigInvalid) {
				slog.Warn("enrich plugin init failed due to local configuration error, LLM enrichment disabled", "err", initErr)
				return &enrichInitFailure{name: svc.Name(), err: initErr}
			}
			slog.Warn("enrich plugin initial probe failed, attached behind supervisor", "name", svc.Name(), "state", mgr.State().String(), "err", initErr)
			return &enrichInitFailure{name: svc.Name(), err: initErr}
		}
		stages := svc.EnabledStages()
		if len(stages) == 0 {
			slog.Warn("all enrichment stages are disabled, background enrichment will mark memories complete without processing them")
		}
		slog.Info("enrich plugin initialized", "url", logURL, "mode", cmp.Or(cfg.EnrichMode, "full"), "stages", stages)
		return nil
	}
	return svc, probeFn, nil
}

type serverProviders struct {
	embedder      activation.Embedder
	embedPlugin   plugin.EmbedPlugin
	enrichPlugin  plugin.EnrichPlugin
	enrichInitErr *enrichInitFailure
	registry      *plugin.Registry
}

func initServerProviders(ctx context.Context, cfg plugincfg.PluginConfig, dataDir string, stateStore provider.StateStore) (*serverProviders, error) {
	registry := plugin.NewRegistry()
	accounts := registry.AccountCoordinator()

	embedder, embedPlugin, embedProbe, err := buildEmbedderPrepared(ctx, cfg, dataDir, stateStore, accounts)
	if err != nil {
		return nil, err
	}

	enrichPlugin, enrichProbe, enrichInitErr := buildEnricherPrepared(cfg, stateStore, accounts)
	if enrichInitErr != nil && errors.Is(enrichInitErr.err, provider.ErrConfigInvalid) {
		if embedPlugin != nil {
			_ = embedPlugin.Close()
		}
		return nil, enrichInitErr.err
	}

	if embedProbe != nil {
		if probeErr := embedProbe(ctx); probeErr != nil && errors.Is(probeErr, provider.ErrConfigInvalid) {
			if embedPlugin != nil {
				_ = embedPlugin.Close()
			}
			if enrichPlugin != nil {
				_ = enrichPlugin.Close()
			}
			return nil, probeErr
		}
	}

	if enrichProbe != nil {
		if probeFailure := enrichProbe(ctx); probeFailure != nil {
			if errors.Is(probeFailure.err, provider.ErrConfigInvalid) {
				if embedPlugin != nil {
					_ = embedPlugin.Close()
				}
				if enrichPlugin != nil {
					_ = enrichPlugin.Close()
				}
				return nil, probeFailure.err
			}
			enrichInitErr = probeFailure
		}
	}

	if embedPlugin != nil {
		if err := registry.Register(embedPlugin); err != nil {
			slog.Warn("failed to register embed plugin in registry", "err", err)
		}
	}
	if enrichInitErr != nil {
		registry.RegisterFailed(enrichInitErr.name, plugin.TierEnrich, enrichInitErr.err)
	}
	if enrichPlugin != nil {
		if err := registry.Register(enrichPlugin); err != nil {
			slog.Warn("failed to register enrich plugin in registry", "err", err)
		}
	}

	return &serverProviders{
		embedder:      embedder,
		embedPlugin:   embedPlugin,
		enrichPlugin:  enrichPlugin,
		enrichInitErr: enrichInitErr,
		registry:      registry,
	}, nil
}

// enrichFailureName derives a stable plugin name from an enrich URL for the
// case where the service could not be constructed (so svc.Name() is unavailable).
// Mirrors the "enrich-<scheme>" naming used by the enrich providers; falls back
// to "enrich" when the scheme cannot be parsed.
func enrichFailureName(enrichURL string) string {
	if provCfg, err := plugin.ParseProviderURL(enrichURL); err == nil && provCfg.Scheme != "" {
		return "enrich-" + string(provCfg.Scheme)
	}
	return "enrich"
}

// parseCORSOrigins splits a comma-separated MUNINN_CORS_ORIGINS env var into a slice.
// Returns nil if the string is empty — no cross-origin access allowed.
func parseCORSOrigins(env string) []string {
	if env == "" {
		return nil
	}
	var origins []string
	for _, o := range strings.Split(env, ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins = append(origins, o)
		}
	}
	return origins
}

// applyMemoryLimits sets GOMEMLIMIT and GOGC for the server process.
// GOMEMLIMIT prevents unbounded heap growth; GOGC controls GC frequency.
// Configure with MUNINN_MEM_LIMIT_GB (default 4) and MUNINN_GC_PERCENT (default 200).
func applyMemoryLimits() {
	const defaultMemGB = 4
	const defaultGCPercent = 200

	memGB := defaultMemGB
	if s := os.Getenv("MUNINN_MEM_LIMIT_GB"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			memGB = n
		}
	}

	gcPct := defaultGCPercent
	if s := os.Getenv("MUNINN_GC_PERCENT"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			gcPct = n
		}
	}

	debug.SetMemoryLimit(int64(memGB) * 1024 * 1024 * 1024)
	debug.SetGCPercent(gcPct)
	slog.Info("memory limits applied",
		"mem_limit_gb", memGB,
		"gc_percent", gcPct,
	)
}

// runStartupMigrations runs all idempotent storage migrations on startup.
// It enumerates every known vault and calls MigrateBuckets for each one.
// Migration errors are non-fatal: a warning is logged and startup continues.
func runStartupMigrations(ctx context.Context, store *storage.PebbleStore) {
	names, err := store.ListVaultNames()
	if err != nil {
		slog.Warn("startup migration: failed to list vault names", "err", err)
		return
	}
	for _, name := range names {
		prefix := store.ResolveVaultPrefix(name)
		if err := store.MigrateBuckets(ctx, prefix); err != nil {
			slog.Warn("startup migration: MigrateBuckets failed", "vault", name, "err", err)
		}
	}
	slog.Info("startup migration complete", "vaults", len(names))
}

// warnVaultDimMismatches compares the active embedder's dimension against each
// vault's stored embedding dimension (read from the first persisted embedding,
// without loading any HNSW graph) and prints a prominent warning per mismatch.
// Advisory only: the per-operation guards in the HNSW registry and the plugin
// store adapter do the actual refusing (issue #582).
func warnVaultDimMismatches(store *storage.PebbleStore, embedderDim int) {
	if embedderDim <= 0 {
		return
	}
	names, err := store.ListVaultNames()
	if err != nil {
		slog.Warn("vault dimension check: failed to list vault names", "err", err)
		return
	}
	for _, name := range names {
		dim, err := store.VaultEmbedDimOnDisk(store.ResolveVaultPrefix(name))
		if err != nil {
			slog.Warn("vault dimension check failed", "vault", name, "err", err)
			continue
		}
		if dim == 0 || dim == embedderDim {
			continue
		}
		slog.Error("vault embedding dimension does not match active embedder — new embeddings for this vault will be refused until it is re-embedded",
			"vault", name, "vault_dim", dim, "embedder_dim", embedderDim)
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintf(os.Stderr, "  ⚠  Vault %q holds %d-dimensional embeddings but the active embedder produces %d dimensions.\n", name, dim, embedderDim)
		fmt.Fprintln(os.Stderr, "     New memories in this vault will NOT be semantically searchable, and semantic")
		fmt.Fprintln(os.Stderr, "     queries against it degrade to full-text search only.")
		fmt.Fprintf(os.Stderr, "     Run `muninn vault reembed %s` to re-embed it with the active model.\n", name)
		fmt.Fprintln(os.Stderr, "")
	}
}

// validateServerFlags checks that each addr is a valid host:port pair with a
// port number in the range 1-65535. Returns the first validation error found.
func validateServerFlags(addrs ...string) error {
	for _, addr := range addrs {
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return fmt.Errorf("invalid address %q: %w", addr, err)
		}
		_ = host
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid port in address %q: port must be 1-65535", addr)
		}
	}
	return nil
}

// parseListenHost extracts the --listen-host value from args, falling back to
// envVal and then "127.0.0.1". It is a pure function so it can be tested
// without parsing the real flag set.
func parseListenHost(args []string, envVal string) string {
	host := "127.0.0.1"
	if envVal != "" {
		host = envVal
	}
	for i, arg := range args {
		if (arg == "--listen-host" || arg == "-listen-host") && i+1 < len(args) {
			host = args[i+1]
			break
		}
		if after, ok := strings.CutPrefix(arg, "--listen-host="); ok {
			host = after
			break
		}
		if after, ok := strings.CutPrefix(arg, "-listen-host="); ok {
			host = after
			break
		}
	}
	return host
}

// isLoopbackHost reports whether binding to host keeps the server reachable
// only from the local machine. An empty host means Go binds all interfaces
// (":port"), so it is treated as non-loopback. A non-IP hostname other than
// "localhost" is treated as non-loopback since it can resolve anywhere.
func isLoopbackHost(host string) bool {
	switch host {
	case "":
		return false
	case "localhost":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// shouldWarnDefaultPasswordExposure reports whether the server is reachable
// off-host while the admin still has the default password — the combination
// that warrants a prominent security warning at startup.
func shouldWarnDefaultPasswordExposure(listenHost string, defaultPasswordInUse bool) bool {
	return defaultPasswordInUse && !isLoopbackHost(listenHost)
}

func runServer() {
	loadEnvFile()

	// Apply memory limits before any significant allocations.
	applyMemoryLimits()

	// Pre-scan os.Args for --listen-host so we can use it as the default host
	// for all --*-addr flags. Explicit --*-addr flags will still override it.
	listenHost := parseListenHost(os.Args[1:], os.Getenv("MUNINN_LISTEN_HOST"))

	// Flags
	dataDir := flag.String("data", "./muninn-data", "data directory")
	_ = flag.String("listen-host", listenHost, `host to bind all servers to (default "127.0.0.1"; use 0.0.0.0 for LAN/remote access)`)
	mbpAddr := flag.String("mbp-addr", listenHost+":8474", "MBP TCP listen address")
	restAddr := flag.String("rest-addr", listenHost+":8475", "REST HTTP listen address")
	mcpAddr := flag.String("mcp-addr", listenHost+":"+defaultMCPPort, "MCP JSON-RPC listen address")
	grpcAddr := flag.String("grpc-addr", listenHost+":8477", "gRPC listen address")
	metricsAddr := flag.String("metrics-addr", "", "Prometheus /metrics listen address (empty = disabled)")
	uiAddrDefault := listenHost + ":8476"
	if v := os.Getenv("MUNINN_UI_ADDR"); v != "" {
		uiAddrDefault = v
	}
	uiAddr := flag.String("ui-addr", uiAddrDefault, "Web UI HTTP listen address")
	mcpToken := flag.String("mcp-token", "", "Bearer token override for MCP auth (leave empty to read from MUNINN_MCP_TOKEN env var or ~/.muninn/mcp.token)")
	dev := flag.Bool("dev", false, "serve web assets from ./web directory (development mode)")
	forceMigrationRerun := flag.Bool("force-migration-rerun", false, "Reset the stored migration version to 0 and exit without starting the server. The next normal start re-applies every registered migration. Re-running only re-applies migrations THIS binary knows about — if the DB was last written by a NEWER binary, do NOT use this flag; upgrade instead (the helper refuses a stored version newer than this binary's max). Operator recovery path for a wedged/partial migration (#611). Always back up the DB before a migration-bearing upgrade; use this flag to recover from a wedged/partial migration — not to downgrade.")
	backupInterval := flag.String("backup-interval", "", "Automated backup interval (e.g. 6h, 30m); empty = disabled")
	backupDir := flag.String("backup-dir", "", "Directory to write automated backups into")
	backupRetain := flag.Int("backup-retain", 5, "Number of automated backups to keep")
	tlsCert := flag.String("tls-cert", "", "Path to TLS certificate file (PEM)")
	tlsKey := flag.String("tls-key", "", "Path to TLS private key file (PEM)")
	corsOriginsDefault := os.Getenv("MUNINN_CORS_ORIGINS")
	corsOriginsFlag := flag.String("cors-origins", corsOriginsDefault, "Comma-separated allowed CORS origins for browser clients (e.g. http://myapp.local:3000); overrides MUNINN_CORS_ORIGINS")
	var logLevelStr string
	flag.StringVar(&logLevelStr, "log-level", "info", "Log level: debug, info, warn, error")
	logFile := flag.String("log-file", "", "Path to write logs to. If set, the daemon opens this file directly (not inherited stderr) and SIGHUP reopens it for log rotation. Empty (default): log to stderr; SIGHUP is then a documented no-op that WARNs instead of attempting a reopen with no known path. Also settable via MUNINN_LOG_FILE")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage of muninndb:\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nEnvironment variables (primary configuration; see docs for full list):\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_OLLAMA_URL            Ollama embedder URL (e.g. ollama://localhost:11434/bge-m3?batch_size=8)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_OPENAI_KEY            OpenAI embedder API key\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_OPENAI_URL            Optional OpenAI base URL or provider URL override\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_VOYAGE_KEY            Voyage embedder API key\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_COHERE_KEY            Cohere embedder API key\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_GOOGLE_KEY            Google Gemini embedder API key\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_JINA_KEY              Jina embedder API key\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_MISTRAL_KEY           Mistral embedder API key\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_LOCAL_EMBED           Set to \"0\" to disable bundled ONNX embedder\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_ENRICH_URL            LLM enrichment endpoint URL (optional)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_ENRICH_API_KEY        API key for enrichment (or MUNINN_ANTHROPIC_KEY)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_ENRICH_TIMEOUT        Per-engram LLM timeout for replay_enrichment (e.g. 60s, 2m; default: no extra timeout)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_HNSW_WARN_THRESHOLD_MB  Emit a warning when HNSW in-memory vector bytes exceed N MB (optional)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_HNSW_MAX_MB             Skip HNSW insert (keep Pebble write) when memory exceeds N MB (optional)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_LISTEN_HOST           Host to bind all servers to (e.g. 0.0.0.0 for LAN access)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_LOG_FILE              Explicit log file path; enables SIGHUP log-reopen for rotation (see --log-file)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_ACCESS_LOG            Set to \"0\" to silence the REST per-request access log independently of --log-level\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_CORS_ORIGINS          Comma-separated CORS allowed origins\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_MCP_TOKEN             Bearer token for MCP endpoint auth (Docker/compose alternative to --mcp-token)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_MEM_LIMIT_GB          Memory limit in GB (default: 4)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_GC_PERCENT            Go GC target percentage (default: 200)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_RATE_LIMIT_GLOBAL_RPS Global rate limit requests/sec (default: 1000)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_RATE_LIMIT_PER_IP_RPS Per-IP rate limit requests/sec (default: 100)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_MBP_MAX_CONNECTIONS   Most MBP connections held at once (default: derived from MUNINN_MEM_LIMIT_GB, 16 at 4 GB)\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_BACKUP_INTERVAL        Automated backup interval (e.g. 6h, 30m); empty = disabled\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_BACKUP_DIR             Directory to write automated backups into\n")
		fmt.Fprintf(os.Stderr, "  MUNINN_BACKUP_RETAIN          Number of automated backups to keep (default: 5)\n")
	}
	flag.Parse()

	// MCP token resolution order (highest to lowest priority):
	//   1. --mcp-token flag  — explicit override for tests / container entrypoints
	//   2. MUNINN_MCP_TOKEN env var — preferred for Docker / docker-compose deployments
	//   3. ~/.muninn/mcp.token file — keeps the token out of `ps` output on bare-metal
	if *mcpToken == "" {
		*mcpToken = os.Getenv("MUNINN_MCP_TOKEN")
	}
	if *mcpToken == "" {
		*mcpToken = readTokenFile()
	}

	// TLS env fallbacks — flags take priority; env vars are the fallback.
	if *tlsCert == "" {
		*tlsCert = os.Getenv("MUNINN_TLS_CERT")
	}
	if *tlsKey == "" {
		*tlsKey = os.Getenv("MUNINN_TLS_KEY")
	}

	// --log-file env fallback — flag takes priority.
	if *logFile == "" {
		*logFile = os.Getenv("MUNINN_LOG_FILE")
	}

	// Persist actual bound addresses + scheme so 'muninn status' and the startup
	// health poll can probe the correct ports and scheme when non-default
	// --*-addr flags or TLS are in use. Written after the TLS env fallbacks so
	// Scheme reflects both --tls-cert flags and MUNINN_TLS_CERT/_KEY env vars.
	_ = writeAddrsFile(*dataDir, daemonAddrs{
		Scheme:   schemeFor(*tlsCert, *tlsKey),
		RestAddr: *restAddr,
		MCPAddr:  *mcpAddr,
		UIAddr:   *uiAddr,
		// Best-effort parse of the cert's routable DNS SAN for the Web UI URL.
		// "" on any error; the authoritative cert load + validation is below.
		CertHost: certRoutableHost(*tlsCert, *tlsKey),
	})

	// Backup env fallbacks — flags take priority; env vars are the fallback.
	if *backupInterval == "" {
		*backupInterval = os.Getenv("MUNINN_BACKUP_INTERVAL")
	}
	if *backupDir == "" {
		*backupDir = os.Getenv("MUNINN_BACKUP_DIR")
	}
	if *backupRetain == 5 {
		if s := os.Getenv("MUNINN_BACKUP_RETAIN"); s != "" {
			if n, err := strconv.Atoi(s); err == nil && n > 0 {
				*backupRetain = n
			}
		}
	}

	// Parse and validate backup configuration.
	var backupIntervalDur time.Duration
	if *backupInterval != "" {
		d, err := time.ParseDuration(*backupInterval)
		if err != nil {
			slog.Error("invalid --backup-interval", "value", *backupInterval, "err", err)
			os.Exit(1)
		}
		backupIntervalDur = d
	}
	if (backupIntervalDur > 0) != (*backupDir != "") {
		slog.Error("backup: --backup-interval and --backup-dir must both be set or both be empty")
		os.Exit(1)
	}

	// Validate: both cert and key must be provided together, or neither.
	if (*tlsCert == "") != (*tlsKey == "") {
		slog.Error("tls: --tls-cert and --tls-key must both be set (or neither)")
		os.Exit(1)
	}

	// Load TLS configuration if cert/key pair is provided.
	var clientTLS *tls.Config
	if *tlsCert != "" {
		cert, err := tls.LoadX509KeyPair(*tlsCert, *tlsKey)
		if err != nil {
			slog.Error("tls: failed to load certificate", "cert", *tlsCert, "err", err)
			os.Exit(1)
		}

		logAttrs := []any{"cert", *tlsCert}
		if leaf, perr := x509.ParseCertificate(cert.Certificate[0]); perr == nil {
			remaining := tlsutil.CheckCertExpiry(slog.Default(), leaf, "client-facing")
			logAttrs = append(logAttrs,
				"subject", leaf.Subject.CommonName,
				"not_after", leaf.NotAfter.UTC().Format(time.RFC3339),
				"days_remaining", tlsutil.DaysRemaining(remaining))
		} else {
			slog.Warn("tls: failed to parse certificate leaf for expiry check",
				"cert", *tlsCert, "err", perr)
		}

		clientTLS = &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
		slog.Info("tls: client-facing TLS enabled", logAttrs...)
	}

	// Validate address flags early so misconfigurations are caught before any
	// resources are allocated. metricsAddr is optional (empty = disabled).
	addrsToValidate := []string{*mbpAddr, *restAddr, *mcpAddr, *grpcAddr, *uiAddr}
	if *metricsAddr != "" {
		addrsToValidate = append(addrsToValidate, *metricsAddr)
	}
	if err := validateServerFlags(addrsToValidate...); err != nil {
		slog.Error("invalid server address flag", "err", err)
		os.Exit(1)
	}

	if listenHost == "0.0.0.0" {
		slog.Warn("all services bound to 0.0.0.0 — ensure firewall rules are in place")
	}

	var logLevel slog.Level
	if err := logLevel.UnmarshalText([]byte(logLevelStr)); err != nil {
		fmt.Fprintf(os.Stderr, "invalid --log-level %q: must be debug, info, warn, or error\n", logLevelStr)
		os.Exit(1)
	}
	// Log destination (#850, #852). Default: os.Stderr, whatever that is —
	// inherited from the CLI fork (muninn.log), a supervisor's capture file,
	// its journal, or a terminal. This process cannot resolve "whatever
	// stderr is" to a reopenable path, so SIGHUP is a no-op in that case
	// (handleServerSignal WARNs rather than guessing).
	//
	// --log-file/MUNINN_LOG_FILE names an explicit path: the daemon opens
	// its OWN descriptor on it (independent of whatever stderr also is) so
	// SIGHUP can reopen it after a rotator renames the file, and records
	// the resolved destination in muninn.logdest so `muninn logs` (#852)
	// never has to guess where the running daemon's output actually goes.
	var reopener *reopenableFile
	var logWriter io.Writer = os.Stderr
	logDest := logDestInherited
	if *logFile != "" {
		rf, err := newReopenableFile(*logFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to open --log-file/MUNINN_LOG_FILE %q: %v\n", *logFile, err)
			os.Exit(1)
		}
		reopener = rf
		logWriter = rf
		logDest = *logFile
	}
	if err := writeLogDestFile(*dataDir, logDest); err != nil {
		// Best-effort: `muninn logs` falls back to its historical default
		// when this sidecar is missing or unreadable, so a write failure
		// here degrades to old behavior rather than blocking startup.
		slog.Warn("failed to record log destination sidecar", "err", err)
	}

	// Create ring buffer — onAdd wired after uiSrv is constructed.
	ring := logging.NewRingBuffer(1000, nil)
	baseHandler := slog.NewTextHandler(logWriter, &slog.HandlerOptions{Level: logLevel})
	slog.SetDefault(slog.New(logging.NewRingHandler(baseHandler, ring)))

	// Resolve web FS (embedded by default, filesystem in dev mode)
	var webFS fs.FS = webui.FS
	if *dev {
		// Try to find web directory relative to binary location first
		webDir := filepath.Join(filepath.Dir(os.Args[0]), "web")
		if _, err := os.Stat(webDir); err != nil {
			// Fallback: check current working directory
			webDir = "web"
		}
		webFS = os.DirFS(webDir)
		slog.Info("dev mode: serving web assets from filesystem", "dir", webDir)
	}

	// Open Pebble
	// Use 0700 so other local users cannot list or access the database directory.
	dbPath := filepath.Join(*dataDir, "pebble")
	if err := os.MkdirAll(dbPath, 0700); err != nil {
		slog.Error("create data dir", "err", err)
		os.Exit(1)
	}

	// Verify the data directory is writable before opening the DB.
	testFile := filepath.Join(dbPath, ".write-test")
	if err := os.WriteFile(testFile, []byte("ok"), 0600); err != nil {
		slog.Error("data directory is not writable", "path", dbPath, "err", err)
		os.Exit(1)
	}
	os.Remove(testFile)

	db, err := storage.OpenPebble(dbPath, storage.DefaultOptions())
	if err != nil {
		slog.Error("open pebble", "err", err)
		os.Exit(1)
	}
	// NOTE: db.Close() is NOT deferred here because store.Close() (called
	// during the ordered shutdown sequence) internally closes the Pebble DB
	// after flushing its own background workers.

	// --force-migration-rerun: reset the stored migration version to 0 and
	// exit. The next normal start re-applies every registered migration.
	// This is the operator recovery path for a wedged/partial migration
	// (#611, Task 7b / RT5): if a version was stamped but the operator needs
	// to force a re-run (e.g. recover from a partial state), this resets
	// the marker so the existing Runner re-applies the migrations on the
	// next Open. It does NOT run migrations itself — that keeps the path
	// simple and reuses the hardened Runner's fail-loud semantics.
	//
	// Refuse-newer guard (RT6): ForceRerunMigrations reads the stored version
	// and refuses if it exceeds this binary's MaxRegisteredVersion — resetting
	// to 0 would let an older binary re-apply only its own (smaller) migration
	// set against a newer schema, a downgrade-bypass surface. The operator
	// must upgrade the binary, not recover with an older one.
	if *forceMigrationRerun {
		_, err := replication.CheckSchemaVersion(db)
		if err == nil {
			err = migrate.ForceRerunMigrations(db)
		}
		if err != nil {
			slog.Error("force-migration-rerun failed", "err", err)
			_ = db.Close()
			os.Exit(1)
		}
		slog.Info("migration version reset to 0; all registered migrations will re-run on next start",
			"data_dir", *dataDir)
		fmt.Fprintln(os.Stderr, "migration version reset to 0; re-run on next start. Re-run `muninn start` (without this flag) to apply.")
		_ = db.Close()
		os.Exit(0)
	}

	// Load cluster config (disabled by default; enabled via muninn.yaml or cluster.yaml).
	clusterCfg, err := plugincfg.LoadClusterConfig(*dataDir)
	if err != nil {
		slog.Error("load cluster config", "err", err)
		_ = db.Close()
		os.Exit(1)
	}
	if err := clusterCfg.Validate(); err != nil {
		slog.Error("invalid cluster config", "err", err)
		_ = db.Close()
		os.Exit(1)
	}

	listenerSpecs := []listenerSpec{
		{name: "mbp", addr: *mbpAddr},
		{name: "rest", addr: *restAddr},
		{name: "grpc", addr: *grpcAddr},
		{name: "mcp", addr: *mcpAddr},
		{name: "ui", addr: *uiAddr},
	}
	if clusterCfg.Enabled && clusterCfg.BindAddr != "" {
		listenerSpecs = append(listenerSpecs, listenerSpec{name: "cluster", addr: clusterCfg.BindAddr})
	}
	if *metricsAddr != "" {
		listenerSpecs = append(listenerSpecs, listenerSpec{name: "metrics", addr: *metricsAddr})
	}
	bound, err := preBindListeners(context.Background(), listenerSpecs, defaultListenerBindRetries, defaultListenerBindDelay, nil)
	if err != nil {
		slog.Error("failed to pre-bind server listeners", "err", err)
		_ = db.Close()
		os.Exit(1)
	}
	defer bound.CloseAll()

	bootNonce := os.Getenv("MUNINN_BOOT_NONCE")
	setStartupPhase, stopStartupProbes := startMigrationHealthProbes(bound.Peek("mcp"), bound.Peek("rest"), clientTLS, os.Getpid(), bootNonce)
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
		stopStartupProbes(stopCtx)
		stopCancel()
	}()

	if err := replication.CheckAndSetSchemaVersion(db); err != nil {
		slog.Error("schema version check", "err", err)
		os.Exit(1)
	}

	// Run versioned schema migrations before the storage layer is built.
	migRunner := migrate.NewRunner(db)
	migrate.RegisterMigrations(migRunner)
	if applied, err := migRunner.Run(); err != nil {
		slog.Error("migration failed", "err", err)
		db.Close()
		os.Exit(1)
	} else if applied > 0 {
		slog.Info("migrations applied", "count", applied)
	}
	setStartupPhase("initializing", "subsystems")

	// Wire ClusterCoordinator when cluster mode is enabled.
	var coordinator *replication.ClusterCoordinator
	var repLog *replication.ReplicationLog
	var applier *replication.Applier
	if clusterCfg.Enabled {
		repLog = replication.NewReplicationLog(db)
		if _, err := repLog.Head(); err != nil {
			slog.Error("read replication log head", "err", err)
			os.Exit(1)
		}
		applier = replication.NewApplier(db)
		epochStore, err := replication.NewEpochStore(db)
		if err != nil {
			slog.Error("create epoch store", "err", err)
			os.Exit(1)
		}
		coordinator = replication.NewClusterCoordinator(&clusterCfg, repLog, applier, epochStore)

		// Role change callbacks are wired after engine creation (below).
	}

	authStore := auth.NewStore(db)
	secretPath := filepath.Join(*dataDir, "auth_secret")
	sessionSecret, err := auth.Bootstrap(authStore, secretPath)
	if err != nil {
		slog.Error("auth bootstrap failed", "err", err)
		os.Exit(1)
	}
	if len(sessionSecret) == 0 {
		// Bootstrap guarantees a non-empty secret. This is the second lock on the
		// same door: the REST and UI servers serve admin routes without auth when
		// handed an empty secret, so the server must not start with one.
		slog.Error("auth bootstrap returned an empty session secret; refusing to start", "path", secretPath)
		os.Exit(1)
	}

	// Loud warning when the server is reachable off-host while the admin still
	// has the default password — an open-server posture. We warn rather than
	// refuse so the zero-config quickstart and the shipped docker-compose keep
	// working; the message tells the operator exactly how to close the gap.
	if shouldWarnDefaultPasswordExposure(listenHost, authStore.ValidateAdmin("root", "password") == nil) {
		slog.Warn("SECURITY: bound to a non-loopback address with the default admin password still set",
			"listen_host", listenHost)
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "  ⚠  SECURITY WARNING")
		fmt.Fprintf(os.Stderr, "     muninn is listening on %s (reachable from other hosts) while the\n", listenHost)
		fmt.Fprintln(os.Stderr, "     admin account still uses the default password 'password'.")
		fmt.Fprintln(os.Stderr, "     Anyone who can reach this host can take over the server.")
		fmt.Fprintln(os.Stderr, "     Fix now: log in to the Web UI and change the password, or set")
		fmt.Fprintln(os.Stderr, "     MUNINN_ADMIN_PASSWORD before starting. Bind to 127.0.0.1 if you")
		fmt.Fprintln(os.Stderr, "     only need local access.")
		fmt.Fprintln(os.Stderr, "")
	}

	// Open MOL (Write-Ahead Log)
	walPath := filepath.Join(*dataDir, "wal")
	mol, err := wal.Open(walPath)
	if err != nil {
		slog.Error("open wal", "err", err)
		os.Exit(1)
	}
	defer mol.Close()

	// Recover MOL: replay sealed segments to reconcile sequence tracking.
	// Crash recovery of engram data is handled by Pebble's internal WAL.
	// The MOL replay ensures replication sequence continuity.
	lastSeq := wal.LoadLastSeq(db)
	var replayedCount int
	err = mol.Recover(db, func(e *wal.MOLEntry) error {
		if e.SeqNum <= lastSeq {
			return nil // already committed
		}
		replayedCount++
		return nil
	})
	if err != nil {
		slog.Error("recover wal", "err", err)
		os.Exit(1)
	}
	if replayedCount > 0 {
		slog.Info("wal recovery", "replayed_entries", replayedCount, "last_committed_seq", lastSeq)
	}

	// Build storage layer
	storeCfg := storage.PebbleStoreConfig{CacheSize: 10000}
	if clusterCfg.Enabled {
		// #826: LocalAppendFunc suppresses the append on a node that has
		// positively established itself as a Lobe/Observer — nothing reads a
		// follower's log and nothing prunes it. Fail-open on RoleUnknown.
		storeCfg.RepLogAppend = replication.LocalAppendFunc(coordinator, repLog)
		storeCfg.RepLogCommit = replication.LocalCommitFunc(coordinator, repLog)
	}
	store := storage.NewPebbleStore(db, storeCfg)
	if applier != nil {
		wireApplierToStore(applier, store)
	}

	// Run startup migrations before the engine is built.
	runStartupMigrations(context.Background(), store)

	// Create GroupCommitter
	gc := wal.NewGroupCommitter(mol, db)

	// Set WAL on store
	store.SetWAL(mol, gc)

	// Wire MOL into coordinator for periodic SafePrune.
	if coordinator != nil {
		coordinator.SetMOL(mol)
	}

	// Build indexes
	ftsIndex := fts.New(db)

	// Load saved plugin config (env vars always override these values).
	savedPluginCfg, err := plugincfg.LoadPluginConfig(*dataDir)
	if err != nil {
		slog.Warn("failed to load plugin config, using defaults", "err", err)
	}

	providerStateStore := provider.NewPebbleStateStore(db)

	initCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	providers, err := initServerProviders(initCtx, savedPluginCfg, *dataDir, providerStateStore)
	cancel()
	if err != nil {
		slog.Error("provider initialization failed", "err", err)
		os.Exit(1)
	}
	embedder := providers.embedder
	embedPlugin := providers.embedPlugin
	enrichPlugin := providers.enrichPlugin
	pluginRegistry := providers.registry

	// Resolve the model identifier for the COG-26 semantic noise-baseline
	// registry (internal/plugin/embed/baseline.go). embedPlugin's concrete
	// type (*embedpkg.EmbedService for every built-in provider) exposes it;
	// an unrecognized plugin type leaves this empty, which resolveSemanticBaseline
	// treats as "unknown model" — identity transform + WARN, never a guess.
	embedModelName := ""
	if m, ok := embedPlugin.(interface{ Model() string }); ok {
		embedModelName = m.Model()
	}

	// Determine embedder provider and model for the status endpoint.
	embedInfo := resolveEmbedInfo(savedPluginCfg)
	// Wire hardware acceleration flag once at startup (captured before first request).
	if embedPlugin != nil {
		if h, ok := embedPlugin.(plugin.HardwareAwarePlugin); ok {
			v := h.HardwareAccelerated()
			embedInfo.HardwareAccelerated = &v
		}
	}

	// Warn loudly when the active embedder's dimension differs from a vault's
	// existing vectors: per-operation guards will refuse mismatched embeddings
	// rather than silently splitting the vault (issue #582). Advisory only —
	// a mismatched vault keeps serving FTS recall (#578 contract), and one
	// legacy vault must not prevent the server from starting for the others.
	if embedPlugin != nil {
		warnVaultDimMismatches(store, embedPlugin.Dimension())
	}

	// Build HNSW registry (multi-vault, lazy-loading)
	hnswRegistry := hnswpkg.NewRegistry(db)

	// Apply optional memory thresholds from environment variables.
	//
	//   MUNINN_HNSW_WARN_THRESHOLD_MB  – emit a throttled slog.Warn when total
	//                                    in-memory vector bytes exceed this value
	//                                    (no insert penalty; default: disabled).
	//   MUNINN_HNSW_MAX_MB             – skip graph insert when total bytes meet
	//                                    or exceed this value (vector still stored
	//                                    in Pebble; FTS unaffected; default: disabled).
	if warnMBStr := os.Getenv("MUNINN_HNSW_WARN_THRESHOLD_MB"); warnMBStr != "" {
		if warnMB, err := strconv.ParseInt(warnMBStr, 10, 64); err != nil || warnMB <= 0 {
			slog.Warn("invalid MUNINN_HNSW_WARN_THRESHOLD_MB, ignoring", "value", warnMBStr)
		} else {
			hnswRegistry.SetWarnThresholdBytes(warnMB << 20)
			slog.Info("hnsw: memory warn threshold configured", "warn_threshold_mb", warnMB)
		}
	}
	if maxMBStr := os.Getenv("MUNINN_HNSW_MAX_MB"); maxMBStr != "" {
		if maxMB, err := strconv.ParseInt(maxMBStr, 10, 64); err != nil || maxMB <= 0 {
			slog.Warn("invalid MUNINN_HNSW_MAX_MB, ignoring", "value", maxMBStr)
		} else {
			hnswRegistry.SetMaxBytes(maxMB << 20)
			slog.Info("hnsw: hard memory limit configured", "max_mb", maxMB)
		}
	}

	// Build activation engine
	actEngine := activation.New(store, activation.NewFTSAdapter(ftsIndex), activation.NewHNSWAdapter(hnswRegistry), embedder)

	// Build trigger system
	trigSystem := trigger.New(store, trigger.NewFTSAdapter(ftsIndex), trigger.NewHNSWAdapter(hnswRegistry), embedder)

	// Signal handling context — created early so workers can inherit it for graceful shutdown.
	ctx, cancel := context.WithCancel(context.Background())

	// Create cognitive workers with storage adapters
	hebbianWorkerImpl := cognitive.NewHebbianWorker(cognitive.NewHebbianStoreAdapter(store))
	contradictWorkerImpl := cognitive.NewContradictWorker(cognitive.NewContradictStoreAdapter(store))
	confidenceWorkerImpl := cognitive.NewConfidenceWorker(cognitive.NewConfidenceStoreAdapter(store))

	// Create PAS transition worker, wiring it to the TransitionCache.
	transitionWorkerImpl := cognitive.NewTransitionWorker(ctx)
	actEngine.SetTransitionStore(store.TransitionCache())

	// Write-time twin check (COG-36): off | shadow | 1, default off. An
	// unrecognised value runs OFF, loudly — a switch that adds to write
	// responses must never turn on by accident.
	writeTwinMode, writeTwinOK := writetwin.ParseMode(os.Getenv("MUNINN_WRITE_RELATED"))
	if !writeTwinOK {
		slog.Warn("MUNINN_WRITE_RELATED has an unrecognised value; the write-time twin check stays off (use off, shadow or 1)",
			"value", os.Getenv("MUNINN_WRITE_RELATED"))
	} else if writeTwinMode != writetwin.Off {
		// The audit (muninn twin-audit) reads this line back as a ring
		// warm-up start: keep the message equal to writetwin.StartLogMsg.
		slog.Info(writetwin.StartLogMsg, "mode", writeTwinMode.String())
	}

	var replicaProbe func() bool
	var clusterWriteGate engine.WriteGate
	if coordinator != nil {
		replicaProbe = coordinator.IsFollower
		clusterWriteGate = func() error {
			if coordinator.IsLeader() {
				return nil
			}
			leaderID := coordinator.CortexID()
			var leaderAddr string
			if leaderID != "" && leaderID != clusterCfg.NodeID {
				for _, n := range coordinator.KnownNodes() {
					if n.NodeID == leaderID {
						leaderAddr = n.Addr
						break
					}
				}
			}
			return &mbp.NotLeaderError{
				Role:       string(coordinator.Role()),
				LeaderID:   leaderID,
				LeaderAddr: leaderAddr,
			}
		}
	}

	// Build engine API - pass the full worker implementations
	eng := engine.NewEngine(engine.EngineConfig{
		Store:            store,
		AuthStore:        authStore,
		FTSIndex:         ftsIndex,
		ActivationEngine: actEngine,
		TriggerSystem:    trigSystem,
		HebbianWorker:    hebbianWorkerImpl,
		ContradictWorker: contradictWorkerImpl.Worker,
		ConfidenceWorker: confidenceWorkerImpl.Worker,
		Embedder:         embedder,
		HNSWRegistry:     hnswRegistry,
		EmbedModelName:   embedModelName,
		// The persisted auth secret keys read-only query ids (ro2./ro1.) and the
		// label pipeline's credential/session hashes, so ids survive restarts.
		QueryIDSecret: sessionSecret,
		WriteTwinMode: writeTwinMode,
		ReplicaProbe:  replicaProbe,
		WriteGate:     clusterWriteGate,
	})

	eng.SetTransitionWorker(transitionWorkerImpl)

	latTracker := latency.New()
	eng.SetLatencyTracker(latTracker)

	var clusterCogMu sync.Mutex
	var clusterCogCancel context.CancelFunc
	var clusterCogHeb *cognitive.HebbianWorker
	var clusterCogTransition *cognitive.TransitionWorker
	var clusterCogWG sync.WaitGroup
	stopClusterCognitive := func() error {
		clusterCogMu.Lock()
		if clusterCogCancel != nil {
			clusterCogCancel()
			clusterCogCancel = nil
		}
		heb := clusterCogHeb
		clusterCogHeb = nil
		trans := clusterCogTransition
		clusterCogTransition = nil
		clusterCogMu.Unlock()
		if heb != nil {
			heb.Stop()
		}
		if trans != nil {
			trans.Stop()
		}
		clusterCogWG.Wait()
		return nil
	}
	var retroProcsMu sync.RWMutex
	var retroProcs []*plugin.RetroactiveProcessor

	// Wire cluster role change callbacks now that the engine exists.
	if coordinator != nil {
		// The COG-29 debt scan cache is bypassed on a positively-established
		// follower: replicated writes land below the store, so the cache's
		// invalidation counter never moves there (see
		// declaredContradictionsCached and #869).
		eng.SetReplicaProbe(coordinator.IsFollower)

		hebbianStore := cognitive.NewHebbianStoreAdapter(store)
		contradictStore := cognitive.NewContradictStoreAdapter(store)
		confidenceStore := cognitive.NewConfidenceStoreAdapter(store)

		coordinator.BeforeBecomingCortex = vaultCountResetAtPromotion(store)
		coordinator.OnBecameCortex = func(epoch uint64) {
			slog.Info("[cluster] node promoted to Cortex — starting cognitive workers", "epoch", epoch)
			_ = stopClusterCognitive()
			cogHeb := cognitive.NewHebbianWorker(hebbianStore)
			contra := cognitive.NewContradictWorker(contradictStore)
			conf := cognitive.NewConfidenceWorker(confidenceStore)
			eng.SetCognitiveWorkers(cogHeb, contra.Worker, conf.Worker)

			cogTransition := cognitive.NewTransitionWorker(ctx)
			eng.SetTransitionWorker(cogTransition)

			cogCtx, cogCancel := context.WithCancel(context.Background())
			clusterCogMu.Lock()
			clusterCogCancel = cogCancel
			clusterCogHeb = cogHeb
			clusterCogTransition = cogTransition
			clusterCogWG.Add(2)
			clusterCogMu.Unlock()
			go func() {
				defer clusterCogWG.Done()
				_ = contra.Worker.Run(cogCtx)
			}()
			go func() {
				defer clusterCogWG.Done()
				_ = conf.Worker.Run(cogCtx)
			}()

			retroProcsMu.RLock()
			for _, proc := range retroProcs {
				proc.Notify()
			}
			retroProcsMu.RUnlock()
		}
		coordinator.OnBecameLobe = func() {
			slog.Info("[cluster] node demoted to Lobe — stopping cognitive workers")
			_ = stopClusterCognitive()
			eng.ClearCognitiveWorkers()
		}
	}

	// Create wrapper for REST that handles the context
	restWrapper := rest.NewEngineWrapper(eng, hnswRegistry)

	if enrichPlugin != nil {
		eng.SetEnrichPlugin(enrichPlugin)
		if timeoutStr := os.Getenv("MUNINN_ENRICH_TIMEOUT"); timeoutStr != "" {
			if d, err := time.ParseDuration(timeoutStr); err == nil && d > 0 {
				eng.SetReplayEnrichTimeout(d)
				slog.Info("replay enrichment per-engram timeout configured", "timeout", d)
			} else if err != nil {
				slog.Warn("MUNINN_ENRICH_TIMEOUT invalid, ignoring", "value", timeoutStr, "err", err)
			}
		}
		if rew, ok := restWrapper.(*rest.RESTEngineWrapper); ok {
			rew.SetEnricher(enrichPlugin)
		}
		// Wire circuit-breaker state-change hook so transitions emit structured
		// log lines and update the plugin registry health status.
		if es, ok := enrichPlugin.(interface {
			SetBreakerStateChangeHook(interface {
				SetHealthy(name string, healthy bool)
				SetUnhealthy(name string, err error)
			})
		}); ok {
			es.SetBreakerStateChangeHook(pluginRegistry)
		}
	}

	streamRegistry := stream.NewRegistry(stream.DefaultConfig())
	authStore.RegisterRevocationHook(streamRegistry, func(principalKey, reason string) {
		streamRegistry.CancelByPrincipal(principalKey, reason)
	})

	// Build transport servers
	mbpServer := mbp.NewServer(*mbpAddr, eng, authStore, clientTLS)
	mbpServer.SetStreamRegistry(streamRegistry)
	corsOrigins := parseCORSOrigins(*corsOriginsFlag)
	enrichInfo := resolveEnrichInfo(savedPluginCfg)
	restServer := rest.NewServer(*restAddr, restWrapper, authStore, sessionSecret, corsOrigins, embedInfo, enrichInfo, pluginRegistry, *dataDir, clientTLS, rest.MCPInfo{
		Addr:     *mcpAddr,
		HasToken: *mcpToken != "",
	})
	restServer.SetStreamRegistry(streamRegistry)
	restServer.SetBootNonce(bootNonce)
	restServer.SetVersion(muninnVersion())

	auditLogger := buildAuditLogger(*dataDir)
	if auditLogger != nil {
		restServer.SetAuditLogger(auditLogger)
	}

	// Shared plugin store — bridges raw storage to the plugin.PluginStore interface.
	// Created here so it can be shared by the MCP adapter (RetryEnrich) and both
	// retroactive processors (embed + enrich) which are started below.
	pStore := plugin.NewStoreAdapter(store, hnswRegistry)

	// Build MCP server
	mcpAdapter := mcp.NewEngineAdapter(eng, enrichPlugin, pStore)
	// capAuth wires the live *auth.Store as the cap_ capability validator AND
	// (via type assertion inside mcp.New) the create-workflow-vault handler's
	// store for SetVaultConfig + GenerateCapability. With this, cap_ tokens
	// authenticate on every transport and muninn_create_workflow_vault (opt-in
	// via MUNINN_AGENT_VAULT_CREATE) can mint workflow capabilities (RFC #597).
	mcpServer := mcp.New(*mcpAddr, mcpAdapter, *mcpToken, authStore, authStore, clientTLS)
	mcpServer.SetStreamRegistry(streamRegistry)
	mcpServer.SetCursorSecret(sessionSecret)
	mcpServer.SetBootNonce(bootNonce)
	// muninn_status health folds in the same storage-writability probe that
	// REST /api/health reports as db_writable.
	mcpServer.SetStorageWritableProbe(restServer.DBWritable)

	// Build gRPC server
	grpcAdapter := grpcpkg.NewEngineAdapter(eng)
	grpcServer := grpcpkg.NewServer(*grpcAddr, grpcAdapter, authStore, clientTLS)
	grpcServer.SetStreamRegistry(streamRegistry)

	// Signal handling. SIGHUP (#850) reopens the log file when --log-file/
	// MUNINN_LOG_FILE is configured (reopener above) and does not affect
	// shutdown; SIGINT/SIGTERM request graceful shutdown on the first
	// occurrence and force an immediate exit on a second. All routing
	// decisions live in handleServerSignal so they're unit-testable without
	// a running server.
	//
	// SIGHUP is included in signal.Notify unconditionally — it compiles
	// cleanly on Windows (the Go runtime defines syscall.SIGHUP there) even
	// though Windows has no process-signal equivalent to deliver it, so the
	// reopen path is simply unreachable there. Chosen over SIGUSR1: SIGHUP
	// is the long-standing convention for "reopen"/"reload" (syslog, nginx,
	// Apache), nothing in this codebase used it already, and — unlike
	// SIGHUP — syscall.SIGUSR1 does not exist on the Windows build of the
	// syscall package at all, so using it would need a build-tagged stub
	// merely to keep the symbol name available.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	var sigReopener logReopener
	if reopener != nil {
		sigReopener = reopener
	}
	go func() {
		shutdownRequested := false
		for sig := range sigCh {
			handleServerSignal(sig, sigReopener, cancel, &shutdownRequested, os.Exit)
		}
	}()

	var metricsSrv *http.Server
	if metricsLn := bound.Take("metrics"); metricsLn != nil {
		prometheus.MustRegister(metrics.NewVaultEngramCollector(store))
		metricsSrv = metrics.ServeListener(ctx, metricsLn)
		slog.Info("metrics server starting", "addr", metricsLn.Addr().String())
	}

	startCoordinator := func(coord *replication.ClusterCoordinator, ln net.Listener) {
		go func() {
			defer ln.Close()
			go func() {
				<-ctx.Done()
				_ = ln.Close()
			}()
			slog.Info("[cluster] TCP listener started", "addr", ln.Addr().String())
			for {
				conn, err := ln.Accept()
				if err != nil {
					select {
					case <-ctx.Done():
						return
					default:
						log.Printf("[cluster] accept error: %v", err)
						time.Sleep(10 * time.Millisecond)
						continue
					}
				}
				go coord.ServeConn(conn)
			}
		}()
		go func() {
			if err := coord.Run(ctx); err != nil && err != context.Canceled {
				slog.Error("[cluster] coordinator exited", "err", err)
			}
		}()
	}

	if coordinator != nil {
		if clusterLn := bound.Take("cluster"); clusterLn != nil {
			startCoordinator(coordinator, clusterLn)
		}
	}

	// Wire coordinator to REST server so admin cluster endpoints work.
	if coordinator != nil {
		restServer.SetCoordinator(coordinator)
	}

	// Cluster single-writer gate (#596). Installed only in cluster mode: a
	// standalone server keeps a nil gate everywhere and is completely unaffected.
	//
	// One gate function, four surfaces. The engine and the auth store hold it as
	// the transport-agnostic backstop (so the embedded Go library and any future
	// transport inherit it); REST and MCP additionally hold it at the request
	// boundary so they can answer with a precise status/JSON-RPC error and the
	// leader hint instead of a generic failure. gRPC and MBP map the engine's
	// error at their own error boundaries.
	if coordinator != nil {
		gate := clusterWriteGate
		eng.SetWriteGate(gate)
		authStore.SetWriteGate(gate)
		restServer.SetWriteGate(gate)
		mcpServer.SetWriteGate(gate)

		// Configuration must travel the same replication path as engrams
		// (#596 issue 2 / #631 claim 2): vault configs carry per-vault
		// plasticity, and API keys minted on the Cortex have to exist on the
		// Lobes or they return 401 there.
		authStore.SetReplicator(func(op uint8, key, value []byte) error {
			_, err := repLog.Append(replication.WALOp(op), key, value)
			return err
		})

		// Forward cognitive side effects from Lobe to Cortex. This seam existed
		// (Engine.SetCoordinator / ForwardCognitiveEffects) but was never called
		// from the server, so it was dead in the shipped binary.
		eng.SetCoordinator(coordinator, clusterCfg.NodeID)
	}

	// There is deliberately no runtime coordinator factory (#628). The storage
	// layer's replication hook is captured in storeCfg.RepLogAppend above, and
	// only when clustering was already enabled at boot. A coordinator created
	// later would be attached to a replication log that nothing appends to —
	// enabled-looking and unable to replicate a single write. POST
	// /api/admin/cluster/enable persists the config and answers 202
	// restart_required; the coordinator is built here, at boot, or not at all.

	// Start GroupCommitter
	go gc.Run(ctx)

	// Start trigger system event loop (must start before engines begin writing).
	trigSystem.Start(ctx)

	// Start cognitive workers.
	// HebbianWorker auto-starts its own goroutine in NewHebbianWorker; do NOT call Run again.
	contradictDone := make(chan struct{})
	go func() {
		defer close(contradictDone)
		_ = contradictWorkerImpl.Worker.Run(ctx)
	}()
	confidenceDone := make(chan struct{})
	go func() {
		defer close(confidenceDone)
		_ = confidenceWorkerImpl.Worker.Run(ctx)
	}()

	// Start retroactive embed processor if a real embedder is configured.
	// It runs continuously, picking up newly written engrams via Notify() or its poll ticker.
	var retroProcessor *plugin.RetroactiveProcessor
	if embedPlugin != nil {
		retroProcessor = plugin.NewRetroactiveProcessor(pStore, embedPlugin, plugin.DigestEmbed)
		if coordinator != nil {
			retroProcessor.SetReplicaProbe(coordinator.IsFollower)
		}
		// Re-evaluate push subscriptions once each engram's embedding lands (#512),
		// so vector-scored matches on freshly-written engrams are not missed.
		retroProcessor.SetOnEmbed(eng.ReevaluatePushOnEmbed)
		// Feed the write-time twin ring (COG-36) the exact vector each write
		// was stored and indexed with. A no-op when the check is off.
		if writeTwinMode != writetwin.Off {
			retroProcessor.SetOnEmbedded(eng.WriteTwinOnEmbedded)
			eng.SetWriteTwinFeed(retroProcessor)
		}
		retroProcsMu.Lock()
		retroProcs = append(retroProcs, retroProcessor)
		retroProcsMu.Unlock()
		retroProcessor.Start(ctx)
		if coordinator != nil && coordinator.IsLeader() {
			retroProcessor.Notify()
		}
		slog.Info("retroactive embed processor started")
	}

	// Start retroactive enrich processor if an enrich plugin is configured.
	// Without this processor, auto-enrichment never fires (issue #113 bug 1).
	var enrichProcessor *plugin.RetroactiveProcessor
	if enrichPlugin != nil {
		enrichProcessor = plugin.NewRetroactiveProcessor(pStore, enrichPlugin, plugin.DigestEnrich)
		if coordinator != nil {
			enrichProcessor.SetReplicaProbe(coordinator.IsFollower)
		}
		retroProcsMu.Lock()
		retroProcs = append(retroProcs, enrichProcessor)
		retroProcsMu.Unlock()
		enrichProcessor.Start(ctx)
		if coordinator != nil && coordinator.IsLeader() {
			enrichProcessor.Notify()
		}
		slog.Info("retroactive enrich processor started")
	}

	// Wire engine → processors: chain Notify calls so every Write wakes all active workers.
	switch {
	case retroProcessor != nil && enrichProcessor != nil:
		embedNotify := retroProcessor.Notify
		enrichNotify := enrichProcessor.Notify
		eng.SetOnWrite(func() { embedNotify(); enrichNotify() })
	case retroProcessor != nil:
		eng.SetOnWrite(retroProcessor.Notify)
	case enrichProcessor != nil:
		eng.SetOnWrite(enrichProcessor.Notify)
	}

	// Register every active processor with the engine. ClearVault uses this
	// list as a correctness-critical admission fence; observability also reads
	// processor stats from it.
	var activeRetroProcs []*plugin.RetroactiveProcessor
	if retroProcessor != nil {
		activeRetroProcs = append(activeRetroProcs, retroProcessor)
	}
	if enrichProcessor != nil {
		activeRetroProcs = append(activeRetroProcs, enrichProcessor)
	}
	eng.SetRetroactiveProcessors(activeRetroProcs...)

	probeStopCtx, probeStopCancel := context.WithTimeout(context.Background(), time.Second)
	stopStartupProbes(probeStopCtx)
	probeStopCancel()

	errCh := make(chan error, 5)
	mbpLn := bound.Take("mbp")
	restLn := bound.Take("rest")
	grpcLn := bound.Take("grpc")
	mcpLn := bound.Take("mcp")
	uiLn := bound.Take("ui")

	go func() {
		slog.Info("MBP server starting", "addr", mbpLn.Addr().String())
		if err := mbpServer.ServeListener(ctx, mbpLn); err != nil {
			errCh <- err
		}
	}()

	go func() {
		slog.Info("REST server starting", "addr", restLn.Addr().String())
		if err := restServer.ServeListener(ctx, restLn); err != nil {
			errCh <- err
		}
	}()

	go func() {
		slog.Info("gRPC server starting", "addr", grpcLn.Addr().String())
		if err := grpcServer.ServeListener(ctx, grpcLn); err != nil {
			slog.Error("gRPC server error", "err", err)
		}
	}()

	go func() {
		slog.Info("mcp listening", "addr", mcpLn.Addr().String())
		if err := mcpServer.ServeListener(mcpLn); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	uiSrv, err := ui.NewServer(webFS, restWrapper, restServer.Handler(), authStore, sessionSecret, ring, clientTLS, corsOrigins)
	if err != nil {
		slog.Error("create ui server", "err", err)
		os.Exit(1)
	}
	uiSrv.SetStreamRegistry(streamRegistry)
	if auditLogger != nil {
		uiSrv.SetAuditLogger(auditLogger)
	}
	if err := uiSrv.StartListener(ctx, uiLn); err != nil {
		slog.Error("start ui server", "err", err)
		os.Exit(1)
	}
	slog.Info("UI server listening", "addr", uiLn.Addr().String())

	logUnconfiguredVaults(store.ListVaultNames, authStore.UnconfiguredVaults)

	// Upgrade notice: warn operators if data exists but no vault configs are set.
	// This detects the scenario where an operator upgraded from a version that
	// defaulted vaults to public, and now all vaults are locked (fail-closed).
	if authStore.AdminExists() {
		cfgs, err := authStore.ListVaultConfigs()
		if err == nil && len(cfgs) == 0 {
			fmt.Fprint(os.Stderr, vaultUpgradeWarning)
		}
	}

	slog.Info("MuninnDB started")

	// Start automated backup scheduler if both interval and directory are configured.
	var backupDone <-chan struct{}
	if backupIntervalDur > 0 && *backupDir != "" {
		sched := backup.New(backup.Config{
			Interval:  backupIntervalDur,
			BackupDir: *backupDir,
			Retain:    *backupRetain,
			DataDir:   *dataDir,
		}, eng)
		backupDone = sched.Start(ctx)
		slog.Info("backup scheduler started",
			"interval", backupIntervalDur,
			"dir", *backupDir,
			"retain", *backupRetain,
		)
	}

	select {
	case <-ctx.Done():
	case err := <-errCh:
		slog.Error("server error", "err", err)
		cancel()
	}

	slog.Info("shutting down")
	transports := []transportShutdown{
		{name: "mbp", shutdown: mbpServer.Shutdown, forceClose: mbpServer.Close},
		{name: "rest", shutdown: restServer.Shutdown, forceClose: restServer.Close},
		{name: "grpc", shutdown: grpcServer.Shutdown, forceClose: func() error { grpcServer.ForceStop(); return nil }},
		{name: "mcp", shutdown: mcpServer.Shutdown, forceClose: mcpServer.Close},
		{name: "ui", shutdown: uiSrv.Stop, forceClose: uiSrv.Close},
	}
	if metricsSrv != nil {
		transports = append(transports, transportShutdown{
			name:       "metrics",
			shutdown:   metricsSrv.Shutdown,
			forceClose: metricsSrv.Close,
		})
	}
	var bgWorkers []namedStop
	if retroProcessor != nil {
		bgWorkers = append(bgWorkers, namedStop{name: "retro_embed", stop: func() error { retroProcessor.Stop(); return nil }})
	}
	if enrichProcessor != nil {
		bgWorkers = append(bgWorkers, namedStop{name: "retro_enrich", stop: func() error { enrichProcessor.Stop(); return nil }})
	}
	if enrichPlugin != nil {
		if closer, ok := enrichPlugin.(interface{ Close() error }); ok {
			bgWorkers = append(bgWorkers, namedStop{name: "enrich_plugin", stop: closer.Close})
		}
	}
	if coordinator != nil {
		bgWorkers = append(bgWorkers, namedStop{name: "cluster_coordinator", stop: coordinator.Stop})
	}
	if backupDone != nil {
		bgWorkers = append(bgWorkers, namedStop{
			name: "backup_scheduler",
			stop: func() error {
				<-backupDone
				return nil
			},
		})
	}
	plan := shutdownPlan{
		markNotReady:      func() { restServer.SetReady(false) },
		streamRegistry:    streamRegistry,
		cancelServer:      cancel,
		transports:        transports,
		backgroundWorkers: bgWorkers,
		stopEngine:        eng.Stop,
		cognitiveWorkers: []namedStop{
			{name: "hebbian", stop: func() error { hebbianWorkerImpl.Stop(); return nil }},
			{name: "transition", stop: func() error { transitionWorkerImpl.Stop(); return nil }},
			{name: "contradict", stop: func() error { <-contradictDone; return nil }},
			{name: "confidence", stop: func() error { <-confidenceDone; return nil }},
			{name: "cluster_cognitive", stop: stopClusterCognitive},
		},
		closeStore:      store.Close,
		stopGroupCommit: gc.Stop,
	}
	if auditLogger != nil {
		plan.closeAudit = auditLogger.Close
	}
	if err := runGracefulShutdown(plan); err != nil {
		if errors.Is(err, errShutdownPhase4Timeout) || errors.Is(err, errShutdownIncomplete) {
			slog.Error("shutdown did not complete cleanly; forcing exit without clean marker", "err", err)
			os.Exit(1)
		}
		slog.Error("shutdown completed with errors", "err", err)
	} else {
		slog.Info("shutdown complete")
	}
}
