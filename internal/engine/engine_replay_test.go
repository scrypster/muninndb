package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/plugin/enrich"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

// mockEnrichPlugin implements plugin.EnrichPlugin for testing.
type mockEnrichPlugin struct {
	enrichFn func(ctx context.Context, eng *storage.Engram) (*plugin.EnrichmentResult, error)
	calls    int
}

func (m *mockEnrichPlugin) Name() string                                        { return "mock-enrich" }
func (m *mockEnrichPlugin) Tier() plugin.PluginTier                             { return plugin.TierEnrich }
func (m *mockEnrichPlugin) Init(_ context.Context, _ plugin.PluginConfig) error { return nil }
func (m *mockEnrichPlugin) Close() error                                        { return nil }

func (m *mockEnrichPlugin) Enrich(ctx context.Context, eng *storage.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	m.calls++
	if m.enrichFn != nil {
		return m.enrichFn(ctx, eng)
	}
	return &plugin.EnrichmentResult{
		Summary:   "mock summary",
		KeyPoints: []string{"point1"},
	}, nil
}

// writeTestEngrams creates n engrams in the given vault.
func writeTestEngrams(t *testing.T, ctx context.Context, eng *Engine, vault string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		_, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   vault,
			Content: fmt.Sprintf("content %d", i),
			Concept: fmt.Sprintf("concept %d", i),
		})
		if err != nil {
			t.Fatalf("Write[%d]: %v", i, err)
		}
	}
}

// assertResultInvariant checks that Processed + Skipped + Failed + Remaining == wantTotal.
func assertResultInvariant(t *testing.T, result *ReplayEnrichmentResult, wantTotal int) {
	t.Helper()
	total := result.Processed + result.Skipped + result.Failed + result.Remaining
	if total != wantTotal {
		t.Errorf("invariant violated: Processed(%d) + Skipped(%d) + Failed(%d) + Remaining(%d) = %d, want %d",
			result.Processed, result.Skipped, result.Failed, result.Remaining, total, wantTotal)
	}
}

// TestReplayEnrichment_DryRunNoModification verifies that dry_run=true returns
// a count of what would be processed without actually writing enrichment data.
func TestReplayEnrichment_DryRunNoModification(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()

	// Write two engrams (no enrich plugin set; unique content to avoid content-hash dedup).
	for i := 0; i < 2; i++ {
		_, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   "default",
			Content: fmt.Sprintf("content for engram %d", i),
			Concept: "test concept",
		})
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	// Dry run — no enrichPlugin set, should still succeed because we only scan.
	result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, true)
	if err != nil {
		t.Fatalf("ReplayEnrichment(dry_run=true): %v", err)
	}
	if !result.DryRun {
		t.Error("expected DryRun=true in result")
	}
	// Both engrams have no digest flags set, so all should be counted as needing enrichment.
	if result.Processed < 2 {
		t.Errorf("expected at least 2 engrams to need enrichment, got %d", result.Processed)
	}
	// Fresh vault with unenriched engrams: none should be skipped.
	if result.Skipped != 0 {
		t.Errorf("expected Skipped=0 for fresh vault (no prior enrichment), got %d", result.Skipped)
	}
	assertResultInvariant(t, result, 2)
	// Verify no enrichment actually ran (no enrichPlugin was set).
	// Checking the dry_run field is sufficient: engine would error on real run without plugin.
}

// TestReplayEnrichment_SkipsAlreadyEnriched verifies that engrams with all
// requested digest flags already set are skipped (counted in Skipped, not Processed).
func TestReplayEnrichment_SkipsAlreadyEnriched(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()

	// Write one engram.
	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Content: "already enriched content",
		Concept: "fully enriched",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Manually set all per-stage digest flags on the engram.
	id, err := storage.ParseULID(resp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	ws := eng.store.ResolveVaultPrefix("default")
	for _, flag := range []uint16{
		plugin.DigestEntities,
		plugin.DigestRelationships,
		plugin.DigestClassified,
		plugin.DigestSummarized,
	} {
		if err := eng.store.SetDigestFlag(ctx, ws, id, flag); err != nil {
			t.Fatalf("SetDigestFlag(0x%02x): %v", flag, err)
		}
	}

	mock := &mockEnrichPlugin{}
	eng.SetEnrichPlugin(mock)

	result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("ReplayEnrichment: %v", err)
	}

	if result.Skipped < 1 {
		t.Errorf("expected at least 1 skipped (fully enriched), got %d", result.Skipped)
	}
	if mock.calls > 0 {
		t.Errorf("expected 0 enrich calls for fully-enriched engram, got %d", mock.calls)
	}
}

// TestReplayEnrichment_NoPipelineReturnsError verifies that if no enrich plugin
// is configured and dry_run=false, an appropriate error is returned.
func TestReplayEnrichment_NoPipelineReturnsError(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()

	// Write one engram.
	_, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Content: "needs enrichment",
		Concept: "no plugin",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	// No enrichPlugin is set on the engine.
	_, err = eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err == nil {
		t.Fatal("expected error when no enrich plugin is configured, got nil")
	}
	if err.Error() != "enrichment pipeline not configured: no enrich plugin available" {
		t.Errorf("unexpected error message: %v", err)
	}
}

// TestReplayEnrichment_DryRunEmptyVault verifies that a vault with no engrams
// returns zero counts without error.
func TestReplayEnrichment_DryRunEmptyVault(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	result, err := eng.ReplayEnrichment(context.Background(), "empty-vault", nil, 50, true)
	if err != nil {
		t.Fatalf("ReplayEnrichment on empty vault: %v", err)
	}
	if result.Processed != 0 || result.Skipped != 0 {
		t.Errorf("expected 0/0 for empty vault, got processed=%d skipped=%d",
			result.Processed, result.Skipped)
	}
	assertResultInvariant(t, result, 0)
}

// TestReplayEnrichment_InvalidStageName verifies that unknown stage names
// return an error immediately.
func TestReplayEnrichment_InvalidStageName(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	_, err := eng.ReplayEnrichment(context.Background(), "default", []string{"bogus_stage"}, 50, true)
	if err == nil {
		t.Fatal("expected error for unknown stage name, got nil")
	}
}

// TestReplayEnrichment_StagesRunReflectsRequest verifies that StagesRun in the
// result matches the requested stages.
func TestReplayEnrichment_StagesRunReflectsRequest(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	requested := []string{"summary", "classification"}
	result, err := eng.ReplayEnrichment(context.Background(), "default", requested, 50, true)
	if err != nil {
		t.Fatalf("ReplayEnrichment: %v", err)
	}

	if len(result.StagesRun) != len(requested) {
		t.Fatalf("StagesRun length: got %d, want %d", len(result.StagesRun), len(requested))
	}
	for i, stage := range requested {
		if result.StagesRun[i] != stage {
			t.Errorf("StagesRun[%d] = %q, want %q", i, result.StagesRun[i], stage)
		}
	}
}

func TestGetEnrichmentCandidates_ReturnsOnlyMissingStages(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	needsResp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Content: "needs summary",
		Concept: "candidate needs summary",
	})
	if err != nil {
		t.Fatalf("Write(needs): %v", err)
	}
	needsID, err := storage.ParseULID(needsResp.ID)
	if err != nil {
		t.Fatalf("ParseULID(needs): %v", err)
	}
	ws := eng.store.ResolveVaultPrefix(vault)
	if err := eng.store.SetDigestFlag(ctx, ws, needsID, plugin.DigestEntities); err != nil {
		t.Fatalf("SetDigestFlag(needs entities): %v", err)
	}

	doneResp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Content: "already done",
		Concept: "candidate already enriched",
	})
	if err != nil {
		t.Fatalf("Write(done): %v", err)
	}
	doneID, err := storage.ParseULID(doneResp.ID)
	if err != nil {
		t.Fatalf("ParseULID(done): %v", err)
	}
	for _, flag := range []uint16{
		plugin.DigestEntities,
		plugin.DigestRelationships,
		plugin.DigestClassified,
		plugin.DigestSummarized,
	} {
		if err := eng.store.SetDigestFlag(ctx, ws, doneID, flag); err != nil {
			t.Fatalf("SetDigestFlag(done 0x%02x): %v", flag, err)
		}
	}

	candidates, stages, _, err := eng.GetEnrichmentCandidates(ctx, vault, nil, storage.ULID{}, 10)
	if err != nil {
		t.Fatalf("GetEnrichmentCandidates: %v", err)
	}
	if len(stages) != 4 {
		t.Fatalf("stage count: got %d, want 4", len(stages))
	}
	if len(candidates) != 1 {
		t.Fatalf("candidate count: got %d, want 1", len(candidates))
	}
	if candidates[0].ID != needsID {
		t.Fatalf("candidate id: got %s, want %s", candidates[0].ID, needsID)
	}
	wantMissing := []string{"relationships", "classification", "summary"}
	if fmt.Sprint(candidates[0].MissingStages) != fmt.Sprint(wantMissing) {
		t.Fatalf("missing stages: got %v, want %v", candidates[0].MissingStages, wantMissing)
	}
}

// TestGetEnrichmentCandidates_InlineEnrichedNotCandidate verifies that an engram
// written with caller-supplied summary, entity relationships, and type/classification
// (inline enrichment) has its per-stage digest flags set at write time, so it is NOT
// reported as an enrichment candidate. Regression test for #500.
func TestGetEnrichmentCandidates_InlineEnrichedNotCandidate(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:      vault,
		Content:    "the full content of this memory",
		Concept:    "inline enriched concept",
		MemoryType: uint8(storage.TypeFact),
		TypeLabel:  "fact",
		Summary:    "one-line summary",
		Entities: []mbp.InlineEntity{
			{Name: "Example Entity", Type: "concept"},
			{Name: "Other Entity", Type: "concept"},
		},
		EntityRelationships: []mbp.InlineEntityRelationship{
			{FromEntity: "Example Entity", ToEntity: "Other Entity", RelType: "relates_to", Weight: 0.9},
		},
	})
	if err != nil {
		t.Fatalf("Write(inline): %v", err)
	}
	id, err := storage.ParseULID(resp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}

	ws := eng.store.ResolveVaultPrefix(vault)
	flags, err := eng.store.GetDigestFlags(ctx, ws, plugin.ULID(id))
	if err != nil {
		t.Fatalf("GetDigestFlags: %v", err)
	}
	for _, f := range []struct {
		name string
		bit  uint16
	}{
		{"DigestEntities", plugin.DigestEntities},
		{"DigestRelationships", plugin.DigestRelationships},
		{"DigestClassified", plugin.DigestClassified},
		{"DigestSummarized", plugin.DigestSummarized},
	} {
		if flags&f.bit == 0 {
			t.Errorf("flag %s (0x%02x) not set after inline write; flags=0x%02x", f.name, f.bit, flags)
		}
	}

	candidates, _, _, err := eng.GetEnrichmentCandidates(ctx, vault, nil, storage.ULID{}, 10)
	if err != nil {
		t.Fatalf("GetEnrichmentCandidates: %v", err)
	}
	for _, c := range candidates {
		if c.ID == id {
			t.Fatalf("fully inline-enriched engram reported as candidate; missing_stages=%v, flags=0x%02x",
				c.MissingStages, c.DigestFlags)
		}
	}
}

// TestRememberBatch_InlineEnrichedSetsFlags verifies the batch write path sets
// per-stage digest flags for caller-supplied enrichment data. Regression for #500.
func TestRememberBatch_InlineEnrichedSetsFlags(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	resps, errs := eng.WriteBatch(ctx, []*mbp.WriteRequest{{
		Vault:      vault,
		Content:    "batch full content",
		Concept:    "batch inline enriched",
		MemoryType: uint8(storage.TypeFact),
		TypeLabel:  "fact",
		Summary:    "batch summary",
		Entities: []mbp.InlineEntity{
			{Name: "Batch Entity A", Type: "concept"},
			{Name: "Batch Entity B", Type: "concept"},
		},
		EntityRelationships: []mbp.InlineEntityRelationship{
			{FromEntity: "Batch Entity A", ToEntity: "Batch Entity B", RelType: "relates_to", Weight: 0.9},
		},
	}})
	if errs[0] != nil {
		t.Fatalf("WriteBatch: %v", errs[0])
	}
	id, err := storage.ParseULID(resps[0].ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}

	ws := eng.store.ResolveVaultPrefix(vault)
	flags, err := eng.store.GetDigestFlags(ctx, ws, plugin.ULID(id))
	if err != nil {
		t.Fatalf("GetDigestFlags: %v", err)
	}
	for _, f := range []struct {
		name string
		bit  uint16
	}{
		{"DigestEntities", plugin.DigestEntities},
		{"DigestRelationships", plugin.DigestRelationships},
		{"DigestClassified", plugin.DigestClassified},
		{"DigestSummarized", plugin.DigestSummarized},
	} {
		if flags&f.bit == 0 {
			t.Errorf("batch: flag %s (0x%02x) not set; flags=0x%02x", f.name, f.bit, flags)
		}
	}
}

func TestGetEnrichmentCandidates_CursorPaginates(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	// Write 6 engrams; mark the first 4 fully enriched, leave last 2 unenriched.
	ids := make([]storage.ULID, 6)
	for i := 0; i < 6; i++ {
		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   vault,
			Content: fmt.Sprintf("engram %d", i),
			Concept: fmt.Sprintf("concept %d", i),
		})
		if err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		id, err := storage.ParseULID(resp.ID)
		if err != nil {
			t.Fatalf("ParseULID %d: %v", i, err)
		}
		ids[i] = id
	}
	ws := eng.store.ResolveVaultPrefix(vault)
	allFlags := []uint16{plugin.DigestEntities, plugin.DigestRelationships, plugin.DigestClassified, plugin.DigestSummarized}
	for i := 0; i < 4; i++ {
		for _, flag := range allFlags {
			if err := eng.store.SetDigestFlag(ctx, ws, ids[i], flag); err != nil {
				t.Fatalf("SetDigestFlag(%d, 0x%02x): %v", i, flag, err)
			}
		}
	}

	// Determine storage scan order for the two unenriched engrams.
	// NewULID creates a fresh entropy source per call, so ULIDs generated
	// within the same millisecond may not be monotonically ordered relative
	// to write order. Sort by raw bytes (Pebble key order) to get the
	// expected pagination sequence.
	unenriched := []storage.ULID{ids[4], ids[5]}
	if storage.CompareULIDs(unenriched[0], unenriched[1]) > 0 {
		unenriched[0], unenriched[1] = unenriched[1], unenriched[0]
	}

	// Page 1: limit=1 should return the first unenriched engram in key order.
	candidates1, _, cursor1, err := eng.GetEnrichmentCandidates(ctx, vault, nil, storage.ULID{}, 1)
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(candidates1) != 1 {
		t.Fatalf("page1 count: got %d, want 1", len(candidates1))
	}
	if candidates1[0].ID != unenriched[0] {
		t.Errorf("page1 candidate: got %s, want %s", candidates1[0].ID, unenriched[0])
	}
	if cursor1 == (storage.ULID{}) {
		t.Error("page1: expected non-zero cursor")
	}

	// Page 2: continue from cursor1, should return the second unenriched engram.
	candidates2, _, cursor2, err := eng.GetEnrichmentCandidates(ctx, vault, nil, cursor1, 1)
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if len(candidates2) != 1 {
		t.Fatalf("page2 count: got %d, want 1", len(candidates2))
	}
	if candidates2[0].ID != unenriched[1] {
		t.Errorf("page2 candidate: got %s, want %s", candidates2[0].ID, unenriched[1])
	}

	// Page 3: exhausted — cursor2 should be zero.
	candidates3, _, cursor3, err := eng.GetEnrichmentCandidates(ctx, vault, nil, cursor2, 1)
	if err != nil {
		t.Fatalf("page3: %v", err)
	}
	if len(candidates3) != 0 {
		t.Fatalf("page3 count: got %d, want 0", len(candidates3))
	}
	if cursor3 != (storage.ULID{}) {
		t.Errorf("page3: expected zero cursor (exhausted), got %s", cursor3)
	}
}

func TestGetEnrichmentCandidates_SkipsEnrichedAtStart(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	// Write 3 engrams. First 2 fully enriched, last one not.
	ids := make([]storage.ULID, 3)
	for i := 0; i < 3; i++ {
		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   vault,
			Content: fmt.Sprintf("content %d", i),
			Concept: fmt.Sprintf("concept %d", i),
		})
		if err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		id, err := storage.ParseULID(resp.ID)
		if err != nil {
			t.Fatalf("ParseULID %d: %v", i, err)
		}
		ids[i] = id
	}
	ws := eng.store.ResolveVaultPrefix(vault)
	allFlags := []uint16{plugin.DigestEntities, plugin.DigestRelationships, plugin.DigestClassified, plugin.DigestSummarized}
	for _, flag := range allFlags {
		if err := eng.store.SetDigestFlag(ctx, ws, ids[0], flag); err != nil {
			t.Fatalf("SetDigestFlag(0): %v", err)
		}
		if err := eng.store.SetDigestFlag(ctx, ws, ids[1], flag); err != nil {
			t.Fatalf("SetDigestFlag(1): %v", err)
		}
	}

	// Without cursor fix, a limit=2 call would scan only ids[0] and ids[1],
	// both enriched, and return 0 candidates. With the fix it continues.
	candidates, _, cursor, err := eng.GetEnrichmentCandidates(ctx, vault, nil, storage.ULID{}, 2)
	if err != nil {
		t.Fatalf("GetEnrichmentCandidates: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates: got %d, want 1", len(candidates))
	}
	if candidates[0].ID != ids[2] {
		t.Errorf("candidate id: got %s, want %s", candidates[0].ID, ids[2])
	}
	// ids[2] was the last engram — cursor should be zero (exhausted).
	if cursor != (storage.ULID{}) {
		t.Errorf("cursor should be zero (exhausted), got %s", cursor)
	}
}

// TestReplayEnrichment_WritesBackToEngram verifies that ReplayEnrichment actually
// persists the Summary and KeyPoints returned by the enrich plugin into each engram.
func TestReplayEnrichment_WritesBackToEngram(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"
	ws := eng.store.ResolveVaultPrefix(vault)

	// Write 3 engrams without enrichment.
	concepts := []string{"alpha concept", "beta concept", "gamma concept"}
	ids := make([]storage.ULID, 0, len(concepts))
	for _, concept := range concepts {
		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   vault,
			Content: "content for " + concept,
			Concept: concept,
		})
		if err != nil {
			t.Fatalf("Write(%q): %v", concept, err)
		}
		id, err := storage.ParseULID(resp.ID)
		if err != nil {
			t.Fatalf("ParseULID(%q): %v", resp.ID, err)
		}
		ids = append(ids, id)
	}

	// Wire a mock that returns a concept-specific summary.
	mock := &mockEnrichPlugin{
		enrichFn: func(_ context.Context, e *storage.Engram) (*plugin.EnrichmentResult, error) {
			return &plugin.EnrichmentResult{
				Summary:   "mock summary for " + e.Concept,
				KeyPoints: []string{"kp1", "kp2"},
			}, nil
		},
	}
	eng.SetEnrichPlugin(mock)

	// Run replay enrichment (nil stages = all stages, dryRun=false).
	result, err := eng.ReplayEnrichment(ctx, vault, nil, 10, false)
	if err != nil {
		t.Fatalf("ReplayEnrichment: %v", err)
	}

	if result.Processed != 3 {
		t.Errorf("Processed: got %d, want 3", result.Processed)
	}
	if result.Skipped != 0 {
		t.Errorf("Skipped: got %d, want 0", result.Skipped)
	}
	if mock.calls != 3 {
		t.Errorf("mock.calls: got %d, want 3", mock.calls)
	}

	// Read each engram back and verify enrichment was persisted.
	for i, id := range ids {
		got, err := eng.store.GetEngram(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngram[%d]: %v", i, err)
		}
		want := "mock summary for " + concepts[i]
		if got.Summary != want {
			t.Errorf("engram[%d] Summary: got %q, want %q", i, got.Summary, want)
		}
		if len(got.KeyPoints) != 2 {
			t.Errorf("engram[%d] KeyPoints length: got %d, want 2", i, len(got.KeyPoints))
		}
	}
}

// TestRetryEnrich_WritesBackToEngram verifies that a single-engram enrichment
// via ReplayEnrichment (limit=1) persists the Summary field into the engram.
func TestRetryEnrich_WritesBackToEngram(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"
	ws := eng.store.ResolveVaultPrefix(vault)

	// Write one engram.
	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Content: "single engram content",
		Concept: "single concept",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	id, err := storage.ParseULID(resp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}

	// Wire the mock.
	mock := &mockEnrichPlugin{}
	eng.SetEnrichPlugin(mock)

	// ReplayEnrichment with limit=1 acts as a single-engram retry-enrich.
	_, err = eng.ReplayEnrichment(ctx, vault, nil, 1, false)
	if err != nil {
		t.Fatalf("ReplayEnrichment: %v", err)
	}

	// Read the engram back and verify Summary is populated.
	got, err := eng.store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	if got.Summary == "" {
		t.Error("expected Summary to be populated after enrichment, got empty string")
	}
	if mock.calls == 0 {
		t.Error("expected enrich plugin to be called at least once")
	}
}

func TestApplyEnrichment_PersistsExplicitOutput(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"
	ws := eng.store.ResolveVaultPrefix(vault)

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Content: "postgres is the primary database",
		Concept: "database note",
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
		t.Fatalf("GetEngram(before): %v", err)
	}

	result, err := eng.ApplyEnrichment(ctx, vault, &EnrichmentApplyRequest{
		ID:                resp.ID,
		ExpectedUpdatedAt: original.UpdatedAt,
		Summary:           "PostgreSQL is the primary system of record.",
		MemoryType:        "reference",
		TypeLabel:         "database_note",
		Entities: []EnrichmentApplyEntity{
			{Name: "PostgreSQL", Type: "database", Confidence: 0.95},
			{Name: "System of Record", Type: "concept", Confidence: 0.7},
		},
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "PostgreSQL", ToEntity: "System of Record", RelType: "is_a", Weight: 0.8},
		},
		StagesCompleted: []string{"summary", "classification", "entities", "relationships"},
		Source:          "test-agent",
	})
	if err != nil {
		t.Fatalf("ApplyEnrichment: %v", err)
	}
	if len(result.AppliedStages) != 4 {
		t.Fatalf("AppliedStages len: got %d, want 4", len(result.AppliedStages))
	}

	updated, err := eng.store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram(after): %v", err)
	}
	if updated.Summary != "PostgreSQL is the primary system of record." {
		t.Fatalf("Summary: got %q", updated.Summary)
	}
	if updated.TypeLabel != "database_note" {
		t.Fatalf("TypeLabel: got %q, want %q", updated.TypeLabel, "database_note")
	}
	if updated.MemoryType.String() != "reference" {
		t.Fatalf("MemoryType: got %q, want %q", updated.MemoryType.String(), "reference")
	}

	flags, err := eng.store.GetDigestFlags(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetDigestFlags: %v", err)
	}
	wantMask := uint16(plugin.DigestEntities | plugin.DigestRelationships | plugin.DigestClassified | plugin.DigestSummarized)
	if flags&wantMask != wantMask {
		t.Fatalf("digest flags: got 0x%02x, want mask 0x%02x", flags, wantMask)
	}

	entityRecord, err := eng.store.GetEntityRecord(ctx, ws, "PostgreSQL")
	if err != nil {
		t.Fatalf("GetEntityRecord: %v", err)
	}
	if entityRecord == nil || entityRecord.Source != "test-agent" {
		t.Fatalf("entity record: got %+v", entityRecord)
	}

	var relationships []storage.RelationshipRecord
	if err := eng.store.ScanEngramRelationships(ctx, ws, id, func(record storage.RelationshipRecord) error {
		relationships = append(relationships, record)
		return nil
	}); err != nil {
		t.Fatalf("ScanEngramRelationships: %v", err)
	}
	if len(relationships) != 1 {
		t.Fatalf("relationship count: got %d, want 1", len(relationships))
	}
	if relationships[0].Source != "test-agent" {
		t.Fatalf("relationship source: got %q, want %q", relationships[0].Source, "test-agent")
	}
}

func TestApplyEnrichment_ExplicitStagesAndRepeatedLinks(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	eng.SetEnrichPlugin(&summaryOnlyPlugin{})
	const vault = "default"
	ws := eng.store.ResolveVaultPrefix(vault)
	id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{Concept: "service", Content: "app uses database"})
	if err != nil {
		t.Fatal(err)
	}
	before, err := eng.GetEngram(ctx, vault, id)
	if err != nil {
		t.Fatal(err)
	}
	req := &EnrichmentApplyRequest{ID: id.String(), ExpectedUpdatedAt: before.UpdatedAt, Entities: []EnrichmentApplyEntity{}}
	if _, err := eng.ApplyEnrichment(ctx, vault, req); err == nil {
		t.Fatal("accepted empty input without a completed stage")
	}
	req.StagesCompleted = []string{"summary", "entities", "summary"}
	empty, err := eng.ApplyEnrichment(ctx, vault, req)
	if err != nil || empty.DigestFlags != plugin.DigestEntities|plugin.DigestSummarized || !slices.Equal(empty.AppliedStages, []string{"entities", "summary"}) || !empty.UpdatedAt.After(before.UpdatedAt) {
		t.Fatalf("explicit empty completion = %+v, err=%v", empty, err)
	}
	prevUpdatedAt := empty.UpdatedAt
	req.ExpectedUpdatedAt = prevUpdatedAt
	req.StagesCompleted = nil
	req.Entities = []EnrichmentApplyEntity{{Name: "app"}, {Name: "database", Type: "tool"}}
	for _, tc := range []struct{ source, entityType, wantSource string }{
		{"", "project", "mcp_agent"},
		{"editor", "service", "editor"},
	} {
		req.Source = tc.source
		req.Entities[0].Type = tc.entityType
		applied, err := eng.ApplyEnrichment(ctx, vault, req)
		if err != nil || !slices.Equal(applied.AppliedStages, []string{"entities"}) || !applied.UpdatedAt.After(prevUpdatedAt) {
			t.Fatalf("graph update = %+v, err=%v", applied, err)
		}
		prevUpdatedAt = applied.UpdatedAt
		req.ExpectedUpdatedAt = prevUpdatedAt
		record, err := eng.store.GetEntityRecord(ctx, ws, "app")
		if err != nil || record == nil || record.Type != tc.entityType || record.Source != tc.wantSource || record.MentionCount != 1 {
			t.Fatalf("updated entity = %+v, err=%v", record, err)
		}
	}
	var pairs []int
	err = eng.store.ScanEntityClusters(ctx, ws, 1, func(_, _ string, n int) error {
		pairs = append(pairs, n)
		return nil
	})
	if err != nil || !slices.Equal(pairs, []int{1}) {
		t.Errorf("pair counts = %v, err=%v", pairs, err)
	}
}

func TestApplyEnrichment_ValidatesBeforeWriting(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")
	id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{Concept: "app", Summary: "original"})
	if err != nil {
		t.Fatal(err)
	}
	original, err := eng.GetEngram(ctx, "default", id)
	if err != nil {
		t.Fatal(err)
	}
	req := &EnrichmentApplyRequest{
		ID: id.String(), ExpectedUpdatedAt: original.UpdatedAt, Summary: "updated",
		Entities:      []EnrichmentApplyEntity{{Name: "app", Type: "project"}},
		Relationships: []EnrichmentApplyRelationship{{FromEntity: "app"}},
	}
	if _, err := eng.ApplyEnrichment(ctx, "default", req); err == nil {
		t.Fatal("accepted incomplete relationship")
	}
	got, err := eng.GetEngram(ctx, "default", id)
	if err != nil || got.Summary != "original" || !got.UpdatedAt.Equal(original.UpdatedAt) {
		t.Errorf("invalid input changed summary or timestamp: %+v, err=%v", got, err)
	}
	entity, err := eng.store.GetEntityRecord(ctx, ws, "app")
	if err != nil || entity != nil {
		t.Errorf("invalid input wrote an entity: %+v, err=%v", entity, err)
	}
}

func TestApplyEnrichment_ConflictOnUpdatedAtMismatch(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Content: "conflict target",
		Concept: "conflict target",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	id, err := storage.ParseULID(resp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	current, err := eng.GetEngram(ctx, vault, id)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	_, err = eng.ApplyEnrichment(ctx, vault, &EnrichmentApplyRequest{
		ID:                resp.ID,
		ExpectedUpdatedAt: current.UpdatedAt.Add(-time.Second),
		Summary:           "stale summary",
	})
	if !errors.Is(err, ErrEnrichmentConflict) {
		t.Fatalf("ApplyEnrichment error: got %v, want ErrEnrichmentConflict (current=%s)", err, current.UpdatedAt.UTC().Format(time.RFC3339Nano))
	}
}

// TestReplayEnrichment_FailedCount verifies that when the enrich plugin returns
// an error for some engrams, they are counted as Failed (not silently skipped).
func TestReplayEnrichment_FailedCount(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	writeTestEngrams(t, ctx, eng, "default", 3)

	// Mock that fails on the 2nd call.
	callCount := 0
	mock := &mockEnrichPlugin{
		enrichFn: func(_ context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			callCount++
			if callCount == 2 {
				return &plugin.EnrichmentResult{Summary: "partial summary"}, fmt.Errorf("classification failed")
			}
			return &plugin.EnrichmentResult{
				Summary:   "mock summary",
				KeyPoints: []string{"kp1"},
			}, nil
		},
	}
	eng.SetEnrichPlugin(mock)

	result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("ReplayEnrichment: %v", err)
	}

	if result.Processed != 2 {
		t.Errorf("Processed: got %d, want 2", result.Processed)
	}
	if result.Skipped != 0 {
		t.Errorf("Skipped: got %d, want 0", result.Skipped)
	}
	if result.Failed != 1 {
		t.Errorf("Failed: got %d, want 1", result.Failed)
	}
	if result.Remaining != 0 {
		t.Errorf("Remaining: got %d, want 0", result.Remaining)
	}
	assertResultInvariant(t, result, 3)
	summaries, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 50, false)
	if err != nil || summaries.Skipped != 3 || callCount != 3 {
		t.Errorf("replaying saved summaries: %+v, calls=%d, err=%v", summaries, callCount, err)
	}
}

// TestReplayEnrichment_ContextCancellation verifies that when the context is
// cancelled mid-loop, the remaining engrams are counted as Remaining (not processed or failed).
func TestReplayEnrichment_ContextCancellation(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	writeTestEngrams(t, ctx, eng, "default", 5)

	replayCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Cancel the context after 2 successful enrichments.
	callCount := 0
	mock := &mockEnrichPlugin{
		enrichFn: func(_ context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			callCount++
			if callCount == 2 {
				cancel()
			}
			return &plugin.EnrichmentResult{
				Summary:   "mock summary",
				KeyPoints: []string{"kp1"},
			}, nil
		},
	}
	eng.SetEnrichPlugin(mock)

	result, err := eng.ReplayEnrichment(replayCtx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("ReplayEnrichment should not return an error on context cancellation, got: %v", err)
	}

	if result.Processed != 2 {
		t.Errorf("Processed: got %d, want 2", result.Processed)
	}
	if result.Skipped != 0 {
		t.Errorf("Skipped: got %d, want 0", result.Skipped)
	}
	if result.Failed != 0 {
		t.Errorf("Failed: got %d, want 0", result.Failed)
	}
	if result.Remaining != 3 {
		t.Errorf("Remaining: got %d, want 3", result.Remaining)
	}
	assertResultInvariant(t, result, 5)
}

// TestReplayEnrichment_NothingToEnrich_CountedAsSkipped verifies that when the
// enrich plugin returns ErrNothingToEnrich (wrapped), the engram is counted as
// Skipped (not Failed).
func TestReplayEnrichment_NothingToEnrich_CountedAsSkipped(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	writeTestEngrams(t, ctx, eng, "default", 3)

	// Mock: engrams 1 and 3 succeed, engram 2 returns a wrapped ErrNothingToEnrich.
	callCount := 0
	mock := &mockEnrichPlugin{
		enrichFn: func(_ context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			callCount++
			if callCount == 2 {
				return nil, fmt.Errorf("inline data covers all stages: %w", enrich.ErrNothingToEnrich)
			}
			return &plugin.EnrichmentResult{
				Summary:   "mock summary",
				KeyPoints: []string{"kp1"},
			}, nil
		},
	}
	eng.SetEnrichPlugin(mock)

	result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("ReplayEnrichment: %v", err)
	}

	if result.Processed != 2 {
		t.Errorf("Processed: got %d, want 2", result.Processed)
	}
	if result.Skipped != 1 {
		t.Errorf("Skipped: got %d, want 1", result.Skipped)
	}
	if result.Failed != 0 {
		t.Errorf("Failed: got %d, want 0", result.Failed)
	}
	if result.Remaining != 0 {
		t.Errorf("Remaining: got %d, want 0", result.Remaining)
	}
	assertResultInvariant(t, result, 3)
}

// TestGetEnrichmentCandidates_AdaptiveBatch verifies that GetEnrichmentCandidates
// finds unenriched engrams that appear after a run of fully-enriched ones,
// exercising the "skip enriched, find unenriched at end" behavior of the
// adaptive batch loop.
func TestGetEnrichmentCandidates_AdaptiveBatch(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	const vault = "default"

	// Write 25 fully enriched + 1 unenriched at the end.
	enrichedCount := 25
	ids := make([]storage.ULID, enrichedCount+1)
	for i := 0; i <= enrichedCount; i++ {
		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   vault,
			Content: fmt.Sprintf("content %d", i),
			Concept: fmt.Sprintf("concept %d", i),
		})
		if err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		id, err := storage.ParseULID(resp.ID)
		if err != nil {
			t.Fatalf("ParseULID %d: %v", i, err)
		}
		ids[i] = id
	}
	ws := eng.store.ResolveVaultPrefix(vault)
	allFlags := []uint16{plugin.DigestEntities, plugin.DigestRelationships, plugin.DigestClassified, plugin.DigestSummarized}
	for i := 0; i < enrichedCount; i++ {
		for _, flag := range allFlags {
			if err := eng.store.SetDigestFlag(ctx, ws, ids[i], flag); err != nil {
				t.Fatalf("SetDigestFlag(%d): %v", i, err)
			}
		}
	}

	// The unenriched engram is ids[enrichedCount].
	// With limit=5, batchSize starts at max(50, 20)=50, which covers all 26 engrams.
	// All 25 enriched ones are skipped, and the 1 unenriched is found.
	candidates, _, _, err := eng.GetEnrichmentCandidates(ctx, vault, nil, storage.ULID{}, 5)
	if err != nil {
		t.Fatalf("GetEnrichmentCandidates: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates count: got %d, want 1", len(candidates))
	}
	if candidates[0].ID != ids[enrichedCount] {
		t.Errorf("candidate: got %s, want %s", candidates[0].ID, ids[enrichedCount])
	}
}

// TestReplayEnrichment_ContextAlreadyExpired verifies that when the context is
// already cancelled before the loop starts, all engrams are counted as Remaining.
func TestReplayEnrichment_ContextAlreadyExpired(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()

	ctx := context.Background()
	writeTestEngrams(t, ctx, eng, "default", 3)

	expiredCtx, cancel := context.WithCancel(ctx)
	cancel() // Cancel immediately so the context is already expired.

	mock := &mockEnrichPlugin{}
	eng.SetEnrichPlugin(mock)

	result, err := eng.ReplayEnrichment(expiredCtx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("ReplayEnrichment should not return an error on expired context, got: %v", err)
	}

	if result.Processed != 0 {
		t.Errorf("Processed: got %d, want 0", result.Processed)
	}
	if result.Skipped != 0 {
		t.Errorf("Skipped: got %d, want 0", result.Skipped)
	}
	if result.Failed != 0 {
		t.Errorf("Failed: got %d, want 0", result.Failed)
	}
	if result.Remaining != 3 {
		t.Errorf("Remaining: got %d, want 3", result.Remaining)
	}
	assertResultInvariant(t, result, 3)
}

// TestReplayEnrichment_SkipsAfterMaxFailures verifies that an engram which has
// failed maxReplayFails consecutive times is silently skipped on the next call.
func TestReplayEnrichment_SkipsAfterMaxFailures(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	writeTestEngrams(t, ctx, eng, "default", 1)

	errBoom := errors.New("LLM boom")
	calls := 0
	mock := &mockEnrichPlugin{
		enrichFn: func(_ context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			calls++
			return nil, errBoom
		},
	}
	eng.SetEnrichPlugin(mock)

	// First maxReplayFails calls should each attempt enrichment and record a failure.
	for i := 0; i < maxReplayFails; i++ {
		result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i+1, err)
		}
		if result.Failed != 1 {
			t.Errorf("call %d: want Failed=1, got %d", i+1, result.Failed)
		}
	}
	if calls != maxReplayFails {
		t.Errorf("want %d Enrich calls, got %d", maxReplayFails, calls)
	}

	// Next call: engram has hit the threshold — must be skipped, not attempted again.
	callsBefore := calls
	result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("post-threshold call: unexpected error: %v", err)
	}
	if calls != callsBefore {
		t.Errorf("Enrich should not be called after threshold; got %d extra calls", calls-callsBefore)
	}
	if result.Skipped != 1 {
		t.Errorf("post-threshold: want Skipped=1, got %d", result.Skipped)
	}
	if result.Failed != 0 {
		t.Errorf("post-threshold: want Failed=0, got %d", result.Failed)
	}
}

// TestReplayEnrichment_FailCountResetOnSuccess verifies that a successful enrichment
// run clears the failure counter so the engram is attempted again next time.
func TestReplayEnrichment_FailCountResetOnSuccess(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	writeTestEngrams(t, ctx, eng, "default", 1)

	shouldFail := true
	mock := &mockEnrichPlugin{
		enrichFn: func(_ context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			if shouldFail {
				return nil, errors.New("temporary failure")
			}
			return &plugin.EnrichmentResult{Summary: "ok", KeyPoints: []string{"k"}}, nil
		},
	}
	eng.SetEnrichPlugin(mock)

	// Fail once to set fail count to 1.
	result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Failed != 1 {
		t.Errorf("want Failed=1, got %d", result.Failed)
	}

	// Now succeed — should clear the failure counter.
	shouldFail = false
	result, err = eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("unexpected error after success: %v", err)
	}
	if result.Processed != 1 {
		t.Errorf("want Processed=1, got %d", result.Processed)
	}

	// The engram now has all digest flags set, so further calls skip it as done.
	_ = result
}

// TestReplayEnrichment_PerEngramTimeout verifies that SetReplayEnrichTimeout
// causes Enrich to receive a context that has a deadline.
func TestReplayEnrichment_PerEngramTimeout(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	writeTestEngrams(t, ctx, eng, "default", 1)

	var deadlineSet bool
	mock := &mockEnrichPlugin{
		enrichFn: func(enrichCtx context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			dl, ok := enrichCtx.Deadline()
			deadlineSet = ok && !dl.IsZero()
			return &plugin.EnrichmentResult{Summary: "ok", KeyPoints: []string{"k"}}, nil
		},
	}
	eng.SetEnrichPlugin(mock)
	eng.SetReplayEnrichTimeout(30 * time.Second)

	result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Processed != 1 {
		t.Errorf("want Processed=1, got %d", result.Processed)
	}
	if !deadlineSet {
		t.Error("expected per-engram context to have a deadline when SetReplayEnrichTimeout > 0")
	}
}

// TestReplayEnrichment_TimeoutFires verifies that when the per-engram timeout
// expires before Enrich returns, the error is counted as a failure (not silently
// swallowed) and the context deadline exceeded error propagates correctly.
func TestReplayEnrichment_TimeoutFires(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	writeTestEngrams(t, ctx, eng, "default", 1)

	mock := &mockEnrichPlugin{
		enrichFn: func(enrichCtx context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			// Block until the per-engram context is cancelled.
			<-enrichCtx.Done()
			return nil, enrichCtx.Err()
		},
	}
	eng.SetEnrichPlugin(mock)
	eng.SetReplayEnrichTimeout(10 * time.Millisecond) // fire immediately

	result, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Failed != 1 {
		t.Errorf("want Failed=1 after timeout, got %d", result.Failed)
	}
	if result.Processed != 0 {
		t.Errorf("want Processed=0 after timeout, got %d", result.Processed)
	}
}

// TestReplayEnrichment_ResetFailCount verifies that ResetReplayFailCount clears
// the failure counter, allowing a previously-skipped engram to be retried.
func TestReplayEnrichment_ResetFailCount(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	writeTestEngrams(t, ctx, eng, "default", 1)

	// Fail enough times to trip the circuit breaker.
	calls := 0
	mock := &mockEnrichPlugin{
		enrichFn: func(_ context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			calls++
			return nil, errors.New("permanent failure")
		},
	}
	eng.SetEnrichPlugin(mock)

	for i := 0; i < maxReplayFails; i++ {
		eng.ReplayEnrichment(ctx, "default", nil, 50, false) //nolint:errcheck
	}

	// Confirm the engram is now skipped.
	callsBefore := calls
	result, _ := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if calls != callsBefore {
		t.Fatalf("engram should be skipped after threshold, got extra call")
	}
	if result.Skipped != 1 {
		t.Errorf("want Skipped=1 before reset, got %d", result.Skipped)
	}

	// Reset the counter — the engram must be attempted again.
	ids, err := eng.store.ListByState(ctx, eng.store.ResolveVaultPrefix("default"), storage.StateActive, 10)
	if err != nil || len(ids) == 0 {
		t.Fatalf("could not list engrams: %v", err)
	}
	eng.ResetReplayFailCount(ids[0])

	callsBefore = calls
	result, _ = eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if calls == callsBefore {
		t.Error("expected Enrich to be called again after ResetReplayFailCount")
	}
	if result.Failed != 1 {
		t.Errorf("want Failed=1 after reset (still failing), got %d", result.Failed)
	}
}

type summaryOnlyPlugin struct{ mockEnrichPlugin }

func (*summaryOnlyPlugin) EnabledStages() []string { return []string{"summary"} }

func TestReplayEnrichment_SkipsDisabledStages(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	writeTestEngrams(t, ctx, eng, "default", 2)
	mock := &summaryOnlyPlugin{}
	eng.SetEnrichPlugin(mock)
	first, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatal(err)
	}
	if first.Processed != 2 || len(first.StagesRun) != 1 || first.StagesRun[0] != "summary" {
		t.Errorf("summary-only replay = %+v", first)
	}
	for _, dry := range []bool{true, false} {
		res, err := eng.ReplayEnrichment(ctx, "default", nil, 50, dry)
		if err != nil {
			t.Fatal(err)
		}
		if res.Skipped != 2 || mock.calls != 2 {
			t.Errorf("dry=%v: second replay = %+v, provider calls = %d", dry, res, mock.calls)
		}
	}
	if _, err := eng.ReplayEnrichment(ctx, "default", []string{"entities"}, 50, false); err == nil {
		t.Error("expected error for a disabled stage")
	}
}

func TestReplayEnrichment_SkipsExpiredEngramsAndCandidates(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")

	if _, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		State:      storage.StateActive,
		Concept:    "expired",
		Content:    "past valid until",
		ValidUntil: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	liveID, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "live",
		Content: "still valid",
	})
	if err != nil {
		t.Fatal(err)
	}

	cands, _, _, err := eng.GetEnrichmentCandidates(ctx, "default", nil, storage.ULID{}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].ID != liveID {
		t.Fatalf("candidates = %+v, want only live %s", cands, liveID)
	}

	mock := &mockEnrichPlugin{}
	eng.SetEnrichPlugin(mock)
	res, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Processed != 1 || res.Skipped != 1 || mock.calls != 1 {
		t.Fatalf("replay with expired = %+v (calls=%d), want Processed=1 Skipped=1 calls=1", res, mock.calls)
	}
}

func TestReplayEnrichment_PausedOrTransientProviderDoesNotIncrementFailCount(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	writeTestEngrams(t, ctx, eng, "default", 2)

	pausedErr := &provider.StateError{Name: "enrich-openai", State: provider.StatePausedOperatorAction, StatusCode: 402, Reason: "billing"}
	var failMode string
	failMode = "paused"
	mock := &mockEnrichPlugin{
		enrichFn: func(_ context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			switch failMode {
			case "paused":
				return nil, pausedErr
			case "transient":
				return nil, &plugin.ProviderError{Provider: "openai", StatusCode: 503, Retryable: true}
			default:
				return &plugin.EnrichmentResult{Summary: "recovered", KeyPoints: []string{"ok"}}, nil
			}
		},
	}
	eng.SetEnrichPlugin(mock)

	for i := 0; i < maxReplayFails+2; i++ {
		res, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 50, false)
		if err != nil {
			t.Fatalf("paused replay %d: %v", i, err)
		}
		if res.Remaining != 2 || res.Failed != 0 {
			t.Fatalf("paused replay %d = %+v, want Remaining=2 Failed=0", i, res)
		}
	}

	failMode = "transient"
	for i := 0; i < maxReplayFails+2; i++ {
		res, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 50, false)
		if err != nil {
			t.Fatalf("transient replay %d: %v", i, err)
		}
		if res.Failed != 2 || res.Skipped != 0 {
			t.Fatalf("transient replay %d = %+v, want Failed=2 Skipped=0", i, res)
		}
	}

	failMode = "ok"
	res, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 50, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Processed != 2 || res.Skipped != 0 {
		t.Fatalf("recovery replay = %+v, want Processed=2 Skipped=0 (provider outage must not exhaust per-engram fail counts)", res)
	}
}

func TestReplayEnrichment_ConcurrentTrashDuringEnrichLeavesZeroOrphans(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")
	id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "race target",
		Content: "Alpha calls Beta",
	})
	if err != nil {
		t.Fatal(err)
	}

	mock := &mockEnrichPlugin{
		enrichFn: func(ctx context.Context, _ *storage.Engram) (*plugin.EnrichmentResult, error) {
			if err := eng.store.SoftDelete(ctx, ws, id); err != nil {
				t.Errorf("SoftDelete: %v", err)
			}
			return &plugin.EnrichmentResult{
				Summary: "should not land",
				Entities: []plugin.ExtractedEntity{
					{Name: "Alpha", Type: "service", Confidence: 0.9},
					{Name: "Beta", Type: "service", Confidence: 0.9},
				},
				Relationships: []plugin.ExtractedRelation{
					{FromEntity: "Alpha", ToEntity: "Beta", RelType: "uses", Weight: 0.8},
				},
			}, nil
		},
	}
	eng.SetEnrichPlugin(mock)

	res, err := eng.ReplayEnrichment(ctx, "default", nil, 50, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 || res.Processed != 0 || res.Failed != 0 {
		t.Fatalf("replay after concurrent trash = %+v, want Skipped=1", res)
	}
	if rec, err := eng.store.GetEntityRecord(ctx, ws, "Alpha"); err != nil || rec != nil {
		t.Fatalf("orphan entity leaked after concurrent trash: rec=%+v err=%v", rec, err)
	}
}

func TestApplyEnrichment_RejectsTrashedEngram(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")
	id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "trash me",
		Content: "content",
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := eng.GetEngram(ctx, "default", id)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.store.SoftDelete(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	_, err = eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:                id.String(),
		ExpectedUpdatedAt: before.UpdatedAt,
		Summary:           "orphan summary",
		StagesCompleted:   []string{"summary", "entities"},
	})
	if !errors.Is(err, plugin.ErrEnrichmentSupersededDeleted) {
		t.Fatalf("ApplyEnrichment on trashed engram err = %v, want ErrEnrichmentSupersededDeleted", err)
	}
	flags, err := eng.store.GetDigestFlags(ctx, ws, id)
	if err == nil && flags != 0 {
		t.Fatalf("trashed engram acquired digest flags %#x", flags)
	}
}

func TestReplayEnrichment_StageAndInputHashScopedFailureCounts(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")
	id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "stage scoped replay",
		Content: "some content",
	})
	if err != nil {
		t.Fatal(err)
	}

	var entityCalls, summaryCalls int
	mock := &stageAwareMockEnrich{
		fn: func(_ context.Context, _ *storage.Engram, stages plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
			if stages&plugin.DigestEntities != 0 {
				entityCalls++
				return nil, &plugin.StageError{
					Stage: plugin.DigestEntities,
					Err:   &plugin.ProviderError{Provider: "openai", StatusCode: 413},
				}
			}
			if stages&plugin.DigestSummarized != 0 {
				summaryCalls++
				return &plugin.EnrichmentResult{Summary: "good summary", KeyPoints: []string{"k1"}}, nil
			}
			return nil, plugin.ErrNothingToEnrich
		},
	}
	eng.SetEnrichPlugin(mock)

	for i := 0; i < maxReplayFails; i++ {
		res, err := eng.ReplayEnrichment(ctx, "default", []string{"entities"}, 10, false)
		if err != nil {
			t.Fatalf("entities replay %d: %v", i, err)
		}
		if res.Failed != 1 {
			t.Fatalf("entities replay %d = %+v, want Failed=1", i, res)
		}
	}

	resSkip, err := eng.ReplayEnrichment(ctx, "default", []string{"entities"}, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if resSkip.Skipped != 1 || entityCalls != maxReplayFails {
		t.Fatalf("4th entities replay = %+v (calls=%d), want skipped at %d", resSkip, entityCalls, maxReplayFails)
	}

	resSum, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if resSum.Processed != 1 || summaryCalls != 1 {
		t.Fatalf("summary-only replay after 3 entity 413s = %+v (summaryCalls=%d), want Processed=1 calls=1", resSum, summaryCalls)
	}

	cur, err := eng.GetEngram(ctx, "default", id)
	if err != nil {
		t.Fatal(err)
	}
	cur.Concept = "updated concept"
	cur.UpdatedAt = cur.UpdatedAt.Add(time.Second)
	if err := eng.store.(*v2bridge.Store).EditInput(ctx, ws, cur); err != nil {
		t.Fatal(err)
	}

	resEdited, err := eng.ReplayEnrichment(ctx, "default", []string{"entities"}, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if resEdited.Failed != 1 || entityCalls != maxReplayFails+1 {
		t.Fatalf("entities replay after Concept edit = %+v (calls=%d), want retried", resEdited, entityCalls)
	}
}

type stageAwareMockEnrich struct {
	fn func(context.Context, *storage.Engram, plugin.EnrichmentStages) (*plugin.EnrichmentResult, error)
}

func (m *stageAwareMockEnrich) Name() string                                    { return "mock-stage-enrich" }
func (m *stageAwareMockEnrich) Tier() plugin.PluginTier                         { return plugin.TierEnrich }
func (m *stageAwareMockEnrich) Init(context.Context, plugin.PluginConfig) error { return nil }
func (m *stageAwareMockEnrich) Close() error                                    { return nil }
func (m *stageAwareMockEnrich) Enrich(ctx context.Context, eng *storage.Engram, stages plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	return m.fn(ctx, eng, stages)
}

func TestReplayEnrichment_RelationshipsFirstDoesNotCompleteBeforeEntitiesExist(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")
	id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "graph",
		Content: "Alpha connects to Beta",
	})
	if err != nil {
		t.Fatal(err)
	}

	var calls []plugin.EnrichmentStages
	mock := &stageAwareMockEnrich{
		fn: func(ctx context.Context, _ *storage.Engram, stages plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
			calls = append(calls, stages)
			res := &plugin.EnrichmentResult{}
			if stages&plugin.DigestEntities != 0 {
				res.Entities = []plugin.ExtractedEntity{
					{Name: "Alpha", Type: "service", Confidence: 0.9},
					{Name: "Beta", Type: "database", Confidence: 0.9},
				}
			}
			if stages&plugin.DigestRelationships != 0 {
				committed, ok := plugin.CommittedEntitiesFromContext(ctx)
				if ok && len(committed) >= 2 {
					res.Relationships = []plugin.ExtractedRelation{
						{FromEntity: "Alpha", ToEntity: "Beta", RelType: "connects_to", Weight: 0.9},
					}
				} else {
					res.Relationships = []plugin.ExtractedRelation{}
				}
			}
			return res, nil
		},
	}
	eng.SetEnrichPlugin(mock)

	r1, err := eng.ReplayEnrichment(ctx, "default", []string{"relationships"}, 10, false)
	if err != nil {
		t.Fatalf("relationships-first replay: %v", err)
	}
	if len(calls) != 0 || r1.Processed != 0 || r1.Skipped != 1 {
		t.Fatalf("relationships before entities: res=%+v calls=%v, want 0 calls and Skipped=1", r1, calls)
	}
	flags, _ := eng.store.GetDigestFlags(ctx, ws, id)
	if flags&plugin.DigestRelationships != 0 {
		t.Fatalf("DigestRelationships wrongly marked complete before entities ran: flags=%#x", flags)
	}

	r2, err := eng.ReplayEnrichment(ctx, "default", []string{"entities"}, 10, false)
	if err != nil || r2.Processed != 1 {
		t.Fatalf("entities replay = (%+v, %v), want Processed=1", r2, err)
	}

	r3, err := eng.ReplayEnrichment(ctx, "default", []string{"relationships"}, 10, false)
	if err != nil || r3.Processed != 1 {
		t.Fatalf("relationships after entities = (%+v, %v), want Processed=1", r3, err)
	}
	var rels []storage.RelationshipRecord
	_ = eng.store.ScanEngramRelationships(ctx, ws, id, func(r storage.RelationshipRecord) error {
		rels = append(rels, r)
		return nil
	})
	if len(rels) != 1 || rels[0].FromEntity != "Alpha" || rels[0].ToEntity != "Beta" {
		t.Fatalf("relationships after entities+relationships replay = %+v, want Alpha->Beta", rels)
	}
}

func TestReplayEnrichment_Joined413And401Or429PrioritizesOutage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		secondErr error
		wantStop  bool
	}{
		{
			name:      "413 plus 401 stops replay early",
			secondErr: &plugin.ProviderError{Provider: "openai", StatusCode: 401},
			wantStop:  true,
		},
		{
			name:      "413 plus 429 leaves engram eligible",
			secondErr: &plugin.ProviderError{Provider: "openai", StatusCode: 429, Retryable: true},
			wantStop:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, cleanup := testEnv(t)
			defer cleanup()
			ctx := t.Context()
			writeTestEngrams(t, ctx, eng, "default", 2)

			outageActive := true
			mock := &stageAwareMockEnrich{
				fn: func(_ context.Context, _ *storage.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
					if outageActive {
						return nil, errors.Join(
							&plugin.StageError{Stage: plugin.DigestEntities, Err: &plugin.ProviderError{Provider: "openai", StatusCode: 413}},
							&plugin.StageError{Stage: plugin.DigestClassified, Err: tc.secondErr},
						)
					}
					return &plugin.EnrichmentResult{
						Summary:       "ok",
						MemoryType:    "fact",
						TypeLabel:     "note",
						Entities:      []plugin.ExtractedEntity{},
						Relationships: []plugin.ExtractedRelation{},
					}, nil
				},
			}
			eng.SetEnrichPlugin(mock)

			for i := 0; i < maxReplayFails+1; i++ {
				res, err := eng.ReplayEnrichment(ctx, "default", nil, 10, false)
				if err != nil {
					t.Fatalf("run %d: %v", i, err)
				}
				if tc.wantStop && res.Remaining != 2 {
					t.Fatalf("run %d with 413+401: Remaining=%d, want 2 (stopped early)", i, res.Remaining)
				}
			}

			outageActive = false
			res, err := eng.ReplayEnrichment(ctx, "default", nil, 10, false)
			if err != nil {
				t.Fatal(err)
			}
			if res.Processed != 2 || res.Skipped != 0 {
				t.Fatalf("recovery after 413+outage = %+v, want Processed=2 Skipped=0", res)
			}
		})
	}
}

func TestApplyEnrichment_SkippedRelationshipsNotReportedAsApplied(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")
	id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "links",
		Content: "content",
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := eng.GetEngram(ctx, "default", id)
	if err != nil {
		t.Fatal(err)
	}

	res, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:                id.String(),
		ExpectedUpdatedAt: before.UpdatedAt,
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "GhostA", ToEntity: "GhostB", RelType: "uses", Weight: 0.9},
		},
	})
	if err != nil {
		t.Fatalf("ApplyEnrichment: %v", err)
	}
	if slices.Contains(res.AppliedStages, "relationships") {
		t.Fatalf("skipped-only relationships reported as applied: %+v", res)
	}
	if res.AppliedRelationships != 0 || res.SkippedRelationships != 1 {
		t.Fatalf("skipped-only relationship counts = (applied=%d skipped=%d), want (0, 1)", res.AppliedRelationships, res.SkippedRelationships)
	}
	if res.DigestFlags&plugin.DigestRelationships != 0 {
		t.Fatalf("DigestRelationships flag set despite 0 links applied: flags=%#x", res.DigestFlags)
	}

	mixed, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
		ID:                id.String(),
		ExpectedUpdatedAt: res.UpdatedAt,
		Entities: []EnrichmentApplyEntity{
			{Name: "RealA", Type: "service", Confidence: 0.9},
			{Name: "RealB", Type: "database", Confidence: 0.9},
		},
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "RealA", ToEntity: "RealB", RelType: "uses", Weight: 0.9},
			{FromEntity: "RealA", ToEntity: "GhostB", RelType: "uses", Weight: 0.5},
		},
	})
	if err != nil {
		t.Fatalf("mixed ApplyEnrichment: %v", err)
	}
	if !slices.Contains(mixed.AppliedStages, "relationships") || mixed.AppliedRelationships != 1 || mixed.SkippedRelationships != 1 {
		t.Fatalf("mixed ApplyEnrichment = %+v, want relationships stage with applied=1 skipped=1", mixed)
	}
}

func TestReplayEnrichment_RelationshipsCompletesWhenEntitiesCompletedEmpty(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")
	id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		State:   storage.StateActive,
		Concept: "plain note",
		Content: "no named entities here",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.store.ApplyEnrichmentAtomicWithOutcome(ctx, ws, id, storage.EnrichmentBundle{
		ApplyEntities: true,
		Entities:      []storage.EntityRecord{},
		Source:        "plugin:enrich",
		RequireLive:   true,
	}); err != nil {
		t.Fatal(err)
	}

	var calls int
	eng.SetEnrichPlugin(&stageAwareMockEnrich{
		fn: func(ctx context.Context, _ *storage.Engram, stages plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
			calls++
			committed, ok := plugin.CommittedEntitiesFromContext(ctx)
			if !ok || len(committed) != 0 {
				t.Errorf("committed entities = (%v, ok=%v), want empty slice with ok=true", committed, ok)
			}
			if stages != plugin.DigestRelationships {
				t.Errorf("stages = %#x, want DigestRelationships", stages)
			}
			return &plugin.EnrichmentResult{Relationships: []plugin.ExtractedRelation{}}, nil
		},
	})

	res, err := eng.ReplayEnrichment(ctx, "default", []string{"relationships"}, 10, false)
	if err != nil {
		t.Fatalf("ReplayEnrichment: %v", err)
	}
	if res.Processed != 1 || calls != 1 {
		t.Fatalf("relationships replay after completed-empty entities = %+v (calls=%d), want Processed=1 calls=1", res, calls)
	}
	flags, err := eng.store.GetDigestFlags(ctx, ws, id)
	if err != nil || flags&plugin.DigestRelationships == 0 {
		t.Fatalf("DigestRelationships not set after completed-empty entities: flags=%#x err=%v", flags, err)
	}
}

func TestReplayEnrichment_ManualCompletionAndConceptEditNotOverwritten(t *testing.T) {
	t.Run("manual fact+label and empty summary survive late replay", func(t *testing.T) {
		eng, cleanup := testEnv(t)
		defer cleanup()
		ctx := t.Context()
		ws := eng.store.ResolveVaultPrefix("default")
		id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "replay manual race",
			Content: "Alpha connects to Beta",
		})
		if err != nil {
			t.Fatal(err)
		}
		before, err := eng.GetEngram(ctx, "default", id)
		if err != nil {
			t.Fatal(err)
		}

		eng.SetEnrichPlugin(&stageAwareMockEnrich{
			fn: func(ctx context.Context, _ *storage.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
				if _, err := eng.ApplyEnrichment(ctx, "default", &EnrichmentApplyRequest{
					ID:                id.String(),
					ExpectedUpdatedAt: before.UpdatedAt,
					MemoryType:        "fact",
					TypeLabel:         "manual_label",
					StagesCompleted:   []string{"classification", "summary"},
				}); err != nil {
					t.Errorf("manual ApplyEnrichment: %v", err)
				}
				return &plugin.EnrichmentResult{
					Summary:    "late replay summary",
					KeyPoints:  []string{"late kp"},
					MemoryType: "decision",
					TypeLabel:  "replay_label",
					Entities: []plugin.ExtractedEntity{
						{Name: "Alpha", Type: "service", Confidence: 0.9},
						{Name: "Beta", Type: "database", Confidence: 0.9},
					},
					Relationships: []plugin.ExtractedRelation{
						{FromEntity: "Alpha", ToEntity: "Beta", RelType: "uses", Weight: 0.8},
					},
				}, nil
			},
		})

		res, err := eng.ReplayEnrichment(ctx, "default", nil, 10, false)
		if err != nil {
			t.Fatalf("ReplayEnrichment: %v", err)
		}
		if res.Processed != 1 {
			t.Fatalf("replay res = %+v, want Processed=1", res)
		}
		got, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.MemoryType != storage.TypeFact || got.TypeLabel != "manual_label" {
			t.Fatalf("late replay overwrote manual classification: type=%v label=%q", got.MemoryType, got.TypeLabel)
		}
		if got.Summary != "" || len(got.KeyPoints) != 0 {
			t.Fatalf("late replay filled manual empty summary: summary=%q kp=%v", got.Summary, got.KeyPoints)
		}
		if rec, err := eng.store.GetEntityRecord(ctx, ws, "Alpha"); err != nil || rec == nil {
			t.Fatalf("unclaimed entities stage did not persist: rec=%+v err=%v", rec, err)
		}
	})

	t.Run("concept-only edit during replay skips stale write", func(t *testing.T) {
		eng, cleanup := testEnv(t)
		defer cleanup()
		ctx := t.Context()
		ws := eng.store.ResolveVaultPrefix("default")
		id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "v1 concept",
			Content: "unchanged content",
		})
		if err != nil {
			t.Fatal(err)
		}

		eng.SetEnrichPlugin(&stageAwareMockEnrich{
			fn: func(ctx context.Context, _ *storage.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
				cur, err := eng.store.GetEngramUncached(ctx, ws, id)
				if err != nil {
					t.Errorf("GetEngramUncached: %v", err)
					return nil, err
				}
				cur.Concept = "v2 concept"
				cur.UpdatedAt = cur.UpdatedAt.Add(time.Second)
				if err := eng.store.(*v2bridge.Store).EditInput(ctx, ws, cur); err != nil {
					t.Errorf("WriteEngram: %v", err)
				}
				return &plugin.EnrichmentResult{
					Summary:    "stale replay summary",
					MemoryType: "decision",
					TypeLabel:  "stale",
					Entities:   []plugin.ExtractedEntity{{Name: "Ghost", Type: "service", Confidence: 0.9}},
				}, nil
			},
		})

		res, err := eng.ReplayEnrichment(ctx, "default", nil, 10, false)
		if err != nil {
			t.Fatalf("ReplayEnrichment: %v", err)
		}
		if res.Skipped != 1 || res.Processed != 0 {
			t.Fatalf("replay after concept edit = %+v, want Skipped=1 Processed=0", res)
		}
		got, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Concept != "v2 concept" || got.Summary != "" || got.MemoryType != storage.TypeFact || got.TypeLabel != "" {
			t.Fatalf("stale replay polluted concept-edited engram: %+v", got)
		}
		if flags, err := eng.store.GetDigestFlags(ctx, ws, id); err == nil && flags != 0 {
			t.Fatalf("stale replay set flags after concept edit: %#x", flags)
		}
	})
}

func TestReplayEnrichment_SystemicHTTP400PausesManagerAndRecoversAfterRestore(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")

	var return400 atomic.Bool
	var postCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCount.Add(1)
		if return400.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad request schema"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": `{"summary":"valid summary","key_points":["point one"]}`,
				},
			}},
		})
	}))
	defer srv.Close()

	svc, err := enrich.NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

	mgr, err := svc.InitSupervised(ctx, plugin.PluginConfig{APIKey: "sk-replay-400"}, nil, nil)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}
	eng.SetEnrichPlugin(svc)

	id1, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{State: storage.StateActive, Concept: "mem1", Content: "first body"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{State: storage.StateActive, Concept: "mem2", Content: "second body"})
	if err != nil {
		t.Fatal(err)
	}

	return400.Store(true)
	for round := 1; round <= 3; round++ {
		beforePosts := postCount.Load()
		if _, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 10, false); err != nil {
			t.Fatalf("replay round %d: %v", round, err)
		}
		if mgr.State() != provider.StatePausedOperatorAction {
			t.Fatalf("round %d manager state = %v, want paused_operator_action", round, mgr.State())
		}
		if round >= 2 && postCount.Load() != beforePosts {
			t.Fatalf("round %d sent %d HTTP requests while paused, want 0", round, postCount.Load()-beforePosts)
		}
	}

	return400.Store(false)
	if err := mgr.Retry(ctx); err != nil {
		t.Fatalf("manager Retry after restore: %v", err)
	}
	if mgr.State() != provider.StateHealthy {
		t.Fatalf("manager state after Retry = %v, want healthy", mgr.State())
	}

	res4, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 10, false)
	if err != nil {
		t.Fatalf("replay 4 after restore: %v", err)
	}
	if res4.Processed != 2 || res4.Skipped != 0 || res4.Failed != 0 {
		t.Fatalf("replay 4 after restore = %+v, want Processed=2 Skipped=0 Failed=0", res4)
	}
	for _, id := range []storage.ULID{id1, id2} {
		got, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary != "valid summary" {
			t.Fatalf("engram %s summary = %q, want %q", id, got.Summary, "valid summary")
		}
	}
}

func TestReplayEnrichment_HTMLMaintenanceHTTP200RecoversWithoutPoisoning(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("default")

	var maintenance atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if maintenance.Load() {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><body>Maintenance</body></html>"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": `{"summary":"recovered summary","key_points":["k"]}`,
				},
			}},
		})
	}))
	defer srv.Close()

	svc, err := enrich.NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "light"})

	mgr, err := svc.InitSupervised(ctx, plugin.PluginConfig{APIKey: "sk-replay-html"}, nil, nil)
	if err != nil {
		t.Fatalf("InitSupervised: %v", err)
	}
	eng.SetEnrichPlugin(svc)

	id1, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{State: storage.StateActive, Concept: "m1", Content: "body 1"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{State: storage.StateActive, Concept: "m2", Content: "body 2"})
	if err != nil {
		t.Fatal(err)
	}

	maintenance.Store(true)
	for round := 1; round <= 3; round++ {
		if _, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 10, false); err != nil {
			t.Fatalf("maintenance replay %d: %v", round, err)
		}
		if mgr.State() != provider.StateDegradedTransient {
			t.Fatalf("maintenance replay %d manager state = %v, want degraded_transient", round, mgr.State())
		}
	}

	maintenance.Store(false)
	if err := mgr.Retry(ctx); err != nil {
		t.Fatalf("Retry after maintenance: %v", err)
	}
	res4, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 10, false)
	if err != nil {
		t.Fatalf("replay 4 after maintenance: %v", err)
	}
	if res4.Processed != 2 || res4.Skipped != 0 || res4.Failed != 0 {
		t.Fatalf("replay 4 after maintenance = %+v, want Processed=2 Skipped=0 Failed=0", res4)
	}
	for _, id := range []storage.ULID{id1, id2} {
		got, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary != "recovered summary" {
			t.Fatalf("engram %s summary = %q, want %q", id, got.Summary, "recovered summary")
		}
	}
}

func TestReplayEnrichment_DryRunMatchesLiveEligibility(t *testing.T) {
	t.Run("relationship-only dry run on fresh record skips without pebble not found error", func(t *testing.T) {
		eng, cleanup := testEnv(t)
		defer cleanup()
		ctx := t.Context()
		ws := eng.store.ResolveVaultPrefix("default")

		if _, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "fresh memory",
			Content: "no digest flags written yet",
		}); err != nil {
			t.Fatal(err)
		}

		res, err := eng.ReplayEnrichment(ctx, "default", []string{"relationships"}, 10, true)
		if err != nil {
			t.Fatalf("relationship-only dry run returned error: %v", err)
		}
		if res.Processed != 0 || res.Skipped != 1 || !res.DryRun {
			t.Fatalf("relationship-only dry run = %+v, want Processed=0 Skipped=1 DryRun=true", res)
		}
	})

	t.Run("dry run excludes suppressed memories matching live execution", func(t *testing.T) {
		eng, cleanup := testEnv(t)
		defer cleanup()
		ctx := t.Context()
		ws := eng.store.ResolveVaultPrefix("default")

		for i := 0; i < 2; i++ {
			if _, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
				State:   storage.StateActive,
				Concept: fmt.Sprintf("suppressed-%d", i),
				Content: "too large for entities",
			}); err != nil {
				t.Fatal(err)
			}
		}

		eng.SetEnrichPlugin(&stageAwareMockEnrich{
			fn: func(context.Context, *storage.Engram, plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
				return nil, &plugin.StageError{
					Stage: plugin.DigestEntities,
					Err:   &plugin.ProviderError{Provider: "openai", StatusCode: http.StatusRequestEntityTooLarge},
				}
			},
		})

		for round := 0; round < maxReplayFails; round++ {
			if _, err := eng.ReplayEnrichment(ctx, "default", []string{"entities"}, 10, false); err != nil {
				t.Fatalf("suppress round %d: %v", round, err)
			}
		}

		dryRes, err := eng.ReplayEnrichment(ctx, "default", []string{"entities"}, 10, true)
		if err != nil {
			t.Fatalf("dry run after suppression: %v", err)
		}
		liveRes, err := eng.ReplayEnrichment(ctx, "default", []string{"entities"}, 10, false)
		if err != nil {
			t.Fatalf("live run after suppression: %v", err)
		}
		if dryRes.Processed != 0 || dryRes.Skipped != 2 {
			t.Fatalf("dry run after suppression = %+v, want Processed=0 Skipped=2", dryRes)
		}
		if liveRes.Processed != dryRes.Processed || liveRes.Skipped != dryRes.Skipped {
			t.Fatalf("dry run %+v diverged from live %+v", dryRes, liveRes)
		}
	})
}

func TestReplayAndRetryEnrichment_CachedSummary400StillFlushesDeferredClassificationCanary(t *testing.T) {
	setup := func(t *testing.T) (*Engine, *enrich.EnrichService, *provider.Manager, storage.ULID, func() []string) {
		t.Helper()
		eng, cleanup := testEnv(t)
		t.Cleanup(cleanup)
		ctx := t.Context()
		ws := eng.store.ResolveVaultPrefix("default")

		var canarySchemaNames []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
				ResponseFormat *struct {
					Type       string `json:"type"`
					JSONSchema *struct {
						Name string `json:"name"`
					} `json:"json_schema"`
				} `json:"response_format"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			userContent := ""
			for _, m := range req.Messages {
				if m.Role == "user" {
					userContent = m.Content
				}
			}
			if userContent == `{"ok":true}` {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{
						"finish_reason": "stop",
						"message":       map[string]any{"role": "assistant", "content": `{"ok":true}`},
					}},
				})
				return
			}
			if userContent == "ok" {
				mu.Lock()
				if req.ResponseFormat != nil && req.ResponseFormat.JSONSchema != nil {
					canarySchemaNames = append(canarySchemaNames, req.ResponseFormat.JSONSchema.Name)
				}
				n := len(canarySchemaNames)
				mu.Unlock()
				if n == 1 && req.ResponseFormat != nil && req.ResponseFormat.Type == "json_schema" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"choices": []map[string]any{{
							"finish_reason": "stop",
							"message":       map[string]any{"role": "assistant", "content": `{"summary":"ok","key_points":[]}`},
						}},
					})
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"classification schema rejected"}}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"item bad request"}}`))
		}))
		t.Cleanup(srv.Close)

		svc, err := enrich.NewEnrichService("openai://gpt-4o-mini?base_url=" + srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = svc.Close() })
		svc.SetEnrichConfig(&config.PluginConfig{EnrichMode: "full"})

		mgr, err := svc.InitSupervised(ctx, plugin.PluginConfig{APIKey: "sk-r6-1"}, nil, nil)
		if err != nil {
			t.Fatalf("InitSupervised: %v", err)
		}
		eng.SetEnrichPlugin(svc)

		id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "r6-1",
			Content: "cached summary and deferred classification",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.ReplayEnrichment(ctx, "default", []string{"summary"}, 10, false); err != nil {
			t.Fatalf("initial summary replay: %v", err)
		}
		getCanaries := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), canarySchemaNames...)
		}
		if got := getCanaries(); len(got) != 1 || got[0] != "summarize_memory" {
			t.Fatalf("canaries after summary replay = %v, want [summarize_memory]", got)
		}
		if mgr.State() != provider.StateHealthy {
			t.Fatalf("state after summary replay = %v, want healthy", mgr.State())
		}
		return eng, svc, mgr, id, getCanaries
	}

	t.Run("replay classification and summary flushes deferred classification canary", func(t *testing.T) {
		eng, _, mgr, _, getCanaries := setup(t)
		ctx := t.Context()

		if _, err := eng.ReplayEnrichment(ctx, "default", []string{"classification", "summary"}, 10, false); err != nil {
			t.Fatalf("classification+summary replay: %v", err)
		}
		if got := getCanaries(); len(got) != 2 || got[0] != "summarize_memory" || got[1] != "classify_memory" {
			t.Fatalf("canaries after classification+summary replay = %v, want [summarize_memory classify_memory]", got)
		}
		if mgr.State() != provider.StatePausedOperatorAction || mgr.Status().StatusCode != http.StatusBadRequest {
			t.Fatalf("manager status after replay = (%v, %d), want (paused_operator_action, 400)", mgr.State(), mgr.Status().StatusCode)
		}
		if got := mgr.Status().Consecutive400s; got != 0 {
			t.Fatalf("leftover pending 400s = %d, want 0", got)
		}
	})

	t.Run("direct RetryEnrichment flushes deferred classification canary after cached summary", func(t *testing.T) {
		eng, svc, mgr, id, getCanaries := setup(t)
		ctx := t.Context()
		ws := eng.store.ResolveVaultPrefix("default")

		if err := eng.store.SetDigestFlag(ctx, ws, id, uint16(plugin.DigestEntities|plugin.DigestRelationships)); err != nil {
			t.Fatal(err)
		}
		record, err := eng.store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}

		retryErr := plugin.RetryEnrichment(ctx, plugin.NewEnrichmentStore(eng.store, "retry:r6-1"), svc, plugin.EngramRef{WS: ws, ID: id}, record)
		var se *provider.StateError
		if !errors.As(retryErr, &se) {
			t.Fatalf("RetryEnrichment err = %T (%v), want *provider.StateError", retryErr, retryErr)
		}
		if se.State != provider.StatePausedOperatorAction || se.StatusCode != http.StatusBadRequest {
			t.Fatalf("StateError = (%v, %d), want (paused_operator_action, 400)", se.State, se.StatusCode)
		}
		if got := getCanaries(); len(got) != 2 || got[0] != "summarize_memory" || got[1] != "classify_memory" {
			t.Fatalf("canaries after RetryEnrichment = %v, want [summarize_memory classify_memory]", got)
		}
		if mgr.State() != provider.StatePausedOperatorAction || mgr.Status().StatusCode != http.StatusBadRequest {
			t.Fatalf("manager status after RetryEnrichment = (%v, %d), want (paused_operator_action, 400)", mgr.State(), mgr.Status().StatusCode)
		}
		if got := mgr.Status().Consecutive400s; got != 0 {
			t.Fatalf("leftover pending 400s = %d, want 0", got)
		}
	})
}
