package activation

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/types"
)

type controlledClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *controlledClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *controlledClock) NewTimer(d time.Duration) provider.Timer {
	return provider.SystemClock().NewTimer(d)
}

func (c *controlledClock) After(d time.Duration) <-chan time.Time {
	return time.After(d)
}

func (c *controlledClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type slowCountingEmbedder struct {
	calls   atomic.Int32
	block   chan struct{}
	delay   time.Duration
	vec     []float32
	err     error
	mgr     *provider.Manager
	onEmbed func(context.Context)
}

func (e *slowCountingEmbedder) Embed(ctx context.Context, _ []string) ([]float32, error) {
	e.calls.Add(1)
	if e.onEmbed != nil {
		e.onEmbed(ctx)
	}
	if e.err != nil {
		return nil, e.err
	}
	if e.delay > 0 {
		timer := time.NewTimer(e.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if e.block != nil {
		select {
		case <-e.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return e.vec, nil
}

func (e *slowCountingEmbedder) Tokenize(text string) []string { return []string{text} }

func (e *slowCountingEmbedder) ProviderManager() *provider.Manager { return e.mgr }

type recordingFTS struct {
	results []ScoredID
	onRun   func()
}

func (f *recordingFTS) Search(_ context.Context, _ [8]byte, _ string, _ int) ([]ScoredID, error) {
	if f.onRun != nil {
		f.onRun()
	}
	return f.results, nil
}

type dimMismatchHNSW struct {
	want int
	got  int
}

func (h *dimMismatchHNSW) Search(_ context.Context, _ [8]byte, _ []float32, _ int) ([]ScoredID, error) {
	return nil, &types.DimMismatchError{Want: h.want, Got: h.got}
}

func TestRun_SlowEmbedFirstFailoverAndOpenCircuitFastFail(t *testing.T) {
	store := newInternalStubStore()
	eng := &storage.Engram{
		Concept:    "circuit failover note",
		Content:    "circuit failover note content",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
		State:      storage.StateActive,
	}
	store.addEngramSeparateEmbedding(eng, []float32{1, 0, 0})

	ftsEntered := make(chan struct{})
	embedEntered := make(chan struct{})
	var ftsOnce, embedOnce sync.Once
	var ftsObservedEmbed, embedObservedFTS atomic.Bool
	fts := &recordingFTS{
		results: []ScoredID{{ID: eng.ID, Score: 0.25}},
		onRun: func() {
			ftsOnce.Do(func() {
				close(ftsEntered)
				select {
				case <-embedEntered:
					ftsObservedEmbed.Store(true)
				case <-time.After(5 * time.Second):
				}
			})
		},
	}
	emb := &slowCountingEmbedder{
		block: make(chan struct{}),
		onEmbed: func(ctx context.Context) {
			embedOnce.Do(func() {
				close(embedEntered)
				select {
				case <-ftsEntered:
					embedObservedFTS.Store(true)
				case <-ctx.Done():
				}
			})
		},
	}
	clk := &controlledClock{now: time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)}
	cb := provider.NewQueryCircuitBreaker(provider.QueryBreakerConfig{Clock: clk})
	e := New(store, fts, &nilAwareHNSW{}, emb)
	defer e.Close()
	e.SetQueryCircuitBreaker(cb)
	e.SetQueryEmbedTimeout(250 * time.Millisecond)

	res1, err := e.Run(context.Background(), &ActivateRequest{
		VaultID:    1,
		Context:    []string{"circuit failover"},
		Threshold:  0.10,
		MaxResults: 5,
		Weights: &Weights{
			SemanticSimilarity: 0.60,
			FullTextRelevance:  0.40,
			UseACTR:            true,
		},
	})
	if err != nil {
		t.Fatalf("first Run failed: %v", err)
	}
	if !ftsObservedEmbed.Load() || !embedObservedFTS.Load() {
		t.Fatalf("FTS and embed did not overlap at two-way barrier: ftsObservedEmbed=%v embedObservedFTS=%v", ftsObservedEmbed.Load(), embedObservedFTS.Load())
	}
	if !res1.SemanticDegraded || res1.SemanticDegradedReason != DegradedEmbedTimeout {
		t.Fatalf("first degraded=(%v,%q), want (true,%q)", res1.SemanticDegraded, res1.SemanticDegradedReason, DegradedEmbedTimeout)
	}
	if len(res1.Activations) != 1 || res1.Activations[0].Engram.ID != eng.ID {
		t.Fatalf("first activations = %d, want 1 (%v)", len(res1.Activations), eng.ID)
	}
	if emb.calls.Load() != 1 {
		t.Fatalf("embed calls after first query = %d, want 1", emb.calls.Load())
	}
	if cb.State() != provider.BreakerOpen {
		t.Fatalf("query breaker state = %v, want open", cb.State())
	}

	res2, err := e.Run(context.Background(), &ActivateRequest{
		VaultID:    1,
		Context:    []string{"circuit failover"},
		Threshold:  0.10,
		MaxResults: 5,
		Weights: &Weights{
			SemanticSimilarity: 0.60,
			FullTextRelevance:  0.40,
			UseACTR:            true,
		},
	})
	if err != nil {
		t.Fatalf("second Run failed: %v", err)
	}
	if !res2.SemanticDegraded || res2.SemanticDegradedReason != DegradedEmbedTimeout {
		t.Fatalf("second degraded=(%v,%q), want (true,%q)", res2.SemanticDegraded, res2.SemanticDegradedReason, DegradedEmbedTimeout)
	}
	if len(res2.Activations) != 1 || res2.Activations[0].Engram.ID != eng.ID {
		t.Fatalf("second activations = %d, want 1", len(res2.Activations))
	}
	if emb.calls.Load() != 1 {
		t.Fatalf("open breaker still called embedder: calls=%d, want 1", emb.calls.Load())
	}
}

type stubProviderErr struct {
	provider   string
	status     int
	retryAfter time.Duration
}

func (e *stubProviderErr) Error() string        { return "provider error" }
func (e *stubProviderErr) ProviderName() string { return e.provider }
func (e *stubProviderErr) ProviderStatusCode() int {
	return e.status
}
func (e *stubProviderErr) ProviderRetryAfter() (time.Duration, bool) {
	return e.retryAfter, e.retryAfter > 0
}

func TestRun_SupervisorPreemptsQueryCircuitBreaker(t *testing.T) {
	store := newInternalStubStore()
	eng := &storage.Engram{
		Concept:    "supervisor preempt note",
		Content:    "supervisor preempt note content",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
		State:      storage.StateActive,
	}
	store.addEngramSeparateEmbedding(eng, []float32{1, 0, 0})

	clk := &controlledClock{now: time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)}
	var probeOK atomic.Bool
	mgr := provider.NewManager(provider.ManagerConfig{
		Name:         "embed-test",
		InitialState: provider.StateHealthy,
		Clock:        clk,
		Probe: func(context.Context) error {
			if probeOK.Load() {
				return nil
			}
			return &stubProviderErr{provider: "embed-test", status: 402}
		},
	})
	defer mgr.Stop()

	emb := &slowCountingEmbedder{vec: []float32{1, 0, 0}, mgr: mgr}
	fts := &recordingFTS{results: []ScoredID{{ID: eng.ID, Score: 0.30}}}
	e := New(store, fts, &nilAwareHNSW{}, emb)
	defer e.Close()
	e.SetQueryCircuitBreaker(provider.NewQueryCircuitBreaker(provider.QueryBreakerConfig{
		Clock:      clk,
		Supervisor: mgr,
	}))

	mgr.ObserveItemError(context.Background(), mgr.AdmissionEpoch(), "item", &stubProviderErr{
		provider:   "embed-test",
		status:     429,
		retryAfter: time.Minute,
	})
	if mgr.State() != provider.StateThrottled {
		t.Fatalf("manager state = %v, want throttled", mgr.State())
	}

	res, err := e.Run(context.Background(), &ActivateRequest{
		VaultID:    1,
		Context:    []string{"supervisor preempt"},
		Threshold:  0.10,
		MaxResults: 5,
		Weights:    &Weights{SemanticSimilarity: 0.60, FullTextRelevance: 0.40, UseACTR: true},
	})
	if err != nil {
		t.Fatalf("throttled Run: %v", err)
	}
	if !res.SemanticDegraded || res.SemanticDegradedReason != DegradedEmbedUnavailable {
		t.Fatalf("throttled degraded=(%v,%q), want (true,%q)", res.SemanticDegraded, res.SemanticDegradedReason, DegradedEmbedUnavailable)
	}
	if emb.calls.Load() != 0 {
		t.Fatalf("throttled supervisor called embedder %d times, want 0", emb.calls.Load())
	}

	mgr.ObserveItemError(context.Background(), mgr.AdmissionEpoch(), "item", &stubProviderErr{
		provider: "embed-test",
		status:   402,
	})
	if mgr.State() != provider.StatePausedOperatorAction {
		t.Fatalf("manager state = %v, want paused_operator_action", mgr.State())
	}
	res, err = e.Run(context.Background(), &ActivateRequest{
		VaultID:    1,
		Context:    []string{"supervisor preempt"},
		Threshold:  0.10,
		MaxResults: 5,
		Weights:    &Weights{SemanticSimilarity: 0.60, FullTextRelevance: 0.40, UseACTR: true},
	})
	if err != nil {
		t.Fatalf("paused Run: %v", err)
	}
	if !res.SemanticDegraded || emb.calls.Load() != 0 {
		t.Fatalf("paused supervisor degraded=%v calls=%d, want true and 0", res.SemanticDegraded, emb.calls.Load())
	}

	probeOK.Store(true)
	if err := mgr.Retry(context.Background()); !provider.IsStateError(err) {
		t.Fatalf("mgr.Retry before 429 deadline = %v, want StateError", err)
	}
	clk.Advance(time.Minute)
	if err := mgr.Retry(context.Background()); err != nil {
		t.Fatalf("mgr.Retry: %v", err)
	}
	res, err = e.Run(context.Background(), &ActivateRequest{
		VaultID:    1,
		Context:    []string{"supervisor preempt"},
		Threshold:  0.10,
		MaxResults: 5,
		Weights:    &Weights{SemanticSimilarity: 0.60, FullTextRelevance: 0.40, UseACTR: true},
	})
	if err != nil {
		t.Fatalf("recovered Run: %v", err)
	}
	if res.SemanticDegraded {
		t.Fatalf("recovered recall still degraded: %q", res.SemanticDegradedReason)
	}
	if emb.calls.Load() != 1 {
		t.Fatalf("recovered recall embed calls = %d, want 1", emb.calls.Load())
	}
}

func TestPhase6Score_DegradedWeightRedistribution(t *testing.T) {
	store := newInternalStubStore()
	e := newTestActivationEngine(store)
	defer e.Close()

	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	e.SetScoreClockForTesting(func() time.Time { return now })

	eng := &storage.Engram{
		Concept:     "degraded lexical rescue",
		Content:     "degraded lexical rescue content",
		Confidence:  1.0,
		Stability:   30.0,
		Relevance:   0.8,
		AccessCount: 0,
		LastAccess:  now,
		State:       storage.StateActive,
	}
	store.addEngramSeparateEmbedding(eng, []float32{1, 0, 0})

	fused := []fusedCandidate{{id: eng.ID, rrfScore: 0.016, ftsScore: 0.20, vectorScore: 0}}
	degradedP1 := &phase1Result{
		queryStr:               "degraded lexical rescue",
		semanticDegraded:       true,
		semanticDegradedReason: DegradedEmbedTimeout,
	}

	t.Run("ACTR_0.20_rescued_at_0.10_rejected_at_0.30", func(t *testing.T) {
		weights := &Weights{SemanticSimilarity: 0.60, FullTextRelevance: 0.40, UseACTR: true}
		res10, err := e.phase6Score(context.Background(), &ActivateRequest{
			VaultID:    1,
			MaxResults: 10,
			Threshold:  0.10,
			Weights:    weights,
		}, [8]byte{}, fused, nil, degradedP1)
		if err != nil {
			t.Fatal(err)
		}
		if len(res10.Activations) != 1 {
			t.Fatalf("at threshold 0.10: activations = %d, want 1", len(res10.Activations))
		}
		got := res10.Activations[0].Components.ContentMatch
		if math.Abs(got-0.20) > 1e-6 {
			t.Fatalf("ContentMatch = %v, want 0.20", got)
		}
		if !res10.SemanticDegraded || res10.SemanticDegradedReason != DegradedEmbedTimeout {
			t.Fatalf("degraded = (%v,%q), want (true,%q)", res10.SemanticDegraded, res10.SemanticDegradedReason, DegradedEmbedTimeout)
		}

		res30, err := e.phase6Score(context.Background(), &ActivateRequest{
			VaultID:      1,
			MaxResults:   10,
			Threshold:    0.30,
			ThresholdSet: true,
			Weights:      weights,
		}, [8]byte{}, fused, nil, degradedP1)
		if err != nil {
			t.Fatal(err)
		}
		if len(res30.Activations) != 0 || !res30.Abstained {
			t.Fatalf("at explicit threshold 0.30: activations=%d abstained=%v, want 0 and true", len(res30.Activations), res30.Abstained)
		}
	})

	t.Run("ACTR_explicit_zero_fts_weight_preserved", func(t *testing.T) {
		weights := &Weights{SemanticSimilarity: 1.0, FullTextRelevance: 0.0, UseACTR: true}
		res, err := e.phase6Score(context.Background(), &ActivateRequest{
			VaultID:    1,
			MaxResults: 10,
			Threshold:  0.10,
			Weights:    weights,
		}, [8]byte{}, fused, nil, degradedP1)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Activations) != 0 {
			t.Fatalf("explicit fts_weight=0 was redistributed: activations=%d, want 0", len(res.Activations))
		}
	})

	t.Run("ACTR_nil_weights_fallback_redistributes_0.35_onto_0.25", func(t *testing.T) {
		res, err := e.phase6Score(context.Background(), &ActivateRequest{
			VaultID:    1,
			MaxResults: 10,
			Threshold:  0.10,
		}, [8]byte{}, fused, nil, degradedP1)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Activations) != 1 {
			t.Fatalf("nil-weights degraded activations = %d, want 1", len(res.Activations))
		}
		if math.Abs(res.Activations[0].Components.ContentMatch-0.12) > 1e-6 {
			t.Fatalf("ContentMatch = %v, want 0.12 (0.60 * 0.20)", res.Activations[0].Components.ContentMatch)
		}
	})

	t.Run("weighted_sum_transfers_content_weight_preserving_non_content", func(t *testing.T) {
		weights := &Weights{
			SemanticSimilarity: 0.35,
			FullTextRelevance:  0.25,
			DecayFactor:        0.20,
			HebbianBoost:       0.10,
			AccessFrequency:    0.05,
			Recency:            0.05,
			DisableACTR:        true,
		}
		res, err := e.phase6Score(context.Background(), &ActivateRequest{
			VaultID:    1,
			MaxResults: 10,
			Threshold:  0.10,
			Weights:    weights,
		}, [8]byte{}, fused, nil, degradedP1)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Activations) != 1 {
			t.Fatalf("weighted_sum activations = %d, want 1", len(res.Activations))
		}
		wantRaw := 0.60*0.20 + 0.20*1.0 + 0.10*0.0 + 0.05*0.0 + 0.05*1.0
		gotRaw := res.Activations[0].Components.Raw
		if math.Abs(gotRaw-wantRaw) > 1e-6 {
			t.Fatalf("weighted_sum Raw = %v, want %v", gotRaw, wantRaw)
		}
	})

	t.Run("rrf_fuses_available_lists_only", func(t *testing.T) {
		rrfStore := newInternalStubStore()
		rrfStore.addEngramSeparateEmbedding(eng, []float32{1, 0, 0})
		rrfStore.recent = nil
		rrfFTS := &recordingFTS{results: []ScoredID{{ID: eng.ID, Score: 0.45}}}
		failEmb := &slowCountingEmbedder{err: errors.New("embed backend offline")}
		rrfEngine := New(rrfStore, rrfFTS, &nilAwareHNSW{}, failEmb)
		defer rrfEngine.Close()
		rrfEngine.SetScoreClockForTesting(func() time.Time { return now })

		res, err := rrfEngine.Run(context.Background(), &ActivateRequest{
			VaultID:    1,
			Context:    []string{"degraded lexical rescue"},
			MaxResults: 10,
			Threshold:  0.001,
			Weights: &Weights{
				SemanticSimilarity: 0.60,
				FullTextRelevance:  0.40,
				UseRRFFusion:       true,
				DisableACTR:        true,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !res.SemanticDegraded || res.SemanticDegradedReason != DegradedEmbedUnavailable {
			t.Fatalf("rrf degraded=(%v,%q), want (true,%q)", res.SemanticDegraded, res.SemanticDegradedReason, DegradedEmbedUnavailable)
		}
		if len(res.Activations) != 1 || res.Activations[0].Engram.ID != eng.ID {
			t.Fatalf("rrf activations = %+v, want 1 FTS-only match (%s)", res.Activations, eng.ID)
		}
		wantRRF := 1.0 / (rrfK_FTS + 1.0)
		if math.Abs(res.Activations[0].Score-wantRRF) > 1e-6 || res.Activations[0].Components.FullTextRelevance != 0.45 {
			t.Fatalf("rrf score=%v (want %v) fts=%v, want exact rank-1 lexical RRF contribution", res.Activations[0].Score, wantRRF, res.Activations[0].Components.FullTextRelevance)
		}
	})

	t.Run("CGDN_preserves_positive_gate_constraint", func(t *testing.T) {
		weights := &Weights{
			SemanticSimilarity: 0.60,
			FullTextRelevance:  0.40,
			DecayFactor:        0.20,
			UseCGDN:            true,
			DisableACTR:        true,
		}
		resPos, err := e.phase6Score(context.Background(), &ActivateRequest{
			VaultID:    1,
			MaxResults: 10,
			Threshold:  0.10,
			Weights:    weights,
		}, [8]byte{}, fused, nil, degradedP1)
		if err != nil {
			t.Fatal(err)
		}
		if len(resPos.Activations) != 0 {
			t.Fatalf("CGDN at positive threshold returned %d rows, want 0", len(resPos.Activations))
		}
		resZero, err := e.phase6Score(context.Background(), &ActivateRequest{
			VaultID:      1,
			MaxResults:   10,
			Threshold:    0.0,
			ThresholdSet: true,
			Weights:      weights,
		}, [8]byte{}, fused, nil, degradedP1)
		if err != nil {
			t.Fatal(err)
		}
		if len(resZero.Activations) != 1 {
			t.Fatalf("CGDN at threshold 0 returned %d rows, want 1", len(resZero.Activations))
		}
	})
}

func TestRun_RemainingDeadlineInsideReserveSkipsEmbedWithoutTrippingBreaker(t *testing.T) {
	store := newInternalStubStore()
	eng := &storage.Engram{
		Concept:    "tight deadline note",
		Content:    "tight deadline note content",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
		State:      storage.StateActive,
	}
	store.addEngramSeparateEmbedding(eng, []float32{1, 0, 0})

	emb := &slowCountingEmbedder{vec: []float32{1, 0, 0}}
	fts := &recordingFTS{results: []ScoredID{{ID: eng.ID, Score: 0.25}}}
	clk := &controlledClock{now: time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)}
	cb := provider.NewQueryCircuitBreaker(provider.QueryBreakerConfig{Clock: clk})
	e := New(store, fts, &nilAwareHNSW{}, emb)
	defer e.Close()
	e.SetQueryCircuitBreaker(cb)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	res, err := e.Run(ctx, &ActivateRequest{
		VaultID:    1,
		Context:    []string{"tight deadline"},
		Threshold:  0.10,
		MaxResults: 5,
		Weights:    &Weights{SemanticSimilarity: 0.60, FullTextRelevance: 0.40, UseACTR: true},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if emb.calls.Load() != 0 {
		t.Fatalf("remaining deadline inside reserve called embedder %d times, want 0", emb.calls.Load())
	}
	if !res.SemanticDegraded || res.SemanticDegradedReason != DegradedEmbedTimeout {
		t.Fatalf("degraded=(%v,%q), want (true,%q)", res.SemanticDegraded, res.SemanticDegradedReason, DegradedEmbedTimeout)
	}
	if len(res.Activations) != 1 {
		t.Fatalf("activations = %d, want 1 via lexical fallback", len(res.Activations))
	}
	if cb.State() != provider.BreakerClosed {
		t.Fatalf("breaker state = %v, want closed (tight caller deadline must not trip breaker)", cb.State())
	}
}

func TestRun_DimMismatchDegradesAndRedistributesLexicalWeights(t *testing.T) {
	store := newInternalStubStore()
	eng := &storage.Engram{
		Concept:    "dim mismatch target",
		Content:    "dim mismatch target content",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
		State:      storage.StateActive,
	}
	store.addEngramSeparateEmbedding(eng, make([]float32, 384))

	fts := &recordingFTS{results: []ScoredID{{ID: eng.ID, Score: 0.20}}}
	emb := &slowCountingEmbedder{vec: make([]float32, 768)}
	emb.vec[0] = 1
	e := New(store, fts, &dimMismatchHNSW{want: 384, got: 768}, emb)
	defer e.Close()

	for _, tc := range []struct {
		name      string
		embedding []float32
	}{
		{"phase1And2 query embed mismatch", nil},
		{"phase2 explicit embedding mismatch", emb.vec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := e.Run(context.Background(), &ActivateRequest{
				VaultID:    1,
				Context:    []string{"dim mismatch target"},
				Embedding:  tc.embedding,
				Threshold:  0.10,
				MaxResults: 5,
				Weights:    &Weights{SemanticSimilarity: 0.60, FullTextRelevance: 0.40, UseACTR: true},
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if !res.SemanticDegraded || res.SemanticDegradedReason != DegradedDimMismatch {
				t.Fatalf("degraded=(%v,%q), want (true,%q)", res.SemanticDegraded, res.SemanticDegradedReason, DegradedDimMismatch)
			}
			if len(res.Activations) != 1 || res.Activations[0].Engram.ID != eng.ID {
				t.Fatalf("0.20 lexical hit was not rescued under dim mismatch: activations=%d", len(res.Activations))
			}
			if math.Abs(res.Activations[0].Components.ContentMatch-0.20) > 1e-6 {
				t.Fatalf("ContentMatch = %v, want 0.20 after degraded redistribution", res.Activations[0].Components.ContentMatch)
			}
		})
	}
}

func TestRun_ZeroVectorErrorPreservesReasonWithoutTrippingBreaker(t *testing.T) {
	store := newInternalStubStore()
	eng := &storage.Engram{
		Concept:    "zero vec note",
		Content:    "zero vec note content",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
		State:      storage.StateActive,
	}
	store.addEngramSeparateEmbedding(eng, []float32{1, 0, 0})

	emb := &slowCountingEmbedder{err: provider.ErrZeroVector}
	fts := &recordingFTS{results: []ScoredID{{ID: eng.ID, Score: 0.25}}}
	clk := &controlledClock{now: time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)}
	cb := provider.NewQueryCircuitBreaker(provider.QueryBreakerConfig{Clock: clk})
	e := New(store, fts, &nilAwareHNSW{}, emb)
	defer e.Close()
	e.SetQueryCircuitBreaker(cb)

	for i := 0; i < 3; i++ {
		res, err := e.Run(context.Background(), &ActivateRequest{
			VaultID:    1,
			Context:    []string{"zero vec"},
			Threshold:  0.10,
			MaxResults: 5,
			Weights:    &Weights{SemanticSimilarity: 0.60, FullTextRelevance: 0.40, UseACTR: true},
		})
		if err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
		if !res.SemanticDegraded || res.SemanticDegradedReason != DegradedEmbedZeroVector {
			t.Fatalf("Run %d degraded=(%v,%q), want (true,%q)", i, res.SemanticDegraded, res.SemanticDegradedReason, DegradedEmbedZeroVector)
		}
		if len(res.Activations) != 1 {
			t.Fatalf("Run %d activations = %d, want 1", i, len(res.Activations))
		}
	}
	if cb.State() != provider.BreakerClosed {
		t.Fatalf("breaker state = %v, want closed on ErrZeroVector", cb.State())
	}
}

type blockingRetiredStore struct {
	*internalStubStore
	delay time.Duration
	calls atomic.Int32
}

func (s *blockingRetiredStore) RetiredIDs(ctx context.Context, _ [8]byte) (storage.RetiredView, error) {
	s.calls.Add(1)
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return storage.RetiredView{}, nil
	case <-ctx.Done():
		return storage.RetiredView{}, ctx.Err()
	}
}

type staticHNSW struct {
	results []ScoredID
}

func (h *staticHNSW) Search(_ context.Context, _ [8]byte, _ []float32, _ int) ([]ScoredID, error) {
	return h.results, nil
}

func TestRun_ColdRetiredScanDoesNotExhaustQueryEmbedBudgetOrTripBreaker(t *testing.T) {
	base := newInternalStubStore()
	eng := &storage.Engram{
		Concept:    "cold retired scan target",
		Content:    "cold retired scan target content",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
		State:      storage.StateActive,
	}
	base.addEngramSeparateEmbedding(eng, []float32{1, 0, 0})

	store := &blockingRetiredStore{
		internalStubStore: base,
		delay:             120 * time.Millisecond,
	}
	var observedRemaining atomic.Int64
	emb := &slowCountingEmbedder{
		delay: 20 * time.Millisecond,
		vec:   []float32{1, 0, 0},
		onEmbed: func(ctx context.Context) {
			if dl, ok := ctx.Deadline(); ok {
				observedRemaining.Store(int64(time.Until(dl)))
			}
		},
	}
	fts := &recordingFTS{results: []ScoredID{{ID: eng.ID, Score: 0.25}}}
	hnsw := &staticHNSW{results: []ScoredID{{ID: eng.ID, Score: 0.95}}}
	clk := &controlledClock{now: time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)}
	cb := provider.NewQueryCircuitBreaker(provider.QueryBreakerConfig{Clock: clk})

	e := New(store, fts, hnsw, emb)
	defer e.Close()
	e.SetQueryCircuitBreaker(cb)
	e.SetQueryEmbedTimeout(100 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	res, err := e.Run(ctx, &ActivateRequest{
		VaultID:             1,
		Context:             []string{"cold retired scan"},
		Threshold:           0.10,
		MaxResults:          5,
		EmbedBudgetFraction: 0.5,
		Weights:             &Weights{SemanticSimilarity: 0.60, FullTextRelevance: 0.40, UseACTR: true},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if store.calls.Load() != 1 {
		t.Fatalf("RetiredIDs calls = %d, want 1", store.calls.Load())
	}
	if emb.calls.Load() != 1 {
		t.Fatalf("embed calls = %d, want 1", emb.calls.Load())
	}
	if gotBudget := time.Duration(observedRemaining.Load()); gotBudget < 70*time.Millisecond {
		t.Fatalf("embed ctx remaining at dispatch = %v, want near full 100ms budget", gotBudget)
	}
	if res.SemanticDegraded || res.SemanticDegradedReason != "" {
		t.Fatalf("cold retired scan degraded recall: (%v,%q)", res.SemanticDegraded, res.SemanticDegradedReason)
	}
	if cb.State() != provider.BreakerClosed {
		t.Fatalf("cold retired scan tripped query circuit breaker: state=%v", cb.State())
	}
	if len(res.Activations) != 1 || res.Activations[0].Engram.ID != eng.ID {
		t.Fatalf("activations = %+v, want 1 (%v)", res.Activations, eng.ID)
	}
}
