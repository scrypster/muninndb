package releasegate

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

func TestGate_Issue05_BootProviderRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := provider.BackendID{Endpoint: "https://embed.invalid", Model: "configured-model", Purpose: "query"}
		var calls atomic.Int32
		m := provider.NewManager(provider.ManagerConfig{
			Backend: backend,
			Jitter:  func(d time.Duration) time.Duration { return d },
			Probe: func(context.Context) error {
				if calls.Add(1) == 1 {
					return &plugin.ProviderError{StatusCode: 503}
				}
				return nil
			},
		})
		defer m.Stop()
		m.Start(t.Context())
		synctest.Wait()
		require.Equal(t, provider.StateDegradedTransient, m.State())
		require.Equal(t, backend, m.Status().Backend)
		_, _, _, err := m.Admit(t.Context())
		require.Error(t, err)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, int32(2), calls.Load())
		require.Equal(t, provider.StateHealthy, m.State())
		require.Equal(t, backend, m.Status().Backend)
		epoch, _, cancel, err := m.Admit(t.Context())
		require.NoError(t, err)
		cancel()
		require.Equal(t, uint64(1), epoch.ConfigGen)
	})
}

type blockedEmbedder struct{ calls atomic.Int32 }

func (e *blockedEmbedder) Embed(ctx context.Context, _ []string) ([]float32, error) {
	e.calls.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}
func (*blockedEmbedder) Tokenize(s string) []string { return strings.Fields(s) }

type lexicalHit struct{ id storage.ULID }

func (h lexicalHit) Search(context.Context, [8]byte, string, int) ([]activation.ScoredID, error) {
	return []activation.ScoredID{{ID: h.id, Score: 0.20}}, nil
}

type outage struct {
	engine   *activation.ActivationEngine
	embedder *blockedEmbedder
	ws       [8]byte
	id       storage.ULID
}

func newOutage(t testing.TB) outage {
	db := v2test.New(t)
	store := v2bridge.New(db, policy.NewSystemClock())
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	ws := store.VaultPrefix("sample")
	now := time.Unix(1700000000, 0)
	id, err := store.WriteEngram(t.Context(), ws, &storage.Engram{
		Concept: "quarry", Content: "quartzite", State: storage.StateActive,
		Confidence: 1, Stability: 30, LastAccess: now, CreatedAt: now,
	})
	require.NoError(t, err)
	reg := hnsw.NewV2Registry(store, nil)
	t.Cleanup(reg.Close)
	embedder := new(blockedEmbedder)
	engine := activation.New(store, lexicalHit{id}, activation.NewHNSWAdapter(reg), embedder)
	t.Cleanup(engine.Close)
	engine.SetQueryEmbedTimeout(250 * time.Millisecond)
	engine.SetScoreClockForTesting(func() time.Time { return now })
	return outage{engine, embedder, ws, id}
}

func (o outage) query(ctx context.Context, threshold float64) (*activation.ActivateResult, error) {
	return o.engine.Run(ctx, &activation.ActivateRequest{
		VaultPrefix: o.ws, Context: []string{"quartzite"}, MaxResults: 5, Threshold: threshold, ThresholdSet: true,
		Weights: &activation.Weights{UseACTR: true, SemanticSimilarity: 0.60, FullTextRelevance: 0.40},
	})
}

func (o outage) failover(t testing.TB, ctx context.Context) (time.Duration, time.Duration) {
	t.Helper()
	cb := provider.NewQueryCircuitBreaker(provider.QueryBreakerConfig{})
	o.engine.SetQueryCircuitBreaker(cb)
	before := o.embedder.calls.Load()
	var latency [2]time.Duration
	for i := range latency {
		start := time.Now()
		result, err := o.query(ctx, 0.10)
		latency[i] = time.Since(start)
		require.NoError(t, err)
		require.Equal(t, provider.BreakerOpen, cb.State())
		require.True(t, result.SemanticDegraded)
		require.Equal(t, activation.DegradedEmbedTimeout, result.SemanticDegradedReason)
		require.Len(t, result.Activations, 1)
		hit := result.Activations[0]
		require.Equal(t, o.id, hit.Engram.ID)
		require.InDelta(t, 0.20, hit.Components.ContentMatch, 1e-6)
		require.Equal(t, before+1, o.embedder.calls.Load())
	}
	return latency[0], latency[1]
}

func TestGate_Issue09_FastFailEmbedAndRuntimeLexicalTransfer(t *testing.T) {
	o := newOutage(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	o.failover(t, ctx)
	result, err := o.query(ctx, 0.30)
	require.NoError(t, err)
	require.True(t, result.Abstained)
	require.Empty(t, result.Activations)
	require.Equal(t, int32(1), o.embedder.calls.Load())
}

type countedClock struct {
	provider.Clock
	timers atomic.Int32
}

func (c *countedClock) After(d time.Duration) <-chan time.Time {
	c.timers.Add(1)
	return c.Clock.After(d)
}

func (c *countedClock) NewTimer(d time.Duration) provider.Timer {
	c.timers.Add(1)
	return c.Clock.NewTimer(d)
}

func TestGate_Issue12_Provider402ZeroStormCanaryAndAtomicEnrich(t *testing.T) {
	for code, want := range map[int]provider.ErrorClass{
		400: provider.ErrorClassPermanentContent,
		402: provider.ErrorClassOperatorAction,
		429: provider.ErrorClassRateLimited,
		503: provider.ErrorClassTransient,
	} {
		require.Equal(t, want, provider.ClassifyError(&plugin.ProviderError{StatusCode: code}).Class)
	}
	t.Run("paused billing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := &countedClock{Clock: provider.SystemClock()}
			var probes atomic.Int32
			m := provider.NewManager(provider.ManagerConfig{
				Clock:        clock,
				InitialState: provider.StateHealthy,
				Probe: func(context.Context) error {
					probes.Add(1)
					return nil
				},
			})
			defer m.Stop()
			m.Start(t.Context())
			epoch := m.AdmissionEpoch()
			for range 1000 {
				result := m.ObserveItemError(t.Context(), epoch, "item", &plugin.ProviderError{StatusCode: 402})
				require.Equal(t, provider.DispositionOperatorAction, result.Disposition)
			}
			synctest.Wait()
			time.Sleep(24 * time.Hour)
			synctest.Wait()
			require.Equal(t, provider.StatePausedOperatorAction, m.State())
			require.Zero(t, probes.Load())
			require.Zero(t, clock.timers.Load())
		})
	})
	for _, systemic := range []bool{true, false} {
		var calls int
		bad := &plugin.ProviderError{StatusCode: 400}
		m := provider.NewManager(provider.ManagerConfig{
			InitialState: provider.StateHealthy,
			Canary: func(context.Context) error {
				calls++
				if systemic {
					return bad
				}
				return nil
			},
		})
		defer m.Stop()
		epoch := m.AdmissionEpoch()
		first := m.ObserveItemError(t.Context(), epoch, "one", bad)
		require.Equal(t, provider.DispositionDefer400, first.Disposition)
		require.Zero(t, calls)
		second := m.ObserveItemError(t.Context(), epoch, "two", bad)
		require.Equal(t, 1, calls)
		if systemic {
			require.Equal(t, provider.StatePausedOperatorAction, m.State())
			require.Equal(t, provider.DispositionOperatorAction, second.Disposition)
			require.Empty(t, second.ConfirmedItems)
		} else {
			require.Equal(t, provider.StateHealthy, m.State())
			require.Equal(t, provider.DispositionPermanentContent, second.Disposition)
			require.ElementsMatch(t, []string{"one", "two"}, second.ConfirmedItems)
		}
	}
	t.Run("conditional commit", atomicEnrichment)
}
