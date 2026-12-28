package consolidation

import (
	"context"
	"fmt"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestDedup_ConcurrentForgetOfRepresentativeSticks(t *testing.T) {
	store, db, cleanup := testStoreWithDB(t)
	defer cleanup()

	ctx := context.Background()
	vault := "dedup_concurrent_forget"
	wsPrefix := store.ResolveVaultPrefix(vault)
	embed := []float32{0, 1, 0, 0}

	repID := writeEngramWithEmbedding(t, ctx, store, db, wsPrefix, &storage.Engram{
		Concept: "rep", Content: "hive scale reading logged", Confidence: 0.9, Relevance: 0.9,
		Stability: 30, Embedding: embed, AccessCount: 5,
	})
	for i := 0; i < 3; i++ {
		writeEngramWithEmbedding(t, ctx, store, db, wsPrefix, &storage.Engram{
			Concept: fmt.Sprintf("dup-%c", 'a'+i), Content: "hive scale reading logged",
			Confidence: 0.5, Relevance: 0.5, Stability: 30, Embedding: embed,
		})
	}

	_, candidates, err := scanDedupVault(ctx, store, wsPrefix, vault)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SoftDelete(ctx, wsPrefix, repID); err != nil {
		t.Fatal(err)
	}

	w := NewWorker(&mockEngineInterface{store: store})
	report := &ConsolidationReport{Vault: vault}
	if err := w.deduplicate(ctx, store, wsPrefix, report, vault, candidates); err != nil {
		t.Fatal(err)
	}
	if report.MergedEngrams != 3 {
		t.Fatalf("merged %d, want 3", report.MergedEngrams)
	}

	rep, err := store.GetEngramUncached(ctx, wsPrefix, repID)
	if err != nil {
		t.Fatal(err)
	}
	if rep.State != storage.StateSoftDeleted {
		t.Fatalf("representative state = %v after a forget committed during the pass: dedup's frequency bump reverted it", rep.State)
	}
	if rep.AccessCount != 5+3 {
		t.Fatalf("representative AccessCount = %d, want 8", rep.AccessCount)
	}
}
