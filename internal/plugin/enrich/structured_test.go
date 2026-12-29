package enrich

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
)

func TestOpenAI_StructuredSchemaAndFallbackToJSONObject(t *testing.T) {
	var mu sync.Mutex
	var formats []string
	var maxTokens []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openaiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		if req.ResponseFormat != nil {
			formats = append(formats, req.ResponseFormat.Type)
		}
		maxTokens = append(maxTokens, req.MaxTokens)
		mu.Unlock()

		if req.ResponseFormat != nil && req.ResponseFormat.Type == "json_schema" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"json_schema unsupported"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(openaiChatResponse{
			Choices: []openaiChoice{
				{
					Message:      openaiMessage{Role: "assistant", Content: `{"entities":[{"name":"Go","type":"language","confidence":0.9}]}`},
					FinishReason: "stop",
				},
			},
		})
	}))
	defer srv.Close()

	p := NewOpenAILLMProvider()
	p.baseURL = srv.URL
	p.model = "compat-model"
	p.apiKey = "test-key"

	resp, err := p.CompleteStructured(context.Background(), CompletionRequest{
		System:    "sys",
		User:      "usr",
		MaxTokens: TokensEntitiesV1,
		Schema:    SchemaEntitiesV1,
	})
	if err != nil {
		t.Fatalf("first structured call failed: %v", err)
	}
	if resp.FinishReason != FinishReasonStop {
		t.Fatalf("finish reason = %q, want stop", resp.FinishReason)
	}

	_, err = p.CompleteStructured(context.Background(), CompletionRequest{
		System:    "sys",
		User:      "usr",
		MaxTokens: TokensEntitiesV1,
		Schema:    SchemaEntitiesV1,
	})
	if err != nil {
		t.Fatalf("second structured call failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(formats) != 3 || formats[0] != "json_schema" || formats[1] != "json_object" || formats[2] != "json_object" {
		t.Fatalf("formats = %v, want [json_schema json_object json_object]", formats)
	}
	for _, mt := range maxTokens {
		if mt != TokensEntitiesV1 {
			t.Fatalf("max_tokens = %v, want %d", maxTokens, TokensEntitiesV1)
		}
	}
}

func TestAnthropic_ForcedToolCallAndFinishReasons(t *testing.T) {
	var gotReq anthropicMessagesRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode: %v", err)
		}
		_ = json.NewEncoder(w).Encode(anthropicMessagesResponse{
			StopReason: "tool_use",
			Content: []anthropicContentBlock{
				{
					Type:  "tool_use",
					Name:  SchemaClassifyV1.ToolName,
					Input: json.RawMessage(`{"memory_type":"decision","type_label":"arch","category":"sys","subcategory":"db","tags":["pebble"]}`),
				},
			},
		})
	}))
	defer srv.Close()

	p := NewAnthropicLLMProvider()
	p.baseURL = srv.URL
	p.model = "claude-haiku"
	p.apiKey = "test-key"

	resp, err := p.CompleteStructured(context.Background(), CompletionRequest{
		System:    "sys",
		User:      "usr",
		MaxTokens: TokensClassifyV1,
		Schema:    SchemaClassifyV1,
	})
	if err != nil {
		t.Fatalf("CompleteStructured: %v", err)
	}
	if resp.FinishReason != FinishReasonTool {
		t.Fatalf("finish reason = %q, want tool", resp.FinishReason)
	}
	if gotReq.MaxTokens != TokensClassifyV1 {
		t.Fatalf("max_tokens = %d, want %d", gotReq.MaxTokens, TokensClassifyV1)
	}
	if gotReq.ToolChoice == nil || gotReq.ToolChoice.Type != "tool" || gotReq.ToolChoice.Name != SchemaClassifyV1.ToolName {
		t.Fatalf("tool_choice = %+v, want forced tool %q", gotReq.ToolChoice, SchemaClassifyV1.ToolName)
	}
	if len(gotReq.Tools) != 1 || gotReq.Tools[0].Name != SchemaClassifyV1.ToolName {
		t.Fatalf("tools = %+v", gotReq.Tools)
	}
	mt, tl, _, _, tags, err := ParseClassificationResponse(resp.Content)
	if err != nil || mt != "decision" || tl != "arch" || len(tags) != 1 {
		t.Fatalf("parsed = (%q, %q, %v, %v)", mt, tl, tags, err)
	}
}

func TestGoogleAndOllama_NativeSchemaBindings(t *testing.T) {
	t.Run("google responseSchema", func(t *testing.T) {
		var gotReq googleGenerateRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			_ = json.NewEncoder(w).Encode(googleGenerateResponse{
				Candidates: []googleCandidate{
					{
						FinishReason: "MAX_TOKENS",
						Content:      googleCandidateContent{Parts: []googlePart{{Text: `{"summary":"partial`}}},
					},
				},
			})
		}))
		defer srv.Close()

		p := NewGoogleLLMProvider()
		p.baseURL = srv.URL
		p.model = "gemini-2.5-flash"
		p.apiKey = "test-key"

		resp, err := p.CompleteStructured(context.Background(), CompletionRequest{
			System:    "sys",
			User:      "usr",
			MaxTokens: TokensSummaryV1,
			Schema:    SchemaSummaryV1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if resp.FinishReason != FinishReasonLength {
			t.Fatalf("finishReason = %q, want length", resp.FinishReason)
		}
		if gotReq.GenerationConfig.MaxOutputTokens != TokensSummaryV1 {
			t.Fatalf("maxOutputTokens = %d, want %d", gotReq.GenerationConfig.MaxOutputTokens, TokensSummaryV1)
		}
		if gotReq.GenerationConfig.ResponseSchema == nil {
			t.Fatal("expected responseSchema to be set")
		}
		if _, hasAP := gotReq.GenerationConfig.ResponseSchema["additionalProperties"]; hasAP {
			t.Fatal("google responseSchema should omit additionalProperties")
		}
	})

	t.Run("ollama format schema", func(t *testing.T) {
		var gotReq ollamaChatRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			_ = json.NewEncoder(w).Encode(ollamaChatResponse{
				DoneReason: "stop",
				Message:    ollamaMessage{Role: "assistant", Content: `{"summary":"ok","key_points":["a"]}`},
			})
		}))
		defer srv.Close()

		p := NewOllamaLLMProvider()
		p.baseURL = srv.URL
		p.model = "llama3.2"

		resp, err := p.CompleteStructured(context.Background(), CompletionRequest{
			System:    "sys",
			User:      "usr",
			MaxTokens: TokensSummaryV1,
			Schema:    SchemaSummaryV1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if resp.FinishReason != FinishReasonStop {
			t.Fatalf("done_reason = %q, want stop", resp.FinishReason)
		}
		if gotReq.Options.NumPredict != TokensSummaryV1 {
			t.Fatalf("num_predict = %d, want %d", gotReq.Options.NumPredict, TokensSummaryV1)
		}
		if gotReq.Format == nil {
			t.Fatal("expected ollama format schema to be set")
		}
	})
}

type structuredMockProvider struct {
	fn func(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
}

func (m *structuredMockProvider) Name() string                                  { return "structured-mock" }
func (m *structuredMockProvider) Init(context.Context, LLMProviderConfig) error { return nil }
func (m *structuredMockProvider) Close() error                                  { return nil }
func (m *structuredMockProvider) Complete(ctx context.Context, system, user string) (string, error) {
	resp, err := m.fn(ctx, CompletionRequest{System: system, User: user})
	return resp.Content, err
}
func (m *structuredMockProvider) CompleteStructured(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	return m.fn(ctx, req)
}

func TestPipeline_FinishReasonLengthRetriesAtDoubleBudgetAndRejectsPartial(t *testing.T) {
	var seenTokens []int
	mock := &structuredMockProvider{
		fn: func(_ context.Context, req CompletionRequest) (CompletionResponse, error) {
			seenTokens = append(seenTokens, req.MaxTokens)
			if len(seenTokens) == 1 {
				return CompletionResponse{
					Content:      `{"entities":[{"name":"Pebble","type":"database","confidence":0.9}]}`,
					FinishReason: FinishReasonLength,
				}, nil
			}
			return CompletionResponse{
				Content:      `{"entities":[{"name":"Pebble","type":"database","confidence":0.9},{"name":"Go","type":"language","confidence":0.95}]}`,
				FinishReason: FinishReasonStop,
			}, nil
		},
	}

	p := NewPipeline(mock, NewTokenBucketLimiter(100, 100))
	res, err := p.Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "stack", Content: "Go with Pebble"}, plugin.DigestEntities)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(seenTokens) != 2 || seenTokens[0] != TokensEntitiesV1 || seenTokens[1] != TokensEntitiesV1*2 {
		t.Fatalf("token budgets = %v, want [%d %d]", seenTokens, TokensEntitiesV1, TokensEntitiesV1*2)
	}
	if len(res.Entities) != 2 {
		t.Fatalf("entities = %+v, want 2 from full retry (not 1 from length-truncated reply)", res.Entities)
	}
}

func TestPipeline_TruncationSplitsOverlongTextAndRespectsCallCap(t *testing.T) {
	var calls atomic.Int32
	var sb strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&sb, "Sentence %d mentions Component%d running on Service%d in production. ", i, i, i)
	}
	longContent := sb.String()

	mock := &structuredMockProvider{
		fn: func(_ context.Context, req CompletionRequest) (CompletionResponse, error) {
			n := calls.Add(1)
			if n <= 2 {
				return CompletionResponse{
					Content:      `{"entities":[{"name":"Component0"`,
					FinishReason: FinishReasonLength,
				}, nil
			}
			return CompletionResponse{
				Content:      fmt.Sprintf(`{"entities":[{"name":"Entity%d","type":"service","confidence":0.8}]}`, n),
				FinishReason: FinishReasonStop,
			}, nil
		},
	}

	p := NewPipeline(mock, NewTokenBucketLimiter(100, 100))
	res, err := p.Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "long", Content: longContent}, plugin.DigestEntities)
	if err != nil {
		t.Fatalf("split extraction failed: %v", err)
	}
	if calls.Load() > MaxCallsPerStage {
		t.Fatalf("calls = %d, exceeded MaxCallsPerStage %d", calls.Load(), MaxCallsPerStage)
	}
	if len(res.Entities) < 2 {
		t.Fatalf("expected merged entities across split chunks, got %+v", res.Entities)
	}
}

func TestPipeline_NeverAcceptsPersistentTruncatedOutput(t *testing.T) {
	var calls atomic.Int32
	mock := &structuredMockProvider{
		fn: func(_ context.Context, _ CompletionRequest) (CompletionResponse, error) {
			calls.Add(1)
			return CompletionResponse{
				Content:      `{"entities":[{"name":"Partial","type":"tool","confidence":0.9}]}`,
				FinishReason: FinishReasonLength,
			}, nil
		},
	}

	p := NewPipeline(mock, NewTokenBucketLimiter(100, 100))
	res, err := p.Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "short", Content: "short text"}, plugin.DigestEntities)
	if err == nil || res != nil {
		t.Fatalf("expected error and nil result on persistent truncation, got res=%+v err=%v", res, err)
	}
	var pe *ParseError
	if !errors.As(err, &pe) || pe.Category != ParseErrTruncated {
		t.Fatalf("err = %v, want ParseErrTruncated", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 (initial + 1 retry at 2x budget)", calls.Load())
	}
}

func TestPipeline_StageBudgetsAndRelationshipEndpointVerification(t *testing.T) {
	seenBudgets := map[string]int{}
	mock := &structuredMockProvider{
		fn: func(_ context.Context, req CompletionRequest) (CompletionResponse, error) {
			if req.Schema != nil {
				seenBudgets[req.Schema.Name] = req.MaxTokens
			}
			switch req.Schema.Name {
			case "entities.v1":
				var ents []map[string]any
				for i := 0; i < 40; i++ {
					ents = append(ents, map[string]any{"name": fmt.Sprintf("Ent%02d", i), "type": "service", "confidence": 0.9})
				}
				b, _ := json.Marshal(map[string]any{"entities": ents})
				return CompletionResponse{Content: string(b), FinishReason: FinishReasonStop}, nil
			case "relationships.v1":
				return CompletionResponse{
					Content: `{"relationships":[
						{"from":"ent00","to":"Ent01","type":"uses","weight":0.8},
						{"from":"Ent00","to":"HallucinatedGhost","type":"uses","weight":0.9}
					]}`,
					FinishReason: FinishReasonStop,
				}, nil
			case "classify.v1":
				tags := make([]string, 25)
				for i := range tags {
					tags[i] = fmt.Sprintf("tag-%d", i)
				}
				b, _ := json.Marshal(map[string]any{
					"memory_type": "decision", "type_label": "arch", "category": "sys", "subcategory": "db", "tags": tags,
				})
				return CompletionResponse{Content: string(b), FinishReason: FinishReasonStop}, nil
			case "summary.v1":
				longSummary := strings.Repeat("a", 3000)
				longPoint := strings.Repeat("b", 700)
				b, _ := json.Marshal(map[string]any{
					"summary":    longSummary,
					"key_points": []string{longPoint, "p2", "p3", "p4", "p5", "p6", "p7"},
				})
				return CompletionResponse{Content: string(b), FinishReason: FinishReasonStop}, nil
			default:
				return CompletionResponse{Content: "{}", FinishReason: FinishReasonStop}, nil
			}
		},
	}

	p := NewPipeline(mock, NewTokenBucketLimiter(100, 100))
	res, err := p.Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "x"}, plugin.AllEnrichmentStages)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	wantBudgets := map[string]int{
		"entities.v1":      TokensEntitiesV1,
		"relationships.v1": TokensRelationshipsV1,
		"classify.v1":      TokensClassifyV1,
		"summary.v1":       TokensSummaryV1,
	}
	for k, want := range wantBudgets {
		if got := seenBudgets[k]; got != want {
			t.Errorf("stage %s budget = %d, want %d", k, got, want)
		}
	}
	if len(res.Entities) != MaxEntitiesPerStage {
		t.Errorf("entities count = %d, want capped at %d", len(res.Entities), MaxEntitiesPerStage)
	}
	if len(res.Relationships) != 1 || res.Relationships[0].FromEntity != "Ent00" || res.Relationships[0].ToEntity != "Ent01" {
		t.Errorf("relationships = %+v, want only verified canonical Ent00->Ent01", res.Relationships)
	}
	if len(res.Summary) != MaxSummaryBytes {
		t.Errorf("summary bytes = %d, want %d", len(res.Summary), MaxSummaryBytes)
	}
	if len(res.KeyPoints) != MaxKeyPoints || len(res.KeyPoints[0]) != MaxKeyPointBytes {
		t.Errorf("key points = len %d, first len %d, want %d and %d", len(res.KeyPoints), len(res.KeyPoints[0]), MaxKeyPoints, MaxKeyPointBytes)
	}
}

func TestProviders_EmptyTruncationPreservesFinishReasonLength(t *testing.T) {
	t.Run("openai empty content with finish_reason length", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req openaiChatRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			n := calls.Add(1)
			if n == 1 {
				_ = json.NewEncoder(w).Encode(openaiChatResponse{
					Choices: []openaiChoice{
						{Message: openaiMessage{Role: "assistant", Content: ""}, FinishReason: "length"},
					},
				})
				return
			}
			if req.MaxTokens != TokensSummaryV1*2 {
				t.Errorf("retry max_tokens = %d, want %d", req.MaxTokens, TokensSummaryV1*2)
			}
			_ = json.NewEncoder(w).Encode(openaiChatResponse{
				Choices: []openaiChoice{
					{Message: openaiMessage{Role: "assistant", Content: `{"summary":"recovered","key_points":["a"]}`}, FinishReason: "stop"},
				},
			})
		}))
		defer srv.Close()

		p := NewOpenAILLMProvider()
		p.baseURL, p.model, p.apiKey = srv.URL, "m", "k"
		res, err := NewPipeline(p, NewTokenBucketLimiter(100, 100)).Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "body"}, plugin.DigestSummarized)
		if err != nil || res == nil || res.Summary != "recovered" {
			t.Fatalf("openai empty-length retry = (%+v, %v), want summary=recovered", res, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
	})

	t.Run("google zero parts with MAX_TOKENS", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(googleGenerateResponse{
					Candidates: []googleCandidate{{FinishReason: "MAX_TOKENS"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(googleGenerateResponse{
				Candidates: []googleCandidate{{
					FinishReason: "STOP",
					Content:      googleCandidateContent{Parts: []googlePart{{Text: `{"summary":"google-ok","key_points":["k"]}`}}},
				}},
			})
		}))
		defer srv.Close()

		p := NewGoogleLLMProvider()
		p.baseURL, p.model, p.apiKey = srv.URL, "gemini", "k"
		res, err := NewPipeline(p, NewTokenBucketLimiter(100, 100)).Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "body"}, plugin.DigestSummarized)
		if err != nil || res == nil || res.Summary != "google-ok" || calls.Load() != 2 {
			t.Fatalf("google zero-parts retry = (%+v, %v, calls=%d)", res, err, calls.Load())
		}
	})

	t.Run("anthropic zero blocks with max_tokens", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(anthropicMessagesResponse{StopReason: "max_tokens"})
				return
			}
			_ = json.NewEncoder(w).Encode(anthropicMessagesResponse{
				StopReason: "tool_use",
				Content: []anthropicContentBlock{{
					Type:  "tool_use",
					Name:  SchemaSummaryV1.ToolName,
					Input: json.RawMessage(`{"summary":"anth-ok","key_points":["k"]}`),
				}},
			})
		}))
		defer srv.Close()

		p := NewAnthropicLLMProvider()
		p.baseURL, p.model, p.apiKey = srv.URL, "claude", "k"
		res, err := NewPipeline(p, NewTokenBucketLimiter(100, 100)).Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "body"}, plugin.DigestSummarized)
		if err != nil || res == nil || res.Summary != "anth-ok" || calls.Load() != 2 {
			t.Fatalf("anthropic zero-blocks retry = (%+v, %v, calls=%d)", res, err, calls.Load())
		}
	})
}

func TestPipeline_HTTPRequestCapCountsFallbackAndErrorsWhenExhausted(t *testing.T) {
	var httpCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := httpCalls.Add(1)
		var req openaiChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ResponseFormat != nil && req.ResponseFormat.Type == "json_schema" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"json_schema unsupported"}`))
			return
		}
		if n <= 4 {
			_ = json.NewEncoder(w).Encode(openaiChatResponse{
				Choices: []openaiChoice{
					{Message: openaiMessage{Role: "assistant", Content: `{"entities":[{"name":"A"`}, FinishReason: "length"},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(openaiChatResponse{
			Choices: []openaiChoice{
				{Message: openaiMessage{Role: "assistant", Content: fmt.Sprintf(`{"entities":[{"name":"Svc%d","type":"service","confidence":0.9}]}`, n)}, FinishReason: "stop"},
			},
		})
	}))
	defer srv.Close()

	var sb strings.Builder
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&sb, "Sentence %d describes Service%d talking to Database%d across regions. ", i, i, i)
	}
	p := NewOpenAILLMProvider()
	p.baseURL, p.model, p.apiKey = srv.URL, "compat-model", "k"

	res, err := NewPipeline(p, NewTokenBucketLimiter(1000, 1000)).Run(context.Background(), &storage.Engram{
		ID:      storage.NewULID(),
		Concept: "big",
		Content: sb.String(),
	}, plugin.DigestEntities)
	if err == nil || res != nil {
		t.Fatalf("expected explicit error and no partial result when 8-call cap exhausted with chunk pending, got res=%+v err=%v", res, err)
	}
	if got := httpCalls.Load(); got != MaxCallsPerStage {
		t.Fatalf("actual HTTP calls = %d, want exact MaxCallsPerStage %d", got, MaxCallsPerStage)
	}
}

func TestPipeline_413OnEntitiesDoesNotAbortClassifyAndSummary(t *testing.T) {
	mock := &structuredMockProvider{
		fn: func(_ context.Context, req CompletionRequest) (CompletionResponse, error) {
			switch req.Schema.Name {
			case "entities.v1":
				return CompletionResponse{}, &plugin.ProviderError{Provider: "mock", StatusCode: http.StatusRequestEntityTooLarge}
			case "classify.v1":
				return CompletionResponse{
					Content:      `{"memory_type":"decision","type_label":"arch","category":"sys","subcategory":"db","tags":["pebble"]}`,
					FinishReason: FinishReasonStop,
				}, nil
			case "summary.v1":
				return CompletionResponse{
					Content:      `{"summary":"concise summary","key_points":["k1"]}`,
					FinishReason: FinishReasonStop,
				}, nil
			default:
				return CompletionResponse{Content: "{}", FinishReason: FinishReasonStop}, nil
			}
		},
	}

	res, err := NewPipeline(mock, NewTokenBucketLimiter(100, 100)).Run(context.Background(), &storage.Engram{
		ID:      storage.NewULID(),
		Concept: "big",
		Content: "content",
	}, plugin.AllEnrichmentStages)
	if err == nil {
		t.Fatal("expected entities 413 stage error")
	}
	if res == nil || res.MemoryType != "decision" || res.Summary != "concise summary" {
		t.Fatalf("classification and summary must still succeed after entities 413, got %+v", res)
	}
	var stageErr *plugin.StageError
	if !errors.As(err, &stageErr) || stageErr.Stage != plugin.DigestEntities {
		t.Fatalf("expected *plugin.StageError for DigestEntities, got %v", err)
	}
}

func TestEnrichService_CanaryUsesExactRejectedStructuredShape(t *testing.T) {
	t.Run("google canary includes responseSchema for entities", func(t *testing.T) {
		var sawSchema atomic.Bool
		var sawOK atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req googleGenerateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.GenerationConfig.ResponseSchema == nil {
				_ = json.NewEncoder(w).Encode(googleGenerateResponse{
					Candidates: []googleCandidate{{
						FinishReason: "STOP",
						Content:      googleCandidateContent{Parts: []googlePart{{Text: `{"ok":true}`}}},
					}},
				})
				return
			}
			if props, ok := req.GenerationConfig.ResponseSchema["properties"].(map[string]any); ok {
				if _, hasEnts := props["entities"]; hasEnts {
					sawSchema.Store(true)
				}
			}
			if len(req.Contents) > 0 && len(req.Contents[0].Parts) > 0 && req.Contents[0].Parts[0].Text == "ok" {
				sawOK.Store(true)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid schema"}`))
		}))
		defer srv.Close()

		svc, err := NewEnrichService("google://gemini-2.5-flash")
		if err != nil {
			t.Fatal(err)
		}
		svc.provCfg.BaseURL = srv.URL
		defer svc.Close()
		mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
		if err != nil {
			t.Fatalf("InitSupervised: %v", err)
		}
		_ = mgr.ObserveItemErrorForShape(context.Background(), mgr.AdmissionEpoch(), "item-1", "entities", &plugin.ProviderError{
			Provider:   "google",
			StatusCode: http.StatusBadRequest,
		})
		out := mgr.ObserveItemErrorForShape(context.Background(), mgr.AdmissionEpoch(), "item-2", "entities", &plugin.ProviderError{
			Provider:   "google",
			StatusCode: http.StatusBadRequest,
		})
		if out.Disposition != provider.DispositionOperatorAction {
			t.Fatalf("disposition = %v, want operator_action when structured canary returns 400", out.Disposition)
		}
		if !sawSchema.Load() || !sawOK.Load() {
			t.Fatalf("canary did not send entities responseSchema + synthetic ok (schema=%v ok=%v)", sawSchema.Load(), sawOK.Load())
		}
	})

	t.Run("anthropic canary sends forced tool_choice for classify", func(t *testing.T) {
		var sawTool atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req anthropicMessagesRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.ToolChoice != nil && req.ToolChoice.Type == "tool" && req.ToolChoice.Name == SchemaClassifyV1.ToolName {
				sawTool.Store(true)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(anthropicMessagesResponse{
				StopReason: "end_turn",
				Content:    []anthropicContentBlock{{Type: "text", Text: `{"ok":true}`}},
			})
		}))
		defer srv.Close()

		svc, err := NewEnrichService("anthropic://claude-haiku")
		if err != nil {
			t.Fatal(err)
		}
		svc.provCfg.BaseURL = srv.URL
		defer svc.Close()
		mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
		if err != nil {
			t.Fatalf("InitSupervised: %v", err)
		}
		_ = mgr.ObserveItemErrorForShape(context.Background(), mgr.AdmissionEpoch(), "item-1", "classification", &plugin.ProviderError{
			Provider:   "anthropic",
			StatusCode: http.StatusBadRequest,
		})
		out := mgr.ObserveItemErrorForShape(context.Background(), mgr.AdmissionEpoch(), "item-2", "classification", &plugin.ProviderError{
			Provider:   "anthropic",
			StatusCode: http.StatusBadRequest,
		})
		if out.Disposition != provider.DispositionOperatorAction || !sawTool.Load() {
			t.Fatalf("disposition=%v sawTool=%v, want operator_action with forced tool_choice", out.Disposition, sawTool.Load())
		}
	})
}

func TestEnrichService_TimeoutTransitionsManagerDegraded(t *testing.T) {
	var stall atomic.Bool
	block := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !stall.Load() {
			_ = json.NewEncoder(w).Encode(openaiChatResponse{
				Choices: []openaiChoice{
					{Message: openaiMessage{Role: "assistant", Content: `{"ok":true}`}, FinishReason: "stop"},
				},
			})
			return
		}
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)

	svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}

	stall.Store(true)
	callCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = svc.Enrich(callCtx, &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "body"}, plugin.DigestSummarized)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if mgr.State() != provider.StateDegradedTransient {
		t.Fatalf("manager state after enrichment timeout = %v, want degraded_transient", mgr.State())
	}
}

func TestEnrichService_InitSupervised_SkipsStartupProbeOnPersistedState(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	store := provider.NewMemoryStateStore()
	backend := provider.BackendID{
		Endpoint:      srv.URL,
		CredentialRef: provider.CredentialRef("k"),
		Model:         "gpt-4o-mini",
		Purpose:       "enrich",
	}
	if err := store.Save(backend, provider.PersistedState{
		State:      provider.StatePausedOperatorAction,
		StatusCode: http.StatusPaymentRequired,
		Reason:     "HTTP 402 operator action required",
	}); err != nil {
		t.Fatal(err)
	}

	svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.SetStateStore(store)

	mgr, initErr := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
	if !provider.IsStateError(initErr) || mgr == nil || mgr.State() != provider.StatePausedOperatorAction {
		t.Fatalf("InitSupervised = (%v, %v), want persisted paused_operator_action", mgr, initErr)
	}
	if hits.Load() != 0 {
		t.Fatalf("startup made %d HTTP requests despite persisted pause, want 0", hits.Load())
	}
}

func TestEnrichService_ConcurrentEnrichAndRecoveryProbeRaceFree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_ = json.NewEncoder(w).Encode(openaiChatResponse{
			Choices: []openaiChoice{
				{Message: openaiMessage{Role: "assistant", Content: `{"summary":"ok","key_points":["a"]}`}, FinishReason: "stop"},
			},
		})
	}))
	defer srv.Close()

	svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_, _ = svc.Enrich(context.Background(), &storage.Engram{
					ID:      storage.NewULID(),
					Concept: "c",
					Content: "body",
				}, plugin.DigestSummarized)
			}
		}()
	}
	for i := 0; i < 8; i++ {
		if err := mgr.Probe(context.Background()); err != nil {
			t.Fatalf("Probe %d: %v", i, err)
		}
	}
	wg.Wait()
}

func TestProviders_TruncatedHTTP200BodyReturnsTransientProviderError(t *testing.T) {
	truncatedServer := func(t *testing.T, prefix string) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "512")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(prefix))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	cases := []struct {
		name string
		run  func(t *testing.T) error
	}{
		{
			name: "openai",
			run: func(t *testing.T) error {
				srv := truncatedServer(t, `{"choices":[{"message":{"content":"{\"summary\":\"cut`)
				p := NewOpenAILLMProvider()
				p.baseURL, p.model, p.apiKey = srv.URL, "gpt-4o-mini", "k"
				_, err := p.CompleteStructured(context.Background(), CompletionRequest{System: "s", User: "u", Schema: SchemaSummaryV1})
				return err
			},
		},
		{
			name: "google",
			run: func(t *testing.T) error {
				srv := truncatedServer(t, `{"candidates":[{"content":{"parts":[{"text":"{\"summary\":\"cut`)
				p := NewGoogleLLMProvider()
				p.baseURL, p.model, p.apiKey = srv.URL, "gemini-2.5-flash", "k"
				_, err := p.CompleteStructured(context.Background(), CompletionRequest{System: "s", User: "u", Schema: SchemaSummaryV1})
				return err
			},
		},
		{
			name: "anthropic",
			run: func(t *testing.T) error {
				srv := truncatedServer(t, `{"content":[{"type":"tool_use","name":"summarize_memory","input":{"summary":"cut`)
				p := NewAnthropicLLMProvider()
				p.baseURL, p.model, p.apiKey = srv.URL, "claude", "k"
				_, err := p.CompleteStructured(context.Background(), CompletionRequest{System: "s", User: "u", Schema: SchemaSummaryV1})
				return err
			},
		},
		{
			name: "ollama",
			run: func(t *testing.T) error {
				srv := truncatedServer(t, `{"message":{"role":"assistant","content":"{\"summary\":\"cut`)
				p := NewOllamaLLMProvider()
				p.baseURL, p.model = srv.URL, "llama3"
				_, err := p.CompleteStructured(context.Background(), CompletionRequest{System: "s", User: "u", Schema: SchemaSummaryV1})
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run(t)
			if err == nil {
				t.Fatal("expected error on truncated HTTP 200 body")
			}
			var pe *plugin.ProviderError
			if !errors.As(err, &pe) {
				t.Fatalf("truncated body error = %T (%v), want *plugin.ProviderError", err, err)
			}
			if !pe.Retryable || pe.IsPermanentContent() {
				t.Fatalf("truncated body ProviderError retryable=%v permanent=%v, want retryable transient", pe.Retryable, pe.IsPermanentContent())
			}
			if cls := provider.ClassifyError(err); cls.Class != provider.ErrorClassTransient {
				t.Fatalf("classified as %v, want transient", cls.Class)
			}
		})
	}
}

func TestFallbackJSON_StrictClosedSchemaRejection(t *testing.T) {
	t.Run("entities invalid payloads", func(t *testing.T) {
		invalid := []string{
			`{"entities":null}`,
			`{"ENTITIES":[]}`,
			`{"entities":[null]}`,
			`{"entities":[{"name":"Go","type":"language"}]}`,
			`{"entities":[{"NAME":"Go","type":"language","confidence":0.9}]}`,
			`{"entities":[{"name":"Go","type":"language","confidence":0.9,"extra":1}]}`,
			`{"entities":[{"name":"Go","type":"language","confidence":1.5}]}`,
			`{"entities":[],"unexpected":true}`,
			`{"entities":[]} {"entities":`,
		}
		for _, raw := range invalid {
			if _, err := ParseEntityResponse(raw); err == nil {
				t.Errorf("ParseEntityResponse(%s) succeeded, want error", raw)
			}
			mock := NewMockLLMProvider()
			mock.customComplete = func(context.Context, string, string) (string, error) { return raw, nil }
			res, err := NewPipeline(mock, NewTokenBucketLimiter(100, 100)).Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "b"}, plugin.DigestEntities)
			if err == nil || res != nil {
				t.Errorf("pipeline accepted invalid entities %s: res=%+v err=%v", raw, res, err)
			}
		}
	})

	t.Run("relationships invalid payloads", func(t *testing.T) {
		invalid := []string{
			`{"relationships":null}`,
			`{"RELATIONSHIPS":[]}`,
			`{"relationships":[null]}`,
			`{"relationships":[{"from":"A","to":"B","type":"uses"}]}`,
			`{"relationships":[{"FROM":"A","to":"B","type":"uses","weight":0.8}]}`,
			`{"relationships":[{"from":"A","to":"B","type":"uses","weight":0.8,"extra":1}]}`,
			`{"relationships":[{"from":"A","to":"B","type":"uses","weight":2.0}]}`,
			`{"relationships":[],"extra":1}`,
			`{"relationships":[]} {"relationships":`,
		}
		for _, raw := range invalid {
			if _, err := ParseRelationshipResponse(raw); err == nil {
				t.Errorf("ParseRelationshipResponse(%s) succeeded, want error", raw)
			}
		}
	})

	t.Run("classification invalid payloads", func(t *testing.T) {
		invalid := []string{
			`{"memory_type":"fact"}`,
			`{"MEMORY_TYPE":"fact","type_label":"t","category":"c","subcategory":"s","tags":[]}`,
			`{"memory_type":"fact","type_label":"","category":"","subcategory":"","tags":null}`,
			`{"memory_type":"fact","type_label":"t","category":"c","subcategory":"s","tags":[null]}`,
			`{"memory_type":"fact","type_label":"t","category":"c","subcategory":"s","tags":[123]}`,
			`{"memory_type":"fact","type_label":"t","category":"c","subcategory":"s"}`,
			`{"memory_type":"fact","type_label":"t","category":"c","subcategory":"s","tags":[],"extra":1}`,
			`{"memory_type":"fact","type_label":"t","category":"c","subcategory":"s","tags":[]} {"memory_type":`,
		}
		for _, raw := range invalid {
			if _, _, _, _, _, err := ParseClassificationResponse(raw); err == nil {
				t.Errorf("ParseClassificationResponse(%s) succeeded, want error", raw)
			}
			mock := NewMockLLMProvider()
			mock.customComplete = func(context.Context, string, string) (string, error) { return raw, nil }
			res, err := NewPipeline(mock, NewTokenBucketLimiter(100, 100)).Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "b"}, plugin.DigestClassified)
			if err == nil || res != nil {
				t.Errorf("pipeline accepted invalid classification %s: res=%+v err=%v", raw, res, err)
			}
		}
	})

	t.Run("summary invalid payloads", func(t *testing.T) {
		invalid := []string{
			`{"summary":"only summary"}`,
			`{"summary":"only summary","key_points":null}`,
			`{"summary":"ok","key_points":[null]}`,
			`{"summary":"ok","key_points":[123]}`,
			`{"SUMMARY":"x","key_points":[]}`,
			`{"summary":"ok","key_points":[],"extra":1}`,
			`{"summary":"first","key_points":[]} {"summary":`,
			`{"summary":"first","key_points":[]} {"summary":"second","key_points":[]}`,
		}
		for _, raw := range invalid {
			if _, _, err := ParseSummarizeResponse(raw); err == nil {
				t.Errorf("ParseSummarizeResponse(%s) succeeded, want error", raw)
			}
			mock := NewMockLLMProvider()
			mock.customComplete = func(context.Context, string, string) (string, error) { return raw, nil }
			res, err := NewPipeline(mock, NewTokenBucketLimiter(100, 100)).Run(context.Background(), &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "b"}, plugin.DigestSummarized)
			if err == nil || res != nil {
				t.Errorf("pipeline accepted invalid summary %s: res=%+v err=%v", raw, res, err)
			}
		}
	})
}

func TestEnrichService_First413FollowedByOutageTransitionsSupervision(t *testing.T) {
	for _, tc := range []struct {
		name        string
		classifyErr *plugin.ProviderError
		wantState   provider.State
	}{
		{
			name:        "413 entities then 401 classification pauses operator action",
			classifyErr: &plugin.ProviderError{Provider: "openai", StatusCode: http.StatusUnauthorized},
			wantState:   provider.StatePausedOperatorAction,
		},
		{
			name:        "413 entities then 429 classification throttles manager",
			classifyErr: &plugin.ProviderError{Provider: "openai", StatusCode: http.StatusTooManyRequests, Retryable: true, RetryAfter: 30 * time.Second, HasRetryAfter: true},
			wantState:   provider.StateThrottled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &structuredMockProvider{
				fn: func(_ context.Context, req CompletionRequest) (CompletionResponse, error) {
					if req.Schema == nil {
						return CompletionResponse{Content: `{"ok":true}`, FinishReason: FinishReasonStop}, nil
					}
					switch req.Schema.Name {
					case "entities.v1":
						return CompletionResponse{}, &plugin.ProviderError{Provider: "openai", StatusCode: http.StatusRequestEntityTooLarge}
					case "classify.v1":
						return CompletionResponse{}, tc.classifyErr
					default:
						return CompletionResponse{Content: `{"summary":"s","key_points":[]}`, FinishReason: FinishReasonStop}, nil
					}
				},
			}
			svc, err := NewEnrichService("openai://gpt-4o-mini")
			if err != nil {
				t.Fatal(err)
			}
			svc.newProvider = func(*plugin.ProviderConfig) (LLMProvider, error) { return mock, nil }
			defer svc.Close()

			mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
			if err != nil {
				t.Fatalf("InitSupervised: %v", err)
			}
			_, err = svc.Enrich(context.Background(), &storage.Engram{
				ID:      storage.NewULID(),
				Concept: "c",
				Content: "body",
			}, plugin.AllEnrichmentStages)
			if err == nil {
				t.Fatal("expected joined error from 413 + outage")
			}
			if got := mgr.State(); got != tc.wantState {
				t.Fatalf("manager state after 413 + %d = %v, want %v", tc.classifyErr.StatusCode, got, tc.wantState)
			}
		})
	}
}

func TestEnrichService_DoubledBudget2048Token400RunsMatchingCanaryAndDoesNotPoison(t *testing.T) {
	var canaryMaxTokensMu sync.Mutex
	var canaryMaxTokens []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openaiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		userContent := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				userContent = m.Content
			}
		}
		if userContent == "ok" {
			canaryMaxTokensMu.Lock()
			canaryMaxTokens = append(canaryMaxTokens, req.MaxTokens)
			canaryMaxTokensMu.Unlock()
		}
		if req.MaxTokens == TokensSummaryV1*2 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"max_tokens 2048 unsupported"}}`))
			return
		}
		if userContent == `{"ok":true}` || userContent == "ok" {
			_ = json.NewEncoder(w).Encode(openaiChatResponse{
				Choices: []openaiChoice{{
					FinishReason: "stop",
					Message:      openaiMessage{Role: "assistant", Content: `{"summary":"probe ok","key_points":["ok"]}`},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(openaiChatResponse{
			Choices: []openaiChoice{{
				FinishReason: "length",
				Message:      openaiMessage{Role: "assistant", Content: `{"summary":"truncated`},
			}},
		})
	}))
	defer srv.Close()

	svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

	mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}

	db, err := pebble.Open("budget-canary-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 64})
	defer store.Close()

	ctx := context.Background()
	ws := store.ResolveVaultPrefix("budget-canary-vault")
	id1, err := store.WriteEngram(ctx, ws, &storage.Engram{State: storage.StateActive, Concept: "doc1", Content: "first memory"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := store.WriteEngram(ctx, ws, &storage.Engram{State: storage.StateActive, Concept: "doc2", Content: "second memory"})
	if err != nil {
		t.Fatal(err)
	}

	epoch := mgr.AdmissionEpoch()
	_ = mgr.ObserveItemErrorForShape(ctx, epoch, "pre1:8", plugin.StageCanaryShape(plugin.DigestSummarized, TokensSummaryV1), &plugin.ProviderError{
		Provider:   "openai",
		StatusCode: http.StatusBadRequest,
	})
	preOut := mgr.ObserveItemErrorForShape(ctx, epoch, "pre2:8", plugin.StageCanaryShape(plugin.DigestSummarized, TokensSummaryV1), &plugin.ProviderError{
		Provider:   "openai",
		StatusCode: http.StatusBadRequest,
	})
	if preOut.Disposition != provider.DispositionPermanentContent {
		t.Fatalf("pre-confirm 1024 summary 400 = %+v, want permanent_content", preOut)
	}

	eng1, err := store.GetEngramUncached(ctx, ws, id1)
	if err != nil {
		t.Fatal(err)
	}
	eng2, err := store.GetEngramUncached(ctx, ws, id2)
	if err != nil {
		t.Fatal(err)
	}

	_, err1 := svc.Enrich(ctx, eng1, plugin.DigestSummarized)
	if err1 == nil {
		t.Fatal("expected HTTP 400 error on 2048-token summary retry for doc1")
	}
	split1 := plugin.SplitEnrichmentErrors(err1, plugin.DigestSummarized)
	if len(split1.HTTP400) != 1 || split1.HTTP400[0].MaxTokens != TokensSummaryV1*2 {
		t.Fatalf("doc1 split HTTP400 = %+v, want 1 StageError with MaxTokens=%d", split1.HTTP400, TokensSummaryV1*2)
	}
	obs1 := plugin.ObserveEnrichmentHTTP400(ctx, mgr, epoch, plugin.EngramRef{WS: ws, ID: id1}, split1.HTTP400, plugin.DigestSummarized)
	if obs1.Disposition != provider.DispositionDefer400 {
		t.Fatalf("doc1 2048-token 400 disposition = %v, want defer (must not reuse 1024-token cache)", obs1.Disposition)
	}

	_, err2 := svc.Enrich(ctx, eng2, plugin.DigestSummarized)
	if err2 == nil {
		t.Fatal("expected HTTP 400 error on 2048-token summary retry for doc2")
	}
	split2 := plugin.SplitEnrichmentErrors(err2, plugin.DigestSummarized)
	obs2 := plugin.ObserveEnrichmentHTTP400(ctx, mgr, epoch, plugin.EngramRef{WS: ws, ID: id2}, split2.HTTP400, plugin.DigestSummarized)
	if obs2.Disposition != provider.DispositionOperatorAction || len(obs2.ConfirmedItems) != 0 {
		t.Fatalf("doc2 2048-token 400 obs = %+v, want operator_action with 0 confirmed", obs2)
	}
	if mgr.State() != provider.StatePausedOperatorAction {
		t.Fatalf("manager state after 2048-token canary failure = %v, want paused_operator_action", mgr.State())
	}

	canaryMaxTokensMu.Lock()
	saw2048Canary := false
	for _, mt := range canaryMaxTokens {
		if mt == TokensSummaryV1*2 {
			saw2048Canary = true
		}
	}
	gotCanaries := append([]int(nil), canaryMaxTokens...)
	canaryMaxTokensMu.Unlock()
	if !saw2048Canary {
		t.Fatalf("canary max_tokens = %v, want a %d-token canary probe", gotCanaries, TokensSummaryV1*2)
	}

	if failed1, fErr := store.FailedStagesForEngram(ctx, ws, eng1); fErr != nil || failed1 != 0 {
		t.Fatalf("doc1 poisoned after systemic 2048-token 400: failed=%#x err=%v", failed1, fErr)
	}
	if failed2, fErr := store.FailedStagesForEngram(ctx, ws, eng2); fErr != nil || failed2 != 0 {
		t.Fatalf("doc2 poisoned after systemic 2048-token 400: failed=%#x err=%v", failed2, fErr)
	}
}

func TestProviders_MalformedHTTP200EnvelopeReturnsTransientProviderError(t *testing.T) {
	payloads := []struct {
		name        string
		contentType string
		body        string
	}{
		{"html maintenance page", "text/html", "<html><body>Maintenance</body></html>"},
		{"non-envelope json object", "application/json", `{"status":"maintenance"}`},
	}

	for _, payload := range payloads {
		t.Run(payload.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", payload.contentType)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(payload.body))
			}))
			defer srv.Close()

			cases := []struct {
				name string
				run  func() error
			}{
				{
					name: "openai",
					run: func() error {
						p := NewOpenAILLMProvider()
						p.baseURL, p.model, p.apiKey = srv.URL, "gpt-4o-mini", "k"
						_, err := p.CompleteStructured(context.Background(), CompletionRequest{System: "s", User: "u", Schema: SchemaSummaryV1})
						return err
					},
				},
				{
					name: "google",
					run: func() error {
						p := NewGoogleLLMProvider()
						p.baseURL, p.model, p.apiKey = srv.URL, "gemini-2.5-flash", "k"
						_, err := p.CompleteStructured(context.Background(), CompletionRequest{System: "s", User: "u", Schema: SchemaSummaryV1})
						return err
					},
				},
				{
					name: "anthropic",
					run: func() error {
						p := NewAnthropicLLMProvider()
						p.baseURL, p.model, p.apiKey = srv.URL, "claude", "k"
						_, err := p.CompleteStructured(context.Background(), CompletionRequest{System: "s", User: "u", Schema: SchemaSummaryV1})
						return err
					},
				},
				{
					name: "ollama",
					run: func() error {
						p := NewOllamaLLMProvider()
						p.baseURL, p.model = srv.URL, "llama3"
						_, err := p.CompleteStructured(context.Background(), CompletionRequest{System: "s", User: "u", Schema: SchemaSummaryV1})
						return err
					},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					err := tc.run()
					if err == nil {
						t.Fatalf("expected envelope error for %s", payload.name)
					}
					var envErr *provider.ProviderEnvelopeError
					if !errors.As(err, &envErr) {
						t.Fatalf("error %T (%v) does not wrap *provider.ProviderEnvelopeError", err, err)
					}
					var pe *plugin.ProviderError
					if !errors.As(err, &pe) || !pe.Retryable || pe.IsPermanentContent() {
						t.Fatalf("expected retryable non-permanent ProviderError, got %+v", pe)
					}
					if cls := provider.ClassifyError(err); cls.Class != provider.ErrorClassTransient {
						t.Fatalf("ClassifyError = %v, want transient", cls.Class)
					}
					if !provider.IsProviderOrTransportError(err) {
						t.Fatal("IsProviderOrTransportError = false, want true")
					}
				})
			}
		})
	}
}

func TestProviders_IncompleteNestedHTTP200EnvelopesAreTransient(t *testing.T) {
	cases := []struct {
		name      string
		initBody  string
		badBody   string
		makeProv  func() LLMProvider
		configFor func(url string) LLMProviderConfig
	}{
		{
			name:     "openai",
			initBody: `{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"},"finish_reason":"stop"}]}`,
			badBody:  `{"choices":[{}]}`,
			makeProv: func() LLMProvider { return NewOpenAILLMProvider() },
			configFor: func(url string) LLMProviderConfig {
				return LLMProviderConfig{BaseURL: url, Model: "gpt-4o-mini", APIKey: "k"}
			},
		},
		{
			name:     "google",
			initBody: `{"candidates":[{"content":{"parts":[{"text":"{\"ok\":true}"}]},"finishReason":"STOP"}]}`,
			badBody:  `{"candidates":[{}]}`,
			makeProv: func() LLMProvider { return NewGoogleLLMProvider() },
			configFor: func(url string) LLMProviderConfig {
				return LLMProviderConfig{BaseURL: url, Model: "gemini-2.5-flash", APIKey: "k"}
			},
		},
		{
			name:     "anthropic",
			initBody: `{"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn"}`,
			badBody:  `{"content":[{}]}`,
			makeProv: func() LLMProvider { return NewAnthropicLLMProvider() },
			configFor: func(url string) LLMProviderConfig {
				return LLMProviderConfig{BaseURL: url, Model: "claude-haiku", APIKey: "k"}
			},
		},
		{
			name:     "ollama",
			initBody: `{"message":{"role":"assistant","content":"OK"},"done_reason":"stop"}`,
			badBody:  `{"message":{}}`,
			makeProv: func() LLMProvider { return NewOllamaLLMProvider() },
			configFor: func(url string) LLMProviderConfig {
				return LLMProviderConfig{BaseURL: url, Model: "llama3"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				if calls.Add(1) == 1 {
					_, _ = w.Write([]byte(tc.initBody))
					return
				}
				_, _ = w.Write([]byte(tc.badBody))
			}))
			defer srv.Close()

			p := tc.makeProv()
			defer p.Close()
			if err := p.Init(context.Background(), tc.configFor(srv.URL)); err != nil {
				t.Fatalf("Init: %v", err)
			}

			pipe := NewPipeline(p, NewTokenBucketLimiter(100, 100))
			eng := &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "body"}
			res, err := pipe.Run(context.Background(), eng, plugin.DigestSummarized)
			if err == nil || res != nil {
				t.Fatalf("pipeline Run = (%+v, %v), want error and nil result", res, err)
			}
			var envErr *provider.ProviderEnvelopeError
			if !errors.As(err, &envErr) {
				t.Fatalf("error %T (%v) does not wrap *provider.ProviderEnvelopeError", err, err)
			}
			if cls := provider.ClassifyError(err); cls.Class != provider.ErrorClassTransient {
				t.Fatalf("ClassifyError = %v, want transient", cls.Class)
			}
			split := plugin.SplitEnrichmentErrors(err, plugin.DigestSummarized)
			if split.SystemicErr == nil {
				t.Fatalf("SplitEnrichmentErrors SystemicErr = nil, want transient error: %+v", split)
			}
			if split.PermStageMask != 0 {
				t.Fatalf("SplitEnrichmentErrors PermStageMask = %#x, want 0", split.PermStageMask)
			}
		})
	}
}

func TestRetryEnrichment_LoopbackCanary429ReportsRateLimitAndDelay(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openaiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n := requests.Add(1)
		userContent := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				userContent = m.Content
			}
		}
		if n == 1 && userContent == `{"ok":true}` {
			_ = json.NewEncoder(w).Encode(openaiChatResponse{
				Choices: []openaiChoice{{
					FinishReason: "stop",
					Message:      openaiMessage{Role: "assistant", Content: `{"ok":true}`},
				}},
			})
			return
		}
		if userContent == "ok" {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
	}))
	defer srv.Close()

	svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

	mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}

	db, err := pebble.Open("retry-canary-429-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 64})
	defer store.Close()

	ctx := context.Background()
	ws := store.ResolveVaultPrefix("retry-canary-429-vault")
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "doc",
		Content: "retry content",
	})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := store.GetEngramUncached(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}

	err = plugin.RetryEnrichment(ctx, plugin.NewStoreAdapter(store, nil), svc, plugin.EngramRef{WS: ws, ID: id}, eng)
	if err == nil {
		t.Fatal("expected error from RetryEnrichment when canary returns 429")
	}
	var se *provider.StateError
	if !errors.As(err, &se) {
		t.Fatalf("RetryEnrichment err = %T (%v), want *provider.StateError", err, err)
	}
	if se.State != provider.StateThrottled || se.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("StateError = (state=%v, status=%d), want (throttled, 429)", se.State, se.StatusCode)
	}
	if se.RetryAfter < 3595*time.Second || se.RetryAfter > 3605*time.Second {
		t.Fatalf("StateError RetryAfter = %v, want ~3600s", se.RetryAfter)
	}
	if mgr.State() != provider.StateThrottled {
		t.Fatalf("manager state = %v, want throttled", mgr.State())
	}

	t.Run("immediate canary 429 on second distinct item", func(t *testing.T) {
		var canaryStatus atomic.Int32
		canaryStatus.Store(http.StatusTooManyRequests)
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req openaiChatRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			userContent := ""
			for _, m := range req.Messages {
				if m.Role == "user" {
					userContent = m.Content
				}
			}
			if userContent == `{"ok":true}` {
				_ = json.NewEncoder(w).Encode(openaiChatResponse{
					Choices: []openaiChoice{{
						FinishReason: "stop",
						Message:      openaiMessage{Role: "assistant", Content: `{"ok":true}`},
					}},
				})
				return
			}
			if userContent == "ok" {
				if canaryStatus.Load() == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "3600")
				}
				w.WriteHeader(int(canaryStatus.Load()))
				_, _ = w.Write([]byte(`{"error":{"message":"canary error"}}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
		}))
		defer srv2.Close()

		svc2, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv2.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer svc2.Close()
		svc2.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

		mgr2, err := svc2.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
		if err != nil {
			t.Fatalf("InitSupervised: %v", err)
		}
		preOut := mgr2.ObserveItemErrorForShape(ctx, mgr2.AdmissionEpoch(), "prior:8", plugin.StageCanaryShape(plugin.DigestSummarized, TokensSummaryV1), &plugin.ProviderError{
			Provider:   "openai",
			StatusCode: http.StatusBadRequest,
		})
		if preOut.Disposition != provider.DispositionDefer400 {
			t.Fatalf("prior 400 disposition = %v, want defer", preOut.Disposition)
		}

		err = plugin.RetryEnrichment(ctx, plugin.NewStoreAdapter(store, nil), svc2, plugin.EngramRef{WS: ws, ID: id}, eng)
		var se2 *provider.StateError
		if !errors.As(err, &se2) || se2.State != provider.StateThrottled || se2.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("immediate canary 429 err = %T (%v), want throttled 429 *provider.StateError", err, err)
		}
		if se2.RetryAfter < 3595*time.Second || se2.RetryAfter > 3605*time.Second {
			t.Fatalf("immediate canary 429 RetryAfter = %v, want ~3600s", se2.RetryAfter)
		}
	})
}

func TestRetroactiveEnrichment_Delayed400AcrossSharedAccountRecoveryDoesNotLatch(t *testing.T) {
	fallbackEntered := make(chan struct{})
	releaseFallback := make(chan struct{})
	var phase atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openaiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		userContent := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				userContent = m.Content
			}
		}
		if userContent == `{"ok":true}` || userContent == "ok" {
			_ = json.NewEncoder(w).Encode(openaiChatResponse{
				Choices: []openaiChoice{{
					FinishReason: "stop",
					Message:      openaiMessage{Role: "assistant", Content: `{"summary":"ok","key_points":[]}`},
				}},
			})
			return
		}
		if phase.Load() == 0 {
			if req.ResponseFormat != nil && req.ResponseFormat.Type == "json_schema" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"json_schema failed"}}`))
				return
			}
			close(fallbackEntered)
			<-releaseFallback
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"fallback failed"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(openaiChatResponse{
			Choices: []openaiChoice{{
				FinishReason: "stop",
				Message:      openaiMessage{Role: "assistant", Content: `{"summary":"clean summary","key_points":["p1"]}`},
			}},
		})
	}))
	defer srv.Close()

	accounts := provider.NewAccountCoordinator()
	const apiKey = "k-r5-1-shared"
	svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

	enrichMgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: apiKey}, accounts, nil)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}

	embedMgr := provider.NewManager(provider.ManagerConfig{
		Name: "embed-openai",
		Backend: provider.BackendID{
			Endpoint:      srv.URL,
			CredentialRef: provider.CredentialRef(apiKey),
			Model:         "text-embedding-3-small",
			Purpose:       "embed",
		},
		InitialState: provider.StateHealthy,
		Accounts:     accounts,
		Probe:        func(context.Context) error { return nil },
	})
	defer embedMgr.Stop()

	db, err := pebble.Open("r5-1-delayed-400-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 64})
	defer store.Close()

	ctx := context.Background()
	ws := store.ResolveVaultPrefix("r5-1-vault")
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "doc",
		Content: "content that succeeds after recovery",
	})
	if err != nil {
		t.Fatal(err)
	}

	adapter := plugin.NewStoreAdapter(store, nil)
	rp := plugin.NewRetroactiveProcessor(adapter, svc, plugin.DigestEnrich)
	workerCtx, cancelWorker := context.WithCancel(ctx)
	rp.Start(workerCtx)
	defer func() {
		cancelWorker()
		rp.Stop()
	}()
	rp.Notify()

	select {
	case <-fallbackEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fallback request")
	}

	embedMgr.ObserveItemError(ctx, embedMgr.AdmissionEpoch(), "embed-1", &plugin.ProviderError{
		Provider:   "openai",
		StatusCode: http.StatusPaymentRequired,
	})
	if enrichMgr.AccountEpoch() != 1 {
		t.Fatalf("account epoch after 402 = %d, want 1", enrichMgr.AccountEpoch())
	}
	if err := embedMgr.Retry(ctx); err != nil {
		t.Fatalf("embed Retry recovery: %v", err)
	}
	if enrichMgr.AccountEpoch() != 2 || enrichMgr.Generation() != 1 {
		t.Fatalf("after recovery: accountEpoch=%d enrichGen=%d, want (2, 1)", enrichMgr.AccountEpoch(), enrichMgr.Generation())
	}

	close(releaseFallback)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := rp.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	eng, err := store.GetEngramUncached(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}
	failedMask, err := adapter.(plugin.StageFailureStore).FailedStagesForEngram(ctx, ws, eng)
	if err != nil {
		t.Fatal(err)
	}
	if failedMask != 0 {
		t.Fatalf("FailedStagesForEngram = %d, want 0 (stale pre-outage 400 latched permanently)", failedMask)
	}

	phase.Store(1)
	res, err := svc.Enrich(ctx, eng, plugin.DigestSummarized)
	if err != nil || res == nil || res.Summary != "clean summary" {
		t.Fatalf("resubmission Enrich = (%+v, %v), want clean summary", res, err)
	}
}

func TestAnthropic_ForcedToolMissingOrNonObjectInputIsTransient(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "missing tool_use input with preamble text",
			body: `{"content":[{"type":"text","text":"Here is the summary."},{"type":"tool_use","name":"summarize_memory"}],"stop_reason":"tool_use"}`,
		},
		{
			name: "empty string tool_use input",
			body: `{"content":[{"type":"tool_use","name":"summarize_memory","input":""}],"stop_reason":"tool_use"}`,
		},
		{
			name: "null tool_use input with preamble text",
			body: `{"content":[{"type":"text","text":"Here is the summary."},{"type":"tool_use","name":"summarize_memory","input":null}],"stop_reason":"tool_use"}`,
		},
		{
			name: "array tool_use input",
			body: `{"content":[{"type":"tool_use","name":"summarize_memory","input":[]}],"stop_reason":"tool_use"}`,
		},
		{
			name: "stop_reason tool_use with only text block",
			body: `{"content":[{"type":"text","text":"Here is the summary."}],"stop_reason":"tool_use"}`,
		},
		{
			name: "empty JSON object tool_use input with whitespace and preamble",
			body: `{"content":[{"type":"text","text":"Preamble"},{"type":"tool_use","name":"summarize_memory","input":{ }}],"stop_reason":"tool_use"}`,
		},
		{
			name: "empty JSON object tool_use input",
			body: `{"content":[{"type":"tool_use","name":"summarize_memory","input":{}}],"stop_reason":"tool_use"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				if calls.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn"}`))
					return
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			p := NewAnthropicLLMProvider()
			defer p.Close()
			if err := p.Init(context.Background(), LLMProviderConfig{
				BaseURL: srv.URL,
				Model:   "claude-haiku",
				APIKey:  "k",
			}); err != nil {
				t.Fatalf("Init: %v", err)
			}

			pipe := NewPipeline(p, NewTokenBucketLimiter(100, 100))
			eng := &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "body"}
			res, err := pipe.Run(context.Background(), eng, plugin.DigestSummarized)
			if err == nil || res != nil {
				t.Fatalf("pipeline Run = (%+v, %v), want error and nil result", res, err)
			}
			var envErr *provider.ProviderEnvelopeError
			if !errors.As(err, &envErr) {
				t.Fatalf("err = %T (%v), want *provider.ProviderEnvelopeError", err, err)
			}
			split := plugin.SplitEnrichmentErrors(err, plugin.DigestSummarized)
			if split.PermStageMask != 0 {
				t.Fatalf("SplitEnrichmentErrors PermStageMask = %d, want 0", split.PermStageMask)
			}
			if split.SystemicErr == nil {
				t.Fatalf("SplitEnrichmentErrors SystemicErr = nil, want transient error")
			}
		})
	}

	t.Run("empty tool_use input preserves refusal and max_tokens semantics and accepts keyed empty arrays", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			stage        plugin.EnrichmentStages
			body         string
			wantCategory ParseErrorCategory
			wantOK       bool
		}{
			{
				name:         "refusal with empty tool_use input",
				stage:        plugin.DigestSummarized,
				body:         `{"content":[{"type":"tool_use","name":"summarize_memory","input":{ }}],"stop_reason":"refusal"}`,
				wantCategory: ParseErrRefusal,
			},
			{
				name:         "max_tokens with empty tool_use input",
				stage:        plugin.DigestSummarized,
				body:         `{"content":[{"type":"tool_use","name":"summarize_memory","input":{ }}],"stop_reason":"max_tokens"}`,
				wantCategory: ParseErrTruncated,
			},
			{
				name:   "entities with empty array field still accepted",
				stage:  plugin.DigestEntities,
				body:   `{"content":[{"type":"tool_use","name":"extract_entities","input":{"entities":[]}}],"stop_reason":"tool_use"}`,
				wantOK: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					if calls.Add(1) == 1 {
						_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn"}`))
						return
					}
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				p := NewAnthropicLLMProvider()
				defer p.Close()
				if err := p.Init(context.Background(), LLMProviderConfig{
					BaseURL: srv.URL,
					Model:   "claude-haiku",
					APIKey:  "k",
				}); err != nil {
					t.Fatalf("Init: %v", err)
				}

				pipe := NewPipeline(p, NewTokenBucketLimiter(100, 100))
				eng := &storage.Engram{ID: storage.NewULID(), Concept: "c", Content: "body"}
				res, err := pipe.Run(context.Background(), eng, tc.stage)
				if tc.wantOK {
					if err != nil || res == nil || res.Entities == nil || len(res.Entities) != 0 {
						t.Fatalf("pipeline Run = (%+v, %v), want empty non-nil Entities slice", res, err)
					}
					return
				}
				var parseErr *ParseError
				if !errors.As(err, &parseErr) || parseErr.Category != tc.wantCategory {
					t.Fatalf("err = %T (%v), want ParseError(%s)", err, err, tc.wantCategory)
				}
			})
		}
	})
}

func TestRetryEnrichment_LoopbackCanary503PreservesRetryAfterAndFallbackBackoff(t *testing.T) {
	runCase := func(t *testing.T, immediate bool, retryAfterHeader string, minDelay, maxDelay time.Duration) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req openaiChatRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			userContent := ""
			for _, m := range req.Messages {
				if m.Role == "user" {
					userContent = m.Content
				}
			}
			if userContent == `{"ok":true}` {
				_ = json.NewEncoder(w).Encode(openaiChatResponse{
					Choices: []openaiChoice{{
						FinishReason: "stop",
						Message:      openaiMessage{Role: "assistant", Content: `{"ok":true}`},
					}},
				})
				return
			}
			if userContent == "ok" {
				if retryAfterHeader != "" {
					w.Header().Set("Retry-After", retryAfterHeader)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"service unavailable"}}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
		}))
		defer srv.Close()

		svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Close()
		svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

		mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, nil)
		if err != nil {
			t.Fatalf("InitSupervised: %v", err)
		}

		db, err := pebble.Open("retry-canary-503-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 64})
		defer store.Close()

		ctx := context.Background()
		ws := store.ResolveVaultPrefix("retry-canary-503-vault")
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "doc",
			Content: "retry content",
		})
		if err != nil {
			t.Fatal(err)
		}
		eng, err := store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}

		if immediate {
			preOut := mgr.ObserveItemErrorForShape(ctx, mgr.AdmissionEpoch(), "prior:8", plugin.StageCanaryShape(plugin.DigestSummarized, TokensSummaryV1), &plugin.ProviderError{
				Provider:   "openai",
				StatusCode: http.StatusBadRequest,
			})
			if preOut.Disposition != provider.DispositionDefer400 {
				t.Fatalf("prior 400 disposition = %v, want defer", preOut.Disposition)
			}
		}

		err = plugin.RetryEnrichment(ctx, plugin.NewStoreAdapter(store, nil), svc, plugin.EngramRef{WS: ws, ID: id}, eng)
		var se *provider.StateError
		if !errors.As(err, &se) {
			t.Fatalf("RetryEnrichment err = %T (%v), want *provider.StateError", err, err)
		}
		if se.State != provider.StateDegradedTransient || se.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("StateError = (state=%v, status=%d), want (degraded_transient, 503)", se.State, se.StatusCode)
		}
		if se.RetryAfter < minDelay || se.RetryAfter > maxDelay {
			t.Fatalf("StateError RetryAfter = %v, want in [%v, %v]", se.RetryAfter, minDelay, maxDelay)
		}
	}

	t.Run("flushed canary 503 with Retry-After 3600", func(t *testing.T) {
		runCase(t, false, "3600", 3595*time.Second, 3605*time.Second)
	})
	t.Run("immediate canary 503 with Retry-After 3600", func(t *testing.T) {
		runCase(t, true, "3600", 3595*time.Second, 3605*time.Second)
	})
	t.Run("flushed canary 503 without Retry-After uses local backoff", func(t *testing.T) {
		runCase(t, false, "", 500*time.Millisecond, 2*time.Second)
	})

	for _, immediate := range []bool{false, true} {
		name := "flushed canary 503 with Retry-After 3600 behind concurrent 60s 429 keeps 3600s"
		if immediate {
			name = "immediate canary 503 with Retry-After 3600 behind concurrent 60s 429 keeps 3600s"
		}
		t.Run(name, func(t *testing.T) {
			canaryEntered := make(chan struct{})
			releaseCanary := make(chan struct{})
			var canaryOnce sync.Once

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req openaiChatRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				userContent := ""
				for _, m := range req.Messages {
					if m.Role == "user" {
						userContent = m.Content
					}
				}
				if userContent == `{"ok":true}` {
					_ = json.NewEncoder(w).Encode(openaiChatResponse{
						Choices: []openaiChoice{{
							FinishReason: "stop",
							Message:      openaiMessage{Role: "assistant", Content: `{"ok":true}`},
						}},
					})
					return
				}
				if userContent == "ok" {
					canaryOnce.Do(func() { close(canaryEntered) })
					<-releaseCanary
					w.Header().Set("Retry-After", "3600")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"message":"service unavailable"}}`))
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
			}))
			defer srv.Close()

			clk := newFixedEnrichClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
			svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

			mgr, err := svc.InitSupervised(context.Background(), plugin.PluginConfig{APIKey: "k"}, nil, clk)
			if err != nil {
				t.Fatalf("InitSupervised: %v", err)
			}

			db, err := pebble.Open("retry-overlap-429-503-test", &pebble.Options{FS: vfs.NewMem()})
			if err != nil {
				t.Fatal(err)
			}
			store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 64})
			defer store.Close()

			ctx := context.Background()
			ws := store.ResolveVaultPrefix("retry-overlap-vault")
			id, err := store.WriteEngram(ctx, ws, &storage.Engram{
				State:   storage.StateActive,
				Concept: "doc",
				Content: "overlap content",
			})
			if err != nil {
				t.Fatal(err)
			}
			eng, err := store.GetEngramUncached(ctx, ws, id)
			if err != nil {
				t.Fatal(err)
			}

			epoch := mgr.AdmissionEpoch()
			if immediate {
				preOut := mgr.ObserveItemErrorForShape(ctx, epoch, "prior:8", plugin.StageCanaryShape(plugin.DigestSummarized, TokensSummaryV1), &plugin.ProviderError{
					Provider:   "openai",
					StatusCode: http.StatusBadRequest,
				})
				if preOut.Disposition != provider.DispositionDefer400 {
					t.Fatalf("prior 400 disposition = %v, want defer", preOut.Disposition)
				}
			}

			retryDone := make(chan error, 1)
			go func() {
				retryDone <- plugin.RetryEnrichment(ctx, plugin.NewStoreAdapter(store, nil), svc, plugin.EngramRef{WS: ws, ID: id}, eng)
			}()
			<-canaryEntered

			mgr.ObserveItemError(ctx, epoch, "concurrent-429", &plugin.ProviderError{
				Provider:      "openai",
				StatusCode:    http.StatusTooManyRequests,
				Retryable:     true,
				RetryAfter:    time.Minute,
				HasRetryAfter: true,
			})
			close(releaseCanary)

			err = <-retryDone
			var se *provider.StateError
			if !errors.As(err, &se) {
				t.Fatalf("RetryEnrichment err = %T (%v), want *provider.StateError", err, err)
			}
			if se.State != provider.StateThrottled {
				t.Fatalf("StateError.State = %v, want throttled", se.State)
			}
			if se.RetryAfter != time.Hour {
				t.Fatalf("StateError.RetryAfter = %v, want 1h", se.RetryAfter)
			}
			if rem := mgr.Status().RetryNotBefore.Sub(clk.Now()); rem != time.Hour {
				t.Fatalf("manager RetryNotBefore remaining = %v, want 1h", rem)
			}
		})
	}
}

type fixedEnrichClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFixedEnrichClock(start time.Time) *fixedEnrichClock {
	return &fixedEnrichClock{now: start}
}

func (c *fixedEnrichClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedEnrichClock) NewTimer(d time.Duration) provider.Timer {
	return provider.SystemClock().NewTimer(d)
}

func (c *fixedEnrichClock) After(d time.Duration) <-chan time.Time {
	return provider.SystemClock().After(d)
}

func TestRetroactiveEnrich_SingleHeaderless429AdvancesBackoffOnce(t *testing.T) {
	var itemCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openaiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		userContent := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				userContent = m.Content
			}
		}
		if userContent == `{"ok":true}` {
			_ = json.NewEncoder(w).Encode(openaiChatResponse{
				Choices: []openaiChoice{{
					FinishReason: "stop",
					Message:      openaiMessage{Role: "assistant", Content: `{"ok":true}`},
				}},
			})
			return
		}
		itemCalls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer srv.Close()

	clk := newFixedEnrichClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	svc, err := NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.jitterFn = func(d time.Duration) time.Duration { return d }
	svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

	ctx := context.Background()
	mgr, err := svc.InitSupervised(ctx, plugin.PluginConfig{APIKey: "sk-r6-5-enrich"}, nil, clk)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}
	if got := mgr.Generation(); got != 1 {
		t.Fatalf("initial generation = %d, want 1", got)
	}

	db, err := pebble.Open("r6-5-enrich-worker-429", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 64})
	defer store.Close()

	ws := store.ResolveVaultPrefix("r6-5-vault")
	if _, err := store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "rate-limit-once",
		Content: "single headerless 429",
	}); err != nil {
		t.Fatal(err)
	}

	rp := plugin.NewRetroactiveProcessor(plugin.NewStoreAdapter(store, nil), svc, plugin.DigestEnrich)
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
	if delay := mgr.Status().RetryNotBefore.Sub(clk.Now()); delay != time.Second {
		t.Fatalf("step-1 backoff delay = %v, want 1s", delay)
	}
}
