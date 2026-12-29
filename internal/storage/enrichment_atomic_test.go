package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/stretchr/testify/require"
)

func TestApplyEnrichmentAtomic_FollowerRejectedAndLeaderAppendFailureFailsCommit(t *testing.T) {
	ctx := context.Background()

	t.Run("follower role rejected before Pebble commit", func(t *testing.T) {
		db, err := pebble.Open("follower-enrich", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}

		errNotLeader := errors.New("not leader")
		ps := NewPebbleStore(db, PebbleStoreConfig{
			CacheSize: 100,
			RepLogCommit: func(_ *pebble.Batch, _ func() error) error {
				return errNotLeader
			},
		})
		defer ps.Close()

		ws := ps.VaultPrefix("cluster-vault")
		id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "c", Content: "body"})
		if err != nil {
			t.Fatal(err)
		}

		err = ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
			ApplyDigest:   true,
			Summary:       "follower summary",
			ApplyEntities: true,
			Entities:      []EntityRecord{{Name: "FollowerOnlyEntity", Type: "service", Confidence: 0.9}},
			Source:        "plugin:enrich",
			RequireLive:   true,
		})
		if !errors.Is(err, errNotLeader) {
			t.Fatalf("follower ApplyEnrichmentAtomic err = %v, want %v", err, errNotLeader)
		}

		eng, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if eng.Summary != "" {
			t.Fatalf("follower wrote summary despite rejection: %q", eng.Summary)
		}
		rec, err := ps.GetEntityRecord(ctx, ws, "FollowerOnlyEntity")
		if err != nil {
			t.Fatal(err)
		}
		if rec != nil {
			t.Fatalf("follower wrote orphan entity despite rejection: %+v", rec)
		}
		flags, err := ps.GetDigestFlags(ctx, ws, id)
		if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			t.Fatal(err)
		}
		if flags != 0 {
			t.Fatalf("follower wrote digest flags 0x%x despite rejection", flags)
		}
	})

	t.Run("leader replication append failure fails commit atomically", func(t *testing.T) {
		db, err := pebble.Open("leader-append-fail", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}

		errAppend := errors.New("replog append failed")
		var commitCalls int
		ps := NewPebbleStore(db, PebbleStoreConfig{
			CacheSize: 100,
			RepLogCommit: func(_ *pebble.Batch, _ func() error) error {
				commitCalls++
				return errAppend
			},
		})
		defer ps.Close()

		ws := ps.VaultPrefix("cluster-vault")
		id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "c", Content: "body"})
		if err != nil {
			t.Fatal(err)
		}

		err = ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
			ApplyDigest: true,
			Summary:     "should not land",
			Source:      "plugin:enrich",
			RequireLive: true,
		})
		if !errors.Is(err, errAppend) || commitCalls != 1 {
			t.Fatalf("leader append failure = (%v, calls=%d), want (%v, 1)", err, commitCalls, errAppend)
		}
		eng, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if eng.Summary != "" {
			t.Fatalf("summary landed despite replication commit failure: %q", eng.Summary)
		}
	})
}

func TestApplyEnrichmentAtomic_LockedUpdatedAtAndLivenessAndEmptyFlags(t *testing.T) {
	ps := memStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("atomic-cas-vault")

	id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "note", Content: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := ps.GetEngramUncached(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}

	err = ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
		ExpectedUpdatedAt: eng.UpdatedAt.Add(-time.Second),
		RequireLive:       true,
		ApplyDigest:       true,
		Summary:           "stale write",
		ExtraDigestFlags:  DigestEntitiesFlag,
		Explicit:          true,
		Source:            "manual",
	})
	if !errors.Is(err, ErrEnrichmentConflict) {
		t.Fatalf("stale ExpectedUpdatedAt err = %v, want ErrEnrichmentConflict", err)
	}
	flags, _ := ps.GetDigestFlags(ctx, ws, id)
	if flags != 0 {
		t.Fatalf("stale conflict leaked ExtraDigestFlags: 0x%x", flags)
	}

	if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
		ExpectedUpdatedAt: eng.UpdatedAt,
		RequireLive:       true,
		ExtraDigestFlags:  DigestEntitiesFlag | digestSummarizedFlag,
		Explicit:          true,
		Source:            "manual",
	}); err != nil {
		t.Fatalf("atomic empty-stage apply: %v", err)
	}
	flags, err = ps.GetDigestFlags(ctx, ws, id)
	if err != nil || flags != DigestEntitiesFlag|digestSummarizedFlag {
		t.Fatalf("flags after atomic empty-stage apply = 0x%x (err=%v)", flags, err)
	}
}

func TestApplyEnrichmentAtomic_RelationshipValidationAndStageOwnership(t *testing.T) {
	ps := memStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("rel-validate-vault")

	id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "arch", Content: "A connects to B"})
	if err != nil {
		t.Fatal(err)
	}

	if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
		ApplyEntities: true,
		Entities: []EntityRecord{
			{Name: "Alpha", Type: "service", Confidence: 0.9},
			{Name: "Beta", Type: "database", Confidence: 0.9},
		},
		Source:      "plugin:enrich",
		RequireLive: true,
	}); err != nil {
		t.Fatalf("commit entities A/B: %v", err)
	}

	if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
		ApplyEntities: true,
		Entities: []EntityRecord{
			{Name: "Gamma", Type: "service", Confidence: 0.9},
			{Name: "Delta", Type: "database", Confidence: 0.9},
		},
		ApplyRelations: true,
		Relationships: []RelationshipRecord{
			{FromEntity: "Gamma", ToEntity: "Delta", RelType: "uses", Weight: 0.9},
			{FromEntity: "alpha", ToEntity: "BETA", RelType: "connects_to", Weight: 0.8},
		},
		Source:      "plugin:enrich",
		RequireLive: true,
	}); err != nil {
		t.Fatalf("commit relationships retry: %v", err)
	}

	var rels []RelationshipRecord
	if err := ps.ScanEngramRelationships(ctx, ws, id, func(r RelationshipRecord) error {
		rels = append(rels, r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(rels) != 1 || rels[0].FromEntity != "Alpha" || rels[0].ToEntity != "Beta" {
		t.Fatalf("relationships = %+v, want only canonical committed Alpha->Beta", rels)
	}

	if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
		ApplyRelations: true,
		Relationships: []RelationshipRecord{
			{FromEntity: "Alpha", ToEntity: "Beta", RelType: "duplicate_after_complete", Weight: 0.5},
		},
		Source:      "plugin:enrich",
		RequireLive: true,
	}); err != nil {
		t.Fatalf("second non-explicit relationship apply: %v", err)
	}
	rels = nil
	_ = ps.ScanEngramRelationships(ctx, ws, id, func(r RelationshipRecord) error {
		rels = append(rels, r)
		return nil
	})
	if len(rels) != 1 {
		t.Fatalf("completed relationship stage overwritten by non-explicit caller: %+v", rels)
	}
}

func TestMarkDigestStageFailed_StageAndRevisionScopedAndRejectsDeleted(t *testing.T) {
	ps := memStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("stage-fail-vault")

	id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "doc", Content: "rev1 content"})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := ps.GetEngramUncached(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}

	if err := ps.MarkDigestStageFailed(ctx, ws, id, DigestEntitiesFlag, EnrichmentInputHash(eng), eng.UpdatedAt); err != nil {
		t.Fatalf("MarkDigestStageFailed(entities): %v", err)
	}

	failed, err := ps.FailedStagesForEngram(ctx, ws, eng)
	if err != nil || failed != DigestEntitiesFlag {
		t.Fatalf("FailedStagesForEngram = (0x%x, %v), want 0x%x", failed, err, DigestEntitiesFlag)
	}

	work, err := ps.PendingEngrams(ctx, DigestEnrichFlag|legacyDigestEnrichFailed, 10)
	if err != nil || work.Total != 1 {
		t.Fatalf("engram with only entities failed must stay pending for classification/summary: total=%d err=%v", work.Total, err)
	}

	if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
		ApplyDigest: true,
		Summary:     "sum",
		MemoryType:  "decision",
		Source:      "plugin:enrich",
		RequireLive: true,
	}); err != nil {
		t.Fatalf("apply classification+summary: %v", err)
	}

	work, err = ps.PendingEngrams(ctx, DigestEnrichFlag|legacyDigestEnrichFailed, 10)
	if err != nil || work.Total != 0 {
		t.Fatalf("engram with all remaining stages failed on current revision should not be rescanned: total=%d err=%v", work.Total, err)
	}

	engAfterDigest, err := ps.GetEngramUncached(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}
	engAfterDigest.Content = "rev2 edited content"
	engAfterDigest.UpdatedAt = engAfterDigest.UpdatedAt.Add(time.Second)
	if _, err := ps.WriteEngram(ctx, ws, engAfterDigest); err != nil {
		t.Fatalf("WriteEngram rev2: %v", err)
	}
	work, err = ps.PendingEngrams(ctx, DigestEnrichFlag|legacyDigestEnrichFailed, 10)
	if err != nil || work.Total != 1 {
		t.Fatalf("edited engram rev2 must become pending again: total=%d err=%v", work.Total, err)
	}

	if _, err := ps.DeleteEngram(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	if err := ps.MarkDigestStageFailed(ctx, ws, id, DigestEmbedFlag, [32]byte{}, time.Time{}); !errors.Is(err, ErrSupersededDeleted) {
		t.Fatalf("MarkDigestStageFailed on deleted engram = %v, want ErrSupersededDeleted", err)
	}
	if err := ps.SetDigestFlagIfLive(ctx, ws, id, DigestEmbedFlag, [32]byte{}); !errors.Is(err, ErrSupersededDeleted) {
		t.Fatalf("SetDigestFlagIfLive on deleted engram = %v, want ErrSupersededDeleted", err)
	}
}

func TestPendingEngrams_ExcludesExpiredBeforeEnrichment(t *testing.T) {
	ps := memStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("expired-scan-vault")

	expiredID, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "old", Content: "expired fact"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.StampValidUntil(ctx, ws, expiredID, time.Now().Add(-time.Minute), false); err != nil {
		t.Fatal(err)
	}
	liveID, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "current", Content: "live fact"})
	if err != nil {
		t.Fatal(err)
	}

	for pass := 0; pass < 3; pass++ {
		work, err := ps.PendingEngrams(ctx, DigestEnrichFlag|legacyDigestEnrichFailed, 10)
		if err != nil {
			t.Fatalf("pass %d PendingEngrams: %v", pass, err)
		}
		if work.Total != 1 {
			t.Fatalf("pass %d PendingEngrams total = %d, want 1 (expired excluded)", pass, work.Total)
		}
		it := ps.ScanPending(ctx, work.Ranges[0])
		var got []ULID
		for it.Next() {
			got = append(got, it.Engram().ID)
		}
		if err := it.Close(); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0] != liveID {
			t.Fatalf("pass %d scanned IDs = %v, want [%v]", pass, got, liveID)
		}
	}
}

func TestApplyEnrichmentAtomic_PerStageFlagGatingAndConceptInputHash(t *testing.T) {
	ps := memStore(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("stage-gating-vault")

	t.Run("late worker classification cannot overwrite caller fact+label", func(t *testing.T) {
		id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "c", Content: "body"})
		if err != nil {
			t.Fatal(err)
		}
		eng, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}

		if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
			ApplyDigest:       true,
			MemoryType:        "fact",
			TypeLabel:         "caller_fact_label",
			Explicit:          true,
			RequireLive:       true,
			ExpectedUpdatedAt: eng.UpdatedAt,
			Source:            "manual",
		}); err != nil {
			t.Fatalf("manual classify: %v", err)
		}

		if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
			ApplyDigest: true,
			MemoryType:  "decision",
			TypeLabel:   "worker_decision",
			Summary:     "worker summary",
			RequireLive: true,
			Source:      "plugin:enrich",
		}); err != nil {
			t.Fatalf("late worker apply: %v", err)
		}

		got, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.MemoryType != TypeFact || got.TypeLabel != "caller_fact_label" {
			t.Fatalf("late worker overwrote caller classification: type=%v label=%q", got.MemoryType, got.TypeLabel)
		}
		if got.Summary != "worker summary" {
			t.Fatalf("uncompleted summary stage should still land, got %q", got.Summary)
		}
	})

	t.Run("late worker summary cannot fill explicitly completed empty summary", func(t *testing.T) {
		id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "c2", Content: "body2"})
		if err != nil {
			t.Fatal(err)
		}
		eng, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}

		if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
			Explicit:          true,
			RequireLive:       true,
			ExpectedUpdatedAt: eng.UpdatedAt,
			ExtraDigestFlags:  digestSummarizedFlag,
			Source:            "manual",
		}); err != nil {
			t.Fatalf("manual empty summary complete: %v", err)
		}

		if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
			ApplyDigest: true,
			Summary:     "late worker summary",
			KeyPoints:   []string{"k1"},
			RequireLive: true,
			Source:      "plugin:enrich",
		}); err != nil {
			t.Fatalf("late worker apply: %v", err)
		}

		got, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Summary != "" || len(got.KeyPoints) != 0 {
			t.Fatalf("late worker overwrote explicitly completed empty summary: summary=%q kp=%v", got.Summary, got.KeyPoints)
		}
	})

	t.Run("concept-only edit invalidates expected input hash", func(t *testing.T) {
		id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "old concept", Content: "same content"})
		if err != nil {
			t.Fatal(err)
		}
		before, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		beforeHash := EnrichmentInputHash(before)

		if err := ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
			ApplyEntities:     true,
			Entities:          []EntityRecord{{Name: "Go", Type: "language", Confidence: 0.9}},
			RequireLive:       true,
			ExpectedInputHash: beforeHash,
			Source:            "plugin:enrich",
		}); err != nil {
			t.Fatalf("matching ExpectedInputHash must succeed, got %v", err)
		}

		updated, err := ps.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		updated.Concept = "new concept"
		updated.UpdatedAt = updated.UpdatedAt.Add(time.Second)
		if _, err := ps.WriteEngram(ctx, ws, updated); err != nil {
			t.Fatal(err)
		}

		err = ps.ApplyEnrichmentAtomic(ctx, ws, id, EnrichmentBundle{
			ApplyDigest:       true,
			Summary:           "stale concept summary",
			RequireLive:       true,
			ExpectedInputHash: beforeHash,
			Source:            "plugin:enrich",
		})
		if !errors.Is(err, ErrSupersededDeleted) {
			t.Fatalf("concept edit expected ErrSupersededDeleted, got %v", err)
		}
	})
}

func TestAtomicEnrichmentScopedStateLifecycle(t *testing.T) {
	for _, action := range []string{"delete engram", "clear vault", "delete vault"} {
		t.Run(action, func(t *testing.T) {
			ps := memStore(t)
			ctx := t.Context()
			ws := ps.VaultPrefix("source")
			clone := ps.VaultPrefix("clone")
			require.NoError(t, ps.WriteVaultName(ws, "source"))
			id, err := ps.WriteEngram(ctx, ws, &Engram{State: StateActive, Concept: "shared", Content: "same input"})
			require.NoError(t, err)
			_, err = ps.CloneVaultData(ctx, ws, clone, nil)
			require.NoError(t, err)
			for _, vault := range [][8]byte{ws, clone} {
				err = ps.ApplyEnrichmentAtomic(ctx, vault, id, EnrichmentBundle{
					ApplySummary: true, Summary: "done", RequireLive: true,
					FailedStageFlags: DigestEntitiesFlag | digestClassifiedFlag,
				})
				require.NoError(t, err)
			}
			check := func(vault [8]byte, present bool) {
				t.Helper()
				for _, key := range [][]byte{
					keys.EnrichmentStageRevKey(vault, id),
					keys.DigestFailureKey(vault, id, DigestEntitiesFlag),
					keys.DigestFailureKey(vault, id, digestClassifiedFlag),
				} {
					value, err := Get(ps.db, key)
					require.NoError(t, err)
					require.Equal(t, present, value != nil, "key %x", key)
				}
			}
			check(ws, true)
			switch action {
			case "delete engram":
				_, err = ps.DeleteEngram(ctx, ws, id)
			case "clear vault":
				_, err = ps.ClearVault(ctx, ws)
			case "delete vault":
				_, err = ps.DeleteVault(ctx, ws, "source", nil)
			}
			require.NoError(t, err)
			check(ws, false)
			check(clone, true)
		})
	}
}
