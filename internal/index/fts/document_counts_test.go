package fts

import (
	"testing"

	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestIndexCountsTermsOncePerDocumentAndVault(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	const perVault = 100
	orchard, ledger := store.VaultPrefix("orchard"), store.VaultPrefix("ledger")
	for i := range perVault * 2 {
		ws := orchard
		if i/10%2 == 1 {
			ws = ledger
		}
		id := [16]byte{byte(i + 1)}
		doc := Document{Concept: "orchard", Tags: []string{"orchard"}}
		if ws == ledger {
			doc = Document{Concept: "ledger", Content: "ledger ledger", Tags: []string{"ledger"}}
		}
		writeDocument(t, store, ws, id, doc.Concept, doc.CreatedBy, doc.Content, doc.Tags)
	}
	for _, tt := range []struct {
		ws     [8]byte
		word   string
		other  string
		length float64
	}{
		{orchard, "orchard", "ledger", 2},
		{ledger, "ledger", "orchard", 4},
	} {
		stats, err := idx.V2Stats(t.Context(), tt.ws)
		if err != nil {
			t.Fatal(err)
		}
		df, missing := keywordFrequency(t, store, tt.ws, tt.word)
		if missing || df != perVault || stats.TotalDocs != perVault || stats.AvgDocLen() != tt.length {
			t.Fatalf("%s: df=%d, stats=%+v, want %d documents of length %v", tt.word, df, stats, perVault, tt.length)
		}
		requireAllFound(t, idx, tt.ws, tt.word, perVault, "after commit")
		requireAllFound(t, idx, tt.ws, tt.other, 0, "after commit")
	}
}
