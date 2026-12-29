package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestApplyEnrichment_RepeatedSummaryReplacementsAdvanceStageRevAndRejectStale(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	w, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Concept: "summary-cas-test",
		Content: "Initial memory body for monotonic stage revision testing.",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	id, err := storage.ParseULID(w.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}

	cands, _, _, err := eng.GetEnrichmentCandidates(ctx, "default", nil, storage.ULID{}, 10)
	if err != nil || len(cands) != 1 {
		t.Fatalf("GetEnrichmentCandidates = (%d, %v), want 1", len(cands), err)
	}
	inputRev := cands[0].InputRev
	if cands[0].StageRevs["summary"] != 0 {
		t.Fatalf("initial stage_revs.summary = %d, want 0", cands[0].StageRevs["summary"])
	}

	rev0 := uint64(0)
	if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:               w.ID,
		Summary:          "summary v1",
		StagesCompleted:  []string{"summary"},
		ExpectedInputRev: &inputRev,
		ExpectedStageRev: &rev0,
	}); err != nil {
		t.Fatalf("first summary apply failed: %v", err)
	}

	wsPrefix := eng.store.ResolveVaultPrefix("default")
	_, revs1, err := eng.store.GetDigestState(ctx, wsPrefix, id)
	if err != nil {
		t.Fatalf("GetDigestState 1: %v", err)
	}
	if revs1.Summary != 1 {
		t.Fatalf("after first apply stage_revs.summary = %d, want 1", revs1.Summary)
	}

	rev1 := uint64(1)
	if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:               w.ID,
		Summary:          "summary v2",
		StagesCompleted:  []string{"summary"},
		ExpectedInputRev: &inputRev,
		ExpectedStageRev: &rev1,
	}); err != nil {
		t.Fatalf("second summary replacement failed: %v", err)
	}

	_, revs2, err := eng.store.GetDigestState(ctx, wsPrefix, id)
	if err != nil {
		t.Fatalf("GetDigestState 2: %v", err)
	}
	if revs2.Summary != 2 {
		t.Fatalf("after second apply stage_revs.summary = %d, want 2", revs2.Summary)
	}

	_, err = eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:               w.ID,
		Summary:          "stale concurrent summary v2b",
		StagesCompleted:  []string{"summary"},
		ExpectedInputRev: &inputRev,
		ExpectedStageRev: &rev1,
	})
	if !errors.Is(err, ErrEnrichmentConflict) {
		t.Fatalf("stale summary replacement err = %v, want ErrEnrichmentConflict", err)
	}

	got, err := eng.store.GetEngram(ctx, wsPrefix, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	if got.Summary != "summary v2" {
		t.Fatalf("summary overwritten by stale write: got %q, want %q", got.Summary, "summary v2")
	}
}

func TestApplyEnrichment_EntityRelationshipAndEmptyStagesAdvanceUpdatedAt(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	w1, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Concept: "cas-target-a",
		Content: "Target A memory for legacy expected_updated_at CAS.",
	})
	if err != nil {
		t.Fatalf("Write 1: %v", err)
	}

	wsPrefix := eng.store.ResolveVaultPrefix("default")
	id1, _ := storage.ParseULID(w1.ID)

	before, err := eng.store.GetEngram(ctx, wsPrefix, id1)
	if err != nil {
		t.Fatalf("GetEngram initial: %v", err)
	}
	t0 := before.UpdatedAt

	if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:                w1.ID,
		Entities:          []EnrichmentApplyEntity{{Name: "AlphaService", Type: "service", Confidence: 0.9}},
		StagesCompleted:   []string{"entities"},
		ExpectedUpdatedAt: t0,
	}); err != nil {
		t.Fatalf("entity-only ApplyEnrichment: %v", err)
	}
	afterEntities, err := eng.store.GetEngram(ctx, wsPrefix, id1)
	if err != nil {
		t.Fatalf("GetEngram after entities: %v", err)
	}
	if !afterEntities.UpdatedAt.After(t0) {
		t.Fatalf("entity-only apply did not advance UpdatedAt: before=%v after=%v", t0, afterEntities.UpdatedAt)
	}
	if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:                w1.ID,
		Entities:          []EnrichmentApplyEntity{{Name: "StaleEntity", Type: "service", Confidence: 0.9}},
		StagesCompleted:   []string{"entities"},
		ExpectedUpdatedAt: t0,
	}); !errors.Is(err, ErrEnrichmentConflict) {
		t.Fatalf("stale entity-only apply err = %v, want ErrEnrichmentConflict", err)
	}

	t1 := afterEntities.UpdatedAt
	if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID: w1.ID,
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "AlphaService", ToEntity: "BetaService", RelType: "supports", Weight: 0.8},
		},
		StagesCompleted:   []string{"relationships"},
		ExpectedUpdatedAt: t1,
	}); err != nil {
		t.Fatalf("relationship-only ApplyEnrichment: %v", err)
	}
	afterRels, err := eng.store.GetEngram(ctx, wsPrefix, id1)
	if err != nil {
		t.Fatalf("GetEngram after rels: %v", err)
	}
	if !afterRels.UpdatedAt.After(t1) {
		t.Fatalf("relationship-only apply did not advance UpdatedAt: before=%v after=%v", t1, afterRels.UpdatedAt)
	}
	if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID: w1.ID,
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "AlphaService", ToEntity: "GammaService", RelType: "supports", Weight: 0.5},
		},
		StagesCompleted:   []string{"relationships"},
		ExpectedUpdatedAt: t1,
	}); !errors.Is(err, ErrEnrichmentConflict) {
		t.Fatalf("stale relationship-only apply err = %v, want ErrEnrichmentConflict", err)
	}

	t2 := afterRels.UpdatedAt
	if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:                w1.ID,
		StagesCompleted:   []string{"entities"},
		ExpectedUpdatedAt: t2,
	}); err != nil {
		t.Fatalf("empty-stage ApplyEnrichment: %v", err)
	}
	afterEmpty, err := eng.store.GetEngram(ctx, wsPrefix, id1)
	if err != nil {
		t.Fatalf("GetEngram after empty stage: %v", err)
	}
	if !afterEmpty.UpdatedAt.After(t2) {
		t.Fatalf("empty-stage apply did not advance UpdatedAt: before=%v after=%v", t2, afterEmpty.UpdatedAt)
	}
	if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:                w1.ID,
		StagesCompleted:   []string{"entities"},
		ExpectedUpdatedAt: t2,
	}); !errors.Is(err, ErrEnrichmentConflict) {
		t.Fatalf("stale empty-stage apply err = %v, want ErrEnrichmentConflict", err)
	}
}

func TestApplyEnrichment_CancelledContextCommitsNothingAtomically(t *testing.T) {
	eng, store, cleanup := testEnvWithBackend(t, v2test.Publisher{Store: v2test.New(t)})
	defer cleanup()

	ctx := context.Background()
	w1, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Concept: "atomic-rollback-a",
		Content: "Memory body for cancelled apply atomicity verification.",
	})
	if err != nil {
		t.Fatalf("Write 1: %v", err)
	}

	wsPrefix := eng.store.ResolveVaultPrefix("default")
	id1, _ := storage.ParseULID(w1.ID)
	before, err := eng.store.GetEngram(ctx, wsPrefix, id1)
	if err != nil {
		t.Fatalf("GetEngram before: %v", err)
	}

	applyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stagedBeforeCommit atomic.Bool
	applyCtx = v2test.BeforeBatch(applyCtx, func() { stagedBeforeCommit.Store(true); cancel() })

	_, err = eng.ApplyEnrichment(applyCtx, "default", &EnrichmentApplyRequest{
		ID:                w1.ID,
		ExpectedUpdatedAt: before.UpdatedAt,
		Summary:           "must not commit",
		Entities: []EnrichmentApplyEntity{
			{Name: "GhostEntity", Type: "service", Confidence: 0.9},
		},
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "GhostEntity", ToEntity: "OtherEntity", RelType: "supports", Weight: 0.9},
		},
		StagesCompleted: []string{"summary", "entities", "relationships"},
	})
	if !stagedBeforeCommit.Load() {
		t.Fatal("enrichment batch never submitted — rollback path was not exercised after staging")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ApplyEnrichment with post-stage cancelled ctx err = %v, want context.Canceled", err)
	}

	after, err := eng.store.GetEngram(ctx, wsPrefix, id1)
	if err != nil {
		t.Fatalf("GetEngram after: %v", err)
	}
	if after.Summary != before.Summary {
		t.Fatalf("summary partially committed on mid-batch rollback: %q", after.Summary)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("UpdatedAt mutated on mid-batch rollback: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
	flags, revs, err := eng.store.GetDigestState(ctx, wsPrefix, id1)
	if err != nil || flags != 0 || revs != (storage.DigestStageRevs{}) {
		t.Fatalf("unexpected digest state after rollback: flags=%d revs=%+v err=%v", flags, revs, err)
	}
	view, err := store.Pin(ctx, wsPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	for stage := uint8(1); stage != 0; stage <<= 1 {
		if _, ok, err := view.Memories().GetDigestState(id1, stage, [32]byte{}); ok || err != nil {
			t.Fatalf("unexpected digest row for stage %d: found=%t err=%v", stage, ok, err)
		}
	}
	tl, err := eng.GetEntityTimeline(ctx, "default", "GhostEntity", 10)
	if err != nil {
		t.Fatalf("GetEntityTimeline: %v", err)
	}
	if tl.Exists || len(tl.Entries) != 0 {
		t.Fatalf("entity partially committed on mid-batch rollback: %+v", tl)
	}
}

type blockingReplayPlugin struct {
	entered chan struct{}
	release chan struct{}
	result  *plugin.EnrichmentResult
}

func (p *blockingReplayPlugin) Name() string                                        { return "blocking-replay-test" }
func (p *blockingReplayPlugin) Tier() plugin.PluginTier                             { return plugin.TierEnrich }
func (p *blockingReplayPlugin) Init(_ context.Context, _ plugin.PluginConfig) error { return nil }
func (p *blockingReplayPlugin) Close() error                                        { return nil }

func (p *blockingReplayPlugin) Enrich(ctx context.Context, _ *plugin.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	close(p.entered)
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.result, nil
}

func TestReplayEnrichment_RejectsSupersededManualEditAndAdvancesRevisions(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	w, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Concept: "replay-cas-race",
		Content: "Content whose summary is edited manually while replay inference is in flight.",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	ws := eng.store.ResolveVaultPrefix("default")
	id, _ := storage.ParseULID(w.ID)

	bp := &blockingReplayPlugin{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		result: &plugin.EnrichmentResult{
			Summary:  "stale replay summary",
			Entities: []plugin.ExtractedEntity{{Name: "ReplayEntity", Type: "service", Confidence: 0.9}},
		},
	}
	eng.SetEnrichPlugin(bp)

	replayErrCh := make(chan error, 1)
	go func() {
		_, rErr := eng.ReplayEnrichment(ctx, "default", []string{"summary", "entities"}, 10, false)
		replayErrCh <- rErr
	}()

	select {
	case <-bp.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("replay plugin never entered Enrich")
	}

	cands, _, _, err := eng.GetEnrichmentCandidates(ctx, "default", nil, storage.ULID{}, 10)
	if err != nil || len(cands) != 1 {
		t.Fatalf("GetEnrichmentCandidates = (%d, %v), want 1", len(cands), err)
	}
	inputRev := cands[0].InputRev
	rev0 := uint64(0)
	manualRes, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:               w.ID,
		Summary:          "manual summary rev 1",
		StagesCompleted:  []string{"summary"},
		ExpectedInputRev: &inputRev,
		ExpectedStageRev: &rev0,
	})
	if err != nil {
		t.Fatalf("manual ApplyEnrichment during replay: %v", err)
	}
	manualUpdatedAt := manualRes.UpdatedAt

	close(bp.release)
	if err := <-replayErrCh; err != nil {
		t.Fatalf("ReplayEnrichment: %v", err)
	}

	got, err := eng.store.GetEngramUncached(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngramUncached: %v", err)
	}
	if got.Summary != "manual summary rev 1" {
		t.Fatalf("late replay overwrote manual summary: got %q, want %q", got.Summary, "manual summary rev 1")
	}
	if !got.UpdatedAt.After(manualUpdatedAt) {
		t.Fatalf("replay entity apply did not advance UpdatedAt: before=%v after=%v", manualUpdatedAt, got.UpdatedAt)
	}

	_, revs, err := eng.store.GetDigestState(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetDigestState: %v", err)
	}
	if revs.Summary != 1 {
		t.Fatalf("summary rev = %d, want 1 (manual rev preserved)", revs.Summary)
	}
	if revs.Entities != 1 {
		t.Fatalf("entities rev = %d, want 1 (non-superseded replay stage committed)", revs.Entities)
	}

	if err := eng.store.UpdateDigest(ctx, ws, id, "direct digest v2", nil, "", ""); err != nil {
		t.Fatalf("UpdateDigest: %v", err)
	}
	_, revsAfterDigest, err := eng.store.GetDigestState(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetDigestState after UpdateDigest: %v", err)
	}
	if revsAfterDigest.Summary != 2 {
		t.Fatalf("UpdateDigest did not advance summary rev from 1 to 2: got %d", revsAfterDigest.Summary)
	}

	if err := eng.store.ApplyEntityStage(ctx, ws, id, storage.EntityStage{
		Records:  []storage.EntityRecord{{Name: "SecondEntity", Type: "service", Confidence: 0.8}},
		Source:   "direct:test",
		Explicit: true,
	}); err != nil {
		t.Fatalf("ApplyEntityStage: %v", err)
	}
	_, revsAfterEntity, err := eng.store.GetDigestState(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetDigestState after ApplyEntityStage: %v", err)
	}
	if revsAfterEntity.Entities != 2 {
		t.Fatalf("ApplyEntityStage did not advance entities rev from 1 to 2: got %d", revsAfterEntity.Entities)
	}
}

func TestApplyEnrichment_VaultWriteAdmissionBlocksClearResurrection(t *testing.T) {
	eng, _, cleanup := testEnvWithBackend(t, v2test.Publisher{Store: v2test.New(t)})
	defer cleanup()

	ctx := context.Background()
	for _, tc := range []struct {
		name string
		req  func(id string, updatedAt time.Time) *EnrichmentApplyRequest
	}{
		{
			name: "entity-only apply",
			req: func(id string, updatedAt time.Time) *EnrichmentApplyRequest {
				return &EnrichmentApplyRequest{
					ID:                id,
					Entities:          []EnrichmentApplyEntity{{Name: "ResurrectGuard", Type: "service", Confidence: 0.9}},
					StagesCompleted:   []string{"entities"},
					ExpectedUpdatedAt: updatedAt,
				}
			},
		},
		{
			name: "empty-stage apply",
			req: func(id string, updatedAt time.Time) *EnrichmentApplyRequest {
				return &EnrichmentApplyRequest{
					ID:                id,
					StagesCompleted:   []string{"entities"},
					ExpectedUpdatedAt: updatedAt,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, err := eng.Write(ctx, &mbp.WriteRequest{
				Vault:   "default",
				Concept: "clear-race-" + tc.name,
				Content: "Memory to verify ApplyEnrichment holds vault write admission through commit.",
			})
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			ws := eng.store.ResolveVaultPrefix("default")
			id, _ := storage.ParseULID(w.ID)
			before, err := eng.store.GetEngramUncached(ctx, ws, id)
			if err != nil {
				t.Fatalf("GetEngramUncached: %v", err)
			}

			paused := make(chan struct{})
			resume := make(chan struct{})
			commitCtx := v2test.BeforeBatch(ctx, func() { close(paused); <-resume })

			applyDone := make(chan error, 1)
			go func() {
				_, aErr := eng.ApplyEnrichment(commitCtx, "default", tc.req(w.ID, before.UpdatedAt))
				applyDone <- aErr
			}()

			select {
			case <-paused:
			case <-time.After(2 * time.Second):

				close(resume)
				t.Fatal("ApplyEnrichment did not reach batch submission")
			}

			clearErr := eng.ClearVault(ctx, "default")
			if !errors.Is(clearErr, auth.ErrVaultBusy) {
				close(resume)

				t.Fatalf("ClearVault while ApplyEnrichment in flight = %v, want auth.ErrVaultBusy", clearErr)
			}

			close(resume)
			if err := <-applyDone; err != nil {

				t.Fatalf("ApplyEnrichment failed after resume: %v", err)
			}

			if err := eng.ClearVault(ctx, "default"); err != nil {
				t.Fatalf("ClearVault after ApplyEnrichment completed: %v", err)
			}
			if _, err := eng.ApplyEnrichment(ctx, "default", tc.req(w.ID, before.UpdatedAt)); err == nil {
				t.Fatal("ApplyEnrichment succeeded on cleared engram")
			}
			if got, err := eng.store.GetEngramUncached(ctx, ws, id); err == nil && got != nil {
				t.Fatalf("cleared engram was resurrected: %+v", got)
			}
		})
	}
}

func TestApplyEnrichment_VaultScopedRevisionsIsolatedAcrossClones(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	w, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "source-vault",
		Concept: "clone-rev-isolation",
		Content: "Memory cloned across two vaults with independent stage revisions.",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	srcWS := eng.store.ResolveVaultPrefix("source-vault")
	id, _ := storage.ParseULID(w.ID)
	before, err := eng.store.GetEngramUncached(ctx, srcWS, id)
	if err != nil {
		t.Fatalf("GetEngramUncached: %v", err)
	}
	inputRev := enrichmentInputRev(before)

	rev0 := uint64(0)
	if _, err := eng.ApplyEnrichment(ctx, "source-vault", &EnrichmentApplyRequest{
		ID:               w.ID,
		Summary:          "shared initial summary v1",
		StagesCompleted:  []string{"summary"},
		ExpectedInputRev: &inputRev,
		ExpectedStageRev: &rev0,
	}); err != nil {
		t.Fatalf("source initial ApplyEnrichment: %v", err)
	}

	cloneWS := eng.store.ResolveVaultPrefix("clone-vault")
	if err := eng.store.WriteVaultName(cloneWS, "clone-vault"); err != nil {
		t.Fatalf("WriteVaultName clone-vault: %v", err)
	}
	if _, err := eng.store.CloneVaultData(ctx, srcWS, cloneWS, nil); err != nil {
		t.Fatalf("CloneVaultData: %v", err)
	}

	rev1 := uint64(1)
	if _, err := eng.ApplyEnrichment(ctx, "clone-vault", &EnrichmentApplyRequest{
		ID:               w.ID,
		Summary:          "clone replacement summary v2",
		StagesCompleted:  []string{"summary"},
		ExpectedInputRev: &inputRev,
		ExpectedStageRev: &rev1,
	}); err != nil {
		t.Fatalf("clone summary replacement failed: %v", err)
	}

	_, srcRevs, err := eng.store.GetDigestState(ctx, srcWS, id)
	if err != nil {
		t.Fatalf("source GetDigestState: %v", err)
	}
	if srcRevs.Summary != 1 {
		t.Fatalf("clone edit mutated source summary rev to %d, want 1", srcRevs.Summary)
	}

	if _, err := eng.ApplyEnrichment(ctx, "source-vault", &EnrichmentApplyRequest{
		ID:               w.ID,
		Summary:          "source pending revision-1 edit",
		StagesCompleted:  []string{"summary"},
		ExpectedInputRev: &inputRev,
		ExpectedStageRev: &rev1,
	}); err != nil {
		t.Fatalf("source pending revision-1 edit falsely rejected after clone edit: %v", err)
	}

	srcGot, err := eng.store.GetEngramUncached(ctx, srcWS, id)
	if err != nil {
		t.Fatalf("source GetEngramUncached: %v", err)
	}
	cloneGot, err := eng.store.GetEngramUncached(ctx, cloneWS, id)
	if err != nil {
		t.Fatalf("clone GetEngramUncached: %v", err)
	}
	if srcGot.Summary != "source pending revision-1 edit" || cloneGot.Summary != "clone replacement summary v2" {
		t.Fatalf("unexpected summaries after independent edits: src=%q clone=%q", srcGot.Summary, cloneGot.Summary)
	}
}

func TestTraverse_FiltersRelationsBeforeTop20Truncation(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	src, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Concept: "traverse-root",
		Content: "Root node with 25 strong contradicts edges and 1 weaker supports edge.",
	})
	if err != nil {
		t.Fatalf("Write root: %v", err)
	}

	for i := range 25 {
		target, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   "default",
			Concept: fmt.Sprintf("contradict-target-%02d", i),
			Content: fmt.Sprintf("Contradict target %d.", i),
		})
		if err != nil {
			t.Fatalf("Write contradict %d: %v", i, err)
		}
		if _, err := eng.Link(ctx, &mbp.LinkRequest{
			Vault:    "default",
			SourceID: src.ID,
			TargetID: target.ID,
			RelType:  uint16(storage.RelContradicts),
			Weight:   0.9,
		}); err != nil {
			t.Fatalf("Link contradict %d: %v", i, err)
		}
	}

	supTarget, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Concept: "supports-target",
		Content: "The single supports edge hidden behind 25 stronger contradicts edges.",
	})
	if err != nil {
		t.Fatalf("Write supports target: %v", err)
	}
	if _, err := eng.Link(ctx, &mbp.LinkRequest{
		Vault:    "default",
		SourceID: src.ID,
		TargetID: supTarget.ID,
		RelType:  uint16(storage.RelSupports),
		Weight:   0.5,
	}); err != nil {
		t.Fatalf("Link supports: %v", err)
	}

	assertFindsSupports := func(label string, rel string) {
		t.Helper()
		nodes, edges, err := eng.Traverse(ctx, "default", src.ID, 1, 50, false, rel)
		if err != nil {
			t.Fatalf("%s: Traverse: %v", label, err)
		}
		var foundNode, foundEdge bool
		for _, n := range nodes {
			if n.ID.String() == supTarget.ID {
				foundNode = true
			}
		}
		for _, e := range edges {
			if e.To.String() == supTarget.ID && e.RelType == storage.RelSupports {
				foundEdge = true
			}
			if e.RelType != storage.RelSupports {
				t.Fatalf("%s: unexpected non-supports edge %+v", label, e)
			}
		}
		if !foundNode || !foundEdge {
			t.Fatalf("%s: supports edge lost behind top-20 contradicts edges (foundNode=%v foundEdge=%v nodes=%d edges=%d)",
				label, foundNode, foundEdge, len(nodes), len(edges))
		}
	}

	assertFindsSupports("cold-cache scan path", "supports")

	ws := eng.store.ResolveVaultPrefix("default")
	srcULID, _ := storage.ParseULID(src.ID)
	if _, err := eng.store.GetAssociations(ctx, ws, []storage.ULID{srcULID}, 20); err != nil {
		t.Fatalf("warm truncated assocCache: %v", err)
	}
	assertFindsSupports("truncated assocCache path", "supports")
	assertFindsSupports("mixed-case relation filter", "SUPPORTS")

	if _, err := eng.store.GetAssociations(ctx, ws, []storage.ULID{srcULID}, 0); err != nil {
		t.Fatalf("warm full assocCache: %v", err)
	}
	assertFindsSupports("full assocCache path", "supports")
}

func TestCloneClassification_DoesNotLeakIntoSourceRevisionsOrSelection(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		seedLegacy bool
	}{
		{name: "inline summary write", seedLegacy: false},
		{name: "legacy global 0x11 summary record", seedLegacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var eng *Engine
			var db *pebble.DB
			var cleanup func()
			if tc.seedLegacy {
				db = openMemPebble(t)
				eng, _, _, cleanup = newEngineOverDB(t, db)
			} else {
				eng, cleanup = testEnv(t)
			}
			defer cleanup()
			const srcVault = "p2-1-src"
			const cloneVault = "p2-1-clone"
			w, err := eng.Write(ctx, &mbp.WriteRequest{
				Vault:   srcVault,
				Concept: "clone-isolation-p2-1",
				Content: "Memory written with inline summary, cloned, then classified only in clone.",
				Summary: "inline summary",
			})
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			srcWS := eng.store.ResolveVaultPrefix(srcVault)
			id, err := storage.ParseULID(w.ID)
			if err != nil {
				t.Fatalf("ParseULID: %v", err)
			}
			if tc.seedLegacy {
				if err := db.Delete(keys.EnrichmentStageRevKey(srcWS, id), pebble.NoSync); err != nil {
					t.Fatalf("delete 0x32: %v", err)
				}
				if err := db.Set(keys.DigestFlagsKey(id), []byte{byte(plugin.DigestSummarized), 0}, pebble.NoSync); err != nil {
					t.Fatalf("seed legacy 0x11: %v", err)
				}
			}

			cloneWS := eng.store.ResolveVaultPrefix(cloneVault)
			if err := eng.store.WriteVaultName(cloneWS, cloneVault); err != nil {
				t.Fatalf("WriteVaultName: %v", err)
			}
			if _, err := eng.store.CloneVaultData(ctx, srcWS, cloneWS, nil); err != nil {
				t.Fatalf("CloneVaultData: %v", err)
			}

			cloneBefore, err := eng.store.GetEngramUncached(ctx, cloneWS, id)
			if err != nil {
				t.Fatalf("GetEngramUncached clone: %v", err)
			}
			inputRev := enrichmentInputRev(cloneBefore)
			rev0 := uint64(0)
			if _, err := eng.ApplyEnrichment(ctx, cloneVault, &EnrichmentApplyRequest{
				ID:               w.ID,
				MemoryType:       "decision",
				TypeLabel:        "clone_only_decision",
				StagesCompleted:  []string{"classification"},
				ExpectedInputRev: &inputRev,
				ExpectedStageRev: &rev0,
			}); err != nil {
				t.Fatalf("classify clone: %v", err)
			}

			srcFlags, srcRevs, err := eng.store.GetDigestState(ctx, srcWS, id)
			if err != nil {
				t.Fatalf("source GetDigestState: %v", err)
			}
			if srcRevs.Classification != 0 {
				t.Fatalf("untouched source classification rev = %d, want 0", srcRevs.Classification)
			}
			if srcFlags&plugin.DigestClassified != 0 {
				t.Fatalf("untouched source DigestClassified leaked: flags=%#x", srcFlags)
			}
			if srcRevs.Summary != 1 {
				t.Fatalf("untouched source summary rev = %d, want 1", srcRevs.Summary)
			}

			srcEng, err := eng.store.GetEngramUncached(ctx, srcWS, id)
			if err != nil {
				t.Fatalf("GetEngramUncached source: %v", err)
			}
			pStore := plugin.NewEnrichmentStore(eng.store, "plugin:enrich")
			srcPending, err := plugin.PendingEnrichmentStages(ctx, pStore, plugin.EngramRef{WS: srcWS, ID: id}, srcEng)
			if err != nil {
				t.Fatalf("PendingEnrichmentStages source: %v", err)
			}
			if srcPending&plugin.DigestClassified == 0 {
				t.Fatalf("source pending stages = %#x, want DigestClassified still pending", srcPending)
			}
			cloneAfter, err := eng.store.GetEngramUncached(ctx, cloneWS, id)
			if err != nil {
				t.Fatalf("GetEngramUncached clone after: %v", err)
			}
			clonePending, err := plugin.PendingEnrichmentStages(ctx, pStore, plugin.EngramRef{WS: cloneWS, ID: id}, cloneAfter)
			if err != nil {
				t.Fatalf("PendingEnrichmentStages clone: %v", err)
			}
			if clonePending&plugin.DigestClassified != 0 {
				t.Fatalf("clone pending stages = %#x, expected DigestClassified completed", clonePending)
			}

			cands, _, _, err := eng.GetEnrichmentCandidates(ctx, srcVault, []string{"classification"}, storage.ULID{}, 10)
			if err != nil {
				t.Fatalf("GetEnrichmentCandidates source: %v", err)
			}
			if len(cands) != 1 || cands[0].ID != id || cands[0].StageRevs["classification"] != 0 {
				t.Fatalf("source candidates = %+v, want 1 candidate with classification rev 0", cands)
			}
		})
	}
}

func TestMergeVault_SkippedOriginalDoesNotInheritCloneStageRevsAndHardDeleteCleans0x32(t *testing.T) {
	db := openMemPebble(t)
	eng, _, _, cleanup := newEngineOverDB(t, db)
	defer cleanup()

	ctx := context.Background()
	w, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "p2-2-orig",
		Concept: "merge-skip-plain",
		Content: "Plain record cloned, summarized only in clone, then merged back.",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	origWS := eng.store.ResolveVaultPrefix("p2-2-orig")
	cloneWS := eng.store.ResolveVaultPrefix("p2-2-clone")
	if err := eng.store.WriteVaultName(cloneWS, "p2-2-clone"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}
	id, _ := storage.ParseULID(w.ID)

	if _, err := eng.store.CloneVaultData(ctx, origWS, cloneWS, nil); err != nil {
		t.Fatalf("CloneVaultData: %v", err)
	}

	cloneEng, err := eng.store.GetEngramUncached(ctx, cloneWS, id)
	if err != nil {
		t.Fatalf("GetEngramUncached clone: %v", err)
	}
	if _, err := eng.ApplyEnrichment(ctx, "p2-2-clone", &EnrichmentApplyRequest{
		ID:                w.ID,
		Summary:           "clone-only summary",
		StagesCompleted:   []string{"summary"},
		ExpectedUpdatedAt: cloneEng.UpdatedAt,
	}); err != nil {
		t.Fatalf("summarize clone: %v", err)
	}

	if _, err := eng.store.MergeVaultData(ctx, cloneWS, origWS, nil); err != nil {
		t.Fatalf("MergeVaultData: %v", err)
	}

	origFlags, origRevs, err := eng.store.GetDigestState(ctx, origWS, id)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		t.Fatalf("GetDigestState orig: %v", err)
	}
	if origRevs.Summary != 0 || origFlags&plugin.DigestSummarized != 0 {
		t.Fatalf("original inherited clone summary state on skipped merge: flags=%#x revs=%+v", origFlags, origRevs)
	}

	cands, _, _, err := eng.GetEnrichmentCandidates(ctx, "p2-2-orig", []string{"summary"}, storage.ULID{}, 10)
	if err != nil {
		t.Fatalf("GetEnrichmentCandidates orig: %v", err)
	}
	if len(cands) != 1 || cands[0].ID != id || cands[0].StageRevs["summary"] != 0 {
		t.Fatalf("original disappeared from summary candidates: %+v", cands)
	}

	if _, err := eng.store.DeleteEngram(ctx, cloneWS, id); err != nil {
		t.Fatalf("DeleteEngram clone: %v", err)
	}
	val, closer, getErr := db.Get(keys.EnrichmentStageRevKey(cloneWS, id))
	if !errors.Is(getErr, pebble.ErrNotFound) {
		if closer != nil {
			_ = closer.Close()
		}
		t.Fatalf("hard delete left orphan 0x32 row behind: val=%x err=%v", val, getErr)
	}
}

func TestEnrichment_DoesNotRestoreClearedEmbedBitAfterReembedReset(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "p2-3-embed-reset"
	ws := eng.store.ResolveVaultPrefix(vault)
	w, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "embed-reset-summary",
		Content: "Record embedded, summarized, reset for re-embedding, then summarized again.",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	id, _ := storage.ParseULID(w.ID)

	vec := make([]float32, 384)
	vec[0] = 0.5
	if err := eng.store.UpdateEmbedding(ctx, ws, id, vec); err != nil {
		t.Fatalf("UpdateEmbedding: %v", err)
	}
	if err := eng.store.SetDigestFlag(ctx, ws, id, plugin.DigestEmbed); err != nil {
		t.Fatalf("SetDigestFlag(DigestEmbed): %v", err)
	}

	if err := eng.store.UpdateDigest(ctx, ws, id, "summary v1", nil, "", ""); err != nil {
		t.Fatalf("UpdateDigest v1: %v", err)
	}

	if _, err := eng.store.ResetEmbeddings(ctx, ws); err != nil {
		t.Fatalf("ClearEmbedFlagsForVault: %v", err)
	}

	if err := eng.store.UpdateDigest(ctx, ws, id, "summary v2 after reset", nil, "", ""); err != nil {
		t.Fatalf("UpdateDigest v2: %v", err)
	}

	flags, revs, err := eng.store.GetDigestState(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetDigestState: %v", err)
	}
	if flags&plugin.DigestEmbed != 0 {
		t.Fatalf("summary after embed reset restored DigestEmbed bit: flags=%#x", flags)
	}
	if flags&plugin.DigestSummarized == 0 || revs.Summary != 2 {
		t.Fatalf("summary state lost: flags=%#x revs=%+v", flags, revs)
	}

	work, err := eng.store.PendingEngrams(ctx, plugin.DigestEmbed|plugin.DigestEmbedFailed, 10)
	if err != nil {
		t.Fatalf("PendingEngrams: %v", err)
	}
	if work.Total != 1 {
		t.Fatalf("PendingEngrams after reset + summary = %d, want 1 (must remain eligible for re-embedding)", work.Total)
	}
}

type entityOnlyRetryPlugin struct{}

func (entityOnlyRetryPlugin) Name() string                                        { return "entity-only-retry" }
func (entityOnlyRetryPlugin) Tier() plugin.PluginTier                             { return plugin.TierEnrich }
func (entityOnlyRetryPlugin) Init(_ context.Context, _ plugin.PluginConfig) error { return nil }
func (entityOnlyRetryPlugin) Close() error                                        { return nil }
func (entityOnlyRetryPlugin) Enrich(_ context.Context, _ *plugin.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	return &plugin.EnrichmentResult{
		Entities: []plugin.ExtractedEntity{{Name: "RetryGuardEntity", Type: "service", Confidence: 0.9}},
	}, nil
}

func TestRetryEnrichment_VaultWriteAdmissionBlocksClearResurrection(t *testing.T) {
	eng, _, cleanup := testEnvWithBackend(t, v2test.Publisher{Store: v2test.New(t)})
	defer cleanup()

	ctx := context.Background()
	const vault = "p1-3-retry-clear"
	w, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "retry-clear-race",
		Content: "Memory to verify RetryEnrichment holds vault write admission across commit.",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	ws := eng.store.ResolveVaultPrefix(vault)
	id, _ := storage.ParseULID(w.ID)

	paused := make(chan struct{})
	resume := make(chan struct{})
	commitCtx := v2test.BeforeBatch(ctx, func() { close(paused); <-resume })

	pStore := plugin.NewStoreAdapter(eng.store, nil)
	retryDone := make(chan error, 1)
	go func() {
		retryDone <- eng.RetryEnrichment(commitCtx, vault, id, pStore, entityOnlyRetryPlugin{})
	}()

	select {
	case <-paused:
	case <-time.After(2 * time.Second):

		close(resume)
		t.Fatal("RetryEnrichment did not reach batch submission")
	}

	clearErr := eng.ClearVault(ctx, vault)
	if !errors.Is(clearErr, auth.ErrVaultBusy) {
		close(resume)

		t.Fatalf("ClearVault while RetryEnrichment in flight = %v, want auth.ErrVaultBusy", clearErr)
	}

	close(resume)
	if err := <-retryDone; err != nil {

		t.Fatalf("RetryEnrichment failed after resume: %v", err)
	}

	if err := eng.ClearVault(ctx, vault); err != nil {
		t.Fatalf("ClearVault after RetryEnrichment completed: %v", err)
	}
	if err := eng.RetryEnrichment(ctx, vault, id, pStore, entityOnlyRetryPlugin{}); err == nil {
		t.Fatal("RetryEnrichment succeeded on cleared engram")
	}
	if got, err := eng.store.GetEngramUncached(ctx, ws, id); err == nil && got != nil {
		t.Fatalf("cleared engram was resurrected by retry: %+v", got)
	}
}

func TestEntityOnlyEnrichment_PreservesLegacyERFv1InlineVectorAndAssociations(t *testing.T) {
	db := openMemPebble(t)
	eng, _, _, cleanup := newEngineOverDB(t, db)
	defer cleanup()

	ctx := context.Background()
	seedLegacyV1 := func(t *testing.T, vault string) ([8]byte, storage.ULID, []float32, []storage.Association) {
		t.Helper()
		ws := eng.store.ResolveVaultPrefix(vault)
		if err := eng.store.WriteVaultName(ws, vault); err != nil {
			t.Fatalf("WriteVaultName: %v", err)
		}
		id := storage.NewULID()
		targetID := storage.NewULID()
		now := time.Now().UTC().Truncate(time.Microsecond)
		vec := make([]float32, 384)
		for i := range vec {
			vec[i] = float32(i%17) / 16.0
		}
		assoc := erf.Association{
			TargetID:      [16]byte(targetID),
			RelType:       uint16(storage.RelSupports),
			Weight:        0.85,
			Confidence:    0.9,
			CreatedAt:     now,
			LastActivated: int32(now.Unix()),
		}
		raw, err := erf.Encode(&erf.Engram{
			ID:           [16]byte(id),
			CreatedAt:    now,
			UpdatedAt:    now,
			LastAccess:   now,
			Confidence:   1.0,
			Stability:    30.0,
			State:        uint8(storage.StateActive),
			EmbedDim:     uint8(storage.Embed384),
			Concept:      "legacy-v1-record",
			Content:      "Legacy ERF v1 record carrying inline vector and inline association.",
			Embedding:    vec,
			Associations: []erf.Association{assoc},
		})
		if err != nil {
			t.Fatalf("erf.Encode: %v", err)
		}
		batch := db.NewBatch()
		defer batch.Close()
		if err := batch.Set(keys.EngramKey(ws, id), raw, nil); err != nil {
			t.Fatalf("set engram: %v", err)
		}
		if err := batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(raw), nil); err != nil {
			t.Fatalf("set meta: %v", err)
		}
		if err := batch.Set(keys.StateIndexKey(ws, uint8(storage.StateActive), id), nil, nil); err != nil {
			t.Fatalf("set state index: %v", err)
		}
		if err := batch.Commit(pebble.NoSync); err != nil {
			t.Fatalf("commit legacy v1 seed: %v", err)
		}
		initial, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached initial: %v", err)
		}
		if len(initial.Embedding) != 384 || len(initial.Associations) != 1 {
			t.Fatalf("precondition failed: len(vec)=%d len(assocs)=%d", len(initial.Embedding), len(initial.Associations))
		}
		return ws, id, append([]float32(nil), initial.Embedding...), append([]storage.Association(nil), initial.Associations...)
	}

	t.Run("entities-only replay preserves inline vector and association verbatim", func(t *testing.T) {
		ws, id, wantVec, wantAssocs := seedLegacyV1(t, "p1-4-replay")
		eng.SetEnrichPlugin(entityOnlyRetryPlugin{})
		res, err := eng.ReplayEnrichment(ctx, "p1-4-replay", []string{"entities"}, 10, false)
		if err != nil {
			t.Fatalf("ReplayEnrichment: %v", err)
		}
		if res.Processed != 1 {
			t.Fatalf("ReplayEnrichment processed = %d, want 1", res.Processed)
		}
		got, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached after replay: %v", err)
		}
		if !slices.Equal(got.Embedding, wantVec) {
			t.Fatalf("legacy ERF v1 inline vector lost or altered on replay: len=%d want=%d", len(got.Embedding), len(wantVec))
		}
		if !slices.Equal(got.Associations, wantAssocs) {
			t.Fatalf("legacy ERF v1 inline associations lost or altered on replay: got=%+v want=%+v", got.Associations, wantAssocs)
		}
	})

	t.Run("entities-only retry preserves inline vector and association verbatim", func(t *testing.T) {
		ws, id, wantVec, wantAssocs := seedLegacyV1(t, "p1-4-retry")
		pStore := plugin.NewStoreAdapter(eng.store, nil)
		if err := eng.RetryEnrichment(ctx, "p1-4-retry", id, pStore, entityOnlyRetryPlugin{}); err != nil {
			t.Fatalf("RetryEnrichment: %v", err)
		}
		got, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached after retry: %v", err)
		}
		if !slices.Equal(got.Embedding, wantVec) {
			t.Fatalf("legacy ERF v1 inline vector lost or altered on retry: len=%d want=%d", len(got.Embedding), len(wantVec))
		}
		if !slices.Equal(got.Associations, wantAssocs) {
			t.Fatalf("legacy ERF v1 inline associations lost or altered on retry: got=%+v want=%+v", got.Associations, wantAssocs)
		}
	})

	t.Run("summary enrichment preserves legacy ERF v1 inline vector and association", func(t *testing.T) {
		ws, id, wantVec, wantAssocs := seedLegacyV1(t, "p1-4-summary")
		before, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached: %v", err)
		}
		if _, err := eng.ApplyEnrichment(ctx, "p1-4-summary", &EnrichmentApplyRequest{
			ID:                id.String(),
			Summary:           "summary on legacy v1",
			StagesCompleted:   []string{"summary"},
			ExpectedUpdatedAt: before.UpdatedAt,
		}); err != nil {
			t.Fatalf("ApplyEnrichment summary: %v", err)
		}
		got, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached after summary: %v", err)
		}
		if got.Summary != "summary on legacy v1" {
			t.Fatalf("Summary = %q", got.Summary)
		}
		if !slices.Equal(got.Embedding, wantVec) {
			t.Fatalf("legacy ERF v1 inline vector lost or altered on summary apply: len=%d want=%d", len(got.Embedding), len(wantVec))
		}
		if !slices.Equal(got.Associations, wantAssocs) {
			t.Fatalf("legacy ERF v1 inline associations lost or altered on summary apply: got=%+v want=%+v", got.Associations, wantAssocs)
		}
	})
}

func buildUnquantizedERFv1(t *testing.T, eng *erf.Engram) []byte {
	t.Helper()
	base, err := erf.Encode(&erf.Engram{
		ID:           eng.ID,
		CreatedAt:    eng.CreatedAt,
		UpdatedAt:    eng.UpdatedAt,
		LastAccess:   eng.LastAccess,
		Confidence:   eng.Confidence,
		Relevance:    eng.Relevance,
		Stability:    eng.Stability,
		AccessCount:  eng.AccessCount,
		State:        eng.State,
		EmbedDim:     eng.EmbedDim,
		Concept:      eng.Concept,
		CreatedBy:    eng.CreatedBy,
		Content:      eng.Content,
		Tags:         eng.Tags,
		Associations: eng.Associations,
		MemoryType:   eng.MemoryType,
		TypeLabel:    eng.TypeLabel,
		Summary:      eng.Summary,
		KeyPoints:    eng.KeyPoints,
		Trust:        eng.Trust,
		DedupMode:    eng.DedupMode,
		ValidFrom:    eng.ValidFrom,
		ValidUntil:   eng.ValidUntil,
		Importance:   eng.Importance,
	})
	if err != nil {
		t.Fatalf("erf.Encode base: %v", err)
	}
	payload := append([]byte(nil), base[:len(base)-erf.TrailerSize]...)
	embedOff := uint32(len(payload))
	embedLen := uint32(len(eng.Embedding) * 4)
	for _, v := range eng.Embedding {
		payload = binary.BigEndian.AppendUint32(payload, math.Float32bits(v))
	}
	payload[4] = erf.Version
	payload[5] = (payload[5] | erf.FlagHasEmbedding) &^ erf.FlagEmbedQuantized
	binary.BigEndian.PutUint32(payload[erf.OffsetEmbedOff:erf.OffsetEmbedOff+4], embedOff)
	binary.BigEndian.PutUint32(payload[erf.OffsetEmbedLen:erf.OffsetEmbedLen+4], embedLen)
	binary.BigEndian.PutUint16(payload[6:8], erf.ComputeCRC16(payload[:6]))
	return binary.BigEndian.AppendUint32(payload, erf.ComputeCRC32(payload))
}

func TestSummaryAndClassificationEnrichment_PreservesUnquantizedERFv1Float32Vector(t *testing.T) {
	db := openMemPebble(t)
	eng, _, _, cleanup := newEngineOverDB(t, db)
	defer cleanup()
	ctx := context.Background()

	wantVec := make([]float32, 384)
	wantVec[0] = -1
	wantVec[1] = 1
	for i := 2; i < len(wantVec); i++ {
		wantVec[i] = 0.001
	}

	seedUnquantized := func(t *testing.T, vault string) ([8]byte, storage.ULID, []storage.Association) {
		t.Helper()
		ws := eng.store.ResolveVaultPrefix(vault)
		if err := eng.store.WriteVaultName(ws, vault); err != nil {
			t.Fatalf("WriteVaultName: %v", err)
		}
		id := storage.NewULID()
		targetID := storage.NewULID()
		now := time.Now().UTC().Truncate(time.Microsecond)
		assoc := erf.Association{
			TargetID:      [16]byte(targetID),
			RelType:       uint16(storage.RelSupports),
			Weight:        0.85,
			Confidence:    0.9,
			CreatedAt:     now,
			LastActivated: int32(now.Unix()),
		}
		raw := buildUnquantizedERFv1(t, &erf.Engram{
			ID:           [16]byte(id),
			CreatedAt:    now,
			UpdatedAt:    now,
			LastAccess:   now,
			Confidence:   1.0,
			Stability:    30.0,
			State:        uint8(storage.StateActive),
			EmbedDim:     uint8(storage.Embed384),
			Concept:      "unquantized-v1",
			Content:      "Legacy ERF v1 record carrying raw unquantized float32 inline vector.",
			Embedding:    wantVec,
			Associations: []erf.Association{assoc},
		})
		if raw[5]&erf.FlagEmbedQuantized != 0 {
			t.Fatalf("fixture precondition failed: FlagEmbedQuantized set (flags=%#x)", raw[5])
		}
		batch := db.NewBatch()
		defer batch.Close()
		if err := batch.Set(keys.EngramKey(ws, id), raw, nil); err != nil {
			t.Fatalf("set engram: %v", err)
		}
		if err := batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(raw), nil); err != nil {
			t.Fatalf("set meta: %v", err)
		}
		if err := batch.Set(keys.StateIndexKey(ws, uint8(storage.StateActive), id), nil, nil); err != nil {
			t.Fatalf("set state index: %v", err)
		}
		if err := batch.Commit(pebble.NoSync); err != nil {
			t.Fatalf("commit fixture: %v", err)
		}
		initial, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached initial: %v", err)
		}
		assertExactFloat32Slice(t, initial.Embedding, wantVec)
		return ws, id, append([]storage.Association(nil), initial.Associations...)
	}

	assertPreserved := func(t *testing.T, ws [8]byte, id storage.ULID, wantAssocs []storage.Association) {
		t.Helper()
		rawVal, closer, err := db.Get(keys.EngramKey(ws, id))
		if err != nil {
			t.Fatalf("db.Get engram: %v", err)
		}
		rawBytes := append([]byte(nil), rawVal...)
		_ = closer.Close()
		if rawBytes[4] != erf.Version {
			t.Fatalf("ERF version = %#x, want v1 (%#x)", rawBytes[4], erf.Version)
		}
		if rawBytes[5]&erf.FlagHasEmbedding == 0 {
			t.Fatalf("FlagHasEmbedding cleared (flags=%#x)", rawBytes[5])
		}
		if rawBytes[5]&erf.FlagEmbedQuantized != 0 {
			t.Fatalf("unquantized float32 inline vector was requantized (flags=%#x)", rawBytes[5])
		}
		got, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached after edit: %v", err)
		}
		assertExactFloat32Slice(t, got.Embedding, wantVec)
		if !slices.Equal(got.Associations, wantAssocs) {
			t.Fatalf("inline associations altered: got=%+v want=%+v", got.Associations, wantAssocs)
		}
	}

	t.Run("ApplyEnrichment summary preserves exact float32 bits", func(t *testing.T) {
		ws, id, wantAssocs := seedUnquantized(t, "f6-summary")
		before, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached: %v", err)
		}
		if _, err := eng.ApplyEnrichment(ctx, "f6-summary", &EnrichmentApplyRequest{
			ID:                id.String(),
			Summary:           "exact float32 summary",
			StagesCompleted:   []string{"summary"},
			ExpectedUpdatedAt: before.UpdatedAt,
		}); err != nil {
			t.Fatalf("ApplyEnrichment summary: %v", err)
		}
		assertPreserved(t, ws, id, wantAssocs)
	})

	t.Run("ApplyEnrichment classification preserves exact float32 bits", func(t *testing.T) {
		ws, id, wantAssocs := seedUnquantized(t, "f6-classify")
		before, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngramUncached: %v", err)
		}
		if _, err := eng.ApplyEnrichment(ctx, "f6-classify", &EnrichmentApplyRequest{
			ID:                id.String(),
			MemoryType:        "decision",
			TypeLabel:         "architecture",
			StagesCompleted:   []string{"classification"},
			ExpectedUpdatedAt: before.UpdatedAt,
		}); err != nil {
			t.Fatalf("ApplyEnrichment classification: %v", err)
		}
		assertPreserved(t, ws, id, wantAssocs)
	})

	t.Run("UpdateDigest summary and classification preserves exact float32 bits", func(t *testing.T) {
		ws, id, wantAssocs := seedUnquantized(t, "f6-update-digest")
		if err := eng.store.UpdateDigest(ctx, ws, id, "digest summary", []string{"kp1"}, "decision", "design"); err != nil {
			t.Fatalf("UpdateDigest: %v", err)
		}
		assertPreserved(t, ws, id, wantAssocs)
	})
}

func assertExactFloat32Slice(t *testing.T, got, want []float32) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("embedding len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Float32bits(got[i]) != math.Float32bits(want[i]) {
			t.Fatalf("embedding[%d] = %.9g (bits=%#08x), want %.9g (bits=%#08x)",
				i, got[i], math.Float32bits(got[i]), want[i], math.Float32bits(want[i]))
		}
	}
}

type clonedRetroEnrichPlugin struct {
	mu       sync.Mutex
	calls    int
	failOnce bool
	doneCh   chan struct{}
	want     int
}

func (p *clonedRetroEnrichPlugin) Name() string                                        { return "cloned-retro-enrich" }
func (p *clonedRetroEnrichPlugin) Tier() plugin.PluginTier                             { return plugin.TierEnrich }
func (p *clonedRetroEnrichPlugin) Init(_ context.Context, _ plugin.PluginConfig) error { return nil }
func (p *clonedRetroEnrichPlugin) Close() error                                        { return nil }

func (p *clonedRetroEnrichPlugin) Enrich(_ context.Context, eng *plugin.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	p.mu.Lock()
	p.calls++
	callNum := p.calls
	failThis := p.failOnce && callNum == 1
	notify := callNum >= p.want
	p.mu.Unlock()

	defer func() {
		if notify {
			select {
			case p.doneCh <- struct{}{}:
			default:
			}
		}
	}()

	if failThis {
		return nil, errors.New("unparseable llm output")
	}
	return &plugin.EnrichmentResult{
		Summary:    fmt.Sprintf("retro summary #%d for %s", callNum, eng.Concept),
		KeyPoints:  []string{"key-point"},
		MemoryType: "decision",
		TypeLabel:  "decision",
		Entities: []plugin.ExtractedEntity{
			{Name: "VaultService", Type: "service", Confidence: 0.9},
			{Name: "Pebble", Type: "database", Confidence: 0.9},
		},
		Relationships: []plugin.ExtractedRelation{
			{FromEntity: "VaultService", ToEntity: "Pebble", RelType: "uses", Weight: 0.9},
		},
	}, nil
}

func TestRetroactiveEnrichProcessor_ClonedVaultsEnrichIndependently(t *testing.T) {
	t.Run("completing Vault A does not suppress Vault B automatic enrichment", func(t *testing.T) {
		db := openMemPebble(t)
		eng, _, _, cleanup := newEngineOverDB(t, db)
		defer cleanup()
		ctx := context.Background()

		w, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   "retro-src-a",
			Concept: "cloned-pending",
			Content: "Pending record cloned before automatic retroactive enrichment runs.",
		})
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
		id, err := storage.ParseULID(w.ID)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		wsA := eng.store.ResolveVaultPrefix("retro-src-a")
		wsB := eng.store.ResolveVaultPrefix("retro-clone-b")
		if err := eng.store.WriteVaultName(wsB, "retro-clone-b"); err != nil {
			t.Fatalf("WriteVaultName: %v", err)
		}
		if _, err := eng.store.CloneVaultData(ctx, wsA, wsB, nil); err != nil {
			t.Fatalf("CloneVaultData: %v", err)
		}

		mock := &clonedRetroEnrichPlugin{doneCh: make(chan struct{}, 1), want: 2}
		rp := plugin.NewRetroactiveProcessor(plugin.NewStoreAdapter(eng.store, nil), mock, plugin.DigestEnrich)
		rp.Start(ctx)
		defer rp.Stop()
		rp.Notify()

		deadline := time.Now().Add(5 * time.Second)
		for {
			flagsA, _ := eng.store.GetDigestFlags(ctx, wsA, id)
			flagsB, _ := eng.store.GetDigestFlags(ctx, wsB, id)
			if flagsA&plugin.DigestEnrich != 0 && flagsB&plugin.DigestEnrich != 0 {
				break
			}
			if time.Now().After(deadline) {
				mock.mu.Lock()
				calls := mock.calls
				mock.mu.Unlock()
				t.Fatalf("timed out waiting for both cloned vaults to enrich: calls=%d flagsA=%#x flagsB=%#x", calls, flagsA, flagsB)
			}
			time.Sleep(10 * time.Millisecond)
		}
		rp.Stop()

		mock.mu.Lock()
		gotCalls := mock.calls
		mock.mu.Unlock()
		if gotCalls != 2 {
			t.Fatalf("enrich calls = %d, want 2 (once per cloned vault)", gotCalls)
		}

		wantAll := uint16(plugin.DigestEnrich | plugin.DigestEntities | plugin.DigestRelationships | plugin.DigestClassified | plugin.DigestSummarized)
		for name, ws := range map[string][8]byte{"vaultA": wsA, "vaultB": wsB} {
			flags, revs, err := eng.store.GetDigestState(ctx, ws, id)
			if err != nil {
				t.Fatalf("%s GetDigestState: %v", name, err)
			}
			if flags&wantAll != wantAll {
				t.Fatalf("%s flags = %#x, want all enrichment bits %#x", name, flags, wantAll)
			}
			if revs.Summary == 0 || revs.Classification == 0 || revs.Entities == 0 || revs.Relationships == 0 {
				t.Fatalf("%s stage revs incomplete: %+v", name, revs)
			}
			gotEng, err := eng.store.GetEngramUncached(ctx, ws, id)
			if err != nil {
				t.Fatalf("%s GetEngramUncached: %v", name, err)
			}
			if gotEng.Summary == "" || gotEng.TypeLabel == "" {
				t.Fatalf("%s missing summary/typeLabel after retroactive enrichment: %+v", name, gotEng)
			}
		}

		rawGlobal, closer, err := db.Get(keys.DigestFlagsKey(id))
		if err == nil {
			gBytes := append([]byte(nil), rawGlobal...)
			_ = closer.Close()
			var gFlags uint16
			if len(gBytes) >= 2 {
				gFlags = uint16(gBytes[0]) | uint16(gBytes[1])<<8
			} else if len(gBytes) == 1 {
				gFlags = uint16(gBytes[0])
			}
			if gFlags&(plugin.DigestEnrich|plugin.DigestEnrichFailed) != 0 {
				t.Fatalf("global 0x11 key leaked vault-scoped enrich bits: %#x", gFlags)
			}
		} else if !errors.Is(err, pebble.ErrNotFound) {
			t.Fatalf("db.Get global 0x11: %v", err)
		}
	})

	t.Run("permanent failure on first vault does not suppress sibling clone", func(t *testing.T) {
		eng, cleanup := testEnv(t)
		defer cleanup()
		ctx := context.Background()

		w, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   "retro-fail-a",
			Concept: "cloned-fail-pending",
			Content: "Pending record cloned where first vault hits permanent LLM failure.",
		})
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
		id, err := storage.ParseULID(w.ID)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		wsA := eng.store.ResolveVaultPrefix("retro-fail-a")
		wsB := eng.store.ResolveVaultPrefix("retro-fail-b")
		if err := eng.store.WriteVaultName(wsB, "retro-fail-b"); err != nil {
			t.Fatalf("WriteVaultName: %v", err)
		}
		if _, err := eng.store.CloneVaultData(ctx, wsA, wsB, nil); err != nil {
			t.Fatalf("CloneVaultData: %v", err)
		}

		mock := &clonedRetroEnrichPlugin{doneCh: make(chan struct{}, 1), want: 2, failOnce: true}
		rp := plugin.NewRetroactiveProcessor(plugin.NewStoreAdapter(eng.store, nil), mock, plugin.DigestEnrich)
		rp.Start(ctx)
		defer rp.Stop()
		rp.Notify()

		deadline := time.Now().Add(5 * time.Second)
		for {
			flagsA, _ := eng.store.GetDigestFlags(ctx, wsA, id)
			flagsB, _ := eng.store.GetDigestFlags(ctx, wsB, id)
			doneA := flagsA&(plugin.DigestEnrich|plugin.DigestEnrichFailed) != 0
			doneB := flagsB&(plugin.DigestEnrich|plugin.DigestEnrichFailed) != 0
			if doneA && doneB {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for cloned vaults after failure: flagsA=%#x flagsB=%#x", flagsA, flagsB)
			}
			time.Sleep(10 * time.Millisecond)
		}
		rp.Stop()

		flagsA, _ := eng.store.GetDigestFlags(ctx, wsA, id)
		flagsB, _ := eng.store.GetDigestFlags(ctx, wsB, id)
		failedCount := 0
		succeededCount := 0
		for _, f := range []uint16{flagsA, flagsB} {
			if f&plugin.DigestEnrichFailed != 0 {
				failedCount++
			}
			if f&plugin.DigestEnrich != 0 {
				succeededCount++
			}
		}
		if failedCount != 1 || succeededCount != 1 {
			t.Fatalf("expected exactly one failed vault and one enriched sibling: flagsA=%#x flagsB=%#x", flagsA, flagsB)
		}
	})
}
