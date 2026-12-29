package storage_test

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestGetEngrams_Roundtrip(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("getengrams-roundtrip")

	id1 := writeTestEngram(t, store, ws, "concept-a", "content-a")
	id2 := writeTestEngram(t, store, ws, "concept-b", "content-b")
	id3 := writeTestEngram(t, store, ws, "concept-c", "content-c")

	results, err := store.GetEngrams(ctx, ws, []storage.ULID{id1, id2, id3})
	if err != nil {
		t.Fatalf("GetEngrams: %v", err)
	}

	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}

	expected := []struct {
		id      storage.ULID
		concept string
	}{
		{id1, "concept-a"},
		{id2, "concept-b"},
		{id3, "concept-c"},
	}
	for i, e := range expected {
		if results[i] == nil {
			t.Errorf("slot %d: expected non-nil engram for id %v", i, e.id)
			continue
		}
		if results[i].ID != e.id {
			t.Errorf("slot %d: ID mismatch: got %v, want %v", i, results[i].ID, e.id)
		}
		if results[i].Concept != e.concept {
			t.Errorf("slot %d: Concept mismatch: got %q, want %q", i, results[i].Concept, e.concept)
		}
	}
}

func TestGetEngrams_EmptyInput(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("getengrams-empty")

	results, err := store.GetEngrams(ctx, ws, []storage.ULID{})
	if err != nil {
		t.Fatalf("GetEngrams(empty): %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected empty result, got %d elements", len(results))
	}
}

func TestGetEngrams_DanglingID(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("getengrams-dangling")

	id1 := writeTestEngram(t, store, ws, "real-concept", "real-content")
	dangling := storage.NewULID() // never written

	results, err := store.GetEngrams(ctx, ws, []storage.ULID{id1, dangling})
	if err != nil {
		t.Fatalf("GetEngrams: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 result slots, got %d", len(results))
	}
	if results[0] == nil {
		t.Error("slot 0 (real id): expected non-nil engram")
	}
	if results[1] != nil {
		t.Errorf("slot 1 (dangling id): expected nil, got %+v", results[1])
	}
}

func TestUpdateMetadata_ChangesConfidence(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("updatemeta-confidence")

	id := writeTestEngram(t, store, ws, "meta-concept", "meta-content")

	metas, err := store.GetMetadata(ctx, ws, []storage.ULID{id})
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if len(metas) == 0 || metas[0] == nil {
		t.Fatal("GetMetadata returned nothing for newly-written engram")
	}

	updated := *metas[0]
	updated.Confidence = 0.5

	if err := store.UpdateMetadata(ctx, ws, id, &updated); err != nil {
		t.Fatalf("UpdateMetadata: %v", err)
	}

	eng, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram after UpdateMetadata: %v", err)
	}
	if eng.Confidence != 0.5 {
		t.Errorf("Confidence: got %v, want 0.5", eng.Confidence)
	}
}

func TestUpdateMetadata_NotFound(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("updatemeta-notfound")

	ghost := storage.NewULID()
	meta := &storage.EngramMeta{
		ID:         ghost,
		Confidence: 0.9,
		State:      storage.StateActive,
	}
	err := store.UpdateMetadata(ctx, ws, ghost, meta)
	if err == nil {
		t.Fatal("expected error when updating non-existent engram, got nil")
	}
}

func TestUpdateTags_ReplacesTags(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("updatetags-replace")

	eng := &storage.Engram{
		Concept: "tag-concept",
		Content: "tag-content",
		Tags:    []string{"a", "b"},
	}
	id, err := store.WriteEngram(ctx, ws, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	if err := store.UpdateTags(ctx, ws, id, []string{"c", "d"}); err != nil {
		t.Fatalf("UpdateTags: %v", err)
	}

	got, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram after UpdateTags: %v", err)
	}

	wantTags := map[string]bool{"c": true, "d": true}
	if len(got.Tags) != 2 {
		t.Errorf("expected 2 tags after update, got %d: %v", len(got.Tags), got.Tags)
	}
	for _, tag := range got.Tags {
		if !wantTags[tag] {
			t.Errorf("unexpected tag %q in updated engram", tag)
		}
	}
}

func TestUpdateTags_NotFound(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("updatetags-notfound")

	ghost := storage.NewULID()
	err := store.UpdateTags(ctx, ws, ghost, []string{"tag1"})
	if err == nil {
		t.Fatal("expected error when updating tags of non-existent engram, got nil")
	}
}

func TestUpdateTags_RejectedTagDoesNotPoisonCache(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("updatetags-cache-poison")

	eng := &storage.Engram{
		Concept: "release checklist",
		Content: "the checklist covers the staged rollout",
		Tags:    []string{"env:prod"},
	}
	id, err := store.WriteEngram(ctx, ws, eng)
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	if _, err := store.GetEngram(ctx, ws, id); err != nil {
		t.Fatalf("GetEngram (warm cache): %v", err)
	}

	rejected := []string{"env:sta\x00ging"}
	if err := store.UpdateTags(ctx, ws, id, rejected); err == nil {
		t.Fatal("UpdateTags with a NUL byte in a key:value tag's value returned nil, want rejection")
	}

	got, err := store.GetEngram(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEngram after the failed UpdateTags: %v", err)
	}
	if len(got.Tags) != 1 || got.Tags[0] != "env:prod" {
		t.Errorf("after a FAILED UpdateTags, GetEngram tags = %q, want [env:prod] — the cache is serving tags that were rejected and never committed", got.Tags)
	}
}

func TestGetEmbedding_NoEmbedding(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("getembedding-none")

	id := writeTestEngram(t, store, ws, "no-embed-concept", "no-embed-content")

	embedding, err := store.GetEmbedding(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEmbedding: %v", err)
	}
	if embedding != nil {
		t.Errorf("expected nil embedding, got slice of length %d", len(embedding))
	}
}

func TestGetEmbedding_Roundtrip(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("getembedding-roundtrip")

	want := []float32{0.1, 0.5, -0.3, 0.9, -0.7}
	eng := &storage.Engram{
		Concept:   "embed-concept",
		Content:   "embed-content",
		Embedding: want,
	}
	id, err := store.WriteEngram(ctx, ws, eng)
	if err != nil {
		t.Fatalf("WriteEngram with embedding: %v", err)
	}

	got, err := store.GetEmbedding(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetEmbedding: %v", err)
	}
	if got == nil {
		t.Fatal("expected non-nil embedding, got nil")
	}
	if len(got) != len(want) {
		t.Fatalf("embedding length mismatch: got %d, want %d", len(got), len(want))
	}
	const tolerance = 0.02
	for i := range want {
		diff := got[i] - want[i]
		if diff < 0 {
			diff = -diff
		}
		if diff > tolerance {
			t.Errorf("embedding[%d]: got %v, want %v (diff %v > tolerance %v)", i, got[i], want[i], diff, tolerance)
		}
	}
}

func TestGetEmbeddings_MatchesIndividualReads(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("getembeddings-batch")

	vecA := []float32{0.1, 0.5, -0.3, 0.9, -0.7}
	vecB := []float32{-0.2, 0.4, 0.6, -0.8, 0.1}

	idA, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "a", Content: "a-content", Embedding: vecA})
	if err != nil {
		t.Fatalf("WriteEngram A: %v", err)
	}
	idB, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "b", Content: "b-content", Embedding: vecB})
	if err != nil {
		t.Fatalf("WriteEngram B: %v", err)
	}
	idNoEmbed := writeTestEngram(t, store, ws, "no-embed", "no-embed-content")
	idUnknown := storage.NewULID()

	ids := []storage.ULID{idA, idNoEmbed, idB, idUnknown}
	batch, err := store.GetEmbeddings(ctx, ws, ids)
	if err != nil {
		t.Fatalf("GetEmbeddings: %v", err)
	}
	if len(batch) != len(ids) {
		t.Fatalf("GetEmbeddings returned %d entries, want %d", len(batch), len(ids))
	}

	for i, id := range ids {
		individual, err := store.GetEmbedding(ctx, ws, id)
		if err != nil {
			t.Fatalf("GetEmbedding(%d): %v", i, err)
		}
		if len(batch[i]) != len(individual) {
			t.Fatalf("id %d: batch len %d != individual len %d", i, len(batch[i]), len(individual))
		}
		for j := range individual {
			if batch[i][j] != individual[j] {
				t.Errorf("id %d component %d: batch %v != individual %v", i, j, batch[i][j], individual[j])
			}
		}
	}

	if len(batch[1]) != 0 {
		t.Errorf("expected empty embedding for engram with no embedding, got len %d", len(batch[1]))
	}
	if len(batch[3]) != 0 {
		t.Errorf("expected empty embedding for unknown id, got len %d", len(batch[3]))
	}

	const tolerance = 0.02
	for _, pair := range []struct {
		got, want []float32
	}{
		{batch[0], vecA},
		{batch[2], vecB},
	} {
		if len(pair.got) != len(pair.want) {
			t.Fatalf("length mismatch: got %d, want %d", len(pair.got), len(pair.want))
		}
		for i := range pair.want {
			diff := pair.got[i] - pair.want[i]
			if diff < 0 {
				diff = -diff
			}
			if diff > tolerance {
				t.Errorf("component %d: got %v, want %v (diff > tolerance)", i, pair.got[i], pair.want[i])
			}
		}
	}
}

func TestGetEmbeddings_Empty(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("getembeddings-empty")

	got, err := store.GetEmbeddings(ctx, ws, nil)
	if err != nil {
		t.Fatalf("GetEmbeddings(nil): %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected empty result for empty id slice, got len %d", len(got))
	}
}

func TestDeleteEngram_RemovesRecord(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("deleteengram-removes")

	id := writeTestEngram(t, store, ws, "to-delete", "will be gone")

	if _, err := store.GetEngram(ctx, ws, id); err != nil {
		t.Fatalf("GetEngram before delete: %v", err)
	}

	if _, err := store.DeleteEngram(ctx, ws, id); err != nil {
		t.Fatalf("DeleteEngram: %v", err)
	}

	_, err := store.GetEngram(ctx, ws, id)
	if err == nil {
		t.Fatal("expected error from GetEngram after delete, got nil")
	}
}

func TestDeleteEngram_RemovesLeaseSidecar(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("deleteengram-lease")

	id := writeTestEngram(t, store, ws, "leased", "will be deleted while leased")

	lease := storage.Lease{Owner: "hostA:sess1", Heartbeat: 1000, TTLSeconds: 60}
	if _, err := store.CompareAndSet(ctx, ws, id, storage.CASCondition{}, storage.CASMutation{Lease: &lease}); err != nil {
		t.Fatalf("CompareAndSet put lease: %v", err)
	}

	if _, err := store.DeleteEngram(ctx, ws, id); err != nil {
		t.Fatalf("DeleteEngram: %v", err)
	}

	got, err := store.GetLease(ctx, ws, id)
	if err != nil {
		t.Fatalf("GetLease after delete: %v", err)
	}
	if !got.IsZero() {
		t.Fatalf("expected lease sidecar to be gone after DeleteEngram, got %+v", got)
	}
}

func TestDeleteEngram_AutoCleansOrdinalKey(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("auto-ordinal-clean")

	parentEng := &storage.Engram{Concept: "parent", Content: "root"}
	parentID, err := store.WriteEngram(ctx, ws, parentEng)
	if err != nil {
		t.Fatal(err)
	}
	childEng := &storage.Engram{Concept: "child", Content: "leaf"}
	childID, err := store.WriteEngram(ctx, ws, childEng)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.WriteOrdinal(ctx, ws, parentID, childID, 1); err != nil {
		t.Fatal(err)
	}

	_, found, err := store.ReadOrdinal(ctx, ws, parentID, childID)
	if err != nil || !found {
		t.Fatalf("ordinal should exist after write: err=%v found=%v", err, found)
	}

	if _, err := store.DeleteEngram(ctx, ws, childID); err != nil {
		t.Fatalf("DeleteEngram: %v", err)
	}

	_, found, err = store.ReadOrdinal(ctx, ws, parentID, childID)
	if err != nil {
		t.Fatalf("ReadOrdinal after delete: %v", err)
	}
	if found {
		t.Error("ordinal key should be automatically removed when child engram is deleted")
	}
}

func TestDeleteEngram_AutoCleansParentOrdinalKeys(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("auto-parent-ordinal-clean")

	parentID, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "parent", Content: "root"})
	if err != nil {
		t.Fatal(err)
	}
	c1ID, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "child1", Content: "leaf1"})
	if err != nil {
		t.Fatal(err)
	}
	c2ID, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "child2", Content: "leaf2"})
	if err != nil {
		t.Fatal(err)
	}

	if err := store.WriteOrdinal(ctx, ws, parentID, c1ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteOrdinal(ctx, ws, parentID, c2ID, 2); err != nil {
		t.Fatal(err)
	}

	entries, err := store.ListChildOrdinals(ctx, ws, parentID)
	if err != nil {
		t.Fatalf("ListChildOrdinals before delete: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 child ordinals before delete, got %d", len(entries))
	}

	if _, err := store.DeleteEngram(ctx, ws, parentID); err != nil {
		t.Fatalf("DeleteEngram(parent): %v", err)
	}

	entries, err = store.ListChildOrdinals(ctx, ws, parentID)
	if err != nil {
		t.Fatalf("ListChildOrdinals after delete: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("expected 0 child ordinals after parent deleted, got %d", len(entries))
	}
}

func TestGetMetadata_ReturnNilForMissing(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("getmetadata-missing")

	id1 := writeTestEngram(t, store, ws, "exists-1", "content-1")
	id2 := writeTestEngram(t, store, ws, "exists-2", "content-2")

	missingID := storage.NewULID()

	metas, err := store.GetMetadata(ctx, ws, []storage.ULID{id1, id2, missingID})
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}

	if len(metas) != 3 {
		t.Fatalf("expected 3 metadata results, got %d", len(metas))
	}

	if metas[0] == nil {
		t.Error("slot 0 (id1): expected non-nil metadata")
	} else if metas[0].ID != id1 {
		t.Errorf("slot 0: ID mismatch: got %v, want %v", metas[0].ID, id1)
	}

	if metas[1] == nil {
		t.Error("slot 1 (id2): expected non-nil metadata")
	} else if metas[1].ID != id2 {
		t.Errorf("slot 1: ID mismatch: got %v, want %v", metas[1].ID, id2)
	}

	if metas[2] != nil {
		t.Errorf("slot 2 (missingID): expected nil, got %+v", metas[2])
	}
}
