package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func openClusterPairR3(t *testing.T, prefixName string, auth SnapshotAuthenticator) (*policy.ManualClock, [16]byte, [16]byte, *Store, *Store) {
	t.Helper()
	clock := policy.NewManualClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	leader, err := Open(Options{
		Path:             prefixName + "-leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatalf("open leader: %v", err)
	}
	t.Cleanup(func() { _ = leader.Close() })

	follower, err := Open(Options{
		Path:             prefixName + "-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatalf("open follower: %v", err)
	}
	t.Cleanup(func() { _ = follower.Close() })

	return clock, historyID, datasetID, leader, follower
}

func readSnapshotRows(t *testing.T, snap *VerifiedSnapshot) []KV {
	t.Helper()
	it, err := snap.OpenIterator()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()
	var rows []KV
	for {
		kv, ok, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		rows = append(rows, kv)
	}
	return rows
}

func makeDotHyphenTags(count int) []string {
	tags := make([]string, count)
	var buf [17]byte
	for i := 0; i < count; i++ {
		for bit := 0; bit < 17; bit++ {
			if (i>>bit)&1 == 1 {
				buf[bit] = '-'
			} else {
				buf[bit] = '.'
			}
		}
		tags[i] = string(buf[:])
	}
	return tags
}

type syntheticProofIterator struct {
	historyID [16]byte
	total     uint64
	cur       uint64
	prev      [32]byte
}

func (it *syntheticProofIterator) Next() (codec.ReplicationChainProof, bool, error) {
	if it.cur >= it.total {
		return codec.ReplicationChainProof{}, false, nil
	}
	it.cur++
	h := sha256.New()
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], it.cur)
	h.Write(buf[:])
	h.Write(it.prev[:])
	h.Write(it.historyID[:])
	var digest [32]byte
	h.Sum(digest[:0])
	p := codec.ReplicationChainProof{
		Seq:         it.cur,
		Term:        1,
		HistoryID:   it.historyID,
		PrevDigest:  it.prev,
		EntryDigest: digest,
	}
	it.prev = digest
	return p, true, nil
}

func (it *syntheticProofIterator) Close() error { return nil }

func TestR3_P1_1_AuthenticatedCompleteManifestAndRecoveryBinding(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	wrongAuth, err := NewHMACSnapshotAuthenticator([]byte("different-cluster-secret-key-9999"))
	if err != nil {
		t.Fatal(err)
	}

	_, historyNoAuth, datasetNoAuth, leaderNoAuth, followerNoAuth := openClusterPairR3(t, "r3-p11-noauth", nil)
	if _, err := leaderNoAuth.ExportSnapshot(ctx); !errors.Is(err, ErrSnapshotUnauthenticated) {
		t.Fatalf("clustered ExportSnapshot without SnapshotAuth must fail ErrSnapshotUnauthenticated, got %v", err)
	}
	_ = historyNoAuth
	_ = datasetNoAuth

	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r3-p11", auth)
	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("alpha", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	p1, _ := PrepareRemember(RememberInput{Concept: "fact-1", Content: "first proven record"}, clock)
	c1, err := leader.Submit(ctx, full, p1)
	if err != nil {
		t.Fatal(err)
	}
	id1 := c1.Result.(RememberResult).ID

	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	for seq := uint64(1); seq <= 2; seq++ {
		e, _, _ := leader.ReplicationEntry(seq)
		if _, err := follower.Apply(ctx, peer, e); err != nil {
			t.Fatalf("apply seq %d: %v", seq, err)
		}
	}

	p2, _ := PrepareRemember(RememberInput{Concept: "fact-2", Content: "second proven record"}, clock)
	if _, err := leader.Submit(ctx, full, p2); err != nil {
		t.Fatal(err)
	}

	snap3, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap3.Close()
	m3 := snap3.Manifest()
	rows3 := readSnapshotRows(t, snap3)
	proofs3 := readSnapshotProofs(t, snap3)

	peerNoAuth, _ := policy.IssuePeerGrant("node-1", 1, historyNoAuth, clock.MonotonicNano()+int64(time.Hour))
	if err := followerNoAuth.InstallSnapshot(ctx, peerNoAuth, snap3); !errors.Is(err, ErrSnapshotUnauthenticated) {
		t.Fatalf("InstallSnapshot without SnapshotAuth must fail ErrSnapshotUnauthenticated, got %v", err)
	}

	var singleStatsRow []KV
	for _, kv := range rows3 {
		if kv.Key[0] == prefix.VaultDerivedIndex && len(kv.Key) >= 50 && kv.Key[49] == prefix.KindIdxVaultStats {
			singleStatsRow = []KV{kv}
			break
		}
	}
	if len(singleStatsRow) != 1 {
		t.Fatalf("expected VaultStats row in snapshot")
	}

	unsignedManifest, err := buildTestSnapshotManifest(datasetID, historyID, m3.Term, m3.LeaderID, m3.Position, proofs3, rows3, nil)
	if err != nil {
		t.Fatal(err)
	}
	unsignedSnap, err := StageSnapshot(ctx, unsignedManifest, NewSliceSnapshotIterator(rows3), NewSliceProofIterator(proofs3), nil, vfs.NewMem(), "unsigned")
	if err != nil {
		t.Fatal(err)
	}
	defer unsignedSnap.Close()
	if err := follower.InstallSnapshot(ctx, peer, unsignedSnap); !errors.Is(err, ErrSnapshotUnauthenticated) {
		t.Fatalf("unsigned snapshot must fail ErrSnapshotUnauthenticated, got %v", err)
	}

	wrongSignedManifest, err := buildTestSnapshotManifest(datasetID, historyID, m3.Term, m3.LeaderID, m3.Position, proofs3, rows3, wrongAuth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageSnapshot(ctx, wrongSignedManifest, NewSliceSnapshotIterator(rows3), NewSliceProofIterator(proofs3), auth, vfs.NewMem(), "wrong-mac"); !errors.Is(err, ErrSnapshotUnauthenticated) {
		t.Fatalf("wrong MAC at StageSnapshot must fail ErrSnapshotUnauthenticated, got %v", err)
	}
	wrongSignedSnap, err := StageSnapshot(ctx, wrongSignedManifest, NewSliceSnapshotIterator(rows3), NewSliceProofIterator(proofs3), wrongAuth, vfs.NewMem(), "wrong-mac-install")
	if err != nil {
		t.Fatal(err)
	}
	defer wrongSignedSnap.Close()
	if err := follower.InstallSnapshot(ctx, peer, wrongSignedSnap); !errors.Is(err, ErrSnapshotUnauthenticated) {
		t.Fatalf("wrong MAC at InstallSnapshot must fail ErrSnapshotUnauthenticated, got %v", err)
	}

	subsetManifest, err := buildTestSnapshotManifest(datasetID, historyID, m3.Term, m3.LeaderID, m3.Position, proofs3, singleStatsRow, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageSnapshot(ctx, subsetManifest, NewSliceSnapshotIterator(singleStatsRow), NewSliceProofIterator(proofs3), auth, vfs.NewMem(), "subset"); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("VaultStats-only subset snapshot must fail referential completeness ErrReplicationDigest, got %v", err)
	}

	vCheck, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatalf("follower vault must remain intact after rejected attacks: %v", err)
	}
	if _, found, err := vCheck.Memories().GetHeader(id1); err != nil || !found {
		vCheck.Close()
		t.Fatalf("proven memory id1 missing after rejected subset attack: found=%v err=%v", found, err)
	}
	vCheck.Close()

	e3, _, _ := leader.ReplicationEntry(3)
	if _, err := follower.Apply(ctx, peer, e3); err != nil {
		t.Fatalf("apply seq 3: %v", err)
	}
	if err := follower.SetReplicationHalt(ctx, codec.ReplHalt{Reason: "same-head-halt", LocalSeq: 3}); err != nil {
		t.Fatal(err)
	}

	suffixProofs := proofs3[1:]
	suffixManifest, err := buildTestSnapshotManifest(datasetID, historyID, m3.Term, m3.LeaderID, m3.Position, suffixProofs, rows3, auth)
	if err != nil {
		t.Fatal(err)
	}
	suffixSnap, err := StageSnapshot(ctx, suffixManifest, NewSliceSnapshotIterator(rows3), NewSliceProofIterator(suffixProofs), auth, vfs.NewMem(), "suffix")
	if err != nil {
		t.Fatal(err)
	}
	defer suffixSnap.Close()

	recFull3, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  m3.DatasetID,
		TargetSeq:        m3.Position.Seq,
		TargetDigest:     m3.Position.Digest,
		ContentDigest:    m3.ContentDigest,
		ProofsDigest:     m3.ProofsDigest,
		ManifestDigest:   m3.ManifestDigest,
		ClearHalt:        true,
		AllowRollback:    false,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := follower.InstallRecoverySnapshot(ctx, peer, recFull3, suffixSnap); !errors.Is(err, policy.ErrInvalidRecoveryGrant) {
		t.Fatalf("RecoveryGrant bound to full ProofsDigest must reject altered proofs, got %v", err)
	}

	recSuffix3, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  suffixManifest.DatasetID,
		TargetSeq:        suffixManifest.Position.Seq,
		TargetDigest:     suffixManifest.Position.Digest,
		ContentDigest:    suffixManifest.ContentDigest,
		ProofsDigest:     suffixManifest.ProofsDigest,
		ManifestDigest:   suffixManifest.ManifestDigest,
		ClearHalt:        true,
		AllowRollback:    false,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := follower.InstallRecoverySnapshot(ctx, peer, recSuffix3, suffixSnap); err != nil {
		t.Fatalf("same-head ClearHalt recovery with matching suffix proofs failed: %v", err)
	}

	e1, _, _ := leader.ReplicationEntry(1)
	if pos, err := follower.Apply(ctx, peer, e1); err != nil || pos.Seq != 1 || pos.Digest != e1.EntryDigest {
		t.Fatalf("same-head ClearHalt must preserve seq 1 evidence for duplicate ACK: pos=%+v err=%v", pos, err)
	}
	if _, found, err := follower.ReplicationEntry(1); err != nil || !found {
		t.Fatalf("same-head ClearHalt without rollback must preserve retained entry 1: found=%v err=%v", found, err)
	}

	badE1 := e1
	badE1.TimestampNs++
	badE1.EntryDigest = badE1.ComputeEntryDigest()
	if _, err := follower.Apply(ctx, peer, badE1); !errors.Is(err, ErrReplicationHalted) {
		t.Fatalf("divergent seq 1 after same-head ClearHalt must still detect conflict and halt, got %v", err)
	}
}

func TestR3_P1_2_PopulatedStandaloneGuardAndBaselineAnchor(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock := policy.NewManualClock(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).UnixNano())
	memFS := vfs.NewMem()
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	st, err := Open(Options{
		Path:             "r3-p12-standalone",
		FS:               memFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
	})
	if err != nil {
		t.Fatal(err)
	}

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("local", clock)
	vc, err := st.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	pm, _ := PrepareRemember(RememberInput{Concept: "standalone-fact", Content: "must never be wiped"}, clock)
	cm, err := st.Submit(ctx, full, pm)
	if err != nil {
		t.Fatal(err)
	}
	memID := cm.Result.(RememberResult).ID

	followerFence := RoleFence{
		Role:              RoleFollower,
		LeaderID:          "node-1",
		Term:              1,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}
	leaderFence := RoleFence{
		Role:              RoleLeader,
		LeaderID:          "node-1",
		Term:              1,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}

	if err := st.UpdateRole(ctx, followerFence); !errors.Is(err, ErrUnanchoredStandaloneData) {
		t.Fatalf("populated standalone UpdateRole(RoleFollower) must fail ErrUnanchoredStandaloneData, got %v", err)
	}
	if err := st.UpdateRole(ctx, leaderFence); !errors.Is(err, ErrUnanchoredStandaloneData) {
		t.Fatalf("populated standalone UpdateRole(RoleLeader) must fail ErrUnanchoredStandaloneData, got %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if reopened, err := Open(Options{
		Path:             "r3-p12-standalone",
		FS:               memFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole:      followerFence,
	}); !errors.Is(err, ErrUnanchoredStandaloneData) {
		if reopened != nil {
			_ = reopened.Close()
		}
		t.Fatalf("populated standalone Open(RoleFollower) must fail ErrUnanchoredStandaloneData, got %v", err)
	}

	if reopened, err := Open(Options{
		Path:             "r3-p12-standalone",
		FS:               memFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole:      leaderFence,
	}); !errors.Is(err, ErrUnanchoredStandaloneData) {
		if reopened != nil {
			_ = reopened.Close()
		}
		t.Fatalf("populated standalone Open(RoleLeader) must fail ErrUnanchoredStandaloneData, got %v", err)
	}

	st, err = Open(Options{
		Path:             "r3-p12-standalone",
		FS:               memFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	anchorPos, err := st.AnchorStandaloneBaseline(ctx, leaderFence)
	if err != nil {
		t.Fatalf("AnchorStandaloneBaseline: %v", err)
	}
	if anchorPos.Seq != 1 || anchorPos.Digest == ([32]byte{}) {
		t.Fatalf("unexpected anchor position: %+v", anchorPos)
	}

	snapAnchored, err := st.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("ExportSnapshot after anchor: %v", err)
	}
	defer snapAnchored.Close()

	follower, err := Open(Options{
		Path:             "r3-p12-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole:      followerFence,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := follower.InstallSnapshot(ctx, peer, snapAnchored); err != nil {
		t.Fatalf("follower install anchored snapshot: %v", err)
	}

	pNext, _ := PrepareRemember(RememberInput{Concept: "after-anchor", Content: "replicated write 2"}, clock)
	cNext, err := st.Submit(ctx, full, pNext)
	if err != nil {
		t.Fatalf("post-anchor submit: %v", err)
	}
	idNext := cNext.Result.(RememberResult).ID
	e2, ok, err := st.ReplicationEntry(2)
	if err != nil || !ok || e2.PrevDigest != anchorPos.Digest {
		t.Fatalf("post-anchor entry 2 must chain off anchor digest: ok=%v err=%v", ok, err)
	}
	if _, err := follower.Apply(ctx, peer, e2); err != nil {
		t.Fatalf("follower apply seq 2: %v", err)
	}

	fv, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := fv.Memories().GetHeader(memID); err != nil || !found {
		fv.Close()
		t.Fatalf("pre-anchor standalone memory missing on follower: found=%v err=%v", found, err)
	}
	if _, found, err := fv.Memories().GetHeader(idNext); err != nil || !found {
		fv.Close()
		t.Fatalf("post-anchor memory missing on follower: found=%v err=%v", found, err)
	}
	fv.Close()

	replaceFS := vfs.NewMem()
	stReplace, err := Open(Options{
		Path:             "r3-p12-replace",
		FS:               replaceFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	pvR, _ := PrepareCreateVault("discard-me", clock)
	if _, err := stReplace.Submit(ctx, admin, pvR); err != nil {
		t.Fatal(err)
	}
	_ = stReplace.Close()

	stReplace, err = Open(Options{
		Path:             "r3-p12-replace",
		FS:               replaceFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole:      RoleFence{Role: RoleUnknown, HistoryID: historyID},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stReplace.Close()

	emptyManifest, err := buildTestSnapshotManifest(datasetID, historyID, 1, "node-1", ReplicationPosition{}, nil, nil, auth)
	if err != nil {
		t.Fatal(err)
	}
	emptySnap, err := StageSnapshot(ctx, emptyManifest, NewSliceSnapshotIterator(nil), nil, auth, vfs.NewMem(), "empty-snap")
	if err != nil {
		t.Fatal(err)
	}
	defer emptySnap.Close()

	if err := stReplace.InstallSnapshot(ctx, peer, emptySnap); !errors.Is(err, ErrUnanchoredStandaloneData) {
		t.Fatalf("normal InstallSnapshot over populated standalone must fail ErrUnanchoredStandaloneData, got %v", err)
	}
	recNoRollback, _ := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  emptyManifest.DatasetID,
		TargetSeq:        0,
		ContentDigest:    emptyManifest.ContentDigest,
		ProofsDigest:     emptyManifest.ProofsDigest,
		ManifestDigest:   emptyManifest.ManifestDigest,
		AllowRollback:    false,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err := stReplace.InstallRecoverySnapshot(ctx, peer, recNoRollback, emptySnap); !errors.Is(err, ErrUnanchoredStandaloneData) {
		t.Fatalf("recovery without AllowRollback over populated standalone must fail ErrUnanchoredStandaloneData, got %v", err)
	}
	recAllowReplace, _ := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  emptyManifest.DatasetID,
		TargetSeq:        0,
		ContentDigest:    emptyManifest.ContentDigest,
		ProofsDigest:     emptyManifest.ProofsDigest,
		ManifestDigest:   emptyManifest.ManifestDigest,
		AllowRollback:    true,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err := stReplace.InstallRecoverySnapshot(ctx, peer, recAllowReplace, emptySnap); err != nil {
		t.Fatalf("authorized replacement of populated standalone failed: %v", err)
	}
	if err := stReplace.UpdateRole(ctx, followerFence); err != nil {
		t.Fatalf("UpdateRole(RoleFollower) after authorized replacement failed: %v", err)
	}
}

func TestR3_P1_3_PrivateStagingDirAndFilePermissions(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock := policy.NewManualClock(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	dbDir := filepath.Join(t.TempDir(), "db")
	st, err := Open(Options{
		Path:             dbDir,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("private", clock)
	vc, err := st.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	pm, _ := PrepareRemember(RememberInput{Concept: "secret", Content: "private body payload"}, clock)
	if _, err := st.Submit(ctx, full, pm); err != nil {
		t.Fatal(err)
	}

	snap, err := st.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stageDir := snap.stageDir
	stagePath := snap.path
	if stageDir == "" || filepath.Dir(stagePath) != stageDir {
		_ = snap.Close()
		t.Fatalf("expected staged file inside dedicated stageDir, got dir=%q path=%q", stageDir, stagePath)
	}
	dirInfo, err := os.Stat(stageDir)
	if err != nil {
		_ = snap.Close()
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0700 {
		_ = snap.Close()
		t.Fatalf("expected stageDir perm 0700, got %o", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(stagePath)
	if err != nil {
		_ = snap.Close()
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0600 {
		_ = snap.Close()
		t.Fatalf("expected staged file perm 0600, got %o", fileInfo.Mode().Perm())
	}

	rows := readSnapshotRows(t, snap)
	proofs := readSnapshotProofs(t, snap)
	manifest := snap.Manifest()
	if err := snap.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stagePath); !os.IsNotExist(err) {
		t.Fatalf("Close must remove staged file, stat err=%v", err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("Close must remove private stageDir, stat err=%v", err)
	}

	staged, err := StageSnapshot(ctx, manifest, NewSliceSnapshotIterator(rows), NewSliceProofIterator(proofs), auth, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	sDir := staged.stageDir
	sPath := staged.path
	if fi, err := os.Stat(sDir); err != nil || fi.Mode().Perm() != 0700 {
		_ = staged.Close()
		t.Fatalf("StageSnapshot default dir must be 0700, err=%v mode=%v", err, fi)
	}
	if fi, err := os.Stat(sPath); err != nil || fi.Mode().Perm() != 0600 {
		_ = staged.Close()
		t.Fatalf("StageSnapshot default file must be 0600, err=%v mode=%v", err, fi)
	}
	if err := staged.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sDir); !os.IsNotExist(err) {
		t.Fatalf("StageSnapshot Close must remove private dir, err=%v", err)
	}

	errDir := t.TempDir()
	badRows := []KV{{Key: rows[0].Key, Value: []byte("corrupt")}}
	if _, err := StageSnapshot(ctx, manifest, NewSliceSnapshotIterator(badRows), NewSliceProofIterator(proofs), auth, nil, errDir); err == nil {
		t.Fatalf("expected StageSnapshot failure on corrupt row")
	}
	entries, err := os.ReadDir(errDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed StageSnapshot leaked temp entries in %s: %v", errDir, entries)
	}
}

func TestR3_P1_4_MultiChunkStagedDatasetSwapAndCrashOrphanSweep(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock := policy.NewManualClock(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	leader, err := Open(Options{
		Path:             "r3-p14-leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()

	followerFS := vfs.NewMem()
	follower, err := Open(Options{
		Path:             "r3-p14-follower",
		FS:               followerFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("chunked", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	const numDocs = 70
	const vecDim = 65535
	spec := codec.SpaceSpec{Provider: "local", Model: "wide-65535", Dim: vecDim}
	spaceID := spec.SpaceID()
	pReg, err := PrepareRegisterSpace(spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leader.Submit(ctx, full, pReg); err != nil {
		t.Fatal(err)
	}
	ids := make([][16]byte, numDocs)
	vec := make([]float32, vecDim)
	for i := 0; i < numDocs; i++ {
		vec[i] = float32(i + 1)
		pm, err := PrepareRemember(RememberInput{
			Concept:   fmt.Sprintf("chunk-doc-%d", i),
			Content:   "chunked vector payload",
			SpaceID:   spaceID,
			Embedding: vec,
		}, clock)
		vec[i] = 0
		if err != nil {
			t.Fatal(err)
		}
		c, err := leader.Submit(ctx, full, pm)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = c.Result.(RememberResult).ID
	}

	snap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if snap.Manifest().TotalBytes <= 16*1024*1024 {
		t.Fatalf("expected >16 MiB snapshot for multi-chunk test, got %d bytes", snap.Manifest().TotalBytes)
	}

	beforeLogical := follower.DatasetID()
	beforePhys := follower.PhysicalDatasetID()
	beforeChunks := follower.snapChunksWritten.Load()

	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := follower.InstallSnapshot(ctx, peer, snap); err != nil {
		t.Fatalf("multi-chunk InstallSnapshot failed: %v", err)
	}

	chunksWritten := follower.snapChunksWritten.Load() - beforeChunks
	if chunksWritten < 4 {
		t.Fatalf("expected >=4 bounded chunks (<=4 MiB each) for >16 MiB snapshot, got %d", chunksWritten)
	}
	if follower.DatasetID() != beforeLogical {
		t.Fatalf("logical DatasetID changed across same-dataset install")
	}
	if follower.PhysicalDatasetID() == beforePhys {
		t.Fatalf("PhysicalDatasetID must atomically flip on staged snapshot install")
	}

	fv, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	for _, idx := range []int{0, numDocs / 2, numDocs - 1} {
		hdr, ok, err := fv.Memories().GetHeader(ids[idx])
		if err != nil || !ok || hdr.Concept != fmt.Sprintf("chunk-doc-%d", idx) {
			fv.Close()
			t.Fatalf("doc %d mismatch after multi-chunk swap: ok=%v err=%v", idx, ok, err)
		}
		gotVec, ok, err := fv.Vectors().GetVector(spaceID, ids[idx])
		if err != nil || !ok || gotVec.Dim != vecDim || gotVec.Float32[idx] != float32(idx+1) {
			fv.Close()
			t.Fatalf("vector %d mismatch after multi-chunk swap: ok=%v dim=%d err=%v", idx, ok, gotVec.Dim, err)
		}
	}
	fv.Close()

	pPost, _ := PrepareRemember(RememberInput{Concept: "post-swap", Content: "incremental after physical swap"}, clock)
	cPost, err := leader.Submit(ctx, full, pPost)
	if err != nil {
		t.Fatal(err)
	}
	postID := cPost.Result.(RememberResult).ID
	lMeta, _ := leader.ReplicationMeta()
	postEntry, ok, err := leader.ReplicationEntry(lMeta.HeadSeq)
	if err != nil || !ok {
		t.Fatalf("missing post-swap entry: %v %v", ok, err)
	}
	if _, err := follower.Apply(ctx, peer, postEntry); err != nil {
		t.Fatalf("Apply after physical dataset swap failed: %v", err)
	}
	fv2, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := fv2.Memories().GetHeader(postID); err != nil || !ok {
		fv2.Close()
		t.Fatalf("post-swap applied memory missing: ok=%v err=%v", ok, err)
	}
	fv2.Close()

	orphanDS := NewULIDAt(clock.NowUnixNano() + 777)
	orphanScope := prefix.Scope{DatasetID: orphanDS, VaultID: vcRes.VaultID, IncarnationID: vcRes.IncarnationID}
	orphanGlobalKey := prefix.GlobalVaultByNameKey(orphanDS, "orphan")
	orphanAuthKey := prefix.HeaderV2Key(orphanScope, NewULIDAt(clock.NowUnixNano()+778))
	orphanProofGenKey := prefix.ReplicationChainProofKey(999, 1)
	fMeta, _ := follower.ReplicationMeta()
	orphanFutureProofKey := prefix.ReplicationChainProofKey(fMeta.ProofGen, fMeta.HeadSeq+5)
	progressKey := prefix.ReplicationSnapshotProgressKey()

	for _, k := range [][]byte{orphanGlobalKey, orphanAuthKey, orphanProofGenKey, orphanFutureProofKey, progressKey} {
		if err := follower.db.Set(k, codec.EncodeMarker(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := follower.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(Options{
		Path:             "r3-p14-follower",
		FS:               followerFS,
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatalf("reopen after crash-orphan injection: %v", err)
	}
	defer reopened.Close()

	for _, k := range [][]byte{orphanGlobalKey, orphanAuthKey, orphanProofGenKey, orphanFutureProofKey, progressKey} {
		if _, closer, err := reopened.db.Get(k); err == nil {
			_ = closer.Close()
			t.Fatalf("Open failed to sweep crash-orphan key %x", k)
		}
	}
	rv, err := reopened.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := rv.Memories().GetHeader(postID); err != nil || !ok {
		rv.Close()
		t.Fatalf("active dataset lost after orphan sweep: ok=%v err=%v", ok, err)
	}
	rv.Close()
}

func TestR3_P2_1_FreezeOwnedInputsAndImmutableAdmission(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	tagsIn := []string{"init-tag"}
	kpsIn := []string{"init-kp"}
	vecIn := []float32{1, 0}
	createdAt := int64(123456789)
	vpIn := &lineage.ViewPolicy{CallerOwner: "owner-a"}
	space := (codec.SpaceSpec{Provider: "local", Model: "m", Dim: 2}).SpaceID()
	pReg, _ := PrepareRegisterSpace(codec.SpaceSpec{Provider: "local", Model: "m", Dim: 2})
	if _, err := env.store.Submit(ctx, env.full, pReg); err != nil {
		t.Fatal(err)
	}

	pRem, err := PrepareRemember(RememberInput{
		Concept:     "freeze-test",
		Content:     "immutable body",
		Tags:        tagsIn,
		KeyPoints:   kpsIn,
		CreatedAtNs: &createdAt,
		SpaceID:     space,
		Embedding:   vecIn,
		ViewPolicy:  vpIn,
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	tagsIn[0] = strings.Repeat("T", 17*1024*1024)
	kpsIn[0] = strings.Repeat("K", 17*1024*1024)
	vecIn[0] = 99
	createdAt = 999999999
	vpIn.CallerOwner = "mutated-owner"

	cRem, err := env.store.Submit(ctx, env.full, pRem)
	if err != nil {
		t.Fatalf("Submit after mutating caller inputs failed: %v", err)
	}
	id := cRem.Result.(RememberResult).ID

	summaryVar := "a"
	typeLabelVar := "t"
	eTags := []string{"orig-tag"}
	eKPs := []string{"orig-kp"}
	eEnts := []InlineEntityInput{{Name: "alice", EntityType: "person", Confidence: 0.9}}
	eRels := []InlineRelationshipInput{{From: "alice", Predicate: "knows", To: "bob", Confidence: 0.8}}

	pEnrich, err := PrepareApplyEnrichment(EnrichmentInput{
		ID:            id,
		Stage:         1,
		Summary:       &summaryVar,
		TypeLabel:     &typeLabelVar,
		Tags:          eTags,
		HasTags:       true,
		KeyPoints:     eKPs,
		HasKeyPoints:  true,
		Entities:      eEnts,
		Relationships: eRels,
	})
	if err != nil {
		t.Fatal(err)
	}
	origEst := pEnrich.estimatedBytes()
	if origEst > 4096 {
		t.Fatalf("unexpectedly large initial estBytes: %d", origEst)
	}

	summaryVar = strings.Repeat("Z", 17*1024*1024)
	typeLabelVar = strings.Repeat("Y", 17*1024*1024)
	eTags[0] = "mutated-tag"
	eKPs[0] = "mutated-kp"
	eEnts[0].Name = "mallory"
	eRels[0].To = "mallory"

	if pEnrich.estimatedBytes() != origEst {
		t.Fatalf("estimatedBytes mutated after Prepare: got %d want %d", pEnrich.estimatedBytes(), origEst)
	}
	if _, err := env.store.Submit(ctx, env.full, pEnrich); err != nil {
		t.Fatalf("Submit frozen enrichment after mutating caller vars failed: %v", err)
	}

	v, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	hdr, ok, err := v.Memories().GetHeader(id)
	if err != nil || !ok {
		t.Fatalf("GetHeader: ok=%v err=%v", ok, err)
	}
	if hdr.Summary != "a" || hdr.TypeLabel != "t" {
		t.Fatalf("mutated caller pointer leaked into stored header: summaryLen=%d typeLabelLen=%d", len(hdr.Summary), len(hdr.TypeLabel))
	}
	if len(hdr.Tags) != 1 || hdr.Tags[0] != "orig-tag" || len(hdr.KeyPoints) != 1 || hdr.KeyPoints[0] != "orig-kp" {
		t.Fatalf("mutated caller slices leaked: tags=%v kps=%v", hdr.Tags, hdr.KeyPoints)
	}
	if hdr.CreatedAtNs != 123456789 {
		t.Fatalf("mutated CreatedAtNs pointer leaked: %d", hdr.CreatedAtNs)
	}
	vec, ok, err := v.Vectors().GetVector(space, id)
	if err != nil || !ok || vec.Float32[0] != 1 {
		t.Fatalf("mutated embedding slice leaked: %+v", vec)
	}
	if _, ok, err := v.Entities().GetEntity("mallory"); err != nil || ok {
		t.Fatalf("mutated entity leaked into store")
	}
	rels, err := v.Entities().ListRelationships(id)
	if err != nil || len(rels) != 1 || rels[0].To != "bob" {
		t.Fatalf("mutated relationship leaked: %+v (%v)", rels, err)
	}

	if _, err := env.store.Submit(ctx, env.full, &PreparedRemember{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("unprepared zero-value PreparedRemember must fail ErrInvalidRequest, got %v", err)
	}
}

func TestR3_P2_2_LongHistory200kProofsStagedSnapshot(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r3-p22", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("longhist", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	pm, _ := PrepareRemember(RememberInput{Concept: "long-history", Content: "payload under 200k proofs"}, clock)
	cm, err := leader.Submit(ctx, full, pm)
	if err != nil {
		t.Fatal(err)
	}
	memID := cm.Result.(RememberResult).ID

	baseSnap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows := readSnapshotRows(t, baseSnap)
	_ = baseSnap.Close()

	const totalProofs uint64 = 200000
	kvHasher := sha256.New()
	var totalRowBytes uint64
	for _, kv := range rows {
		writeKVToHash(kvHasher, kv.Key, kv.Value)
		totalRowBytes += uint64(len(kv.Key)) + uint64(len(kv.Value))
	}
	var kvSum [32]byte
	kvHasher.Sum(kvSum[:0])

	proofHasher := sha256.New()
	var pBuf [snapshotProofFixedBytes]byte
	var digest1, digestMid, digestLast [32]byte
	gen := &syntheticProofIterator{historyID: historyID, total: totalProofs}
	for {
		p, ok, err := gen.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		encodeFixedProof(&pBuf, p)
		proofHasher.Write(pBuf[:])
		switch p.Seq {
		case 1:
			digest1 = p.EntryDigest
		case 100000:
			digestMid = p.EntryDigest
		case totalProofs:
			digestLast = p.EntryDigest
		}
	}
	var proofsSum [32]byte
	proofHasher.Sum(proofsSum[:0])

	pos := ReplicationPosition{Seq: totalProofs, Digest: digestLast}
	manifest := SnapshotManifest{
		DatasetID:     datasetID,
		HistoryID:     historyID,
		Term:          1,
		LeaderID:      "node-1",
		Position:      pos,
		EntryCount:    uint64(len(rows)),
		TotalBytes:    totalRowBytes,
		ProofCount:    totalProofs,
		ContentDigest: computeSnapshotContentDigest(datasetID, historyID, pos, uint64(len(rows)), totalRowBytes, kvSum),
		ProofsDigest:  computeSnapshotProofsDigest(datasetID, historyID, pos, totalProofs, proofsSum),
	}
	manifest.ManifestDigest = manifest.ComputeManifestDigest()
	manifest.ManifestMAC, err = auth.SignManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}

	stagedSnap, err := StageSnapshot(
		ctx,
		manifest,
		NewSliceSnapshotIterator(rows),
		&syntheticProofIterator{historyID: historyID, total: totalProofs},
		auth,
		vfs.NewMem(),
		"snap-200k",
	)
	if err != nil {
		t.Fatalf("StageSnapshot 200k proofs: %v", err)
	}
	defer stagedSnap.Close()

	if handleBytes := estimateSnapshotHandleBytes(stagedSnap); handleBytes >= 4096 {
		t.Fatalf("200k-proof snapshot handle bytes (%d) must stay O(1) (<4096)", handleBytes)
	}

	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := follower.InstallSnapshot(ctx, peer, stagedSnap); err != nil {
		t.Fatalf("InstallSnapshot 200k proofs failed: %v", err)
	}

	fMeta, err := follower.ReplicationMeta()
	if err != nil || fMeta.HeadSeq != totalProofs || fMeta.HeadDigest != digestLast {
		t.Fatalf("follower meta mismatch after 200k snapshot: %+v (%v)", fMeta, err)
	}
	for seq, want := range map[uint64][32]byte{1: digest1, 100000: digestMid, totalProofs: digestLast} {
		got, ok, err := follower.lookupRetainedDigest(seq)
		if err != nil || !ok || got != want {
			t.Fatalf("retained proof seq %d mismatch: ok=%v err=%v", seq, ok, err)
		}
	}

	fv, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := fv.Memories().GetHeader(memID); err != nil || !ok {
		fv.Close()
		t.Fatalf("memory missing after 200k-proof install: ok=%v err=%v", ok, err)
	}
	fv.Close()

	reExport, err := follower.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("follower ExportSnapshot 200k proofs: %v", err)
	}
	defer reExport.Close()
	if reExport.Manifest().ProofCount != totalProofs || reExport.Manifest().ProofsDigest != manifest.ProofsDigest {
		t.Fatalf("re-exported 200k proofs digest/count mismatch: got count=%d", reExport.Manifest().ProofCount)
	}
}

func TestR3_P2_3_CrossRouteClaimInvalidation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	pm, _ := PrepareRemember(RememberInput{Concept: "enrichment-target", Content: "body", Tags: []string{"initial"}}, env.clock)
	cm, err := env.store.Submit(ctx, env.full, pm)
	if err != nil {
		t.Fatal(err)
	}
	id := cm.Result.(RememberResult).ID
	rev1 := uint64(1)
	spaceA := (codec.SpaceSpec{Provider: "p", Model: "space-a", Dim: 2}).SpaceID()
	spaceB := (codec.SpaceSpec{Provider: "p", Model: "space-b", Dim: 2}).SpaceID()
	spaceC := (codec.SpaceSpec{Provider: "p", Model: "space-c", Dim: 2}).SpaceID()

	claimTags, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            2,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "worker-classify",
		ProviderGen:      1,
	})
	if _, err := env.store.Submit(ctx, env.full, claimTags); err != nil {
		t.Fatal(err)
	}
	claimSum, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            1,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "worker-summary",
		ProviderGen:      1,
	})
	if _, err := env.store.Submit(ctx, env.full, claimSum); err != nil {
		t.Fatal(err)
	}

	pUpdTags, _ := PrepareUpdateTags(id, []string{"user-tag"})
	if _, err := env.store.Submit(ctx, env.full, pUpdTags); err != nil {
		t.Fatal(err)
	}

	pStaleTags, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            2,
		SpaceID:          spaceA,
		IsWorker:         true,
		ClaimToken:       "worker-classify",
		ExpectedInputRev: &rev1,
		ProviderGen:      1,
		HasTags:          true,
		Tags:             []string{"stale-worker-tag"},
	})
	if _, err := env.store.Submit(ctx, env.full, pStaleTags); !errors.Is(err, ErrConflict) {
		t.Fatalf("worker HasTags after UpdateTags must fail ErrConflict, got %v", err)
	}

	workerSum := "disjoint-worker-summary"
	pDisjointSum, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            1,
		SpaceID:          spaceA,
		IsWorker:         true,
		ClaimToken:       "worker-summary",
		ExpectedInputRev: &rev1,
		ProviderGen:      1,
		Summary:          &workerSum,
	})
	if _, err := env.store.Submit(ctx, env.full, pDisjointSum); err != nil {
		t.Fatalf("disjoint summary worker after UpdateTags must still succeed: %v", err)
	}

	claimSpaceA, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            1,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "tok-space-a",
		ProviderGen:      2,
	})
	if _, err := env.store.Submit(ctx, env.full, claimSpaceA); err != nil {
		t.Fatal(err)
	}
	claimStage3, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            3,
		SpaceID:          spaceC,
		ExpectedInputRev: &rev1,
		ClaimToken:       "tok-stage-3",
		ProviderGen:      2,
	})
	if _, err := env.store.Submit(ctx, env.full, claimStage3); err != nil {
		t.Fatal(err)
	}

	manualSum := "manual-summary-space-b"
	pManualB, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:       id,
		Stage:    1,
		SpaceID:  spaceB,
		IsWorker: false,
		Summary:  &manualSum,
	})
	if _, err := env.store.Submit(ctx, env.full, pManualB); err != nil {
		t.Fatal(err)
	}

	staleA := "stale-space-a-summary"
	pStaleA, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            1,
		SpaceID:          spaceA,
		IsWorker:         true,
		ClaimToken:       "tok-space-a",
		ExpectedInputRev: &rev1,
		ProviderGen:      2,
		Summary:          &staleA,
	})
	if _, err := env.store.Submit(ctx, env.full, pStaleA); !errors.Is(err, ErrConflict) {
		t.Fatalf("same-stage worker in space A after manual edit in space B must fail ErrConflict, got %v", err)
	}

	staleC := "stale-stage-3-summary"
	pStaleC, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            3,
		SpaceID:          spaceC,
		IsWorker:         true,
		ClaimToken:       "tok-stage-3",
		ExpectedInputRev: &rev1,
		ProviderGen:      2,
		Summary:          &staleC,
	})
	if _, err := env.store.Submit(ctx, env.full, pStaleC); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-stage worker writing shared Summary after manual Summary edit must fail ErrConflict, got %v", err)
	}

	v, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	hdr, ok, err := v.Memories().GetHeader(id)
	if err != nil || !ok {
		t.Fatalf("GetHeader: ok=%v err=%v", ok, err)
	}
	if len(hdr.Tags) != 1 || hdr.Tags[0] != "user-tag" {
		t.Fatalf("user tags overwritten: %v", hdr.Tags)
	}
	if hdr.Summary != "manual-summary-space-b" {
		t.Fatalf("manual summary overwritten: %q", hdr.Summary)
	}
}

func TestR3_P2_4_LeaderFollowerFrameAdmissionParity(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r3-p24", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("tags-parity", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	metaBefore, _ := leader.ReplicationMeta()
	tags95k := makeDotHyphenTags(95000)
	probeHdr, err := codec.EncodeHeaderV2(&codec.HeaderV2{
		ID:      NewULIDAt(clock.NowUnixNano()),
		State:   codec.StateActive,
		Concept: "huge-tags",
		Tags:    tags95k,
	})
	if err != nil {
		t.Fatalf("EncodeHeaderV2 95k tags: %v", err)
	}
	if len(probeHdr)+66 >= codec.MaxSingleRowBytes {
		t.Fatalf("95k-tag header row (%d bytes) must remain below MaxSingleRowBytes (%d) to isolate single-command frame limit", len(probeHdr)+66, codec.MaxSingleRowBytes)
	}
	pHuge, err := PrepareRemember(RememberInput{
		Concept: "huge-tags",
		Content: "body",
		Tags:    tags95k,
	}, clock)
	if err != nil {
		t.Fatalf("PrepareRemember 95k tags: %v", err)
	}
	if _, err := leader.Submit(ctx, full, pHuge); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("leader must reject 95k-tag command exceeding follower Apply limit with ErrTooLarge, got %v", err)
	}
	metaAfter, _ := leader.ReplicationMeta()
	if metaAfter.HeadSeq != metaBefore.HeadSeq {
		t.Fatalf("rejected oversized command must not advance leader HeadSeq: before=%d after=%d", metaBefore.HeadSeq, metaAfter.HeadSeq)
	}

	pNormal, _ := PrepareRemember(RememberInput{Concept: "ok", Content: "healthy write"}, clock)
	if _, err := leader.Submit(ctx, full, pNormal); err != nil {
		t.Fatalf("leader healthy write after rejection failed: %v", err)
	}
	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	finalMeta, _ := leader.ReplicationMeta()
	for seq := uint64(1); seq <= finalMeta.HeadSeq; seq++ {
		e, ok, err := leader.ReplicationEntry(seq)
		if err != nil || !ok {
			t.Fatalf("leader entry %d: ok=%v err=%v", seq, ok, err)
		}
		if _, err := follower.Apply(ctx, peer, e); err != nil {
			t.Fatalf("default follower Apply(%d) failed: %v", seq, err)
		}
	}

	gateEntered := make(chan struct{})
	gateRelease := make(chan struct{})
	var gateOnce sync.Once
	groupLeader, err := Open(Options{
		Path:                "r3-p24-group-leader",
		FS:                  vfs.NewMem(),
		Clock:               clock,
		DatasetID:           datasetID,
		HistoryID:           historyID,
		SnapshotAuth:        auth,
		GroupCommitDelay:    5 * time.Millisecond,
		GroupCommitMaxReqs:  16,
		GroupCommitMaxBytes: 16 * 1024 * 1024,
		GrantVerifier: func(g policy.Grant, nowNs int64) error {
			if g.Principal() == "split-gate" {
				gateOnce.Do(func() { close(gateEntered) })
				<-gateRelease
			}
			return nil
		},
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer groupLeader.Close()
	groupFollower, err := Open(Options{
		Path:             "r3-p24-group-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer groupFollower.Close()

	vcG, err := groupLeader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcGRes := vcG.Result.(CreateVaultResult)
	fullG, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcGRes.VaultID, Incarnation: vcGRes.IncarnationID, OpClass: policy.OpMutate})
	gateGrant, _ := policy.IssueGrant(policy.GrantSpec{Principal: "split-gate", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcGRes.VaultID, Incarnation: vcGRes.IncarnationID, OpClass: policy.OpMutate})

	tags40k := makeDotHyphenTags(40000)
	preps := make([]*PreparedRemember, 3)
	for i := 0; i < 3; i++ {
		p, err := PrepareRemember(RememberInput{
			Concept: fmt.Sprintf("split-%d", i),
			Content: "group split",
			Tags:    tags40k,
		}, clock)
		if err != nil {
			t.Fatal(err)
		}
		preps[i] = p
	}
	pGate, err := PrepareRemember(RememberInput{Concept: "gate", Content: "hold writer"}, clock)
	if err != nil {
		t.Fatal(err)
	}

	gateDone := make(chan error, 1)
	go func() {
		_, err := groupLeader.Submit(ctx, gateGrant, pGate)
		gateDone <- err
	}()
	select {
	case <-gateEntered:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for writer gate")
	}

	var wg sync.WaitGroup
	commits := make([]Commit, 3)
	errs := make([]error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int, cmd *PreparedRemember) {
			defer wg.Done()
			commits[idx], errs[idx] = groupLeader.Submit(ctx, fullG, cmd)
		}(i, preps[i])
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		groupLeader.queue.mu.Lock()
		queued := groupLeader.queue.curEnvelopes
		groupLeader.queue.mu.Unlock()
		if queued == 3 {
			break
		}
		if time.Now().After(deadline) {
			close(gateRelease)
			t.Fatalf("timed out waiting for all 3 40k-tag writes to queue together; queued=%d", queued)
		}
		time.Sleep(time.Millisecond)
	}
	close(gateRelease)

	if err := <-gateDone; err != nil {
		t.Fatalf("gate write failed: %v", err)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("group split write %d failed: %v", i, err)
		}
	}
	gMeta, _ := groupLeader.ReplicationMeta()
	if gMeta.HeadSeq != 4 {
		t.Fatalf("expected exact 2+1 split across 2 replication entries (vault=1, gate=2, split=3,4), got HeadSeq=%d", gMeta.HeadSeq)
	}
	seqCounts := make(map[uint64]int)
	for _, c := range commits {
		seqCounts[c.Seq]++
	}
	if seqCounts[3] != 2 || seqCounts[4] != 1 {
		t.Fatalf("expected 2 writes grouped in seq 3 and 1 in seq 4, got seqCounts=%v", seqCounts)
	}
	for seq := uint64(1); seq <= gMeta.HeadSeq; seq++ {
		e, ok, err := groupLeader.ReplicationEntry(seq)
		if err != nil || !ok {
			t.Fatalf("groupLeader entry %d: ok=%v err=%v", seq, ok, err)
		}
		if _, err := groupFollower.Apply(ctx, peer, e); err != nil {
			t.Fatalf("default follower rejected split group entry %d: %v", seq, err)
		}
	}
}

func TestR3_P2_5_EntityAndRelationshipKeyPayloadParity(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r3-p25", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("ent-parity", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	e1, _, _ := leader.ReplicationEntry(1)
	if _, err := follower.Apply(ctx, peer, e1); err != nil {
		t.Fatal(err)
	}

	scope := prefix.Scope{DatasetID: datasetID, VaultID: vcRes.VaultID, IncarnationID: vcRes.IncarnationID}
	engramID := NewULIDAt(clock.NowUnixNano() + 20)
	targetID := NewULIDAt(clock.NowUnixNano() + 21)

	badEntVal, err := codec.EncodeEntityRecord(codec.EntityRecord{Name: "bob", EntityType: "person"})
	if err != nil {
		t.Fatal(err)
	}
	badEntKey := prefix.EntityKey(scope, "alice")

	badRelVal, err := codec.EncodeRelationshipRecord(codec.RelationshipRecord{From: "alice", Predicate: "owns", To: "house", Confidence: 1})
	if err != nil {
		t.Fatal(err)
	}
	badRelKey := prefix.RelationshipKey(scope, engramID, "alice", "owns", "car")

	badArchVal, err := codec.EncodeAssocEdge(codec.AssocEdge{RelType: codec.RelContradicts, Weight: 1})
	if err != nil {
		t.Fatal(err)
	}
	badArchKey := prefix.ArchiveAssocKey(scope, engramID, uint16(codec.RelSupports), targetID)
	badAPIKey := prefix.GlobalAPIKeyKey(datasetID, [32]byte{1})
	badAPIValue, err := codec.EncodeImportedFields(badAPIKey, []byte("NOT-VALID-JSON!!!"))
	if err != nil {
		t.Fatal(err)
	}

	baseSnap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseRows := readSnapshotRows(t, baseSnap)
	baseProofs := readSnapshotProofs(t, baseSnap)
	baseManifest := baseSnap.Manifest()
	_ = baseSnap.Close()

	cases := []struct {
		name string
		key  []byte
		val  []byte
	}{
		{name: "entity-name-mismatch", key: badEntKey, val: badEntVal},
		{name: "relationship-tuple-mismatch", key: badRelKey, val: badRelVal},
		{name: "archive-assoc-reltype-mismatch", key: badArchKey, val: badArchVal},
		{name: "invalid-imported-api-key", key: badAPIKey, val: badAPIValue},
	}

	for _, tc := range cases {
		entry := codec.ReplicationEntry{
			Seq:         2,
			Term:        1,
			HistoryID:   historyID,
			TimestampNs: clock.NowUnixNano(),
			PrevDigest:  e1.EntryDigest,
			Ops: []codec.ReplicationOp{{
				Kind:  codec.ReplOpSet,
				Key:   tc.key,
				Value: tc.val,
			}},
		}
		entry.EntryDigest = entry.ComputeEntryDigest()
		if _, err := follower.Apply(ctx, peer, entry); !errors.Is(err, codec.ErrMalformedPayload) {
			t.Fatalf("%s on Apply: expected ErrMalformedPayload, got %v", tc.name, err)
		}

		snapRows := append(append([]KV(nil), baseRows...), KV{Key: tc.key, Value: tc.val})
		sort.Slice(snapRows, func(i, j int) bool {
			return bytes.Compare(snapRows[i].Key, snapRows[j].Key) < 0
		})
		badManifest, err := buildTestSnapshotManifest(datasetID, historyID, baseManifest.Term, baseManifest.LeaderID, baseManifest.Position, baseProofs, snapRows, auth)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := StageSnapshot(ctx, badManifest, NewSliceSnapshotIterator(snapRows), NewSliceProofIterator(baseProofs), auth, vfs.NewMem(), tc.name); !errors.Is(err, codec.ErrMalformedPayload) {
			t.Fatalf("%s on StageSnapshot: expected ErrMalformedPayload, got %v", tc.name, err)
		}
	}
}
