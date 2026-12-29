package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func TestGetEntityTimeline_SortBeforeSlice(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	entityName := "ChronosEntity"
	ws := eng.store.ResolveVaultPrefix("default")
	base := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)

	createdOrder := []time.Time{
		base.Add(4 * time.Hour),
		base.Add(3 * time.Hour),
		base.Add(2 * time.Hour),
		base.Add(1 * time.Hour),
		base,
	}

	idsByIndex := make([]string, len(createdOrder))
	for i, ts := range createdOrder {
		var rawID storage.ULID
		rawID[0] = 0x01
		rawID[15] = byte(i + 1)
		id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
			ID:        rawID,
			Concept:   fmt.Sprintf("event-%d", i),
			Content:   fmt.Sprintf("content-%d", i),
			CreatedAt: ts,
		})
		if err != nil {
			t.Fatalf("WriteEngram %d: %v", i, err)
		}
		if err := eng.store.ApplyEntityStage(ctx, ws, id, storage.EntityStage{
			Records:  []storage.EntityRecord{{Name: entityName, Type: "concept", Confidence: 1}},
			Source:   "test",
			Explicit: true,
		}); err != nil {
			t.Fatalf("ApplyEntityStage %d: %v", i, err)
		}
		idsByIndex[i] = id.String()
	}

	timeline, err := eng.GetEntityTimeline(ctx, "default", entityName, 2)
	if err != nil {
		t.Fatalf("GetEntityTimeline: %v", err)
	}
	if timeline.Count != 2 || len(timeline.Entries) != 2 {
		t.Fatalf("expected 2 entries, got count=%d len=%d", timeline.Count, len(timeline.Entries))
	}
	if timeline.Entries[0].EngramID != idsByIndex[4] {
		t.Fatalf("entry[0] = %s (%s), want oldest %s (%s)",
			timeline.Entries[0].EngramID, timeline.Entries[0].CreatedAt, idsByIndex[4], createdOrder[4])
	}
	if timeline.Entries[1].EngramID != idsByIndex[3] {
		t.Fatalf("entry[1] = %s (%s), want second oldest %s (%s)",
			timeline.Entries[1].EngramID, timeline.Entries[1].CreatedAt, idsByIndex[3], createdOrder[3])
	}
}

func TestGetEntityTimeline_UnknownEntityReturnsEmptySuccess(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	timeline, err := eng.GetEntityTimeline(context.Background(), "default", "NeverSeenEntity", 10)
	if err != nil {
		t.Fatalf("expected nil error for unknown entity, got %v", err)
	}
	if timeline == nil {
		t.Fatal("expected non-nil empty timeline")
	}
	if timeline.Entity != "NeverSeenEntity" {
		t.Fatalf("entity = %q, want NeverSeenEntity", timeline.Entity)
	}
	if timeline.MentionCount != 0 || timeline.Count != 0 || len(timeline.Entries) != 0 {
		t.Fatalf("expected zero counts and empty entries, got %+v", timeline)
	}
}

func TestApplyEnrichment_ConcurrentUpdatedAtCASIsAtomic(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "atomic cas target",
		Content: "atomic cas content",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	id, err := storage.ParseULID(resp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	original, err := eng.GetEngram(ctx, vault, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}

	const workers = 16
	start := make(chan struct{})
	var succeeded atomic.Int32
	var conflicts atomic.Int32
	var otherErrs atomic.Int32
	var wg sync.WaitGroup

	for i := range workers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			_, applyErr := eng.ApplyEnrichment(ctx, vault, &EnrichmentApplyRequest{
				ID:                resp.ID,
				ExpectedUpdatedAt: original.UpdatedAt,
				Summary:           fmt.Sprintf("summary-%d", n),
			})
			switch {
			case applyErr == nil:
				succeeded.Add(1)
			case errors.Is(applyErr, ErrEnrichmentConflict):
				conflicts.Add(1)
			default:
				otherErrs.Add(1)
				t.Errorf("worker %d unexpected error: %v", n, applyErr)
			}
		}(i)
	}

	close(start)
	wg.Wait()

	if otherErrs.Load() != 0 {
		t.Fatalf("unexpected non-conflict errors: %d", otherErrs.Load())
	}
	if succeeded.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("CAS race: succeeded=%d conflicts=%d (want 1 and %d)", succeeded.Load(), conflicts.Load(), workers-1)
	}
}

func TestApplyEnrichment_InputAndStageRevIndependentStages(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "independent stages",
		Content: "stage revision CAS test",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	candidates, _, _, err := eng.GetEnrichmentCandidates(ctx, vault, nil, storage.ULID{}, 10)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("GetEnrichmentCandidates: len=%d err=%v", len(candidates), err)
	}
	inRev := candidates[0].InputRev
	stageZero := uint64(0)

	if _, err := eng.ApplyEnrichment(ctx, vault, &EnrichmentApplyRequest{
		ID:               resp.ID,
		ExpectedInputRev: &inRev,
		ExpectedStageRev: &stageZero,
		Entities:         []EnrichmentApplyEntity{{Name: "StageEntity", Type: "concept", Confidence: 0.9}},
	}); err != nil {
		t.Fatalf("entities stage apply: %v", err)
	}

	if _, err := eng.ApplyEnrichment(ctx, vault, &EnrichmentApplyRequest{
		ID:               resp.ID,
		ExpectedInputRev: &inRev,
		ExpectedStageRev: &stageZero,
		Summary:          "independent summary succeeds",
	}); err != nil {
		t.Fatalf("independent summary stage should not collide with entities stage: %v", err)
	}

	_, err = eng.ApplyEnrichment(ctx, vault, &EnrichmentApplyRequest{
		ID:               resp.ID,
		ExpectedInputRev: &inRev,
		ExpectedStageRev: &stageZero,
		Entities:         []EnrichmentApplyEntity{{Name: "DuplicateEntity", Type: "concept", Confidence: 0.9}},
	})
	if !errors.Is(err, ErrEnrichmentConflict) {
		t.Fatalf("duplicate entities stage with stale stage_rev=0 = %v, want ErrEnrichmentConflict", err)
	}
}

func TestGetEntityTimeline_ExcludesArchivedAndSoftDeleted(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"
	const entityName = "LifecycleEntity"

	var ids []string
	for i := range 3 {
		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:    vault,
			Concept:  fmt.Sprintf("item-%d", i),
			Content:  fmt.Sprintf("body-%d", i),
			Entities: []mbp.InlineEntity{{Name: entityName, Type: "concept"}},
		})
		if err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		ids = append(ids, resp.ID)
	}
	if _, err := eng.Forget(ctx, &mbp.ForgetRequest{Vault: vault, ID: ids[0]}); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if err := eng.UpdateLifecycleState(ctx, vault, ids[1], "archived"); err != nil {
		t.Fatalf("UpdateLifecycleState archived: %v", err)
	}

	tl, err := eng.GetEntityTimeline(ctx, vault, entityName, 10)
	if err != nil {
		t.Fatalf("GetEntityTimeline: %v", err)
	}
	if !tl.Exists || tl.Count != 1 || len(tl.Entries) != 1 || tl.Entries[0].EngramID != ids[2] {
		t.Fatalf("expected only active entry %s, got %+v", ids[2], tl)
	}
}
