package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/replication"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/stretchr/testify/require"
)

// simulateStrippedEvolve reproduces what the pre-fix Evolve left on disk:
// successor engram + supersedes association, predecessor soft-deleted,
// successor with zero entity links.
func simulateStrippedEvolve(t *testing.T, eng *Engine, ws [8]byte, oldULID storage.ULID, content string) storage.ULID {
	t.Helper()
	ctx := context.Background()
	newULID := storage.NewULID()
	now := time.Now()
	batch := eng.store.NewBatch()
	defer batch.Discard()
	require.NoError(t, batch.WriteEngram(ctx, ws, &storage.Engram{
		ID: newULID, Concept: "stripped", Content: content,
		Confidence: 1.0, Stability: 30.0, State: storage.StateActive,
		CreatedAt: now, UpdatedAt: now, LastAccess: now,
	}))
	require.NoError(t, batch.WriteAssociation(ctx, ws, newULID, oldULID, &storage.Association{
		TargetID: oldULID, RelType: storage.RelSupersedes, Weight: 1.0,
		Confidence: 1.0, CreatedAt: now, LastActivated: int32(now.Unix()),
	}))
	require.NoError(t, batch.UpdateEngramState(ctx, ws, oldULID, storage.StateSoftDeleted))
	require.NoError(t, batch.Commit())
	return newULID
}

// TestEvolveEntityLinkRepair_HealsStrippedSuccessor: the repair pass copies
// links forward onto damage created by the pre-fix Evolve, atomically per
// successor, and funds the mention-count and co-occurrence ledgers exactly as
// the write-path carry does.
func TestEvolveEntityLinkRepair_HealsStrippedSuccessor(t *testing.T) {
	eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
	defer cleanup()
	ctx := context.Background()

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault: "test", Concept: "victim", Content: "Carl planted rosemary",
		Entities: []mbp.InlineEntity{
			{Name: "Carl", Type: "person"},
			{Name: "rosemary", Type: "concept"},
		},
	})
	require.NoError(t, err)
	ws := eng.store.ResolveVaultPrefix("test")
	oldULID, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)

	succID := simulateStrippedEvolve(t, eng, ws, oldULID, "Carl planted rosemary (evolved)")
	require.Empty(t, engramEntities(t, eng, ws, succID), "precondition: successor is stripped")

	repaired, links, err := eng.repairEvolveEntityLinksOnce(ws)
	require.NoError(t, err)
	require.Equal(t, 1, repaired)
	require.Equal(t, 2, links)

	require.ElementsMatch(t, []string{"Carl", "rosemary"}, engramEntities(t, eng, ws, succID))
	require.NotEmpty(t, engramRelationships(t, eng, ws, succID),
		"relationship records must be copied forward too")

	flags, revs, err := eng.store.GetDigestState(ctx, ws, succID)
	require.NoError(t, err)
	require.NotZero(t, flags&plugin.DigestEntities)
	require.Zero(t, flags&plugin.DigestRelationships,
		"auto-generated co_occurs_with alone must not close relationship stage 0x10")
	require.Equal(t, uint64(1), revs.Entities)
	require.Equal(t, uint64(1), revs.Relationships,
		"copying co_occurs_with rows must still advance relationship stage revision")

	cands, _, _, err := eng.GetEnrichmentCandidates(ctx, "test", []string{"relationships"}, storage.ULID{}, 10)
	require.NoError(t, err)
	foundSucc := false
	for _, c := range cands {
		if c.ID == succID {
			foundSucc = true
			require.Contains(t, c.MissingStages, "relationships")
		}
	}
	require.True(t, foundSucc, "repaired successor with only co_occurs_with must remain eligible for relationship enrichment")

	// The repaired links are funded: write gave 1, the repair's carry gives 2,
	// and hard-deleting the predecessor must return 1 with the pair intact —
	// the same conservation the write-path carry maintains.
	rec, err := eng.store.GetEntityRecord(ctx, ws, "carl")
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Equal(t, int32(2), rec.MentionCount, "repair must fund the carried link")
	require.Equal(t, 2, coOccurrenceCount(t, eng, ws, "Carl", "rosemary"))

	_, err = eng.store.DeleteEngram(ctx, ws, oldULID)
	require.NoError(t, err)
	rec, err = eng.store.GetEntityRecord(ctx, ws, "carl")
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Equal(t, int32(1), rec.MentionCount)
	require.Equal(t, 1, coOccurrenceCount(t, eng, ws, "Carl", "rosemary"),
		"pair key must survive predecessor pruning after a repair-funded carry")

	// Idempotent: a second round finds nothing to do.
	repaired, _, err = eng.repairEvolveEntityLinksOnce(ws)
	require.NoError(t, err)
	require.Zero(t, repaired)
}

// TestEvolveEntityLinkRepair_HealsChain: A→B→C where both hops were stripped.
// Each round carries links one hop further; the fixpoint loop heals the chain.
func TestEvolveEntityLinkRepair_HealsChain(t *testing.T) {
	eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
	defer cleanup()

	resp, err := eng.Write(context.Background(), &mbp.WriteRequest{
		Vault: "test", Concept: "root", Content: "timshel",
		Entities: []mbp.InlineEntity{{Name: "timshel", Type: "concept"}},
	})
	require.NoError(t, err)
	ws := eng.store.ResolveVaultPrefix("test")
	aID, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)

	bID := simulateStrippedEvolve(t, eng, ws, aID, "timshel v2")
	// Middle hop is itself superseded and soft-deleted.
	cID := simulateStrippedEvolve(t, eng, ws, bID, "timshel v3")

	for round := 0; round < 4; round++ {
		n, _, err := eng.repairEvolveEntityLinksOnce(ws)
		require.NoError(t, err)
		if n == 0 {
			break
		}
	}

	require.Equal(t, []string{"timshel"}, engramEntities(t, eng, ws, bID))
	require.Equal(t, []string{"timshel"}, engramEntities(t, eng, ws, cID),
		"links must travel the whole chain to the live successor")
}

// repairTestEnv builds a store the test can boot several engines over, so the
// repair can be exercised through the real NewEngine/Stop lifecycle.
func repairTestEnv(t *testing.T) (*storage.PebbleStore, *fts.Index, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "muninndb-evolve-repair-test-*")
	require.NoError(t, err)
	db, err := storage.OpenPebble(dir, storage.DefaultOptions())
	if err != nil {
		os.RemoveAll(dir)
		t.Fatal(err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 1000})
	return store, fts.New(db), func() {
		store.Close()
		os.RemoveAll(dir)
	}
}

func newRepairEngine(store *storage.PebbleStore, ftsIdx *fts.Index, delay time.Duration) *Engine {
	embedder := &noopEmbedder{}
	return NewEngine(EngineConfig{
		Store: store, FTSIndex: ftsIdx,
		ActivationEngine:  activation.New(store, &ftsAdapter{ftsIdx}, nil, embedder),
		TriggerSystem:     trigger.New(store, &ftsTrigAdapter{ftsIdx}, nil, embedder),
		Embedder:          embedder,
		EvolveRepairDelay: &delay,
	})
}

// TestEvolveEntityLinkRepair_EngineLifecycleAndWatermark drives the repair
// through the real engine lifecycle rather than calling the pass directly —
// deleting the NewEngine spawn line (or breaking the delay/stop plumbing)
// turns this red while the direct-call tests stay green.
//
// Boot 1 has damage on disk and a short repair delay: the pass must heal it
// and watermark the vault. Boot 2 faces NEW damage in the same vault: the
// watermark must make it skip, so the new stripped successor stays stripped.
// That skip is the documented cost of not paying a full soft-deleted scan on
// every boot — new damage cannot occur once the write-path carry is deployed.
func TestEvolveEntityLinkRepair_EngineLifecycleAndWatermark(t *testing.T) {
	store, ftsIdx, cleanup := repairTestEnv(t)
	defer cleanup()
	ctx := context.Background()

	// Seed damage with a long-delay engine whose repair pass never fires.
	seed := newRepairEngine(store, ftsIdx, time.Hour)
	resp, err := seed.Write(ctx, &mbp.WriteRequest{
		Vault: "test", Concept: "victim", Content: "Pi charts the river",
		Entities: []mbp.InlineEntity{{Name: "Pi", Type: "person"}},
	})
	require.NoError(t, err)
	ws := store.ResolveVaultPrefix("test")
	oldULID, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)
	succ1 := simulateStrippedEvolve(t, seed, ws, oldULID, "Pi charts the river (evolved)")
	seed.Stop()

	// Boot 1: the startup pass must heal the damage and mark the vault.
	boot1 := newRepairEngine(store, ftsIdx, time.Millisecond)
	select {
	case <-boot1.evolveRepairDone:
	case <-time.After(10 * time.Second):
		t.Fatal("repair pass did not complete within 10s of engine start")
	}
	require.ElementsMatch(t, []string{"Pi"}, engramEntities(t, boot1, ws, succ1),
		"boot-time repair must heal the stripped successor")
	mark, err := store.GetEvolveRepairMark(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, evolveRepairVersion, mark, "clean pass must watermark the vault")

	// New damage after the watermark.
	resp2, err := boot1.Write(ctx, &mbp.WriteRequest{
		Vault: "test", Concept: "victim2", Content: "Rowan walks the edge",
		Entities: []mbp.InlineEntity{{Name: "Rowan", Type: "person"}},
	})
	require.NoError(t, err)
	old2, err := storage.ParseULID(resp2.ID)
	require.NoError(t, err)
	succ2 := simulateStrippedEvolve(t, boot1, ws, old2, "Rowan walks the edge (evolved)")
	boot1.Stop()

	// Boot 2: the watermark short-circuits the vault; the pass completes
	// without touching the new damage.
	boot2 := newRepairEngine(store, ftsIdx, time.Millisecond)
	select {
	case <-boot2.evolveRepairDone:
	case <-time.After(10 * time.Second):
		t.Fatal("watermarked pass did not complete within 10s of engine start")
	}
	require.Empty(t, engramEntities(t, boot2, ws, succ2),
		"watermarked vault must be skipped — a full re-scan on every boot is what the watermark exists to prevent")
	boot2.Stop()
}

// stripedChainWithDescendingULIDs lays down a pre-fix stripped supersede
// chain whose successor ULIDs sort BELOW their predecessors. The 0x0B state
// scan walks in ULID order, so each repair round can only carry links one hop
// down such a chain — the shape that makes the round cap bind.
func strippedChainWithDescendingULIDs(t *testing.T, eng *Engine, ws [8]byte, hops int) []storage.ULID {
	t.Helper()
	ctx := context.Background()
	now := time.Now()

	ids := make([]storage.ULID, hops+1)
	for i := range ids {
		// Root gets the LARGEST ULID; each successor sorts below its predecessor.
		ids[i] = storage.ULID{0xF0 - byte(i), 0x01, byte(i)}
	}

	require.NoError(t, eng.store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
		Name: "deepchain", Type: "concept", Source: "inline",
	}, "inline"))

	// Root: has the entity link.
	_, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
		ID: ids[0], Concept: "root", Content: "deep chain root",
		Confidence: 1.0, Stability: 30.0, State: storage.StateActive,
		CreatedAt: now, UpdatedAt: now, LastAccess: now,
	})
	require.NoError(t, err)
	require.NoError(t, eng.store.WriteEntityEngramLink(ctx, ws, ids[0], "deepchain"))

	// Each hop: successor engram + supersedes association, predecessor
	// soft-deleted, successor stripped — what the pre-fix Evolve left behind.
	for i := 1; i <= hops; i++ {
		batch := eng.store.NewBatch()
		require.NoError(t, batch.WriteEngram(ctx, ws, &storage.Engram{
			ID: ids[i], Concept: "hop", Content: "deep chain hop",
			Confidence: 1.0, Stability: 30.0, State: storage.StateActive,
			CreatedAt: now, UpdatedAt: now, LastAccess: now,
		}))
		require.NoError(t, batch.WriteAssociation(ctx, ws, ids[i], ids[i-1], &storage.Association{
			TargetID: ids[i-1], RelType: storage.RelSupersedes, Weight: 1.0,
			Confidence: 1.0, CreatedAt: now, LastActivated: int32(now.Unix()),
		}))
		require.NoError(t, batch.UpdateEngramState(ctx, ws, ids[i-1], storage.StateSoftDeleted))
		require.NoError(t, batch.Commit())
		batch.Discard()
	}
	return ids
}

// TestEvolveEntityLinkRepair_RoundCapExhaustionIsNotClean pins the F-class
// defect the sweep refactor closed: a vault whose repair exhausts the round
// cap while rounds are still repairing must NOT report clean — a watermark
// written at that point would strand the unrepaired tail forever, on every
// future boot.
func TestEvolveEntityLinkRepair_RoundCapExhaustionIsNotClean(t *testing.T) {
	eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
	defer cleanup()

	ws := eng.store.ResolveVaultPrefix("test")
	ids := strippedChainWithDescendingULIDs(t, eng, ws, 40)

	repaired, _, clean := eng.sweepEvolveRepairVault("test", ws)
	require.False(t, clean,
		"cap exhaustion with rounds still repairing must not count as clean")
	require.Equal(t, 32, repaired, "one hop per round up to the cap")
	require.Empty(t, engramEntities(t, eng, ws, ids[40]),
		"precondition of the defect: the tail is still stripped when the cap binds")

	// A later boot's sweep picks up where the cap stopped and converges.
	repaired2, _, clean2 := eng.sweepEvolveRepairVault("test", ws)
	require.True(t, clean2, "the follow-up sweep converges and may watermark")
	require.Equal(t, 8, repaired2)
	require.Equal(t, []string{"deepchain"}, engramEntities(t, eng, ws, ids[40]),
		"the tail heals across boots precisely because the first sweep withheld the watermark")
}

// TestEvolveEntityLinkRepair_SkipsAlreadyDigested pins the digest-set skip: a
// stripped successor that is already marked DigestEntities (as ReplayEnrichment,
// which takes no casLock, leaves it after funding the same successor in the repair
// window) must NOT be re-funded — the digest bit is the funded-marker. The
// successor is deliberately left link-less so the has-links skip does NOT fire and
// only the digest skip can prevent the double-fund.
func TestEvolveEntityLinkRepair_SkipsAlreadyDigested(t *testing.T) {
	eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
	defer cleanup()
	ctx := context.Background()

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault: "test", Concept: "victim", Content: "Dana shipped the release",
		Entities: []mbp.InlineEntity{
			{Name: "Dana", Type: "person"},
			{Name: "release", Type: "concept"},
		},
	})
	require.NoError(t, err)
	ws := eng.store.ResolveVaultPrefix("test")
	oldULID, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)

	succID := simulateStrippedEvolve(t, eng, ws, oldULID, "Dana shipped the release (evolved)")
	require.Empty(t, engramEntities(t, eng, ws, succID), "precondition: successor is stripped (no links)")

	// Simulate ReplayEnrichment having already healed + marked this successor.
	require.NoError(t, eng.store.SetDigestFlag(ctx, ws, plugin.ULID(succID), plugin.DigestEntities))

	mentionBefore, err := eng.store.GetEntityRecord(ctx, ws, "dana")
	require.NoError(t, err)
	require.NotNil(t, mentionBefore)

	repaired, _, err := eng.repairEvolveEntityLinksOnce(ws)
	require.NoError(t, err)
	require.Zero(t, repaired, "a digest-marked successor must be skipped, not re-funded")
	require.Empty(t, engramEntities(t, eng, ws, succID), "skip must write no links")

	mentionAfter, err := eng.store.GetEntityRecord(ctx, ws, "dana")
	require.NoError(t, err)
	require.Equal(t, mentionBefore.MentionCount, mentionAfter.MentionCount,
		"skip must not double-fund the mention ledger")
}

func TestEvolveEntityLinkRepair_AdvancesRelationshipStageRevAndUpdatedAtForCAS(t *testing.T) {
	eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
	defer cleanup()
	ctx := context.Background()

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault: "test", Concept: "victim-rel", Content: "Carl planted rosemary in spring",
		Entities: []mbp.InlineEntity{
			{Name: "Carl", Type: "person"},
			{Name: "rosemary", Type: "concept"},
		},
		EntityRelationships: []mbp.InlineEntityRelationship{
			{FromEntity: "Carl", ToEntity: "rosemary", RelType: "planted", Weight: 0.9},
		},
	})
	require.NoError(t, err)
	ws := eng.store.ResolveVaultPrefix("test")
	oldULID, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)

	succID := simulateStrippedEvolve(t, eng, ws, oldULID, "Carl planted rosemary in autumn")
	beforeSucc, err := eng.store.GetEngramUncached(ctx, ws, succID)
	require.NoError(t, err)
	preRepairUpdatedAt := beforeSucc.UpdatedAt
	inputRev := enrichmentInputRev(beforeSucc)

	repaired, _, err := eng.repairEvolveEntityLinksOnce(ws)
	require.NoError(t, err)
	require.Equal(t, 1, repaired)

	afterSucc, err := eng.store.GetEngramUncached(ctx, ws, succID)
	require.NoError(t, err)
	require.True(t, afterSucc.UpdatedAt.After(preRepairUpdatedAt),
		"repair must monotonically advance UpdatedAt: before=%v after=%v", preRepairUpdatedAt, afterSucc.UpdatedAt)

	flags, revs, err := eng.store.GetDigestState(ctx, ws, succID)
	require.NoError(t, err)
	require.NotZero(t, flags&plugin.DigestEntities)
	require.NotZero(t, flags&plugin.DigestRelationships)
	require.Equal(t, uint64(1), revs.Entities)
	require.Equal(t, uint64(1), revs.Relationships)

	rev0 := uint64(0)
	_, err = eng.ApplyEnrichment(ctx, "test", &EnrichmentApplyRequest{
		ID: succID.String(),
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "Carl", ToEntity: "rosemary", RelType: "stale_rel", Weight: 0.5},
		},
		StagesCompleted:  []string{"relationships"},
		ExpectedInputRev: &inputRev,
		ExpectedStageRev: &rev0,
	})
	require.True(t, errors.Is(err, ErrEnrichmentConflict),
		"pre-repair relationship edit expecting stage rev 0 must conflict, got %v", err)

	_, err = eng.ApplyEnrichment(ctx, "test", &EnrichmentApplyRequest{
		ID: succID.String(),
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "Carl", ToEntity: "rosemary", RelType: "stale_ts_rel", Weight: 0.5},
		},
		StagesCompleted:   []string{"relationships"},
		ExpectedUpdatedAt: preRepairUpdatedAt,
	})
	require.True(t, errors.Is(err, ErrEnrichmentConflict),
		"pre-repair relationship edit expecting old UpdatedAt must conflict, got %v", err)

	resp2, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault: "test", Concept: "victim-existing-rel", Content: "Ada built engine",
		Entities: []mbp.InlineEntity{
			{Name: "Ada", Type: "person"},
			{Name: "engine", Type: "concept"},
		},
		EntityRelationships: []mbp.InlineEntityRelationship{
			{FromEntity: "Ada", ToEntity: "engine", RelType: "built", Weight: 0.9},
		},
	})
	require.NoError(t, err)
	old2, err := storage.ParseULID(resp2.ID)
	require.NoError(t, err)
	succ2 := simulateStrippedEvolve(t, eng, ws, old2, "Ada tuned engine")
	succ2Before, err := eng.store.GetEngramUncached(ctx, ws, succ2)
	require.NoError(t, err)
	_, err = eng.ApplyEnrichment(ctx, "test", &EnrichmentApplyRequest{
		ID: succ2.String(),
		Relationships: []EnrichmentApplyRelationship{
			{FromEntity: "Ada", ToEntity: "engine", RelType: "tuned", Weight: 0.95},
		},
		StagesCompleted:   []string{"relationships"},
		ExpectedUpdatedAt: succ2Before.UpdatedAt,
	})
	require.NoError(t, err)

	repaired2, _, err := eng.repairEvolveEntityLinksOnce(ws)
	require.NoError(t, err)
	require.Equal(t, 1, repaired2)
	rels2 := engramRelationships(t, eng, ws, succ2)
	require.Len(t, rels2, 1, "repair must not clobber or append over existing relationship edits")
	require.Equal(t, "tuned", rels2[0].RelType)
	_, revs2, err := eng.store.GetDigestState(ctx, ws, succ2)
	require.NoError(t, err)
	require.Equal(t, uint64(1), revs2.Entities)
	require.Equal(t, uint64(1), revs2.Relationships)
}

func TestEvolveEntityLinkRepair_ClearAndHardDeleteDoNotResurrect(t *testing.T) {
	t.Run("ClearVault blocked during paused repair and leaves zero resurrected records after clear", func(t *testing.T) {
		store, ftsIdx, cleanup := repairTestEnv(t)
		defer cleanup()
		ctx := context.Background()

		seed := newRepairEngine(store, ftsIdx, time.Hour)
		resp, err := seed.Write(ctx, &mbp.WriteRequest{
			Vault: "test", Concept: "clear-race", Content: "Carl planted rosemary",
			Entities: []mbp.InlineEntity{
				{Name: "Carl", Type: "person"},
				{Name: "rosemary", Type: "concept"},
			},
		})
		require.NoError(t, err)
		ws := store.ResolveVaultPrefix("test")
		oldULID, err := storage.ParseULID(resp.ID)
		require.NoError(t, err)
		succID := simulateStrippedEvolve(t, seed, ws, oldULID, "Carl planted rosemary (v2)")
		seed.Stop()

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, id storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && id == succID {
				close(paused)
				<-resume
			}
		})

		boot := newRepairEngine(store, ftsIdx, time.Millisecond)
		defer boot.Stop()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			restore()
			close(resume)
			t.Fatal("startup repair did not reach beforeCommit hook")
		}

		clearErr := boot.ClearVault(ctx, "test")
		require.ErrorIs(t, clearErr, auth.ErrVaultBusy, "ClearVault must be blocked while repair holds vault write admission")

		close(resume)
		select {
		case <-boot.evolveRepairDone:
		case <-time.After(5 * time.Second):
			restore()
			t.Fatal("startup repair did not finish after resume")
		}
		restore()

		require.NoError(t, boot.ClearVault(ctx, "test"))

		_, err = store.GetEngramUncached(ctx, ws, succID)
		require.ErrorIs(t, err, storage.ErrNotFound, "cleared successor must not be resurrected")
		_, err = store.GetEngramUncached(ctx, ws, oldULID)
		require.ErrorIs(t, err, storage.ErrNotFound, "cleared predecessor must not be resurrected")

		for _, state := range []storage.LifecycleState{storage.StateActive, storage.StateSoftDeleted, storage.StateArchived} {
			var ids []storage.ULID
			require.NoError(t, store.ScanEngramsByState(ctx, ws, state, func(id storage.ULID) error {
				ids = append(ids, id)
				return nil
			}))
			require.Empty(t, ids, "0x0B state index for state %d must stay empty after clear", state)
		}

		mark, err := store.GetEvolveRepairMark(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, uint8(0), mark, "clear must remove repair watermark")
	})

	t.Run("repair skips vault when reset admission is already held", func(t *testing.T) {
		eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
		defer cleanup()
		ctx := context.Background()

		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault: "test", Concept: "reset-held", Content: "Maya wrote docs",
			Entities: []mbp.InlineEntity{{Name: "Maya", Type: "person"}},
		})
		require.NoError(t, err)
		ws := eng.store.ResolveVaultPrefix("test")
		oldULID, err := storage.ParseULID(resp.ID)
		require.NoError(t, err)
		succID := simulateStrippedEvolve(t, eng, ws, oldULID, "Maya revised docs")

		_, releaseReset, err := eng.vaults.BeginReset("test")
		require.NoError(t, err)
		eng.repairEvolveVault(ctx, "test")
		releaseReset()

		require.Empty(t, engramEntities(t, eng, ws, succID), "repair must not run while reset admission is held")
		mark, err := eng.legacyRepairs.GetEvolveRepairMark(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, uint8(0), mark, "skipped vault must remain unmarked")
	})

	t.Run("hard delete while repair paused before commit leaves zero resurrected records", func(t *testing.T) {
		eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
		defer cleanup()
		ctx := context.Background()

		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault: "test", Concept: "hard-delete-race", Content: "Nora deployed service",
			Entities: []mbp.InlineEntity{
				{Name: "Nora", Type: "person"},
				{Name: "service", Type: "concept"},
			},
			EntityRelationships: []mbp.InlineEntityRelationship{
				{FromEntity: "Nora", ToEntity: "service", RelType: "deployed", Weight: 0.9},
			},
		})
		require.NoError(t, err)
		ws := eng.store.ResolveVaultPrefix("test")
		oldULID, err := storage.ParseULID(resp.ID)
		require.NoError(t, err)
		succID := simulateStrippedEvolve(t, eng, ws, oldULID, "Nora upgraded service")

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, id storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommitLocked" && id == succID {
				close(paused)
				<-resume
			}
		})

		repairDone := make(chan struct{})
		go func() {
			defer close(repairDone)
			eng.repairEvolveVault(ctx, "test")
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			restore()
			close(resume)
			t.Fatal("repair did not reach beforeCommitLocked hook")
		}
		require.True(t, eng.store.(*storage.PebbleStore).EngramStripeHeldForTesting(succID), "repair must hold engram stripe lock across commit")

		delDone := make(chan error, 1)
		go func() {
			_, delErr := eng.Forget(ctx, &mbp.ForgetRequest{
				Vault: "test",
				ID:    succID.String(),
				Hard:  true,
			})
			delDone <- delErr
		}()

		select {
		case delErr := <-delDone:
			restore()
			close(resume)
			t.Fatalf("hard delete completed while repair still held stripe lock (err=%v)", delErr)
		case <-time.After(50 * time.Millisecond):
		}

		close(resume)
		select {
		case <-repairDone:
		case <-time.After(5 * time.Second):
			restore()
			t.Fatal("repair did not finish after resume")
		}
		restore()

		select {
		case delErr := <-delDone:
			require.NoError(t, delErr)
		case <-time.After(5 * time.Second):
			t.Fatal("hard delete did not complete after repair resumed")
		}

		_, err = eng.store.GetEngramUncached(ctx, ws, succID)
		require.ErrorIs(t, err, storage.ErrNotFound, "hard-deleted successor must not be resurrected")
		require.Empty(t, engramEntities(t, eng, ws, succID))
		require.Empty(t, engramRelationships(t, eng, ws, succID))
		_, _, stateErr := eng.store.GetDigestState(ctx, ws, succID)
		require.ErrorIs(t, stateErr, pebble.ErrNotFound)

		for _, state := range []storage.LifecycleState{storage.StateActive, storage.StateSoftDeleted, storage.StateArchived} {
			var found bool
			require.NoError(t, eng.store.ScanEngramsByState(ctx, ws, state, func(id storage.ULID) error {
				if id == succID {
					found = true
				}
				return nil
			}))
			require.False(t, found, "0x0B state index for state %d must not contain hard-deleted successor", state)
		}

		did, err := eng.legacyRepairs.RepairEvolveEntityCarry(ctx, ws, succID, []string{"Nora"}, nil, plugin.DigestEntities)
		require.NoError(t, err)
		require.False(t, did, "repair after hard delete must observe ErrNotFound and write nothing")
		_, err = eng.store.GetEngramUncached(ctx, ws, succID)
		require.ErrorIs(t, err, storage.ErrNotFound)
	})

	t.Run("hard delete while repair paused before acquiring locks leaves zero resurrected records", func(t *testing.T) {
		eng, _, _, cleanup := newEngineOverDB(t, openMemPebble(t))
		defer cleanup()
		ctx := context.Background()

		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault: "test", Concept: "hard-delete-staged-race", Content: "Nora deployed service",
			Entities: []mbp.InlineEntity{
				{Name: "Nora", Type: "person"},
				{Name: "service", Type: "concept"},
			},
			EntityRelationships: []mbp.InlineEntityRelationship{
				{FromEntity: "Nora", ToEntity: "service", RelType: "deployed", Weight: 0.9},
			},
		})
		require.NoError(t, err)
		ws := eng.store.ResolveVaultPrefix("test")
		oldULID, err := storage.ParseULID(resp.ID)
		require.NoError(t, err)
		succID := simulateStrippedEvolve(t, eng, ws, oldULID, "Nora upgraded service")

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, id storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && id == succID {
				close(paused)
				<-resume
			}
		})

		repairDone := make(chan struct{})
		go func() {
			defer close(repairDone)
			eng.repairEvolveVault(ctx, "test")
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			restore()
			close(resume)
			t.Fatal("repair did not reach beforeCommit hook")
		}
		require.False(t, eng.store.(*storage.PebbleStore).EngramStripeHeldForTesting(succID), "repair must not hold engram stripe lock before acquiring applierMu")

		_, delErr := eng.Forget(ctx, &mbp.ForgetRequest{
			Vault: "test",
			ID:    succID.String(),
			Hard:  true,
		})
		require.NoError(t, delErr)

		close(resume)
		select {
		case <-repairDone:
		case <-time.After(5 * time.Second):
			restore()
			t.Fatal("repair did not finish after resume")
		}
		restore()

		_, err = eng.store.GetEngramUncached(ctx, ws, succID)
		require.ErrorIs(t, err, storage.ErrNotFound, "hard-deleted successor must not be resurrected")
		require.Empty(t, engramEntities(t, eng, ws, succID))
		require.Empty(t, engramRelationships(t, eng, ws, succID))
		_, _, stateErr := eng.store.GetDigestState(ctx, ws, succID)
		require.ErrorIs(t, stateErr, pebble.ErrNotFound)
	})
}

func TestEvolveEntityLinkRepair_CorruptBodyChecksumAbortsAndLeavesUnmarked(t *testing.T) {
	db := openMemPebble(t)
	eng, _, _, cleanup := newEngineOverDB(t, db)
	defer cleanup()
	ctx := context.Background()

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault: "test", Concept: "crc-victim", Content: "Carl planted rosemary",
		Entities: []mbp.InlineEntity{{Name: "Carl", Type: "person"}},
	})
	require.NoError(t, err)
	ws := eng.store.ResolveVaultPrefix("test")
	oldULID, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)
	succID := simulateStrippedEvolve(t, eng, ws, oldULID, "plain uncompressed body")

	key := keys.EngramKey(ws, succID)
	rawVal, closer, err := db.Get(key)
	require.NoError(t, err)
	corrupted := append([]byte(nil), rawVal...)
	require.NoError(t, closer.Close())
	require.Zero(t, corrupted[5]&erf.FlagContentCompressed, "precondition: plain uncompressed content")
	contentOff := binary.BigEndian.Uint32(corrupted[erf.OffsetContentOff : erf.OffsetContentOff+4])
	corrupted[contentOff] ^= 0x01
	require.True(t, erf.VerifyCRC16(corrupted[0:8]), "precondition: header CRC16 still valid")
	require.False(t, erf.VerifyCRC32(corrupted), "precondition: body CRC32 invalidated")
	require.NoError(t, db.Set(key, corrupted, pebble.NoSync))

	_, _, err = eng.repairEvolveEntityLinksOnce(ws)
	require.Error(t, err)
	require.Contains(t, err.Error(), "crc32")

	eng.repairEvolveVault(ctx, "test")

	afterVal, afterCloser, err := db.Get(key)
	require.NoError(t, err)
	afterBytes := append([]byte(nil), afterVal...)
	require.NoError(t, afterCloser.Close())
	require.False(t, erf.VerifyCRC32(afterBytes), "repair must not stamp a valid CRC32 over corrupted content")

	_, err = eng.store.GetEngramUncached(ctx, ws, succID)
	require.Error(t, err, "corrupted successor must still fail normal decode")

	mark, err := eng.legacyRepairs.GetEvolveRepairMark(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, uint8(0), mark, "checksum failure must leave vault watermark unmarked")
}

func TestEvolveEntityLinkRepair_PredecessorCorruptRelationshipAbortsAndLeavesUnmarked(t *testing.T) {
	db := openMemPebble(t)
	eng, _, _, cleanup := newEngineOverDB(t, db)
	defer cleanup()
	ctx := context.Background()

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault: "test", Concept: "pred-corrupt-rel", Content: "Ada built compiler",
		Entities: []mbp.InlineEntity{
			{Name: "Ada", Type: "person"},
			{Name: "compiler", Type: "concept"},
		},
	})
	require.NoError(t, err)
	ws := eng.store.ResolveVaultPrefix("test")
	oldULID, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)
	succID := simulateStrippedEvolve(t, eng, ws, oldULID, "Ada improved compiler")

	corruptRelKey := keys.RelationshipKey(ws, [16]byte(oldULID), keys.EntityNameHash("Ada"), keys.PredicateHash("built"), keys.EntityNameHash("compiler"))
	require.NoError(t, db.Set(corruptRelKey, []byte{0xff, 0x00, 0xfe}, pebble.NoSync))

	_, _, err = eng.repairEvolveEntityLinksOnce(ws)
	require.Error(t, err)

	eng.repairEvolveVault(ctx, "test")
	mark, err := eng.legacyRepairs.GetEvolveRepairMark(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, uint8(0), mark, "corrupt predecessor relationship must leave vault unmarked")
	require.Empty(t, engramEntities(t, eng, ws, succID))
}

func TestEvolveEntityLinkRepair_DeterministicUpdatedAtAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 100, time.UTC)
	predID := storage.NewULID()
	succID := storage.NewULID()

	seedReplica := func(t *testing.T) (*Engine, *pebble.DB, [8]byte, func()) {
		t.Helper()
		db := openMemPebble(t)
		eng, _, _, cleanup := newEngineOverDB(t, db)
		ws := eng.store.ResolveVaultPrefix("test")
		require.NoError(t, eng.store.WriteVaultName(ws, "test"))

		require.NoError(t, eng.store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
			Name: "Ada", Type: "person", Source: "inline",
		}, "inline"))
		require.NoError(t, eng.store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
			Name: "Engine", Type: "concept", Source: "inline",
		}, "inline"))

		batch := eng.store.NewBatch()
		defer batch.Discard()
		require.NoError(t, batch.WriteEngram(ctx, ws, &storage.Engram{
			ID: predID, Concept: "replica-pred", Content: "Ada built Engine",
			Confidence: 1.0, Stability: 30.0, State: storage.StateSoftDeleted,
			CreatedAt: t0, UpdatedAt: t0, LastAccess: t0,
		}))
		require.NoError(t, batch.WriteEngram(ctx, ws, &storage.Engram{
			ID: succID, Concept: "replica-succ", Content: "Ada refined Engine",
			Confidence: 1.0, Stability: 30.0, State: storage.StateActive,
			CreatedAt: t0, UpdatedAt: t0, LastAccess: t0,
		}))
		require.NoError(t, batch.WriteAssociation(ctx, ws, succID, predID, &storage.Association{
			TargetID: predID, RelType: storage.RelSupersedes, Weight: 1.0,
			Confidence: 1.0, CreatedAt: t0, LastActivated: int32(t0.Unix()),
		}))
		require.NoError(t, batch.Commit())

		require.NoError(t, eng.store.WriteEntityEngramLink(ctx, ws, predID, "Ada"))
		require.NoError(t, eng.store.WriteEntityEngramLink(ctx, ws, predID, "Engine"))
		require.NoError(t, eng.store.UpsertRelationshipRecord(ctx, ws, predID, storage.RelationshipRecord{
			FromEntity: "Ada", ToEntity: "Engine", RelType: "built", Weight: 0.9, Source: "inline",
		}))
		return eng, db, ws, cleanup
	}

	engA, dbA, wsA, cleanupA := seedReplica(t)
	defer cleanupA()
	engB, dbB, wsB, cleanupB := seedReplica(t)
	defer cleanupB()

	repairedA, _, err := engA.repairEvolveEntityLinksOnce(wsA)
	require.NoError(t, err)
	require.Equal(t, 1, repairedA)

	time.Sleep(10 * time.Millisecond)

	repairedB, _, err := engB.repairEvolveEntityLinksOnce(wsB)
	require.NoError(t, err)
	require.Equal(t, 1, repairedB)

	afterA, err := engA.store.GetEngramUncached(ctx, wsA, succID)
	require.NoError(t, err)
	afterB, err := engB.store.GetEngramUncached(ctx, wsB, succID)
	require.NoError(t, err)

	wantUpdatedAt := t0.Add(time.Nanosecond)
	require.True(t, afterA.UpdatedAt.Equal(wantUpdatedAt), "node A UpdatedAt = %v, want %v", afterA.UpdatedAt, wantUpdatedAt)
	require.True(t, afterB.UpdatedAt.Equal(wantUpdatedAt), "node B UpdatedAt = %v, want %v", afterB.UpdatedAt, wantUpdatedAt)
	require.True(t, afterA.UpdatedAt.Equal(afterB.UpdatedAt), "replica UpdatedAt mismatch: A=%v B=%v", afterA.UpdatedAt, afterB.UpdatedAt)

	rawA, closerA, err := dbA.Get(keys.EngramKey(wsA, succID))
	require.NoError(t, err)
	bytesA := append([]byte(nil), rawA...)
	require.NoError(t, closerA.Close())
	rawB, closerB, err := dbB.Get(keys.EngramKey(wsB, succID))
	require.NoError(t, err)
	bytesB := append([]byte(nil), rawB...)
	require.NoError(t, closerB.Close())
	require.Equal(t, bytesA, bytesB, "repaired 0x01 records must be byte-identical across replicas")

	candsB, _, _, err := engB.GetEnrichmentCandidates(ctx, "test", []string{"summary"}, storage.ULID{}, 10)
	require.NoError(t, err)
	require.Len(t, candsB, 1)
	require.Equal(t, succID, candsB[0].ID)

	_, err = engA.ApplyEnrichment(ctx, "test", &EnrichmentApplyRequest{
		ID:                succID.String(),
		Summary:           "cross-node CAS apply",
		StagesCompleted:   []string{"summary"},
		ExpectedUpdatedAt: candsB[0].UpdatedAt,
	})
	require.NoError(t, err, "candidate token from replica B must apply cleanly on replica A")

	_, err = engB.ApplyEnrichment(ctx, "test", &EnrichmentApplyRequest{
		ID:                succID.String(),
		Summary:           "stale pre-repair token",
		StagesCompleted:   []string{"summary"},
		ExpectedUpdatedAt: t0,
	})
	require.ErrorIs(t, err, ErrEnrichmentConflict, "pre-repair ExpectedUpdatedAt must still conflict")
}

func TestEvolveEntityLinkRepair_ReplicatedHardDeleteAndVaultClearDoNotResurrect(t *testing.T) {
	setupLeaderFollower := func(t *testing.T) (
		leaderEng *Engine,
		followerEng *Engine,
		followerStore *storage.PebbleStore,
		followerDB *pebble.DB,
		applier *replication.Applier,
		drainToFollower func() int,
		ws [8]byte,
		oldULID storage.ULID,
		succID storage.ULID,
	) {
		t.Helper()
		ctx := context.Background()

		var replMu sync.Mutex
		var pending []replication.ReplicationEntry
		var nextSeq uint64

		leaderDB := openMemPebble(t)
		leaderStore := storage.NewPebbleStore(leaderDB, storage.PebbleStoreConfig{
			CacheSize: 1000,
			RepLogAppend: func(op uint8, key, value []byte) error {
				replMu.Lock()
				nextSeq++
				pending = append(pending, replication.ReplicationEntry{
					Seq:   nextSeq,
					Op:    replication.WALOp(op),
					Key:   bytes.Clone(key),
					Value: bytes.Clone(value),
				})
				replMu.Unlock()
				return nil
			},
		})
		t.Cleanup(func() { _ = leaderStore.Close() })
		leaderFTS := fts.New(leaderDB)
		leaderEng = newRepairEngine(leaderStore, leaderFTS, time.Hour)
		t.Cleanup(leaderEng.Stop)

		followerDB = openMemPebble(t)
		followerStore = storage.NewPebbleStore(followerDB, storage.PebbleStoreConfig{CacheSize: 1000})
		t.Cleanup(func() { _ = followerStore.Close() })
		followerFTS := fts.New(followerDB)
		followerEng = newRepairEngine(followerStore, followerFTS, time.Hour)
		t.Cleanup(followerEng.Stop)

		applier = replication.NewApplier(followerDB)
		applier.SetApplyGuard(followerStore.ApplyGuard())
		applier.SetCommitHooks(
			func(repr []byte) {
				followerStore.InvalidateCommittedCaches(repr)
				followerStore.NoteCommittedRepr(repr)
			},
			func() {
				followerStore.InvalidateAllCaches()
				followerStore.ResetAllRetired()
			},
		)
		applier.SetPostCommitHook(followerStore.InvalidateCommittedCounts)

		drainToFollower = func() int {
			replMu.Lock()
			batch := pending
			pending = nil
			replMu.Unlock()
			for _, entry := range batch {
				require.NoError(t, applier.Apply(entry))
			}
			return len(batch)
		}

		resp, err := leaderEng.Write(ctx, &mbp.WriteRequest{
			Vault:   "test",
			Concept: "repl-race",
			Content: "Carl planted rosemary",
			Entities: []mbp.InlineEntity{
				{Name: "Carl", Type: "person"},
				{Name: "rosemary", Type: "concept"},
			},
			EntityRelationships: []mbp.InlineEntityRelationship{
				{FromEntity: "Carl", ToEntity: "rosemary", RelType: "planted", Weight: 0.9},
			},
		})
		require.NoError(t, err)
		ws = leaderStore.ResolveVaultPrefix("test")
		oldULID, err = storage.ParseULID(resp.ID)
		require.NoError(t, err)
		succID = simulateStrippedEvolve(t, leaderEng, ws, oldULID, "Carl planted rosemary (v2)")
		require.Positive(t, drainToFollower())
		require.Empty(t, engramEntities(t, followerEng, ws, succID), "precondition: follower successor is stripped")
		return leaderEng, followerEng, followerStore, followerDB, applier, drainToFollower, ws, oldULID, succID
	}

	assertNoOrphanKeys := func(t *testing.T, db *pebble.DB, ws [8]byte, id storage.ULID) {
		t.Helper()
		for _, pfx := range [][]byte{
			keys.EntityEngramLinkPrefix(ws, [16]byte(id)),
			keys.RelationshipEngramPrefix(ws, [16]byte(id)),
		} {
			iter, err := storage.PrefixIterator(db, pfx)
			require.NoError(t, err)
			hasAny := iter.First()
			require.NoError(t, iter.Close())
			require.False(t, hasAny, "unexpected orphan key under prefix %x", pfx[:1])
		}
		for _, name := range []string{"Carl", "rosemary"} {
			revKey := keys.EntityReverseIndexKey(keys.EntityNameHash(name), ws, [16]byte(id))
			_, closer, err := db.Get(revKey)
			if err == nil {
				_ = closer.Close()
			}
			require.ErrorIs(t, err, pebble.ErrNotFound, "unexpected orphan 0x23 reverse link for %s", name)
			relIdxKey := keys.RelEntityIndexKey(ws, keys.EntityNameHash(name), [16]byte(id))
			_, closer, err = db.Get(relIdxKey)
			if err == nil {
				_ = closer.Close()
			}
			require.ErrorIs(t, err, pebble.ErrNotFound, "unexpected orphan 0x26 rel-entity index for %s", name)
		}
	}

	t.Run("replicated hard delete while repair paused before commit", func(t *testing.T) {
		ctx := context.Background()
		leaderEng, followerEng, followerStore, followerDB, _, drainToFollower, ws, _, succID := setupLeaderFollower(t)

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, id storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && id == succID {
				close(paused)
				<-resume
			}
		})

		repairDone := make(chan struct{})
		go func() {
			defer close(repairDone)
			followerEng.repairEvolveVault(ctx, "test")
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			restore()
			close(resume)
			t.Fatal("repair did not reach beforeCommit hook")
		}

		_, err := leaderEng.Forget(ctx, &mbp.ForgetRequest{
			Vault: "test",
			ID:    succID.String(),
			Hard:  true,
		})
		require.NoError(t, err)
		require.Positive(t, drainToFollower())

		close(resume)
		select {
		case <-repairDone:
		case <-time.After(5 * time.Second):
			restore()
			t.Fatal("repair did not finish after resume")
		}
		restore()

		_, err = followerStore.GetEngramUncached(ctx, ws, succID)
		require.ErrorIs(t, err, storage.ErrNotFound, "replicated hard delete must not be resurrected by repair")
		_, _, stateErr := followerStore.GetDigestState(ctx, ws, succID)
		require.ErrorIs(t, stateErr, pebble.ErrNotFound)
		assertNoOrphanKeys(t, followerDB, ws, succID)
		for _, state := range []storage.LifecycleState{storage.StateActive, storage.StateSoftDeleted, storage.StateArchived} {
			var found bool
			require.NoError(t, followerStore.ScanEngramsByState(ctx, ws, state, func(id storage.ULID) error {
				if id == succID {
					found = true
				}
				return nil
			}))
			require.False(t, found)
		}
	})

	t.Run("replicated vault clear while repair paused before commit", func(t *testing.T) {
		ctx := context.Background()
		leaderEng, followerEng, followerStore, followerDB, _, drainToFollower, ws, oldULID, succID := setupLeaderFollower(t)

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, id storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && id == succID {
				close(paused)
				<-resume
			}
		})

		repairDone := make(chan struct{})
		go func() {
			defer close(repairDone)
			followerEng.repairEvolveVault(ctx, "test")
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			restore()
			close(resume)
			t.Fatal("repair did not reach beforeCommit hook")
		}

		require.NoError(t, leaderEng.ClearVault(ctx, "test"))
		require.Positive(t, drainToFollower())

		close(resume)
		select {
		case <-repairDone:
		case <-time.After(5 * time.Second):
			restore()
			t.Fatal("repair did not finish after resume")
		}
		restore()

		_, err := followerStore.GetEngramUncached(ctx, ws, succID)
		require.ErrorIs(t, err, storage.ErrNotFound, "replicated vault clear must not leave resurrected successor")
		_, err = followerStore.GetEngramUncached(ctx, ws, oldULID)
		require.ErrorIs(t, err, storage.ErrNotFound, "replicated vault clear must leave predecessor absent")
		_, _, stateErr := followerStore.GetDigestState(ctx, ws, succID)
		require.ErrorIs(t, stateErr, pebble.ErrNotFound)
		assertNoOrphanKeys(t, followerDB, ws, succID)
		mark, err := followerStore.GetEvolveRepairMark(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, uint8(0), mark, "repair must not stamp 0x2B watermark onto a cleared vault")
	})

	t.Run("replicated vault delete while repair paused before commit", func(t *testing.T) {
		ctx := context.Background()
		leaderEng, followerEng, followerStore, followerDB, _, drainToFollower, ws, oldULID, succID := setupLeaderFollower(t)

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, id storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && id == succID {
				close(paused)
				<-resume
			}
		})

		repairDone := make(chan struct{})
		go func() {
			defer close(repairDone)
			followerEng.repairEvolveVault(ctx, "test")
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			restore()
			close(resume)
			t.Fatal("repair did not reach beforeCommit hook")
		}

		require.NoError(t, leaderEng.DeleteVault(ctx, "test"))
		require.Positive(t, drainToFollower())

		close(resume)
		select {
		case <-repairDone:
		case <-time.After(5 * time.Second):
			restore()
			t.Fatal("repair did not finish after resume")
		}
		restore()

		_, err := followerStore.GetEngramUncached(ctx, ws, succID)
		require.ErrorIs(t, err, storage.ErrNotFound, "replicated vault delete must not leave resurrected successor")
		_, err = followerStore.GetEngramUncached(ctx, ws, oldULID)
		require.ErrorIs(t, err, storage.ErrNotFound)
		_, _, stateErr := followerStore.GetDigestState(ctx, ws, succID)
		require.ErrorIs(t, stateErr, pebble.ErrNotFound)
		assertNoOrphanKeys(t, followerDB, ws, succID)
		require.False(t, followerStore.VaultNameExists("test"))
		mark, err := followerStore.GetEvolveRepairMark(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, uint8(0), mark, "repair must not stamp 0x2B watermark onto a deleted vault")
	})

	t.Run("follower suppresses out-of-band repair and receives leader-replicated repair and hard delete", func(t *testing.T) {
		ctx := context.Background()

		leaderDB := openMemPebble(t)
		leaderLog := replication.NewReplicationLog(leaderDB)
		leaderStore := storage.NewPebbleStore(leaderDB, storage.PebbleStoreConfig{
			CacheSize:    1000,
			RepLogAppend: replication.LocalAppendFunc(nil, leaderLog),
			RepLogCommit: replication.LocalCommitFunc(nil, leaderLog),
		})
		t.Cleanup(func() { _ = leaderStore.Close() })
		leaderFTS := fts.New(leaderDB)
		leaderDelay := time.Hour
		leaderEng := NewEngine(EngineConfig{
			Store:             leaderStore,
			FTSIndex:          leaderFTS,
			ActivationEngine:  activation.New(leaderStore, &ftsAdapter{leaderFTS}, nil, &noopEmbedder{}),
			TriggerSystem:     trigger.New(leaderStore, &ftsTrigAdapter{leaderFTS}, nil, &noopEmbedder{}),
			Embedder:          &noopEmbedder{},
			EvolveRepairDelay: &leaderDelay,
		})
		t.Cleanup(leaderEng.Stop)

		followerDB := openMemPebble(t)
		followerStore := storage.NewPebbleStore(followerDB, storage.PebbleStoreConfig{
			CacheSize: 1000,
			RepLogCommit: func(_ *pebble.Batch, _ func() error) error {
				return mbp.ErrNotLeader
			},
		})
		t.Cleanup(func() { _ = followerStore.Close() })
		followerFTS := fts.New(followerDB)
		followerDelay := time.Millisecond
		followerEng := NewEngine(EngineConfig{
			Store:             followerStore,
			FTSIndex:          followerFTS,
			ActivationEngine:  activation.New(followerStore, &ftsAdapter{followerFTS}, nil, &noopEmbedder{}),
			TriggerSystem:     trigger.New(followerStore, &ftsTrigAdapter{followerFTS}, nil, &noopEmbedder{}),
			Embedder:          &noopEmbedder{},
			EvolveRepairDelay: &followerDelay,
			ReplicaProbe:      func() bool { return true },
		})
		t.Cleanup(followerEng.Stop)

		applier := replication.NewApplier(followerDB)
		applier.SetApplyGuard(followerStore.ApplyGuard())
		applier.SetCommitHooks(
			func(repr []byte) {
				followerStore.InvalidateCommittedCaches(repr)
				followerStore.NoteCommittedRepr(repr)
			},
			func() {
				followerStore.InvalidateAllCaches()
				followerStore.ResetAllRetired()
			},
		)
		applier.SetPostCommitHook(followerStore.InvalidateCommittedCounts)

		var syncedSeq uint64
		syncLog := func() int {
			entries, err := leaderLog.ReadSince(syncedSeq, 1000)
			require.NoError(t, err)
			for _, e := range entries {
				require.NoError(t, applier.Apply(e))
				syncedSeq = e.Seq
			}
			return len(entries)
		}

		resp, err := leaderEng.Write(ctx, &mbp.WriteRequest{
			Vault:   "test",
			Concept: "leader-repair",
			Content: "Ada built Engine",
			Entities: []mbp.InlineEntity{
				{Name: "Ada", Type: "person"},
				{Name: "Engine", Type: "concept"},
			},
			EntityRelationships: []mbp.InlineEntityRelationship{
				{FromEntity: "Ada", ToEntity: "Engine", RelType: "built", Weight: 0.9},
			},
		})
		require.NoError(t, err)
		ws := leaderStore.ResolveVaultPrefix("test")
		oldULID, err := storage.ParseULID(resp.ID)
		require.NoError(t, err)
		succID := simulateStrippedEvolve(t, leaderEng, ws, oldULID, "Ada refined Engine")
		require.Positive(t, syncLog())

		for _, rawKey := range [][]byte{
			keys.EntityKey(ws, keys.EntityNameHash("Ada")),
			keys.EntityKey(ws, keys.EntityNameHash("Engine")),
		} {
			val, closer, gErr := leaderDB.Get(rawKey)
			require.NoError(t, gErr)
			cloned := bytes.Clone(val)
			require.NoError(t, closer.Close())
			require.NoError(t, followerDB.Set(rawKey, cloned, pebble.NoSync))
		}
		hashAda := keys.EntityNameHash("Ada")
		hashEng := keys.EntityNameHash("Engine")
		var coKey []byte
		if bytes.Compare(hashAda[:], hashEng[:]) <= 0 {
			coKey = keys.CoOccurrenceKey(ws, hashAda, hashEng)
		} else {
			coKey = keys.CoOccurrenceKey(ws, hashEng, hashAda)
		}
		coVal, coCloser, err := leaderDB.Get(coKey)
		require.NoError(t, err)
		coCloned := bytes.Clone(coVal)
		require.NoError(t, coCloser.Close())
		require.NoError(t, followerDB.Set(coKey, coCloned, pebble.NoSync))

		for _, node := range []struct {
			name string
			eng  *Engine
		}{
			{name: "leader", eng: leaderEng},
			{name: "follower", eng: followerEng},
		} {
			for _, entName := range []string{"Ada", "Engine"} {
				tl, tlErr := node.eng.GetEntityTimeline(ctx, "test", entName, 10)
				require.NoError(t, tlErr, "%s pre-repair timeline %s", node.name, entName)
				require.Equal(t, 1, tl.MentionCount, "%s pre-repair mention count %s", node.name, entName)
				require.Zero(t, tl.Count, "%s pre-repair live timeline count %s", node.name, entName)
			}
			require.Equal(t, 1, coOccurrenceCount(t, node.eng, ws, "Ada", "Engine"), "%s pre-repair co-occurrence", node.name)
			clusters, clErr := node.eng.GetEntityClusters(ctx, "test", 2, 10)
			require.NoError(t, clErr, "%s pre-repair clusters", node.name)
			require.Empty(t, clusters, "%s pre-repair clusters(min_count=2)", node.name)
		}

		select {
		case <-followerEng.evolveRepairDone:
		case <-time.After(5 * time.Second):
			t.Fatal("follower startup repair goroutine did not exit")
		}
		followerEng.repairEvolveVault(ctx, "test")
		require.Empty(t, engramEntities(t, followerEng, ws, succID), "follower must not perform un-replicated repair")
		mark, err := followerStore.GetEvolveRepairMark(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, uint8(0), mark, "follower must not set local 0x2B watermark")

		seqBeforeRepair := syncedSeq
		leaderEng.repairEvolveVault(ctx, "test")
		repairEntries, err := leaderLog.ReadSince(seqBeforeRepair, 1000)
		require.NoError(t, err)
		require.NotEmpty(t, repairEntries)
		require.Positive(t, syncLog())
		require.ElementsMatch(t, []string{"Ada", "Engine"}, engramEntities(t, followerEng, ws, succID))
		require.Len(t, engramRelationships(t, followerEng, ws, succID), 2)
		mark, err = followerStore.GetEvolveRepairMark(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, evolveRepairVersion, mark, "leader repair watermark must replicate to follower")

		assertBothNodesCounted := func(phase string) {
			t.Helper()
			for _, node := range []struct {
				name string
				eng  *Engine
			}{
				{name: "leader", eng: leaderEng},
				{name: "follower", eng: followerEng},
			} {
				for _, entName := range []string{"Ada", "Engine"} {
					rec, rErr := node.eng.store.GetEntityRecord(ctx, ws, entName)
					require.NoError(t, rErr, "%s %s entity record %s", phase, node.name, entName)
					require.NotNil(t, rec, "%s %s entity record %s", phase, node.name, entName)
					require.Equal(t, int32(2), rec.MentionCount, "%s %s mention count %s", phase, node.name, entName)

					tl, tlErr := node.eng.GetEntityTimeline(ctx, "test", entName, 10)
					require.NoError(t, tlErr, "%s %s timeline %s", phase, node.name, entName)
					require.Equal(t, 2, tl.MentionCount, "%s %s timeline mention count %s", phase, node.name, entName)
					require.Equal(t, 1, tl.Count, "%s %s live timeline entries %s", phase, node.name, entName)
					require.Equal(t, succID.String(), tl.Entries[0].EngramID)
				}
				require.Equal(t, 2, coOccurrenceCount(t, node.eng, ws, "Ada", "Engine"), "%s %s co-occurrence", phase, node.name)
				clusters, clErr := node.eng.GetEntityClusters(ctx, "test", 2, 10)
				require.NoError(t, clErr, "%s %s clusters", phase, node.name)
				require.Len(t, clusters, 1, "%s %s clusters(min_count=2)", phase, node.name)
				require.Equal(t, 2, clusters[0].Count, "%s %s cluster count", phase, node.name)
				require.ElementsMatch(t, []string{"Ada", "Engine"}, []string{clusters[0].EntityA, clusters[0].EntityB})
			}
		}
		assertBothNodesCounted("after leader repair")

		for _, e := range repairEntries {
			require.NoError(t, applier.Apply(e))
		}
		assertBothNodesCounted("after idempotent sequence replay")

		require.NoError(t, applier.ResetTo(seqBeforeRepair))
		for _, e := range repairEntries {
			require.NoError(t, applier.Apply(e))
		}
		assertBothNodesCounted("after re-applying repair batch reprs")

		_, err = leaderEng.Forget(ctx, &mbp.ForgetRequest{
			Vault: "test",
			ID:    succID.String(),
			Hard:  true,
		})
		require.NoError(t, err)
		require.Positive(t, syncLog())

		_, err = followerStore.GetEngramUncached(ctx, ws, succID)
		require.ErrorIs(t, err, storage.ErrNotFound)
		assertNoOrphanKeys(t, followerDB, ws, succID)
	})

	t.Run("replicated update while repair paused preserves update and carries links", func(t *testing.T) {
		ctx := context.Background()
		leaderEng, followerEng, followerStore, _, _, drainToFollower, ws, _, succID := setupLeaderFollower(t)

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, id storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && id == succID {
				close(paused)
				<-resume
			}
		})

		repairDone := make(chan struct{})
		go func() {
			defer close(repairDone)
			followerEng.repairEvolveVault(ctx, "test")
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			restore()
			close(resume)
			t.Fatal("repair did not reach beforeCommit hook")
		}

		require.NoError(t, leaderEng.store.UpdateConfidence(ctx, ws, succID, 0.42))
		require.Positive(t, drainToFollower())

		close(resume)
		select {
		case <-repairDone:
		case <-time.After(5 * time.Second):
			restore()
			t.Fatal("repair did not finish after resume")
		}
		restore()

		after, err := followerStore.GetEngramUncached(ctx, ws, succID)
		require.NoError(t, err)
		require.InDelta(t, float32(0.42), after.Confidence, 1e-6, "replicated confidence update must not be overwritten by stale staged repair bytes")
		require.ElementsMatch(t, []string{"Carl", "rosemary"}, engramEntities(t, followerEng, ws, succID))
	})

	t.Run("non-leader write gate suppresses startup repair", func(t *testing.T) {
		ctx := context.Background()
		_, followerEng, followerStore, _, _, _, ws, _, succID := setupLeaderFollower(t)
		followerEng.SetWriteGate(func() error { return &NotLeaderError{Role: "unknown"} })

		followerEng.repairEvolveVault(ctx, "test")
		require.Empty(t, engramEntities(t, followerEng, ws, succID))
		mark, err := followerStore.GetEvolveRepairMark(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, uint8(0), mark)
	})
}

func TestRead_MalformedRelationshipRowDoesNotHideSubsequentValidRows(t *testing.T) {
	db := openMemPebble(t)
	eng, _, _, cleanup := newEngineOverDB(t, db)
	defer cleanup()
	ctx := context.Background()

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "test",
		Concept: "read-tolerant-rels",
		Content: "Ada built Engine, wrote Notes, and designed Loom",
		Entities: []mbp.InlineEntity{
			{Name: "Ada", Type: "person"},
			{Name: "Engine", Type: "concept"},
			{Name: "Notes", Type: "concept"},
			{Name: "Loom", Type: "concept"},
		},
		EntityRelationships: []mbp.InlineEntityRelationship{
			{FromEntity: "Ada", ToEntity: "Engine", RelType: "built", Weight: 0.9},
			{FromEntity: "Ada", ToEntity: "Notes", RelType: "wrote", Weight: 0.8},
			{FromEntity: "Ada", ToEntity: "Loom", RelType: "designed", Weight: 0.7},
		},
	})
	require.NoError(t, err)
	ws := eng.store.ResolveVaultPrefix("test")
	id, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)

	var relKeys [][]byte
	iter, err := storage.PrefixIterator(db, keys.RelationshipEngramPrefix(ws, [16]byte(id)))
	require.NoError(t, err)
	for valid := iter.First(); valid; valid = iter.Next() {
		relKeys = append(relKeys, bytes.Clone(iter.Key()))
	}
	require.NoError(t, iter.Close())
	require.GreaterOrEqual(t, len(relKeys), 3)

	var substantiveKeys [][]byte
	var expectedValid []mbp.InlineEntityRelationship
	for _, k := range relKeys {
		val, closer, gErr := db.Get(k)
		require.NoError(t, gErr)
		raw := bytes.Clone(val)
		require.NoError(t, closer.Close())
		if !bytes.Contains(raw, []byte("co_occurs_with")) {
			substantiveKeys = append(substantiveKeys, k)
		}
	}
	require.Len(t, substantiveKeys, 3)

	require.NoError(t, db.Set(substantiveKeys[0], []byte{0xff, 0x00, 0xfe}, pebble.NoSync))
	require.NoError(t, eng.store.ScanEngramRelationships(ctx, ws, id, func(r storage.RelationshipRecord) error {
		if r.RelType != "co_occurs_with" {
			expectedValid = append(expectedValid, mbp.InlineEntityRelationship{
				FromEntity: r.FromEntity,
				ToEntity:   r.ToEntity,
				RelType:    r.RelType,
				Weight:     r.Weight,
			})
		}
		return nil
	}))
	require.Len(t, expectedValid, 2)

	corruptEntKey := keys.EntityKey(ws, keys.EntityNameHash("Ada"))
	require.NoError(t, db.Set(corruptEntKey, []byte{0xff, 0x00, 0xfe}, pebble.NoSync))

	readResp, err := eng.Read(ctx, &mbp.ReadRequest{Vault: "test", ID: resp.ID, ReadOnly: true})
	require.NoError(t, err)
	require.Equal(t, expectedValid, readResp.EntityRelationships, "malformed first relationship row must not hide the two subsequent valid rows on ordinary Read")
	require.Len(t, readResp.Entities, 4, "malformed 0x1F entity record must not hide subsequent entities on ordinary Read")

	_, err = eng.Evolve(ctx, "test", resp.ID, "read-tolerant-rels-v2", "Ada updated her designs", nil, "update")
	require.Error(t, err, "Evolve must fail strictly on malformed predecessor relationship row")

	succID := simulateStrippedEvolve(t, eng, ws, id, "stripped successor")
	_, _, err = eng.repairEvolveEntityLinksOnce(ws)
	require.Error(t, err, "repair must fail strictly on malformed predecessor relationship row")
	eng.repairEvolveVault(ctx, "test")
	mark, err := eng.legacyRepairs.GetEvolveRepairMark(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, uint8(0), mark, "strict repair failure must leave vault watermark unmarked")
	require.Empty(t, engramEntities(t, eng, ws, succID))
}

func TestRead_PropagatesEntityStorageErrorAndChecksCanceledContextOnEmptyScans(t *testing.T) {
	t.Run("entity SST read failure propagates out of Engine.Read", func(t *testing.T) {
		var failReads atomic.Bool
		var injected atomic.Int32
		fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
			if failReads.Load() && op.OpKind() == errorfs.OpKindRead && strings.HasSuffix(path, ".sst") {
				injected.Add(1)
				return errorfs.ErrInjected
			}
			return nil
		}))
		cache := pebble.NewCache(0)
		defer cache.Unref()
		db, err := pebble.Open("", &pebble.Options{
			FS:     fs,
			Cache:  cache,
			Levels: []pebble.LevelOptions{{FilterPolicy: nil}},
		})
		require.NoError(t, err)

		eng, _, _, cleanup := newEngineOverDB(t, db)
		defer cleanup()
		ctx := context.Background()

		ws := eng.store.ResolveVaultPrefix("test")
		require.NoError(t, eng.store.WriteVaultName(ws, "test"))
		require.NoError(t, eng.store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
			Name:       "Ada",
			Type:       "person",
			Confidence: 1.0,
		}, "inline"))
		require.NoError(t, db.Flush())

		id, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "memtable-linked",
			Content: "Memory linked to flushed Ada entity record",
		})
		require.NoError(t, err)
		require.NoError(t, eng.store.WriteEntityEngramLink(ctx, ws, id, "Ada"))

		warmResp, err := eng.Read(ctx, &mbp.ReadRequest{Vault: "test", ID: id.String(), ReadOnly: true})
		require.NoError(t, err)
		require.Equal(t, []mbp.InlineEntity{{Name: "Ada", Type: "person"}}, warmResp.Entities)

		failReads.Store(true)
		readResp, readErr := eng.Read(ctx, &mbp.ReadRequest{Vault: "test", ID: id.String(), ReadOnly: true})
		failReads.Store(false)

		require.Equal(t, int32(1), injected.Load(), "expected exactly one injected SST read failure during GetEntityRecord")
		require.ErrorIs(t, readErr, errorfs.ErrInjected, "Engine.Read must propagate genuine Pebble I/O error instead of name-only fallback (got resp=%+v)", readResp)
		require.Nil(t, readResp)
	})

	t.Run("corrupt 0x1F entity record still falls back to name-only entity", func(t *testing.T) {
		db := openMemPebble(t)
		eng, _, _, cleanup := newEngineOverDB(t, db)
		defer cleanup()
		ctx := context.Background()

		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:    "test",
			Concept:  "corrupt-entity",
			Content:  "Ada wrote notes",
			Entities: []mbp.InlineEntity{{Name: "Ada", Type: "person"}},
		})
		require.NoError(t, err)
		ws := eng.store.ResolveVaultPrefix("test")
		require.NoError(t, db.Set(keys.EntityKey(ws, keys.EntityNameHash("Ada")), []byte{0xff, 0x00, 0xfe}, pebble.NoSync))

		_, directErr := eng.store.GetEntityRecord(ctx, ws, "Ada")
		require.ErrorIs(t, directErr, storage.ErrCorruptEntityRecord)

		readResp, err := eng.Read(ctx, &mbp.ReadRequest{Vault: "test", ID: resp.ID, ReadOnly: true})
		require.NoError(t, err)
		require.Equal(t, []mbp.InlineEntity{{Name: "Ada", Type: ""}}, readResp.Entities)
	})

	t.Run("already-canceled Read of warm engram with zero links and relationships returns context.Canceled", func(t *testing.T) {
		db := openMemPebble(t)
		eng, _, _, cleanup := newEngineOverDB(t, db)
		defer cleanup()
		ctx := context.Background()

		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   "test",
			Concept: "empty-links-warm",
			Content: "No entities or relationships",
		})
		require.NoError(t, err)

		warmResp, err := eng.Read(ctx, &mbp.ReadRequest{Vault: "test", ID: resp.ID, ReadOnly: true})
		require.NoError(t, err)
		require.Empty(t, warmResp.Entities)
		require.Empty(t, warmResp.EntityRelationships)

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		readResp, err := eng.Read(canceledCtx, &mbp.ReadRequest{Vault: "test", ID: resp.ID, ReadOnly: true})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, readResp)
	})
}
