package plugin

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
)

func TestRetroactiveProviderOutageWithWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		row := &Engram{ID: ULID{2}, Content: "document"}
		store := newFlagAwareStore(&Engram{ID: ULID{1}, Content: "first"}, row)
		var out atomic.Bool
		var probeAttempts atomic.Int32
		enrich := &enrichMockForRetro{enrichFunc: func(_ context.Context, item *Engram) (*EnrichmentResult, error) {
			if item.ID == (ULID{1}) {
				out.Store(true)
				return &EnrichmentResult{Summary: "first"}, nil
			}
			if out.Load() {
				if probeAttempts.Add(1) <= 4 {
					return nil, &ProviderError{StatusCode: 503, Retryable: true}
				}
				out.Store(false)
			}
			return &EnrichmentResult{Summary: "ready"}, nil
		}}
		rp := NewRetroactiveProcessor(store, enrich, DigestEnrich)
		rp.Start(t.Context())
		defer rp.Stop()
		synctest.Wait()

		if got := rp.ProviderManager().State(); got != provider.StateDegradedTransient {
			t.Fatalf("state during 503 outage = %v, want degraded_transient", got)
		}
		callsDuringOutage := probeAttempts.Load()
		for range 10 {
			rp.Notify()
			synctest.Wait()
		}
		if probeAttempts.Load() != callsDuringOutage {
			t.Fatalf("write notifications fanned out during outage: calls %d -> %d", callsDuringOutage, probeAttempts.Load())
		}

		time.Sleep(30 * time.Second)
		synctest.Wait()

		if got := rp.Stats(); got.Processed != 2 || store.flags[row.ID] != DigestEnrich {
			t.Fatalf("after provider recovery: stats=%+v flags=%v state=%v", got, store.flags, rp.ProviderManager().State())
		}
	})
}

func TestRetroactiveDimensionReadFailure(t *testing.T) {
	for _, test := range []struct {
		name       string
		err        error
		wantChecks int
		wantErrors int64
	}{
		{"disk error", errors.New("cannot read record"), 1, 1},
		{"concurrent delete", fmt.Errorf("record removed: %w", storage.ErrNotFound), 2, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				embed := &mockEmbedPlugin{}
				store := newFlagAwareStore(&Engram{ID: ULID{1}}, &Engram{ID: ULID{2}})
				store.checkDimErr = test.err
				rp := NewRetroactiveProcessor(store, embed, DigestEmbed)
				rp.Start(t.Context())
				defer rp.Stop()
				synctest.Wait()
				if test.wantErrors != 0 {
					rp.Notify()
					synctest.Wait()
				}
				if got := rp.Stats(); got.Errors != test.wantErrors || got.Processed != 0 {
					t.Fatalf("before retry: stats=%+v", got)
				}
				time.Sleep(3 * time.Second)
				synctest.Wait()
				if got := rp.Stats(); got.Errors != 2*test.wantErrors || store.checkDimCalls != 2*test.wantChecks || embed.embedCalls != 0 || len(store.flags) != 0 {
					t.Fatalf("stats=%+v checks=%d calls=%d flags=%v", got, store.checkDimCalls, embed.embedCalls, store.flags)
				}
			})
		})
	}
}

func TestRetroactivePendingRowsDoNotStarveLaterVaults(t *testing.T) {
	store, registry, _ := openTestStoreWithHNSW(t)
	t.Cleanup(registry.Close)
	ctx := t.Context()
	first, later := store.VaultPrefix("first"), store.VaultPrefix("last")
	seedPending(t, store, first, 1, 1, 1001)
	last, err := store.WriteEngram(ctx, later, &Engram{Concept: "source", Content: "valid"})
	if err != nil {
		t.Fatal(err)
	}
	rp := NewRetroactiveProcessor(NewStoreAdapter(store, registry), &selectiveEmbedder{}, DigestEmbed)
	rp.processBatch(ctx)
	if got := rp.Stats(); got.Errors != 1000 || got.Processed != 0 {
		t.Fatalf("first pass: %+v", got)
	}
	rp.processBatch(ctx)
	registry.WaitPersisted()
	flags, err := store.GetDigestFlags(ctx, later, last)
	if err != nil || flags != DigestEmbed || registry.VaultVectors(later) != 1 {
		t.Fatalf("later vault: flags=%x err=%v stats=%+v", flags, err, rp.Stats())
	}
	failed, err := store.CountWithFlag(ctx, DigestEmbedFailed)
	if got := rp.Stats(); err != nil || failed != 0 || got.Errors != 1001 || got.Processed != 1 || got.Total != 1002 {
		t.Fatalf("after two passes: permanently failed=%d err=%v stats=%+v", failed, err, got)
	}
}

type selectiveEmbedder struct{ mockEmbedPlugin }

func (e *selectiveEmbedder) Embed(_ context.Context, texts []string) ([]float32, error) {
	vectors := make([]float32, len(texts)*e.Dimension())
	for i, text := range texts {
		if text == "source valid" {
			vectors[i*e.Dimension()] = 1
		}
	}
	return vectors, nil
}

func TestRetroactiveGrowthDuringSweep(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	t.Cleanup(reg.Close)
	ctx := t.Context()
	first, last := store.VaultPrefix("first"), store.VaultPrefix("last")
	seedPending(t, store, first, 1, 1, 1000)
	tail := seedPending(t, store, first, 1001, 100000, 3)
	follower := seedPending(t, store, last, 300001, 1, 1)[0]
	p := &enrichMockForRetro{enrichErr: ErrNothingToEnrich}
	rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), p, DigestEnrich)
	rp.processBatch(ctx)
	seedPending(t, store, first, 201002, 1, 1003)
	for i := range 3 {
		seedPending(t, store, first, 1002+i*1000, 1, 1000)
		before := p.callCount
		rp.processBatch(ctx)
		if calls := p.callCount - before; calls > 1000 {
			t.Fatalf("pass after insert %d attempted %d rows", i, calls)
		}
	}
	for _, id := range tail {
		if flags, err := store.GetDigestFlags(ctx, first, id); err != nil || flags != DigestEnrich {
			t.Errorf("original row %s after four passes: flags=%x err=%v", id, flags, err)
		}
	}
	if flags, err := store.GetDigestFlags(ctx, last, follower); err != nil || flags != DigestEnrich {
		t.Errorf("original row %s after four passes: flags=%x err=%v", follower, flags, err)
	}
	for range 3 {
		rp.processBatch(ctx)
	}
	completed, err := store.CountWithFlag(ctx, DigestEnrich)
	if got := rp.Stats(); err != nil || completed != 5007 || got.Processed != completed || got.Total != completed || p.callCount != 5007 || got.Errors != 0 {
		t.Fatalf("after drain: completed=%d err=%v calls=%d stats=%+v", completed, err, p.callCount, got)
	}
}

func TestRetroactiveInvalidRowsBackOffWhileIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newFlagAwareStore(&Engram{ID: ULID{1}, Content: "invalid"})
		rp := NewRetroactiveProcessor(store, &selectiveEmbedder{}, DigestEmbed)
		rp.Start(t.Context())
		defer rp.Stop()
		synctest.Wait()
		time.Sleep(7 * time.Second)
		synctest.Wait()
		if got := rp.Stats(); got.Errors != 2 {
			t.Fatalf("after seven idle seconds: %+v", got)
		}
		store.engrams = append(store.engrams, &Engram{ID: ULID{2}, Concept: "source", Content: "valid"})
		rp.Notify()
		synctest.Wait()
		if got := rp.Stats(); got.Processed != 1 || got.Errors != 3 {
			t.Fatalf("after write: %+v", got)
		}
		for range 10 {
			rp.Notify()
			synctest.Wait()
		}
		if got := rp.Stats(); got.Errors != 3 {
			t.Fatalf("retries after write burst: %+v", got)
		}
	})
}

func TestRetroactiveCancellationBetweenEmbeddingWrites(t *testing.T) {
	first := &Engram{ID: ULID{1}}
	second := &Engram{ID: ULID{2}}
	store := newFlagAwareStore(first, second)
	rp := NewRetroactiveProcessor(store, &mockEmbedPlugin{}, DigestEmbed)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var callbacks []ULID
	rp.SetOnEmbed(func(_ [8]byte, record *Engram, _ []float32) {
		callbacks = append(callbacks, record.ID)
		cancel()
	})
	rp.processBatch(ctx)
	if len(callbacks) != 1 || callbacks[0] != first.ID || store.flags[first.ID] != DigestEmbed || store.flags[second.ID] != 0 {
		t.Fatalf("after cancellation: callbacks=%v flags=%v", callbacks, store.flags)
	}
	rp.processBatch(t.Context())
	if len(callbacks) != 2 || callbacks[1] != second.ID || store.flags[second.ID] != DigestEmbed || rp.Stats().Errors != 0 {
		t.Fatalf("after retry: callbacks=%v flags=%v stats=%+v", callbacks, store.flags, rp.Stats())
	}
}
