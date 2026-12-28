package embed

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/scrypster/muninndb/internal/plugin"
)

func TestEmbedServiceRejectsMalformedRows(t *testing.T) {
	const probe = `{"data":[{"embedding":[1,0,0],"index":0}]}`
	const privateText = "12345678901234567890123456789"
	for _, tc := range []struct {
		scheme, name, probe, response string
	}{
		{"openai", "duplicate index", probe, `{"data":[{"index":0,"embedding":[1,2,3]},{"index":0,"embedding":[4,5,6]}]}`},
		{"jina", "unequal dimensions", probe, `{"data":[{"index":1,"embedding":[1,2]},{"index":0,"embedding":[3,4,5,6]}]}`},
		{"mistral", "index beyond batch", probe, `{"data":[{"index":0,"embedding":[1,2,3]},{"index":2,"embedding":[4,5,6]}]}`},
		{"voyage", "negative index", probe, `{"data":[{"index":-1,"embedding":[1,2,3]},{"index":1,"embedding":[4,5,6]}]}`},
		{"openai", "mixed indexing", probe, `{"data":[{"embedding":[1,2,3]},{"index":1,"embedding":[4,5,6]}]}`},
		{"openai", "null index", probe, `{"data":[{"index":null,"embedding":[1,2,3]},{"embedding":[4,5,6]}]}`},
		{"openai", "null component", probe, `{"data":[{"embedding":[1,null,3]},{"embedding":[4,5,6]}]}`},
		{"openai", "extra JSON", probe, `{"data":[{"embedding":[1,2,3]},{"embedding":[4,5,6]}]}{}`},
		{"cohere", "dimension changed", `{"embeddings":{"float":[[1,0,0]]}}`, `{"embeddings":{"float":[[1,2],[3,4]]}}`},
		{"google", "missing row", `{"embedding":{"values":[1,0,0]}}`, `{"embeddings":[{"values":[1,2,3]}]}`},
		{"ollama", "unequal dimensions", `{"embeddings":[[1,0,0]]}`, `{"embeddings":[[1,2],[3,4,5,6]]}`},
		{"ollama", "zero row", `{"embeddings":[[1,0,0]]}`, `{"embeddings":[[1,2,3],[0,0,0]]}`},
		{"ollama", "echoed overflow", `{"embeddings":[[1,0,0]]}`, `{"embeddings":[[1,2,3],[4,5,` + privateText + `e40]]}`},
	} {
		t.Run(tc.scheme+"/"+tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet || r.URL.Path == "/api/show" {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					io.WriteString(w, tc.probe)
					return
				}
				io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			url := tc.scheme + "://test-model"
			if tc.scheme == "ollama" {
				url = "ollama://" + srv.Listener.Addr().String() + "/test-model"
			}
			svc, err := NewEmbedService(url)
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			svc.provCfg.BaseURL = srv.URL
			if err := svc.Init(t.Context(), plugin.PluginConfig{APIKey: "test-key"}); err != nil {
				t.Fatal(err)
			}
			got, err := svc.Embed(t.Context(), []string{"north", privateText})
			providerErr, ok := errors.AsType[*plugin.ProviderError](err)
			if err == nil || got != nil || ok && providerErr.IsPermanentContent() || strings.Contains(err.Error(), privateText) {
				t.Fatalf("expected a safe provider error and no partial results, got %v, %v", got, err)
			}
			stats := svc.LLMStats()
			if stats.Errors != 1 || stats.Calls != 1 || calls.Load() != 2 {
				t.Fatalf("got %d requests including the probe and stats %+v", calls.Load(), stats)
			}
		})
	}
}
