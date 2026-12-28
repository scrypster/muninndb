package embed

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/scrypster/muninndb/internal/plugin"
)

func TestOpenAICompatibleProviders(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		batchSize   int
		provider    Provider
	}{
		{"openai", "text-embedding-3-small", 2048, &OpenAIProvider{}},
		{"jina", "jina-embeddings-v3", 2048, &JinaProvider{}},
		{"mistral", "mistral-embed", 512, &MistralProvider{}},
		{"voyage", "voyage-3", 128, &VoyageProvider{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.provider
			if p.Name() != tc.name || p.MaxBatchSize() != tc.batchSize {
				t.Fatalf("unexpected provider %s with batch size %d", p.Name(), p.MaxBatchSize())
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected %s %s or headers", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var req struct {
					Model string
					Input []string
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != tc.model || len(req.Input) == 0 {
					t.Errorf("unexpected request %+v: %v", req, err)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch req.Input[0] {
				case "dimension detection probe":
					io.WriteString(w, `{"data":[{"embedding":[1,0]}]}`)
				case "first":
					if !slices.Equal(req.Input, []string{"first", "second"}) {
						t.Errorf("unexpected inputs %v", req.Input)
					}
					io.WriteString(w, `{"data":[{"index":1,"embedding":[0.3,0.4]},{"index":0,"embedding":[0.1,0.2]}]}`)
				case "unindexed":
					io.WriteString(w, `{"data":[{"embedding":[ 1e-1, 2e-1 ]},{"embedding":[0.3,0.4]}]}`)
				case "invalid JSON":
					io.WriteString(w, `not json`)
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer srv.Close()
			cfg := ProviderHTTPConfig{BaseURL: srv.URL, Model: tc.model}
			if _, err := p.Init(t.Context(), cfg); err == nil {
				t.Fatal("accepted missing API key")
			}
			cfg.APIKey = "test-key"
			if dim, err := p.Init(t.Context(), cfg); err != nil || dim != 2 {
				t.Fatalf("probe returned dimension %d, %v", dim, err)
			}
			for _, first := range []string{"first", "unindexed"} {
				got, err := p.EmbedBatch(t.Context(), []string{first, "second"})
				if err != nil || !slices.Equal(got, []float32{0.1, 0.2, 0.3, 0.4}) {
					t.Errorf("%s: got %v, %v", first, got, err)
				}
			}
			if _, err := p.EmbedBatch(t.Context(), []string{"invalid JSON"}); err == nil {
				t.Error("accepted invalid JSON")
			}
			_, err := p.EmbedBatch(t.Context(), []string{"server error"})
			if httpErr, ok := errors.AsType[*plugin.ProviderError](err); !ok || httpErr.StatusCode != http.StatusInternalServerError || httpErr.Provider != tc.name || !httpErr.Retryable {
				t.Errorf("expected a retryable HTTP 500 from %s, got %v", tc.name, err)
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOpenAIProviderRejectsInvalidProbe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"no data", 200, `{"data":[]}`},
		{"empty", 200, `{"data":[{"embedding":[]}]}`},
		{"zero", 200, `{"data":[{"embedding":[0,0]}]}`},
		{"extra row", 200, `{"data":[{"embedding":[1]},{"embedding":[2]}]}`},
		{"wrong index", 200, `{"data":[{"index":1,"embedding":[1]}]}`},
		{"invalid JSON", 200, `not json`},
		{"unauthorized", 401, ""},
		{"rate limit", 429, ""},
		{"server error", 500, ""},
		{"unreachable", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			if tc.status == 0 {
				srv.Close()
			}
			p := &OpenAIProvider{}
			defer p.Close()
			dim, err := p.Init(t.Context(), ProviderHTTPConfig{BaseURL: srv.URL, Model: "test-model", APIKey: "test-key"})
			if err == nil || dim != 0 {
				t.Fatalf("probe returned dimension %d, %v", dim, err)
			}
			if tc.status >= 400 {
				if httpErr, ok := errors.AsType[*plugin.ProviderError](err); !ok || httpErr.StatusCode != tc.status {
					t.Fatalf("lost HTTP status: %v", err)
				}
			}
		})
	}
}
