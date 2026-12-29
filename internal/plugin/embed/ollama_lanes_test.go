package embed

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/scrypster/muninndb/internal/embedlane"
	"github.com/scrypster/muninndb/internal/metrics"
	"github.com/scrypster/muninndb/internal/plugin"
)

func ollamaEmbedService(t *testing.T, legacy bool, query string, onRequest func([]string)) *EmbedService {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var texts []string
		switch {
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusOK)
			return
		case r.URL.Path == "/api/embed" && !legacy:
			var req ollamaBatchEmbedRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			texts = req.Input
		case r.URL.Path == "/api/embeddings" && legacy:
			var req ollamaEmbedRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			texts = []string{req.Prompt}
		default:
			http.NotFound(w, r)
			return
		}
		if texts[0] != "dimension detection probe" {
			onRequest(texts)
		}
		vectors := make(embeddingRows, len(texts))
		for i, text := range texts {
			id, _ := strconv.Atoi(text)
			vectors[i] = embedding{float32(id), 1}
		}
		if legacy {
			json.NewEncoder(w).Encode(ollamaEmbedResponse{Embedding: vectors[0]})
		} else {
			json.NewEncoder(w).Encode(ollamaBatchEmbedResponse{Embeddings: vectors})
		}
	}))
	t.Cleanup(srv.Close)
	svc, err := NewEmbedService("ollama://" + srv.Listener.Addr().String() + "/test-model" + query)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Init(t.Context(), plugin.PluginConfig{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func TestOllamaProvider_QueryBypassesQueuedBatches(t *testing.T) {
	for _, endpoint := range []string{"/api/embed", "/api/embeddings"} {
		t.Run(endpoint, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			hold := make(chan struct{})
			arrivals := make(chan string, 12)
			svc := ollamaEmbedService(t, endpoint == "/api/embeddings", "?batch_size=3", func(texts []string) {
				arrivals <- texts[0]
				if texts[0] == "hold" {
					select {
					case <-hold:
					case <-ctx.Done():
					}
				}
			})
			var calls sync.WaitGroup
			defer calls.Wait()
			defer cancel()
			start := func(ctx context.Context, texts ...string) <-chan error {
				done := make(chan error, 1)
				calls.Go(func() { _, err := svc.Embed(ctx, texts); done <- err })
				return done
			}
			expect := func(want string) {
				t.Helper()
				select {
				case got := <-arrivals:
					if got != want {
						t.Fatalf("Ollama received %q, want %q", got, want)
					}
					t.Log("Ollama received", got)
				case <-ctx.Done():
					t.Fatalf("waiting for %q: %v", want, ctx.Err())
				}
			}
			waits := metrics.EmbedLaneWaitsTotal.WithLabelValues("batch")
			queue := func(ctx context.Context, texts ...string) <-chan error {
				t.Helper()
				before := testutil.ToFloat64(waits)
				done := start(ctx, texts...)
				for testutil.ToFloat64(waits) == before {
					select {
					case got := <-arrivals:
						t.Fatalf("Ollama received %q while first batch held", got)
					case err := <-done:
						t.Fatalf("queued call returned early: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					default:
						runtime.Gosched()
					}
				}
				return done
			}
			first := start(ctx, "hold")
			expect("hold")
			second := queue(ctx, "unmarked")
			bigCtx, stop := context.WithCancel(embedlane.WithQuery(ctx))
			defer stop()
			big := queue(bigCtx, "large", "2", "3", "4", "5")
			stop()
			if err := <-big; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled queued call = %v", err)
			}
			if _, err := svc.Embed(embedlane.WithQuery(ctx), []string{"query"}); err != nil {
				t.Fatal(err)
			}
			expect("query")
			close(hold)
			expect("unmarked")
			for _, done := range []<-chan error{first, second} {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestOllamaProvider_RequestSizesAndOrder(t *testing.T) {
	for _, tc := range []struct {
		name, query    string
		legacy, direct bool
		count          int
		want           []int
	}{
		{"default", "", false, false, 20, []int{8, 8, 4}},
		{"lowered", "?batch_size=3", false, false, 7, []int{3, 3, 1}},
		{"raised", "?batch_size=64", false, false, 100, []int{64, 36}},
		{"direct", "?batch_size=1024", false, true, 2049, []int{1024, 1024, 1}},
		{"legacy", "?batch_size=64", true, true, 3, []int{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var sizes []int
			svc := ollamaEmbedService(t, tc.legacy, tc.query, func(texts []string) {
				mu.Lock()
				defer mu.Unlock()
				sizes = append(sizes, len(texts))
			})
			texts := make([]string, tc.count)
			var want []float32
			for i := range texts {
				texts[i] = strconv.Itoa(i + 1)
				want = append(want, float32(i+1), 1)
			}
			embed := svc.Embed
			if tc.direct {
				embed = svc.runtime.Load().provider.EmbedBatch
			}
			got, err := embed(t.Context(), texts)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, want) {
				t.Fatal("embeddings did not match input order")
			}
			mu.Lock()
			defer mu.Unlock()
			t.Logf("%d texts, request sizes = %v", len(texts), sizes)
			if !slices.Equal(sizes, tc.want) {
				t.Errorf("want sizes %v", tc.want)
			}
		})
	}
}
