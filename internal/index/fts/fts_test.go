package fts

import (
	"context"
	"math"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

// TestIndexEngramUpdatesStats verifies that IndexEngram updates per-term document
// frequency and global stats so that BM25 search returns non-zero scores.
//
// Regression: IndexEngram wrote posting keys but did not write TermStats (df)
// or call UpdateStats. This caused getIDF to return 0 for all terms, making
// every BM25 score 0 and Search return no results.
func TestIndexEngramUpdatesStats(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	id := [16]byte{1}
	writeDocument(t, store, ws, id, "Go programming language", "", "Go is a compiled language", []string{"golang"})
	stats, err := idx.V2Stats(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalDocs == 0 {
		t.Errorf("TotalEngrams = 0, want >= 1 after IndexEngram")
	}
	if stats.TotalTokenLen == 0 {
		t.Errorf("AvgDocLen = 0, want > 0 after IndexEngram")
	}

	// Search must return results with non-zero scores
	results, err := idx.Search(ctx, ws, "compiled language", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("Search returned 0 results, want >= 1")
	}
	if results[0].Score <= 0 {
		t.Errorf("results[0].Score = %v, want > 0", results[0].Score)
	}
}

// TestFTSRankingOrder verifies that the most relevant document ranks first.
func TestFTSRankingOrder(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	id1 := [16]byte{1}
	id2 := [16]byte{2}
	id3 := [16]byte{3}

	writeDocument(t, store, ws, id1, "Go programming language", "", "Go is a statically typed compiled language", []string{"golang", "compiled"})
	writeDocument(t, store, ws, id2, "PostgreSQL database", "", "PostgreSQL is a relational database system", []string{"database", "sql"})
	writeDocument(t, store, ws, id3, "Machine learning", "", "Machine learning algorithms learn from data", []string{"ml", "ai"})

	// Query about compiled language should rank Go first
	results, err := idx.Search(ctx, ws, "compiled programming language", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("Search returned 0 results")
	}
	if results[0].ID != id1 {
		t.Errorf("top result ID = %x, want %x (Go engram)", results[0].ID, id1)
	}

	// Query about database should rank PostgreSQL first
	results, err = idx.Search(ctx, ws, "relational database SQL", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("Search returned 0 results")
	}
	if results[0].ID != id2 {
		t.Errorf("top result ID = %x, want %x (PostgreSQL engram)", results[0].ID, id2)
	}
}

// TestFTSMultipleEngrams verifies df increments correctly across multiple engrams.
func TestFTSMultipleEngrams(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("test")
	ctx := context.Background()

	// Index 3 engrams all containing the word "system"
	for i := 0; i < 3; i++ {
		id := [16]byte{byte(i + 1)}
		writeDocument(t, store, ws, id, "system concept", "", "this is a system component", nil)
	}

	stats, err := idx.V2Stats(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalDocs != 3 {
		t.Errorf("TotalEngrams = %d, want 3", stats.TotalDocs)
	}

	results, err := idx.Search(ctx, ws, "system component", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 3 {
		t.Errorf("Search returned %d results, want 3", len(results))
	}
}

func TestFTS_DeleteEngram(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("del-test")
	ctx := context.Background()

	id := [16]byte{0xDE, 0xAD, 0xBE, 0xEF}
	concept := "deletable engram concept"
	createdBy := "test-author"
	content := "this engram contains unique deletable content for search"
	tags := []string{"delete", "test"}

	// Step 1: Index the engram.
	writeDocument(t, store, ws, id, concept, createdBy, content, tags)

	// Step 2: Search — expect to find the engram (at least 1 result containing id).
	results, err := idx.Search(ctx, ws, "deletable content", 10)
	if err != nil {
		t.Fatalf("Search before delete: %v", err)
	}
	foundBefore := false
	for _, r := range results {
		if r.ID == id {
			foundBefore = true
			break
		}
	}
	if !foundBefore {
		t.Fatal("expected to find engram before DeleteEngram, but it was not in results")
	}

	// Step 3: Delete the engram from the FTS index.
	if _, err := store.DeleteEngram(ctx, ws, id); err != nil {
		t.Fatalf("DeleteEngram: %v", err)
	}

	// Step 4: Search again — expect 0 results for that id.
	results, err = idx.Search(ctx, ws, "deletable content", 10)
	if err != nil {
		t.Fatalf("Search after delete: %v", err)
	}
	for _, r := range results {
		if r.ID == id {
			t.Errorf("engram id %x still appears in search results after DeleteEngram", id)
		}
	}
}

func TestFTS_DeleteEngram_NotIndexed(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	ws := store.VaultPrefix("del-noop-test")
	neverIndexedID := [16]byte{0xFF, 0xEE, 0xDD, 0xCC}
	_, err := store.DeleteEngram(t.Context(), ws, neverIndexedID)
	if err != nil {
		t.Errorf("DeleteEngram on never-indexed id with empty fields: expected nil error, got %v", err)
	}
}

// TestMultiFieldPostingNoOverwrite verifies that a term appearing in multiple
// fields (concept AND content) contributes scores from both fields, not just
// the last one written. Before the fix, FTSPostingKey had no field byte and
// the last field's batch.Set overwrote all earlier ones.
func TestMultiFieldPostingNoOverwrite(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("multifield")
	ctx := context.Background()

	// "rocket" appears in both concept and content — both fields should contribute.
	id1 := [16]byte{1}
	writeDocument(t, store, ws, id1, "rocket science", "", "the rocket launches at dawn", nil)

	// id2 has "rocket" only in content.
	id2 := [16]byte{2}
	writeDocument(t, store, ws, id2, "space travel", "", "the rocket propels us forward", nil)

	results, err := idx.Search(ctx, ws, "rocket", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) < 2 {
		t.Fatalf("Search returned %d results, want 2", len(results))
	}
	// id1 has "rocket" in concept (weight 3.0) + content (weight 1.0) → higher score.
	// id2 has "rocket" only in content (weight 1.0) → lower score.
	if results[0].ID != id1 {
		t.Errorf("top result = %x, want id1 (%x); multi-field boost not applied", results[0].ID, id1)
	}
	if results[0].Score <= results[1].Score {
		t.Errorf("id1 score %v <= id2 score %v; expected multi-field boost", results[0].Score, results[1].Score)
	}
}

// TestIDFCacheVaultIsolation verifies that a term's IDF is per vault. It dates
// from when IDF values were memoized and the memo was keyed by term only:
// vault A's IDF for "robot" was returned for vault B's search, producing
// incorrect BM25 scores in multi-vault setups. The memo is gone (see getIDF);
// the property still has to hold.
func TestIDFCacheVaultIsolation(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	wsA := store.VaultPrefix("vault-a")
	wsB := store.VaultPrefix("vault-b")
	ctx := context.Background()

	// vault-a: index 10 engrams, only 1 contains "robot" → high IDF (rare term)
	for i := 0; i < 9; i++ {
		id := [16]byte{byte(i + 1)}
		writeDocument(t, store, wsA, id, "unrelated topic", "", "cooking baking gardening", nil)
	}
	idRobotA := [16]byte{10}
	writeDocument(t, store, wsA, idRobotA, "robot", "", "robot automation", nil)

	// vault-b: index 3 engrams, all contain "robot" → low IDF (common term)
	for i := 0; i < 3; i++ {
		id := [16]byte{byte(i + 20)}
		writeDocument(t, store, wsB, id, "robot", "", "robot", nil)
	}

	// Warm the IDF cache for vault-a by running a search.
	_, _ = idx.Search(ctx, wsA, "robot", 10)

	// vault-b IDF for "robot" must be lower than vault-a's (it's common in vault-b).
	idf := func(ws [8]byte) float64 {
		v, err := store.Pin(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		stats, err := v.Keywords().Stats()
		if err != nil {
			t.Fatal(err)
		}
		df, ok, err := v.Keywords().TermDF("robot")
		if err != nil || !ok {
			t.Fatalf("robot df: found=%t err=%v", ok, err)
		}
		return math.Log((float64(stats.TotalDocs) + 1) / (float64(df) + .5))
	}
	idfA, idfB := idf(wsA), idf(wsB)

	if idfA <= idfB {
		t.Errorf("idfA (%v) should be > idfB (%v): robot is rare in vault-a but common in vault-b", idfA, idfB)
	}
}

// TestSearch_TiedScoresAtTopKAreDeterministic pins which tied documents
// survive the topK cut. Search accumulates scores in a Go map and used to sort
// on score alone, so when more than topK documents tie (common: coverage is
// capped at 1.0 per term, so every document containing all query terms in the
// same fields scores identically) the survivors were whatever map iteration
// order produced — a different candidate SET on every identical call. Ties now
// break on DESCENDING ID (newest ULID first — the one tie rule recall uses at
// every cut and at the final sort, honest clock increment 1), so the result is
// a pure function of index + query and the cut keeps the newest of a set of
// equals.
func TestSearch_TiedScoresAtTopKAreDeterministic(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("tie-test")
	ctx := context.Background()

	const n, topK = 40, 10
	for i := 0; i < n; i++ {
		// Identical text: every document scores exactly the same.
		id := [16]byte{0x01, byte(i)}
		writeDocument(t, store, ws, id, "waterbar cleared", "", "the crew cleared the waterbar", nil)
	}

	var want []ScoredID
	for call := 0; call < 20; call++ {
		got, err := idx.Search(ctx, ws, "waterbar cleared", topK)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(got) != topK {
			t.Fatalf("Search returned %d results, want %d", len(got), topK)
		}
		if call == 0 {
			want = got
			for i, r := range got {
				if r.ID != ([16]byte{0x01, byte(n - 1 - i)}) {
					t.Fatalf("tied result %d = %x, want the %d-th highest ID (ties break newest-first, on descending ID)", i, r.ID, i)
				}
			}
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("call %d: result %d = %x (%.6f), call 0 had %x (%.6f) — tied candidates selected nondeterministically",
					call, i, got[i].ID, got[i].Score, want[i].ID, want[i].Score)
			}
		}
	}
}

func writeDocument(t testing.TB, store *v2bridge.Store, ws [8]byte, id [16]byte, concept, createdBy, content string, tags []string) {
	t.Helper()
	if _, err := store.WriteEngram(t.Context(), ws, &storage.Engram{ID: id, Concept: concept, CreatedBy: createdBy, Content: content, Tags: tags}); err != nil {
		t.Fatal(err)
	}
}
