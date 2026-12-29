package fts

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

func TestReindexEngram_IsStatsNeutral(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("reindex-neutral")

	for i := range 5 {
		id := [16]byte{byte(i + 1)}
		writeDocument(t, store, ws, id, "migration plan", "", "the plan covers the staged rollout", nil)
	}

	target := [16]byte{99}
	const concept = "migration plan"
	const content = "the plan covers the staged rollout and the rollback drill"

	prev := Document{Concept: concept, Content: content, Tags: []string{"zebrafish", "rollout"}}
	writeDocument(t, store, ws, target, prev.Concept, prev.CreatedBy, prev.Content, prev.Tags)

	statsBefore, err := idx.V2Stats(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	type dfSnap struct {
		df      uint64
		missing bool
	}
	before := map[string]dfSnap{}
	for _, w := range []string{"plan", "rollback", "rollout", "zebrafish", "antelope"} {
		df, missing := keywordFrequency(t, store, ws, w)
		before[w] = dfSnap{df, missing}
	}
	if before["zebrafish"].missing || before["zebrafish"].df != 1 {
		t.Fatalf("precondition: df(zebrafish) = %v (missing=%v), want 1", before["zebrafish"].df, before["zebrafish"].missing)
	}
	if !before["antelope"].missing {
		t.Fatalf("precondition: df(antelope) exists (%d) before it was ever indexed", before["antelope"].df)
	}

	next := Document{Concept: concept, Content: content, Tags: []string{"antelope", "rollout"}}
	if err := store.UpdateTags(t.Context(), ws, target, next.Tags); err != nil {
		t.Fatalf("ReindexEngram: %v", err)
	}

	statsAfter, err := idx.V2Stats(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if statsAfter.TotalDocs != statsBefore.TotalDocs {
		t.Errorf("TotalEngrams %d → %d across a retag, want unchanged (a retag adds no document to the corpus)",
			statsBefore.TotalDocs, statsAfter.TotalDocs)
	}
	if statsAfter.AvgDocLen() != statsBefore.AvgDocLen() {
		t.Errorf("AvgDocLen %v → %v across a retag, want unchanged", statsBefore.AvgDocLen(), statsAfter.AvgDocLen())
	}

	for _, w := range []string{"plan", "rollback", "rollout"} {
		df, missing := keywordFrequency(t, store, ws, w)
		if missing || df != before[w].df {
			t.Errorf("df(%s) %d → %d (missing=%v) across a retag, want unchanged — the term is in both the old and the new document",
				w, before[w].df, df, missing)
		}
	}

	if df, missing := keywordFrequency(t, store, ws, "zebrafish"); !missing || df != before["zebrafish"].df-1 {
		t.Errorf("df(zebrafish) %d → %d (missing=%v), want %d — the tag left the document",
			before["zebrafish"].df, df, missing, before["zebrafish"].df-1)
	}
	if df, missing := keywordFrequency(t, store, ws, "antelope"); missing || df != 1 {
		t.Errorf("df(antelope) = %d (missing=%v), want 1 — the tag entered the document", df, missing)
	}
}

// TestReindexEngram_ScoreSurvivesRepeatedRetags is the same defect from the other
// end: the symptom, not the arithmetic. A memory queried on its own UNCHANGED
// content must not get harder to find because its owner keeps curating its tags —
// and this tool's own description advertises exactly that pattern
// ("mutable tag conventions such as due:<ISO-date>"), so an agent maintaining a
// daily due: tag crosses ten retags in under two weeks.
//
// Measured with the delete-then-index pair on a 60-engram corpus:
//
//	retags=  0 score=0.4357
//	retags=  1 score=0.4002      -8.1% from ONE retag
//	retags= 10 score=0.2696      below a 0.3 default threshold
//	retags= 40 score=0.1446
func TestReindexEngram_ScoreSurvivesRepeatedRetags(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("reindex-score")
	ctx := context.Background()

	for i := range 59 {
		id := [16]byte{byte(i/250 + 1), byte(i%250 + 1)}
		writeDocument(t, store, ws, id, "release notes", "", "the release notes describe the deployment steps", nil)
	}

	target := [16]byte{200, 200}
	const concept = "capacitor recalibration"
	const content = "the zorbfluke procedure needs a torque wrench and a steady hand"
	doc := Document{Concept: concept, Content: content, Tags: []string{"due:2026-01-01"}}
	writeDocument(t, store, ws, target, doc.Concept, doc.CreatedBy, doc.Content, doc.Tags)

	// One rare term the target really has plus one the corpus has never seen —
	// the shape a real recall takes, and the shape COG-24 calibrates.
	const query = "zorbfluke plarfnog"
	scoreOf := func() float64 {
		hits, err := idx.Search(ctx, ws, query, 50)
		if err != nil {
			t.Fatalf("Search(%q): %v", query, err)
		}
		for _, h := range hits {
			if h.ID == target {
				return h.Score
			}
		}
		t.Fatalf("target absent from results for %q", query)
		return 0
	}

	// Baseline is taken AFTER one retag so the comparison isn't confounded by the
	// tag token count changing between "no tags" and "one tags-field token set".
	prev := doc
	next := doc
	next.Tags = []string{"due:2026-02-02"}
	if err := store.UpdateTags(ctx, ws, target, next.Tags); err != nil {
		t.Fatalf("ReindexEngram(baseline): %v", err)
	}
	prev = next
	baseline := scoreOf()

	// Same shape of tag, 40 more times — the due:<ISO-date> treadmill.
	for i := range 40 {
		next = prev
		next.Tags = []string{"due:2026-03-" + twoDigit(i+1)}
		if err := store.UpdateTags(ctx, ws, target, next.Tags); err != nil {
			t.Fatalf("ReindexEngram(retag %d): %v", i, err)
		}
		prev = next
	}

	after := scoreOf()
	t.Logf("score after 1 retag = %.4f; after 41 retags = %.4f", baseline, after)
	if after < baseline*0.99 {
		t.Errorf("score decayed from %.4f to %.4f over 40 retags (%.1f%% loss) — a retag must not make the engram harder to find by its own unchanged content",
			baseline, after, 100*(baseline-after)/baseline)
	}
}

// twoDigit renders 1..99 zero-padded, so every generated due: tag tokenizes to
// the same number of terms and only the day component's membership changes.
func twoDigit(n int) string {
	return string([]byte{byte('0' + n/10), byte('0' + n%10)})
}

func keywordFrequency(t *testing.T, store *v2bridge.Store, ws [8]byte, term string) (uint64, bool) {
	t.Helper()
	v, err := store.Pin(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	df, ok, err := v.Keywords().TermDF(term)
	if err != nil {
		t.Fatal(err)
	}
	return df, !ok
}

func TestReindexMovesAWordBetweenFields(t *testing.T) {
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	idx := NewV2Index(store)
	ws := store.VaultPrefix("fields")
	id := [16]byte{1}
	writeDocument(t, store, ws, id, "orchard", "", "market", []string{"orchid"})
	require.NoError(t, store.EditInput(t.Context(), ws, &storage.Engram{ID: id, Concept: "market", Content: "orchard orchard"}))
	require.NoError(t, store.UpdateTags(t.Context(), ws, id, nil))
	v, err := store.Pin(t.Context(), ws)
	require.NoError(t, err)
	defer v.Close()
	ledger, found, err := v.Keywords().DocLedger(id)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, ledger.Terms, 2)
	for _, term := range ledger.Terms {
		if term.Term == "orchard" {
			require.Equal(t, [5]uint16{3: 2}, term.FieldCounts)
		}
	}
	requireAllFound(t, idx, ws, "orchard", 1, "after edit")
	requireAllFound(t, idx, ws, "orchid", 0, "after edit")
}
