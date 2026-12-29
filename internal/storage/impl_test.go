package storage_test

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/stretchr/testify/require"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestGetConfidence(t *testing.T) {

	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	// Write an engram with explicit confidence
	eng := &storage.Engram{
		Concept:    "test concept",
		Content:    "test content",
		Confidence: 0.85,
	}

	id, err := store.WriteEngram(ctx, ws, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	// Read confidence
	conf, err := store.GetConfidence(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetConfidence: %v", err)
	}

	if conf != 0.85 {
		t.Errorf("Expected confidence 0.85, got %v", conf)
	}
}

func TestUpdateConfidence(t *testing.T) {

	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	// Write an engram with initial confidence
	eng := &storage.Engram{
		Concept:    "test concept",
		Content:    "test content",
		Confidence: 0.5,
	}

	id, err := store.WriteEngram(ctx, ws, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	// Update confidence to 0.95
	err = store.UpdateConfidence(ctx, ws, id, 0.95)
	if err != nil {
		t.Fatalf("UpdateConfidence: %v", err)
	}

	// Read back and verify
	conf, err := store.GetConfidence(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetConfidence: %v", err)
	}

	if conf != 0.95 {
		t.Errorf("Expected updated confidence 0.95, got %v", conf)
	}
}

func TestListByState(t *testing.T) {

	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	// Write 3 engrams, soft-delete 2 of them
	var ids []storage.ULID
	for i := 0; i < 3; i++ {
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "concept",
			Content: "content",
		})
		if err != nil {
			t.Fatalf("WriteEngram[%d]: %v", i, err)
		}
		ids = append(ids, id)
	}
	if err := store.SoftDelete(ctx, ws, ids[0]); err != nil {
		t.Fatalf("SoftDelete[0]: %v", err)
	}
	if err := store.SoftDelete(ctx, ws, ids[1]); err != nil {
		t.Fatalf("SoftDelete[1]: %v", err)
	}

	deleted, err := store.ListByState(ctx, ws, storage.StateSoftDeleted, 100)
	if err != nil {
		t.Fatalf("ListByState: %v", err)
	}
	if len(deleted) != 2 {
		t.Errorf("expected 2 soft-deleted engrams, got %d", len(deleted))
	}

	// ids[2] (active) must not appear
	for _, id := range deleted {
		if id == ids[2] {
			t.Error("active engram should not appear in soft-deleted list")
		}
	}
}

func TestListByStateLimitRespected(t *testing.T) {

	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "c", Content: "x"})
		if err != nil {
			t.Fatalf("WriteEngram: %v", err)
		}
		if err := store.SoftDelete(ctx, ws, id); err != nil {
			t.Fatalf("SoftDelete: %v", err)
		}
	}

	ids, err := store.ListByState(ctx, ws, storage.StateSoftDeleted, 3)
	if err != nil {
		t.Fatalf("ListByState: %v", err)
	}
	if len(ids) != 3 {
		t.Errorf("expected limit=3 to be respected, got %d", len(ids))
	}
}

func TestWriteReadCoherence(t *testing.T) {

	store := newV2Store(t)
	ws := store.VaultPrefix("coh-vault")

	// Write a known 7-element array.
	want := [7]int64{42, 10, 32, 3, 1, 800000, 640000}
	if err := store.WriteCoherence(ws, want); err != nil {
		t.Fatalf("WriteCoherence: %v", err)
	}

	// Read it back.
	got, ok, err := store.ReadCoherence(ws)
	if err != nil {
		t.Fatalf("ReadCoherence: %v", err)
	}
	if !ok {
		t.Fatal("ReadCoherence returned ok=false, expected true after write")
	}
	if got != want {
		t.Errorf("ReadCoherence: got %v, want %v", got, want)
	}
}

func TestReadCoherenceMissReturnsNotFound(t *testing.T) {

	store := newV2Store(t)
	ws := store.VaultPrefix("never-written")

	_, ok, err := store.ReadCoherence(ws)
	if err != nil {
		t.Fatalf("ReadCoherence on missing key: %v", err)
	}
	if ok {
		t.Error("ReadCoherence on missing key returned ok=true, want false")
	}
}

// ---------------------------------------------------------------------------
// WriteEngramBatch tests
// ---------------------------------------------------------------------------

func TestWriteEngramBatch_MultiItem(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	ws := store.VaultPrefix("batch-multi")

	engrams := []*storage.Engram{
		{Concept: "alpha", Content: "first content"},
		{Concept: "beta", Content: "second content"},
		{Concept: "gamma", Content: "third content"},
	}

	items := make([]storage.EngramBatchItem, len(engrams))
	for i, e := range engrams {
		items[i] = storage.EngramBatchItem{WSPrefix: ws, Engram: e}
	}

	ids, errs := store.WriteEngramBatch(ctx, items)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("WriteEngramBatch item[%d]: %v", i, err)
		}
	}
	if len(ids) != 3 {
		t.Fatalf("expected 3 IDs, got %d", len(ids))
	}

	for i, id := range ids {
		got, err := store.GetEngram(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEngram[%d]: %v", i, err)
		}
		if got.Concept != engrams[i].Concept {
			t.Errorf("item[%d] Concept: got %q, want %q", i, got.Concept, engrams[i].Concept)
		}
		if got.Content != engrams[i].Content {
			t.Errorf("item[%d] Content: got %q, want %q", i, got.Content, engrams[i].Content)
		}
	}
}

func TestWriteEngramBatch_EmptyInput(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	ids, errs := store.WriteEngramBatch(ctx, []storage.EngramBatchItem{})
	if len(ids) != 0 {
		t.Errorf("expected 0 IDs, got %d", len(ids))
	}
	if len(errs) != 0 {
		t.Errorf("expected 0 errors, got %d", len(errs))
	}
}

// ---------------------------------------------------------------------------
// CacheLen / DiskSize trivial accessors
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// ContextWithSnapshot
// ---------------------------------------------------------------------------

func TestWriteEngramBatch_VaultCountIncrement(t *testing.T) {
	store := newV2Store(t)

	ctx := context.Background()
	ws := store.VaultPrefix("batch-count")

	countBefore := store.GetVaultCount(ctx, ws)

	const batchSize = 3
	items := make([]storage.EngramBatchItem, batchSize)
	for i := range items {
		items[i] = storage.EngramBatchItem{
			WSPrefix: ws,
			Engram:   &storage.Engram{Concept: "c", Content: "x"},
		}
	}

	_, errs := store.WriteEngramBatch(ctx, items)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("WriteEngramBatch item[%d]: %v", i, err)
		}
	}

	countAfter := store.GetVaultCount(ctx, ws)
	if countAfter-countBefore != batchSize {
		t.Errorf("vault count increment: got %d, want %d", countAfter-countBefore, batchSize)
	}
}

func TestGetAssocWeight(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	eng1 := &storage.Engram{Concept: "concept1", Content: "content1"}
	id1, err := store.WriteEngram(ctx, ws, eng1)
	if err != nil {
		t.Fatalf("WriteEngram(1): %v", err)
	}

	eng2 := &storage.Engram{Concept: "concept2", Content: "content2"}
	id2, err := store.WriteEngram(ctx, ws, eng2)
	if err != nil {
		t.Fatalf("WriteEngram(2): %v", err)
	}

	assoc := &storage.Association{TargetID: id2, Weight: 0.75}
	err = store.WriteAssociation(ctx, ws, id1, id2, assoc)
	if err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	weight, err := store.GetAssocWeight(ctx, ws, id1, id2)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}

	if weight != 0.75 {
		t.Errorf("Expected weight 0.75, got %v", weight)
	}

	eng3 := &storage.Engram{Concept: "concept3", Content: "content3"}
	id3, err := store.WriteEngram(ctx, ws, eng3)
	if err != nil {
		t.Fatalf("WriteEngram(3): %v", err)
	}

	weight, err = store.GetAssocWeight(ctx, ws, id1, id3)
	if err != nil {
		t.Fatalf("GetAssocWeight (non-existent): %v", err)
	}
	if weight != 0.0 {
		t.Errorf("Expected weight 0.0 for non-existent association, got %v", weight)
	}
}

func TestUpdateAssocWeight(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	eng1 := &storage.Engram{Concept: "concept1", Content: "content1"}
	id1, err := store.WriteEngram(ctx, ws, eng1)
	if err != nil {
		t.Fatalf("WriteEngram(1): %v", err)
	}

	eng2 := &storage.Engram{Concept: "concept2", Content: "content2"}
	id2, err := store.WriteEngram(ctx, ws, eng2)
	if err != nil {
		t.Fatalf("WriteEngram(2): %v", err)
	}

	assoc := &storage.Association{TargetID: id2, Weight: 0.5}
	err = store.WriteAssociation(ctx, ws, id1, id2, assoc)
	if err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	err = store.UpdateAssocWeight(ctx, ws, id1, id2, 0.9, 0)
	if err != nil {
		t.Fatalf("UpdateAssocWeight: %v", err)
	}

	weight, err := store.GetAssocWeight(ctx, ws, id1, id2)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}

	if weight != 0.9 {
		t.Errorf("Expected updated weight 0.9, got %v", weight)
	}
}

func TestGetConceptAssociations(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	eng1 := &storage.Engram{Concept: "concept1", Content: "content1"}
	id1, err := store.WriteEngram(ctx, ws, eng1)
	if err != nil {
		t.Fatalf("WriteEngram(1): %v", err)
	}

	eng2 := &storage.Engram{Concept: "concept2", Content: "content2"}
	id2, err := store.WriteEngram(ctx, ws, eng2)
	if err != nil {
		t.Fatalf("WriteEngram(2): %v", err)
	}

	eng3 := &storage.Engram{Concept: "concept3", Content: "content3"}
	id3, err := store.WriteEngram(ctx, ws, eng3)
	if err != nil {
		t.Fatalf("WriteEngram(3): %v", err)
	}

	assoc2 := &storage.Association{TargetID: id2, Weight: 0.8}
	err = store.WriteAssociation(ctx, ws, id1, id2, assoc2)
	if err != nil {
		t.Fatalf("WriteAssociation(1->2): %v", err)
	}

	assoc3 := &storage.Association{TargetID: id3, Weight: 0.6}
	err = store.WriteAssociation(ctx, ws, id1, id3, assoc3)
	if err != nil {
		t.Fatalf("WriteAssociation(1->3): %v", err)
	}

	neighbors, err := store.GetConceptAssociations(ctx, ws, id1, 10)
	if err != nil {
		t.Fatalf("GetConceptAssociations: %v", err)
	}

	if len(neighbors) != 2 {
		t.Errorf("Expected 2 neighbors, got %d", len(neighbors))
	}

	hasID2 := false
	hasID3 := false
	for _, n := range neighbors {
		if n == id2 {
			hasID2 = true
		}
		if n == id3 {
			hasID3 = true
		}
	}

	if !hasID2 {
		t.Error("Neighbor id2 not found")
	}
	if !hasID3 {
		t.Error("Neighbor id3 not found")
	}
}

func TestFlagContradiction(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	eng1 := &storage.Engram{Concept: "concept1", Content: "content1"}
	id1, err := store.WriteEngram(ctx, ws, eng1)
	if err != nil {
		t.Fatalf("WriteEngram(1): %v", err)
	}

	eng2 := &storage.Engram{Concept: "concept2", Content: "content2"}
	id2, err := store.WriteEngram(ctx, ws, eng2)
	if err != nil {
		t.Fatalf("WriteEngram(2): %v", err)
	}

	_, err = store.FlagContradiction(ctx, ws, id1, id2)
	if err != nil {
		t.Fatalf("FlagContradiction: %v", err)
	}

	rows, err := store.GetContradictionRecords(ctx, ws)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

func TestUpdateAssocWeightNoDuplicateEdges(t *testing.T) {
	store := newV2Store(t)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	eng1 := &storage.Engram{Concept: "src", Content: "source"}
	id1, err := store.WriteEngram(ctx, ws, eng1)
	require.NoError(t, err)
	eng2 := &storage.Engram{Concept: "dst", Content: "dest"}
	id2, err := store.WriteEngram(ctx, ws, eng2)
	require.NoError(t, err)

	require.NoError(t, store.WriteAssociation(ctx, ws, id1, id2, &storage.Association{TargetID: id2, Weight: 0.3}))
	require.NoError(t, store.UpdateAssocWeight(ctx, ws, id1, id2, 0.5, 0))
	require.NoError(t, store.UpdateAssocWeight(ctx, ws, id1, id2, 0.7, 0))
	require.NoError(t, store.UpdateAssocWeight(ctx, ws, id1, id2, 0.9, 0))

	assocMap, err := store.GetAssociations(ctx, ws, []storage.ULID{id1}, 100)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}
	got := assocMap[id1]
	count := 0
	for _, a := range got {
		if a.TargetID == id2 {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 edge for pair (id1,id2), got %d — old weight keys not cleaned up", count)
	}

	if len(got) > 0 && got[0].Weight != 0.9 {
		t.Errorf("expected weight 0.9 after updates, got %v", got[0].Weight)
	}
}

func TestWriteReadDreamState(t *testing.T) {
	s := newV2Store(t)
	ws := s.VaultPrefix("dream")
	_, err := s.CreateEmptyVault("dream")
	require.NoError(t, err)
	_, found, err := s.GetDreamState(t.Context(), ws)
	require.NoError(t, err)
	require.False(t, found)
	for _, want := range []codec.DreamState{{LastDreamAtNs: 1700000000000000000, EngramsAtDream: 47}, {LastDreamAtNs: 1800000000000000000, EngramsAtDream: 72}} {
		require.NoError(t, s.PutDreamState(t.Context(), ws, want))
		got, found, err := s.GetDreamState(t.Context(), ws)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, want, got)
	}
}
