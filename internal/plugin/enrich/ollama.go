package enrich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/plugin"
)

type OllamaLLMProvider struct {
	client  *http.Client
	baseURL string
	model   string
}

type ollamaChatRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Stream   bool            `json:"stream"`
	Format   any             `json:"format,omitempty"`
	Options  ollamaOptions   `json:"options,omitempty"`
}

type ollamaMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ollamaOptions struct {
	Temperature float32 `json:"temperature,omitempty"`
	NumPredict  int     `json:"num_predict,omitempty"`
}

type ollamaChatResponse struct {
	Message    ollamaMessage `json:"message"`
	DoneReason string        `json:"done_reason,omitempty"`
}

func NewOllamaLLMProvider() *OllamaLLMProvider {
	return &OllamaLLMProvider{
		client: &http.Client{
			Timeout:   300 * time.Second,
			Transport: plugin.WrapTransport(nil),
		},
	}
}

func (p *OllamaLLMProvider) Name() string {
	return "ollama"
}

func (p *OllamaLLMProvider) Init(ctx context.Context, cfg LLMProviderConfig) error {
	p.baseURL = cfg.BaseURL
	p.model = cfg.Model

	_, err := p.CompleteStructured(ctx, CompletionRequest{
		System:    "You are a helpful assistant.",
		User:      "Say 'OK' only.",
		MaxTokens: 64,
	})
	if err != nil {
		return fmt.Errorf("ollama connectivity check failed: %w", err)
	}

	return nil
}

func (p *OllamaLLMProvider) Complete(ctx context.Context, system, user string) (string, error) {
	resp, err := p.CompleteStructured(ctx, CompletionRequest{
		System:    system,
		User:      user,
		MaxTokens: TokensSummaryV1,
	})
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

func (p *OllamaLLMProvider) CompleteStructured(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		if req.Schema != nil && req.Schema.MaxTokens > 0 {
			maxTokens = req.Schema.MaxTokens
		} else {
			maxTokens = TokensSummaryV1
		}
	}

	wireReq := ollamaChatRequest{
		Model:  p.model,
		Stream: false,
		Messages: []ollamaMessage{
			{Role: "system", Content: req.System},
			{Role: "user", Content: req.User},
		},
		Options: ollamaOptions{
			Temperature: 0.0,
			NumPredict:  maxTokens,
		},
	}
	if req.Schema != nil {
		wireReq.Format = req.Schema.JSONSchema
	}

	body, err := json.Marshal(wireReq)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		p.baseURL+"/api/chat",
		bytes.NewReader(body),
	)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")

	if req.ConsumeCall != nil {
		if err := req.ConsumeCall(); err != nil {
			return CompletionResponse{}, err
		}
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return CompletionResponse{}, providerTransportError(p.Name(), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return CompletionResponse{}, providerHTTPError(p.Name(), resp)
	}

	var chatResp struct {
		Message *struct {
			Role    string  `json:"role"`
			Content *string `json:"content"`
		} `json:"message"`
		DoneReason string `json:"done_reason,omitempty"`
	}
	if err := decodeProviderJSONResponse(p.Name(), resp.Body, &chatResp); err != nil {
		return CompletionResponse{}, err
	}
	if chatResp.Message == nil {
		return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("ollama response missing message"))
	}
	reason := normalizeOllamaDoneReason(chatResp.DoneReason)
	if chatResp.Message.Content == nil || strings.TrimSpace(*chatResp.Message.Content) == "" {
		if reason == FinishReasonLength {
			return CompletionResponse{FinishReason: FinishReasonLength}, nil
		}
		return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("ollama response missing message content"))
	}

	return CompletionResponse{
		Content:      *chatResp.Message.Content,
		FinishReason: reason,
	}, nil
}

func normalizeOllamaDoneReason(raw string) FinishReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop":
		return FinishReasonStop
	case "length":
		return FinishReasonLength
	default:
		return FinishReasonUnknown
	}
}

func (p *OllamaLLMProvider) Close() error {
	p.client.CloseIdleConnections()
	return nil
}
