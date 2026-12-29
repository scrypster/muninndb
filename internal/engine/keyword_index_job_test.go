package engine

import (
	"testing"

	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestFirstIndexPrecedesEditsAndMaintenance(t *testing.T) {
	ctx := t.Context()
	db := v2test.New(t)
	store := v2bridge.New(db, policy.NewSystemClock())
	defer store.Close()
	e := NewEngine(EngineConfig{Store: store, FTSIndex: fts.NewV2Index(store)})
	defer e.Stop()

	for _, op := range []string{"retag", "forget", "delete", "rebuild", "clear"} {
		t.Run(op, func(t *testing.T) {
			ws := store.ResolveVaultPrefix(op)
			resp, err := e.Write(ctx, &mbp.WriteRequest{Vault: op, Concept: "kestrel", Content: "falcon in the grass", Tags: []string{"orchard"}})
			if err != nil {
				t.Fatal(err)
			}
			id, err := storage.ParseULID(resp.ID)
			if err != nil {
				t.Fatal(err)
			}
			first, err := e.fts.V2Stats(ctx, ws)
			if err != nil || first.TotalDocs != 1 {
				t.Fatalf("first index: got %+v, %v, want one document", first, err)
			}
			var oldTag, newTag, body int
			var documents uint64 = 1
			switch op {
			case "retag":
				err = e.UpdateTags(ctx, op, id, []string{"meadow"})
				newTag, body = 1, 1
			case "forget", "delete":
				documents = 0
				_, err = e.Forget(ctx, &mbp.ForgetRequest{Vault: op, ID: resp.ID, Hard: op == "delete"})
			case "rebuild":
				_, err = e.ReindexFTSVault(ctx, op)
				oldTag, body = 1, 1
			case "clear":
				err = e.ClearVault(ctx, op)
				documents = 0
			}
			if err != nil {
				t.Fatal(err)
			}
			awaitFTS(t, e)
			for term, want := range map[string]int{"orchard": oldTag, "meadow": newTag, "falcon": body} {
				if got := ftsHitCount(t, e, ws, term, id); got != want {
					t.Errorf("%q hits = %d, want %d", term, got, want)
				}
			}
			stats, err := e.fts.V2Stats(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			count := stats.TotalDocs
			if count != documents {
				t.Errorf("indexed documents = %d, want %d", count, documents)
			}
		})
	}
}
