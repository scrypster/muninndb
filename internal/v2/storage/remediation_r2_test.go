package storage

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func TestR2_P1_1_ProvenPromotionAndDurableSameTermLeaderIdentity(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	sharedFS := vfs.NewMem()
	ctx := context.Background()

	st, err := Open(Options{
		Path:             "p11-store",
		FS:               sharedFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "leader-a",
			Term:              7,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("v1", clock)
	vc, err := st.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	for i := 0; i < 2; i++ {
		p, _ := PrepareRemember(RememberInput{Concept: fmt.Sprintf("c-%d", i), Content: fmt.Sprintf("b-%d", i)}, clock)
		if _, err := st.Submit(ctx, full, p); err != nil {
			t.Fatal(err)
		}
	}

	meta, err := st.ReplicationMeta()
	if err != nil || meta.HeadSeq != 3 || meta.Term != 7 || meta.LeaderID != "leader-a" {
		t.Fatalf("unexpected durable ReplicationMeta: %+v (%v)", meta, err)
	}

	if err := st.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "leader-a",
		Term:              8,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); !errors.Is(err, ErrReplicationSequence) {
		t.Fatalf("P1-1: unproven promotion with zero ProvenHeadSeq at head 3 must fail ErrReplicationSequence, got %v", err)
	}

	badDigest := meta.HeadDigest
	badDigest[0] ^= 0xFF
	if err := st.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "leader-a",
		Term:              8,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     meta.HeadSeq,
		ProvenHeadDigest:  badDigest,
	}); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("P1-1: promotion with wrong ProvenHeadDigest must fail ErrReplicationDigest, got %v", err)
	}

	if err := st.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "leader-b",
		Term:              7,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     meta.HeadSeq,
		ProvenHeadDigest:  meta.HeadDigest,
	}); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("P1-1: conflicting leader-b in term 7 must fail ErrNotLeader, got %v", err)
	}

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if badOpen, err := Open(Options{
		Path:             "p11-store",
		FS:               sharedFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "leader-b",
			Term:              7,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
			ProvenHeadSeq:     meta.HeadSeq,
			ProvenHeadDigest:  meta.HeadDigest,
		},
	}); !errors.Is(err, ErrNotLeader) {
		if badOpen != nil {
			_ = badOpen.Close()
		}
		t.Fatalf("P1-1: restart as leader-b in durable term 7 must fail ErrNotLeader, got %v", err)
	}

	if badOpen, err := Open(Options{
		Path:             "p11-store",
		FS:               sharedFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "leader-a",
			Term:              7,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	}); !errors.Is(err, ErrReplicationSequence) {
		if badOpen != nil {
			_ = badOpen.Close()
		}
		t.Fatalf("P1-1: restart as leader-a without proof at head 3 must fail ErrReplicationSequence, got %v", err)
	}

	reopened, err := Open(Options{
		Path:             "p11-store",
		FS:               sharedFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "leader-a",
			Term:              7,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
			ProvenHeadSeq:     meta.HeadSeq,
			ProvenHeadDigest:  meta.HeadDigest,
		},
	})
	if err != nil {
		t.Fatalf("reopen as leader-a in term 7 with matching proof failed: %v", err)
	}
	defer reopened.Close()

	if err := reopened.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "leader-b",
		Term:              8,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     meta.HeadSeq,
		ProvenHeadDigest:  meta.HeadDigest,
	}); err != nil {
		t.Fatalf("valid promotion to leader-b in term 8 with proof failed: %v", err)
	}
	meta8, err := reopened.ReplicationMeta()
	if err != nil || meta8.Term != 8 || meta8.LeaderID != "leader-b" || meta8.HeadSeq != 3 || meta8.HeadDigest != meta.HeadDigest {
		t.Fatalf("durable term-8 metadata mismatch: %+v (%v)", meta8, err)
	}
}

func TestR2_P1_2_RestartCannotBypassClusterFence(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	haltedFS := vfs.NewMem()
	st, err := Open(Options{
		Path:             "p12-halted",
		FS:               haltedFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "leader-a",
			Term:              7,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("v-cluster", clock)
	if _, err := st.Submit(ctx, admin, pv); err != nil {
		t.Fatal(err)
	}
	if err := st.SetReplicationHalt(ctx, codec.ReplHalt{Reason: "diverged"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if reopened, err := Open(Options{
		Path:             "p12-halted",
		FS:               haltedFS,
		Clock:            clock,
		GroupCommitDelay: -1,
	}); !errors.Is(err, ErrReplicationHalted) {
		if reopened != nil {
			_ = reopened.Close()
		}
		t.Fatalf("P1-2: reopening halted clustered store with default RoleStandalone must fail ErrReplicationHalted, got %v", err)
	}

	unknownStore, err := Open(Options{
		Path:             "p12-halted",
		FS:               haltedFS,
		Clock:            clock,
		GroupCommitDelay: -1,
		InitialRole:      RoleFence{Role: RoleUnknown},
	})
	if err != nil {
		t.Fatalf("reopen halted store as RoleUnknown failed: %v", err)
	}
	defer unknownStore.Close()
	pv2, _ := PrepareCreateVault("v-bypass", clock)
	if _, err := unknownStore.Submit(ctx, admin, pv2); !errors.Is(err, ErrReplicationHalted) {
		t.Fatalf("P1-2: halted store reopened as RoleUnknown must reject writes with ErrReplicationHalted, got %v", err)
	}

	clusterFS := vfs.NewMem()
	st2, err := Open(Options{
		Path:             "p12-clustered",
		FS:               clusterFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "leader-a",
			Term:              7,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.Submit(ctx, admin, pv); err != nil {
		t.Fatal(err)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open(Options{
		Path:             "p12-clustered",
		FS:               clusterFS,
		Clock:            clock,
		GroupCommitDelay: -1,
	}); !errors.Is(err, ErrInvalidRequest) {
		if reopened != nil {
			_ = reopened.Close()
		}
		t.Fatalf("P1-2: reopening non-halted clustered store with default RoleStandalone must fail ErrInvalidRequest, got %v", err)
	}
}

func TestR2_P1_3_FollowerFiniteLeaseExpiryAndRechecks(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	if badFollower, err := Open(Options{
		Path:             "p13-unbounded-follower",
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
			LeaseValidUntilNs: 0,
		},
	}); !errors.Is(err, ErrNotLeader) {
		if badFollower != nil {
			_ = badFollower.Close()
		}
		t.Fatalf("P1-3: RoleFollower without finite LeaseValidUntilNs must fail ErrNotLeader, got %v", err)
	}

	if _, err := policy.IssuePeerGrant("cortex-1", 1, historyID, 0); !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("P1-3: PeerGrant without finite deadline must fail ErrInvalidPeerGrant, got %v", err)
	}

	auth := testSnapshotAuth(t)
	leader, err := Open(Options{
		Path:             "p13-leader",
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
			LeaseValidUntilNs: clock.MonotonicNano() + int64(48*time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()

	var checks atomic.Int32
	var revokeOnSecondCheck atomic.Bool
	follower, err := Open(Options{
		Path:             "p13-follower",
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
			LeaseCheck: func(int64) bool {
				n := checks.Add(1)
				if revokeOnSecondCheck.Load() && n >= 2 {
					return false
				}
				return true
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv1, _ := PrepareCreateVault("v1", clock)
	if _, err := leader.Submit(ctx, admin, pv1); err != nil {
		t.Fatal(err)
	}
	pv2, _ := PrepareCreateVault("v2", clock)
	if _, err := leader.Submit(ctx, admin, pv2); err != nil {
		t.Fatal(err)
	}
	e1, _, _ := leader.ReplicationEntry(1)
	e2, _, _ := leader.ReplicationEntry(2)
	snap2, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap2.Close()

	peer, err := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := follower.Apply(ctx, peer, e1); err != nil {
		t.Fatalf("apply e1 under live lease failed: %v", err)
	}

	checks.Store(0)
	revokeOnSecondCheck.Store(true)
	if _, err := follower.Apply(ctx, peer, e1); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("P1-3: duplicate ACK must recheck authority before returning ACK, got %v", err)
	}

	tampered1 := e1
	tampered1.TimestampNs++
	tampered1.EntryDigest = tampered1.ComputeEntryDigest()
	checks.Store(0)
	if _, err := follower.Apply(ctx, peer, tampered1); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("P1-3: conflict halt must recheck authority before persisting repl_halt, got %v", err)
	}
	if halted, err := dbHasReplicationHalt(follower.db); err != nil || halted {
		t.Fatalf("P1-3: revoked peer must not persist repl_halt on seq<=head conflict: halted=%v err=%v", halted, err)
	}

	badPrev2 := e2
	badPrev2.PrevDigest[0] ^= 0xFF
	badPrev2.EntryDigest = badPrev2.ComputeEntryDigest()
	checks.Store(0)
	if _, err := follower.Apply(ctx, peer, badPrev2); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("P1-3: divergent prevDigest halt must recheck authority before persisting repl_halt, got %v", err)
	}
	if halted, err := dbHasReplicationHalt(follower.db); err != nil || halted {
		t.Fatalf("P1-3: revoked peer must not persist repl_halt on prevDigest conflict: halted=%v err=%v", halted, err)
	}
	revokeOnSecondCheck.Store(false)

	clock.Advance(24 * time.Hour)
	if _, err := follower.Apply(ctx, peer, e2); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("P1-3: Apply after 1-day clock advance must fail ErrNotLeader, got %v", err)
	}
	if err := follower.InstallSnapshot(ctx, peer, snap2); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("P1-3: InstallSnapshot after 1-day clock advance must fail ErrNotLeader, got %v", err)
	}
}

func TestR2_P1_4_CryptographicallyBoundSnapshotsAndRecoveryGrant(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	auth := testSnapshotAuth(t)
	leader, err := Open(Options{
		Path:             "p14-leader",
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

	follower, err := Open(Options{
		Path:             "p14-follower",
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
	defer follower.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("snap-bound", clock)
	vc, _ := leader.Submit(ctx, admin, pv)
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	p1, _ := PrepareRemember(RememberInput{Concept: "one", Content: "first"}, clock)
	if _, err := leader.Submit(ctx, full, p1); err != nil {
		t.Fatal(err)
	}
	snap2, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap2.Close()

	p2, _ := PrepareRemember(RememberInput{Concept: "two", Content: "second"}, clock)
	if _, err := leader.Submit(ctx, full, p2); err != nil {
		t.Fatal(err)
	}
	snap3, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap3.Close()

	peer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	for seq := uint64(1); seq <= 3; seq++ {
		e, _, _ := leader.ReplicationEntry(seq)
		if _, err := follower.Apply(ctx, peer, e); err != nil {
			t.Fatalf("apply seq %d: %v", seq, err)
		}
	}

	localGrant := domainGrant(t, follower, "snap-bound")
	local := domainSubmit(t, follower, localGrant)
	space := [32]byte{1}
	local(PrepareSetProviderHealth(codec.ProviderHealth{BackendID: space, StatusCode: 429}))
	image := codec.HNSWManifest{SpaceID: space, Generation: 5, Sequence: 50, Count: 2, Dim: 4, Chunks: 1}
	local(PrepareSaveHNSWImage(image, [][]byte{{1}}))

	m3 := snap3.Manifest()
	proofs3 := readSnapshotProofs(t, snap3)
	zeroRowsManifest, err := buildTestSnapshotManifest(datasetID, historyID, m3.Term, m3.LeaderID, m3.Position, proofs3, nil, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageSnapshot(ctx, zeroRowsManifest, NewSliceSnapshotIterator(nil), NewSliceProofIterator(proofs3), auth, vfs.NewMem(), "zero-rows"); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("P1-4: staging zero rows claiming Seq=3 must fail ErrReplicationDigest, got %v", err)
	}

	if err := follower.InstallSnapshot(ctx, peer, &VerifiedSnapshot{}); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("P1-4: unverified zero-value snapshot handle must fail ErrReplicationDigest, got %v", err)
	}

	if err := follower.InstallSnapshot(ctx, peer, snap3); !errors.Is(err, ErrReplicationSequence) {
		t.Fatalf("P1-4: same-seq normal InstallSnapshot without RecoveryGrant must fail ErrReplicationSequence, got %v", err)
	}

	tamperedFS := vfs.NewMem()
	iter3, err := snap3.OpenIterator()
	if err != nil {
		t.Fatal(err)
	}
	piter3, err := snap3.OpenProofIterator()
	if err != nil {
		t.Fatal(err)
	}
	tamperedSnap, err := StageSnapshot(ctx, m3, iter3, piter3, auth, tamperedFS, "tamper-target")
	if err != nil {
		t.Fatal(err)
	}
	defer tamperedSnap.Close()
	if _, err := tamperedFS.Stat("tamper-target"); err == nil {
		t.Fatalf("StageSnapshot must stage in a private MemFS and never write caller path")
	}
	rawFile, err := tamperedSnap.fs.Open(tamperedSnap.path)
	if err != nil {
		t.Fatal(err)
	}
	var rawBuf []byte
	chunk := make([]byte, 4096)
	for {
		n, rErr := rawFile.Read(chunk)
		if n > 0 {
			rawBuf = append(rawBuf, chunk[:n]...)
		}
		if rErr != nil {
			break
		}
	}
	_ = rawFile.Close()
	rawBuf[len(rawBuf)-1] ^= 0xFF
	wf, err := tamperedSnap.fs.Create(tamperedSnap.path)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = wf.Write(rawBuf)
	_ = wf.Close()
	recFor3, _ := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  m3.DatasetID,
		TargetSeq:        m3.Position.Seq,
		TargetDigest:     m3.Position.Digest,
		ContentDigest:    m3.ContentDigest,
		ProofsDigest:     m3.ProofsDigest,
		ManifestDigest:   m3.ManifestDigest,
		ClearHalt:        true,
		AllowRollback:    true,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err := follower.InstallRecoverySnapshot(ctx, peer, recFor3, tamperedSnap); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("P1-4: tampered staged snapshot file must fail ErrReplicationDigest, got %v", err)
	}

	m2 := snap2.Manifest()
	if err := follower.InstallSnapshot(ctx, peer, snap2); !errors.Is(err, ErrReplicationSequence) {
		t.Fatalf("P1-4: rollback snapshot without RecoveryGrant must fail ErrReplicationSequence, got %v", err)
	}
	recNoRollback, _ := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  m2.DatasetID,
		TargetSeq:        m2.Position.Seq,
		TargetDigest:     m2.Position.Digest,
		ContentDigest:    m2.ContentDigest,
		ProofsDigest:     m2.ProofsDigest,
		ManifestDigest:   m2.ManifestDigest,
		ClearHalt:        true,
		AllowRollback:    false,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err := follower.InstallRecoverySnapshot(ctx, peer, recNoRollback, snap2); !errors.Is(err, ErrReplicationSequence) {
		t.Fatalf("P1-4: rollback with AllowRollback=false must fail ErrReplicationSequence, got %v", err)
	}

	wrongContentDigest := m2.ContentDigest
	wrongContentDigest[0] ^= 0xAA
	recWrongDigest, _ := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  m2.DatasetID,
		TargetSeq:        m2.Position.Seq,
		TargetDigest:     m2.Position.Digest,
		ContentDigest:    wrongContentDigest,
		ProofsDigest:     m2.ProofsDigest,
		ManifestDigest:   m2.ManifestDigest,
		ClearHalt:        true,
		AllowRollback:    true,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err := follower.InstallRecoverySnapshot(ctx, peer, recWrongDigest, snap2); !errors.Is(err, policy.ErrInvalidRecoveryGrant) {
		t.Fatalf("P1-4: RecoveryGrant with mismatched ContentDigest must fail ErrInvalidRecoveryGrant, got %v", err)
	}

	if err := follower.SetReplicationHalt(ctx, codec.ReplHalt{Reason: "needs-rollback"}); err != nil {
		t.Fatal(err)
	}
	recRollback, _ := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  m2.DatasetID,
		TargetSeq:        m2.Position.Seq,
		TargetDigest:     m2.Position.Digest,
		ContentDigest:    m2.ContentDigest,
		ProofsDigest:     m2.ProofsDigest,
		ManifestDigest:   m2.ManifestDigest,
		ClearHalt:        true,
		AllowRollback:    true,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err := follower.InstallRecoverySnapshot(ctx, peer, recRollback, snap2); err != nil {
		t.Fatalf("P1-4: authorized local rollback recovery failed: %v", err)
	}
	fMeta, _ := follower.ReplicationMeta()
	if fMeta.HeadSeq != 2 || fMeta.AppliedSeq != 2 {
		t.Fatalf("expected rolled-back position seq=2, got %+v", fMeta)
	}
	if halted, _ := dbHasReplicationHalt(follower.db); halted {
		t.Fatalf("ClearHalt=true RecoveryGrant must clear repl_halt")
	}

	rolledBack := domainPin(t, follower, localGrant)
	if _, ok, err := rolledBack.LoadHNSWManifest(space); ok || err != nil {
		t.Error("manifest survived rollback", err)
	}
	if _, ok, err := rolledBack.LoadHNSWChunk(space, 5, 0); ok || err != nil {
		t.Error("chunk survived rollback", err)
	}
	if h, ok, err := rolledBack.GetProviderHealth(space); !ok || err != nil || h.StatusCode != 429 {
		t.Fatal("lost provider health", err)
	}
	rolledBack.Close()
	image.Generation, image.Sequence, image.Count = 6, 1, 1
	local(PrepareSaveHNSWImage(image, [][]byte{{2}}))

	brokenProofs := []codec.ReplicationChainProof{
		proofs3[1],
		{
			Seq:         proofs3[2].Seq,
			Term:        proofs3[2].Term,
			HistoryID:   proofs3[2].HistoryID,
			PrevDigest:  [32]byte{0xDE, 0xAD},
			EntryDigest: proofs3[2].EntryDigest,
		},
	}
	iter3b, _ := snap3.OpenIterator()
	var rows3 []KV
	for {
		kv, ok, err := iter3b.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		rows3 = append(rows3, kv)
	}
	_ = iter3b.Close()
	brokenManifest, err := buildTestSnapshotManifest(datasetID, historyID, m3.Term, m3.LeaderID, m3.Position, brokenProofs, rows3, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageSnapshot(ctx, brokenManifest, NewSliceSnapshotIterator(rows3), NewSliceProofIterator(brokenProofs), auth, vfs.NewMem(), "broken-chain"); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("P1-4: broken PrevDigest chain proof must fail ErrReplicationDigest, got %v", err)
	}
}

func TestR2_P1_5_TypedKeyAndEnvelopeValidationOnApplyAndSnapshot(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	leader, err := Open(Options{
		Path:             "p15r2-leader",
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
		Path:             "p15r2-follower",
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
	pv, _ := PrepareCreateVault("typed-val", clock)
	vc, _ := leader.Submit(ctx, admin, pv)
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	read, _ := policy.IssueGrant(policy.GrantSpec{Principal: "r", Mode: policy.ModeObserve, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpRead, ReadOnly: true})

	pMem, _ := PrepareRemember(RememberInput{Concept: "intact", Content: "must survive bad replica op"}, clock)
	cMem, _ := leader.Submit(ctx, full, pMem)
	memID := cMem.Result.(RememberResult).ID

	peer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	var lastDigest [32]byte
	for seq := uint64(1); seq <= 2; seq++ {
		e, _, _ := leader.ReplicationEntry(seq)
		if _, err := follower.Apply(ctx, peer, e); err != nil {
			t.Fatal(err)
		}
		lastDigest = e.EntryDigest
	}

	scope := prefix.Scope{DatasetID: datasetID, VaultID: vcRes.VaultID, IncarnationID: vcRes.IncarnationID}
	hdrKey := prefix.HeaderV2Key(scope, memID)

	corruptMarkerEntry := codec.ReplicationEntry{
		Seq:         3,
		Term:        1,
		HistoryID:   historyID,
		TimestampNs: clock.NowUnixNano(),
		PrevDigest:  lastDigest,
		Ops: []codec.ReplicationOp{{
			Kind:  codec.ReplOpSet,
			Key:   hdrKey,
			Value: codec.EncodeMarker(),
		}},
	}
	corruptMarkerEntry.EntryDigest = corruptMarkerEntry.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, corruptMarkerEntry); !errors.Is(err, codec.ErrPrefixKindMismatch) {
		t.Fatalf("P1-5: marker envelope at existing HeaderV2 key must fail ErrPrefixKindMismatch, got %v", err)
	}

	wrongIDHdr, _ := codec.EncodeHeaderV2(&codec.HeaderV2{ID: [16]byte{0x99}, RecordRev: 1, BodyRev: 1, InputRev: 1, State: codec.StateActive})
	mismatchIDEntry := codec.ReplicationEntry{
		Seq:         3,
		Term:        1,
		HistoryID:   historyID,
		TimestampNs: clock.NowUnixNano(),
		PrevDigest:  lastDigest,
		Ops: []codec.ReplicationOp{{
			Kind:  codec.ReplOpSet,
			Key:   hdrKey,
			Value: wrongIDHdr,
		}},
	}
	mismatchIDEntry.EntryDigest = mismatchIDEntry.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, mismatchIDEntry); !errors.Is(err, codec.ErrMalformedPayload) {
		t.Fatalf("P1-5: HeaderV2 payload ID mismatch must fail ErrMalformedPayload, got %v", err)
	}

	truncDelEntry := codec.ReplicationEntry{
		Seq:         3,
		Term:        1,
		HistoryID:   historyID,
		TimestampNs: clock.NowUnixNano(),
		PrevDigest:  lastDigest,
		Ops: []codec.ReplicationOp{{
			Kind: codec.ReplOpDelete,
			Key:  hdrKey[:len(hdrKey)-1],
		}},
	}
	truncDelEntry.EntryDigest = truncDelEntry.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, truncDelEntry); !errors.Is(err, prefix.ErrInvalidKey) {
		t.Fatalf("P1-5: truncated key on ReplOpDelete must fail ErrInvalidKey, got %v", err)
	}

	fv, err := follower.Pin(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	defer fv.Close()
	hdr, ok, err := fv.Memories().GetHeader(memID)
	if err != nil || !ok || hdr.Concept != "intact" {
		t.Fatalf("P1-5: existing HeaderV2 corrupted after rejected entries: (%+v, %v, %v)", hdr, ok, err)
	}
}

func TestR2_P1_6_DatasetAuthorizationBoundToPinnedAndDecisionRoots(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	d1 := NewULIDAt(clock.NowUnixNano() + 1)
	d2 := NewULIDAt(clock.NowUnixNano() + 2)
	sharedVaultID := NewULIDAt(clock.NowUnixNano() + 3)
	sharedIncID := NewULIDAt(clock.NowUnixNano() + 4)
	ctx := context.Background()

	auth := testSnapshotAuth(t)
	d2Leader, err := Open(Options{
		Path:             "p16-d2-leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        d2,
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
	defer d2Leader.Close()

	d2Admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: d2, OpClass: policy.OpAdmin})
	pvD2, err := prepareCreateVaultWithIDs("shared", sharedVaultID, sharedIncID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d2Leader.Submit(ctx, d2Admin, pvD2); err != nil {
		t.Fatal(err)
	}
	snapD2, err := d2Leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapD2.Close()
	mD2 := snapD2.Manifest()

	enteredInstall := make(chan struct{}, 1)
	releaseInstall := make(chan struct{})
	var gateOnce sync.Once
	var pauseEnabled atomic.Bool

	node, err := Open(Options{
		Path:             "p16-node",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        d1,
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
	defer node.Close()

	d1Admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: d1, OpClass: policy.OpAdmin})
	pvD1, err := prepareCreateVaultWithIDs("shared", sharedVaultID, sharedIncID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := node.Submit(ctx, d1Admin, pvD1); err != nil {
		t.Fatal(err)
	}

	if err := node.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "cortex-2",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		LeaseCheck: func(int64) bool {
			if pauseEnabled.Load() && node.snapChunksWritten.Load() > 0 {
				gateOnce.Do(func() {
					enteredInstall <- struct{}{}
					<-releaseInstall
				})
			}
			return true
		},
	}); err != nil {
		t.Fatal(err)
	}

	peer2, _ := policy.IssuePeerGrant("cortex-2", 2, historyID, clock.MonotonicNano()+int64(time.Hour))
	recD2, _ := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  d2,
		TargetSeq:        mD2.Position.Seq,
		TargetDigest:     mD2.Position.Digest,
		ContentDigest:    mD2.ContentDigest,
		ProofsDigest:     mD2.ProofsDigest,
		ManifestDigest:   mD2.ManifestDigest,
		ClearHalt:        true,
		AllowRollback:    true,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})

	pauseEnabled.Store(true)
	installErrCh := make(chan error, 1)
	go func() {
		installErrCh <- node.InstallRecoverySnapshot(ctx, peer2, recD2, snapD2)
	}()
	<-enteredInstall

	d1CreateErrCh := make(chan error, 1)
	pvLeaked, _ := PrepareCreateVault("leaked-d1", clock)
	go func() {
		_, err := node.Submit(ctx, d1Admin, pvLeaked)
		d1CreateErrCh <- err
	}()
	for i := 0; i < 100; i++ {
		node.queue.mu.Lock()
		n := node.queue.curEnvelopes
		node.queue.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	promoteErrCh := make(chan error, 1)
	go func() {
		promoteErrCh <- node.UpdateRole(ctx, RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-3",
			Term:              3,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
			ProvenHeadSeq:     mD2.Position.Seq,
			ProvenHeadDigest:  mD2.Position.Digest,
		})
	}()
	for i := 0; i < 100; i++ {
		node.queue.mu.Lock()
		sysLen := len(node.queue.systemQueue)
		node.queue.mu.Unlock()
		if sysLen >= 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	d1Read, _ := policy.IssueGrant(policy.GrantSpec{
		Principal:   "reader",
		Mode:        policy.ModeObserve,
		DatasetID:   d1,
		VaultID:     sharedVaultID,
		Incarnation: sharedIncID,
		OpClass:     policy.OpRead,
		ReadOnly:    true,
	})
	var pinWG sync.WaitGroup
	pinStop := make(chan struct{})
	pinWG.Add(1)
	go func() {
		defer pinWG.Done()
		for {
			select {
			case <-pinStop:
				return
			default:
			}
			v, err := node.Pin(ctx, d1Read)
			if err != nil {
				continue
			}
			if v.Stamp().DatasetID != d1 {
				t.Errorf("P1-6: D1 Pin returned view for dataset %x instead of D1 %x", v.Stamp().DatasetID, d1)
			}
			_ = v.Close()
		}
	}()

	close(releaseInstall)
	if err := <-installErrCh; err != nil {
		t.Fatalf("InstallRecoverySnapshot D2 failed: %v", err)
	}
	if err := <-promoteErrCh; err != nil {
		t.Fatalf("UpdateRole leader after D2 recovery failed: %v", err)
	}
	if err := <-d1CreateErrCh; !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("P1-6: queued D1 CreateVault behind D2 recovery+promotion must fail ErrPermissionDenied, got %v", err)
	}
	close(pinStop)
	pinWG.Wait()

	if _, _, found := node.LookupVault("leaked-d1"); found {
		t.Fatalf("P1-6: D1 CreateVault published name into D2 store")
	}
	if _, err := node.Pin(ctx, d1Read); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("P1-6: D1 Pin after D2 publish must fail ErrPermissionDenied, got %v", err)
	}
}

func TestR2_P1_7_CacheGenerationIsolationAcrossSnapshotReplacement(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	auth := testSnapshotAuth(t)
	leaderA, err := Open(Options{
		Path:             "p17-leader-a",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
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

	follower, err := Open(Options{
		Path:             "p17-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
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
	defer follower.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("cache-iso", clock)
	vc, _ := leaderA.Submit(ctx, admin, pv)
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	snapPrefix, err := leaderA.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapPrefix.Close()
	mPrefix := snapPrefix.Manifest()

	idX := NewULIDAt(clock.NowUnixNano() + 10)
	idY := NewULIDAt(clock.NowUnixNano() + 11)
	pXA, _ := PrepareRemember(RememberInput{ID: idX, Concept: "x", Content: "discarded-branch-A-text"}, clock)
	if _, err := leaderA.Submit(ctx, full, pXA); err != nil {
		t.Fatal(err)
	}
	pYA, _ := PrepareRemember(RememberInput{ID: idY, Concept: "y", Content: "discarded-branch-A-late-fill"}, clock)
	if _, err := leaderA.Submit(ctx, full, pYA); err != nil {
		t.Fatal(err)
	}

	peerA, _ := policy.IssuePeerGrant("cortex-a", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	for seq := uint64(1); seq <= 3; seq++ {
		e, _, _ := leaderA.ReplicationEntry(seq)
		if _, err := follower.Apply(ctx, peerA, e); err != nil {
			t.Fatal(err)
		}
	}

	vOldPin, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	defer vOldPin.Close()
	if gotX, ok, err := vOldPin.Memories().GetBody(idX); err != nil || !ok || gotX != "discarded-branch-A-text" {
		t.Fatalf("warm cache for X failed: (%q, %v, %v)", gotX, ok, err)
	}

	leaderB, err := Open(Options{
		Path:             "p17-leader-b",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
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
	defer leaderB.Close()
	if err := leaderB.InstallSnapshot(ctx, peerA, snapPrefix); err != nil {
		t.Fatal(err)
	}
	if err := leaderB.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-b",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     mPrefix.Position.Seq,
		ProvenHeadDigest:  mPrefix.Position.Digest,
	}); err != nil {
		t.Fatal(err)
	}
	pXB, _ := PrepareRemember(RememberInput{ID: idX, Concept: "x", Content: "authoritative-branch-B-text"}, clock)
	if _, err := leaderB.Submit(ctx, full, pXB); err != nil {
		t.Fatal(err)
	}
	pYB, _ := PrepareRemember(RememberInput{ID: idY, Concept: "y", Content: "authoritative-branch-B-Y"}, clock)
	if _, err := leaderB.Submit(ctx, full, pYB); err != nil {
		t.Fatal(err)
	}

	recPrefix, _ := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  mPrefix.DatasetID,
		TargetSeq:        mPrefix.Position.Seq,
		TargetDigest:     mPrefix.Position.Digest,
		ContentDigest:    mPrefix.ContentDigest,
		ProofsDigest:     mPrefix.ProofsDigest,
		ManifestDigest:   mPrefix.ManifestDigest,
		ClearHalt:        true,
		AllowRollback:    true,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err := follower.InstallRecoverySnapshot(ctx, peerA, recPrefix, snapPrefix); err != nil {
		t.Fatalf("recover follower to prefix: %v", err)
	}

	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "cortex-b",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	peerB, _ := policy.IssuePeerGrant("cortex-b", 2, historyID, clock.MonotonicNano()+int64(time.Hour))
	for seq := uint64(2); seq <= 3; seq++ {
		e, _, _ := leaderB.ReplicationEntry(seq)
		if _, err := follower.Apply(ctx, peerB, e); err != nil {
			t.Fatalf("apply branch B seq %d: %v", seq, err)
		}
	}

	if oldY, ok, err := vOldPin.Memories().GetBody(idY); err != nil || !ok || oldY != "discarded-branch-A-late-fill" {
		t.Fatalf("late fill from old pin failed: (%q, %v, %v)", oldY, ok, err)
	}

	vNew, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	defer vNew.Close()
	if gotX, ok, err := vNew.Memories().GetBody(idX); err != nil || !ok || gotX != "authoritative-branch-B-text" {
		t.Fatalf("P1-7: cached branch A text leaked into branch B for X: got %q (%v, %v)", gotX, ok, err)
	}
	if gotY, ok, err := vNew.Memories().GetBody(idY); err != nil || !ok || gotY != "authoritative-branch-B-Y" {
		t.Fatalf("P1-7: late fill from older pin poisoned branch B for Y: got %q (%v, %v)", gotY, ok, err)
	}
}

func TestR2_P1_8_ChangedUpsertAndForkRepairCannotHijackLineage(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	pA, _ := PrepareRemember(RememberInput{Concept: "a", Content: "v1"}, env.clock)
	cA, _ := env.store.Submit(ctx, env.full, pA)
	idA := cA.Result.(RememberResult).ID
	pEv, _ := PrepareEvolve(EvolveInput{TargetID: idA, NewConcept: "b", NewContent: "v2"}, env.clock)
	cB, err := env.store.Submit(ctx, env.full, pEv)
	if err != nil {
		t.Fatal(err)
	}
	resB := cB.Result.(EvolveResult)
	lid := resB.LineageID
	idB := resB.SuccessorID

	pX, _ := PrepareRemember(RememberInput{UpsertKey: "uk-1", Concept: "x", Content: "standalone-x"}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pX); err != nil {
		t.Fatal(err)
	}

	pY, _ := PrepareRemember(RememberInput{UpsertKey: "uk-1", Concept: "y", Content: "changed-y", NewLineageID: lid}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pY); !errors.Is(err, lineage.ErrIdentityConflict) {
		t.Fatalf("P1-8: changed upsert supplying existing lineage L must fail ErrIdentityConflict, got %v", err)
	}

	v, _ := env.store.Pin(ctx, env.read)
	defer v.Close()
	gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: env.clock.NowUnixNano()}, nil)
	resA, err := v.Lineage().Resolve(gate, idA)
	if err != nil || resA.Status != lineage.ResolveSubstituted || resA.ResolvedID != idB {
		t.Fatalf("P1-8: lineage L was redirected! got %+v (%v), want %x", resA, err, idB)
	}
}

func TestR2_P2_1_ConcurrentMultiGenerationFinalReleaseNoLeakedSnapshots(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 50; iter++ {
		clock := policy.NewManualClock(time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC).UnixNano())
		st, err := Open(Options{Path: fmt.Sprintf("p21-%d", iter), FS: vfs.NewMem(), Clock: clock, GroupCommitDelay: -1})
		if err != nil {
			t.Fatal(err)
		}
		admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: st.DatasetID(), OpClass: policy.OpAdmin})
		pv, _ := PrepareCreateVault("v", clock)
		vc, _ := st.Submit(ctx, admin, pv)
		vcRes := vc.Result.(CreateVaultResult)
		full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: st.DatasetID(), VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
		read, _ := policy.IssueGrant(policy.GrantSpec{Principal: "r", Mode: policy.ModeObserve, DatasetID: st.DatasetID(), VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpRead, ReadOnly: true})

		views := make([]View, 4)
		for g := 0; g < 4; g++ {
			p, _ := PrepareRemember(RememberInput{Concept: fmt.Sprintf("g-%d", g), Content: "payload"}, clock)
			if _, err := st.Submit(ctx, full, p); err != nil {
				t.Fatal(err)
			}
			v, err := st.Pin(ctx, read)
			if err != nil {
				t.Fatal(err)
			}
			views[g] = v
		}

		if err := st.Close(); err != nil {
			t.Fatalf("iter %d Store.Close: %v", iter, err)
		}

		startCh := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(v View) {
				defer wg.Done()
				<-startCh
				if err := v.Close(); err != nil {
					t.Errorf("iter %d view Close: %v", iter, err)
				}
			}(views[g])
		}
		close(startCh)
		wg.Wait()

		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = st.WaitDBClosed(waitCtx)
		cancel()
		if err != nil {
			t.Fatalf("P2-1 iter %d WaitDBClosed failed (leaked snapshot?): %v", iter, err)
		}
	}
}

func TestR2_P2_2_AccurateRetainedMemoryAdmissionCharge(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC).UnixNano())
	emptyKPs := make([]string, 1_000_000)
	prep, err := PrepareRemember(RememberInput{
		Concept:   "c",
		Content:   "short",
		KeyPoints: emptyKPs,
	}, clock)
	if err != nil {
		t.Fatal(err)
	}
	if prep.estimatedBytes() < 16_000_000 {
		t.Fatalf("P2-2: 1,000,000 empty string KeyPoints must charge >= 16,000,000 bytes, got %d", prep.estimatedBytes())
	}

	q := newAdmissionQueue(Options{
		QueueMaxEnvelopes:     1024,
		QueueMaxBytes:         DefaultQueueMaxBytes,
		MaxSingleCommandBytes: 32 * 1024 * 1024,
		GroupCommitDelay:      -1,
		GroupCommitMaxReqs:    1,
	})
	defer q.Close()
	for i := 0; i < 4; i++ {
		if err := q.Enqueue(&writeEnvelope{kind: envClientCommand, bytes: prep.estimatedBytes(), done: make(chan envelopeResult, 1)}); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	if err := q.Enqueue(&writeEnvelope{kind: envClientCommand, bytes: prep.estimatedBytes(), done: make(chan envelopeResult, 1)}); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("P2-2: 5th 1M-empty-KeyPoints command (80MB retained) must fail ErrOverloaded on 64 MiB queue, got %v", err)
	}

	env := newTestEnv(t)
	ctx := context.Background()

	oversizedKPs := make([]string, 1_100_000)
	prepTooBig, err := PrepareRemember(RememberInput{Concept: "c", Content: "short", KeyPoints: oversizedKPs}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.full, prepTooBig); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("P2-2: 1.1M empty KeyPoints must fail ErrTooLarge (> 16 MiB), got %v", err)
	}

	hugePrincipal := strings.Repeat("p", 17*1024*1024)
	hugePrincipalGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   hugePrincipal,
		Mode:        policy.ModeFull,
		DatasetID:   env.store.DatasetID(),
		VaultID:     env.vaultID,
		Incarnation: env.incID,
		OpClass:     policy.OpMutate,
	})
	if err != nil {
		t.Fatal(err)
	}
	pSmall, _ := PrepareRemember(RememberInput{Concept: "small", Content: "small"}, env.clock)
	if _, err := env.store.Submit(ctx, hugePrincipalGrant, pSmall); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("P2-2: 17 MiB Grant.Principal must fail ErrTooLarge, got %v", err)
	}

	hugeOwnerVP := &lineage.ViewPolicy{CallerOwner: strings.Repeat("o", 17*1024*1024)}
	pBigVP, _ := PrepareRemember(RememberInput{Concept: "vp", Content: "vp", ViewPolicy: hugeOwnerVP}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pBigVP); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("P2-2: 17 MiB ViewPolicy.CallerOwner must fail ErrTooLarge, got %v", err)
	}

	hugePeer, err := policy.IssuePeerGrant(strings.Repeat("x", 17*1024*1024), 1, env.store.HistoryID(), env.clock.MonotonicNano()+int64(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Apply(ctx, hugePeer, codec.ReplicationEntry{Seq: 1, Term: 1, HistoryID: env.store.HistoryID()}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("P2-2: 17 MiB PeerGrant.PeerID must fail ErrTooLarge, got %v", err)
	}
}

func TestR2_P2_3_LargeMultiVectorSnapshotOver18MiBInstallsCleanly(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	auth := testSnapshotAuth(t)
	leader, err := Open(Options{
		Path:             "p23-leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: 50 * time.Microsecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()

	if err := leader.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "cortex-1",
		Term:              1,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("vectors", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	read, _ := policy.IssueGrant(policy.GrantSpec{Principal: "r", Mode: policy.ModeObserve, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpRead, ReadOnly: true})

	spec := codec.SpaceSpec{Provider: "openai", Model: "embed-1536", Dim: 1536}
	spaceID := spec.SpaceID()
	pReg, _ := PrepareRegisterSpace(spec)
	if _, err := leader.Submit(ctx, full, pReg); err != nil {
		t.Fatal(err)
	}

	const count = 3000
	const dim = 1536
	ids := make([][16]byte, count)
	const workers = 16
	var wg sync.WaitGroup
	perWorker := count / workers
	for w := 0; w < workers; w++ {
		lo := w * perWorker
		hi := lo + perWorker
		if w == workers-1 {
			hi = count
		}
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			vec := make([]float32, dim)
			for i := start; i < end; i++ {
				vec[i%dim] = 1.0
				p, err := PrepareRemember(RememberInput{
					Concept:   fmt.Sprintf("v-%d", i),
					Content:   "vec",
					SpaceID:   spaceID,
					Embedding: vec,
				}, clock)
				vec[i%dim] = 0
				if err != nil {
					t.Errorf("PrepareRemember %d: %v", i, err)
					return
				}
				c, err := leader.Submit(ctx, full, p)
				if err != nil {
					t.Errorf("Submit %d: %v", i, err)
					return
				}
				ids[i] = c.Result.(RememberResult).ID
			}
		}(lo, hi)
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}

	snap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("ExportSnapshot >18 MiB: %v", err)
	}
	defer snap.Close()

	manifest := snap.Manifest()
	if manifest.TotalBytes <= 18*1024*1024 {
		t.Fatalf("expected snapshot TotalBytes > 18 MiB, got %d", manifest.TotalBytes)
	}
	if handleBytes := estimateSnapshotHandleBytes(snap); handleBytes >= DefaultMaxSingleCommandBytes {
		t.Fatalf("P2-3: staged snapshot handle bytes (%d) must stay well below 16 MiB", handleBytes)
	}

	follower, err := Open(Options{
		Path:             "p23-follower",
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
	defer follower.Close()

	peer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := follower.InstallSnapshot(ctx, peer, snap); err != nil {
		t.Fatalf("P2-3: installing >18 MiB multi-vector snapshot failed: %v", err)
	}

	fv, err := follower.Pin(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	defer fv.Close()
	st, err := fv.Stats()
	if err != nil || st.Total != count {
		t.Fatalf("follower stats mismatch after >18 MiB snapshot: %+v (%v)", st, err)
	}
	for _, idx := range []int{0, 1499, count - 1} {
		vec, ok, err := fv.Vectors().GetVector(spaceID, ids[idx])
		if err != nil || !ok || vec.Dim != dim || vec.Float32[idx%dim] != 1.0 {
			t.Fatalf("sample vector %d mismatch on follower: ok=%v dim=%d err=%v", idx, ok, vec.Dim, err)
		}
	}
}

func TestR2_P2_4_ManualEnrichmentSupersedesClaimAndRejectsNonWorkerToken(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)
	ctx := context.Background()

	st, err := Open(Options{
		Path:             "p24-manual",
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
	defer st.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("enrich-manual", clock)
	vc, _ := st.Submit(ctx, admin, pv)
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	pMem, _ := PrepareRemember(RememberInput{Concept: "fact", Content: "body"}, clock)
	cMem, _ := st.Submit(ctx, full, pMem)
	id := cMem.Result.(RememberResult).ID
	rev1 := uint64(1)

	badNonWorkerSum := "forged"
	pForged, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            1,
		IsWorker:         false,
		ClaimToken:       "forged-token",
		ExpectedInputRev: &rev1,
		ProviderGen:      2,
		ExpectedTerm:     2,
		Summary:          &badNonWorkerSum,
	})
	if _, err := st.Submit(ctx, full, pForged); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("P2-4: IsWorker=false carrying ClaimToken/worker metadata must fail ErrInvalidRequest, got %v", err)
	}

	claim, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            1,
		ExpectedInputRev: &rev1,
		ClaimToken:       "claim-live",
		ProviderGen:      2,
		ExpectedTerm:     2,
	})
	if _, err := st.Submit(ctx, full, claim); err != nil {
		t.Fatal(err)
	}

	manualSum := "human-curated-summary"
	pManual, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:       id,
		Stage:    1,
		IsWorker: false,
		Summary:  &manualSum,
	})
	if _, err := st.Submit(ctx, full, pManual); err != nil {
		t.Fatalf("manual ApplyEnrichment failed: %v", err)
	}

	staleWorkerSum := "stale-worker-overwrite"
	pWorker, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            1,
		IsWorker:         true,
		ClaimToken:       "claim-live",
		ExpectedInputRev: &rev1,
		ProviderGen:      2,
		ExpectedTerm:     2,
		Summary:          &staleWorkerSum,
	})
	if _, err := st.Submit(ctx, full, pWorker); !errors.Is(err, ErrConflict) {
		t.Fatalf("P2-4: old worker completion after manual edit must fail ErrConflict, got %v", err)
	}

	v, _ := st.Pin(ctx, full)
	defer v.Close()
	hdr, _, _ := v.Memories().GetHeader(id)
	if hdr.Summary != "human-curated-summary" {
		t.Fatalf("P2-4: manual summary overwritten: got %q", hdr.Summary)
	}
}

func TestR2_P2_5_SoftDeleteAndHardDeleteRetireWorkJobs(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rev1 := uint64(1)
	scope := prefix.Scope{DatasetID: env.store.DatasetID(), VaultID: env.vaultID, IncarnationID: env.incID}

	countWorkKeys := func() (jobs, dues int) {
		v, err := env.store.Pin(ctx, env.read)
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		pv := v.(*pinnedView)
		for _, kind := range []byte{prefix.KindPrivWorkJob, prefix.KindPrivWorkDueIdx} {
			rng := prefix.VaultKindRange(prefix.VaultPrivateState, scope, kind)
			it, err := pv.root.snap.NewIter(&pebble.IterOptions{LowerBound: rng.Lower, UpperBound: rng.Upper})
			if err != nil {
				t.Fatal(err)
			}
			for it.First(); it.Valid(); it.Next() {
				if kind == prefix.KindPrivWorkJob {
					jobs++
				} else {
					dues++
				}
			}
			_ = it.Close()
		}
		return jobs, dues
	}

	pA, _ := PrepareRemember(RememberInput{Concept: "hard-del", Content: "body a"}, env.clock)
	cA, _ := env.store.Submit(ctx, env.full, pA)
	idA := cA.Result.(RememberResult).ID
	claimA, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               idA,
		Stage:            1,
		ExpectedInputRev: &rev1,
		ClaimToken:       "tok-a",
		ProviderGen:      1,
	})
	if _, err := env.store.Submit(ctx, env.full, claimA); err != nil {
		t.Fatal(err)
	}
	if jobs, dues := countWorkKeys(); jobs != 1 || dues != 1 {
		t.Fatalf("expected 1 WorkJob and 1 WorkDueIdx before hard-delete, got jobs=%d dues=%d", jobs, dues)
	}

	pHDA, _ := PrepareHardDelete(idA)
	if _, err := env.store.Submit(ctx, env.full, pHDA); err != nil {
		t.Fatal(err)
	}
	if jobs, dues := countWorkKeys(); jobs != 0 || dues != 0 {
		t.Fatalf("P2-5: hard-delete leaked work job rows: jobs=%d dues=%d", jobs, dues)
	}

	sumA := "late-after-hard-delete"
	pLateA, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               idA,
		Stage:            1,
		IsWorker:         true,
		ClaimToken:       "tok-a",
		ExpectedInputRev: &rev1,
		ProviderGen:      1,
		Summary:          &sumA,
	})
	resLateA, err := env.store.Submit(ctx, env.full, pLateA)
	if err != nil {
		t.Fatalf("late enrichment after hard-delete must return superseded_deleted cleanly: %v", err)
	}
	if ar := resLateA.Result.(ApplyEnrichmentResult); ar.Applied || ar.Outcome != "superseded_deleted" {
		t.Fatalf("unexpected late enrichment outcome: %+v", ar)
	}
	snap, err := env.store.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	it, _ := snap.OpenIterator()
	for {
		kv, ok, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if kv.Key[0] == prefix.VaultPrivateState && (kv.Key[49] == prefix.KindPrivWorkJob || kv.Key[49] == prefix.KindPrivWorkDueIdx) {
			t.Fatalf("P2-5: ExportSnapshot leaked retired WorkJob/WorkDueIdx after hard-delete")
		}
	}
	_ = it.Close()

	pB, _ := PrepareRemember(RememberInput{Concept: "trash-restore", Content: "body b"}, env.clock)
	cB, _ := env.store.Submit(ctx, env.full, pB)
	idB := cB.Result.(RememberResult).ID
	claimB, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               idB,
		Stage:            1,
		ExpectedInputRev: &rev1,
		ClaimToken:       "tok-b",
		ProviderGen:      1,
	})
	if _, err := env.store.Submit(ctx, env.full, claimB); err != nil {
		t.Fatal(err)
	}
	pSoftB, _ := PrepareSoftDelete(idB, nil)
	if _, err := env.store.Submit(ctx, env.full, pSoftB); err != nil {
		t.Fatal(err)
	}
	if jobs, dues := countWorkKeys(); jobs != 0 || dues != 0 {
		t.Fatalf("P2-5: soft-delete/trash leaked work job rows: jobs=%d dues=%d", jobs, dues)
	}
	pRestoreB, _ := PrepareRestore(idB)
	if _, err := env.store.Submit(ctx, env.full, pRestoreB); err != nil {
		t.Fatal(err)
	}
	sumB := "resurrected-stale-token"
	pStaleB, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               idB,
		Stage:            1,
		IsWorker:         true,
		ClaimToken:       "tok-b",
		ExpectedInputRev: &rev1,
		ProviderGen:      1,
		Summary:          &sumB,
	})
	if _, err := env.store.Submit(ctx, env.full, pStaleB); !errors.Is(err, ErrConflict) {
		t.Fatalf("P2-5: stale claim token must not resurrect after trash+restore, got %v", err)
	}
}

func TestR2_P2_6_RegisterSpaceUpgradesDimensionStub(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	spec := codec.SpaceSpec{
		Provider:      "provider-p",
		EndpointID:    "ep-1",
		Model:         "model-m",
		ModelRev:      "rev-2",
		Dim:           2,
		Pooling:       "mean",
		Normalization: "l2",
	}
	spaceID := spec.SpaceID()

	pVec, _ := PrepareRemember(RememberInput{
		Concept:   "first-vec",
		Content:   "written before RegisterSpace",
		SpaceID:   spaceID,
		Embedding: []float32{1, 0},
	}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pVec); err != nil {
		t.Fatal(err)
	}

	pReg, err := PrepareRegisterSpace(spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.full, pReg); err != nil {
		t.Fatalf("RegisterSpace after first vector failed: %v", err)
	}

	v, _ := env.store.Pin(ctx, env.read)
	defer v.Close()
	got, ok, err := v.Vectors().GetSpaceSpec(spaceID)
	if err != nil || !ok {
		t.Fatalf("GetSpaceSpec: (%+v, %v, %v)", got, ok, err)
	}
	if got != spec || got.SpaceID() != spaceID {
		t.Fatalf("P2-6: RegisterSpace did not upgrade dimension stub to full identity: got %+v (id=%x) want %+v (id=%x)", got, got.SpaceID(), spec, spaceID)
	}
}

func TestR2_P2_7_SeedLegacyConflictValidatesEndpointsSTO12(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	pA, _ := PrepareRemember(RememberInput{Concept: "a", Content: "a"}, env.clock)
	pB, _ := PrepareRemember(RememberInput{Concept: "b", Content: "b"}, env.clock)
	pC, _ := PrepareRemember(RememberInput{Concept: "c", Content: "c"}, env.clock)
	cA, _ := env.store.Submit(ctx, env.full, pA)
	cB, _ := env.store.Submit(ctx, env.full, pB)
	cC, _ := env.store.Submit(ctx, env.full, pC)
	idA := cA.Result.(RememberResult).ID
	idB := cB.Result.(RememberResult).ID
	idC := cC.Result.(RememberResult).ID
	missingID := NewULIDAt(env.clock.NowUnixNano() + 999)

	lid1 := NewULIDAt(env.clock.NowUnixNano() + 10)
	seedMissing, err := PrepareSeedLegacyConflict(
		lid1,
		codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, ForkPointID: idA, BranchIDs: [][16]byte{idB}},
		[]codec.SupersedeDecl{
			{PredID: idA, SuccID: idB, Kind: codec.SupersedeKindEvolve},
			{PredID: idA, SuccID: missingID, Kind: codec.SupersedeKindEvolve},
		},
		[][16]byte{idA, idB},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.admin, seedMissing); !errors.Is(err, ErrDanglingEndpoint) {
		t.Fatalf("P2-7/STO-12: SeedLegacyConflict with missing endpoint must fail ErrDanglingEndpoint, got %v", err)
	}

	lid2 := NewULIDAt(env.clock.NowUnixNano() + 11)
	seedOutsideMember, err := PrepareSeedLegacyConflict(
		lid2,
		codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, ForkPointID: idA, BranchIDs: [][16]byte{idB}},
		[]codec.SupersedeDecl{
			{PredID: idA, SuccID: idB, Kind: codec.SupersedeKindEvolve},
			{PredID: idA, SuccID: idC, Kind: codec.SupersedeKindEvolve},
		},
		[][16]byte{idA, idB},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.admin, seedOutsideMember); !errors.Is(err, ErrDanglingEndpoint) {
		t.Fatalf("P2-7/STO-12: SeedLegacyConflict with endpoint outside member set must fail ErrDanglingEndpoint, got %v", err)
	}

	v, _ := env.store.Pin(ctx, env.read)
	defer v.Close()
	if fwd, _ := v.Relations().GetForward(missingID, 10); len(fwd) != 0 {
		t.Fatalf("STO-12: dangling forward sorted index created for missing endpoint: %+v", fwd)
	}
	if rev, _ := v.Relations().GetReverse(idA, 10); len(rev) != 0 {
		t.Fatalf("STO-12: dangling reverse sorted index created on A: %+v", rev)
	}
}

func TestR2_P2_8_NormalizeConfidenceOnFreshWriteAndChangedUpsert(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	cases := []struct {
		name string
		in   float32
		want float32
	}{
		{"above_one", 2.0, 1.0},
		{"nan", float32(math.NaN()), 1.0},
		{"pos_inf", float32(math.Inf(1)), 1.0},
		{"neg_inf", float32(math.Inf(-1)), 1.0},
		{"negative", -0.5, 1.0},
		{"zero", 0.0, 1.0},
		{"valid", 0.42, 0.42},
	}

	for i, tc := range cases {
		pFresh, _ := PrepareRemember(RememberInput{
			Concept:    fmt.Sprintf("fresh-%s-%d", tc.name, i),
			Content:    "fresh",
			Confidence: tc.in,
		}, env.clock)
		cFresh, err := env.store.Submit(ctx, env.full, pFresh)
		if err != nil {
			t.Fatalf("fresh %s: %v", tc.name, err)
		}
		idFresh := cFresh.Result.(RememberResult).ID

		upKey := fmt.Sprintf("up-%s-%d", tc.name, i)
		pInit, _ := PrepareRemember(RememberInput{UpsertKey: upKey, Concept: "init", Content: "v0", Confidence: 0.75}, env.clock)
		if _, err := env.store.Submit(ctx, env.full, pInit); err != nil {
			t.Fatal(err)
		}
		pChanged, _ := PrepareRemember(RememberInput{UpsertKey: upKey, Concept: "changed", Content: "v1", Confidence: tc.in}, env.clock)
		cChanged, err := env.store.Submit(ctx, env.full, pChanged)
		if err != nil {
			t.Fatalf("upsert %s: %v", tc.name, err)
		}
		idChanged := cChanged.Result.(RememberResult).ID

		v, _ := env.store.Pin(ctx, env.read)
		hFresh, _, _ := v.Memories().GetHeader(idFresh)
		hChanged, _, _ := v.Memories().GetHeader(idChanged)
		v.Close()
		if math.IsNaN(float64(hFresh.Confidence)) || hFresh.Confidence != tc.want {
			t.Fatalf("P2-8 fresh %s: got confidence %v, want %v", tc.name, hFresh.Confidence, tc.want)
		}
		if math.IsNaN(float64(hChanged.Confidence)) || hChanged.Confidence != tc.want {
			t.Fatalf("P2-8 changed upsert %s: got confidence %v, want %v", tc.name, hChanged.Confidence, tc.want)
		}
	}
}

type countingSSTFS struct {
	vfs.FS
	sstReadBytes atomic.Int64
	sstReadOps   atomic.Int64
}

func (f *countingSSTFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	file, err := f.FS.Open(name, opts...)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(name, ".sst") {
		return &countingSSTFile{File: file, bytes: &f.sstReadBytes, ops: &f.sstReadOps}, nil
	}
	return file, nil
}

func (f *countingSSTFS) reset() {
	f.sstReadBytes.Store(0)
	f.sstReadOps.Store(0)
}

type countingSSTFile struct {
	vfs.File
	bytes *atomic.Int64
	ops   *atomic.Int64
}

func (f *countingSSTFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if n > 0 {
		f.bytes.Add(int64(n))
		f.ops.Add(1)
	}
	return n, err
}

func (f *countingSSTFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	if n > 0 {
		f.bytes.Add(int64(n))
		f.ops.Add(1)
	}
	return n, err
}

func TestR2_P3_2_TargetedScansAvoidWholeIndexScans(t *testing.T) {
	ctx := context.Background()
	clock := policy.NewManualClock(time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC).UnixNano())

	t.Run("hard_delete_and_fork_repair", func(t *testing.T) {
		fs := &countingSSTFS{FS: vfs.NewMem()}
		st, err := Open(Options{Path: "p32-del-fork", FS: fs, Clock: clock, GroupCommitDelay: -1})
		if err != nil {
			t.Fatal(err)
		}
		dsID := st.DatasetID()
		admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: dsID, OpClass: policy.OpAdmin})
		pv, _ := PrepareCreateVault("scan-check", clock)
		vc, _ := st.Submit(ctx, admin, pv)
		vcRes := vc.Result.(CreateVaultResult)
		full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: dsID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
		vAdmin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: dsID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpAdmin})
		scope := prefix.Scope{DatasetID: dsID, VaultID: vcRes.VaultID, IncarnationID: vcRes.IncarnationID}

		spec := codec.SpaceSpec{Provider: "p", Model: "m", Dim: 256}
		spaceID := spec.SpaceID()
		pReg, _ := PrepareRegisterSpace(spec)
		if _, err := st.Submit(ctx, full, pReg); err != nil {
			t.Fatal(err)
		}

		rng := rand.New(rand.NewSource(42))
		makeRandHex := func(nBytes int) string {
			b := make([]byte, nBytes)
			for j := range b {
				b[j] = byte(rng.Intn(256))
			}
			return hex.EncodeToString(b)
		}
		const unrelated = 220
		ids := make([][16]byte, unrelated)
		for i := 0; i < unrelated; i++ {
			clock.Advance(time.Millisecond)
			vec := make([]float32, 256)
			for d := range vec {
				vec[d] = rng.Float32()*2 - 1
			}
			p, _ := PrepareRemember(RememberInput{
				Concept:   fmt.Sprintf("u-%d", i),
				Content:   fmt.Sprintf("unrelated-%d-%s", i, makeRandHex(128)),
				SpaceID:   spaceID,
				Embedding: vec,
			}, clock)
			c, err := st.Submit(ctx, full, p)
			if err != nil {
				t.Fatal(err)
			}
			ids[i] = c.Result.(RememberResult).ID
			if i > 0 {
				pL, _ := PrepareLink(LinkInput{SourceID: ids[i], TargetID: ids[i-1], RelType: codec.RelRelatesTo, Weight: 0.9}, clock)
				if _, err := st.Submit(ctx, full, pL); err != nil {
					t.Fatal(err)
				}
			}
			if i%2 == 1 {
				pEv, _ := PrepareEvolve(EvolveInput{TargetID: ids[i], NewConcept: fmt.Sprintf("ev-%d", i), NewContent: "evolved", Reason: makeRandHex(1536)}, clock)
				if _, err := st.Submit(ctx, full, pEv); err != nil {
					t.Fatal(err)
				}
			}
		}

		targetVec := make([]float32, 256)
		targetVec[0] = 1.0
		pTarget, _ := PrepareRemember(RememberInput{Concept: "target", Content: "to delete", SpaceID: spaceID, Embedding: targetVec}, clock)
		cTarget, _ := st.Submit(ctx, full, pTarget)
		targetID := cTarget.Result.(RememberResult).ID

		pFA, _ := PrepareRemember(RememberInput{Concept: "fa", Content: "root"}, clock)
		pFB, _ := PrepareRemember(RememberInput{Concept: "fb", Content: "b"}, clock)
		pFC, _ := PrepareRemember(RememberInput{Concept: "fc", Content: "c"}, clock)
		cFA, _ := st.Submit(ctx, full, pFA)
		cFB, _ := st.Submit(ctx, full, pFB)
		cFC, _ := st.Submit(ctx, full, pFC)
		faID := cFA.Result.(RememberResult).ID
		fbID := cFB.Result.(RememberResult).ID
		fcID := cFC.Result.(RememberResult).ID
		forkLID := NewULIDAt(clock.NowUnixNano() + 50)
		seed, _ := PrepareSeedLegacyConflict(
			forkLID,
			codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, ForkPointID: faID, BranchIDs: [][16]byte{fbID, fcID}},
			[]codec.SupersedeDecl{
				{PredID: faID, SuccID: fbID, Kind: codec.SupersedeKindEvolve},
				{PredID: faID, SuccID: fcID, Kind: codec.SupersedeKindEvolve},
			},
			[][16]byte{faID, fbID, fcID},
		)
		if _, err := st.Submit(ctx, vAdmin, seed); err != nil {
			t.Fatal(err)
		}

		if err := st.db.Flush(); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"p32-delete", "p32-fork"} {
			if err := st.db.Checkpoint(path); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}

		reopenCold := func(path string) *Store {
			s, err := Open(Options{Path: path, FS: fs, Clock: clock, GroupCommitDelay: -1})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}

		stControl := reopenCold("p32-del-fork")
		fs.reset()
		for _, kind := range []byte{prefix.KindAuthVector, prefix.KindAuthAssocEdge, prefix.KindAuthSupersedeDecl} {
			rng := prefix.VaultKindRange(prefix.VaultAuthoritative, scope, kind)
			it, err := stControl.db.NewIter(&pebble.IterOptions{LowerBound: rng.Lower, UpperBound: rng.Upper})
			if err != nil {
				t.Fatal(err)
			}
			for it.First(); it.Valid(); it.Next() {
				_ = it.Value()
			}
			_ = it.Close()
		}
		wholeScanBytes := fs.sstReadBytes.Load()
		_ = stControl.Close()
		if wholeScanBytes < 200_000 {
			t.Fatalf("expected cold SSTable whole-scan >= 200 KB, got %d", wholeScanBytes)
		}

		stDel := reopenCold("p32-delete")
		fs.reset()
		pHD, _ := PrepareHardDelete(targetID)
		if _, err := stDel.Submit(ctx, full, pHD); err != nil {
			t.Fatal(err)
		}
		hardDeleteBytes := fs.sstReadBytes.Load()
		_ = stDel.Close()
		if hardDeleteBytes >= wholeScanBytes/4 {
			t.Fatalf("P3-2: HardDelete read %d SST bytes vs whole-scan %d (must stay targeted < 25%%)", hardDeleteBytes, wholeScanBytes)
		}

		stFork := reopenCold("p32-fork")
		fs.reset()
		pRes, _ := PrepareResolveFork(lineage.ResolveForkRequest{
			LineageID:     forkLID,
			ExpectedRev:   1,
			Action:        lineage.ResolveForkUnlink,
			WithdrawDecls: []lineage.DeclKey{{PredID: faID, SuccID: fcID}},
		}, clock)
		if _, err := stFork.Submit(ctx, full, pRes); err != nil {
			t.Fatal(err)
		}
		forkRepairBytes := fs.sstReadBytes.Load()
		_ = stFork.Close()
		if forkRepairBytes >= wholeScanBytes/4 {
			t.Fatalf("P3-2: ResolveFork read %d SST bytes vs whole-scan %d (must stay targeted < 25%%)", forkRepairBytes, wholeScanBytes)
		}
	})

	t.Run("incremental_replica_apply", func(t *testing.T) {
		historyID := NewULIDAt(clock.NowUnixNano() + 500)
		datasetID := NewULIDAt(clock.NowUnixNano() + 501)
		auth := testSnapshotAuth(t)
		leader, err := Open(Options{
			Path:             "p32-repl-leader",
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

		followerFS := &countingSSTFS{FS: vfs.NewMem()}
		follower, err := Open(Options{
			Path:             "p32-repl-follower",
			FS:               followerFS,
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

		admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
		var firstVault CreateVaultResult
		for i := 0; i < 250; i++ {
			pv, _ := PrepareCreateVault(fmt.Sprintf("vault-padding-name-%04d-%s", i, strings.Repeat("v", 24)), clock)
			vc, err := leader.Submit(ctx, admin, pv)
			if err != nil {
				t.Fatal(err)
			}
			res := vc.Result.(CreateVaultResult)
			if i == 0 {
				firstVault = res
			}
			fg, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: res.VaultID, Incarnation: res.IncarnationID, OpClass: policy.OpMutate})
			pm, _ := PrepareRemember(RememberInput{Concept: "ret", Content: "body"}, clock)
			cm, _ := leader.Submit(ctx, fg, pm)
			ps, _ := PrepareSoftDelete(cm.Result.(RememberResult).ID, nil)
			if _, err := leader.Submit(ctx, fg, ps); err != nil {
				t.Fatal(err)
			}
		}

		peer, _ := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
		snap, err := leader.ExportSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer snap.Close()
		if err := follower.InstallSnapshot(ctx, peer, snap); err != nil {
			t.Fatal(err)
		}
		if err := follower.db.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := follower.Close(); err != nil {
			t.Fatal(err)
		}

		fg0, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: firstVault.VaultID, Incarnation: firstVault.IncarnationID, OpClass: policy.OpMutate})
		pNext, _ := PrepareRemember(RememberInput{Concept: "inc-one", Content: "single incremental entry"}, clock)
		if _, err := leader.Submit(ctx, fg0, pNext); err != nil {
			t.Fatal(err)
		}
		metaL, _ := leader.ReplicationMeta()
		nextEntry, _, _ := leader.ReplicationEntry(metaL.HeadSeq)

		reopenFollower := func() *Store {
			f, err := Open(Options{
				Path:             "p32-repl-follower",
				FS:               followerFS,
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
			return f
		}

		blockReads := func(db *pebble.DB) int64 {
			m := db.Metrics()
			return m.BlockCache.Hits + m.BlockCache.Misses
		}

		fCtrl := reopenFollower()
		beforeFull := blockReads(fCtrl.db)
		physDS := fCtrl.PhysicalDatasetID()
		incs, _, err := scanVaultRegistrations(fCtrl.db, physDS)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := scanRetiredBitmapPagesForVaults(fCtrl.db, physDS, incs); err != nil {
			t.Fatal(err)
		}
		fullScanBlocks := blockReads(fCtrl.db) - beforeFull
		_ = fCtrl.Close()
		if fullScanBlocks < 20 {
			t.Fatalf("expected full vault+bitmap rescan >= 20 block reads, got %d", fullScanBlocks)
		}

		fApply := reopenFollower()
		beforeApply := blockReads(fApply.db)
		if _, err := fApply.Apply(ctx, peer, nextEntry); err != nil {
			t.Fatalf("incremental Apply failed: %v", err)
		}
		applyBlocks := blockReads(fApply.db) - beforeApply
		_ = fApply.Close()
		if applyBlocks >= fullScanBlocks/4 {
			t.Fatalf("P3-2: incremental Apply performed %d SST block reads vs full-scan %d (must avoid whole-store rescan)", applyBlocks, fullScanBlocks)
		}
	})
}
