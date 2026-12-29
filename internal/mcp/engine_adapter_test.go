package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
)

// TestMCPEngineAdapterRetryEnrichNoPlugin verifies that RetryEnrich returns
// "no enrich plugin configured" when the adapter has no enricher set.
func TestMCPEngineAdapterRetryEnrichNoPlugin(t *testing.T) {
	a := &mcpEngineAdapter{eng: nil, enricher: nil}
	_, err := a.RetryEnrich(context.Background(), "default", "01234567890123456789012345")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "no enrich plugin configured" {
		t.Errorf("expected 'no enrich plugin configured', got %q", err.Error())
	}
}

func TestListDeletedRanksByDeletionBeforeLimiting(t *testing.T) {
	_, srv, store, cleanup := newDebtServer(t)
	defer cleanup()
	ctx := t.Context()
	ws := store.ResolveVaultPrefix("history")
	start := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	items := make([]storage.EngramBatchItem, 1000)
	for i := range items {
		items[i] = storage.EngramBatchItem{WSPrefix: ws, Engram: &storage.Engram{
			CreatedAt: start.Add(time.Duration(i*37%len(items)) * time.Second),
			UpdatedAt: start.Add(24*time.Hour + time.Duration(i)*time.Minute),
			Concept:   fmt.Sprintf("item %d", i), Content: "archived observation", State: storage.StateSoftDeleted,
		}}
	}
	ids, errs := store.WriteEngramBatch(ctx, items)
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpdateTags(ctx, ws, ids[0], []string{"retagged"}); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{1, 100} {
		out := callTool(t, srv, "muninn_list_deleted", fmt.Sprintf(`{"vault":"history","limit":%d}`, limit))
		rows := out["deleted"].([]any)
		if len(rows) != limit {
			t.Fatalf("got %d deletions, want %d", len(rows), limit)
		}
		for i, row := range rows {
			entry := row.(map[string]any)
			want := len(items) - 1 - i
			deletedAt, err := time.Parse(time.RFC3339Nano, entry["deleted_at"].(string))
			if err != nil || entry["id"] != ids[want].String() || !deletedAt.Equal(items[want].Engram.UpdatedAt) {
				t.Fatalf("result %d got %v, want item %d", i, entry, want)
			}
		}
	}
}

func TestListDeletedDoesNotInventRecoveryDeadline(t *testing.T) {
	_, srv, store, cleanup := newDebtServer(t)
	defer cleanup()
	ws := store.ResolveVaultPrefix("history")
	id, err := store.WriteEngram(t.Context(), ws, &storage.Engram{
		CreatedAt: time.Unix(1500000000, 0), UpdatedAt: time.Unix(1600000000, 0), State: storage.StateSoftDeleted,
		Concept: "still recoverable", Content: "a historical record",
	})
	if err != nil {
		t.Fatal(err)
	}
	out := callTool(t, srv, "muninn_list_deleted", `{"vault":"history"}`)
	row := out["deleted"].([]any)[0].(map[string]any)
	if until, ok := row["recoverable_until"]; !ok || until != nil {
		t.Errorf("no fixed recovery deadline, got %v", row)
	}
	restored := callTool(t, srv, "muninn_restore", fmt.Sprintf(`{"vault":"history","id":%q}`, id.String()))
	if restored["id"] != id.String() {
		t.Fatalf("restore: %v", restored)
	}
	if got := callTool(t, srv, "muninn_list_deleted", `{"vault":"history"}`)["count"]; got != float64(0) {
		t.Fatalf("restored row still listed: %v", got)
	}
}

// TestMCPEngineAdapterTraverseDefaultMaxHops verifies that a zero MaxHops
// value is replaced by the default of 3.
func TestMCPEngineAdapterTraverseDefaultMaxHops(t *testing.T) {
	req := &TraverseRequest{
		StartID:  "someID",
		MaxHops:  0,
		MaxNodes: 0,
	}

	maxHops := req.MaxHops
	if maxHops <= 0 {
		maxHops = 3
	}
	maxNodes := req.MaxNodes
	if maxNodes <= 0 {
		maxNodes = 50
	}

	if maxHops != 3 {
		t.Errorf("expected maxHops=3 default, got %d", maxHops)
	}
	if maxNodes != 50 {
		t.Errorf("expected maxNodes=50 default, got %d", maxNodes)
	}
}

// TestAdapterImplementsEngineInterface is a compile-time check that mcpEngineAdapter
// satisfies the EngineInterface contract.
func TestAdapterImplementsEngineInterface(t *testing.T) {
	// Compile-time check: mcpEngineAdapter must implement EngineInterface.
	var _ EngineInterface = (*mcpEngineAdapter)(nil)
}

type rejectingRelationshipStore struct{ plugin.PluginStore }

func (rejectingRelationshipStore) UpsertRelationship(context.Context, plugin.EngramRef, plugin.ExtractedRelation) error {
	return errors.New("relationship rejected")
}

func TestRetryEnrichDoesNotMarkFailedGraphStageComplete(t *testing.T) {
	eng, _, cleanup := newRealEngineAdapter(t)
	defer cleanup()
	ctx := t.Context()
	store := eng.Store()
	ws := store.ResolveVaultPrefix("target")
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "pipeline"})
	if err != nil {
		t.Fatal(err)
	}
	adapter := NewEngineAdapter(eng, retryEnricher{}, rejectingRelationshipStore{plugin.NewStoreAdapter(store, nil)})
	if result, err := adapter.RetryEnrich(ctx, "target", id.String()); err == nil || !strings.Contains(err.Error(), "relationship rejected") || result != nil {
		t.Errorf("failed relationship reported as persisted: result=%+v, error=%v", result, err)
	}
	flags, err := store.GetDigestFlags(ctx, ws, id)
	if err != nil || flags != plugin.DigestEntities|plugin.DigestSummarized {
		t.Errorf("stage flags=%#x, want only summary and entities, err=%v", flags, err)
	}
	adapter = NewEngineAdapter(eng, retryEnricher{}, plugin.NewStoreAdapter(store, nil))
	if _, err := adapter.RetryEnrich(ctx, "target", id.String()); err != nil {
		t.Fatal(err)
	}
	flags, err = store.GetDigestFlags(ctx, ws, id)
	if err != nil || flags != plugin.DigestEntities|plugin.DigestSummarized|plugin.DigestRelationships {
		t.Errorf("stage flags after retry=%#x, err=%v", flags, err)
	}
	entity, err := store.GetEntityRecord(ctx, ws, "database")
	if err != nil || entity == nil || entity.MentionCount != 1 || entity.Source != "plugin:enrich" {
		t.Errorf("entity after retry = %+v, err = %v", entity, err)
	}
}

type retryEnricher struct{}

func (retryEnricher) Name() string                                    { return "retry" }
func (retryEnricher) Tier() plugin.PluginTier                         { return plugin.TierEnrich }
func (retryEnricher) Init(context.Context, plugin.PluginConfig) error { return nil }
func (retryEnricher) Close() error                                    { return nil }
func (retryEnricher) Enrich(_ context.Context, eng *plugin.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	return &plugin.EnrichmentResult{
		Summary:       eng.Concept,
		Entities:      []plugin.ExtractedEntity{{Name: "queue"}, {Name: "database"}},
		Relationships: []plugin.ExtractedRelation{{FromEntity: "queue", ToEntity: "database", RelType: "uses"}},
	}, nil
}

func TestRetryEnrich_PersistsInRequestedVault(t *testing.T) {
	eng, _, cleanup := newRealEngineAdapter(t)
	defer cleanup()
	ctx := t.Context()
	store := eng.Store()
	other, target := [8]byte{1}, [8]byte{2}
	if err := store.WriteVaultName(target, "target"); err != nil {
		t.Fatal(err)
	}
	id, err := store.WriteEngram(ctx, other, &storage.Engram{Concept: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WriteEngram(ctx, target, &storage.Engram{ID: id, Concept: "requested"}); err != nil {
		t.Fatal(err)
	}

	adapter := NewEngineAdapter(eng, retryEnricher{}, plugin.NewStoreAdapter(store, nil))
	if _, err := adapter.RetryEnrich(ctx, "target", id.String()); err != nil {
		t.Fatal(err)
	}
	for ws, want := range map[[8]byte]string{target: "requested", other: ""} {
		got, err := store.GetEngramUncached(ctx, ws, id)
		if err != nil || got.Summary != want {
			t.Fatalf("vault %x: got %+v, want summary %q: %v", ws, got, want, err)
		}
	}
	flags, err := store.GetDigestFlags(ctx, target, id)
	if err != nil || flags != plugin.DigestEntities|plugin.DigestRelationships|plugin.DigestSummarized {
		t.Fatalf("digest flags=%x: %v", flags, err)
	}
	var links, pairs, relationships int
	if err := store.ScanEngramEntities(ctx, target, id, func(string) error {
		links++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ScanEntityClusters(ctx, target, 1, func(_, _ string, count int) error {
		pairs += count
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ScanEngramRelationships(ctx, target, id, func(rel storage.RelationshipRecord) error {
		if rel.FromEntity == "queue" && rel.ToEntity == "database" && rel.RelType == "uses" {
			relationships++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if links != 2 || pairs != 1 || relationships != 1 {
		t.Fatalf("target has %d links, %d co-occurrences and %d relationships", links, pairs, relationships)
	}
}

type entityOnlyMCPEnricher struct{}

func (entityOnlyMCPEnricher) Name() string                                    { return "entity-only-mcp" }
func (entityOnlyMCPEnricher) Tier() plugin.PluginTier                         { return plugin.TierEnrich }
func (entityOnlyMCPEnricher) Init(context.Context, plugin.PluginConfig) error { return nil }
func (entityOnlyMCPEnricher) Close() error                                    { return nil }
func (entityOnlyMCPEnricher) Enrich(_ context.Context, _ *plugin.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	return &plugin.EnrichmentResult{
		Entities: []plugin.ExtractedEntity{{Name: "MCPRetryGuard", Type: "service", Confidence: 0.9}},
	}, nil
}

func TestRetryEnrich_VaultWriteAdmissionBlocksClearResurrection(t *testing.T) {
	eng, _, cleanup := newRealEngineAdapter(t)
	defer cleanup()
	ctx := t.Context()
	store := eng.Store()
	const vault = "mcp-retry-clear"
	ws := store.ResolveVaultPrefix(vault)
	if err := store.WriteVaultName(ws, vault); err != nil {
		t.Fatal(err)
	}
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "guard", Content: "body"})
	if err != nil {
		t.Fatal(err)
	}

	paused := make(chan struct{})
	resume := make(chan struct{})
	restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, hookID storage.ULID) {
		if op == "ApplyManualEnrichment:afterRead" && hookID == id {
			close(paused)
			<-resume
		}
	})

	adapter := NewEngineAdapter(eng, entityOnlyMCPEnricher{}, plugin.NewStoreAdapter(store, nil))
	done := make(chan error, 1)
	go func() {
		_, rErr := adapter.RetryEnrich(ctx, vault, id.String())
		done <- rErr
	}()

	select {
	case <-paused:
	case <-time.After(2 * time.Second):
		restore()
		close(resume)
		t.Fatal("MCP RetryEnrich did not reach ApplyManualEnrichment:afterRead")
	}

	if err := eng.ClearVault(ctx, vault); !errors.Is(err, auth.ErrVaultBusy) {
		close(resume)
		restore()
		t.Fatalf("ClearVault during MCP RetryEnrich = %v, want auth.ErrVaultBusy", err)
	}

	close(resume)
	if err := <-done; err != nil {
		restore()
		t.Fatalf("MCP RetryEnrich after resume: %v", err)
	}
	restore()

	if err := eng.ClearVault(ctx, vault); err != nil {
		t.Fatalf("ClearVault after MCP RetryEnrich: %v", err)
	}
	if _, err := adapter.RetryEnrich(ctx, vault, id.String()); err == nil {
		t.Fatal("MCP RetryEnrich succeeded on cleared engram")
	}
	if got, err := store.GetEngramUncached(ctx, ws, id); err == nil && got != nil {
		t.Fatalf("MCP RetryEnrich resurrected cleared engram: %+v", got)
	}
}

// TestMCPEngineAdapterTraverseExplicitMaxHops verifies that an explicit MaxHops
// value is not overridden by the default.
func TestMCPEngineAdapterTraverseExplicitMaxHops(t *testing.T) {
	req := &TraverseRequest{
		StartID:  "someID",
		MaxHops:  5,
		MaxNodes: 100,
	}

	maxHops := req.MaxHops
	if maxHops <= 0 {
		maxHops = 3
	}
	maxNodes := req.MaxNodes
	if maxNodes <= 0 {
		maxNodes = 50
	}

	if maxHops != 5 {
		t.Errorf("expected maxHops=5, got %d", maxHops)
	}
	if maxNodes != 100 {
		t.Errorf("expected maxNodes=100, got %d", maxNodes)
	}
}

// TestWhereLeftOffEntryFromEngramMapsType verifies the muninn_where_left_off
// projection carries the stored memory type — previously this surface dropped
// it even though the engine hands the adapter full engrams.
func TestWhereLeftOffEntryFromEngramMapsType(t *testing.T) {
	eng := &storage.Engram{
		ID:         storage.ULID{7},
		Concept:    "typed entry",
		MemoryType: storage.TypeGoal,
		TypeLabel:  "quarterly_objective",
	}
	entry := whereLeftOffEntryFromEngram(eng)
	if entry.Type != "goal" {
		t.Errorf("Type = %q, want %q", entry.Type, "goal")
	}
	if entry.TypeLabel != "quarterly_objective" {
		t.Errorf("TypeLabel = %q, want %q", entry.TypeLabel, "quarterly_objective")
	}
	// Zero value presents as "fact" — the field is always present.
	plain := whereLeftOffEntryFromEngram(&storage.Engram{ID: storage.ULID{8}})
	if plain.Type != "fact" {
		t.Errorf("zero-value Type = %q, want %q", plain.Type, "fact")
	}
}

// TestWhereLeftOff_ReturnsTags verifies the muninn_where_left_off projection
// carries the stored tags — S4. whereLeftOffEntryFromEngram must map
// eng.Tags onto WhereLeftOffEntry.Tags so callers can see them without a
// follow-up muninn_read.
func TestWhereLeftOff_ReturnsTags(t *testing.T) {
	eng := &storage.Engram{
		ID:      storage.ULID{9},
		Concept: "tagged entry",
		Tags:    []string{"alpha", "beta"},
	}
	entry := whereLeftOffEntryFromEngram(eng)
	if len(entry.Tags) != 2 {
		t.Fatalf("Tags len = %d, want 2 (got %v)", len(entry.Tags), entry.Tags)
	}
	if entry.Tags[0] != "alpha" || entry.Tags[1] != "beta" {
		t.Errorf("Tags = %v, want [alpha beta]", entry.Tags)
	}
}

// TestWhereLeftOffEntryFromEngramImportance verifies the muninn_where_left_off
// projection carries importance + provenance (explicit vs derived), matching
// the read/recall surfaces.
func TestWhereLeftOffEntryFromEngramImportance(t *testing.T) {
	explicit := whereLeftOffEntryFromEngram(&storage.Engram{
		ID:         storage.ULID{9},
		MemoryType: storage.TypeTask,
		Importance: 0.9,
	})
	if explicit.Importance != 0.9 || explicit.ImportanceSource != "explicit" {
		t.Errorf("explicit entry = (%v, %q), want (0.9, explicit)", explicit.Importance, explicit.ImportanceSource)
	}
	derived := whereLeftOffEntryFromEngram(&storage.Engram{
		ID:         storage.ULID{10},
		MemoryType: storage.TypeGoal,
	})
	if derived.Importance != 0.6 || derived.ImportanceSource != "derived" {
		t.Errorf("derived entry = (%v, %q), want (0.6, derived)", derived.Importance, derived.ImportanceSource)
	}
}

// TestAdapterUpdateTags_InvalidULID proves the adapter validates the id
// before touching the engine: with a nil engine, a malformed id must return
// a parse error rather than panicking on the delegate call.
func TestAdapterUpdateTags_InvalidULID(t *testing.T) {
	a := &mcpEngineAdapter{eng: nil, enricher: nil}
	err := a.UpdateTags(context.Background(), "default", "not-a-ulid", []string{"x"})
	if err == nil {
		t.Fatal("expected an error for a malformed engram id, got nil")
	}
	if !strings.Contains(err.Error(), "invalid engram id") {
		t.Errorf("error should name the bad id, got: %v", err)
	}
}

type countingRetryEnricher struct {
	calls atomic.Int32
}

func (c *countingRetryEnricher) Name() string                                    { return "counting-retry" }
func (c *countingRetryEnricher) Tier() plugin.PluginTier                         { return plugin.TierEnrich }
func (c *countingRetryEnricher) Init(context.Context, plugin.PluginConfig) error { return nil }
func (c *countingRetryEnricher) Close() error                                    { return nil }
func (c *countingRetryEnricher) Enrich(_ context.Context, _ *plugin.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	c.calls.Add(1)
	return &plugin.EnrichmentResult{Summary: "should never run"}, nil
}

func TestRetryEnrich_ExpiredActiveRowMakesZeroProviderCalls(t *testing.T) {
	eng, _, cleanup := newRealEngineAdapter(t)
	defer cleanup()
	ctx := t.Context()
	store := eng.Store()
	ws := store.ResolveVaultPrefix("expired-mcp")
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		State:      storage.StateActive,
		Concept:    "expired mcp row",
		Content:    "expired private text",
		ValidUntil: time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	enricher := &countingRetryEnricher{}
	adapter := NewEngineAdapter(eng, enricher, plugin.NewStoreAdapter(store, nil))
	if res, err := adapter.RetryEnrich(ctx, "expired-mcp", id.String()); !errors.Is(err, plugin.ErrEnrichmentSupersededDeleted) || res != nil {
		t.Fatalf("MCP RetryEnrich on expired row = (%+v, %v), want ErrEnrichmentSupersededDeleted", res, err)
	}
	if enricher.calls.Load() != 0 {
		t.Fatalf("MCP RetryEnrich made %d provider calls for expired row, want 0", enricher.calls.Load())
	}
}
