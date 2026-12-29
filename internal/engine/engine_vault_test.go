package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

// writeReq is a helper that builds a WriteRequest for the given vault, concept, and content.
func writeReq(vault, concept, content string) *mbp.WriteRequest {
	return &mbp.WriteRequest{
		Vault:   vault,
		Concept: concept,
		Content: content,
	}
}

// activateReq is a helper that builds an ActivateRequest for the given vault and query.
func activateReq(vault, query string) *mbp.ActivateRequest {
	return &mbp.ActivateRequest{
		Vault:      vault,
		Context:    []string{query},
		MaxResults: 20,
		Threshold:  0.0,
	}
}

func TestEngineClearVault_MemoriesGone(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := eng.Write(ctx, writeReq("clear-me", "quantum entanglement", "some content about quantum")); err != nil {
		t.Fatal(err)
	}
	// Let FTS worker flush.
	awaitFTS(t, eng)

	if err := eng.ClearVault(ctx, "clear-me"); err != nil {
		t.Fatalf("ClearVault: %v", err)
	}

	resp, err := eng.Activate(ctx, activateReq("clear-me", "quantum"))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Activations) > 0 {
		t.Errorf("expected 0 activations after ClearVault, got %d", len(resp.Activations))
	}

	// Also verify FTS posting lists are cleared
	ws := eng.store.VaultPrefix("clear-me")
	ftsResults, err := eng.fts.Search(context.Background(), ws, "quantum", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ftsResults) > 0 {
		t.Errorf("expected FTS to return nothing after ClearVault, got %d results", len(ftsResults))
	}

	// Vault name should still be registered after ClearVault.
	vaults, err := eng.ListVaults(ctx)
	if err != nil {
		t.Fatalf("ListVaults: %v", err)
	}
	found := false
	for _, v := range vaults {
		if v == "clear-me" {
			found = true
		}
	}
	if !found {
		t.Error("ClearVault should preserve vault registration")
	}
}

type blockingEngineClearEnricher struct {
	firstStarted     chan struct{}
	releaseFirst     chan struct{}
	postClearStarted chan struct{}

	mu    sync.Mutex
	calls int
}

func (p *blockingEngineClearEnricher) Name() string            { return "engine-clear-enricher" }
func (p *blockingEngineClearEnricher) Tier() plugin.PluginTier { return plugin.TierEnrich }
func (p *blockingEngineClearEnricher) Init(context.Context, plugin.PluginConfig) error {
	return nil
}
func (p *blockingEngineClearEnricher) Close() error { return nil }

func (p *blockingEngineClearEnricher) Enrich(_ context.Context, _ *plugin.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()

	switch call {
	case 1:
		close(p.firstStarted)
		<-p.releaseFirst
	case 2:
		close(p.postClearStarted)
	}
	return &plugin.EnrichmentResult{Summary: "enriched"}, nil
}

func TestEngineClearVault_BlockedRetroactiveProcessorHonorsCancellationAndRecovers(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()
	const vault = "clear-blocked-retroactive"

	preClear, err := eng.Write(ctx, writeReq(vault, "pre-clear", "blocked provider call"))
	if err != nil {
		t.Fatalf("Write(pre-clear): %v", err)
	}
	preClearID, err := storage.ParseULID(preClear.ID)
	if err != nil {
		t.Fatalf("ParseULID(pre-clear): %v", err)
	}

	provider := &blockingEngineClearEnricher{
		firstStarted:     make(chan struct{}),
		releaseFirst:     make(chan struct{}),
		postClearStarted: make(chan struct{}),
	}
	processor := plugin.NewRetroactiveProcessor(
		plugin.NewStoreAdapter(eng.store, eng.hnswRegistry),
		provider,
		plugin.DigestEnrich,
	)
	eng.SetRetroactiveProcessors(processor)
	eng.SetOnWrite(processor.Notify)
	processor.Start(ctx)
	defer processor.Stop()

	<-provider.firstStarted

	clearCtx, cancelClear := context.WithCancel(ctx)
	clearDone := make(chan error, 1)
	go func() { clearDone <- eng.ClearVault(clearCtx, vault) }()

	// Wait until ClearVault owns the per-vault operation mutex, then cancel its
	// wait for the admitted provider call. The clear must abort without touching
	// storage; it may not proceed past a cancelled processor boundary.
	vaultMu := eng.getVaultMutex(vault)
	for {
		select {
		case err := <-clearDone:
			close(provider.releaseFirst)
			t.Fatalf("ClearVault returned before cancellation while provider was blocked: %v", err)
		default:
		}
		if !vaultMu.TryLock() {
			break
		}
		vaultMu.Unlock()
		runtime.Gosched()
	}
	cancelClear()
	if err := <-clearDone; !errors.Is(err, context.Canceled) {
		close(provider.releaseFirst)
		t.Fatalf("ClearVault error = %v, want context.Canceled", err)
	}
	ws := eng.store.ResolveVaultPrefix(vault)
	if _, err := eng.store.GetEngram(ctx, ws, preClearID); err != nil {
		close(provider.releaseFirst)
		t.Fatalf("cancelled clear removed the in-flight engram: %v", err)
	}

	// Retry while the first provider call is still blocked. Once that call is
	// released, ClearVault must drain it, clear storage, restore FTS admission,
	// and only then release/notify the processor via its LIFO defers.
	retryDone := make(chan error, 1)
	go func() { retryDone <- eng.ClearVault(ctx, vault) }()
	for {
		select {
		case err := <-retryDone:
			close(provider.releaseFirst)
			t.Fatalf("ClearVault retry returned before the provider call was released: %v", err)
		default:
		}
		if !vaultMu.TryLock() {
			break
		}
		vaultMu.Unlock()
		runtime.Gosched()
	}
	close(provider.releaseFirst)
	if err := <-retryDone; err != nil {
		t.Fatalf("ClearVault retry: %v", err)
	}

	postClear, err := eng.Write(ctx, writeReq(vault, "post-clear", "must process without restart"))
	if err != nil {
		t.Fatalf("Write(post-clear): %v", err)
	}
	postClearID, err := storage.ParseULID(postClear.ID)
	if err != nil {
		t.Fatalf("ParseULID(post-clear): %v", err)
	}
	select {
	case <-provider.postClearStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("post-clear engram was not discovered by the existing processor")
	}

	deadline := time.After(2 * time.Second)
	for {
		flags, err := eng.store.GetDigestFlags(ctx, ws, postClearID)
		if err == nil && flags&plugin.DigestEnrich != 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("post-clear engram was not marked enriched: flags=%#x err=%v", flags, err)
		default:
			runtime.Gosched()
		}
	}
}

func TestEngineDeleteVault_VaultNotListed(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := eng.Write(ctx, writeReq("to-delete", "some concept", "content")); err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)

	if err := eng.DeleteVault(ctx, "to-delete"); err != nil {
		t.Fatalf("DeleteVault: %v", err)
	}

	vaults, err := eng.ListVaults(ctx)
	if err != nil {
		t.Fatalf("ListVaults: %v", err)
	}
	for _, v := range vaults {
		if v == "to-delete" {
			t.Error("deleted vault still appears in ListVaults")
		}
	}
}

func TestServerCountAcrossRecordLifecycles(t *testing.T) {
	e, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	check := func(want int64) {
		t.Helper()
		stats, err := e.Stat(ctx, &mbp.StatRequest{ServerWide: true})
		if err != nil {
			t.Fatal(err)
		}
		if stats.EngramCount != want {
			t.Errorf("server reports %d records, want %d", stats.EngramCount, want)
		}
	}
	page, err := e.Write(ctx, writeReq("drafts", "page", "outline"))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := e.RememberTree(ctx, &RememberTreeRequest{
		Vault: "notes",
		Root: TreeNodeInput{
			Concept:  "guide",
			Content:  "instructions",
			Children: []TreeNodeInput{{Concept: "summary", Content: "overview"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	check(3)
	child, err := e.AddChild(ctx, "notes", tree.RootID, &AddChildInput{Concept: "appendix", Content: "reference"})
	if err != nil {
		t.Fatal(err)
	}
	check(4)
	if _, err := e.Evolve(ctx, "notes", child.ChildID, "additional reading", "revision", nil, ""); err != nil {
		t.Fatal(err)
	}
	check(5)
	if _, err := e.Forget(ctx, &mbp.ForgetRequest{Vault: "drafts", ID: page.ID}); err != nil {
		t.Fatal(err)
	}
	check(5)
	for range 2 {
		if _, err := e.Forget(ctx, &mbp.ForgetRequest{Vault: "drafts", ID: page.ID, Hard: true}); err != nil {
			t.Fatal(err)
		}
		check(4)
	}
	if err := e.DeleteVault(ctx, "notes"); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestEngineDeleteVault_RemovesEntityGraph(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	const deletedVault = "delete-entity-graph-a"
	const keptVault = "delete-entity-graph-b"

	respA, err := eng.Write(ctx, writeReq(deletedVault, "delete me", "content a"))
	if err != nil {
		t.Fatalf("Write deleted vault: %v", err)
	}
	respB, err := eng.Write(ctx, writeReq(keptVault, "keep me", "content b"))
	if err != nil {
		t.Fatalf("Write kept vault: %v", err)
	}
	idA, err := storage.ParseULID(respA.ID)
	if err != nil {
		t.Fatalf("ParseULID A: %v", err)
	}
	idB, err := storage.ParseULID(respB.ID)
	if err != nil {
		t.Fatalf("ParseULID B: %v", err)
	}
	wsA := eng.store.ResolveVaultPrefix(deletedVault)
	wsB := eng.store.ResolveVaultPrefix(keptVault)

	// Entity records are vault-scoped (#683) — each vault owns its own copy of a
	// name it shares with another.
	for _, e := range []struct {
		ws   [8]byte
		name string
	}{{wsA, "SharedEntity"}, {wsA, "OnlyDeletedVault"}, {wsB, "SharedEntity"}, {wsB, "OnlyKeptVault"}} {
		if err := eng.store.UpsertEntityRecord(ctx, e.ws, storage.EntityRecord{Name: e.name, Type: "test", Confidence: 1}, "test"); err != nil {
			t.Fatalf("UpsertEntityRecord %q: %v", e.name, err)
		}
	}
	if err := eng.store.WriteEntityEngramLink(ctx, wsA, idA, "SharedEntity"); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.WriteEntityEngramLink(ctx, wsA, idA, "OnlyDeletedVault"); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.WriteEntityEngramLink(ctx, wsB, idB, "SharedEntity"); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.WriteEntityEngramLink(ctx, wsB, idB, "OnlyKeptVault"); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.UpsertRelationshipRecord(ctx, wsA, idA, storage.RelationshipRecord{FromEntity: "SharedEntity", ToEntity: "OnlyDeletedVault", RelType: "uses", Weight: 1}); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.UpsertRelationshipRecord(ctx, wsB, idB, storage.RelationshipRecord{FromEntity: "SharedEntity", ToEntity: "OnlyKeptVault", RelType: "uses", Weight: 1}); err != nil {
		t.Fatal(err)
	}

	if err := eng.DeleteVault(ctx, deletedVault); err != nil {
		t.Fatalf("DeleteVault: %v", err)
	}

	deletedEntities, err := eng.ListEntities(ctx, deletedVault, 50, "")
	if err != nil {
		t.Fatalf("ListEntities deleted vault: %v", err)
	}
	if len(deletedEntities) != 0 {
		t.Fatalf("expected deleted vault to have no entities, got %+v", deletedEntities)
	}
	deletedRefs, err := eng.FindByEntity(ctx, deletedVault, "SharedEntity", 50)
	if err != nil {
		t.Fatalf("FindByEntity deleted vault: %v", err)
	}
	if len(deletedRefs.Engrams) != 0 {
		t.Fatalf("expected deleted vault to have no SharedEntity refs, got %d", len(deletedRefs.Engrams))
	}
	onlyDeleted, err := eng.store.GetEntityRecord(ctx, wsA, "OnlyDeletedVault")
	if err != nil {
		t.Fatalf("GetEntityRecord OnlyDeletedVault: %v", err)
	}
	if onlyDeleted != nil {
		t.Fatalf("expected orphan entity to be removed, got %+v", onlyDeleted)
	}

	keptEntities, err := eng.ListEntities(ctx, keptVault, 50, "")
	if err != nil {
		t.Fatalf("ListEntities kept vault: %v", err)
	}
	if len(keptEntities) != 2 {
		t.Fatalf("expected kept vault entities to remain, got %+v", keptEntities)
	}
	keptRefs, err := eng.FindByEntity(ctx, keptVault, "SharedEntity", 50)
	if err != nil {
		t.Fatalf("FindByEntity kept vault: %v", err)
	}
	if len(keptRefs.Engrams) != 1 || keptRefs.Engrams[0].ID != idB {
		t.Fatalf("expected kept vault SharedEntity ref to remain, got %+v", keptRefs.Engrams)
	}
}

func TestEngineClearVault_NotFound(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	err := eng.ClearVault(ctx, "does-not-exist")
	if err == nil {
		t.Error("expected error for unknown vault, got nil")
	}
}

func TestEngineDeleteVault_NotFound(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	err := eng.DeleteVault(ctx, "does-not-exist")
	if err == nil {
		t.Error("expected error for unknown vault, got nil")
	}
}

// TestClearVault_Idempotent verifies that calling ClearVault twice on the same
// vault does not return an error on the second call and leaves the vault empty.
func TestClearVault_Idempotent(t *testing.T) {
	eng, _, store, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := context.Background()

	const vaultName = "idempotent-clear-vault"

	// Write 3 engrams using eng.Write — this also registers the vault name.
	// Unique content to avoid content-hash dedup.
	for i := 0; i < 3; i++ {
		if _, err := eng.Write(ctx, writeReq(vaultName, "concept", fmt.Sprintf("content %d", i))); err != nil {
			t.Fatalf("Write[%d]: %v", i, err)
		}
	}

	ws := store.VaultPrefix(vaultName)

	// Verify we have at least 3 engrams (may be more if engine background init wrote extras).
	if count := store.GetVaultCount(ctx, ws); count < 3 {
		t.Fatalf("expected at least 3 engrams before first ClearVault, got %d", count)
	}

	// First ClearVault — must succeed.
	if err := eng.ClearVault(ctx, vaultName); err != nil {
		t.Fatalf("first ClearVault: %v", err)
	}

	if count := store.GetVaultCount(ctx, ws); count != 0 {
		t.Errorf("expected 0 engrams after first ClearVault, got %d", count)
	}

	// Second ClearVault on an already-empty vault — must also succeed (idempotent).
	if err := eng.ClearVault(ctx, vaultName); err != nil {
		t.Fatalf("second ClearVault (idempotent): %v", err)
	}

	if count := store.GetVaultCount(ctx, ws); count != 0 {
		t.Errorf("expected 0 engrams after second ClearVault, got %d", count)
	}
}

// TestEngineRenameVault_Success verifies that a renamed vault's engrams are
// accessible under the new name.
func TestEngineRenameVault_Success(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := eng.Write(ctx, writeReq("rename-src", "photosynthesis process", "plants convert light")); err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)

	if err := eng.RenameVault(ctx, "rename-src", "rename-dst"); err != nil {
		t.Fatalf("RenameVault: %v", err)
	}

	// New name should be listed.
	vaults, err := eng.ListVaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var foundNew, foundOld bool
	for _, v := range vaults {
		if v == "rename-dst" {
			foundNew = true
		}
		if v == "rename-src" {
			foundOld = true
		}
	}
	if !foundNew {
		t.Error("renamed vault not found in ListVaults")
	}
	if foundOld {
		t.Error("old vault name still in ListVaults after rename")
	}

	// Engrams should be accessible under new name.
	resp, err := eng.Activate(ctx, activateReq("rename-dst", "photosynthesis"))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Activations) == 0 {
		t.Error("expected activations under new vault name, got 0")
	}
}

// TestEngineRenameVault_NotFound verifies that renaming a nonexistent vault returns an error.
func TestEngineRenameVault_NotFound(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	err := eng.RenameVault(ctx, "no-such-vault", "anything")
	if err == nil {
		t.Fatal("expected error for nonexistent vault, got nil")
	}
}

// TestEngineRenameVault_Collision verifies that renaming to an existing vault name fails.
func TestEngineRenameVault_Collision(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	eng.Write(ctx, writeReq("vault-x", "c", "d"))
	eng.Write(ctx, writeReq("vault-y", "e", "f"))
	awaitFTS(t, eng)

	err := eng.RenameVault(ctx, "vault-x", "vault-y")
	if err == nil {
		t.Fatal("expected collision error, got nil")
	}
}

// TestEngineRenameVault_SameName verifies behavior when old and new name are the same.
func TestEngineRenameVault_SameName(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	eng.Write(ctx, writeReq("same-vault", "c", "d"))
	awaitFTS(t, eng)

	err := eng.RenameVault(ctx, "same-vault", "same-vault")
	if err == nil {
		t.Fatal("expected error for same-name rename, got nil")
	}
}

func TestEngineClearVault_CoherenceGone(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	eng.Write(ctx, writeReq("coh-vault", "test concept", "content"))
	awaitFTS(t, eng)

	// Confirm coherence entry exists before clearing (Snapshots returns entries for known vaults).
	var hadEntry bool
	if eng.coherence != nil {
		for _, snap := range eng.coherence.Snapshots() {
			if snap.VaultName == "coh-vault" {
				hadEntry = true
				break
			}
		}
		if !hadEntry {
			t.Log("coherence entry not yet populated — may be due to timing; test continues")
		}
	}

	eng.ClearVault(ctx, "coh-vault")

	// After ClearVault the coherence entry should be absent from Snapshots.
	if eng.coherence != nil {
		for _, snap := range eng.coherence.Snapshots() {
			if snap.VaultName == "coh-vault" {
				t.Error("coherence entry should be removed after ClearVault")
			}
		}
	}
}

// TestEngineRenameVault_AuthConfigMoved verifies that RenameVault moves the
// auth vault config from the old name to the new name.
func TestEngineRenameVault_AuthConfigMoved(t *testing.T) {
	eng, authStore, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := context.Background()

	// Write an engram to register the vault.
	if _, err := eng.Write(ctx, writeReq("auth-rename-src", "concept", "content")); err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)

	// Set a vault config on the source vault.
	if err := authStore.SetVaultConfig(auth.VaultConfig{Name: "auth-rename-src", Public: true}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}

	// Rename the vault.
	if err := eng.RenameVault(ctx, "auth-rename-src", "auth-rename-dst"); err != nil {
		t.Fatalf("RenameVault: %v", err)
	}

	// Verify the config was moved to the new name.
	cfg, err := authStore.GetVaultConfig("auth-rename-dst")
	if err != nil {
		t.Fatalf("GetVaultConfig(dst): %v", err)
	}
	if cfg.Name != "auth-rename-dst" {
		t.Errorf("expected config Name=%q, got %q", "auth-rename-dst", cfg.Name)
	}
	if !cfg.Public {
		t.Error("expected config Public=true after rename, got false")
	}
}

// TestEngineRenameVault_CoherenceCountersMoved verifies that RenameVault
// transfers coherence counters from old name to new name.
func TestEngineRenameVault_CoherenceCountersMoved(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	// Write a few engrams to build up coherence counters (unique content to avoid content-hash dedup).
	for i := 0; i < 3; i++ {
		if _, err := eng.Write(ctx, writeReq("coh-rename-src", "concept", fmt.Sprintf("content %d", i))); err != nil {
			t.Fatal(err)
		}
	}
	awaitFTS(t, eng)

	if eng.coherence == nil {
		t.Skip("coherence is nil — cannot test coherence rename")
	}

	// Snapshot the source vault's coherence counters.
	srcSnap := eng.coherence.GetOrCreate("coh-rename-src").Snapshot("coh-rename-src")
	if srcSnap.TotalEngrams <= 0 {
		t.Fatalf("expected TotalEngrams > 0 before rename, got %d", srcSnap.TotalEngrams)
	}
	beforeEngrams := srcSnap.TotalEngrams

	// Rename the vault.
	if err := eng.RenameVault(ctx, "coh-rename-src", "coh-rename-dst"); err != nil {
		t.Fatalf("RenameVault: %v", err)
	}

	// Verify the counters are now under the new name.
	dstSnap := eng.coherence.GetOrCreate("coh-rename-dst").Snapshot("coh-rename-dst")
	if dstSnap.TotalEngrams != beforeEngrams {
		t.Errorf("expected TotalEngrams=%d after rename, got %d", beforeEngrams, dstSnap.TotalEngrams)
	}
}

// TestEngineRenameVault_VaultMuMoved verifies that the per-vault mutex is
// moved from the old name to the new name during a rename, so that subsequent
// operations on the new vault name succeed.
func TestEngineRenameVault_VaultMuMoved(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	// Write an engram to register the vault.
	if _, err := eng.Write(ctx, writeReq("mu-rename-src", "concept", "content")); err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)

	// Force a mutex entry to exist for the source vault by calling ClearVault
	// (which calls getVaultMutex internally). Write again to re-populate data.
	if err := eng.ClearVault(ctx, "mu-rename-src"); err != nil {
		t.Fatalf("ClearVault (pre-rename): %v", err)
	}
	if _, err := eng.Write(ctx, writeReq("mu-rename-src", "concept2", "content2")); err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)

	// Capture the original mutex pointer so we can verify identity after rename.
	origMu := eng.getVaultMutex("mu-rename-src")

	// Rename the vault.
	if err := eng.RenameVault(ctx, "mu-rename-src", "mu-rename-dst"); err != nil {
		t.Fatalf("RenameVault: %v", err)
	}

	// Verify the mutex was moved (same pointer), not recreated.
	newMu := eng.getVaultMutex("mu-rename-dst")
	if newMu != origMu {
		t.Error("expected renamed vault mutex to be the same pointer as the original")
	}

	// Verify ClearVault works on the new name — this exercises the mutex path.
	if err := eng.ClearVault(ctx, "mu-rename-dst"); err != nil {
		t.Fatalf("ClearVault on renamed vault: %v", err)
	}
}

// TestEngineRenameVault_AfterStop verifies that RenameVault fails fast once the
// engine is shutting down, even if Pebble has already been closed underneath it.
func TestEngineRenameVault_AfterStop(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup() // safe — PebbleStore.Close is idempotent via sync.Once
	ctx := context.Background()

	// Write an engram to register the vault.
	if _, err := eng.Write(ctx, writeReq("db-close-vault", "c", "d")); err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)

	// Stop background workers first to avoid panics from closed DB.
	eng.Stop()
	// Close the underlying Pebble DB after Stop() to simulate teardown. The
	// shutdown guard should fail fast before the code touches Pebble again.
	eng.store.Close()

	err := eng.RenameVault(ctx, "db-close-vault", "new-vault")
	if err == nil || !strings.Contains(err.Error(), "engine is shutting down") {
		t.Fatalf("err = %v, want engine is shutting down", err)
	}
}

// TestDeleteVault_CleansAuthStore verifies that after DeleteVault, the vault
// name no longer appears in authStore.ListVaultConfigs. This is the primary
// regression test for the ghost vault bug: DeleteVault must clean up both the
// engine data store and the auth config store.
func TestDeleteVault_CleansAuthStore(t *testing.T) {
	eng, authStore, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := context.Background()

	const vaultName = "auth-delete-vault"

	// Register the vault by writing an engram.
	if _, err := eng.Write(ctx, writeReq(vaultName, "concept", "content")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	awaitFTS(t, eng)

	// Explicitly configure the vault in authStore so there is an entry to clean up.
	if err := authStore.SetVaultConfig(auth.VaultConfig{Name: vaultName, Public: true}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}

	// Confirm the config entry exists before deletion.
	cfgs, err := authStore.ListVaultConfigs()
	if err != nil {
		t.Fatalf("ListVaultConfigs before delete: %v", err)
	}
	found := false
	for _, c := range cfgs {
		if c.Name == vaultName {
			found = true
		}
	}
	if !found {
		t.Fatal("expected vault config to be present before DeleteVault")
	}

	// Delete the vault.
	if err := eng.DeleteVault(ctx, vaultName); err != nil {
		t.Fatalf("DeleteVault: %v", err)
	}

	// The auth config entry must be gone after DeleteVault.
	cfgs, err = authStore.ListVaultConfigs()
	if err != nil {
		t.Fatalf("ListVaultConfigs after delete: %v", err)
	}
	for _, c := range cfgs {
		if c.Name == vaultName {
			t.Errorf("vault config still present in authStore after DeleteVault — ghost vault bug")
		}
	}
}

// TestDeleteVault_NotFoundAfterDelete verifies that calling DeleteVault a second
// time on an already-deleted vault returns an error, not "vault still exists".
// This tests the observable symptom of the ghost vault bug: if authStore cleanup
// is missing, the vault would re-appear in ListVaults and the second delete would
// either succeed (masking the ghost) or fail in an unexpected way.
func TestDeleteVault_NotFoundAfterDelete(t *testing.T) {
	eng, _, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := context.Background()

	const vaultName = "double-delete-vault"

	// Register and delete the vault.
	if _, err := eng.Write(ctx, writeReq(vaultName, "concept", "content")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	awaitFTS(t, eng)

	if err := eng.DeleteVault(ctx, vaultName); err != nil {
		t.Fatalf("first DeleteVault: %v", err)
	}

	// Second delete must return an error (vault not found).
	err := eng.DeleteVault(ctx, vaultName)
	if err == nil {
		t.Fatal("expected error on second DeleteVault, got nil")
	}

	// The vault must not appear in ListVaults — no ghost entry.
	vaults, listErr := eng.ListVaults(ctx)
	if listErr != nil {
		t.Fatalf("ListVaults: %v", listErr)
	}
	for _, v := range vaults {
		if v == vaultName {
			t.Errorf("deleted vault still appears in ListVaults — ghost vault bug")
		}
	}
}

// TestDeleteVault_VaultMuEntryRemoved verifies that the vaultMu sync.Map entry
// is deleted when a vault is deleted, preventing unbounded map growth.
func TestDeleteVault_VaultMuEntryRemoved(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	const vaultName = "vaultmu-delete-vault"

	if _, err := eng.Write(ctx, writeReq(vaultName, "concept", "content")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	awaitFTS(t, eng)

	// Populate the vaultMu entry.
	eng.getVaultMutex(vaultName)
	if _, ok := eng.vaultMu.Load(vaultName); !ok {
		t.Fatal("expected vaultMu entry to exist after getVaultMutex")
	}

	if err := eng.DeleteVault(ctx, vaultName); err != nil {
		t.Fatalf("DeleteVault: %v", err)
	}

	if _, ok := eng.vaultMu.Load(vaultName); ok {
		t.Error("expected vaultMu entry to be removed after DeleteVault")
	}
}

func TestExportRegistersConfigOnlyVault(t *testing.T) {
	eng, as, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	const name = "auth-only-vault"
	if err := as.SetVaultConfig(auth.VaultConfig{Name: name}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	names, err := eng.ListVaults(ctx)
	if err != nil || slices.Contains(names, name) {
		t.Fatalf("vaults before export = %v, err = %v", names, err)
	}
	if _, err := eng.ExportVault(ctx, name, "", 0, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	names, err = eng.ListVaults(ctx)
	if err != nil || !slices.Contains(names, name) {
		t.Fatalf("vaults after export = %v, err = %v", names, err)
	}
}

func TestMissingVaultIsAvailableAfterFailedReindex(t *testing.T) {
	eng, _, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	const name = "wf-unregistered"
	ctx := t.Context()
	if _, err := eng.ReindexFTSVault(ctx, name); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("ReindexFTSVault: got %v, want ErrVaultNotFound", err)
	}
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	if _, _, err := eng.CreateWorkflowVault(ctx, name, "first", start, start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// TestRegisterVaultName verifies that RegisterVaultName writes the vault into
// the Pebble name index so ListVaultNames returns it immediately.
func TestRegisterVaultName(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	const vaultName = "registered-vault"
	if err := eng.RegisterVaultName(vaultName); err != nil {
		t.Fatalf("RegisterVaultName: %v", err)
	}

	vaults, err := eng.ListVaults(ctx)
	if err != nil {
		t.Fatalf("ListVaults: %v", err)
	}
	found := false
	for _, v := range vaults {
		if v == vaultName {
			found = true
		}
	}
	if !found {
		t.Error("expected vault to appear in ListVaults after RegisterVaultName")
	}
}

// TestReindexFTSVault_AuthOnlyVault verifies that reindex-fts succeeds on a
// vault that was created via `vault create` (auth-store only, no engrams yet).
func TestReindexFTSVault_AuthOnlyVault(t *testing.T) {
	eng, as, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := context.Background()

	const vaultName = "fts-auth-only"
	if err := as.SetVaultConfig(auth.VaultConfig{Name: vaultName, Public: false}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}

	// reindex-fts on an empty auth-only vault should succeed (0 engrams indexed).
	n, err := eng.ReindexFTSVault(ctx, vaultName)
	if err != nil {
		t.Fatalf("ReindexFTSVault on auth-only vault: %v", err)
	}
	if n != 0 {
		t.Errorf("expected 0 engrams indexed, got %d", n)
	}
}

// TestReindexFTSVault_NotFound verifies that reindex-fts returns ErrVaultNotFound
// for a vault absent from both the Pebble index and the auth store.
func TestReindexFTSVault_NotFound(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	_, err := eng.ReindexFTSVault(ctx, "ghost-vault")
	if err == nil {
		t.Fatal("expected ErrVaultNotFound, got nil")
	}
	if !strings.Contains(err.Error(), "vault not found") {
		t.Errorf("expected vault not found error, got: %v", err)
	}
}

// TestEngineRenameVault_JobActive verifies that renaming a vault with an
// active clone/merge job targeting it returns ErrVaultJobActive.
func TestEngineRenameVault_JobActive(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	// Write an engram to register the vault.
	if _, err := eng.Write(ctx, writeReq("job-active-vault", "concept", "content")); err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)

	// Create a running job that targets this vault (simulates an in-progress clone).
	job, err := eng.jobManager.Create("clone", "some-source", "job-active-vault")
	if err != nil {
		t.Fatalf("jobManager.Create: %v", err)
	}
	// Don't Complete the job — leave it running.

	// Attempt to rename — should be rejected.
	err = eng.RenameVault(ctx, "job-active-vault", "new-name")
	if err == nil {
		t.Fatal("expected ErrVaultJobActive, got nil")
	}
	if !strings.Contains(err.Error(), "active clone/merge job") {
		t.Errorf("expected ErrVaultJobActive in error, got: %v", err)
	}

	// Clean up: complete the job so the engine can shut down cleanly.
	eng.jobManager.Complete(job)
}

func TestKeywordMaintenanceExcludesSameVaultWriters(t *testing.T) {
	e, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	const vault = "birds"
	resp, err := e.Write(ctx, writeReq(vault, "kestrel", "orchard falcon"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := storage.ParseULID(resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	ws, release, err := e.vaults.BeginWrite(vault)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ClearVault(ctx, vault); !errors.Is(err, auth.ErrVaultBusy) {
		t.Errorf("clear during write: %v", err)
	}
	if _, err := e.ReindexFTSVault(ctx, vault); !errors.Is(err, auth.ErrVaultBusy) {
		t.Errorf("rebuild during write: %v", err)
	}
	release()
	_, readDone, err := e.vaults.Begin(vault)
	if err != nil {
		t.Fatal(err)
	}
	defer readDone()
	_, unlock, err := e.vaults.BeginReset(vault)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.GetEngram(ctx, vault, id); err != nil {
		t.Errorf("read during maintenance: %v", err)
	}
	if _, err := e.Write(ctx, writeReq(vault, "crow", "oak grove")); !errors.Is(err, auth.ErrVaultBusy) {
		t.Errorf("write during maintenance: %v", err)
	}
	if err := e.UpdateTags(ctx, vault, id, nil); !errors.Is(err, auth.ErrVaultBusy) {
		t.Errorf("retag during maintenance: %v", err)
	}
	if _, err := e.Restore(ctx, vault, resp.ID); !errors.Is(err, auth.ErrVaultBusy) {
		t.Errorf("restore during maintenance: %v", err)
	}
	if _, err := e.MergeDuplicates(ctx, vault, ws, storage.DuplicateCluster{Survivor: id}); !errors.Is(err, auth.ErrVaultBusy) {
		t.Errorf("merge during maintenance: %v", err)
	}
	if _, err := e.Write(ctx, writeReq("forest", "cedar", "evergreen tree")); err != nil {
		t.Error(err)
	}
	unlock()
	if _, err := e.Write(ctx, writeReq(vault, "crow", "oak grove")); err != nil {
		t.Fatalf("write after maintenance: %v", err)
	}
}
