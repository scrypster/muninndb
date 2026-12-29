package storage

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func TestP1_1_LeaderAuthorityAndPromotionValidation(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	otherHistory := NewULIDAt(clock.NowUnixNano() + 1)
	datasetID := NewULIDAt(clock.NowUnixNano() + 2)
	ctx := context.Background()

	if _, err := Open(Options{
		Path:      "bad-zero-lease",
		FS:        vfs.NewMem(),
		Clock:     clock,
		DatasetID: datasetID,
		HistoryID: historyID,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: 0,
		},
	}); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Open with zero LeaseValidUntilNs must fail ErrNotLeader, got %v", err)
	}

	if _, err := Open(Options{
		Path:      "bad-empty-leader",
		FS:        vfs.NewMem(),
		Clock:     clock,
		DatasetID: datasetID,
		HistoryID: historyID,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Minute),
		},
	}); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Open with empty LeaderID must fail ErrNotLeader, got %v", err)
	}

	store, err := Open(Options{
		Path:             "leader-promo",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:      RoleUnknown,
			HistoryID: historyID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-1",
		Term:              7,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Minute),
	}); err != nil {
		t.Fatalf("valid promotion to term 7 failed: %v", err)
	}
	meta, err := store.ReplicationMeta()
	if err != nil || meta.Term != 7 {
		t.Fatalf("promoted term 7 must be persisted before admission, got %+v (%v)", meta, err)
	}

	if err := store.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-1",
		Term:              6,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Minute),
	}); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("stale term 6 after term 7 must fail ErrNotLeader, got %v", err)
	}

	if err := store.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-1",
		Term:              8,
		HistoryID:         otherHistory,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Minute),
	}); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("wrong history promotion must fail ErrReplicationDigest, got %v", err)
	}

	if err := store.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-1",
		Term:              8,
		HistoryID:         historyID,
		LeaseValidUntilNs: 0,
	}); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("zero lease expiry promotion must fail ErrNotLeader, got %v", err)
	}

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("promo-v", clock)
	if _, err := store.Submit(ctx, admin, pv); err != nil {
		t.Fatalf("write under active term-7 lease failed: %v", err)
	}

	clock.Advance(2 * time.Minute)
	pv2, _ := PrepareCreateVault("promo-expired", clock)
	if _, err := store.Submit(ctx, admin, pv2); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("write after finite monotonic lease expiry must fail ErrNotLeader, got %v", err)
	}

	if err := store.SetReplicationHalt(ctx, codec.ReplHalt{Reason: "diverged"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-1",
		Term:              9,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Minute),
	}); !errors.Is(err, ErrReplicationHalted) {
		t.Fatalf("halted node must not promote to leader, got %v", err)
	}
}

func TestP1_2_PeerApplyAndSnapshotFencing(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	auth := testSnapshotAuth(t)
	leader1, err := Open(Options{
		Path:             "p12-leader1",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader1.Close()

	nodeB, err := Open(Options{
		Path:             "p12-nodeB",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer nodeB.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("v1", clock)
	if _, err := leader1.Submit(ctx, admin, pv); err != nil {
		t.Fatal(err)
	}
	entry1, ok, err := leader1.ReplicationEntry(1)
	if err != nil || !ok {
		t.Fatalf("ReplicationEntry(1): (%v, %v)", ok, err)
	}
	snap1, err := leader1.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap1.Close()

	wrongPeer, _ := policy.IssuePeerGrant("rogue-peer", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if _, err := nodeB.Apply(ctx, wrongPeer, entry1); !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("wrong peer ID Apply must fail ErrInvalidPeerGrant, got %v", err)
	}
	if err := nodeB.InstallSnapshot(ctx, wrongPeer, snap1); !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("wrong peer ID InstallSnapshot must fail ErrInvalidPeerGrant, got %v", err)
	}

	var peerAlive atomic.Bool
	peerAlive.Store(false)
	revokedPeer, _ := policy.IssuePeerGrantWithAuthority("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour), func(int64) bool { return peerAlive.Load() })
	if _, err := nodeB.Apply(ctx, revokedPeer, entry1); !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("revoked peer Apply must fail, got %v", err)
	}

	if err := nodeB.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-2",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatalf("promote nodeB to term 2 leader: %v", err)
	}

	stalePeer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if _, err := nodeB.Apply(ctx, stalePeer, entry1); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("term-1 peer Apply must not mutate term-2 leader, got %v", err)
	}
	if err := nodeB.InstallSnapshot(ctx, stalePeer, snap1); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("term-1 peer InstallSnapshot must not mutate term-2 leader, got %v", err)
	}
}

func TestP1_3_AuthoredTailProtectionOnRejoin(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	leaderA, err := Open(Options{
		Path:             "p13-leaderA",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-a",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leaderA.Close()

	nodeB, err := Open(Options{
		Path:             "p13-nodeB",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-a",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer nodeB.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("tail-vault", clock)
	vc, err := leaderA.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	e1, _, _ := leaderA.ReplicationEntry(1)
	peerA1, _ := policy.IssuePeerGrant("cortex-a", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if _, err := nodeB.Apply(ctx, peerA1, e1); err != nil {
		t.Fatalf("nodeB apply seq 1: %v", err)
	}

	if err := nodeB.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-b",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     1,
		ProvenHeadDigest:  e1.EntryDigest,
	}); err != nil {
		t.Fatalf("promote nodeB to term 2: %v", err)
	}
	pAuthored, _ := PrepareRemember(RememberInput{Concept: "authored-b", Content: "local authored tail on B"}, clock)
	cAuthored, err := nodeB.Submit(ctx, full, pAuthored)
	if err != nil {
		t.Fatalf("nodeB local write seq 2: %v", err)
	}
	authoredID := cAuthored.Result.(RememberResult).ID
	origSlot2, ok, err := nodeB.ReplicationEntry(2)
	if err != nil || !ok {
		t.Fatalf("nodeB ReplicationEntry(2): (%v, %v)", ok, err)
	}

	if err := leaderA.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-a",
		Term:              3,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     1,
		ProvenHeadDigest:  e1.EntryDigest,
	}); err != nil {
		t.Fatalf("promote leaderA to term 3: %v", err)
	}
	pDivergent, _ := PrepareRemember(RememberInput{Concept: "divergent-a", Content: "conflicting entry from A"}, clock)
	if _, err := leaderA.Submit(ctx, full, pDivergent); err != nil {
		t.Fatalf("leaderA divergent write seq 2: %v", err)
	}
	divSlot2, _, _ := leaderA.ReplicationEntry(2)

	if err := nodeB.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "cortex-a",
		Term:              3,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatalf("demote nodeB to term 3 follower: %v", err)
	}

	peerA3, _ := policy.IssuePeerGrant("cortex-a", 3, historyID, clock.MonotonicNano()+int64(time.Hour))
	if _, err := nodeB.Apply(ctx, peerA3, divSlot2); !errors.Is(err, ErrReplicationHalted) {
		t.Fatalf("conflicting seq 2 against authored tail must halt with ErrReplicationHalted, got %v", err)
	}

	afterSlot2, ok, err := nodeB.ReplicationEntry(2)
	if err != nil || !ok || afterSlot2.EntryDigest != origSlot2.EntryDigest {
		t.Fatalf("authored slot 2 was overwritten! got %x want %x", afterSlot2.EntryDigest, origSlot2.EntryDigest)
	}
	vB, err := nodeB.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := vB.Memories().GetHeader(authoredID); err != nil || !found {
		vB.Close()
		t.Fatalf("authored memory missing after rejected conflict: found=%v err=%v", found, err)
	}
	vB.Close()

	if halted, err := dbHasReplicationHalt(nodeB.db); err != nil || !halted {
		t.Fatalf("repl_halt must be durably persisted on conflict, halted=%v err=%v", halted, err)
	}

	nodeC, err := Open(Options{
		Path:             "p13-nodeC",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-a",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer nodeC.Close()
	if _, err := nodeC.Apply(ctx, peerA1, e1); err != nil {
		t.Fatal(err)
	}
	if err := nodeC.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-c",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     1,
		ProvenHeadDigest:  e1.EntryDigest,
	}); err != nil {
		t.Fatal(err)
	}
	pAuthC, _ := PrepareRemember(RememberInput{Concept: "authored-c", Content: "local tail on C"}, clock)
	if _, err := nodeC.Submit(ctx, full, pAuthC); err != nil {
		t.Fatal(err)
	}
	if err := nodeC.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "cortex-a",
		Term:              3,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	pDiv3, _ := PrepareRemember(RememberInput{Concept: "divergent-a-3", Content: "entry 3 chained to divergent 2"}, clock)
	if _, err := leaderA.Submit(ctx, full, pDiv3); err != nil {
		t.Fatal(err)
	}
	divSlot3, _, _ := leaderA.ReplicationEntry(3)
	if _, err := nodeC.Apply(ctx, peerA3, divSlot3); !errors.Is(err, ErrReplicationHalted) {
		t.Fatalf("divergent seq 3 with PrevDigest != HeadDigest must halt with ErrReplicationHalted, got %v", err)
	}
	if halted, err := dbHasReplicationHalt(nodeC.db); err != nil || !halted {
		t.Fatalf("repl_halt must be durably persisted on divergent seq HeadSeq+1, halted=%v err=%v", halted, err)
	}
}

func TestP1_5_ReplicaRangeAndEnvelopeValidation(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	follower, err := Open(Options{
		Path:             "p15-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	localHealthKey := prefix.ProviderHealthKey([32]byte{0xAA})
	if err := follower.db.Set(localHealthKey, codec.EncodeMarker(), nil); err != nil {
		t.Fatal(err)
	}

	peer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))

	badRangeEntry := codec.ReplicationEntry{
		Seq:         1,
		Term:        1,
		HistoryID:   historyID,
		TimestampNs: clock.NowUnixNano(),
		Ops: []codec.ReplicationOp{{
			Kind:   codec.ReplOpDeleteRange,
			Key:    []byte{prefix.DatasetGlobal},
			EndKey: []byte{prefix.VaultAuthoritative},
		}},
	}
	badRangeEntry.EntryDigest = badRangeEntry.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, badRangeEntry); !errors.Is(err, prefix.ErrInvalidTopLevel) {
		t.Fatalf("DeleteRange [0x48, 0x50) must be rejected, got %v", err)
	}
	if _, closer, err := follower.db.Get(localHealthKey); err != nil {
		t.Fatalf("local 0x4A key was wiped by rejected DeleteRange: %v", err)
	} else {
		_ = closer.Close()
	}

	scope := prefix.Scope{DatasetID: datasetID, VaultID: [16]byte{1}, IncarnationID: [16]byte{2}}
	badSubKey := prefix.HeaderV2Key(scope, [16]byte{3})
	badSubKey[49] = 0xFE
	badSubEntry := codec.ReplicationEntry{
		Seq:         1,
		Term:        1,
		HistoryID:   historyID,
		TimestampNs: clock.NowUnixNano(),
		Ops: []codec.ReplicationOp{{
			Kind:  codec.ReplOpSet,
			Key:   badSubKey,
			Value: codec.EncodeMarker(),
		}},
	}
	badSubEntry.EntryDigest = badSubEntry.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, badSubEntry); !errors.Is(err, prefix.ErrInvalidKey) {
		t.Fatalf("unregistered sub-kind ReplOpSet must fail ErrInvalidKey, got %v", err)
	}

	validKey := prefix.HeaderV2Key(scope, [16]byte{3})
	rawValEntry := codec.ReplicationEntry{
		Seq:         1,
		Term:        1,
		HistoryID:   historyID,
		TimestampNs: clock.NowUnixNano(),
		Ops: []codec.ReplicationOp{{
			Kind:  codec.ReplOpSet,
			Key:   validKey,
			Value: []byte("not-an-m2-envelope"),
		}},
	}
	rawValEntry.EntryDigest = rawValEntry.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, rawValEntry); !errors.Is(err, codec.ErrBadMagic) {
		t.Fatalf("non-M2 ReplOpSet must fail ErrBadMagic, got %v", err)
	}

	auth := testSnapshotAuth(t)
	proof1 := []codec.ReplicationChainProof{{Seq: 1, Term: 1, HistoryID: historyID, EntryDigest: [32]byte{1}}}
	badEntries := []KV{{Key: validKey, Value: []byte("not-an-m2-envelope")}}
	badManifest, err := buildTestSnapshotManifest(datasetID, historyID, 1, "cortex-1", ReplicationPosition{Seq: 1, Digest: [32]byte{1}}, proof1, badEntries, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageSnapshot(ctx, badManifest, NewSliceSnapshotIterator(badEntries), NewSliceProofIterator(proof1), auth, vfs.NewMem(), "bad-m2"); !errors.Is(err, codec.ErrBadMagic) {
		t.Fatalf("non-M2 snapshot row must fail ErrBadMagic during staging, got %v", err)
	}

	markerAtHeaderEntry := codec.ReplicationEntry{
		Seq:         1,
		Term:        1,
		HistoryID:   historyID,
		TimestampNs: clock.NowUnixNano(),
		Ops: []codec.ReplicationOp{{
			Kind:  codec.ReplOpSet,
			Key:   validKey,
			Value: codec.EncodeMarker(),
		}},
	}
	markerAtHeaderEntry.EntryDigest = markerAtHeaderEntry.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, markerAtHeaderEntry); !errors.Is(err, codec.ErrPrefixKindMismatch) {
		t.Fatalf("P1-5: marker envelope at HeaderV2 key in Apply must fail ErrPrefixKindMismatch, got %v", err)
	}

	markerSnapEntries := []KV{{Key: validKey, Value: codec.EncodeMarker()}}
	markerSnapManifest, err := buildTestSnapshotManifest(datasetID, historyID, 1, "cortex-1", ReplicationPosition{Seq: 1, Digest: [32]byte{1}}, proof1, markerSnapEntries, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageSnapshot(ctx, markerSnapManifest, NewSliceSnapshotIterator(markerSnapEntries), NewSliceProofIterator(proof1), auth, vfs.NewMem(), "bad-kind"); !errors.Is(err, codec.ErrPrefixKindMismatch) {
		t.Fatalf("P1-5: marker envelope at HeaderV2 key in StageSnapshot must fail ErrPrefixKindMismatch, got %v", err)
	}
}

func TestP1_6_FenceCheckOnHaltAndInitialRootWrite(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC).UnixNano())
	ctx := context.Background()

	var failWALSync atomic.Bool
	var walSyncFaulted atomic.Bool
	openFaultFS := &walSyncFaultFS{FS: vfs.NewMem(), failWALSync: &failWALSync, faulted: &walSyncFaulted}
	failWALSync.Store(true)
	stOpen, openErr := Open(Options{Path: "early-fault", FS: openFaultFS, Clock: clock, GroupCommitDelay: -1})
	if stOpen != nil {
		_ = stOpen.Close()
		t.Fatalf("Open must fail when initial NodeRoot WAL sync faults")
	}
	if !walSyncFaulted.Load() {
		t.Fatalf("P3-1: fault must fire specifically on the initial NodeRoot WAL sync after Pebble opens")
	}
	if !errors.Is(openErr, ErrStoreFenced) {
		t.Fatalf("P3-1: initial NodeRoot WAL sync fault must return ErrStoreFenced, got %v", openErr)
	}

	var failHalt atomic.Bool
	haltFaultFS := &failWriteFS{FS: vfs.NewMem(), fail: &failHalt}
	st, err := Open(Options{Path: "halt-fault", FS: haltFaultFS, Clock: clock, GroupCommitDelay: -1})
	if err != nil {
		t.Fatalf("Open healthy store: %v", err)
	}
	defer func() { _ = st.Close() }()

	failHalt.Store(true)
	if err := st.SetReplicationHalt(ctx, codec.ReplHalt{Reason: "must-report-fault"}); !errors.Is(err, ErrStoreFenced) {
		t.Fatalf("SetReplicationHalt under WAL fault must return ErrStoreFenced, got %v", err)
	}
	if !st.Fenced() {
		t.Fatalf("store must be fenced after failed halt write")
	}
}

type walSyncFaultFS struct {
	vfs.FS
	failWALSync *atomic.Bool
	faulted     *atomic.Bool
}

func (f *walSyncFaultFS) Create(name string) (vfs.File, error) {
	file, err := f.FS.Create(name)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(name, ".log") {
		return &walSyncFaultFile{File: file, fail: f.failWALSync, faulted: f.faulted}, nil
	}
	return file, nil
}

func (f *walSyncFaultFS) ReuseForWrite(oldname, newname string) (vfs.File, error) {
	file, err := f.FS.ReuseForWrite(oldname, newname)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(newname, ".log") {
		return &walSyncFaultFile{File: file, fail: f.failWALSync, faulted: f.faulted}, nil
	}
	return file, nil
}

type walSyncFaultFile struct {
	vfs.File
	fail       *atomic.Bool
	faulted    *atomic.Bool
	wroteBytes atomic.Int64
}

func (f *walSyncFaultFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	if n > 0 {
		f.wroteBytes.Add(int64(n))
	}
	return n, err
}

func (f *walSyncFaultFile) Sync() error {
	if f.fail.Load() && f.wroteBytes.Load() > 0 {
		f.faulted.Store(true)
		return errors.New("injected wal sync fault")
	}
	return f.File.Sync()
}

func (f *walSyncFaultFile) SyncData() error {
	if f.fail.Load() && f.wroteBytes.Load() > 0 {
		f.faulted.Store(true)
		return errors.New("injected wal syncdata fault")
	}
	return f.File.SyncData()
}

func (f *walSyncFaultFile) SyncTo(length int64) (bool, error) {
	if f.fail.Load() && f.wroteBytes.Load() > 0 {
		f.faulted.Store(true)
		return false, errors.New("injected wal syncto fault")
	}
	return f.File.SyncTo(length)
}

func TestP1_7_StoreCloseWithPinnedViewsAcrossGenerations(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	p1, _ := PrepareRemember(RememberInput{Concept: "gen1", Content: "first generation"}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, p1); err != nil {
		t.Fatal(err)
	}
	v1, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}

	p2, _ := PrepareRemember(RememberInput{Concept: "gen2", Content: "second generation"}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, p2); err != nil {
		t.Fatal(err)
	}
	v2, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}

	if err := env.store.Close(); err != nil {
		t.Fatalf("Store.Close with pinned views: %v", err)
	}

	st1, err := v1.Stats()
	if err != nil || st1.Total != 1 {
		t.Fatalf("v1.Stats after Store.Close: (%+v, %v), want Total=1", st1, err)
	}
	if exported, err := v1.ExportAuthoritative(ctx); err != nil || len(exported) == 0 {
		t.Fatalf("v1.ExportAuthoritative after Store.Close: len=%d err=%v", len(exported), err)
	}

	if err := v1.Close(); err != nil {
		t.Fatalf("v1.Close: %v", err)
	}

	st2, err := v2.Stats()
	if err != nil || st2.Total != 2 {
		t.Fatalf("v2.Stats after v1 closed: (%+v, %v), want Total=2", st2, err)
	}
	if err := v2.Close(); err != nil {
		t.Fatalf("v2.Close (last pinned root triggers db.Close): %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := env.store.WaitDBClosed(waitCtx); err != nil {
		t.Fatalf("db.Close failed after last pinned view released: %v", err)
	}
}

func TestP1_7_ConcurrentCloseAndPinnedReadersUnderRace(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	p1, _ := PrepareRemember(RememberInput{Concept: "conc", Content: "payload"}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, p1); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	startCh := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			for j := 0; j < 10; j++ {
				v, err := env.store.Pin(ctx, env.read)
				if errors.Is(err, ErrStoreClosed) {
					return
				}
				if err != nil {
					t.Errorf("unexpected Pin error: %v", err)
					return
				}
				if _, err := v.Stats(); err != nil {
					t.Errorf("Stats on pinned view failed: %v", err)
				}
				_ = v.Close()
			}
		}()
	}
	close(startCh)
	_ = env.store.Close()
	wg.Wait()

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := env.store.WaitDBClosed(waitCtx); err != nil {
		t.Fatalf("WaitDBClosed: %v", err)
	}
}

func TestP1_8_HardDeleteFenceAndExistingHeaderFreshness(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	pA, _ := PrepareRemember(RememberInput{Concept: "a", Content: "body-a"}, env.clock)
	cA, err := env.store.Submit(ctx, env.full, pA)
	if err != nil {
		t.Fatal(err)
	}
	idA := cA.Result.(RememberResult).ID

	pB, _ := PrepareRemember(RememberInput{Concept: "b", Content: "secret-deleted-body"}, env.clock)
	cB, err := env.store.Submit(ctx, env.full, pB)
	if err != nil {
		t.Fatal(err)
	}
	idB := cB.Result.(RememberResult).ID

	vWarm, _ := env.store.Pin(ctx, env.full)
	if b, ok, err := vWarm.Memories().GetBody(idB); err != nil || !ok || b != "secret-deleted-body" {
		t.Fatalf("warm body cache failed: (%q, %v, %v)", b, ok, err)
	}
	vWarm.Close()

	pEvOverwrite, _ := PrepareEvolve(EvolveInput{
		TargetID:    idA,
		SuccessorID: idB,
		NewConcept:  "overwrite-b",
		NewContent:  "must not overwrite existing standalone B",
	}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pEvOverwrite); !errors.Is(err, ErrConflict) {
		t.Fatalf("Evolve with existing standalone B as SuccessorID must fail ErrConflict, got %v", err)
	}

	pConsOverwrite, _ := PrepareConsolidate(ConsolidateInput{
		SourceIDs: [][16]byte{idA},
		MergedID:  idB,
		Concept:   "overwrite-b",
		Content:   "must not overwrite existing B",
	}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pConsOverwrite); !errors.Is(err, ErrConflict) {
		t.Fatalf("Consolidate with existing B as MergedID must fail ErrConflict, got %v", err)
	}

	vCheck, _ := env.store.Pin(ctx, env.read)
	st, _ := vCheck.Stats()
	vCheck.Close()
	if st.Total != 2 {
		t.Fatalf("Total must remain 2 after rejected overwrites, got %d", st.Total)
	}

	pHD, _ := PrepareHardDelete(idB)
	if _, err := env.store.Submit(ctx, env.full, pHD); err != nil {
		t.Fatal(err)
	}

	pRecreate, _ := PrepareRemember(RememberInput{ID: idB, Concept: "b-new", Content: "recreated-body"}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pRecreate); !errors.Is(err, ErrConflict) {
		t.Fatalf("Remember recreating hard-deleted ID must fail ErrConflict, got %v", err)
	}
	pEvDeleted, _ := PrepareEvolve(EvolveInput{TargetID: idA, SuccessorID: idB, NewConcept: "b2", NewContent: "b2"}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pEvDeleted); !errors.Is(err, ErrConflict) {
		t.Fatalf("Evolve reusing hard-deleted ID must fail ErrConflict, got %v", err)
	}
	pConsDeleted, _ := PrepareConsolidate(ConsolidateInput{SourceIDs: [][16]byte{idA}, MergedID: idB, Concept: "b3", Content: "b3"}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pConsDeleted); !errors.Is(err, ErrConflict) {
		t.Fatalf("Consolidate reusing hard-deleted ID must fail ErrConflict, got %v", err)
	}
}

func TestP1_9_AppendGrantCannotStampVerifiedTrust(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	appendGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "append-only",
		Mode:        policy.ModeAppend,
		DatasetID:   env.store.DatasetID(),
		VaultID:     env.vaultID,
		Incarnation: env.incID,
		OpClass:     policy.OpAppend,
	})
	if err != nil {
		t.Fatal(err)
	}

	pVerified, _ := PrepareRemember(RememberInput{
		Concept: "claim",
		Content: "attempting verified trust from append mode",
		Trust:   codec.TrustVerified,
	}, env.clock)
	if _, err := env.store.Submit(ctx, appendGrant, pVerified); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("SEC-14: ModeAppend must not stamp TrustVerified, got %v", err)
	}

	pInferred, _ := PrepareRemember(RememberInput{
		Concept: "claim",
		Content: "ordinary append memory",
		Trust:   codec.TrustInferred,
	}, env.clock)
	if _, err := env.store.Submit(ctx, appendGrant, pInferred); err != nil {
		t.Fatalf("ModeAppend with TrustInferred must succeed: %v", err)
	}
}

func TestP1_10_12_P2_11_ResolveForkAuthorityConsentProvenanceAndEdges(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	makeFork := func(label string) ([16]byte, [16]byte, [16]byte, [16]byte, [16]byte) {
		pA, _ := PrepareRemember(RememberInput{Concept: label + "-a", Content: "root"}, env.clock)
		pB, _ := PrepareRemember(RememberInput{Concept: label + "-b", Content: "branch b"}, env.clock)
		pC, _ := PrepareRemember(RememberInput{Concept: label + "-c", Content: "branch c"}, env.clock)
		pX, _ := PrepareRemember(RememberInput{Concept: label + "-x", Content: "unrelated memory"}, env.clock)
		cA, _ := env.store.Submit(ctx, env.full, pA)
		cB, _ := env.store.Submit(ctx, env.full, pB)
		cC, _ := env.store.Submit(ctx, env.full, pC)
		cX, _ := env.store.Submit(ctx, env.full, pX)
		idA := cA.Result.(RememberResult).ID
		idB := cB.Result.(RememberResult).ID
		idC := cC.Result.(RememberResult).ID
		idX := cX.Result.(RememberResult).ID

		lid := NewULIDAt(env.clock.NowUnixNano())
		env.clock.Advance(time.Millisecond)
		seed, err := PrepareSeedLegacyConflict(
			lid,
			codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, ForkPointID: idA, BranchIDs: [][16]byte{idB, idC}},
			[]codec.SupersedeDecl{
				{PredID: idA, SuccID: idB, Kind: codec.SupersedeKindEvolve},
				{PredID: idA, SuccID: idC, Kind: codec.SupersedeKindEvolve},
			},
			[][16]byte{idA, idB, idC},
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.Submit(ctx, env.admin, seed); err != nil {
			t.Fatal(err)
		}
		return lid, idA, idB, idC, idX
	}

	writeGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "ingest-only",
		Mode:        policy.ModeWrite,
		DatasetID:   env.store.DatasetID(),
		VaultID:     env.vaultID,
		Incarnation: env.incID,
		OpClass:     policy.OpMutate,
	})
	if err != nil {
		t.Fatal(err)
	}

	lid1, idA1, idB1, idC1, idX1 := makeFork("retire")
	pWriteRetire, _ := PrepareResolveFork(lineage.ResolveForkRequest{
		LineageID:       lid1,
		ExpectedRev:     1,
		Action:          lineage.ResolveForkRetireOther,
		KeepBranchID:    idB1,
		RetireBranchIDs: [][16]byte{idC1},
	}, env.clock)
	if _, err := env.store.Submit(ctx, writeGrant, pWriteRetire); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("P1-12: ModeWrite must be rejected for ResolveFork retire_other, got %v", err)
	}

	pBadExtra, _ := PrepareResolveFork(lineage.ResolveForkRequest{
		LineageID:       lid1,
		ExpectedRev:     1,
		Action:          lineage.ResolveForkRetireOther,
		KeepBranchID:    idB1,
		RetireBranchIDs: [][16]byte{idC1, idX1},
	}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pBadExtra); !errors.Is(err, lineage.ErrInvalidRequest) {
		t.Fatalf("P1-10: extra unrelated ID in RetireBranchIDs must fail ErrInvalidRequest, got %v", err)
	}
	vCheckX, _ := env.store.Pin(ctx, env.read)
	hX, _, _ := vCheckX.Memories().GetHeader(idX1)
	vCheckX.Close()
	if hX.State != codec.StateActive {
		t.Fatalf("unrelated X was mutated by rejected ResolveFork: state=%d", hX.State)
	}

	if _, err := env.store.Submit(ctx, env.full, pWriteRetire); err != nil {
		t.Fatalf("ModeFull ResolveFork retire_other failed: %v", err)
	}
	v1, _ := env.store.Pin(ctx, env.read)
	if _, exists, _ := v1.Relations().GetEdge(idC1, codec.RelSupersedes, idA1); exists {
		v1.Close()
		t.Fatalf("P2-11: retire_other left active RelSupersedes edge C -> A")
	}
	if fwdC, _ := v1.Relations().GetForward(idC1, 10); len(fwdC) != 0 {
		v1.Close()
		t.Fatalf("P2-11: retire_other left forward sorted edge on C: %+v", fwdC)
	}
	provC1, err := v1.Memories().ListProvenance(idC1)
	if err != nil || len(provC1) == 0 || provC1[0].Event != "fork_decl_withdrawn" || provC1[0].Detail != "retire_other" {
		v1.Close()
		t.Fatalf("P2-11: expected withdrawal provenance on C, got %+v (%v)", provC1, err)
	}
	v1.Close()

	lid2, idA2, _, idC2, _ := makeFork("unlink")
	pUnlink, _ := PrepareResolveFork(lineage.ResolveForkRequest{
		LineageID:     lid2,
		ExpectedRev:   1,
		Action:        lineage.ResolveForkUnlink,
		WithdrawDecls: []lineage.DeclKey{{PredID: idA2, SuccID: idC2}},
	}, env.clock)
	if _, err := env.store.Submit(ctx, writeGrant, pUnlink); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("P1-12: ModeWrite must be rejected for ResolveFork unlink, got %v", err)
	}
	if _, err := env.store.Submit(ctx, env.full, pUnlink); err != nil {
		t.Fatalf("ModeFull ResolveFork unlink failed: %v", err)
	}
	v2, _ := env.store.Pin(ctx, env.read)
	defer v2.Close()
	if _, exists, _ := v2.Relations().GetEdge(idC2, codec.RelSupersedes, idA2); exists {
		t.Fatalf("P2-11: unlink left active RelSupersedes edge C -> A")
	}
	if fwdC2, _ := v2.Relations().GetForward(idC2, 10); len(fwdC2) != 0 {
		t.Fatalf("P2-11: unlink left forward sorted edge on C: %+v", fwdC2)
	}
	if revA2, _ := v2.Relations().GetReverse(idA2, 10); len(revA2) != 1 {
		t.Fatalf("P2-11: unlink should leave only B -> A reverse edge on A, got %+v", revA2)
	}
	provA2, err := v2.Memories().ListProvenance(idA2)
	if err != nil || len(provA2) == 0 || provA2[0].Event != "fork_decl_withdrawn" || provA2[0].Detail != "unlink" {
		t.Fatalf("P2-11: expected withdrawal provenance on A after unlink, got %+v (%v)", provA2, err)
	}
}

func TestP2_1_IncarnationBindingAcrossClearVault(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	fixedID := NewULIDAt(env.clock.NowUnixNano())
	p1, _ := PrepareRemember(RememberInput{ID: fixedID, Concept: "p1-rec", Content: "incarnation 1"}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, p1); err != nil {
		t.Fatal(err)
	}
	p1Grant := env.full
	pMaint, _ := PrepareUpdateTags(fixedID, []string{"from:p1-stale"})
	pMaint.prio = PriorityMaintenance

	clrCmt, err := env.store.Submit(ctx, env.admin, PrepareClearVault(env.clock))
	if err != nil {
		t.Fatal(err)
	}
	env.rebindIncarnation(t, clrCmt.Result.(ClearVaultResult).NewIncarnationID)

	p2, _ := PrepareRemember(RememberInput{ID: fixedID, Concept: "p2-rec", Content: "incarnation 2", Tags: []string{"clean:p2"}}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, p2); err != nil {
		t.Fatal(err)
	}

	if _, err := env.store.Submit(ctx, p1Grant, pMaint); !errors.Is(err, ErrIncarnationMismatch) {
		t.Fatalf("P2-1: P1 maintenance write must fail ErrIncarnationMismatch after ClearVault, got %v", err)
	}

	v, _ := env.store.Pin(ctx, env.read)
	defer v.Close()
	h, _, _ := v.Memories().GetHeader(fixedID)
	if len(h.Tags) != 1 || h.Tags[0] != "clean:p2" {
		t.Fatalf("P2 record tags altered by P1 grant: %+v", h.Tags)
	}
}

func TestP2_2_IdempotentDuplicateReplicaEntryACK(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	leader, err := Open(Options{
		Path:             "p22-leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()

	follower, err := Open(Options{
		Path:             "p22-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("dup-ack", clock)
	if _, err := leader.Submit(ctx, admin, pv); err != nil {
		t.Fatal(err)
	}
	e1, _, _ := leader.ReplicationEntry(1)
	peer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))

	pos1, err := follower.Apply(ctx, peer, e1)
	if err != nil || pos1.Seq != 1 || pos1.Digest != e1.EntryDigest {
		t.Fatalf("first Apply(1): (%+v, %v)", pos1, err)
	}
	posDup, err := follower.Apply(ctx, peer, e1)
	if err != nil || posDup != pos1 {
		t.Fatalf("P2-2: identical duplicate Apply(1) must return idempotent ACK, got (%+v, %v)", posDup, err)
	}

	tampered := e1
	tampered.TimestampNs++
	tampered.EntryDigest = tampered.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, tampered); !errors.Is(err, ErrReplicationHalted) {
		t.Fatalf("P2-2: conflicting duplicate at seq 1 must halt with ErrReplicationHalted, got %v", err)
	}
}

func TestP2_3_StrictAdmissionByteBoundsAllQueues(t *testing.T) {
	q := newAdmissionQueue(Options{
		QueueMaxEnvelopes:     1024,
		QueueMaxBytes:         DefaultQueueMaxBytes,
		MaxSingleCommandBytes: DefaultMaxSingleCommandBytes,
		GroupCommitDelay:      -1,
		GroupCommitMaxReqs:    1,
	})
	defer q.Close()

	const fifteenMiB = 15 * 1024 * 1024
	for i := 0; i < 4; i++ {
		if err := q.Enqueue(&writeEnvelope{kind: envReplicaApply, bytes: fifteenMiB, done: make(chan envelopeResult, 1)}); err != nil {
			t.Fatalf("enqueue replica %d: %v", i, err)
		}
	}
	if err := q.Enqueue(&writeEnvelope{kind: envReplicaApply, bytes: fifteenMiB, done: make(chan envelopeResult, 1)}); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("P2-3: 5th 15 MiB replica apply must hit 64 MiB ErrOverloaded, got %v", err)
	}

	bigKP := strings.Repeat("x", 17*1024*1024)
	prepBig, err := PrepareRemember(RememberInput{
		Concept:   "c",
		Content:   "short",
		KeyPoints: []string{bigKP},
	}, policy.NewManualClock(100))
	if err != nil {
		t.Fatal(err)
	}
	if prepBig.estimatedBytes() <= DefaultMaxSingleCommandBytes {
		t.Fatalf("17 MiB KeyPoint estimatedBytes=%d must exceed 16 MiB", prepBig.estimatedBytes())
	}

	env := newTestEnv(t)
	if _, err := env.store.Submit(context.Background(), env.full, prepBig); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("P2-3: 17 MiB KeyPoint Remember must fail ErrTooLarge, got %v", err)
	}

	auth := testSnapshotAuth(t)
	bigProof := []codec.ReplicationChainProof{{Seq: 1, Term: 1, HistoryID: env.store.HistoryID(), EntryDigest: [32]byte{1}}}
	oversizedRow := []KV{{Key: prefix.BodyV2Key(prefix.Scope{DatasetID: env.store.DatasetID(), VaultID: env.vaultID, IncarnationID: env.incID}, [16]byte{1}), Value: make([]byte, 17*1024*1024)}}
	bigManifest, err := buildTestSnapshotManifest(env.store.DatasetID(), env.store.HistoryID(), 1, "cortex-1", ReplicationPosition{Seq: 1, Digest: [32]byte{1}}, bigProof, oversizedRow, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageSnapshot(context.Background(), bigManifest, NewSliceSnapshotIterator(oversizedRow), NewSliceProofIterator(bigProof), auth, vfs.NewMem(), "big-row"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("P2-3: 17 MiB single snapshot row must fail ErrTooLarge during staging, got %v", err)
	}
}

func TestP2_4_TargetedDeleteAndIncrementalReplicaPublish(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	leader, err := Open(Options{
		Path:             "p24-leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()

	follower, err := Open(Options{
		Path:             "p24-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("inc-repl", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	vAdmin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpAdmin})

	sp1 := (codec.SpaceSpec{Provider: "p", Model: "m1", Dim: 2}).SpaceID()
	sp2 := (codec.SpaceSpec{Provider: "p", Model: "m2", Dim: 3}).SpaceID()

	pA, _ := PrepareRemember(RememberInput{Concept: "a", Content: "body a", SpaceID: sp1, Embedding: []float32{1, 0}}, clock)
	cA, _ := leader.Submit(ctx, full, pA)
	idA := cA.Result.(RememberResult).ID
	pA2, _ := PreparePutVector(idA, sp2, codec.Vector{InputRev: 1, Origin: codec.VectorOriginCaller, Dim: 3, Codec: codec.VectorCodecRawFloat32, Float32: []float32{1, 0, 0}}, PriorityInteractive)
	if _, err := leader.Submit(ctx, full, pA2); err != nil {
		t.Fatal(err)
	}

	pB, _ := PrepareRemember(RememberInput{Concept: "b", Content: "body b", SpaceID: sp1, Embedding: []float32{0, 1}}, clock)
	cB, _ := leader.Submit(ctx, full, pB)
	idB := cB.Result.(RememberResult).ID

	pSoftB, _ := PrepareSoftDelete(idB, nil)
	if _, err := leader.Submit(ctx, full, pSoftB); err != nil {
		t.Fatal(err)
	}
	pHardA, _ := PrepareHardDelete(idA)
	if _, err := leader.Submit(ctx, full, pHardA); err != nil {
		t.Fatal(err)
	}

	peer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	meta, _ := leader.ReplicationMeta()
	for seq := uint64(1); seq <= meta.HeadSeq; seq++ {
		e, ok, err := leader.ReplicationEntry(seq)
		if err != nil || !ok {
			t.Fatalf("leader entry %d: (%v, %v)", seq, ok, err)
		}
		if _, err := follower.Apply(ctx, peer, e); err != nil {
			t.Fatalf("follower apply %d: %v", seq, err)
		}
	}

	vidF, incF, foundF := follower.LookupVault("inc-repl")
	if !foundF || vidF != vcRes.VaultID || incF != vcRes.IncarnationID {
		t.Fatalf("incremental vault registration failed on follower: (%x, %x, %v)", vidF, incF, foundF)
	}
	fv, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := fv.Vectors().GetVector(sp1, idA); ok {
		fv.Close()
		t.Fatalf("hard-deleted A vector still present in sp1")
	}
	if _, ok, _ := fv.Vectors().GetVector(sp2, idA); ok {
		fv.Close()
		t.Fatalf("hard-deleted A vector still present in sp2")
	}
	if _, ok, _ := fv.Vectors().GetVector(sp1, idB); !ok {
		fv.Close()
		t.Fatalf("unrelated B vector missing in sp1")
	}
	if retB, err := fv.Memories().IsRetired(idB); err != nil || !retB {
		fv.Close()
		t.Fatalf("incremental retired bitmap page missing B: (%v, %v)", retB, err)
	}
	fv.Close()

	clrCmt, err := leader.Submit(ctx, vAdmin, PrepareClearVault(clock))
	if err != nil {
		t.Fatal(err)
	}
	newInc := clrCmt.Result.(ClearVaultResult).NewIncarnationID
	meta2, _ := leader.ReplicationMeta()
	eClear, _, _ := leader.ReplicationEntry(meta2.HeadSeq)
	if _, err := follower.Apply(ctx, peer, eClear); err != nil {
		t.Fatalf("follower apply ClearVault: %v", err)
	}
	_, incAfterClear, foundAfter := follower.LookupVault("inc-repl")
	if !foundAfter || incAfterClear != newInc {
		t.Fatalf("incremental ClearVault update failed on follower: got %x want %x", incAfterClear, newInc)
	}
}

func TestP2_5_StampOnlyInvalidationCOG19(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	t100 := env.clock.NowUnixNano()
	t200 := t100 + int64(100*time.Second)

	p, _ := PrepareRemember(RememberInput{Concept: "temporal", Content: "unique_quartz_fact"}, env.clock)
	c, err := env.store.Submit(ctx, env.full, p)
	if err != nil {
		t.Fatal(err)
	}
	id := c.Result.(RememberResult).ID

	pInv, _ := PrepareSoftDelete(id, &t200)
	if _, err := env.store.Submit(ctx, env.full, pInv); err != nil {
		t.Fatal(err)
	}

	v, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	hdr, found, err := v.Memories().GetHeader(id)
	if err != nil || !found {
		v.Close()
		t.Fatalf("GetHeader: (%v, %v)", found, err)
	}
	if hdr.State != codec.StateActive {
		v.Close()
		t.Fatalf("COG-19: stamp-only NotTrueSince must keep StateActive, got %d", hdr.State)
	}
	if !hdr.HasValidUntil() || hdr.ValidUntilNs != t200 {
		v.Close()
		t.Fatalf("ValidUntil mismatch: has=%v val=%d want %d", hdr.HasValidUntil(), hdr.ValidUntilNs, t200)
	}
	if ret, _ := v.Memories().IsRetired(id); ret {
		v.Close()
		t.Fatalf("COG-19: stamp-only invalidation must NOT set retired bit")
	}
	if st, _ := v.Stats(); st.Retired != 0 {
		v.Close()
		t.Fatalf("COG-19: stamp-only invalidation must NOT increment Retired count, got %d", st.Retired)
	}
	liveHits, _, err := v.Keywords().SearchLive("unique_quartz_fact", 5, 5)
	if err != nil || len(liveHits) != 1 || liveHits[0].ID != id {
		v.Close()
		t.Fatalf("COG-19: future-cutoff record must remain in live FTS search at t=100, got %+v (%v)", liveHits, err)
	}
	gateAt150 := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: t100 + int64(50*time.Second)}, nil)
	if !gateAt150.Admits(hdr) {
		v.Close()
		t.Fatalf("VisibilityGate must admit record before cutoff")
	}
	gateAt200 := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: t200}, nil)
	if gateAt200.Admits(hdr) {
		v.Close()
		t.Fatalf("VisibilityGate must exclude record at/after cutoff")
	}
	v.Close()

	pRest, _ := PrepareRestore(id)
	if _, err := env.store.Submit(ctx, env.full, pRest); err != nil {
		t.Fatalf("Restore clearing ValidUntil stamp failed: %v", err)
	}
	v2, _ := env.store.Pin(ctx, env.read)
	defer v2.Close()
	hdr2, _, _ := v2.Memories().GetHeader(id)
	if hdr2.HasValidUntil() {
		t.Fatalf("Restore must clear ValidUntil stamp")
	}
}

func TestP2_6_ContentAndUpsertConsistency(t *testing.T) {
	clock := policy.NewManualClock(1000)
	if _, err := PrepareRemember(RememberInput{
		UpsertKey:      "k1",
		DedupByContent: true,
		Concept:        "c",
		Content:        "x",
	}, clock); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("P2-6: combining UpsertKey and DedupByContent must fail ErrInvalidRequest, got %v", err)
	}
}

func TestP2_7_EnrichmentWorkerGenClaimTermFencing(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	store, err := Open(Options{
		Path:             "p27-leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-1",
			Term:              2,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("enrich", clock)
	vc, _ := store.Submit(ctx, admin, pv)
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	pMem, _ := PrepareRemember(RememberInput{Concept: "fact", Content: "body"}, clock)
	cMem, _ := store.Submit(ctx, full, pMem)
	id := cMem.Result.(RememberResult).ID
	rev1 := uint64(1)

	claim1, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            1,
		ExpectedInputRev: &rev1,
		ClaimToken:       "claim-gen1",
		ProviderGen:      1,
		ExpectedTerm:     2,
	})
	if _, err := store.Submit(ctx, full, claim1); err != nil {
		t.Fatalf("claim gen 1: %v", err)
	}

	claim2, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            1,
		ExpectedInputRev: &rev1,
		ClaimToken:       "claim-gen2",
		ProviderGen:      2,
		ExpectedTerm:     2,
	})
	if _, err := store.Submit(ctx, full, claim2); err != nil {
		t.Fatalf("claim gen 2: %v", err)
	}

	sum2 := "gen-2-summary"
	pApply2, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            1,
		IsWorker:         true,
		ClaimToken:       "claim-gen2",
		ExpectedTerm:     2,
		ExpectedInputRev: &rev1,
		ProviderGen:      2,
		Summary:          &sum2,
	})
	if _, err := store.Submit(ctx, full, pApply2); err != nil {
		t.Fatalf("worker gen 2 apply: %v", err)
	}

	sum1 := "stale-gen-1-summary"
	pApplyStaleGen, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            1,
		IsWorker:         true,
		ClaimToken:       "claim-gen1",
		ExpectedTerm:     2,
		ExpectedInputRev: &rev1,
		ProviderGen:      1,
		Summary:          &sum1,
	})
	if _, err := store.Submit(ctx, full, pApplyStaleGen); !errors.Is(err, ErrConflict) {
		t.Fatalf("P2-7: delayed gen-1 worker commit must fail ErrConflict, got %v", err)
	}

	pApplyNoRev, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:           id,
		Stage:        1,
		IsWorker:     true,
		ClaimToken:   "claim-gen2",
		ExpectedTerm: 2,
		ProviderGen:  2,
		Summary:      &sum1,
	})
	if _, err := store.Submit(ctx, full, pApplyNoRev); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("P2-7: worker commit without ExpectedInputRev must fail ErrInvalidRequest, got %v", err)
	}

	pApplyWrongTerm, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            1,
		IsWorker:         true,
		ClaimToken:       "claim-gen2",
		ExpectedTerm:     1,
		ExpectedInputRev: &rev1,
		ProviderGen:      2,
		Summary:          &sum1,
	})
	if _, err := store.Submit(ctx, full, pApplyWrongTerm); !errors.Is(err, ErrConflict) {
		t.Fatalf("P2-7: worker commit with stale leader term must fail ErrConflict, got %v", err)
	}

	v, _ := store.Pin(ctx, full)
	defer v.Close()
	hdr, _, _ := v.Memories().GetHeader(id)
	if hdr.Summary != "gen-2-summary" {
		t.Fatalf("summary corrupted by stale worker: %q", hdr.Summary)
	}
	ds, ok, _ := v.Memories().GetDigestState(id, 1, [32]byte{})
	if !ok || ds.ProviderGen != 2 || ds.ClaimToken != "claim-gen2" || ds.LeaderTerm != 2 {
		t.Fatalf("unexpected DigestState: %+v (%v)", ds, ok)
	}
}

func TestP2_8_VectorFreshnessVsInputRev(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	space := (codec.SpaceSpec{Provider: "p", Model: "m", Dim: 2}).SpaceID()

	p1, _ := PrepareRemember(RememberInput{
		UpsertKey: "vec-k",
		Concept:   "c1",
		Content:   "first text",
		SpaceID:   space,
		Embedding: []float32{1, 0},
	}, env.clock)
	c1, err := env.store.Submit(ctx, env.full, p1)
	if err != nil {
		t.Fatal(err)
	}
	id1 := c1.Result.(RememberResult).ID

	env.clock.Advance(time.Second)
	p2, _ := PrepareRemember(RememberInput{
		UpsertKey: "vec-k",
		Concept:   "c2",
		Content:   "second text",
		SpaceID:   space,
		Embedding: []float32{0, 1},
	}, env.clock)
	c2, err := env.store.Submit(ctx, env.full, p2)
	if err != nil {
		t.Fatal(err)
	}
	id2 := c2.Result.(RememberResult).ID

	v, _ := env.store.Pin(ctx, env.read)
	live, shadows, err := v.Vectors().ExactSearch(space, []float32{1, 0}, 5, 5, true)
	v.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].ID != id2 || live[0].Score > 0.01 {
		t.Fatalf("P2-8: obsolete vector scored live for [1,0]: live=%+v", live)
	}
	if len(shadows) != 1 || shadows[0].ID != id1 {
		t.Fatalf("expected superseded id1 in shadows, got %+v", shadows)
	}

	pStaleGen, _ := PreparePutVector(id2, space, codec.Vector{
		InputRev: 99,
		Origin:   codec.VectorOriginGenerated,
		Dim:      2,
		Codec:    codec.VectorCodecRawFloat32,
		Float32:  []float32{1, 0},
	}, PriorityMaintenance)
	if _, err := env.store.Submit(ctx, env.full, pStaleGen); !errors.Is(err, ErrConflict) {
		t.Fatalf("P2-8: mismatched InputRev generated vector must fail ErrConflict, got %v", err)
	}

	pZeroRevGen, _ := PreparePutVector(id2, space, codec.Vector{
		InputRev: 0,
		Origin:   codec.VectorOriginGenerated,
		Dim:      2,
		Codec:    codec.VectorCodecRawFloat32,
		Float32:  []float32{1, 0},
	}, PriorityMaintenance)
	if _, err := env.store.Submit(ctx, env.full, pZeroRevGen); !errors.Is(err, ErrConflict) {
		t.Fatalf("P2-8: zero InputRev generated vector must fail ErrConflict, got %v", err)
	}

	scope := prefix.Scope{DatasetID: env.store.DatasetID(), VaultID: env.vaultID, IncarnationID: env.incID}
	staleVecEnc, err := codec.EncodeVector(codec.Vector{
		InputRev:  0,
		VectorSeq: 999,
		Origin:    codec.VectorOriginGenerated,
		Dim:       2,
		Codec:     codec.VectorCodecRawFloat32,
		Float32:   []float32{1, 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.db.Set(prefix.VectorKey(scope, space, id2), staleVecEnc, nil); err != nil {
		t.Fatal(err)
	}
	pTouch, _ := PrepareUpdateTags(id2, []string{"refresh:snap"})
	if _, err := env.store.Submit(ctx, env.full, pTouch); err != nil {
		t.Fatal(err)
	}
	vFresh, _ := env.store.Pin(ctx, env.read)
	defer vFresh.Close()
	liveAfter, _, err := vFresh.Vectors().ExactSearch(space, []float32{1, 0}, 5, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(liveAfter) != 0 {
		t.Fatalf("P2-8: ExactSearch must skip vector with stale InputRev != header.InputRev, got %+v", liveAfter)
	}
}

func TestP2_9_VecSeqCounterAdvancesOnReplicaAndSnapshot(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()
	space := (codec.SpaceSpec{Provider: "p", Model: "m", Dim: 2}).SpaceID()

	auth := testSnapshotAuth(t)
	leader, err := Open(Options{
		Path:             "p29-leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()

	followerApply, err := Open(Options{
		Path:             "p29-f-apply",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer followerApply.Close()

	followerSnap, err := Open(Options{
		Path:             "p29-f-snap",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer followerSnap.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("vecseq", clock)
	vc, _ := leader.Submit(ctx, admin, pv)
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	for i := 0; i < 5; i++ {
		p, _ := PrepareRemember(RememberInput{Concept: "v", Content: "c", SpaceID: space, Embedding: []float32{1, float32(i)}}, clock)
		if _, err := leader.Submit(ctx, full, p); err != nil {
			t.Fatal(err)
		}
	}

	peer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	meta, _ := leader.ReplicationMeta()
	for seq := uint64(1); seq <= meta.HeadSeq; seq++ {
		e, _, _ := leader.ReplicationEntry(seq)
		if _, err := followerApply.Apply(ctx, peer, e); err != nil {
			t.Fatalf("followerApply seq %d: %v", seq, err)
		}
	}

	snap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if err := followerSnap.InstallSnapshot(ctx, peer, snap); err != nil {
		t.Fatalf("followerSnap InstallSnapshot: %v", err)
	}

	for name, st := range map[string]*Store{"apply": followerApply, "snap": followerSnap} {
		if err := st.UpdateRole(ctx, RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-new-" + name,
			Term:              2,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
			ProvenHeadSeq:     meta.HeadSeq,
			ProvenHeadDigest:  meta.HeadDigest,
		}); err != nil {
			t.Fatalf("promote %s: %v", name, err)
		}
		pNext, _ := PrepareRemember(RememberInput{Concept: "post-promo", Content: "new", SpaceID: space, Embedding: []float32{0, 1}}, clock)
		if _, err := st.Submit(ctx, full, pNext); err != nil {
			t.Fatalf("post-promo write on %s: %v", name, err)
		}
		v, _ := st.Pin(ctx, full)
		deltas, err := v.Vectors().ScanOrderedDeltas(space, 5)
		v.Close()
		if err != nil || len(deltas) != 1 || deltas[0].VectorSeq != 6 {
			t.Fatalf("P2-9 (%s): expected next VectorSeq=6 after seq 5, got %+v (%v)", name, deltas, err)
		}
	}
}

func TestP2_10_PerSpaceVectorDimensionEnforcementSTO9(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	spec := codec.SpaceSpec{Provider: "local", Model: "embed", Dim: 2}
	space := spec.SpaceID()

	pReg, err := PrepareRegisterSpace(spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.full, pReg); err != nil {
		t.Fatalf("RegisterSpace: %v", err)
	}

	p2D, _ := PrepareRemember(RememberInput{Concept: "v2d", Content: "2d", SpaceID: space, Embedding: []float32{1, 0}}, env.clock)
	c2D, err := env.store.Submit(ctx, env.full, p2D)
	if err != nil {
		t.Fatal(err)
	}
	id2D := c2D.Result.(RememberResult).ID

	p3D, _ := PrepareRemember(RememberInput{Concept: "v3d", Content: "3d", SpaceID: space, Embedding: []float32{1, 0, 0}}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, p3D); !errors.Is(err, ErrDimensionMismatch) {
		t.Fatalf("STO-9: 3D write into 2D space must fail ErrDimensionMismatch, got %v", err)
	}

	pPut3D, _ := PreparePutVector(id2D, space, codec.Vector{
		InputRev: 1,
		Origin:   codec.VectorOriginCaller,
		Dim:      3,
		Codec:    codec.VectorCodecRawFloat32,
		Float32:  []float32{1, 0, 0},
	}, PriorityInteractive)
	if _, err := env.store.Submit(ctx, env.full, pPut3D); !errors.Is(err, ErrDimensionMismatch) {
		t.Fatalf("STO-9: PutVector 3D into 2D space must fail ErrDimensionMismatch, got %v", err)
	}

	v, _ := env.store.Pin(ctx, env.read)
	defer v.Close()
	if gotSpec, ok, err := v.Vectors().GetSpaceSpec(space); err != nil || !ok || gotSpec.Dim != 2 {
		t.Fatalf("GetSpaceSpec: (%+v, %v, %v)", gotSpec, ok, err)
	}
	if _, _, err := v.Vectors().ExactSearch(space, []float32{1, 0, 0}, 5, 5, true); !errors.Is(err, ErrDimensionMismatch) {
		t.Fatalf("STO-9: ExactSearch 3D query against 2D space must fail ErrDimensionMismatch, got %v", err)
	}
}

func TestP2_12_HardDeleteRemovesDigestState(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	p1, _ := PrepareRemember(RememberInput{Concept: "enriched", Content: "body"}, env.clock)
	c1, err := env.store.Submit(ctx, env.full, p1)
	if err != nil {
		t.Fatal(err)
	}
	id := c1.Result.(RememberResult).ID

	summary := "stage-1 summary"
	pEnrich, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:      id,
		Stage:   1,
		Summary: &summary,
	})
	if _, err := env.store.Submit(ctx, env.full, pEnrich); err != nil {
		t.Fatal(err)
	}

	vBefore, _ := env.store.Pin(ctx, env.read)
	if _, ok, err := vBefore.Memories().GetDigestState(id, 1, [32]byte{}); err != nil || !ok {
		vBefore.Close()
		t.Fatalf("expected DigestState present before hard delete: (%v, %v)", ok, err)
	}
	vBefore.Close()

	pHD, _ := PrepareHardDelete(id)
	if _, err := env.store.Submit(ctx, env.full, pHD); err != nil {
		t.Fatal(err)
	}

	vAfter, _ := env.store.Pin(ctx, env.read)
	defer vAfter.Close()
	if _, ok, err := vAfter.Memories().GetDigestState(id, 1, [32]byte{}); err != nil || ok {
		t.Fatalf("P2-12: DigestState leaked after hard delete: (%v, %v)", ok, err)
	}
	exported, err := vAfter.ExportAuthoritative(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range exported {
		if kv.Key[0] == prefix.VaultAuthoritative && kv.Key[49] == prefix.KindAuthDigestState {
			t.Fatalf("P2-12: ExportAuthoritative leaked DigestState after hard delete")
		}
	}
}

func TestP2_13_MaxInt64LeaseHidesHeadThroughStorage(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	p0, _ := PrepareRemember(RememberInput{Concept: "v0", Content: "initial"}, env.clock)
	c0, _ := env.store.Submit(ctx, env.full, p0)
	v0 := c0.Result.(RememberResult).ID
	env.clock.Advance(time.Millisecond)
	pEv, _ := PrepareEvolve(EvolveInput{TargetID: v0, NewConcept: "v1", NewContent: "updated"}, env.clock)
	c1, _ := env.store.Submit(ctx, env.full, pEv)
	v1 := c1.Result.(EvolveResult).SuccessorID

	pLease, _ := PrepareSetLease(v1, codec.AdvisoryLease{
		Owner:       "other-agent",
		HeartbeatNs: 100,
		TTLNs:       math.MaxInt64,
	})
	if _, err := env.store.Submit(ctx, env.full, pLease); err != nil {
		t.Fatal(err)
	}

	pStale, _ := PrepareEvolve(EvolveInput{
		TargetID:   v0,
		NewConcept: "v2",
		NewContent: "stale",
		ViewPolicy: &lineage.ViewPolicy{NowNs: env.clock.NowUnixNano(), CallerOwner: "me"},
	}, env.clock)
	_, err := env.store.Submit(ctx, env.full, pStale)
	var supErr *lineage.SupersededError
	if !errors.As(err, &supErr) || supErr.HeadNamed {
		t.Fatalf("P2-13/#548: MaxInt64 TTL lease must hide head in stale error, got %+v (%v)", supErr, err)
	}

	v, _ := env.store.Pin(ctx, env.read)
	defer v.Close()
	gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: env.clock.NowUnixNano(), CallerOwner: "me"}, nil)
	res, err := v.Lineage().Resolve(gate, v0)
	if err != nil || res.Status != lineage.ResolveAbstained {
		t.Fatalf("P2-13/#548: MaxInt64 TTL lease must cause Resolve abstention, got %+v (%v)", res, err)
	}
}

func TestP2_14_LengthDelimitedContentHash(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	p1, err := PrepareRemember(RememberInput{
		DedupByContent: true,
		Concept:        "a",
		Content:        "b\x00c",
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := env.store.Submit(ctx, env.full, p1)
	if err != nil {
		t.Fatal(err)
	}
	r1 := c1.Result.(RememberResult)

	p2, err := PrepareRemember(RememberInput{
		DedupByContent: true,
		Concept:        "a\x00b",
		Content:        "c",
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := env.store.Submit(ctx, env.full, p2)
	if err != nil {
		t.Fatal(err)
	}
	r2 := c2.Result.(RememberResult)

	if r2.DuplicateContent || r2.ID == r1.ID {
		t.Fatalf("P2-14: distinct tuples (a, b\\0c) and (a\\0b, c) must not deduplicate together: r1=%+v r2=%+v", r1, r2)
	}
}

func TestNit_GroupCommitTimerOutsideQueueLock(t *testing.T) {
	env := newTestEnv(t, func(o *Options) {
		o.GroupCommitDelay = 2 * time.Millisecond
		o.GroupCommitMaxReqs = 16
	})
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p, err := PrepareRemember(RememberInput{
				Concept: "group-batch",
				Content: strings.Repeat("a", idx+1),
			}, env.clock)
			if err != nil {
				t.Errorf("PrepareRemember %d: %v", idx, err)
				return
			}
			if _, err := env.store.Submit(ctx, env.full, p); err != nil {
				t.Errorf("Submit %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	v, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	st, err := v.Stats()
	if err != nil || st.Total != 12 {
		t.Fatalf("expected Total=12 after group-commit batching, got %+v (%v)", st, err)
	}
}
