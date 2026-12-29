package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/scrypster/muninndb/internal/embedlane"
	"github.com/scrypster/muninndb/internal/plugin"
)

// OllamaProvider implements Provider for local Ollama instances.
// It probes /api/embed (batch endpoint) on Init; falls back to legacy
// /api/embeddings (single-text) when /api/embed returns 404.
type OllamaProvider struct {
	embeddingClient
	batchLane    *embedLane
	batchSize    int
	useLegacyAPI bool // true when Ollama version lacks /api/embed
	hasGPU       bool // true when /api/ps reports size_vram > 0
}

// Legacy single-text structs (for /api/embeddings)
type ollamaEmbedRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
}

type ollamaEmbedResponse struct {
	Embedding embedding `json:"embedding"`
}

// Batch structs (for /api/embed)
type ollamaBatchEmbedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type ollamaBatchEmbedResponse struct {
	Embeddings embeddingRows `json:"embeddings"`
}

// Hardware detection struct (for /api/ps)
type ollamaPSModel struct {
	Name     string `json:"name"`
	SizeVRAM int64  `json:"size_vram"`
}

type ollamaPSResponse struct {
	Models []ollamaPSModel `json:"models"`
}

type ollamaShowRequest struct {
	Name string `json:"name"`
}

type ollamaShowResponse struct {
	ModelInfo map[string]any `json:"model_info"`
}

func (p *OllamaProvider) Name() string {
	return "ollama"
}

func (p *OllamaProvider) Init(ctx context.Context, cfg ProviderHTTPConfig) (int, error) {
	if err := p.configure(p.Name(), cfg); err != nil {
		return 0, err
	}
	p.batchLane = newEmbedLane(p.Name(), "batch")

	// Probe connectivity with root GET
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, "GET", p.baseURL, nil)
	if err != nil {
		return 0, fmt.Errorf("cannot connect to Ollama at %s — is it running? (%w)", p.baseURL, err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("cannot connect to Ollama at %s — is it running? (%w)", p.baseURL, err)
	}
	resp.Body.Close()

	// Probe model context length (best-effort, warns on small windows)
	p.probeContextLength(ctx)

	// Probe embed endpoint. Tries /api/embed (batch) first; falls back to
	// /api/embeddings (legacy single-text) on 404.
	dim, err := p.probeEmbedEndpoint(ctx)
	if err != nil {
		return 0, err
	}

	// Hardware detection — Ollama loads models lazily; model is guaranteed
	// loaded at this point because probeEmbedEndpoint embedded a text.
	p.detectHardware(ctx)

	return dim, nil
}

// probeEmbedEndpoint tries POST /api/embed with a single-element input array.
// On 404, sets useLegacyAPI=true and falls back to probing /api/embeddings.
func (p *OllamaProvider) probeEmbedEndpoint(ctx context.Context) (int, error) {
	probe := func() (embeddingRows, error) {
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return p.postEmbeddings(probeCtx, []string{dimensionProbe})
	}

	p.useLegacyAPI = false
	rows, err := probe()
	if providerErr, ok := errors.AsType[*plugin.ProviderError](err); ok && providerErr.StatusCode == http.StatusNotFound {
		p.useLegacyAPI = true
		rows, err = probe()
	}
	return p.finishProbe(rows, err)
}

// detectHardware calls GET /api/ps to detect GPU acceleration.
// Silently defaults to hasGPU=false on any error (best-effort).
func (p *OllamaProvider) detectHardware(ctx context.Context) {
	psCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(psCtx, "GET", p.baseURL+"/api/ps", nil)
	if err != nil {
		return
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return
	}

	var ps ollamaPSResponse
	if err := json.NewDecoder(resp.Body).Decode(&ps); err != nil {
		return
	}

	for _, m := range ps.Models {
		if m.SizeVRAM > 0 {
			p.hasGPU = true
			slog.Info("Ollama GPU detected", "model", m.Name, "size_vram", m.SizeVRAM)
			return
		}
	}
}

// HardwareAccelerated reports whether Ollama detected GPU usage on Init.
func (p *OllamaProvider) HardwareAccelerated() bool {
	return p.hasGPU
}

func (p *OllamaProvider) EmbedBatch(ctx context.Context, texts []string) ([]float32, error) {
	query := embedlane.IsQuery(ctx) && len(texts) <= embedlane.MaxQueryTexts
	var result []float32
	for chunk := range slices.Chunk(texts, p.MaxBatchSize()) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rows, err := p.embedRequest(ctx, chunk, query)
		if err != nil {
			return nil, err
		}
		if err := rows.validate(p.Name(), len(chunk), p.dimension); err != nil {
			return nil, err
		}
		if result == nil {
			total, err := CheckedFlatLen(len(texts), p.dimension)
			if err != nil {
				return nil, fmt.Errorf("%s embed: %w", p.Name(), err)
			}
			result = make([]float32, 0, total)
		}
		for _, row := range rows {
			result = append(result, row...)
		}
	}
	return result, nil
}

func (p *OllamaProvider) embedRequest(ctx context.Context, texts []string, query bool) (embeddingRows, error) {
	if !query {
		if err := p.batchLane.acquire(ctx); err != nil {
			return nil, err
		}
		defer p.batchLane.release()
	}
	timeout := 30*time.Second + time.Duration(len(texts))*10*time.Second
	if query {
		timeout = defaultHTTPTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	return p.postEmbeddings(reqCtx, texts)
}

func (p *OllamaProvider) postEmbeddings(ctx context.Context, texts []string) (embeddingRows, error) {
	if p.useLegacyAPI {
		request := ollamaEmbedRequest{Model: p.model, Prompt: texts[0]}
		var reply ollamaEmbedResponse
		if err := p.post(ctx, "/api/embeddings", request, &reply); err != nil {
			return nil, err
		}
		return embeddingRows{reply.Embedding}, nil
	}
	request := ollamaBatchEmbedRequest{Model: p.model, Input: texts}
	var reply ollamaBatchEmbedResponse
	if err := p.post(ctx, "/api/embed", request, &reply); err != nil {
		return nil, err
	}
	return reply.Embeddings, nil
}

func (p *OllamaProvider) MaxBatchSize() int {
	if p.useLegacyAPI {
		return 1
	}
	if p.batchSize > 0 {
		return p.batchSize
	}
	return 8
}

// probeContextLength queries /api/show for model context window size.
// Logs a warning when context window < 2048 tokens (risks silent truncation).
func (p *OllamaProvider) probeContextLength(ctx context.Context) {
	showCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	body, _ := json.Marshal(ollamaShowRequest{Name: p.model})
	req, err := http.NewRequestWithContext(showCtx, "POST", p.baseURL+"/api/show", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return
	}

	var show ollamaShowResponse
	if err := json.NewDecoder(resp.Body).Decode(&show); err != nil {
		return
	}

	const warnThreshold = 2048
	for k, v := range show.ModelInfo {
		if k != "llama.context_length" && k != "bert.context_length" &&
			k != "nomic_bert.context_length" && k != "qwen2.context_length" {
			continue
		}
		switch n := v.(type) {
		case float64:
			if int(n) < warnThreshold {
				slog.Warn("Ollama model has a small context window — long engrams may be truncated",
					"model", p.model,
					"context_length", int(n),
					"recommended_minimum", warnThreshold)
			} else {
				slog.Info("Ollama context length", "model", p.model, "context_length", int(n))
			}
		}
		return
	}
}
