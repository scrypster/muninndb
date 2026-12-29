package engine

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/fts"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

type fixedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedClock) NewTimer(d time.Duration) provider.Timer {
	return provider.SystemClock().NewTimer(d)
}

func (c *fixedClock) After(d time.Duration) <-chan time.Time {
	return time.After(d)
}

type hungCountingEmbedder struct {
	calls atomic.Int32
}

func (h *hungCountingEmbedder) Embed(ctx context.Context, _ []string) ([]float32, error) {
	h.calls.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (h *hungCountingEmbedder) Tokenize(text string) []string { return strings.Fields(text) }

func TestActivate_HungEmbedderFastFailAndLexicalRedistribution(t *testing.T) {

	db := v2test.New(t)
	store := v2bridge.New(db, policy.NewSystemClock())
	ftsIdx := fts.NewV2Index(store)
	hnswReg := hnswpkg.NewV2Registry(store, nil)
	emb := &hungCountingEmbedder{}
	clk := &fixedClock{now: time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)}
	cb := provider.NewQueryCircuitBreaker(provider.QueryBreakerConfig{Clock: clk})
	actEngine := activation.New(store, activation.NewFTSAdapter(ftsIdx), activation.NewHNSWAdapter(hnswReg), emb)
	actEngine.SetQueryCircuitBreaker(cb)
	eng := NewEngine(EngineConfig{
		Store:             store,
		FTSIndex:          ftsIdx,
		ActivationEngine:  actEngine,
		Embedder:          emb,
		HNSWRegistry:      hnswReg,
		EmbedModelName:    "bge-small-en-v1.5",
		QueryEmbedTimeout: 50 * time.Millisecond,
	})
	defer func() {
		eng.Stop()
		store.Close()
	}()

	ctx := context.Background()
	const vault = "degrade-redistrib-vault"
	for _, note := range [][2]string{
		{"harbor lighthouse", "foghorn maintenance occurs every spring along the southern breakwater"},
		{"orchard pruning", "apple trees are pruned during dormant winter weeks before frost breaks"},
		{"bridge masonry", "limestone arches require mortar repointing after freeze thaw cycles"},
		{"observatory dome", "telescope mirrors are washed with distilled water in low humidity"},
		{"tram depot", "overhead pantograph carbon strips are measured after every thousand miles"},
	} {
		if _, err := eng.Write(ctx, &mbp.WriteRequest{Vault: vault, Concept: note[0], Content: note[1]}); err != nil {
			t.Fatal(err)
		}
	}
	w, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "quartzite quarry",
		Content: "quartzite blocks are hauled from the northern ridge every autumn",
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.waitWriteTimeIdle()

	query := []string{"quartzite feldspar mica olivine basalt"}

	resp1, err := eng.Activate(ctx, &mbp.ActivateRequest{
		Vault:      vault,
		Context:    query,
		MaxResults: 5,
	})
	if err != nil {
		t.Fatalf("first degraded Activate failed: %v", err)
	}
	if !resp1.SemanticDegraded || resp1.SemanticDegradedReason != activation.DegradedEmbedTimeout {
		t.Fatalf("degraded=(%v,%q), want (true,%q)", resp1.SemanticDegraded, resp1.SemanticDegradedReason, activation.DegradedEmbedTimeout)
	}
	if cb.State() != provider.BreakerOpen {
		t.Fatalf("breaker state after timeout = %v, want open", cb.State())
	}
	if len(resp1.Activations) != 1 || resp1.Activations[0].ID != w.ID {
		t.Fatalf("expected 0.20 lexical match to survive 0.10 threshold via weight redistribution; got %d activations", len(resp1.Activations))
	}
	item := resp1.Activations[0]
	if item.RelevanceBand != activation.RelevanceUncalibrated || item.RelevanceBandBasis != activation.BasisSemanticDegraded {
		t.Fatalf("relevance band=(%q,%q), want (%q,%q)", item.RelevanceBand, item.RelevanceBandBasis, activation.RelevanceUncalibrated, activation.BasisSemanticDegraded)
	}
	if item.ScoreComponents.FullTextRelevance <= 0.10 || item.ScoreComponents.FullTextRelevance >= 0.30 {
		t.Fatalf("unexpected fixture FTS score %v (want in (0.10, 0.30) to exercise 0.10 rescue vs 0.30 reject)", item.ScoreComponents.FullTextRelevance)
	}

	if _, err := cb.Allow(); err == nil {
		t.Fatal("open breaker Allow() should fail immediately before second Activate")
	}
	resp2, err := eng.Activate(ctx, &mbp.ActivateRequest{
		Vault:      vault,
		Context:    query,
		MaxResults: 5,
	})
	if err != nil {
		t.Fatalf("open-circuit Activate failed: %v", err)
	}
	if emb.calls.Load() != 1 {
		t.Fatalf("open circuit called embedder %d times, want 1", emb.calls.Load())
	}
	if len(resp2.Activations) != 1 || resp2.Activations[0].ID != w.ID {
		t.Fatalf("open-circuit activations = %d, want 1", len(resp2.Activations))
	}

	respHighThresh, err := eng.Activate(ctx, &mbp.ActivateRequest{
		Vault:        vault,
		Context:      query,
		Threshold:    0.30,
		ThresholdSet: true,
		MaxResults:   5,
	})
	if err != nil {
		t.Fatalf("high-threshold Activate failed: %v", err)
	}
	if len(respHighThresh.Activations) != 0 {
		t.Fatalf("explicit 0.30 threshold should reject ~0.20 lexical hit; got %d activations", len(respHighThresh.Activations))
	}
}
