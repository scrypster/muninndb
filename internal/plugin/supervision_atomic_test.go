package plugin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

type logCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.records = append(c.records, r.Clone())
	c.mu.Unlock()
	return nil
}
func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }

func (c *logCapture) countAtOrAbove(lvl slog.Level) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.records {
		if r.Level >= lvl {
			n++
		}
	}
	return n
}

func (c *logCapture) containsMessage(substr string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.records {
		if strings.Contains(r.Message, substr) {
			return true
		}
	}
	return false
}

func TestRetroactiveProcessor_402StormZeroBackgroundRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &logCapture{}
		prev := slog.Default()
		slog.SetDefault(slog.New(logs))
		defer slog.SetDefault(prev)

		rows := make([]*Engram, 50)
		for i := range rows {
			rows[i] = &Engram{ID: ULID{byte(i + 1)}, Content: "pending work"}
		}
		store := newFlagAwareStore(rows...)
		var calls atomic.Int32
		var healthy atomic.Bool

		enrich := &enrichMockForRetro{
			mockPlugin: mockPlugin{name: "enrich-billing", tier: TierEnrich},
			enrichFunc: func(context.Context, *Engram) (*EnrichmentResult, error) {
				calls.Add(1)
				if !healthy.Load() {
					return nil, &ProviderError{Provider: "openai", StatusCode: http.StatusPaymentRequired}
				}
				return &EnrichmentResult{Summary: "ok"}, nil
			},
		}
		rp := NewRetroactiveProcessor(store, enrich, DigestEnrich)
		rp.Start(t.Context())
		defer rp.Stop()
		synctest.Wait()

		if rp.ProviderManager().State() != provider.StatePausedOperatorAction {
			t.Fatalf("state = %v, want paused_operator_action", rp.ProviderManager().State())
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls on 402 = %d, want 1", got)
		}
		if got := logs.countAtOrAbove(slog.LevelError); got != 1 {
			t.Fatalf("error log count = %d, want exactly 1", got)
		}

		for range 24 {
			rp.Notify()
			time.Sleep(time.Hour)
			synctest.Wait()
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("background retries during 24h pause = %d, want 0 (total calls 1)", got-1)
		}
		if len(store.flags) != 0 {
			t.Fatalf("402 must poison 0 records, got flags %v", store.flags)
		}

		healthy.Store(true)
		if err := rp.RetryProvider(t.Context()); err != nil {
			t.Fatalf("RetryProvider failed: %v", err)
		}
		synctest.Wait()
		if err := rp.WaitIdle(t.Context()); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}
		if got := rp.Stats().Processed; got != int64(len(rows)) {
			t.Fatalf("processed after explicit retry = %d, want %d", got, len(rows))
		}
	})
}

func TestRetroactiveProcessor_Systemic400PausesWithZeroPoisonedRecords(t *testing.T) {
	rows := []*Engram{
		{ID: ULID{1}, Content: "first"},
		{ID: ULID{2}, Content: "second"},
		{ID: ULID{3}, Content: "third"},
	}
	store := newFlagAwareStore(rows...)
	var calls atomic.Int32
	enrich := &enrichMockForRetro{
		mockPlugin: mockPlugin{name: "enrich-sys400", tier: TierEnrich},
		enrichFunc: func(context.Context, *Engram) (*EnrichmentResult, error) {
			calls.Add(1)
			return nil, &ProviderError{Provider: "openai", StatusCode: http.StatusBadRequest}
		},
	}
	rp := NewRetroactiveProcessor(store, enrich, DigestEnrich)
	state := rp.processBatch(context.Background())
	if state != passPaused {
		t.Fatalf("pass state = %v, want passPaused", state)
	}
	if rp.ProviderManager().State() != provider.StatePausedOperatorAction {
		t.Fatalf("manager state = %v, want paused_operator_action", rp.ProviderManager().State())
	}
	if len(store.flags) != 0 {
		t.Fatalf("systemic 400 poisoned %d records: %v", len(store.flags), store.flags)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3 (2 items + 1 canary)", calls.Load())
	}
}

func TestRetroactiveProcessor_ConcurrentDeleteTrashEvolveDuringEnrich_ZeroErrorsAndZeroOrphans(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, store *storage.PebbleStore, ws [8]byte, id ULID)
	}{
		{
			name: "hard delete while enrich in flight",
			mutate: func(t *testing.T, store *storage.PebbleStore, ws [8]byte, id ULID) {
				if _, err := store.DeleteEngram(context.Background(), ws, id); err != nil {
					t.Fatalf("DeleteEngram: %v", err)
				}
			},
		},
		{
			name: "soft delete trash while enrich in flight",
			mutate: func(t *testing.T, store *storage.PebbleStore, ws [8]byte, id ULID) {
				if err := store.SoftDelete(context.Background(), ws, id); err != nil {
					t.Fatalf("SoftDelete: %v", err)
				}
			},
		},
		{
			name: "evolve supersede while enrich in flight",
			mutate: func(t *testing.T, store *storage.PebbleStore, ws [8]byte, id ULID) {
				if _, err := store.StampValidUntil(context.Background(), ws, id, time.Now().Add(-time.Second), false); err != nil {
					t.Fatalf("StampValidUntil: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &logCapture{}
			prev := slog.Default()
			slog.SetDefault(slog.New(logs))
			defer slog.SetDefault(prev)

			store, reg, _ := openTestStoreWithHNSW(t)
			defer reg.Close()
			ws := store.ResolveVaultPrefix("atomic-enrich-vault")
			id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
				State:   storage.StateActive,
				Concept: "ephemeral note",
				Content: "ServiceAlpha connects to StoreBeta",
			})
			if err != nil {
				t.Fatal(err)
			}

			enrichStarted := make(chan struct{})
			releaseEnrich := make(chan struct{})
			enrich := &enrichMockForRetro{
				mockPlugin: mockPlugin{name: "enrich-race", tier: TierEnrich},
				enrichFunc: func(context.Context, *Engram) (*EnrichmentResult, error) {
					close(enrichStarted)
					<-releaseEnrich
					return &EnrichmentResult{
						Summary:    "ServiceAlpha uses StoreBeta.",
						KeyPoints:  []string{"uses StoreBeta"},
						MemoryType: "fact",
						TypeLabel:  "architecture",
						Entities: []ExtractedEntity{
							{Name: "ServiceAlpha", Type: "service", Confidence: 0.95},
							{Name: "StoreBeta", Type: "database", Confidence: 0.95},
						},
						Relationships: []ExtractedRelation{
							{FromEntity: "ServiceAlpha", ToEntity: "StoreBeta", RelType: "uses", Weight: 0.9},
						},
					}, nil
				},
			}

			rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
			rp.Start(context.Background())
			defer rp.Stop()

			<-enrichStarted
			tc.mutate(t, store, ws, id)
			close(releaseEnrich)

			if err := rp.WaitIdle(context.Background()); err != nil {
				t.Fatalf("WaitIdle: %v", err)
			}

			if rp.Stats().Errors != 0 {
				t.Fatalf("errors = %d, want 0 for superseded_deleted", rp.Stats().Errors)
			}
			if logs.countAtOrAbove(slog.LevelWarn) != 0 {
				t.Fatalf("expected 0 WARN/ERROR logs on concurrent delete/trash/evolve, got %d", logs.countAtOrAbove(slog.LevelWarn))
			}
			if logs.containsMessage("UpdateDigest") {
				t.Fatal("unexpected UpdateDigest error logged")
			}

			for _, entName := range []string{"ServiceAlpha", "StoreBeta"} {
				rec, err := store.GetEntityRecord(context.Background(), ws, entName)
				if err != nil {
					t.Fatalf("GetEntityRecord(%s): %v", entName, err)
				}
				if rec != nil {
					t.Fatalf("orphan entity record leaked for %q: %+v", entName, rec)
				}
			}
			var relCount int
			if err := store.ScanEngramRelationships(context.Background(), ws, id, func(storage.RelationshipRecord) error {
				relCount++
				return nil
			}); err != nil {
				t.Fatalf("ScanEngramRelationships: %v", err)
			}
			if relCount != 0 {
				t.Fatalf("orphan relationship records leaked: %d", relCount)
			}
		})
	}
}

type supervisedMockEnrich struct {
	mockPlugin
	mgr        *provider.Manager
	probeCalls atomic.Int32
	enrichFn   func(context.Context, *Engram, EnrichmentStages) (*EnrichmentResult, error)
}

func (s *supervisedMockEnrich) ProviderManager() *provider.Manager { return s.mgr }
func (s *supervisedMockEnrich) Enrich(ctx context.Context, eng *Engram, stages EnrichmentStages) (*EnrichmentResult, error) {
	return s.enrichFn(ctx, eng, stages)
}

func TestRetryEnrichment_PausedProviderProbesAndReportsStatus(t *testing.T) {
	var ok atomic.Bool
	var probes atomic.Int32

	sup := &supervisedMockEnrich{
		mockPlugin: mockPlugin{name: "enrich-openai", tier: TierEnrich},
		enrichFn: func(context.Context, *Engram, EnrichmentStages) (*EnrichmentResult, error) {
			return &EnrichmentResult{Summary: "recovered summary"}, nil
		},
	}
	sup.mgr = provider.NewManager(provider.ManagerConfig{
		Name:         sup.Name(),
		InitialState: provider.StateHealthy,
		Probe: func(context.Context) error {
			probes.Add(1)
			if !ok.Load() {
				return &ProviderError{Provider: "openai", StatusCode: http.StatusPaymentRequired}
			}
			return nil
		},
	})
	sup.mgr.RecordProbeOutcome(sup.mgr.Generation(), &ProviderError{Provider: "openai", StatusCode: http.StatusPaymentRequired})

	store := &mockPluginStore{}
	eng := &Engram{ID: ULID{9}, Concept: "c", Content: "body"}
	ref := EngramRef{ID: eng.ID}

	err := RetryEnrichment(context.Background(), store, sup, ref, eng)
	if err == nil {
		t.Fatal("expected error while provider remains 402 paused")
	}
	if !strings.Contains(err.Error(), "paused_operator_action") {
		t.Fatalf("expected exact provider status in error, got %v", err)
	}
	if probes.Load() != 1 {
		t.Fatalf("probe count = %d, want 1", probes.Load())
	}

	ok.Store(true)
	if err := RetryEnrichment(context.Background(), store, sup, ref, eng); err != nil {
		t.Fatalf("RetryEnrichment after recovery failed: %v", err)
	}
	if sup.mgr.State() != provider.StateHealthy {
		t.Fatalf("manager state = %v, want healthy", sup.mgr.State())
	}
	if probes.Load() != 2 {
		t.Fatalf("probe count = %d, want 2", probes.Load())
	}
}

func TestRegistry_SharesAccountLimitsAcrossEmbedAndEnrich(t *testing.T) {
	reg := NewRegistry()
	credRef := provider.CredentialRef("sk-shared-account-test")

	embedMgr := provider.NewManager(provider.ManagerConfig{
		Name: "embed-openai",
		Backend: provider.BackendID{
			Endpoint:      "https://api.openai.com/v1",
			CredentialRef: credRef,
			Model:         "text-embedding-3-small",
			Purpose:       "embed",
		},
		InitialState: provider.StateHealthy,
	})
	defer embedMgr.Stop()

	enrichMgr := provider.NewManager(provider.ManagerConfig{
		Name: "enrich-openai",
		Backend: provider.BackendID{
			Endpoint:      "https://api.openai.com/v1",
			CredentialRef: credRef,
			Model:         "gpt-4o-mini",
			Purpose:       "enrich",
		},
		InitialState: provider.StateHealthy,
	})
	defer enrichMgr.Stop()

	embedPlug := &supervisedMockEmbed{mockPlugin: mockPlugin{name: "embed-openai", tier: TierEmbed}, mgr: embedMgr}
	enrichPlug := &supervisedMockEnrich{mockPlugin: mockPlugin{name: "enrich-openai", tier: TierEnrich}, mgr: enrichMgr}

	if err := reg.Register(embedPlug); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(enrichPlug); err != nil {
		t.Fatal(err)
	}

	embedMgr.ObserveItemError(context.Background(), embedMgr.AdmissionEpoch(), "item", &ProviderError{
		Provider:   "openai",
		StatusCode: http.StatusPaymentRequired,
	})
	if enrichMgr.State() != provider.StatePausedOperatorAction {
		t.Fatalf("enrich manager state = %v, want paused_operator_action via shared account coordinator", enrichMgr.State())
	}
}

type supervisedMockEmbed struct {
	mockPlugin
	mgr *provider.Manager
}

func (s *supervisedMockEmbed) Embed(context.Context, []string) ([]float32, error) { return nil, nil }
func (s *supervisedMockEmbed) Dimension() int                                     { return 1536 }
func (s *supervisedMockEmbed) MaxBatchSize() int                                  { return 16 }
func (s *supervisedMockEmbed) ProviderManager() *provider.Manager                 { return s.mgr }

func TestRetroactiveProcessor_FollowerSkipsWorkAndResumesOnPromotion(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("follower-vault")
	id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "replicated note",
		Content: "content to enrich on leader only",
	})
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	enrich := &enrichMockForRetro{
		mockPlugin: mockPlugin{name: "enrich-follower", tier: TierEnrich},
		enrichFunc: func(context.Context, *Engram) (*EnrichmentResult, error) {
			calls.Add(1)
			return &EnrichmentResult{
				Summary:       "leader summary",
				KeyPoints:     []string{"k1"},
				MemoryType:    "fact",
				TypeLabel:     "note",
				Entities:      []ExtractedEntity{},
				Relationships: []ExtractedRelation{},
			}, nil
		},
	}

	var follower atomic.Bool
	follower.Store(true)
	rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
	rp.SetReplicaProbe(follower.Load)

	if st := rp.processBatch(context.Background()); st != passIdle {
		t.Fatalf("follower processBatch state = %v, want passIdle", st)
	}
	if calls.Load() != 0 {
		t.Fatalf("follower ran %d LLM calls, want 0", calls.Load())
	}
	if got := rp.Stats().Status; got != "follower" {
		t.Fatalf("follower status = %q, want follower", got)
	}

	follower.Store(false)
	if st := rp.processBatch(context.Background()); st != passComplete {
		t.Fatalf("promoted leader processBatch state = %v, want passComplete", st)
	}
	if calls.Load() != 1 {
		t.Fatalf("promoted leader ran %d LLM calls, want 1", calls.Load())
	}
	flags, err := store.GetDigestFlags(context.Background(), ws, id)
	if err != nil || flags&DigestEnrich == 0 {
		t.Fatalf("leader did not finalize DigestEnrich: flags=%#x err=%v", flags, err)
	}
}

func TestRetroactiveProcessor_ExpiredEngramsExcludedAcrossMultiplePasses(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("expired-vault")
	expiredID, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:      storage.StateActive,
		Concept:    "stale fact",
		Content:    "expired before enrichment",
		ValidUntil: time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	liveID, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "fresh fact",
		Content: "live memory",
	})
	if err != nil {
		t.Fatal(err)
	}

	var seenMu sync.Mutex
	var seen []ULID
	enrich := &enrichMockForRetro{
		mockPlugin: mockPlugin{name: "enrich-expired", tier: TierEnrich},
		enrichFunc: func(_ context.Context, eng *Engram) (*EnrichmentResult, error) {
			seenMu.Lock()
			seen = append(seen, eng.ID)
			seenMu.Unlock()
			return &EnrichmentResult{
				Summary:       "summary",
				MemoryType:    "fact",
				TypeLabel:     "note",
				Entities:      []ExtractedEntity{},
				Relationships: []ExtractedRelation{},
			}, nil
		},
	}

	rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
	for pass := 0; pass < 3; pass++ {
		rp.processBatch(context.Background())
	}
	seenMu.Lock()
	defer seenMu.Unlock()
	if len(seen) != 1 || seen[0] != liveID {
		t.Fatalf("seen engrams across 3 passes = %v, want only live %s (must exclude expired %s)", seen, liveID, expiredID)
	}
}

func TestRetroactiveProcessor_StageScoped413PreservesOtherStagesAndClearsOnEdit(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("stage-413-vault")
	id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "oversized entities",
		Content: "initial long content",
	})
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var stagesSeen []EnrichmentStages
	enrich := &supervisedMockEnrich{
		mockPlugin: mockPlugin{name: "enrich-413", tier: TierEnrich},
		enrichFn: func(_ context.Context, eng *Engram, stages EnrichmentStages) (*EnrichmentResult, error) {
			calls.Add(1)
			stagesSeen = append(stagesSeen, stages)
			if eng.Content == "initial long content" {
				return &EnrichmentResult{
					Summary:    "concise summary",
					KeyPoints:  []string{"k1"},
					MemoryType: "decision",
					TypeLabel:  "arch",
				}, &StageError{Stage: DigestEntities, Err: &ProviderError{Provider: "openai", StatusCode: http.StatusRequestEntityTooLarge}}
			}
			return &EnrichmentResult{
				Entities:      []ExtractedEntity{{Name: "Go", Type: "language", Confidence: 0.9}},
				Relationships: []ExtractedRelation{},
			}, nil
		},
	}

	rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
	rp.processBatch(context.Background())

	got, err := store.GetEngram(context.Background(), ws, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "concise summary" || got.MemoryType.String() != "decision" {
		t.Fatalf("unrelated stages were aborted/lost: summary=%q type=%q", got.Summary, got.MemoryType.String())
	}
	flags, err := store.GetDigestFlags(context.Background(), ws, id)
	if err != nil {
		t.Fatal(err)
	}
	if flags&DigestEnrichFailed != 0 {
		t.Fatalf("stage-scoped 413 must not set legacy DigestEnrichFailed bit: flags=%#x", flags)
	}

	rp.processBatch(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("second pass re-sent latched engram (%d calls, want 1)", calls.Load())
	}

	got.Content = "edited shorter content"
	got.UpdatedAt = got.UpdatedAt.Add(time.Second)
	if _, err := store.WriteEngram(context.Background(), ws, got); err != nil {
		t.Fatal(err)
	}

	rp.processBatch(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("edited content should invalidate stage latch and run entities+relationships (calls=%d, want 2)", calls.Load())
	}
	flags, err = store.GetDigestFlags(context.Background(), ws, id)
	if err != nil || flags&DigestEnrich == 0 || flags&DigestEntities == 0 {
		t.Fatalf("edited engram not finalized: flags=%#x err=%v", flags, err)
	}
}

func TestRetroactiveProcessor_DeletedEngramNeverGetsFailureFlagLatched(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("deleted-latch-vault")
	id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "doomed",
		Content: "content that gets 413 after delete",
	})
	if err != nil {
		t.Fatal(err)
	}

	enrich := &supervisedMockEnrich{
		mockPlugin: mockPlugin{name: "enrich-del413", tier: TierEnrich},
		enrichFn: func(ctx context.Context, _ *Engram, _ EnrichmentStages) (*EnrichmentResult, error) {
			if _, err := store.DeleteEngram(ctx, ws, id); err != nil {
				t.Errorf("DeleteEngram: %v", err)
			}
			return nil, &StageError{Stage: DigestEntities, Err: &ProviderError{Provider: "openai", StatusCode: http.StatusRequestEntityTooLarge}}
		},
	}

	rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
	rp.processBatch(context.Background())

	flags, err := store.GetDigestFlags(context.Background(), ws, id)
	if err == nil && flags != 0 {
		t.Fatalf("deleted engram acquired recreated digest flags %#x", flags)
	}
	failed, err := store.FailedStagesForEngram(context.Background(), ws, &storage.Engram{ID: id, Concept: "doomed", Content: "content that gets 413 after delete"})
	if err != nil || failed != 0 {
		t.Fatalf("deleted engram acquired recreated failure latch %#x (err=%v)", failed, err)
	}
}

func TestRetroactiveProcessor_AllFourStagesCompleteFinalizesDigestEnrich(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("finalize-vault")
	id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "pre-enriched",
		Content: "all four stages already complete",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetDigestFlag(context.Background(), ws, id, uint16(AllEnrichmentStages)); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	enrich := &enrichMockForRetro{
		mockPlugin: mockPlugin{name: "enrich-finalize", tier: TierEnrich},
		enrichFunc: func(context.Context, *Engram) (*EnrichmentResult, error) {
			calls.Add(1)
			return &EnrichmentResult{Summary: "should not be called"}, nil
		},
	}

	rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
	rp.processBatch(context.Background())

	if calls.Load() != 0 {
		t.Fatalf("LLM should not be called when all 4 stages already done, got %d calls", calls.Load())
	}
	flags, err := store.GetDigestFlags(context.Background(), ws, id)
	if err != nil || flags&DigestEnrich == 0 {
		t.Fatalf("DigestEnrich was not finalized: flags=%#x err=%v", flags, err)
	}
	work, err := store.PendingEngrams(context.Background(), DigestEnrich|DigestEnrichFailed, 10)
	if err != nil || work.Total != 0 {
		t.Fatalf("finalized engram still pending: total=%d err=%v", work.Total, err)
	}
}

func TestRetroactiveProcessor_TimeoutSupervisesManager(t *testing.T) {
	store := newFlagAwareStore(&Engram{ID: ULID{7}, Content: "slow item"})
	enrich := &enrichMockForRetro{
		mockPlugin: mockPlugin{name: "enrich-timeout", tier: TierEnrich},
		enrichErr:  context.DeadlineExceeded,
	}
	rp := NewRetroactiveProcessor(store, enrich, DigestEnrich)
	state := rp.processBatch(context.Background())
	if state != passFailed {
		t.Fatalf("state = %v, want passFailed", state)
	}
	if rp.ProviderManager().State() != provider.StateDegradedTransient {
		t.Fatalf("manager state after timeout = %v, want degraded_transient", rp.ProviderManager().State())
	}
	if len(store.flags) != 0 {
		t.Fatalf("timeout must not latch item failure flags: %v", store.flags)
	}
}

func TestRetryEnrichment_ConcurrentTrashAndCommittedEntities(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("retry-atomic-vault")
	id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "service graph",
		Content: "API calls Cache",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyEnrichmentAtomic(context.Background(), ws, id, storage.EnrichmentBundle{
		Source:        "test",
		ApplyEntities: true,
		Entities: []storage.EntityRecord{
			{Name: "API", Type: "service", Confidence: 0.9},
			{Name: "Cache", Type: "database", Confidence: 0.9},
		},
	}); err != nil {
		t.Fatal(err)
	}

	eng, err := store.GetEngram(context.Background(), ws, id)
	if err != nil {
		t.Fatal(err)
	}
	var gotCommitted []string
	enrich := &supervisedMockEnrich{
		mockPlugin: mockPlugin{name: "enrich-retry", tier: TierEnrich},
		enrichFn: func(ctx context.Context, _ *Engram, _ EnrichmentStages) (*EnrichmentResult, error) {
			gotCommitted, _ = CommittedEntitiesFromContext(ctx)
			if err := store.SoftDelete(ctx, ws, id); err != nil {
				t.Errorf("SoftDelete: %v", err)
			}
			return &EnrichmentResult{
				Summary:       "API uses Cache",
				MemoryType:    "fact",
				TypeLabel:     "arch",
				Relationships: []ExtractedRelation{{FromEntity: "API", ToEntity: "Cache", RelType: "uses", Weight: 0.8}},
			}, nil
		},
	}

	err = RetryEnrichment(context.Background(), NewEnrichmentStore(store, "retry"), enrich, EngramRef{WS: ws, ID: id}, eng)
	if err == nil {
		t.Fatal("expected superseded_deleted error when engram trashed during RetryEnrichment")
	}
	if len(gotCommitted) != 2 {
		t.Fatalf("committed entities in context = %v, want [API Cache]", gotCommitted)
	}
	var relCount int
	if err := store.ScanEngramRelationships(context.Background(), ws, id, func(storage.RelationshipRecord) error {
		relCount++
		return nil
	}); err != nil || relCount != 0 {
		t.Fatalf("trashed engram acquired orphan relationships: count=%d err=%v", relCount, err)
	}
}

func openFencedTestStore(t *testing.T, commitErr *atomic.Pointer[error]) (*storage.PebbleStore, *hnswpkg.Registry, *pebble.DB) {
	t.Helper()
	db, err := pebble.Open("fenced-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatalf("open pebble: %v", err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{
		CacheSize: 100,
		RepLogCommit: func(_ *pebble.Batch, commit func() error) error {
			if ep := commitErr.Load(); ep != nil && *ep != nil {
				return *ep
			}
			return commit()
		},
	})
	reg := hnswpkg.NewRegistry(db)
	t.Cleanup(func() {
		reg.Close()
		store.Close()
	})
	return store, reg, db
}

func TestRetroactiveProcessor_LightModeNothingToEnrichUsesFencedWriter(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"demoted follower", mbp.ErrNotLeader},
		{"replication append failure", errors.New("replog append failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var commitErr atomic.Pointer[error]
			store, reg, _ := openFencedTestStore(t, &commitErr)
			ws := store.ResolveVaultPrefix("light-fenced-vault")
			id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
				State:   storage.StateActive,
				Concept: "already summarized",
				Content: "body",
				Summary: "caller summary",
			})
			if err != nil {
				t.Fatal(err)
			}

			enrich := &supervisedMockEnrich{
				mockPlugin: mockPlugin{name: "enrich-light", tier: TierEnrich},
				enrichFn: func(context.Context, *Engram, EnrichmentStages) (*EnrichmentResult, error) {
					e := tc.err
					commitErr.Store(&e)
					return nil, ErrNothingToEnrich
				},
			}

			rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
			rp.processBatch(context.Background())

			flags, err := store.GetDigestFlags(context.Background(), ws, id)
			if err == nil && flags&DigestEnrich != 0 {
				t.Fatalf("light-mode ErrNothingToEnrich bypassed fenced writer and set DigestEnrich (flags=%#x)", flags)
			}
		})
	}
}

func TestRetroactiveProcessor_EmbedFencedUnderDemotionAndAppendFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"demoted follower", mbp.ErrNotLeader},
		{"replication append failure", errors.New("replog append failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var commitErr atomic.Pointer[error]
			store, reg, _ := openFencedTestStore(t, &commitErr)
			ws := store.ResolveVaultPrefix("embed-fenced-vault")

			neighborVec := []float32{1, 0, 0, 0}
			neighborID, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
				State:     storage.StateActive,
				Concept:   "neighbor",
				Content:   "existing embedded record",
				Embedding: neighborVec,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetDigestFlag(context.Background(), ws, neighborID, DigestEmbed); err != nil {
				t.Fatal(err)
			}
			if err := reg.Insert(context.Background(), ws, neighborID, neighborVec); err != nil {
				t.Fatal(err)
			}

			targetID, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
				State:   storage.StateActive,
				Concept: "target",
				Content: "pending embedding record",
			})
			if err != nil {
				t.Fatal(err)
			}

			var failOnEmbed atomic.Bool
			failOnEmbed.Store(true)
			embed := &funcMockEmbed{
				mockPlugin: mockPlugin{name: "embed-fenced", tier: TierEmbed},
				dim:        4,
				embedFn: func(context.Context, []string) ([]float32, error) {
					if failOnEmbed.Load() {
						e := tc.err
						commitErr.Store(&e)
					}
					return []float32{0.99, 0.01, 0, 0}, nil
				},
			}

			var onEmbedCalls, onEmbeddedCalls atomic.Int32
			rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), embed, DigestEmbed)
			rp.SetOnEmbed(func([8]byte, *Engram, []float32) { onEmbedCalls.Add(1) })
			rp.SetOnEmbedded(func([8]byte, *Engram, []float32) { onEmbeddedCalls.Add(1) })
			rp.processBatch(context.Background())

			if vec, err := store.GetEmbedding(context.Background(), ws, targetID); err == nil && len(vec) > 0 {
				t.Fatalf("failed fenced embed leaked vector into Pebble: %v", vec)
			}
			if flags, err := store.GetDigestFlags(context.Background(), ws, targetID); err == nil && flags&DigestEmbed != 0 {
				t.Fatalf("failed fenced embed leaked DigestEmbed flag: %#x", flags)
			}
			hits, err := reg.Search(context.Background(), ws, []float32{0.99, 0.01, 0, 0}, 5)
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range hits {
				if h.ID == targetID {
					t.Fatalf("failed fenced embed leaked HNSW node for %s", targetID)
				}
			}
			assocs, err := store.GetAssociations(context.Background(), ws, []storage.ULID{targetID}, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(assocs[targetID]) != 0 {
				t.Fatalf("failed fenced embed leaked associations: %+v", assocs[targetID])
			}
			if onEmbedCalls.Load() != 0 || onEmbeddedCalls.Load() != 0 {
				t.Fatalf("callbacks fired despite failed fenced commit: onEmbed=%d onEmbedded=%d", onEmbedCalls.Load(), onEmbeddedCalls.Load())
			}

			failOnEmbed.Store(false)
			commitErr.Store(nil)
			rp.processBatch(context.Background())

			vec, err := store.GetEmbedding(context.Background(), ws, targetID)
			if err != nil || len(vec) != 4 {
				t.Fatalf("successful fenced embed missing vector: len=%d err=%v", len(vec), err)
			}
			flags, err := store.GetDigestFlags(context.Background(), ws, targetID)
			if err != nil || flags&DigestEmbed == 0 {
				t.Fatalf("successful fenced embed missing DigestEmbed flag: flags=%#x err=%v", flags, err)
			}
			hits, err = reg.Search(context.Background(), ws, []float32{0.99, 0.01, 0, 0}, 5)
			if err != nil {
				t.Fatal(err)
			}
			foundInHNSW := false
			for _, h := range hits {
				if h.ID == targetID {
					foundInHNSW = true
				}
			}
			if !foundInHNSW {
				t.Fatalf("successful fenced embed missing HNSW node for %s", targetID)
			}
			assocs, err = store.GetAssociations(context.Background(), ws, []storage.ULID{targetID}, 10)
			if err != nil || len(assocs[targetID]) == 0 || assocs[targetID][0].TargetID != neighborID {
				t.Fatalf("successful fenced embed missing auto-link to neighbor %s: assocs=%+v err=%v", neighborID, assocs[targetID], err)
			}
			if onEmbedCalls.Load() != 1 || onEmbeddedCalls.Load() != 1 {
				t.Fatalf("callbacks after successful fenced commit: onEmbed=%d onEmbedded=%d, want 1/1", onEmbedCalls.Load(), onEmbeddedCalls.Load())
			}
		})
	}
}

type funcMockEmbed struct {
	mockPlugin
	dim     int
	embedFn func(context.Context, []string) ([]float32, error)
}

func (m *funcMockEmbed) Embed(ctx context.Context, texts []string) ([]float32, error) {
	return m.embedFn(ctx, texts)
}
func (m *funcMockEmbed) Dimension() int    { return m.dim }
func (m *funcMockEmbed) MaxBatchSize() int { return 16 }

func TestRetroactiveProcessor_ZeroCallCompletionNeverConfirmsPending400(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("zero-call-400-vault")

	id1, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "first",
		Content: "hits systemic classification 400",
	})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "second",
		Content: "already has all four stages completed",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetDigestFlag(context.Background(), ws, id2, uint16(AllEnrichmentStages)); err != nil {
		t.Fatal(err)
	}

	mgr := provider.NewManager(provider.ManagerConfig{
		Name:         "enrich-sys-classify",
		Backend:      provider.BackendID{Endpoint: "https://api.example.com", Model: "m", Purpose: "enrich"},
		InitialState: provider.StateHealthy,
		CanaryWithShape: func(_ context.Context, shape string) error {
			if shape == "classification" {
				return &ProviderError{Provider: "openai", StatusCode: http.StatusBadRequest}
			}
			return nil
		},
	})
	defer mgr.Stop()

	enrich := &supervisedMockEnrich{
		mockPlugin: mockPlugin{name: "enrich-sys-classify", tier: TierEnrich},
		mgr:        mgr,
		enrichFn: func(_ context.Context, eng *Engram, _ EnrichmentStages) (*EnrichmentResult, error) {
			if eng.ID == id1 {
				return &EnrichmentResult{
					Summary:       "ok summary",
					Entities:      []ExtractedEntity{},
					Relationships: []ExtractedRelation{},
				}, &StageError{Stage: DigestClassified, Err: &ProviderError{Provider: "openai", StatusCode: http.StatusBadRequest}}
			}
			return nil, ErrNothingToEnrich
		},
	}

	rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
	state := rp.processBatch(context.Background())
	if state != passPaused || mgr.State() != provider.StatePausedOperatorAction {
		t.Fatalf("zero-call completion masked systemic classification 400: pass=%v mgr=%v", state, mgr.State())
	}
	eng1, err := store.GetEngram(context.Background(), ws, id1)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := store.FailedStagesForEngram(context.Background(), ws, eng1)
	if err != nil {
		t.Fatal(err)
	}
	if failed&DigestClassified != 0 {
		t.Fatalf("systemic classification 400 was permanently latched despite zero-call sibling: failed=%#x", failed)
	}
}

func TestRetryEnrichment_ExpiredActiveRowSkipsBeforeProviderCall(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("retry-expired-vault")

	id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:      storage.StateActive,
		Concept:    "expired active",
		Content:    "secret expired text",
		ValidUntil: time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := store.GetEngram(context.Background(), ws, id)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	enrich := &supervisedMockEnrich{
		mockPlugin: mockPlugin{name: "enrich-expired-retry", tier: TierEnrich},
		enrichFn: func(context.Context, *Engram, EnrichmentStages) (*EnrichmentResult, error) {
			calls.Add(1)
			return &EnrichmentResult{Summary: "should never run"}, nil
		},
	}

	err = RetryEnrichment(context.Background(), NewStoreAdapter(store, reg), enrich, EngramRef{WS: ws, ID: id}, eng)
	if !errors.Is(err, ErrEnrichmentSupersededDeleted) {
		t.Fatalf("RetryEnrichment on expired active row err = %v, want ErrEnrichmentSupersededDeleted", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("RetryEnrichment sent %d provider calls for expired active row, want 0", calls.Load())
	}
}

func TestRetroactiveProcessor_UnexpectedEOFLeavesStagePendingAndDegradesManager(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stageErr error
	}{
		{"raw unexpected EOF", errors.Join(io.ErrUnexpectedEOF)},
		{"wrapped ProviderError unexpected EOF", &ProviderError{Provider: "openai", Err: io.ErrUnexpectedEOF, Retryable: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, reg, _ := openTestStoreWithHNSW(t)
			defer reg.Close()
			ws := store.ResolveVaultPrefix("eof-transient-vault")

			id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
				State:   storage.StateActive,
				Concept: "eof test",
				Content: "interrupted body test",
			})
			if err != nil {
				t.Fatal(err)
			}

			enrich := &supervisedMockEnrich{
				mockPlugin: mockPlugin{name: "enrich-eof", tier: TierEnrich},
				enrichFn: func(context.Context, *Engram, EnrichmentStages) (*EnrichmentResult, error) {
					return nil, &StageError{Stage: DigestSummarized, Err: tc.stageErr}
				},
			}

			rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
			state := rp.processBatch(context.Background())
			if state != passFailed {
				t.Fatalf("pass state on unexpected EOF = %v, want passFailed", state)
			}
			if rp.ProviderManager().State() != provider.StateDegradedTransient {
				t.Fatalf("manager state after unexpected EOF = %v, want degraded_transient", rp.ProviderManager().State())
			}
			eng, err := store.GetEngram(context.Background(), ws, id)
			if err != nil {
				t.Fatal(err)
			}
			failed, err := store.FailedStagesForEngram(context.Background(), ws, eng)
			if err != nil || failed != 0 {
				t.Fatalf("unexpected EOF latched permanent stage failure: failed=%#x err=%v", failed, err)
			}
		})
	}
}

func TestRetroactiveProcessor_ManualCompletionAndConceptEditNotOverwritten(t *testing.T) {
	t.Run("manual fact+label and empty summary survive late worker", func(t *testing.T) {
		store, reg, _ := openTestStoreWithHNSW(t)
		defer reg.Close()
		ws := store.ResolveVaultPrefix("worker-manual-race-vault")

		id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "service architecture",
			Content: "API routes to DB",
		})
		if err != nil {
			t.Fatal(err)
		}

		enrich := &supervisedMockEnrich{
			mockPlugin: mockPlugin{name: "enrich-race", tier: TierEnrich},
			enrichFn: func(ctx context.Context, _ *Engram, _ EnrichmentStages) (*EnrichmentResult, error) {
				if err := store.ApplyEnrichmentAtomic(ctx, ws, id, storage.EnrichmentBundle{
					ApplyClassify:    true,
					MemoryType:       "fact",
					TypeLabel:        "manual_label",
					ExtraDigestFlags: uint16(DigestSummarized),
					Explicit:         true,
					RequireLive:      true,
					Source:           "manual",
				}); err != nil {
					t.Errorf("manual ApplyEnrichmentAtomic: %v", err)
				}
				return &EnrichmentResult{
					Summary:    "late worker summary",
					KeyPoints:  []string{"late kp"},
					MemoryType: "decision",
					TypeLabel:  "worker_label",
					Entities: []ExtractedEntity{
						{Name: "API", Type: "service", Confidence: 0.9},
						{Name: "DB", Type: "database", Confidence: 0.9},
					},
					Relationships: []ExtractedRelation{
						{FromEntity: "API", ToEntity: "DB", RelType: "uses", Weight: 0.8},
					},
				}, nil
			},
		}

		rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
		rp.processBatch(context.Background())

		got, err := store.GetEngramUncached(context.Background(), ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.MemoryType != storage.TypeFact || got.TypeLabel != "manual_label" {
			t.Fatalf("late worker overwrote manual classification: type=%v label=%q", got.MemoryType, got.TypeLabel)
		}
		if got.Summary != "" || len(got.KeyPoints) != 0 {
			t.Fatalf("late worker filled manual empty summary: summary=%q kp=%v", got.Summary, got.KeyPoints)
		}
		if rec, err := store.GetEntityRecord(context.Background(), ws, "API"); err != nil || rec == nil {
			t.Fatalf("unclaimed entities stage should still land: rec=%+v err=%v", rec, err)
		}
	})

	t.Run("concept-only edit during worker inference discards stale write", func(t *testing.T) {
		store, reg, _ := openTestStoreWithHNSW(t)
		defer reg.Close()
		ws := store.ResolveVaultPrefix("worker-concept-race-vault")

		id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "original concept",
			Content: "unchanged content",
		})
		if err != nil {
			t.Fatal(err)
		}

		enrich := &supervisedMockEnrich{
			mockPlugin: mockPlugin{name: "enrich-concept-race", tier: TierEnrich},
			enrichFn: func(ctx context.Context, _ *Engram, _ EnrichmentStages) (*EnrichmentResult, error) {
				cur, err := store.GetEngramUncached(ctx, ws, id)
				if err != nil {
					t.Errorf("GetEngramUncached: %v", err)
					return nil, err
				}
				cur.Concept = "edited concept"
				cur.UpdatedAt = cur.UpdatedAt.Add(time.Second)
				if _, err := store.WriteEngram(ctx, ws, cur); err != nil {
					t.Errorf("WriteEngram: %v", err)
				}
				return &EnrichmentResult{
					Summary:    "stale summary",
					MemoryType: "decision",
					TypeLabel:  "stale_label",
					Entities:   []ExtractedEntity{{Name: "StaleEntity", Type: "service", Confidence: 0.9}},
				}, nil
			},
		}

		rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
		rp.processBatch(context.Background())

		got, err := store.GetEngramUncached(context.Background(), ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Concept != "edited concept" || got.Summary != "" || got.MemoryType != storage.TypeFact || got.TypeLabel != "" {
			t.Fatalf("stale worker polluted concept-edited engram: %+v", got)
		}
		if flags, err := store.GetDigestFlags(context.Background(), ws, id); err == nil && flags != 0 {
			t.Fatalf("stale worker set flags after concept edit: %#x", flags)
		}
		if rec, err := store.GetEntityRecord(context.Background(), ws, "StaleEntity"); err != nil || rec != nil {
			t.Fatalf("stale worker leaked entity after concept edit: rec=%+v err=%v", rec, err)
		}
	})
}

func TestRetryEnrichment_ManualCompletionAndConceptEditNotOverwritten(t *testing.T) {
	t.Run("manual fact+label and empty summary survive late RetryEnrichment", func(t *testing.T) {
		store, reg, _ := openTestStoreWithHNSW(t)
		defer reg.Close()
		ws := store.ResolveVaultPrefix("retry-manual-race-vault")

		id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "retry race",
			Content: "API calls DB",
		})
		if err != nil {
			t.Fatal(err)
		}
		eng, err := store.GetEngram(context.Background(), ws, id)
		if err != nil {
			t.Fatal(err)
		}

		enrich := &supervisedMockEnrich{
			mockPlugin: mockPlugin{name: "enrich-retry-race", tier: TierEnrich},
			enrichFn: func(ctx context.Context, _ *Engram, _ EnrichmentStages) (*EnrichmentResult, error) {
				if err := store.ApplyEnrichmentAtomic(ctx, ws, id, storage.EnrichmentBundle{
					ApplyClassify:    true,
					MemoryType:       "fact",
					TypeLabel:        "manual_label",
					ExtraDigestFlags: uint16(DigestSummarized),
					Explicit:         true,
					RequireLive:      true,
					Source:           "manual",
				}); err != nil {
					t.Errorf("manual ApplyEnrichmentAtomic: %v", err)
				}
				return &EnrichmentResult{
					Summary:    "late retry summary",
					MemoryType: "decision",
					TypeLabel:  "retry_label",
					Entities:   []ExtractedEntity{{Name: "API", Type: "service", Confidence: 0.9}},
				}, nil
			},
		}

		if err := RetryEnrichment(context.Background(), NewStoreAdapter(store, reg), enrich, EngramRef{WS: ws, ID: id}, eng); err != nil {
			t.Fatalf("RetryEnrichment: %v", err)
		}
		got, err := store.GetEngramUncached(context.Background(), ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.MemoryType != storage.TypeFact || got.TypeLabel != "manual_label" || got.Summary != "" {
			t.Fatalf("late RetryEnrichment overwrote manual completion: type=%v label=%q summary=%q", got.MemoryType, got.TypeLabel, got.Summary)
		}
	})

	t.Run("concept-only edit during RetryEnrichment rejects stale write", func(t *testing.T) {
		store, reg, _ := openTestStoreWithHNSW(t)
		defer reg.Close()
		ws := store.ResolveVaultPrefix("retry-concept-race-vault")

		id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "v1 concept",
			Content: "unchanged content",
		})
		if err != nil {
			t.Fatal(err)
		}
		eng, err := store.GetEngram(context.Background(), ws, id)
		if err != nil {
			t.Fatal(err)
		}

		enrich := &supervisedMockEnrich{
			mockPlugin: mockPlugin{name: "enrich-retry-concept", tier: TierEnrich},
			enrichFn: func(ctx context.Context, _ *Engram, _ EnrichmentStages) (*EnrichmentResult, error) {
				cur, err := store.GetEngramUncached(ctx, ws, id)
				if err != nil {
					t.Errorf("GetEngramUncached: %v", err)
					return nil, err
				}
				cur.Concept = "v2 concept"
				cur.UpdatedAt = cur.UpdatedAt.Add(time.Second)
				if _, err := store.WriteEngram(ctx, ws, cur); err != nil {
					t.Errorf("WriteEngram: %v", err)
				}
				return &EnrichmentResult{Summary: "stale summary", MemoryType: "decision"}, nil
			},
		}

		err = RetryEnrichment(context.Background(), NewStoreAdapter(store, reg), enrich, EngramRef{WS: ws, ID: id}, eng)
		if !errors.Is(err, ErrEnrichmentSupersededDeleted) {
			t.Fatalf("RetryEnrichment after concept edit err = %v, want ErrEnrichmentSupersededDeleted", err)
		}
		got, err := store.GetEngramUncached(context.Background(), ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary != "" || got.MemoryType != storage.TypeFact {
			t.Fatalf("stale RetryEnrichment overwrote concept-edited engram: %+v", got)
		}
	})
}

type failingCommittedEntitiesStore struct {
	EnrichmentStore
	scanErr error
}

func (s *failingCommittedEntitiesStore) CommittedEntities(context.Context, EngramRef) ([]string, error) {
	return nil, s.scanErr
}

func TestEnrichContextWithCommittedEntities_PropagatesScanError(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ws := store.ResolveVaultPrefix("scan-err-vault")

	id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "graph",
		Content: "A uses B",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetDigestFlag(context.Background(), ws, id, uint16(DigestEntities)); err != nil {
		t.Fatal(err)
	}

	wantErr := errors.New("pebble scan failed")
	wrapped := &failingCommittedEntitiesStore{
		EnrichmentStore: NewStoreAdapter(store, reg),
		scanErr:         wantErr,
	}
	_, relReady, err := EnrichContextWithCommittedEntities(context.Background(), wrapped, EngramRef{WS: ws, ID: id}, DigestRelationships)
	if !errors.Is(err, wantErr) || relReady {
		t.Fatalf("EnrichContextWithCommittedEntities = (relReady=%v, err=%v), want (false, %v)", relReady, err, wantErr)
	}
}

func TestApplyEmbeddingAtomic_PersistsDurableHNSWVectorAndRecoversOnReload(t *testing.T) {
	store, reg1, db := openTestStoreWithHNSW(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("durable-hnsw-vault")

	vec1 := []float32{1, 0, 0, 0}
	id1, err := store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "first",
		Content: "committed without calling in-memory hnsw insert",
	})
	if err != nil {
		t.Fatal(err)
	}
	eng1, err := store.GetEngramUncached(ctx, ws, id1)
	if err != nil {
		t.Fatal(err)
	}

	applied, err := store.ApplyEmbeddingAtomic(ctx, ws, id1, vec1, DigestEmbed, storage.EnrichmentInputHash(eng1), nil)
	if err != nil || !applied {
		t.Fatalf("ApplyEmbeddingAtomic = (applied=%v, err=%v), want (true, nil)", applied, err)
	}
	reg1.Close()

	reg2 := hnswpkg.NewRegistry(db)
	defer reg2.Close()
	if got := reg2.VaultVectors(ws); got != 1 {
		t.Fatalf("reloaded HNSW VaultVectors = %d, want 1", got)
	}
	reg2.WaitRepairs()
	hits, err := reg2.Search(ctx, ws, vec1, 5)
	if err != nil {
		t.Fatalf("reloaded HNSW Search: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != id1 {
		t.Fatalf("reloaded HNSW Search hits = %+v, want [%s]", hits, id1)
	}

	vec2 := []float32{0, 1, 0, 0}
	id2, err := store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "second",
		Content: "unlinked vector repaired on reload",
	})
	if err != nil {
		t.Fatal(err)
	}
	eng2, err := store.GetEngramUncached(ctx, ws, id2)
	if err != nil {
		t.Fatal(err)
	}
	applied, err = store.ApplyEmbeddingAtomic(ctx, ws, id2, vec2, DigestEmbed, storage.EnrichmentInputHash(eng2), nil)
	if err != nil || !applied {
		t.Fatalf("second ApplyEmbeddingAtomic = (applied=%v, err=%v), want (true, nil)", applied, err)
	}

	reg3 := hnswpkg.NewRegistry(db)
	defer reg3.Close()
	if got := reg3.VaultVectors(ws); got != 2 {
		t.Fatalf("reloaded multi-vector HNSW VaultVectors = %d, want 2", got)
	}
	reg3.WaitRepairs()
	hits2, err := reg3.Search(ctx, ws, vec2, 5)
	if err != nil {
		t.Fatalf("reloaded multi-vector HNSW Search: %v", err)
	}
	found2 := false
	for _, h := range hits2 {
		if h.ID == id2 {
			found2 = true
		}
	}
	if !found2 {
		t.Fatalf("reloaded multi-vector HNSW Search missed %s: hits=%+v", id2, hits2)
	}
}

func TestRetryEnrichment_SystemicHTTP400TransitionsManagerToPaused(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("retry-sys-400-vault")

	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "retry systemic 400",
		Content: "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := store.GetEngramUncached(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}

	var canaryShapes []string
	mgr := provider.NewManager(provider.ManagerConfig{
		Name:         "enrich-retry-400",
		Backend:      provider.BackendID{Endpoint: "https://api.example.com", Model: "m", Purpose: "enrich"},
		InitialState: provider.StateHealthy,
		CanaryWithShape: func(_ context.Context, shape string) error {
			canaryShapes = append(canaryShapes, shape)
			return &ProviderError{Provider: "openai", StatusCode: http.StatusBadRequest}
		},
	})
	defer mgr.Stop()

	enrich := &supervisedMockEnrich{
		mockPlugin: mockPlugin{name: "enrich-retry-400", tier: TierEnrich},
		mgr:        mgr,
		enrichFn: func(context.Context, *Engram, EnrichmentStages) (*EnrichmentResult, error) {
			return nil, &StageError{
				Stage:     DigestSummarized,
				MaxTokens: 2048,
				Err:       &ProviderError{Provider: "openai", StatusCode: http.StatusBadRequest},
			}
		},
	}

	err = RetryEnrichment(ctx, NewStoreAdapter(store, reg), enrich, EngramRef{WS: ws, ID: id}, eng)
	if !provider.IsStateError(err) {
		t.Fatalf("RetryEnrichment on systemic 400 err = %v, want *provider.StateError", err)
	}
	if mgr.State() != provider.StatePausedOperatorAction {
		t.Fatalf("manager state after systemic 400 retry = %v, want paused_operator_action", mgr.State())
	}
	if len(canaryShapes) != 1 || canaryShapes[0] != "summary:max_tokens=2048" {
		t.Fatalf("canary shapes = %v, want [summary:max_tokens=2048]", canaryShapes)
	}
}

func TestRetroactiveProcessor_ClonesRetainPartialResultsAndDeferredFailures(t *testing.T) {
	store, reg, _ := openTestStoreWithHNSW(t)
	defer reg.Close()
	ctx := t.Context()
	source := store.VaultPrefix("original")
	clone := store.VaultPrefix("copy")
	id, err := store.WriteEngram(ctx, source, &storage.Engram{State: storage.StateActive, Concept: "shared", Content: "same input"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CloneVaultData(ctx, source, clone, nil); err != nil {
		t.Fatal(err)
	}
	enrich := &supervisedMockEnrich{
		mockPlugin: mockPlugin{name: "partial", tier: TierEnrich},
		enrichFn: func(_ context.Context, eng *Engram, stages EnrichmentStages) (*EnrichmentResult, error) {
			if eng.ID != id {
				return &EnrichmentResult{MemoryType: "fact"}, nil
			}
			return &EnrichmentResult{Summary: "saved", Entities: []ExtractedEntity{}, Relationships: []ExtractedRelation{}},
				&StageError{Stage: DigestClassified, Err: &ProviderError{StatusCode: http.StatusBadRequest}}
		},
	}
	rp := NewRetroactiveProcessor(NewStoreAdapter(store, reg), enrich, DigestEnrich)
	defer rp.Stop()
	if state := rp.processBatch(ctx); state != passComplete {
		t.Fatalf("pass state = %v", state)
	}
	for _, ws := range [][8]byte{source, clone} {
		eng, err := store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		failed, err := store.FailedStagesForEngram(ctx, ws, eng)
		if err != nil || failed != DigestClassified || eng.Summary != "saved" {
			t.Errorf("vault %x summary=%q failed=%#x err=%v", ws, eng.Summary, failed, err)
		}
	}
}
