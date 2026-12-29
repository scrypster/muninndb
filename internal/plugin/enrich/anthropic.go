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
	"github.com/scrypster/muninndb/internal/provider"
)

type AnthropicLLMProvider struct {
	client  *http.Client
	baseURL string
	model   string
	apiKey  string
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

type anthropicMessagesRequest struct {
	Model      string               `json:"model"`
	MaxTokens  int                  `json:"max_tokens"`
	System     string               `json:"system"`
	Messages   []anthropicMessage   `json:"messages"`
	Tools      []anthropicTool      `json:"tools,omitempty"`
	ToolChoice *anthropicToolChoice `json:"tool_choice,omitempty"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

type anthropicMessagesResponse struct {
	Content    []anthropicContentBlock `json:"content"`
	StopReason string                  `json:"stop_reason,omitempty"`
}

func NewAnthropicLLMProvider() *AnthropicLLMProvider {
	return &AnthropicLLMProvider{
		client: &http.Client{
			Timeout:   300 * time.Second,
			Transport: plugin.WrapTransport(nil),
		},
	}
}

func (p *AnthropicLLMProvider) Name() string {
	return "anthropic"
}

func (p *AnthropicLLMProvider) Init(ctx context.Context, cfg LLMProviderConfig) error {
	p.baseURL = cfg.BaseURL
	p.model = cfg.Model
	p.apiKey = cfg.APIKey

	if p.apiKey == "" {
		return fmt.Errorf("%w: anthropic provider requires API key", provider.ErrConfigInvalid)
	}

	_, err := p.CompleteStructured(ctx, CompletionRequest{
		System:    "You are a helpful assistant.",
		User:      "Say 'OK' only.",
		MaxTokens: 64,
	})
	if err != nil {
		return fmt.Errorf("anthropic connectivity check failed: %w", err)
	}

	return nil
}

func (p *AnthropicLLMProvider) Complete(ctx context.Context, system, user string) (string, error) {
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

func (p *AnthropicLLMProvider) CompleteStructured(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		if req.Schema != nil && req.Schema.MaxTokens > 0 {
			maxTokens = req.Schema.MaxTokens
		} else {
			maxTokens = TokensSummaryV1
		}
	}

	wireReq := anthropicMessagesRequest{
		Model:     p.model,
		MaxTokens: maxTokens,
		System:    req.System,
		Messages: []anthropicMessage{
			{Role: "user", Content: req.User},
		},
	}
	if req.Schema != nil {
		wireReq.Tools = []anthropicTool{
			{
				Name:        req.Schema.ToolName,
				Description: req.Schema.Description,
				InputSchema: req.Schema.JSONSchema,
			},
		}
		wireReq.ToolChoice = &anthropicToolChoice{
			Type: "tool",
			Name: req.Schema.ToolName,
		}
	}

	body, err := json.Marshal(wireReq)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		p.baseURL+"/v1/messages",
		bytes.NewReader(body),
	)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", p.apiKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")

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

	var messagesResp struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  *string         `json:"text,omitempty"`
			Name  string          `json:"name,omitempty"`
			Input json.RawMessage `json:"input,omitempty"`
		} `json:"content"`
		StopReason string `json:"stop_reason,omitempty"`
	}
	if err := decodeProviderJSONResponse(p.Name(), resp.Body, &messagesResp); err != nil {
		return CompletionResponse{}, err
	}

	reason := normalizeAnthropicStopReason(messagesResp.StopReason)
	if reason == FinishReasonRefusal {
		return CompletionResponse{FinishReason: FinishReasonRefusal}, nil
	}

	if len(messagesResp.Content) == 0 {
		if reason == FinishReasonLength {
			return CompletionResponse{FinishReason: FinishReasonLength}, nil
		}
		return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("anthropic response has no content"))
	}

	if req.Schema != nil {
		sawMatchingTool := false
		for _, block := range messagesResp.Content {
			if block.Type == "tool_use" && (block.Name == "" || block.Name == req.Schema.ToolName) {
				sawMatchingTool = true
				raw := strings.TrimSpace(string(block.Input))
				if isValidNonEmptyJSONObject(raw) {
					return CompletionResponse{Content: raw, FinishReason: reason}, nil
				}
			}
		}
		if reason == FinishReasonTool || sawMatchingTool {
			if reason == FinishReasonLength {
				return CompletionResponse{FinishReason: FinishReasonLength}, nil
			}
			return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("anthropic tool_use block missing valid JSON object input"))
		}
	}

	for _, block := range messagesResp.Content {
		if block.Type == "text" && block.Text != nil && strings.TrimSpace(*block.Text) != "" {
			return CompletionResponse{Content: *block.Text, FinishReason: reason}, nil
		}
	}

	if reason == FinishReasonLength {
		return CompletionResponse{FinishReason: FinishReasonLength}, nil
	}
	return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("anthropic response has no text or tool blocks"))
}

func isValidNonEmptyJSONObject(raw string) bool {
	if len(raw) < 2 || raw[0] != '{' || raw[len(raw)-1] != '}' {
		return false
	}
	return json.Valid([]byte(raw)) && !isEmptyJSONObject(raw)
}

func normalizeAnthropicStopReason(raw string) FinishReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "end_turn", "stop_sequence":
		return FinishReasonStop
	case "max_tokens":
		return FinishReasonLength
	case "tool_use":
		return FinishReasonTool
	case "refusal":
		return FinishReasonRefusal
	default:
		return FinishReasonUnknown
	}
}

func (p *AnthropicLLMProvider) Close() error {
	p.client.CloseIdleConnections()
	return nil
}
