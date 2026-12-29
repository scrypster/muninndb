package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

// TestReindexFTSVault_SetsVersionMarker verifies that ReindexFTSVault writes
// the FTS version marker (0x01) to the FTSVersionKey for the vault.
func TestReindexFTSVault_SetsVersionMarker(t *testing.T) {
	eng, store, cleanup := testEnvWithStore(t)
	defer cleanup()
	ctx := context.Background()

	const vaultName = "reindextest"

	ws := store.VaultPrefix(vaultName)

	// Register the vault name so ReindexFTSVault can find it in ListVaultNames.
	if err := store.WriteVaultName(ws, vaultName); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	// Write 3 engrams to the vault.
	engrams := []struct {
		concept string
		content string
	}{
		{"running dogs", "they are running fast"},
		{"flying birds", "birds fly high in the sky"},
		{"swimming fish", "fish swim deep in the ocean"},
	}
	for i, e := range engrams {
		engram := &storage.Engram{
			Concept: e.concept,
			Content: e.content,
		}
		if _, err := store.WriteEngram(ctx, ws, engram); err != nil {
			t.Fatalf("WriteEngram[%d]: %v", i, err)
		}
	}

	// Run ReindexFTSVault.
	count, err := eng.ReindexFTSVault(ctx, vaultName)
	if err != nil {
		t.Fatalf("ReindexFTSVault: %v", err)
	}

	// Returned count must equal the number of written engrams.
	if count != 3 {
		t.Errorf("ReindexFTSVault returned %d, want 3", count)
	}

	// Verify the version marker was set to 0x01.
	ver, ok, err := ftsVersion(t, store, ws)
	if err != nil {
		t.Fatalf("FTSVersionMarker: %v", err)
	}
	if !ok {
		t.Fatal("FTSVersionMarker not set after ReindexFTSVault")
	}
	if ver != 0x01 {
		t.Errorf("FTSVersionMarker = 0x%02X, want 0x01", ver)
	}
}

// TestReindexFTSVault_SearchWorksAfter verifies that after ReindexFTSVault,
// FTS search returns results for stemmed queries against re-indexed engrams.
func TestReindexFTSVault_SearchWorksAfter(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	const vaultName = "reindexsearchtest"
	store := eng.Store()
	ws := store.VaultPrefix(vaultName)

	if err := store.WriteVaultName(ws, vaultName); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}

	// Write one engram with well-known content.
	engram := &storage.Engram{
		Concept: "running dogs",
		Content: "they are running fast",
	}
	if _, err := store.WriteEngram(ctx, ws, engram); err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	// Allow the async FTS worker to process any pending jobs before reindex.
	awaitFTS(t, eng)

	count, err := eng.ReindexFTSVault(ctx, vaultName)
	if err != nil {
		t.Fatalf("ReindexFTSVault: %v", err)
	}
	if count != 1 {
		t.Errorf("ReindexFTSVault returned count %d, want 1", count)
	}

	// Use the engine's own FTS index to search — same index used during
	// ReindexFTSVault, so results are immediately visible.
	ftsIdx := eng.fts

	// Search for "run" — the Porter2 stem of "running".
	results, err := ftsIdx.Search(ctx, ws, "run", 5)
	if err != nil {
		t.Fatalf("FTS Search: %v", err)
	}
	if len(results) == 0 {
		t.Error("expected FTS search for 'run' to return the re-indexed engram, got 0 results")
	}
}

func TestReindexFTSVault_AllFFWorkspace(t *testing.T) {
	eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
	defer cleanup()
	ctx := context.Background()

	ws := [8]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	if err := eng.store.WriteVaultName(ws, "maxws"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}
	if _, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		Concept: "beacon",
		Content: "lighthouse signal",
	}); err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	count, err := eng.ReindexFTSVault(ctx, "maxws")
	if err != nil {
		t.Fatalf("ReindexFTSVault(maxws): %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	hits, err := eng.fts.Search(ctx, ws, "lighthouse", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %d, want 1", len(hits))
	}
}

func TestReindexFTSVault_RefreshesVersionCacheAcrossReindexAndClear(t *testing.T) {
	opts := storage.DefaultOptions()
	opts.FS = vfs.NewMem()
	db, err := storage.OpenPebble("", opts)
	if err != nil {
		t.Fatal(err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 128})
	ftsIdx := fts.New(db)
	embedder := activation.NewNoopEmbedder()
	eng := NewEngine(EngineConfig{
		Store:            store,
		FTSIndex:         ftsIdx,
		ActivationEngine: activation.New(store, activation.NewFTSAdapter(ftsIdx), nil, embedder),
		TriggerSystem:    trigger.New(store, trigger.NewFTSAdapter(ftsIdx), nil, embedder),
		Embedder:         embedder,
	})
	defer func() {
		eng.Stop()
		store.Close()
	}()

	ctx := context.Background()
	const vault = "vcache"
	ws := store.VaultPrefix(vault)
	if err := store.WriteVaultName(ws, vault); err != nil {
		t.Fatal(err)
	}

	// Direction 1: 0x00 cached before ReindexFTSVault -> must stop matching raw-only keys after rebuild sets 0x01.
	if err := store.SetFTSVersionMarker(ws, 0x00); err != nil {
		t.Fatal(err)
	}
	if _, err := ftsIdx.Search(ctx, ws, "running", 10); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Write(ctx, &mbp.WriteRequest{Vault: vault, Concept: "running", Content: "running water"}); err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)
	if _, err := eng.ReindexFTSVault(ctx, vault); err != nil {
		t.Fatal(err)
	}
	rawID := storage.NewULID()
	var dfBuf [8]byte
	dfBuf[3] = 1
	if err := db.Set(keys.TermStatsKey(ws, "running"), dfBuf[:], pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err := db.Set(keys.FTSPostingKey(ws, "running", fts.FieldContent, [16]byte(rawID)), []byte{0x3f, 0x80, 0, 0, fts.FieldContent, 0, 1}, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	hits, err := ftsIdx.Search(ctx, ws, "running", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.ID == [16]byte(rawID) {
			t.Fatal("stale v0 cache still scanned raw fallback posting after ReindexFTSVault set v1")
		}
	}

	// Direction 2: 0x01 cached -> ClearVault deletes 0x1B -> legacy raw-only posting must match again.
	if err := eng.ClearVault(ctx, vault); err != nil {
		t.Fatal(err)
	}
	if err := db.Set(keys.TermStatsKey(ws, "running"), dfBuf[:], pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err := db.Set(keys.FTSPostingKey(ws, "running", fts.FieldContent, [16]byte(rawID)), []byte{0x3f, 0x80, 0, 0, fts.FieldContent, 0, 1}, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	hits, err = ftsIdx.Search(ctx, ws, "running", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != [16]byte(rawID) {
		t.Fatalf("stale v1 cache skipped legacy raw posting after ClearVault: got %+v", hits)
	}
}

func TestReindexFTSVault_MixedStatesDurableAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	db := v2test.Open(t, v2.Options{Path: dir})
	store := v2bridge.New(db, policy.NewSystemClock())
	ftsIdx := fts.NewV2Index(store)
	embedder := activation.NewNoopEmbedder()
	eng := NewEngine(EngineConfig{
		Store:            store,
		FTSIndex:         ftsIdx,
		ActivationEngine: activation.New(store, activation.NewFTSAdapter(ftsIdx), nil, embedder),
		TriggerSystem:    trigger.New(store, trigger.NewFTSAdapter(ftsIdx), nil, embedder),
		Embedder:         embedder,
	})
	ctx := context.Background()
	const vault = "durable-reindex"
	ws := store.VaultPrefix(vault)
	if err := store.WriteVaultName(ws, vault); err != nil {
		t.Fatal(err)
	}

	var trashID storage.ULID
	items := make([]storage.EngramBatchItem, 0, 200)
	for i := range 200 {
		state := storage.StateActive
		var validUntil time.Time
		concept := fmt.Sprintf("guide %d", i)
		content := fmt.Sprintf("harbor signal beacon %d", i)
		if i == 0 {
			concept, content = "", ""
		} else if i >= 180 {
			state = storage.StateSoftDeleted
			if i == 180 {
				content = "harbor signal uniquequarry"
			}
		} else if i >= 160 {
			state = storage.StateSoftDeleted
			validUntil = time.Unix(1700000000, 0)
		} else if i >= 140 {
			state = storage.StateArchived
		}
		items = append(items, storage.EngramBatchItem{
			WSPrefix: ws,
			Engram: &storage.Engram{
				Concept:    concept,
				Content:    content,
				State:      state,
				ValidUntil: validUntil,
			},
		})
	}
	ids, errs := store.WriteEngramBatch(ctx, items)
	for _, e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	trashID = ids[180]

	count, err := eng.ReindexFTSVault(ctx, vault)
	if err != nil {
		t.Fatalf("ReindexFTSVault: %v", err)
	}
	if count != 200 {
		t.Fatalf("count = %d, want 200", count)
	}
	eng.Stop()
	store.Close()

	db2 := v2test.Open(t, v2.Options{Path: dir})
	store2 := v2bridge.New(db2, policy.NewSystemClock())
	fts2 := fts.NewV2Index(store2)
	eng2 := NewEngine(EngineConfig{
		Store:            store2,
		FTSIndex:         fts2,
		ActivationEngine: activation.New(store2, activation.NewFTSAdapter(fts2), nil, embedder),
		TriggerSystem:    trigger.New(store2, trigger.NewFTSAdapter(fts2), nil, embedder),
		Embedder:         embedder,
	})
	defer func() {
		eng2.Stop()
		store2.Close()
	}()

	ver, ok, err := ftsVersion(t, store2, ws)
	if err != nil || !ok || ver != 0x01 {
		t.Fatalf("FTSVersionMarker after reopen = (%d, %v, %v), want (1, true, nil)", ver, ok, err)
	}
	hits, err := fts2.Search(ctx, ws, "harbor signal", 250)
	if err != nil {
		t.Fatal(err)
	}
	// 200 total - 1 empty - 20 forgotten trash = 179 (active + archived + superseded).
	if len(hits) != 179 {
		t.Fatalf("hits after reopen = %d, want 179", len(hits))
	}
	trashHits, err := fts2.Search(ctx, ws, "uniquequarry", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(trashHits) != 0 {
		t.Fatalf("forgotten record matched after reopen: %+v", trashHits)
	}
	if _, err := eng2.Restore(ctx, vault, trashID.String()); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoredHits, err := fts2.Search(ctx, ws, "uniquequarry", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(restoredHits) != 1 || restoredHits[0].ID != [16]byte(trashID) {
		t.Fatalf("restored record not found: %+v", restoredHits)
	}
}

func TestReindexFTSVault_CancelledScanDoesNotStampVersionMarker(t *testing.T) {
	eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
	defer cleanup()
	ctx := context.Background()

	const vault = "cancel-reindex"
	ws := eng.store.VaultPrefix(vault)
	if err := eng.store.WriteVaultName(ws, vault); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{Concept: "alpha", Content: "beta"}); err != nil {
		t.Fatal(err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := eng.ReindexFTSVault(cancelCtx, vault); err == nil {
		t.Fatal("expected cancellation error from ReindexFTSVault")
	}
	if ver, ok, err := eng.store.(*storage.PebbleStore).FTSVersionMarker(ws); err != nil || ok {
		t.Fatalf("cancelled ReindexFTSVault stamped version marker (%d, %v, %v)", ver, ok, err)
	}
}

func ftsVersion(t *testing.T, store *v2bridge.Store, ws [8]byte) (byte, bool, error) {
	t.Helper()
	v, err := store.Pin(t.Context(), ws)
	if err != nil {
		return 0, false, err
	}
	defer v.Close()
	stats, err := v.Stats()
	return stats.FTSVersion, stats.FTSVersion != 0, err
}
