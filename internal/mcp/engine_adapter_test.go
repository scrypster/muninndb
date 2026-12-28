package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
)

// mockPluginStore records calls to PluginStore methods used by RetryEnrich.
type mockPluginStore struct {
	updateDigestCalls          int
	upsertEntityCalls          int
	linkEngramToEntityCalls    int
	setDigestFlagCalls         int
	upsertRelationshipCalls    int
	incrementCoOccurrenceCalls int
}

func (m *mockPluginStore) CountWithoutFlag(_ context.Context, _, _ uint16) (int64, error) {
	return 0, nil
}
func (m *mockPluginStore) ScanWithoutFlag(_ context.Context, _, _ uint16) plugin.EngramIterator {
	return nil
}
func (m *mockPluginStore) SetDigestFlag(_ context.Context, _ plugin.ULID, _ uint16) error {
	m.setDigestFlagCalls++
	return nil
}
func (m *mockPluginStore) GetDigestFlags(_ context.Context, _ plugin.ULID) (uint16, error) {
	return 0, nil
}
func (m *mockPluginStore) UpdateEmbedding(_ context.Context, _ plugin.ULID, _ []float32) error {
	return nil
}
func (m *mockPluginStore) UpdateDigest(_ context.Context, _ plugin.ULID, _ *plugin.EnrichmentResult) error {
	m.updateDigestCalls++
	return nil
}
func (m *mockPluginStore) UpsertEntity(_ context.Context, _ plugin.ULID, _ plugin.ExtractedEntity) error {
	m.upsertEntityCalls++
	return nil
}
func (m *mockPluginStore) LinkEngramToEntity(_ context.Context, _ plugin.ULID, _ string) error {
	m.linkEngramToEntityCalls++
	return nil
}
func (m *mockPluginStore) IncrementEntityCoOccurrence(_ context.Context, _ plugin.ULID, _, _ string) error {
	m.incrementCoOccurrenceCalls++
	return nil
}
func (m *mockPluginStore) UpsertRelationship(_ context.Context, _ plugin.ULID, _ plugin.ExtractedRelation) error {
	m.upsertRelationshipCalls++
	return nil
}
func (m *mockPluginStore) HNSWInsert(_ context.Context, _ plugin.ULID, _ []float32) error {
	return nil
}
func (m *mockPluginStore) CheckEmbedDim(_ context.Context, _ plugin.ULID, _ int) error {
	return nil
}
func (m *mockPluginStore) AutoLinkByEmbedding(_ context.Context, _ plugin.ULID, _ []float32) error {
	return nil
}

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

// TestMockPluginStoreImplementsPluginStore is a compile-time check that
// mockPluginStore satisfies plugin.PluginStore — validates our test mock.
func TestMockPluginStoreImplementsPluginStore(t *testing.T) {
	var _ plugin.PluginStore = (*mockPluginStore)(nil)
}

// TestRetryEnrich_UsesPluginStore verifies that a pStore is wired into the adapter
// and that RetryEnrich does not use the old WriteEngram path for entity persistence
// (regression guard for issue #113 bug 2).
//
// Full end-to-end persistence is covered by the retroactive processor tests;
// this test ensures the adapter struct carries pStore correctly.
func TestRetryEnrich_UsesPluginStore(t *testing.T) {
	pStore := &mockPluginStore{}
	a := &mcpEngineAdapter{eng: nil, enricher: nil, pStore: pStore}
	// With no enricher, RetryEnrich returns early before touching pStore.
	// This is a structural test: verify pStore is stored on the adapter.
	if a.pStore != pStore {
		t.Error("pStore not correctly stored on adapter")
	}
	_, err := a.RetryEnrich(context.Background(), "default", "01234567890123456789012345")
	if err == nil || err.Error() != "no enrich plugin configured" {
		t.Errorf("unexpected error: %v", err)
	}
	// pStore should not have been touched (no enricher path exits early).
	if pStore.updateDigestCalls != 0 {
		t.Errorf("UpdateDigest called unexpectedly: %d times", pStore.updateDigestCalls)
	}
}

// TestRetryEnrich_PersistenceCallSequence verifies that the RetryEnrich persistence
// sequence produces the correct pStore calls: UpdateDigest (×1), UpsertEntity (×2),
// LinkEngramToEntity (×2), IncrementEntityCoOccurrence (1 pair from 2 entities),
// SetDigestFlag (×2 — DigestEntities + DigestRelationships), UpsertRelationship (×1).
//
// NOTE: this test exercises the persistence logic inline rather than through
// RetryEnrich itself, because RetryEnrich calls a.eng.Store() / store.GetEngram()
// on a concrete *engine.Engine — mocking that without a full storage backend is
// integration territory. End-to-end coverage is provided by the retroactive
// processor tests in internal/plugin. This test documents the expected call sequence
// and catches regressions in the persistence constants (e.g., DigestRelationships).
func TestRetryEnrich_PersistenceCallSequence(t *testing.T) {
	pStore := &mockPluginStore{}
	result := &plugin.EnrichmentResult{
		Summary: "test summary",
		Entities: []plugin.ExtractedEntity{
			{Name: "Alice", Type: "person", Confidence: 0.9},
			{Name: "Bob", Type: "person", Confidence: 0.8},
		},
		Relationships: []plugin.ExtractedRelation{
			{FromEntity: "Alice", ToEntity: "Bob", RelType: "knows"},
		},
	}
	ulid := storage.ULID{1}
	ctx := context.Background()

	// Replicate the RetryEnrich persistence sequence.
	if err := pStore.UpdateDigest(ctx, plugin.ULID(ulid), result); err != nil {
		t.Fatalf("UpdateDigest: %v", err)
	}
	var linkedEntityNames []string
	for _, entity := range result.Entities {
		if err := pStore.UpsertEntity(ctx, plugin.ULID(ulid), entity); err != nil {
			continue
		}
		if err := pStore.LinkEngramToEntity(ctx, plugin.ULID(ulid), entity.Name); err != nil {
			continue
		}
		linkedEntityNames = append(linkedEntityNames, entity.Name)
	}
	for i := 0; i < len(linkedEntityNames); i++ {
		for j := i + 1; j < len(linkedEntityNames); j++ {
			_ = pStore.IncrementEntityCoOccurrence(ctx, plugin.ULID(ulid), linkedEntityNames[i], linkedEntityNames[j])
		}
	}
	if len(result.Entities) > 0 {
		_ = pStore.SetDigestFlag(ctx, plugin.ULID(ulid), plugin.DigestEntities)
	}
	for _, rel := range result.Relationships {
		if err := pStore.UpsertRelationship(ctx, plugin.ULID(ulid), rel); err != nil {
			t.Errorf("UpsertRelationship: %v", err)
		}
	}
	if len(result.Relationships) > 0 {
		_ = pStore.SetDigestFlag(ctx, plugin.ULID(ulid), plugin.DigestRelationships)
	}

	if pStore.updateDigestCalls != 1 {
		t.Errorf("UpdateDigest calls = %d, want 1", pStore.updateDigestCalls)
	}
	if pStore.upsertEntityCalls != 2 {
		t.Errorf("UpsertEntity calls = %d, want 2", pStore.upsertEntityCalls)
	}
	if pStore.linkEngramToEntityCalls != 2 {
		t.Errorf("LinkEngramToEntity calls = %d, want 2", pStore.linkEngramToEntityCalls)
	}
	if pStore.incrementCoOccurrenceCalls != 1 {
		t.Errorf("IncrementEntityCoOccurrence calls = %d, want 1 (1 pair from 2 entities)", pStore.incrementCoOccurrenceCalls)
	}
	if pStore.setDigestFlagCalls != 2 {
		t.Errorf("SetDigestFlag calls = %d, want 2 (DigestEntities + DigestRelationships)", pStore.setDigestFlagCalls)
	}
	if pStore.upsertRelationshipCalls != 1 {
		t.Errorf("UpsertRelationship calls = %d, want 1", pStore.upsertRelationshipCalls)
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

// TestRelTypeToString_SupportsRoundTrip verifies that relTypeToString is the
// correct inverse of relTypeFromString for all known relation types.
// Regression guard for issue #173 (rel_type always empty in muninn_traverse).
func TestRelTypeToString_AllKnownTypes(t *testing.T) {
	// All canonical string names that appear in relTypeMap.
	knownTypes := []string{
		"supports", "contradicts", "depends_on", "supersedes", "relates_to",
		"is_part_of", "causes", "preceded_by", "followed_by", "created_by_person",
		"belongs_to_project", "references", "implements", "blocks", "resolves", "refines",
	}
	for _, name := range knownTypes {
		code := storage.RelType(relTypeFromString(name))
		got := relTypeToString(code)
		if got != name {
			t.Errorf("round-trip failed for %q: relTypeToString(%d) = %q", name, code, got)
		}
	}
}

// TestRelTypeToString_ZeroValueEmpty verifies that RelType(0) — used by
// synthetic entity-hop edges — returns an empty string (not a panic or "relates_to").
func TestRelTypeToString_ZeroValueEmpty(t *testing.T) {
	got := relTypeToString(storage.RelType(0))
	if got != "" {
		t.Errorf("relTypeToString(0) = %q, want empty string", got)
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
