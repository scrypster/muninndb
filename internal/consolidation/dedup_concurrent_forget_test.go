package consolidation

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestDedup_ConcurrentForgetOfRepresentativeSticks(t *testing.T) {
	store, _, cleanup := testStoreWithDB(t)
	defer cleanup()

	ctx := context.Background()
	vault := "dedup_concurrent_forget"
	wsPrefix := store.ResolveVaultPrefix(vault)
	embed := []float32{0, 1, 0, 0}

	repID := writeEngramWithEmbedding(t, ctx, store, nil, wsPrefix, &storage.Engram{
		Concept: "rep", Content: "hive scale reading logged", Confidence: 0.9, Relevance: 0.9,
		Stability: 30, Embedding: embed, AccessCount: 5,
	})
	for i := 0; i < 3; i++ {
		writeEngramWithEmbedding(t, ctx, store, nil, wsPrefix, &storage.Engram{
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
	if err := w.deduplicate(ctx, wsPrefix, report, candidates); err != nil {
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

func TestDedupOnlyAbsorbsLiveMembersOnce(t *testing.T) {
	ctx := t.Context()
	store, _, cleanup := testStoreWithDB(t)
	defer cleanup()
	idx := fts.NewV2Index(store)
	eng := engine.NewEngine(engine.EngineConfig{Store: store, FTSIndex: idx})
	defer eng.Stop()
	const vault = "dedup"
	ws := store.ResolveVaultPrefix(vault)
	var ids []storage.ULID
	for i, tag := range []string{"old", "shared", "discarded", "retired"} {
		row := &storage.Engram{
			Concept: "hive", Content: "hive scale reading", Tags: []string{tag},
			Confidence: 1 - float32(i)/10, Relevance: .8, Embedding: []float32{1, 0, 0},
		}
		id, err := store.WriteEngram(ctx, ws, row)
		if err != nil {
			t.Fatal(err)
		}
		if err := idx.IndexEngram(ws, id, row.Concept, row.CreatedBy, row.Content, row.Tags); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	_, candidates, err := scanDedupVault(ctx, store, ws, vault)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.UpdateTags(ctx, vault, ids[0], []string{"current", "shared"}); err != nil {
		t.Fatal(err)
	}
	if err := eng.UpdateTags(ctx, vault, ids[1], []string{"shared", "savannah"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SoftDelete(ctx, ws, ids[2]); err != nil {
		t.Fatal(err)
	}
	if err := eng.UpdateLifecycleState(ctx, vault, ids[3].String(), "archived"); err != nil {
		t.Fatal(err)
	}

	w := NewWorker(eng)
	for _, want := range []int{1, 0} {
		report := &ConsolidationReport{Vault: vault}
		if err := w.deduplicate(ctx, ws, report, candidates); err != nil {
			t.Fatal(err)
		}
		if len(report.Errors) > 0 || report.MergedEngrams != want {
			t.Fatalf("want %d merges, got %+v", want, report)
		}
	}
	rep, err := store.GetEngramUncached(ctx, ws, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if rep.AccessCount != 1 || !slices.Equal(rep.Tags, []string{"current", "shared", "savannah"}) {
		t.Fatalf("survivor count=%d tags=%v", rep.AccessCount, rep.Tags)
	}
	hits, err := idx.Search(ctx, ws, "savannah", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(hits, func(hit fts.ScoredID) bool { return hit.ID == ids[0] }) {
		t.Fatal("merged tag does not find survivor")
	}
}

type unreadableMember struct {
	*v2.Store
	key storage.ULID
}
type memberView struct {
	v2.View
	key storage.ULID
}
type memberReader struct {
	v2.MemoryReader
	key storage.ULID
}

func (b *unreadableMember) Pin(ctx context.Context, g policy.Grant) (v2.View, error) {
	v, err := b.Store.Pin(ctx, g)
	if err != nil || b.key == (storage.ULID{}) {
		return v, err
	}
	return memberView{v, b.key}, nil
}
func (v memberView) Memories() v2.MemoryReader { return memberReader{v.View.Memories(), v.key} }
func (r memberReader) Get(id [16]byte) (*codec.HeaderV2, string, bool, error) {
	if id == r.key {
		return nil, "", false, codec.ErrMalformedPayload
	}
	return r.MemoryReader.Get(id)
}

func TestDedupArchiveRequiresCompleteClusterWrite(t *testing.T) {
	for _, failure := range []string{"missing survivor", "unreadable last member"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			backend := &unreadableMember{Store: v2test.New(t)}
			store := v2bridge.New(backend, policy.NewSystemClock())
			const vault = "dedup"
			ws := store.ResolveVaultPrefix(vault)
			for range 3 {
				_, err := store.WriteEngram(ctx, ws, &storage.Engram{
					Concept: "hive", Content: "hive scale reading",
					Confidence: .9, Relevance: .8, Embedding: []float32{1, 0, 0},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			_, candidates, err := scanDedupVault(ctx, store, ws, vault)
			if err != nil || len(candidates) != 3 {
				t.Fatalf("scan returned %d candidates: %v", len(candidates), err)
			}
			if failure == "missing survivor" {
				_, err = store.DeleteEngram(ctx, ws, candidates[0].ID)
			} else {
				backend.key = candidates[2].ID
			}
			if err != nil {
				t.Fatal(err)
			}
			w := NewWorker(&mockEngineInterface{store: store})
			report := &ConsolidationReport{}
			if err := w.deduplicate(ctx, ws, report, candidates); err != nil {
				t.Fatal(err)
			}
			if report.MergedEngrams != 0 || len(report.Errors) != 1 {
				t.Fatalf("want one error and no merges: %+v", report)
			}
			other, err := store.GetEngramUncached(ctx, ws, candidates[1].ID)
			if err != nil {
				t.Fatal(err)
			}
			if other.State != storage.StateActive {
				t.Fatalf("failed merge left the first duplicate %v", other.State)
			}
		})
	}
}
