package enrich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
)

type OpenAILLMProvider struct {
	client             *http.Client
	baseURL            string
	model              string
	apiKey             string
	fallbackJSONObject atomic.Bool
}

type openaiChatRequest struct {
	Model          string                `json:"model"`
	Messages       []openaiMessage       `json:"messages"`
	Temperature    float32               `json:"temperature"`
	MaxTokens      int                   `json:"max_tokens,omitempty"`
	ResponseFormat *openaiResponseFormat `json:"response_format,omitempty"`
}

type openaiMessage struct {
	Role      string          `json:"role"`
	Content   string          `json:"content"`
	Refusal   string          `json:"refusal,omitempty"`
	Reasoning json.RawMessage `json:"reasoning,omitempty"`
}

type openaiJSONSchemaSpec struct {
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema map[string]any `json:"schema"`
}

type openaiResponseFormat struct {
	Type       string                `json:"type"`
	JSONSchema *openaiJSONSchemaSpec `json:"json_schema,omitempty"`
}

type openaiChoice struct {
	Message      openaiMessage `json:"message"`
	FinishReason string        `json:"finish_reason,omitempty"`
}

type openaiChatResponse struct {
	Choices []openaiChoice `json:"choices"`
}

func NewOpenAILLMProvider() *OpenAILLMProvider {
	return &OpenAILLMProvider{
		client: &http.Client{
			Timeout:   300 * time.Second,
			Transport: plugin.WrapTransport(nil),
		},
	}
}

func (p *OpenAILLMProvider) Name() string {
	return "openai"
}

func (p *OpenAILLMProvider) Init(ctx context.Context, cfg LLMProviderConfig) error {
	p.baseURL = cfg.BaseURL
	p.model = cfg.Model
	p.apiKey = cfg.APIKey

	if p.apiKey == "" {
		return fmt.Errorf("%w: openai provider requires API key", provider.ErrConfigInvalid)
	}

	_, err := p.CompleteStructured(ctx, CompletionRequest{
		System:    "You are a connectivity probe. Respond with valid JSON only.",
		User:      `{"ok":true}`,
		MaxTokens: 64,
	})
	if err != nil {
		return fmt.Errorf("openai connectivity check failed: %w", err)
	}

	return nil
}

func (p *OpenAILLMProvider) Complete(ctx context.Context, system, user string) (string, error) {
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

func (p *OpenAILLMProvider) CompleteStructured(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		if req.Schema != nil && req.Schema.MaxTokens > 0 {
			maxTokens = req.Schema.MaxTokens
		} else {
			maxTokens = TokensSummaryV1
		}
	}

	useJSONSchema := req.Schema != nil && !p.fallbackJSONObject.Load()
	resp, err := p.doChat(ctx, req.System, req.User, maxTokens, req.Schema, useJSONSchema, req.ConsumeCall)
	if err != nil && useJSONSchema {
		var provErr *plugin.ProviderError
		if errors.As(err, &provErr) && provErr.StatusCode == http.StatusBadRequest {
			fallbackResp, fallbackErr := p.doChat(ctx, req.System, req.User, maxTokens, nil, false, req.ConsumeCall)
			if fallbackErr == nil {
				p.fallbackJSONObject.Store(true)
				return fallbackResp, nil
			}
			return CompletionResponse{}, fallbackErr
		}
	}
	return resp, err
}

func (p *OpenAILLMProvider) doChat(ctx context.Context, system, user string, maxTokens int, schema *StageSchema, useJSONSchema bool, consumeCall func() error) (CompletionResponse, error) {
	if consumeCall != nil {
		if err := consumeCall(); err != nil {
			return CompletionResponse{}, err
		}
	}
	format := &openaiResponseFormat{Type: "json_object"}
	if useJSONSchema && schema != nil {
		format = &openaiResponseFormat{
			Type: "json_schema",
			JSONSchema: &openaiJSONSchemaSpec{
				Name:   schema.ToolName,
				Strict: true,
				Schema: schema.JSONSchema,
			},
		}
	}

	wireReq := openaiChatRequest{
		Model:       p.model,
		Temperature: 0.0,
		MaxTokens:   maxTokens,
		Messages: []openaiMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		ResponseFormat: format,
	}

	body, err := json.Marshal(wireReq)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		p.baseURL+"/v1/chat/completions",
		bytes.NewReader(body),
	)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return CompletionResponse{}, providerTransportError(p.Name(), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return CompletionResponse{}, providerHTTPError(p.Name(), resp)
	}

	var chatResp struct {
		Choices []struct {
			Message *struct {
				Role      string          `json:"role"`
				Content   *string         `json:"content"`
				Refusal   string          `json:"refusal,omitempty"`
				Reasoning json.RawMessage `json:"reasoning,omitempty"`
			} `json:"message"`
			FinishReason string `json:"finish_reason,omitempty"`
		} `json:"choices"`
	}
	if err := decodeProviderJSONResponse(p.Name(), resp.Body, &chatResp); err != nil {
		return CompletionResponse{}, err
	}

	if len(chatResp.Choices) == 0 {
		return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("openai response has no choices"))
	}

	choice := chatResp.Choices[0]
	refusal := ""
	if choice.Message != nil {
		refusal = choice.Message.Refusal
	}
	reason := normalizeOpenAIFinishReason(choice.FinishReason, refusal)
	if reason == FinishReasonRefusal {
		return CompletionResponse{FinishReason: FinishReasonRefusal}, nil
	}
	if choice.Message == nil {
		if reason == FinishReasonLength {
			return CompletionResponse{FinishReason: FinishReasonLength}, nil
		}
		return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("openai response choice missing message"))
	}

	msg := choice.Message
	if msg.Content != nil {
		if content := strings.TrimSpace(*msg.Content); content != "" {
			return CompletionResponse{Content: content, FinishReason: reason}, nil
		}
	}
	reasoning, err := reasoningPayload(msg.Reasoning)
	if err != nil {
		return CompletionResponse{}, providerEnvelopeError(p.Name(), fmt.Errorf("failed to parse openai reasoning payload: %w", err))
	}
	if reasoning != "" {
		return CompletionResponse{Content: reasoning, FinishReason: reason}, nil
	}
	if reason == FinishReasonLength {
		return CompletionResponse{FinishReason: FinishReasonLength}, nil
	}

	return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("openai response has no content or reasoning"))
}

func normalizeOpenAIFinishReason(raw, refusal string) FinishReason {
	if strings.TrimSpace(refusal) != "" {
		return FinishReasonRefusal
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop":
		return FinishReasonStop
	case "length":
		return FinishReasonLength
	case "content_filter":
		return FinishReasonRefusal
	case "tool_calls", "function_call":
		return FinishReasonTool
	default:
		return FinishReasonUnknown
	}
}

func reasoningPayload(raw json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", err
		}
		return strings.TrimSpace(value), nil
	}
	return trimmed, nil
}

func (p *OpenAILLMProvider) Close() error {
	p.client.CloseIdleConnections()
	return nil
}
