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

type GoogleLLMProvider struct {
	client  *http.Client
	baseURL string
	model   string
	apiKey  string
}

type googleGenerateRequest struct {
	Contents          []googleContent        `json:"contents"`
	SystemInstruction *googleSystemContent   `json:"systemInstruction,omitempty"`
	GenerationConfig  googleGenerationConfig `json:"generationConfig"`
}

type googleContent struct {
	Role  string       `json:"role"`
	Parts []googlePart `json:"parts"`
}

type googleSystemContent struct {
	Parts []googlePart `json:"parts"`
}

type googlePart struct {
	Text string `json:"text"`
}

type googleGenerationConfig struct {
	Temperature      float32        `json:"temperature"`
	MaxOutputTokens  int            `json:"maxOutputTokens"`
	ResponseMimeType string         `json:"responseMimeType"`
	ResponseSchema   map[string]any `json:"responseSchema,omitempty"`
}

type googleCandidateContent struct {
	Parts []googlePart `json:"parts"`
}

type googleCandidate struct {
	Content      googleCandidateContent `json:"content"`
	FinishReason string                 `json:"finishReason,omitempty"`
}

type googleGenerateResponse struct {
	Candidates []googleCandidate `json:"candidates"`
}

func NewGoogleLLMProvider() *GoogleLLMProvider {
	return &GoogleLLMProvider{
		client: &http.Client{
			Timeout:   300 * time.Second,
			Transport: plugin.WrapTransport(nil),
		},
	}
}

func (p *GoogleLLMProvider) Name() string {
	return "google"
}

func (p *GoogleLLMProvider) Init(ctx context.Context, cfg LLMProviderConfig) error {
	p.baseURL = cfg.BaseURL
	p.model = cfg.Model
	p.apiKey = cfg.APIKey

	if p.apiKey == "" {
		return fmt.Errorf("%w: google provider requires API key", provider.ErrConfigInvalid)
	}

	_, err := p.CompleteStructured(ctx, CompletionRequest{
		System:    "You are a connectivity probe. Respond with valid JSON only.",
		User:      `{"ok":true}`,
		MaxTokens: 64,
	})
	if err != nil {
		return fmt.Errorf("google connectivity check failed: %w", err)
	}

	return nil
}

func (p *GoogleLLMProvider) Complete(ctx context.Context, system, user string) (string, error) {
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

func (p *GoogleLLMProvider) CompleteStructured(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		if req.Schema != nil && req.Schema.MaxTokens > 0 {
			maxTokens = req.Schema.MaxTokens
		} else {
			maxTokens = TokensSummaryV1
		}
	}

	genCfg := googleGenerationConfig{
		Temperature:      0.0,
		MaxOutputTokens:  maxTokens,
		ResponseMimeType: "application/json",
	}
	if req.Schema != nil {
		genCfg.ResponseSchema = googleResponseSchema(req.Schema.JSONSchema)
	}

	wireReq := googleGenerateRequest{
		Contents: []googleContent{
			{Role: "user", Parts: []googlePart{{Text: req.User}}},
		},
		SystemInstruction: &googleSystemContent{
			Parts: []googlePart{{Text: req.System}},
		},
		GenerationConfig: genCfg,
	}

	body, err := json.Marshal(wireReq)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", p.baseURL, p.model)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", p.apiKey)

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

	var genResp struct {
		Candidates []struct {
			Content *struct {
				Parts []struct {
					Text *string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason,omitempty"`
		} `json:"candidates"`
	}
	if err := decodeProviderJSONResponse(p.Name(), resp.Body, &genResp); err != nil {
		return CompletionResponse{}, err
	}

	if len(genResp.Candidates) == 0 {
		return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("google response has no candidates"))
	}
	cand := genResp.Candidates[0]
	reason := normalizeGoogleFinishReason(cand.FinishReason)
	if reason == FinishReasonRefusal {
		return CompletionResponse{FinishReason: FinishReasonRefusal}, nil
	}
	if cand.Content == nil || len(cand.Content.Parts) == 0 {
		if reason == FinishReasonLength {
			return CompletionResponse{FinishReason: FinishReasonLength}, nil
		}
		return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("google response candidate has no content parts"))
	}
	for _, part := range cand.Content.Parts {
		if part.Text != nil && strings.TrimSpace(*part.Text) != "" {
			return CompletionResponse{Content: *part.Text, FinishReason: reason}, nil
		}
	}
	if reason == FinishReasonLength {
		return CompletionResponse{FinishReason: FinishReasonLength}, nil
	}
	return CompletionResponse{}, providerEnvelopeError(p.Name(), errors.New("google response candidate has no text parts"))
}

func normalizeGoogleFinishReason(raw string) FinishReason {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "STOP":
		return FinishReasonStop
	case "MAX_TOKENS":
		return FinishReasonLength
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII":
		return FinishReasonRefusal
	default:
		return FinishReasonUnknown
	}
}

func (p *GoogleLLMProvider) Close() error {
	p.client.CloseIdleConnections()
	return nil
}
