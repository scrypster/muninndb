package consolidation

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func dreamVector(axis int, components ...float32) []float32 {
	vector := make([]float32, 20)
	copy(vector[axis:], components)
	return vector
}

func dreamRows(size int) []storage.Engram {
	rows := make([]storage.Engram, size)
	for i := range rows {
		rows[i] = storage.Engram{
			Concept: "unique", Content: "unrelated note", Confidence: .8, Relevance: .7, Stability: 25,
			Embedding: dreamVector(i, 1),
		}
	}
	rows[0].Content = "The capital of France is Paris."
	rows[1].Content = "Paris is the capital of France."
	rows[1].Confidence = .5
	rows[1].Embedding = dreamVector(0, .97, .243105)
	return rows
}

func writeDreamRows(t *testing.T, vault string, rows []storage.Engram) (*Worker, []storage.ULID) {
	t.Helper()
	store, cleanup := testStore(t)
	t.Cleanup(cleanup)
	ws := store.ResolveVaultPrefix(vault)
	items := make([]storage.EngramBatchItem, len(rows))
	for i := range rows {
		items[i] = storage.EngramBatchItem{WSPrefix: ws, Engram: &rows[i]}
	}
	ids, errs := store.WriteEngramBatch(t.Context(), items)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("write row %d: %v", i, err)
		}
	}
	return NewWorker(&mockEngineInterface{store: store}), ids
}

func runDream(t *testing.T, w *Worker, vault string, dry bool) *DreamReport {
	t.Helper()
	report, err := w.DreamOnce(t.Context(), DreamOpts{Scope: vault, Force: true, DryRun: dry})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Reports) != 1 {
		t.Fatalf("got %d reports, want one", len(report.Reports))
	}
	r := report.Reports[0]
	if r.Orient == nil || len(r.Errors) > 0 || r.DryRun != dry {
		t.Fatalf("incomplete report: %+v", r)
	}
	return report
}

func TestDream_DedupGuard(t *testing.T) {
	for _, tc := range []struct {
		vault                            string
		embedded, withoutVector, minimum int
		retire                           storage.LifecycleState
		eligible                         int
		wantMerges                       int
		protected                        bool
	}{
		{vault: "small", embedded: 9, eligible: 9},
		{vault: "just-enough", embedded: 20, eligible: 20, wantMerges: 1},
		{vault: "paralegal-notes", embedded: 20, eligible: 20, wantMerges: 1},
		{vault: "legal/contracts", embedded: 20, eligible: 20, protected: true},
		{vault: "below-limit", embedded: 15, minimum: 20, eligible: 15},
		{vault: "above-limit", embedded: 15, minimum: 10, eligible: 15, wantMerges: 1},
		{vault: "missing-embeddings", embedded: 8, withoutVector: 17, eligible: 8},
		{vault: "archived", embedded: 20, retire: storage.StateArchived, eligible: 19},
		{vault: "deleted", embedded: 20, retire: storage.StateSoftDeleted, eligible: 19},
	} {
		t.Run(tc.vault, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			rows := dreamRows(tc.embedded)
			for range tc.withoutVector {
				rows = append(rows, storage.Engram{Concept: "unembedded", Content: "no embedding"})
			}
			w, ids := writeDreamRows(t, tc.vault, rows)
			store := w.Engine.Store()
			ws := store.ResolveVaultPrefix(tc.vault)
			if tc.minimum != 0 {
				w.MinDedupVaultSize = tc.minimum
			}
			last := len(ids) - 1
			switch tc.retire {
			case storage.StateArchived:
				if _, err := store.CompareAndSet(ctx, ws, ids[last], storage.CASCondition{}, storage.CASMutation{State: &tc.retire}); err != nil {
					t.Fatal(err)
				}
			case storage.StateSoftDeleted:
				if err := store.SoftDelete(ctx, ws, ids[last]); err != nil {
					t.Fatal(err)
				}
			}
			for _, dry := range []bool{true, false} {
				report := runDream(t, w, tc.vault, dry)
				r := report.Reports[0]
				if r.Orient.EngramCount != len(rows) || r.Orient.WithEmbed != tc.eligible {
					t.Errorf("dry=%t: summary %+v, want %d of %d eligible", dry, r.Orient, tc.eligible, len(rows))
				}
				if tc.protected {
					if len(report.Skipped) != 1 || report.Skipped[0] != tc.vault || r.LegalSkipped != len(rows) {
						t.Errorf("expected protected vault, skipped %v, rows %d", report.Skipped, r.LegalSkipped)
					}
				} else if len(report.Skipped) > 0 {
					t.Errorf("unexpected skip: %v", report.Skipped)
				}
				if r.DedupClusters != tc.wantMerges || r.MergedEngrams != tc.wantMerges {
					t.Errorf("dry=%t: clusters=%d merged=%d, want %d of each", dry, r.DedupClusters, r.MergedEngrams, tc.wantMerges)
				}
				for i, id := range ids {
					eng, err := store.GetEngramUncached(ctx, ws, id)
					if err != nil {
						t.Fatal(err)
					}
					want := storage.StateActive
					if i == 1 && !dry && tc.wantMerges == 1 {
						want = storage.StateArchived
					}
					if i == last && tc.retire != 0 {
						want = tc.retire
					}
					if eng.State != want {
						t.Errorf("dry=%t row %d state=%s, want %s", dry, i, eng.State, want)
					}
				}
			}
		})
	}
}

func TestDream_NearDuplicates_NotAutoMerged(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold float32
		merges    int
	}{
		{"default", 0, 1},
		{"strict", .99, 0},
		{"explicit-lower", .85, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const vault = "match-quality"
			rows := dreamRows(20)
			rows[2].Content = "Tony works as an engineer in Dublin."
			rows[3].Content = "Tony is a software developer based in Dublin."
			rows[3].Embedding = dreamVector(2, .90, .43589)
			rows[3].Confidence = .5
			rows[4].Content = "The limit was 1000 requests."
			rows[5].Content = "The limit is 2000 requests."
			rows[5].Embedding = dreamVector(4, 1)
			rows[6].CreatedAt = time.Unix(1600000000, 0)
			rows[6].LastAccess = rows[6].CreatedAt
			rows[6].AccessCount = 1
			w, ids := writeDreamRows(t, vault, rows)
			w.DedupThreshold = tc.threshold
			r := runDream(t, w, vault, false).Reports[0]
			if r.Orient.WithEmbed != 20 || r.DedupClusters != tc.merges+1 || r.DedupSeparated != 1 || r.MergedEngrams != tc.merges {
				t.Errorf("got %d embedded, %d clusters, %d separated, %d merged; want 20, %d, 1, %d", r.Orient.WithEmbed, r.DedupClusters, r.DedupSeparated, r.MergedEngrams, tc.merges+1, tc.merges)
			}
			store := w.Engine.Store()
			ws := store.ResolveVaultPrefix(vault)
			for i, id := range ids {
				eng, err := store.GetEngramUncached(t.Context(), ws, id)
				if err != nil {
					t.Fatal(err)
				}
				want := storage.StateActive
				if i == 1 && tc.merges >= 1 || i == 3 && tc.merges == 2 {
					want = storage.StateArchived
				}
				if eng.State != want {
					t.Errorf("row %d (%s) state=%s, want %s", i, rows[i].Content, eng.State, want)
				}
			}
		})
	}
}

func TestDream_DryRunPreservesRecallRecency(t *testing.T) {
	const vault = "recency"
	w, ids := writeDreamRows(t, vault, dreamRows(20))
	store := w.Engine.Store()
	ws := store.ResolveVaultPrefix(vault)
	if _, err := store.GetEngram(t.Context(), ws, ids[0]); err != nil {
		t.Fatal(err)
	}
	before := make([]int64, len(ids))
	for i, id := range ids {
		before[i] = store.EngramLastAccessNs(ws, id)
	}
	runDream(t, w, vault, true)
	for i, id := range ids {
		if after := store.EngramLastAccessNs(ws, id); after != before[i] {
			t.Fatalf("dry run changed row %d recall timestamp from %d to %d", i, before[i], after)
		}
	}
}
