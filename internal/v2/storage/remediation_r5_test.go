package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func TestR5_P1_1_RoleDemotionRootPinsAuthorityImmutably(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock := policy.NewManualClock(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	leaderA, err := Open(Options{
		Path:             "r5-p11-leader-a",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "node-a",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leaderA.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("demote-race", clock)
	vc, err := leaderA.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	snapPrefix, err := leaderA.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapPrefix.Close()
	mPrefix := snapPrefix.Manifest()

	id2 := NewULIDAt(clock.NowUnixNano() + 10)
	id3 := NewULIDAt(clock.NowUnixNano() + 11)
	p2A, _ := PrepareRemember(RememberInput{ID: id2, Concept: "a2", Content: "discarded-branch-a-2"}, clock)
	if _, err := leaderA.Submit(ctx, full, p2A); err != nil {
		t.Fatal(err)
	}
	p3A, _ := PrepareRemember(RememberInput{ID: id3, Concept: "a3", Content: "discarded-branch-a-3"}, clock)
	if _, err := leaderA.Submit(ctx, full, p3A); err != nil {
		t.Fatal(err)
	}

	leaderB, err := Open(Options{
		Path:             "r5-p11-leader-b",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-a",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leaderB.Close()

	peerA, _ := policy.IssuePeerGrant("node-a", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := leaderB.InstallSnapshot(ctx, peerA, snapPrefix); err != nil {
		t.Fatal(err)
	}
	if err := leaderB.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "node-b",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     mPrefix.Position.Seq,
		ProvenHeadDigest:  mPrefix.Position.Digest,
	}); err != nil {
		t.Fatal(err)
	}
	p2B, _ := PrepareRemember(RememberInput{ID: id2, Concept: "b2", Content: "authoritative-branch-b-2"}, clock)
	if _, err := leaderB.Submit(ctx, full, p2B); err != nil {
		t.Fatal(err)
	}

	follower, err := Open(Options{
		Path:             "r5-p11-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-a",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()
	if err := follower.InstallSnapshot(ctx, peerA, snapPrefix); err != nil {
		t.Fatal(err)
	}
	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "node-b",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	afterPubEntered := make(chan struct{})
	releaseAfterPub := make(chan struct{})
	var hookOnce sync.Once
	leaderA.onAfterRoleRootPublish = func() {
		hookOnce.Do(func() {
			close(afterPubEntered)
			<-releaseAfterPub
		})
	}

	demoteErrCh := make(chan error, 1)
	go func() {
		demoteErrCh <- leaderA.UpdateRole(ctx, RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-b",
			Term:              2,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		})
	}()

	select {
	case <-afterPubEntered:
	case <-time.After(5 * time.Second):
		close(releaseAfterPub)
		t.Fatalf("timed out waiting for demotion root publication hook")
	}

	midSnap, err := leaderA.ExportSnapshot(ctx)
	close(releaseAfterPub)
	if demoteErr := <-demoteErrCh; demoteErr != nil {
		if midSnap != nil {
			_ = midSnap.Close()
		}
		t.Fatalf("UpdateRole demotion failed: %v", demoteErr)
	}
	leaderA.onAfterRoleRootPublish = nil
	if err != nil {
		t.Fatalf("ExportSnapshot during demotion failed: %v", err)
	}
	defer midSnap.Close()

	midM := midSnap.Manifest()
	if midM.Position.Seq != 3 {
		t.Fatalf("expected exported seq 3, got %d", midM.Position.Seq)
	}
	if midM.Term != 1 || midM.LeaderID != "" {
		t.Fatalf("demoting leader signed discarded branch under new leader authority: term=%d leader=%q", midM.Term, midM.LeaderID)
	}

	peerB, _ := policy.IssuePeerGrant("node-b", 2, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := follower.InstallSnapshot(ctx, peerB, midSnap); !errors.Is(err, ErrNotLeader) || !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("follower must reject mid-demotion snapshot under B/2 grant, got %v", err)
	}
	e2B, ok, err := leaderB.ReplicationEntry(2)
	if err != nil || !ok {
		t.Fatalf("leaderB entry 2: ok=%v err=%v", ok, err)
	}
	if _, err := follower.Apply(ctx, peerB, e2B); err != nil {
		t.Fatalf("follower must apply B's genuine entry 2 cleanly after rejecting mid-demotion snapshot: %v", err)
	}

	attestedNode, err := Open(Options{
		Path:             "r5-p11-no-meta-demote",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-a",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer attestedNode.Close()

	if err := attestedNode.InstallSnapshot(ctx, peerA, snapPrefix); err != nil {
		t.Fatal(err)
	}
	if err := attestedNode.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "node-c",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     mPrefix.Position.Seq,
		ProvenHeadDigest:  mPrefix.Position.Digest,
	}); err != nil {
		t.Fatal(err)
	}
	whileLeaderSnap, err := attestedNode.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m := whileLeaderSnap.Manifest(); m.Term != 2 || m.LeaderID != "node-c" {
		_ = whileLeaderSnap.Close()
		t.Fatalf("attested term-2 leader should certify proven term-1 head under term 2, got term=%d leader=%q", m.Term, m.LeaderID)
	}
	_ = whileLeaderSnap.Close()

	if err := attestedNode.UpdateRole(ctx, RoleFence{
		Role:      RoleUnknown,
		HistoryID: historyID,
	}); err != nil {
		t.Fatal(err)
	}
	afterUnknownSnap, err := attestedNode.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer afterUnknownSnap.Close()
	if m := afterUnknownSnap.Manifest(); m.Term != 1 || m.LeaderID != "" {
		t.Fatalf("demotion to RoleUnknown without meta change must revoke leader root certification: got term=%d leader=%q", m.Term, m.LeaderID)
	}
}

func TestR5_P1_2_And_P2_3_WrappedDiskFSStagingAndExport(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock := policy.NewManualClock(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	healthFS, healthCloser := vfs.WithDiskHealthChecks(vfs.Default, time.Second, nil)
	defer healthCloser.Close()

	dbDir := filepath.Join(t.TempDir(), "db-health-fs")
	st, err := Open(Options{
		Path:             dbDir,
		FS:               healthFS,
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

	if st.memStagingFS {
		t.Fatalf("wrapped disk FS must default to private disk staging, not in-memory staging")
	}

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("wrapped-disk", clock)
	vc, err := st.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	pm, _ := PrepareRemember(RememberInput{Concept: "disk-wrap", Content: "payload on wrapped disk fs"}, clock)
	if _, err := st.Submit(ctx, full, pm); err != nil {
		t.Fatal(err)
	}

	snap, err := st.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.fs != nil || snap.stageDir == "" || filepath.Dir(snap.path) != snap.stageDir {
		_ = snap.Close()
		t.Fatalf("expected private OS disk staging for wrapped disk FS, got fs=%v stageDir=%q path=%q", snap.fs, snap.stageDir, snap.path)
	}
	dirInfo, err := os.Stat(snap.stageDir)
	if err != nil || dirInfo.Mode().Perm() != 0700 {
		_ = snap.Close()
		t.Fatalf("expected 0700 OS stageDir, err=%v mode=%v", err, dirInfo)
	}
	fileInfo, err := os.Stat(snap.path)
	if err != nil || fileInfo.Mode().Perm() != 0600 {
		_ = snap.Close()
		t.Fatalf("expected 0600 OS stageFile, err=%v mode=%v", err, fileInfo)
	}
	rows := readSnapshotRows(t, snap)
	proofs := readSnapshotProofs(t, snap)
	manifest := snap.Manifest()
	stageDir := snap.stageDir
	if err := snap.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("Close did not remove private stageDir %q: err=%v", stageDir, err)
	}

	baseDir := t.TempDir()
	existingFile := filepath.Join(baseDir, "precious.dat")
	wantContent := []byte("do-not-delete-on-wrapped-disk-fs")
	if err := os.WriteFile(existingFile, wantContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existingFile, 0644); err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(baseDir, "real-dir")
	if err := os.Mkdir(realDir, 0755); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{existingFile, realDir, ""} {
		if _, err := StageSnapshot(ctx, manifest, NewSliceSnapshotIterator(rows), NewSliceProofIterator(proofs), auth, healthFS, target); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("StageSnapshot with wrapped disk FS on %q must return ErrInvalidRequest, got %v", target, err)
		}
	}
	gotContent, err := os.ReadFile(existingFile)
	if err != nil || string(gotContent) != string(wantContent) {
		t.Fatalf("wrapped disk FS StageSnapshot modified/deleted existing file: content=%q err=%v", string(gotContent), err)
	}
	fi, err := os.Stat(existingFile)
	if err != nil || fi.Mode().Perm() != 0644 {
		t.Fatalf("existing file permissions altered: err=%v mode=%v", err, fi)
	}
	if entries, err := os.ReadDir(realDir); err != nil || len(entries) != 0 {
		t.Fatalf("wrapped disk FS StageSnapshot polluted realDir: entries=%v err=%v", entries, err)
	}

	callerMem := vfs.NewMem()
	wf, err := callerMem.Create("caller-precious")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = wf.Write([]byte("caller-mem-data"))
	_ = wf.Close()
	memStaged, err := StageSnapshot(ctx, manifest, NewSliceSnapshotIterator(rows), NewSliceProofIterator(proofs), auth, callerMem, "caller-precious")
	if err != nil {
		t.Fatalf("StageSnapshot with MemFS failed: %v", err)
	}
	if memStaged.fs == callerMem {
		_ = memStaged.Close()
		t.Fatalf("StageSnapshot with MemFS must own a fresh private MemFS, not reuse caller MemFS")
	}
	if err := memStaged.Close(); err != nil {
		t.Fatal(err)
	}
	rf, err := callerMem.Open("caller-precious")
	if err != nil {
		t.Fatalf("StageSnapshot or Close removed caller MemFS file: %v", err)
	}
	var buf [32]byte
	n, _ := rf.Read(buf[:])
	_ = rf.Close()
	if string(buf[:n]) != "caller-mem-data" {
		t.Fatalf("caller MemFS file overwritten: got %q", string(buf[:n]))
	}

	optInMemDir := filepath.Join(t.TempDir(), "db-health-optin-mem")
	stMem, err := Open(Options{
		Path:             optInMemDir,
		FS:               healthFS,
		InMemoryStaging:  true,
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
	defer stMem.Close()
	if !stMem.memStagingFS {
		t.Fatalf("Options{InMemoryStaging: true} must select in-memory staging")
	}
	memExport, err := stMem.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer memExport.Close()
	if memExport.fs == nil {
		t.Fatalf("InMemoryStaging=true export must stage on private MemFS, not OS disk")
	}
}

func TestR5_P2_1_DerivedStateAndHardDeleteFenceSnapshotIntegrity(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r5-p21", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("derived-integrity", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	p1, _ := PrepareRemember(RememberInput{Concept: "live-1", Content: "first memory"}, clock)
	c1, err := leader.Submit(ctx, full, p1)
	if err != nil {
		t.Fatal(err)
	}
	_ = c1
	p2, _ := PrepareRemember(RememberInput{Concept: "retired-2", Content: "second memory"}, clock)
	c2, err := leader.Submit(ctx, full, p2)
	if err != nil {
		t.Fatal(err)
	}
	id2 := c2.Result.(RememberResult).ID
	pSoft2, _ := PrepareSoftDelete(id2, nil)
	if _, err := leader.Submit(ctx, full, pSoft2); err != nil {
		t.Fatal(err)
	}

	snap2, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap2.Close()
	m2 := snap2.Manifest()
	rows2 := readSnapshotRows(t, snap2)
	proofs2 := readSnapshotProofs(t, snap2)

	var omitRetiredBmp []KV
	var wrongRetiredBit []KV
	var wrongDenseOrdVal []KV
	var wrongStateIdxID []KV
	ordCorrupted := false
	stateCorrupted := false
	orphanID := NewULIDAt(clock.NowUnixNano() + 777)

	for _, kv := range rows2 {
		isBmp := kv.Key[0] == prefix.VaultDerivedIndex && len(kv.Key) >= 50 && kv.Key[49] == prefix.KindIdxRetiredBitmapPage
		if !isBmp {
			omitRetiredBmp = append(omitRetiredBmp, kv)
		}
		if isBmp {
			var wrongPage codec.RetiredBitmapPage
			wrongPage.Set(0)
			encWrong, err := codec.EncodeRetiredBitmapPage(wrongPage)
			if err != nil {
				t.Fatal(err)
			}
			wrongRetiredBit = append(wrongRetiredBit, KV{Key: kv.Key, Value: encWrong})
		} else {
			wrongRetiredBit = append(wrongRetiredBit, kv)
		}

		isDenseOrd := kv.Key[0] == prefix.VaultDerivedIndex && len(kv.Key) >= 50 && kv.Key[49] == prefix.KindIdxDenseOrdinal
		if isDenseOrd && !ordCorrupted {
			ordCorrupted = true
			origOrd, err := codec.DecodeDenseOrdinal(kv.Value)
			if err != nil {
				t.Fatal(err)
			}
			encWrongOrd, err := codec.EncodeDenseOrdinal(origOrd ^ 1)
			if err != nil {
				t.Fatal(err)
			}
			wrongDenseOrdVal = append(wrongDenseOrdVal, KV{Key: kv.Key, Value: encWrongOrd})
		} else {
			wrongDenseOrdVal = append(wrongDenseOrdVal, kv)
		}

		isStateIdx := kv.Key[0] == prefix.VaultDerivedIndex && len(kv.Key) >= 50 && kv.Key[49] == prefix.KindIdxState
		if isStateIdx && !stateCorrupted {
			stateCorrupted = true
			kCopy := append([]byte(nil), kv.Key...)
			copy(kCopy[51:67], orphanID[:])
			wrongStateIdxID = append(wrongStateIdxID, KV{Key: kCopy, Value: kv.Value})
		} else {
			wrongStateIdxID = append(wrongStateIdxID, kv)
		}
	}

	checkRejected := func(name string, mBase SnapshotManifest, proofs []codec.ReplicationChainProof, rawRows []KV) {
		t.Helper()
		sortedRows := append([]KV(nil), rawRows...)
		sort.Slice(sortedRows, func(i, j int) bool {
			return bytes.Compare(sortedRows[i].Key, sortedRows[j].Key) < 0
		})
		for i := 1; i < len(sortedRows); i++ {
			if bytes.Compare(sortedRows[i-1].Key, sortedRows[i].Key) >= 0 {
				t.Fatalf("%s: expected strictly sorted unique keys at %d", name, i)
			}
		}
		m, err := buildTestSnapshotManifest(datasetID, historyID, mBase.Term, mBase.LeaderID, mBase.Position, proofs, sortedRows, auth)
		if err != nil {
			t.Fatalf("%s build manifest: %v", name, err)
		}
		if _, err := StageSnapshot(ctx, m, NewSliceSnapshotIterator(sortedRows), NewSliceProofIterator(proofs), auth, vfs.NewMem(), name); !errors.Is(err, ErrReplicationDigest) {
			t.Fatalf("%s: expected ErrReplicationDigest, got %v", name, err)
		}
	}

	checkRejected("omit-retired-bitmap-page", m2, proofs2, omitRetiredBmp)
	checkRejected("wrong-retired-bitmap-ordinal", m2, proofs2, wrongRetiredBit)
	checkRejected("wrong-dense-ordinal-value", m2, proofs2, wrongDenseOrdVal)
	checkRejected("mismatched-state-idx-id", m2, proofs2, wrongStateIdxID)

	pvHD, _ := PrepareCreateVault("zero-hdr-hard-delete", clock)
	vcHD, err := leader.Submit(ctx, admin, pvHD)
	if err != nil {
		t.Fatal(err)
	}
	vcHDRes := vcHD.Result.(CreateVaultResult)
	fullHD, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcHDRes.VaultID, Incarnation: vcHDRes.IncarnationID, OpClass: policy.OpMutate})

	hdID := NewULIDAt(clock.NowUnixNano() + 200)
	pHDCreate, _ := PrepareRemember(RememberInput{ID: hdID, Concept: "ephemeral", Content: "to be hard deleted"}, clock)
	if _, err := leader.Submit(ctx, fullHD, pHDCreate); err != nil {
		t.Fatal(err)
	}
	pHDDel, _ := PrepareHardDelete(hdID)
	if _, err := leader.Submit(ctx, fullHD, pHDDel); err != nil {
		t.Fatal(err)
	}

	snapHD, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapHD.Close()
	mHD := snapHD.Manifest()
	rowsHD := readSnapshotRows(t, snapHD)
	proofsHD := readSnapshotProofs(t, snapHD)

	var omitHardDeleteFence []KV
	fenceRemoved := false
	for _, kv := range rowsHD {
		if kv.Key[0] == prefix.VaultAuthoritative && len(kv.Key) >= 50 && kv.Key[49] == prefix.KindAuthHardDeleteFence {
			fenceRemoved = true
			continue
		}
		omitHardDeleteFence = append(omitHardDeleteFence, kv)
	}
	if !fenceRemoved {
		t.Fatalf("expected HardDeleteFence row in exported snapshot")
	}
	checkRejected("zero-header-vault-omitting-hard-delete-fence", mHD, proofsHD, omitHardDeleteFence)

	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := follower.InstallSnapshot(ctx, peer, snapHD); err != nil {
		t.Fatalf("valid snapshot including HardDeleteFence failed to install: %v", err)
	}
	vHD, err := follower.Pin(ctx, fullHD)
	if err != nil {
		t.Fatal(err)
	}
	if fenced, err := vHD.Memories().IsHardDeleted(hdID); err != nil || !fenced {
		vHD.Close()
		t.Fatalf("installed snapshot lost HardDeleteFence for %x: fenced=%v err=%v", hdID, fenced, err)
	}
	vHD.Close()
}

func TestR5_P2_2_RetiringClaimPreservesLastAppliedDigestState(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	pm, _ := PrepareRemember(RememberInput{Concept: "digest-fence", Content: "body"}, env.clock)
	cm, err := env.store.Submit(ctx, env.full, pm)
	if err != nil {
		t.Fatal(err)
	}
	id := cm.Result.(RememberResult).ID
	rev1 := uint64(1)
	spaceA := sha256.Sum256([]byte("space-a"))
	spaceB := sha256.Sum256([]byte("space-b"))

	claimT1, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            1,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "T1",
		ProviderGen:      1,
	})
	if _, err := env.store.Submit(ctx, env.full, claimT1); err != nil {
		t.Fatal(err)
	}

	env.clock.Advance(5 * time.Second)
	t1Sum := "applied-by-T1"
	applyT1, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            1,
		SpaceID:          spaceA,
		IsWorker:         true,
		ClaimToken:       "T1",
		ExpectedInputRev: &rev1,
		ProviderGen:      1,
		Summary:          &t1Sum,
	})
	if _, err := env.store.Submit(ctx, env.full, applyT1); err != nil {
		t.Fatal(err)
	}

	vBefore, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	dsBefore, ok, err := vBefore.Memories().GetDigestState(id, 1, spaceA)
	vBefore.Close()
	if err != nil || !ok {
		t.Fatalf("expected applied T1 DigestState: ok=%v err=%v", ok, err)
	}
	if dsBefore.ProviderGen != 1 || dsBefore.ClaimToken != "T1" || dsBefore.StageRev != 1 {
		t.Fatalf("unexpected T1 DigestState: %+v", dsBefore)
	}

	env.clock.Advance(10 * time.Second)
	claimT2, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            1,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "T2",
		ProviderGen:      2,
	})
	if _, err := env.store.Submit(ctx, env.full, claimT2); err != nil {
		t.Fatal(err)
	}

	env.clock.Advance(10 * time.Second)
	manualBSum := "manual-update-space-b"
	manualB, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:       id,
		Stage:    1,
		SpaceID:  spaceB,
		IsWorker: false,
		Summary:  &manualBSum,
	})
	if _, err := env.store.Submit(ctx, env.full, manualB); err != nil {
		t.Fatal(err)
	}

	if _, err := env.store.Submit(ctx, env.full, claimT2); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaying retired claim T2 must fail ErrConflict, got %v", err)
	}
	if _, err := env.store.Submit(ctx, env.full, claimT1); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaying applied claim T1 must fail ErrConflict, got %v", err)
	}

	vAfter, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	dsAfter, ok, err := vAfter.Memories().GetDigestState(id, 1, spaceA)
	vAfter.Close()
	if err != nil || !ok {
		t.Fatalf("expected T1 DigestState to remain visible after retiring T2: ok=%v err=%v", ok, err)
	}
	if dsAfter != dsBefore {
		t.Fatalf("retiring unfinished T2 mutated visible DigestState for T1: before=%+v after=%+v", dsBefore, dsAfter)
	}

	claimT3, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            1,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "T3",
		ProviderGen:      3,
	})
	if _, err := env.store.Submit(ctx, env.full, claimT3); err != nil {
		t.Fatalf("higher-generation claim T3 after retired T2 should succeed, got %v", err)
	}
}

func TestR5_P2_4_CanceledBeginInstallBoundedQueueMemory(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r5-p24", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("bounded-begin", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	pm, _ := PrepareRemember(RememberInput{Concept: "m1", Content: "body"}, clock)
	if _, err := leader.Submit(ctx, full, pm); err != nil {
		t.Fatal(err)
	}

	snap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	m := snap.Manifest()
	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))

	writerPaused := make(chan struct{})
	releaseWriter := make(chan struct{})
	var pauseOnce sync.Once
	pauseDone := make(chan error, 1)
	go func() {
		pauseDone <- follower.UpdateRole(ctx, RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + 2*int64(time.Hour),
			LeaseCheck: func(int64) bool {
				pauseOnce.Do(func() {
					close(writerPaused)
					<-releaseWriter
				})
				return true
			},
		})
	}()

	select {
	case <-writerPaused:
	case <-time.After(5 * time.Second):
		close(releaseWriter)
		t.Fatalf("timed out waiting for writer pause")
	}

	const largeStrBytes = 15 * 1024 * 1024
	for i := 0; i < 5; i++ {
		opStr := fmt.Sprintf("op-%d-", i) + strings.Repeat("x", largeStrBytes)
		rec, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
			Operator:         opStr,
			HistoryID:        historyID,
			TargetDatasetID:  m.DatasetID,
			TargetSeq:        m.Position.Seq,
			TargetDigest:     m.Position.Digest,
			ContentDigest:    m.ContentDigest,
			ProofsDigest:     m.ProofsDigest,
			ManifestDigest:   m.ManifestDigest,
			AllowRollback:    true,
			ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
		})
		if err != nil {
			close(releaseWriter)
			t.Fatal(err)
		}
		follower.queue.mu.Lock()
		prevSys := len(follower.queue.systemQueue)
		follower.queue.mu.Unlock()

		callCtx, callCancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() {
			errCh <- follower.InstallRecoverySnapshot(callCtx, peer, rec, snap)
		}()

		deadline := time.Now().Add(5 * time.Second)
		for {
			follower.queue.mu.Lock()
			curSys := len(follower.queue.systemQueue)
			follower.queue.mu.Unlock()
			if curSys > prevSys {
				break
			}
			if time.Now().After(deadline) {
				callCancel()
				close(releaseWriter)
				t.Fatalf("timed out waiting for begin envelope %d", i)
			}
			time.Sleep(time.Millisecond)
		}
		callCancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			close(releaseWriter)
			t.Fatalf("recovery install %d expected context.Canceled, got %v", i, err)
		}
	}

	follower.queue.mu.Lock()
	curBytes := follower.queue.curBytes
	sysLen := len(follower.queue.systemQueue)
	var retainedOpBytes int
	for _, env := range follower.queue.systemQueue {
		if env.kind == envBeginSnapshotInstall {
			retainedOpBytes += len(env.recoveryGrant.Operator())
		}
	}
	follower.queue.mu.Unlock()

	if retainedOpBytes != 0 {
		close(releaseWriter)
		t.Fatalf("envBeginSnapshotInstall retained %d bytes of RecoveryGrant operator strings", retainedOpBytes)
	}
	maxExpected := int64(sysLen) * (int64(unsafe.Sizeof(writeEnvelope{})) + int64(len(peer.PeerID())))
	if curBytes > maxExpected || curBytes > follower.queue.maxBytes {
		close(releaseWriter)
		t.Fatalf("unexpected queue bytes for 5 canceled recovery begins: curBytes=%d maxExpected=%d queueMax=%d", curBytes, maxExpected, follower.queue.maxBytes)
	}

	var overloaded bool
	for i := 0; i < 5; i++ {
		bigPeerID := fmt.Sprintf("peer-%d-", i) + strings.Repeat("p", largeStrBytes)
		bigPeer, err := policy.IssuePeerGrant(bigPeerID, 1, historyID, clock.MonotonicNano()+int64(time.Hour))
		if err != nil {
			close(releaseWriter)
			t.Fatal(err)
		}
		recSmall, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
			Operator:         "op-small",
			HistoryID:        historyID,
			TargetDatasetID:  m.DatasetID,
			TargetSeq:        m.Position.Seq,
			TargetDigest:     m.Position.Digest,
			ContentDigest:    m.ContentDigest,
			ProofsDigest:     m.ProofsDigest,
			ManifestDigest:   m.ManifestDigest,
			AllowRollback:    true,
			ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
		})
		if err != nil {
			close(releaseWriter)
			t.Fatal(err)
		}
		follower.queue.mu.Lock()
		prevSys := len(follower.queue.systemQueue)
		follower.queue.mu.Unlock()

		callCtx, callCancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() {
			errCh <- follower.InstallRecoverySnapshot(callCtx, bigPeer, recSmall, snap)
		}()

		var doneEarly bool
		var gotErr error
		deadline := time.Now().Add(5 * time.Second)
		for {
			select {
			case gotErr = <-errCh:
				doneEarly = true
			default:
			}
			if doneEarly {
				break
			}
			follower.queue.mu.Lock()
			curSys := len(follower.queue.systemQueue)
			follower.queue.mu.Unlock()
			if curSys > prevSys {
				break
			}
			if time.Now().After(deadline) {
				callCancel()
				close(releaseWriter)
				t.Fatalf("timed out waiting for big-peer begin envelope %d", i)
			}
			time.Sleep(time.Millisecond)
		}
		callCancel()
		if !doneEarly {
			gotErr = <-errCh
		}
		follower.queue.mu.Lock()
		qBytes := follower.queue.curBytes
		qMax := follower.queue.maxBytes
		follower.queue.mu.Unlock()
		if qBytes > qMax+int64(20*unsafe.Sizeof(writeEnvelope{})) {
			close(releaseWriter)
			t.Fatalf("queue bytes exceeded QueueMaxBytes on big-peer begin %d: cur=%d max=%d", i, qBytes, qMax)
		}
		if errors.Is(gotErr, ErrOverloaded) {
			overloaded = true
			break
		}
		if !errors.Is(gotErr, context.Canceled) {
			close(releaseWriter)
			t.Fatalf("big-peer install %d unexpected error: %v", i, gotErr)
		}
	}
	if !overloaded {
		close(releaseWriter)
		t.Fatalf("expected 5x 15 MiB PeerID begins to hit ErrOverloaded within 64 MiB QueueMaxBytes")
	}

	close(releaseWriter)
	if err := <-pauseDone; err != nil {
		t.Fatalf("pause UpdateRole failed: %v", err)
	}
	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "node-1",
		Term:              1,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + 3*int64(time.Hour),
	}); err != nil {
		t.Fatalf("reset follower role after paused drain failed: %v", err)
	}
	if err := follower.InstallSnapshot(ctx, peer, snap); err != nil {
		t.Fatalf("clean InstallSnapshot after canceled begins failed: %v", err)
	}
}
