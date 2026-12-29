package fts

import (
	"context"
	"fmt"
	"testing"

	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

const idfTestTerm = "velmora"

func idfTestDoc(i int) (id [16]byte, concept, content string, tags []string) {
	id = [16]byte{0xA0, byte(i)}
	return id, fmt.Sprintf("Velmora ledger %d", i),
		fmt.Sprintf("Port Velmora keeps ledger number %d on the east quay.", i),
		[]string{"velmora"}
}

func requireAllFound(t *testing.T, idx *Index, ws [8]byte, query string, want int, when string) {
	t.Helper()
	res, err := idx.Search(context.Background(), ws, query, 100)
	if err != nil {
		t.Fatalf("%s: Search(%q): %v", when, query, err)
	}
	if len(res) != want {
		t.Fatalf("%s: Search(%q) matched %d documents, want %d — the word is in all %d and has %d postings on disk",
			when, query, len(res), want, want, want)
	}
	for _, r := range res {
		if r.Score <= 0 {
			t.Fatalf("%s: Search(%q) scored a matching document %v, want > 0", when, query, r.Score)
		}
	}
}

func TestSearch_StraddlingAnIndexDoesNotPoisonTheTerm(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("straddle")
	write := func(i int) {
		id, concept, content, tags := idfTestDoc(i)
		writeDocument(t, store, ws, id, concept, "", content, tags)
	}
	for i := 1; i <= 7; i++ {
		write(i)
	}
	snapshot, err := store.Pin(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	stats, err := snapshot.Keywords().Stats()
	if err != nil {
		t.Fatal(err)
	}
	staleN := stats.TotalDocs
	if staleN != 7 {
		t.Fatalf("setup: N = %v, want 7", staleN)
	}

	write(8)

	if df, ok, err := snapshot.Keywords().TermDF(idfTestTerm); err != nil || !ok || df != staleN {
		t.Fatalf("pinned frequency = %d, present=%v, error=%v", df, ok, err)
	}
	if df, missing := keywordFrequency(t, store, ws, idfTestTerm); missing || df != 8 {
		t.Fatalf("latest frequency = %d, missing=%v", df, missing)
	}

	requireAllFound(t, idx, ws, idfTestTerm, 8, "first search after the straddle")

	for i := 0; i < 5; i++ {
		writeDocument(t, store, ws, [16]byte{0xB0, byte(i)}, "Thrennic kiln", "", "The Thrennic glassworks fires a kiln.", []string{"glassworks"})
	}
	requireAllFound(t, idx, ws, idfTestTerm, 8, "search after unrelated writes")
}

// TestSearch_ScoreDoesNotDependOnSearchHistory needs no race: one process
// searches early, the corpus grows, and the same committed index must score a
// query the same for that process as for one that has just started.
//
// The target holds a rare word in its concept (full coverage) and a commoner
// word once in its content (partial coverage), so the two words' relative IDF
// decides the score. An IDF remembered from a one-document corpus weighs the
// rare word like a common one.
func TestSearch_ScoreDoesNotDependOnSearchHistory(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	ws := store.VaultPrefix("history")
	ctx := context.Background()

	longLived := NewV2Index(store)
	target := [16]byte{0xC0, 1}
	writeDocument(t, store, ws, target, "zarquon", "", "one widget crate was counted beside the east quay ledger today", nil)

	// An early search, when the corpus is one document.
	if _, err := longLived.Search(ctx, ws, "zarquon", 10); err != nil {
		t.Fatal(err)
	}

	// The corpus grows; none of the new documents holds "zarquon", a third hold
	// "widget".
	for i := 0; i < 12; i++ {
		content := "the tide office logged a barge at dusk"
		if i%3 == 0 {
			content = "a widget crate was logged at dusk"
		}
		writeDocument(t, store, ws, [16]byte{0xC1, byte(i)}, "harbor tally", "", content, nil)
	}

	const q = "zarquon widget"
	scoreOf := func(idx *Index) float64 {
		res, err := idx.Search(ctx, ws, q, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range res {
			if r.ID == target {
				return r.Score
			}
		}
		t.Fatalf("Search(%q) did not return the target document", q)
		return 0
	}

	got, want := scoreOf(longLived), scoreOf(NewV2Index(store))
	if got != want {
		t.Fatalf("Search(%q) scored the same document %.4f in a process that searched earlier and %.4f in one that just started — the score must be a function of the committed index only", q, got, want)
	}
}
