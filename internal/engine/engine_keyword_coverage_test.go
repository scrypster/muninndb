package engine

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

// TestReindexFTS_DoesNotMakeForgottenMemoriesKeywordFindable: the vault
// keyword rebuild indexed every record, so a full rebuild put a forgotten
// memory's postings back. It now leaves a forgotten (trash) memory exactly as
// Forget leaves it — no postings, its term frequencies still counted, so a
// later Restore is the same exact inverse — while live and archived memories
// are indexed as before.
func TestReindexFTS_DoesNotMakeForgottenMemoriesKeywordFindable(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()
	const vault = "apiary-reindex"
	id := writeApiaryCorpus(t, eng, vault)
	ws := eng.store.ResolveVaultPrefix(vault)
	before := ftsScoreOrZero(t, eng, ws, "smokerwick", id)

	if _, err := eng.Forget(ctx, &mbp.ForgetRequest{Vault: vault, ID: id.String()}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReindexFTSVault(ctx, vault); err != nil {
		t.Fatal(err)
	}
	if s := ftsScoreOrZero(t, eng, ws, "smokerwick", id); s != 0 {
		t.Fatalf("after a keyword rebuild a forgotten memory is keyword-findable again (score %v)", s)
	}
	if _, err := eng.Restore(ctx, vault, id.String()); err != nil {
		t.Fatal(err)
	}
	if after := ftsScoreOrZero(t, eng, ws, "smokerwick", id); after != before {
		t.Fatalf("score after forget -> rebuild -> restore = %v, before = %v", after, before)
	}
}

type laggingKeywordStore struct {
	*v2bridge.Store
	stale v2.View
}

func (s *laggingKeywordStore) Pin(ctx context.Context, ws [8]byte) (v2.View, error) {
	if s.stale != nil {
		return v2.Retain(s.stale, false)
	}
	return s.Store.Pin(ctx, ws)
}
func (s *laggingKeywordStore) RebuildFTS(ctx context.Context, ws [8]byte) (int64, error) {
	n, err := s.Store.RebuildFTS(ctx, ws)
	if err == nil {
		s.stale = nil
	}
	return n, err
}

// TestObservability_CountsLiveMemoriesWithoutKeywordPostings: memories
// restored before the restore fix are live but have no keyword postings, and
// nothing told an operator whether a vault had any. The admin observability
// snapshot now reports the count per vault (forgotten memories, which have
// no postings by design, are not counted), and a keyword rebuild clears it.
func TestObservability_CountsLiveMemoriesWithoutKeywordPostings(t *testing.T) {
	store := &laggingKeywordStore{Store: v2bridge.New(v2test.New(t), policy.NewSystemClock())}
	defer store.Close()
	eng := NewEngine(EngineConfig{Store: store, FTSIndex: fts.NewV2Index(store)})
	defer eng.Stop()
	ctx := context.Background()
	const vault = "apiary-coverage"
	id := writeApiaryCorpus(t, eng, vault)
	ws := eng.store.ResolveVaultPrefix(vault)

	// A second memory forgotten normally: no postings, and correctly so.
	resp, err := eng.Write(ctx, &mbp.WriteRequest{Vault: vault, Concept: "old hive stand", Content: "the cedar hive stand was retired"})
	if err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)
	if _, err := eng.Forget(ctx, &mbp.ForgetRequest{Vault: vault, ID: resp.ID}); err != nil {
		t.Fatal(err)
	}

	if err := store.SoftDelete(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	stale, err := store.Pin(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	if err := store.Restore(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	store.stale = stale

	snap, err := eng.Observability(ctx, "test", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Vaults[vault].KeywordUnindexedLive; got != 1 {
		t.Fatalf("keyword_unindexed_live = %d, want 1 (one live memory without postings; the forgotten one does not count)", got)
	}

	if _, err := eng.ReindexFTSVault(ctx, vault); err != nil {
		t.Fatal(err)
	}
	snap, err = eng.Observability(ctx, "test", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Vaults[vault].KeywordUnindexedLive; got != 0 {
		t.Fatalf("keyword_unindexed_live after a rebuild = %d, want 0", got)
	}
}
