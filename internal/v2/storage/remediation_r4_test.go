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
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func TestR4_A_OrdinaryInstallRequiresCurrentLeaderAndTerm(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock := policy.NewManualClock(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	leaderA, err := Open(Options{
		Path:             "r4-a-leader-a",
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

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("branch-bind", clock)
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

	idX := NewULIDAt(clock.NowUnixNano() + 10)
	idY := NewULIDAt(clock.NowUnixNano() + 11)
	pXA, _ := PrepareRemember(RememberInput{ID: idX, Concept: "x", Content: "discarded-branch-A-x"}, clock)
	if _, err := leaderA.Submit(ctx, full, pXA); err != nil {
		t.Fatal(err)
	}
	pYA, _ := PrepareRemember(RememberInput{ID: idY, Concept: "y", Content: "discarded-branch-A-y"}, clock)
	if _, err := leaderA.Submit(ctx, full, pYA); err != nil {
		t.Fatal(err)
	}

	snapA3, err := leaderA.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapA3.Close()

	leaderB, err := Open(Options{
		Path:             "r4-a-leader-b",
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

	peerA, _ := policy.IssuePeerGrant("cortex-a", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := leaderB.InstallSnapshot(ctx, peerA, snapPrefix); err != nil {
		t.Fatalf("leaderB install prefix: %v", err)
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
		t.Fatalf("promote leaderB: %v", err)
	}
	pXB, _ := PrepareRemember(RememberInput{ID: idX, Concept: "x", Content: "authoritative-branch-B-x"}, clock)
	if _, err := leaderB.Submit(ctx, full, pXB); err != nil {
		t.Fatal(err)
	}
	pYB, _ := PrepareRemember(RememberInput{ID: idY, Concept: "y", Content: "authoritative-branch-B-y"}, clock)
	if _, err := leaderB.Submit(ctx, full, pYB); err != nil {
		t.Fatal(err)
	}

	follower, err := Open(Options{
		Path:             "r4-a-follower",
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

	if err := follower.InstallSnapshot(ctx, peerA, snapPrefix); err != nil {
		t.Fatalf("follower install prefix: %v", err)
	}
	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "cortex-b",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatalf("move follower to leaderB term 2: %v", err)
	}

	peerB, _ := policy.IssuePeerGrant("cortex-b", 2, historyID, clock.MonotonicNano()+int64(time.Hour))
	err = follower.InstallSnapshot(ctx, peerB, snapA3)
	if !errors.Is(err, ErrNotLeader) || !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("ordinary InstallSnapshot with historical term-1 export from discarded leader A under B's term-2 grant must fail ErrNotLeader+ErrInvalidPeerGrant, got %v", err)
	}

	divFollower, err := Open(Options{
		Path:             "r4-a-div-follower",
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
	defer divFollower.Close()
	if err := divFollower.InstallSnapshot(ctx, peerA, snapA3); err != nil {
		t.Fatal(err)
	}
	if err := divFollower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "cortex-b",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	launderedSnap, err := divFollower.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer launderedSnap.Close()
	if err := follower.InstallSnapshot(ctx, peerB, launderedSnap); !errors.Is(err, ErrNotLeader) || !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("follower re-export of unattested term-1 branch after switching to term-2 leader B must fail ordinary InstallSnapshot, got %v", err)
	}

	fMeta, err := follower.ReplicationMeta()
	if err != nil || fMeta.HeadSeq != 1 || fMeta.AppliedSeq != 1 || fMeta.HeadDigest != mPrefix.Position.Digest {
		t.Fatalf("rejected cross-term snapshot mutated follower state: %+v (%v)", fMeta, err)
	}
	vCheck, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := vCheck.Memories().GetHeader(idX); err != nil || found {
		vCheck.Close()
		t.Fatalf("discarded branch A memory leaked onto follower: found=%v err=%v", found, err)
	}
	vCheck.Close()

	for seq := uint64(2); seq <= 3; seq++ {
		e, ok, err := leaderB.ReplicationEntry(seq)
		if err != nil || !ok {
			t.Fatalf("leaderB entry %d: ok=%v err=%v", seq, ok, err)
		}
		if _, err := follower.Apply(ctx, peerB, e); err != nil {
			t.Fatalf("follower apply B's real entry %d after rejecting A's export failed: %v", seq, err)
		}
	}
	vAfter, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if body, ok, err := vAfter.Memories().GetBody(idX); err != nil || !ok || body != "authoritative-branch-B-x" {
		vAfter.Close()
		t.Fatalf("unexpected body for idX: (%q, %v, %v)", body, ok, err)
	}
	vAfter.Close()

	snapB3, err := leaderB.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapB3.Close()
	follower2, err := Open(Options{
		Path:             "r4-a-follower-2",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-b",
			Term:              2,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower2.Close()
	if err := follower2.InstallSnapshot(ctx, peerB, snapB3); err != nil {
		t.Fatalf("ordinary InstallSnapshot with current term-2 export from leader B failed: %v", err)
	}

	mA3 := snapA3.Manifest()
	recHist, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        historyID,
		TargetDatasetID:  mA3.DatasetID,
		TargetSeq:        mA3.Position.Seq,
		TargetDigest:     mA3.Position.Digest,
		ContentDigest:    mA3.ContentDigest,
		ProofsDigest:     mA3.ProofsDigest,
		ManifestDigest:   mA3.ManifestDigest,
		AllowRollback:    true,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := follower2.InstallRecoverySnapshot(ctx, peerB, recHist, snapA3); err != nil {
		t.Fatalf("explicit InstallRecoverySnapshot for historical term-1 snapshot must still succeed: %v", err)
	}
}

func TestR4_B_SnapshotCompletenessCountsAndHeaderBodyParity(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r4-b", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("completeness", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	p1, _ := PrepareRemember(RememberInput{Concept: "m1", Content: "proven memory 1"}, clock)
	c1, err := leader.Submit(ctx, full, p1)
	if err != nil {
		t.Fatal(err)
	}
	id1 := c1.Result.(RememberResult).ID

	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	for seq := uint64(1); seq <= 2; seq++ {
		e, _, _ := leader.ReplicationEntry(seq)
		if _, err := follower.Apply(ctx, peer, e); err != nil {
			t.Fatal(err)
		}
	}

	p2, _ := PrepareRemember(RememberInput{Concept: "m2", Content: "proven memory 2"}, clock)
	c2, err := leader.Submit(ctx, full, p2)
	if err != nil {
		t.Fatal(err)
	}
	id2 := c2.Result.(RememberResult).ID
	pSoft2, _ := PrepareSoftDelete(id2, nil)
	if _, err := leader.Submit(ctx, full, pSoft2); err != nil {
		t.Fatal(err)
	}

	snap4, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap4.Close()
	m4 := snap4.Manifest()
	rows4 := readSnapshotRows(t, snap4)
	proofs4 := readSnapshotProofs(t, snap4)

	var regAndStatsOnly []KV
	var droppedOneBody []KV
	var swappedBodyID []KV
	var droppedDenseOrd []KV
	bodyDropped := false
	bodySwapped := false
	ordDropped := false
	orphanID := NewULIDAt(clock.NowUnixNano() + 999)

	for _, kv := range rows4 {
		isReg := kv.Key[0] == prefix.DatasetGlobal && (kv.Key[1] == prefix.KindGlobalVaultByName || kv.Key[1] == prefix.KindGlobalVaultNameByID)
		isStats := kv.Key[0] == prefix.VaultDerivedIndex && len(kv.Key) >= 50 && kv.Key[49] == prefix.KindIdxVaultStats
		if isReg || isStats {
			regAndStatsOnly = append(regAndStatsOnly, kv)
		}

		isBody := kv.Key[0] == prefix.VaultAuthoritative && len(kv.Key) >= 50 && kv.Key[49] == prefix.KindAuthBodyV2
		if isBody && !bodyDropped {
			bodyDropped = true
		} else {
			droppedOneBody = append(droppedOneBody, kv)
		}

		if isBody && !bodySwapped {
			bodySwapped = true
			kCopy := append([]byte(nil), kv.Key...)
			copy(kCopy[50:66], orphanID[:])
			swappedBodyID = append(swappedBodyID, KV{Key: kCopy, Value: kv.Value})
		} else {
			swappedBodyID = append(swappedBodyID, kv)
		}

		isDenseOrd := kv.Key[0] == prefix.VaultDerivedIndex && len(kv.Key) >= 50 && kv.Key[49] == prefix.KindIdxDenseOrdinal
		if isDenseOrd && !ordDropped {
			ordDropped = true
		} else {
			droppedDenseOrd = append(droppedDenseOrd, kv)
		}
	}

	if len(regAndStatsOnly) != 3 {
		t.Fatalf("expected 2 vault registrations + 1 VaultStats row, got %d", len(regAndStatsOnly))
	}

	badCases := []struct {
		name string
		rows []KV
	}{
		{name: "regs-and-stats-omitting-memories", rows: regAndStatsOnly},
		{name: "missing-one-body", rows: droppedOneBody},
		{name: "orphan-body-id-mismatch", rows: swappedBodyID},
		{name: "missing-dense-ordinal", rows: droppedDenseOrd},
	}

	for _, tc := range badCases {
		sortedRows := append([]KV(nil), tc.rows...)
		sort.Slice(sortedRows, func(i, j int) bool {
			return bytes.Compare(sortedRows[i].Key, sortedRows[j].Key) < 0
		})
		for i := 1; i < len(sortedRows); i++ {
			if bytes.Compare(sortedRows[i-1].Key, sortedRows[i].Key) >= 0 {
				t.Fatalf("%s: expected strictly sorted unique keys at %d", tc.name, i)
			}
		}
		m, err := buildTestSnapshotManifest(datasetID, historyID, m4.Term, m4.LeaderID, m4.Position, proofs4, sortedRows, auth)
		if err != nil {
			t.Fatalf("%s build manifest: %v", tc.name, err)
		}
		if _, err := StageSnapshot(ctx, m, NewSliceSnapshotIterator(sortedRows), NewSliceProofIterator(proofs4), auth, vfs.NewMem(), tc.name); !errors.Is(err, ErrReplicationDigest) {
			t.Fatalf("%s: expected ErrReplicationDigest, got %v", tc.name, err)
		}
	}

	vBefore, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if body, ok, err := vBefore.Memories().GetBody(id1); err != nil || !ok || body != "proven memory 1" {
		vBefore.Close()
		t.Fatalf("follower lost proven memory 1: (%q, %v, %v)", body, ok, err)
	}
	vBefore.Close()

	if err := follower.InstallSnapshot(ctx, peer, snap4); err != nil {
		t.Fatalf("valid complete snapshot install failed: %v", err)
	}
	vAfter, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if body, ok, err := vAfter.Memories().GetBody(id1); err != nil || !ok || body != "proven memory 1" {
		vAfter.Close()
		t.Fatalf("after install id1 body mismatch: (%q, %v, %v)", body, ok, err)
	}
	if hdr2, ok, err := vAfter.Memories().GetHeader(id2); err != nil || !ok || hdr2.State != codec.StateSoftDeleted {
		vAfter.Close()
		t.Fatalf("after install id2 mismatch: (%+v, %v, %v)", hdr2, ok, err)
	}
	vAfter.Close()
}

func TestR4_C_NamedOSStagingNeverTruncatesFilesOrFollowsSymlinks(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, _, datasetID, leader, _ := openClusterPairR3(t, "r4-c", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("stage-safe", clock)
	if _, err := leader.Submit(ctx, admin, pv); err != nil {
		t.Fatal(err)
	}
	snap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	rows := readSnapshotRows(t, snap)
	proofs := readSnapshotProofs(t, snap)
	manifest := snap.Manifest()

	baseDir := t.TempDir()
	existingFile := filepath.Join(baseDir, "precious.dat")
	wantContent := []byte("precious-user-data-must-not-be-truncated")
	if err := os.WriteFile(existingFile, wantContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existingFile, 0644); err != nil {
		t.Fatal(err)
	}

	realDir := filepath.Join(baseDir, "real-stage-dir")
	if err := os.Mkdir(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	symToFile := filepath.Join(baseDir, "sym-to-file")
	if err := os.Symlink(existingFile, symToFile); err != nil {
		t.Fatal(err)
	}
	symToDir := filepath.Join(baseDir, "sym-to-dir")
	if err := os.Symlink(realDir, symToDir); err != nil {
		t.Fatal(err)
	}

	for _, fsCase := range []struct {
		name string
		fs   vfs.FS
	}{
		{name: "nil-fs", fs: nil},
		{name: "default-fs", fs: vfs.Default},
	} {
		for _, badPath := range []struct {
			label string
			path  string
		}{
			{label: "existing-regular-file", path: existingFile},
			{label: "symlink-to-file", path: symToFile},
			{label: "symlink-to-dir", path: symToDir},
			{label: "symlink-to-dir-trailing-slash", path: symToDir + string(filepath.Separator)},
		} {
			if _, err := StageSnapshot(ctx, manifest, NewSliceSnapshotIterator(rows), NewSliceProofIterator(proofs), auth, fsCase.fs, badPath.path); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("%s/%s: expected ErrInvalidRequest, got %v", fsCase.name, badPath.label, err)
			}
			gotContent, err := os.ReadFile(existingFile)
			if err != nil {
				t.Fatalf("%s/%s: existing file removed or unreadable: %v", fsCase.name, badPath.label, err)
			}
			if string(gotContent) != string(wantContent) {
				t.Fatalf("%s/%s: existing file mutated/truncated: got %q", fsCase.name, badPath.label, string(gotContent))
			}
			fi, err := os.Stat(existingFile)
			if err != nil || fi.Mode().Perm() != 0644 {
				t.Fatalf("%s/%s: existing file mode changed: err=%v mode=%v", fsCase.name, badPath.label, err, fi)
			}
			entries, err := os.ReadDir(realDir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("%s/%s: realDir polluted through symlink: entries=%v err=%v", fsCase.name, badPath.label, entries, err)
			}
		}

		staged, err := StageSnapshot(ctx, manifest, NewSliceSnapshotIterator(rows), NewSliceProofIterator(proofs), auth, fsCase.fs, realDir)
		if err != nil {
			t.Fatalf("%s realDir staging failed: %v", fsCase.name, err)
		}
		childDir := staged.stageDir
		if childDir == "" || filepath.Dir(childDir) != realDir {
			_ = staged.Close()
			t.Fatalf("%s expected unique child dir under %s, got %q", fsCase.name, realDir, childDir)
		}
		if err := staged.Close(); err != nil {
			t.Fatalf("%s close staged: %v", fsCase.name, err)
		}
		if _, err := os.Stat(childDir); !os.IsNotExist(err) {
			t.Fatalf("%s Close did not remove unique child dir %q", fsCase.name, childDir)
		}
		if fi, err := os.Stat(realDir); err != nil || !fi.IsDir() {
			t.Fatalf("%s Close removed caller's realDir: err=%v", fsCase.name, err)
		}
	}
}

func TestR4_D_SubmitAndApplyDeepCopyOwnedInputs(t *testing.T) {
	ctx := context.Background()

	clock := policy.NewManualClock(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC).UnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano())
	historyID := NewULIDAt(clock.NowUnixNano() + 1)

	gateEntered := make(chan struct{})
	gateRelease := make(chan struct{})
	var gateOnce sync.Once
	st, err := Open(Options{
		Path:             "r4-d-submit",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		GroupCommitDelay: -1,
		GrantVerifier: func(g policy.Grant, nowNs int64) error {
			if g.Principal() == "pause-writer" {
				gateOnce.Do(func() { close(gateEntered) })
				<-gateRelease
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("own-copy", clock)
	vc, err := st.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	pauseGrant, _ := policy.IssueGrant(policy.GrantSpec{Principal: "pause-writer", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	pA, _ := PrepareRemember(RememberInput{Concept: "rec-a", Content: "body a"}, clock)
	cA, err := st.Submit(ctx, full, pA)
	if err != nil {
		t.Fatal(err)
	}
	idA := cA.Result.(RememberResult).ID

	pB, _ := PrepareRemember(RememberInput{Concept: "rec-b", Content: "body b"}, clock)
	cB, err := st.Submit(ctx, full, pB)
	if err != nil {
		t.Fatal(err)
	}
	idB := cB.Result.(RememberResult).ID

	pGate, _ := PrepareRemember(RememberInput{Concept: "gate", Content: "hold"}, clock)
	gateDone := make(chan error, 1)
	go func() {
		_, err := st.Submit(ctx, pauseGrant, pGate)
		gateDone <- err
	}()
	<-gateEntered

	pDelA, _ := PrepareHardDelete(idA)
	pDelB, _ := PrepareHardDelete(idB)

	ctxCancel, cancel := context.WithCancel(ctx)
	delErrCh := make(chan error, 1)
	go func() {
		_, err := st.Submit(ctxCancel, full, pDelA)
		delErrCh <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		st.queue.mu.Lock()
		queued := st.queue.curEnvelopes
		st.queue.mu.Unlock()
		if queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			close(gateRelease)
			t.Fatalf("timed out waiting for HardDelete(A) to enqueue")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-delErrCh; !errors.Is(err, context.Canceled) {
		close(gateRelease)
		t.Fatalf("expected context.Canceled from Submit, got %v", err)
	}

	*pDelA = *pDelB
	close(gateRelease)
	if err := <-gateDone; err != nil {
		t.Fatalf("gate write failed: %v", err)
	}

	pBarrier, _ := PrepareRemember(RememberInput{Concept: "barrier", Content: "after"}, clock)
	if _, err := st.Submit(ctx, full, pBarrier); err != nil {
		t.Fatalf("barrier write failed: %v", err)
	}

	v, err := st.Pin(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if delA, err := v.Memories().IsHardDeleted(idA); err != nil || !delA {
		t.Fatalf("A must have been hard-deleted: delA=%v err=%v", delA, err)
	}
	if _, foundA, err := v.Memories().GetHeader(idA); err != nil || foundA {
		t.Fatalf("A header must be absent: found=%v err=%v", foundA, err)
	}
	if delB, err := v.Memories().IsHardDeleted(idB); err != nil || delB {
		t.Fatalf("B must NOT be hard-deleted after caller mutated *pDelA = *pDelB: delB=%v err=%v", delB, err)
	}
	if _, foundB, err := v.Memories().GetHeader(idB); err != nil || !foundB {
		t.Fatalf("B must survive intact: found=%v err=%v", foundB, err)
	}

	auth := testSnapshotAuth(t)
	c2, h2, d2, leader, follower := openClusterPairR3(t, "r4-d-apply", auth)
	admin2, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: d2, OpClass: policy.OpAdmin})
	pv2, _ := PrepareCreateVault("apply-copy", c2)
	vc2, err := leader.Submit(ctx, admin2, pv2)
	if err != nil {
		t.Fatal(err)
	}
	vc2Res := vc2.Result.(CreateVaultResult)
	full2, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: d2, VaultID: vc2Res.VaultID, Incarnation: vc2Res.IncarnationID, OpClass: policy.OpMutate})
	peer, _ := policy.IssuePeerGrant("node-1", 1, h2, c2.MonotonicNano()+int64(time.Hour))

	e1, _, _ := leader.ReplicationEntry(1)
	if _, err := follower.Apply(ctx, peer, e1); err != nil {
		t.Fatal(err)
	}
	pMem, _ := PrepareRemember(RememberInput{Concept: "original-applied", Content: "original payload"}, c2)
	cMem, err := leader.Submit(ctx, full2, pMem)
	if err != nil {
		t.Fatal(err)
	}
	memID := cMem.Result.(RememberResult).ID
	e2, _, _ := leader.ReplicationEntry(2)

	applyGateEntered := make(chan struct{})
	applyGateRelease := make(chan struct{})
	var applyGateOnce sync.Once
	roleDone := make(chan error, 1)
	go func() {
		roleDone <- follower.UpdateRole(ctx, RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         h2,
			LeaseValidUntilNs: c2.MonotonicNano() + int64(time.Hour),
			LeaseCheck: func(int64) bool {
				applyGateOnce.Do(func() {
					close(applyGateEntered)
					<-applyGateRelease
				})
				return true
			},
		})
	}()
	<-applyGateEntered

	applyCtx, applyCancel := context.WithCancel(ctx)
	applyErrCh := make(chan error, 1)
	go func() {
		_, err := follower.Apply(applyCtx, peer, e2)
		applyErrCh <- err
	}()
	deadline = time.Now().Add(5 * time.Second)
	for {
		follower.queue.mu.Lock()
		queued := follower.queue.curEnvelopes
		follower.queue.mu.Unlock()
		if queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			applyCancel()
			close(applyGateRelease)
			t.Fatalf("timed out waiting for Apply(e2) to enqueue")
		}
		time.Sleep(time.Millisecond)
	}
	applyCancel()
	if err := <-applyErrCh; !errors.Is(err, context.Canceled) {
		close(applyGateRelease)
		t.Fatalf("expected context.Canceled from Apply, got %v", err)
	}

	for i := range e2.Ops {
		if len(e2.Ops[i].Value) > 0 {
			e2.Ops[i].Value[0] ^= 0xFF
		}
		if len(e2.Ops[i].Key) > 0 {
			e2.Ops[i].Key[0] = 0xFF
		}
	}
	close(applyGateRelease)
	if err := <-roleDone; err != nil {
		t.Fatalf("pause UpdateRole failed: %v", err)
	}
	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "node-1",
		Term:              1,
		HistoryID:         h2,
		LeaseValidUntilNs: c2.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatalf("barrier UpdateRole failed: %v", err)
	}

	fv, err := follower.Pin(ctx, full2)
	if err != nil {
		t.Fatal(err)
	}
	defer fv.Close()
	hdr, ok, err := fv.Memories().GetHeader(memID)
	if err != nil || !ok || hdr.Concept != "original-applied" {
		t.Fatalf("mutated caller entry corrupted queued Apply: hdr=%+v ok=%v err=%v", hdr, ok, err)
	}
}

func TestR4_E_FrozenVisibilityPolicyCutoffAndClosureRejection(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	t100 := int64(100)
	t200 := int64(200)
	env.clock.SetWall(t100)
	pA, _ := PrepareRemember(RememberInput{Concept: "v1", Content: "at 100", CreatedAtNs: &t100}, env.clock)
	cA, err := env.store.Submit(ctx, env.full, pA)
	if err != nil {
		t.Fatal(err)
	}
	idA := cA.Result.(RememberResult).ID

	env.clock.SetWall(t200)
	pB, _ := PrepareEvolve(EvolveInput{TargetID: idA, NewConcept: "v2", NewContent: "at 200", CreatedAtNs: &t200}, env.clock)
	cB, err := env.store.Submit(ctx, env.full, pB)
	if err != nil {
		t.Fatal(err)
	}
	idB := cB.Result.(EvolveResult).SuccessorID

	asOf := int64(100)
	vp := &lineage.ViewPolicy{NowNs: 300, AsOfNs: &asOf}
	pStale, err := PrepareEvolve(EvolveInput{
		TargetID:   idA,
		NewConcept: "v3",
		NewContent: "stale attempt",
		ViewPolicy: vp,
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}

	asOf = 300

	_, err = env.store.Submit(ctx, env.full, pStale)
	var supErr *lineage.SupersededError
	if !errors.As(err, &supErr) {
		t.Fatalf("expected *lineage.SupersededError, got %v", err)
	}
	if supErr.HeadNamed || supErr.HeadID == idB {
		t.Fatalf("mutated caller AsOfNs leaked future head B into stale error: %+v (%v)", supErr, supErr.Error())
	}

	gateAsOf := int64(100)
	gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: 300, AsOfNs: &gateAsOf}, nil)
	gateAsOf = 300
	futureHdr := &codec.HeaderV2{ID: idB, State: codec.StateActive}
	futureHdr.SetCreatedAt(200)
	if gate.Nameable(futureHdr) {
		t.Fatalf("NewVisibilityGate must own AsOfNs copy and hide future head at 200 when constructed at 100")
	}

	closureVP := &lineage.ViewPolicy{
		NowNs:      300,
		MetaFilter: func(*codec.HeaderV2) bool { return true },
	}
	structVP := &lineage.ViewPolicy{
		NowNs:            300,
		StructuredFilter: func(*codec.HeaderV2) bool { return true },
	}
	for _, badVP := range []*lineage.ViewPolicy{closureVP, structVP} {
		if _, err := PrepareRemember(RememberInput{Concept: "c", Content: "b", ViewPolicy: badVP}, env.clock); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("PrepareRemember with closure ViewPolicy must fail ErrInvalidRequest, got %v", err)
		}
		if _, err := PrepareEvolve(EvolveInput{TargetID: idA, NewContent: "b", ViewPolicy: badVP}, env.clock); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("PrepareEvolve with closure ViewPolicy must fail ErrInvalidRequest, got %v", err)
		}
		if _, err := PrepareConsolidate(ConsolidateInput{SourceIDs: [][16]byte{idA}, Content: "b", ViewPolicy: badVP}, env.clock); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("PrepareConsolidate with closure ViewPolicy must fail ErrInvalidRequest, got %v", err)
		}
		if _, err := PrepareLink(LinkInput{SourceID: idB, TargetID: idA, RelType: codec.RelSupersedes, ViewPolicy: badVP}, env.clock); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("PrepareLink with closure ViewPolicy must fail ErrInvalidRequest, got %v", err)
		}
	}
}

func TestR4_F_ClaimReplayPreservesInvalidationAndRejectsRetiredOrCompleted(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	pm, _ := PrepareRemember(RememberInput{Concept: "claim-replay", Content: "body", Tags: []string{"init"}}, env.clock)
	cm, err := env.store.Submit(ctx, env.full, pm)
	if err != nil {
		t.Fatal(err)
	}
	id := cm.Result.(RememberResult).ID
	rev1 := uint64(1)
	spaceA := (codec.SpaceSpec{Provider: "p", Model: "space-a", Dim: 2}).SpaceID()
	spaceB := (codec.SpaceSpec{Provider: "p", Model: "space-b", Dim: 2}).SpaceID()

	claimTags, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            2,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "tok-tags",
		ProviderGen:      1,
	})
	if _, err := env.store.Submit(ctx, env.full, claimTags); err != nil {
		t.Fatal(err)
	}

	pUpd, _ := PrepareUpdateTags(id, []string{"manual-tag"})
	if _, err := env.store.Submit(ctx, env.full, pUpd); err != nil {
		t.Fatal(err)
	}

	if _, err := env.store.Submit(ctx, env.full, claimTags); err != nil {
		t.Fatalf("exact active claim replay must succeed idempotently, got %v", err)
	}

	sameGenOtherTok, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            2,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "tok-other",
		ProviderGen:      1,
	})
	if _, err := env.store.Submit(ctx, env.full, sameGenOtherTok); !errors.Is(err, ErrConflict) {
		t.Fatalf("different token at same gen must fail ErrConflict, got %v", err)
	}

	pStaleTags, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            2,
		SpaceID:          spaceA,
		IsWorker:         true,
		ClaimToken:       "tok-tags",
		ExpectedInputRev: &rev1,
		ProviderGen:      1,
		HasTags:          true,
		Tags:             []string{"stale-worker-tag"},
	})
	if _, err := env.store.Submit(ctx, env.full, pStaleTags); !errors.Is(err, ErrConflict) {
		t.Fatalf("worker completion after replayed claim must still preserve InvalidatedFields and fail ErrConflict, got %v", err)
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

	manualB := "manual-in-space-b"
	pManualB, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:       id,
		Stage:    1,
		SpaceID:  spaceB,
		IsWorker: false,
		Summary:  &manualB,
	})
	if _, err := env.store.Submit(ctx, env.full, pManualB); err != nil {
		t.Fatal(err)
	}

	if _, err := env.store.Submit(ctx, env.full, claimSpaceA); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaying claim retired by manual edit in space B must fail ErrConflict, got %v", err)
	}
	vMid, _ := env.store.Pin(ctx, env.read)
	if _, found, err := vMid.Memories().GetDigestState(id, 1, spaceA); err != nil || found {
		vMid.Close()
		t.Fatalf("internal retirement fence must not expose unapplied spaceA as applied DigestState: found=%v err=%v", found, err)
	}
	vMid.Close()

	claimDone, _ := PrepareClaimEnrichment(ClaimEnrichmentInput{
		ID:               id,
		Stage:            3,
		SpaceID:          spaceA,
		ExpectedInputRev: &rev1,
		ClaimToken:       "tok-done",
		ProviderGen:      1,
	})
	if _, err := env.store.Submit(ctx, env.full, claimDone); err != nil {
		t.Fatal(err)
	}
	doneLabel := "type-v1"
	pApplyDone, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:               id,
		Stage:            3,
		SpaceID:          spaceA,
		IsWorker:         true,
		ClaimToken:       "tok-done",
		ExpectedInputRev: &rev1,
		ProviderGen:      1,
		TypeLabel:        &doneLabel,
	})
	cDone, err := env.store.Submit(ctx, env.full, pApplyDone)
	if err != nil {
		t.Fatal(err)
	}
	if ar := cDone.Result.(ApplyEnrichmentResult); ar.StageRev != 1 {
		t.Fatalf("expected StageRev=1, got %d", ar.StageRev)
	}
	if _, err := env.store.Submit(ctx, env.full, claimDone); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaying completed claim token must fail ErrConflict, got %v", err)
	}
	if _, err := env.store.Submit(ctx, env.full, pApplyDone); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaying completed apply must fail ErrConflict, got %v", err)
	}

	vEnd, _ := env.store.Pin(ctx, env.read)
	defer vEnd.Close()
	hdr, _, _ := vEnd.Memories().GetHeader(id)
	if len(hdr.Tags) != 1 || hdr.Tags[0] != "manual-tag" {
		t.Fatalf("manual tags overwritten: %v", hdr.Tags)
	}
	if hdr.Summary != "manual-in-space-b" {
		t.Fatalf("manual summary overwritten: %q", hdr.Summary)
	}
	ds3, ok, err := vEnd.Memories().GetDigestState(id, 3, spaceA)
	if err != nil || !ok || ds3.StageRev != 1 {
		t.Fatalf("completed StageRev advanced twice or missing: %+v ok=%v err=%v", ds3, ok, err)
	}
}

func TestR4_G_PerRowSizeBoundStrictlyBelowStagingChunkCeiling(t *testing.T) {
	if codec.MaxSingleRowBytes >= defaultSnapshotChunkBytes {
		t.Fatalf("MaxSingleRowBytes (%d) must be strictly below defaultSnapshotChunkBytes (%d)", codec.MaxSingleRowBytes, defaultSnapshotChunkBytes)
	}

	env := newTestEnv(t)
	ctx := context.Background()
	pm, _ := PrepareRemember(RememberInput{Concept: "row-bound", Content: "body"}, env.clock)
	cm, err := env.store.Submit(ctx, env.full, pm)
	if err != nil {
		t.Fatal(err)
	}
	id := cm.Result.(RememberResult).ID

	fiveMiBOwner := strings.Repeat("o", 5*1024*1024)
	if _, err := PrepareSetLease(id, codec.AdvisoryLease{
		Owner:       fiveMiBOwner,
		HeartbeatNs: env.clock.NowUnixNano(),
		TTLNs:       int64(time.Minute),
	}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("PrepareSetLease with 5 MiB owner must fail ErrTooLarge upfront, got %v", err)
	}

	if _, err := codec.EncodeAdvisoryLease(codec.AdvisoryLease{
		Owner:       strings.Repeat("x", codec.MaxLeaseOwnerBytes+1),
		HeartbeatNs: 1,
		TTLNs:       10,
	}); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("EncodeAdvisoryLease above MaxLeaseOwnerBytes must fail ErrPayloadTooLarge, got %v", err)
	}

	bigSummary := strings.Repeat("s", 3*1024*1024)
	pBigRow, err := PrepareRemember(RememberInput{
		Concept: "big-row",
		Content: "small body",
		Summary: bigSummary,
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.full, pBigRow); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Submit producing a >MaxSingleRowBytes HeaderV2 row must fail ErrTooLarge, got %v", err)
	}

	auth := testSnapshotAuth(t)
	scope := prefix.Scope{DatasetID: env.store.DatasetID(), VaultID: env.vaultID, IncarnationID: env.incID}
	proof1 := []codec.ReplicationChainProof{{Seq: 1, Term: 1, HistoryID: env.store.HistoryID(), EntryDigest: [32]byte{1}}}
	for _, size := range []int{codec.MaxSingleRowBytes + 1, 5 * 1024 * 1024} {
		oversized := []KV{{
			Key:   prefix.HeaderV2Key(scope, NewULIDAt(env.clock.NowUnixNano()+int64(size))),
			Value: make([]byte, size),
		}}
		m, err := buildTestSnapshotManifest(env.store.DatasetID(), env.store.HistoryID(), 1, "node-1", ReplicationPosition{Seq: 1, Digest: [32]byte{1}}, proof1, oversized, auth)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := StageSnapshot(ctx, m, NewSliceSnapshotIterator(oversized), NewSliceProofIterator(proof1), auth, vfs.NewMem(), fmt.Sprintf("oversized-%d", size)); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("StageSnapshot row of %d bytes must fail ErrTooLarge, got %v", size, err)
		}
	}
}

func TestR4_H_PromotionFencedDuringActiveSnapshotInstall(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r4-h", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("fence-install", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	p1, _ := PrepareRemember(RememberInput{Concept: "base", Content: "seq 2"}, clock)
	if _, err := leader.Submit(ctx, full, p1); err != nil {
		t.Fatal(err)
	}

	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	for seq := uint64(1); seq <= 2; seq++ {
		e, _, _ := leader.ReplicationEntry(seq)
		if _, err := follower.Apply(ctx, peer, e); err != nil {
			t.Fatal(err)
		}
	}
	e2, _, _ := leader.ReplicationEntry(2)

	const vecDim = 65535
	spec := codec.SpaceSpec{Provider: "local", Model: "fence-wide", Dim: vecDim}
	spaceID := spec.SpaceID()
	pReg, _ := PrepareRegisterSpace(spec)
	if _, err := leader.Submit(ctx, full, pReg); err != nil {
		t.Fatal(err)
	}
	vec := make([]float32, vecDim)
	for i := 0; i < 24; i++ {
		vec[i] = float32(i + 1)
		pm, err := PrepareRemember(RememberInput{
			Concept:   fmt.Sprintf("v-%d", i),
			Content:   "multi chunk payload",
			SpaceID:   spaceID,
			Embedding: vec,
		}, clock)
		vec[i] = 0
		if err != nil {
			t.Fatal(err)
		}
		if _, err := leader.Submit(ctx, full, pm); err != nil {
			t.Fatal(err)
		}
	}

	snapFull, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapFull.Close()
	if snapFull.Manifest().TotalBytes <= defaultSnapshotChunkBytes {
		t.Fatalf("expected >4 MiB snapshot to trigger multi-chunk staging, got %d", snapFull.Manifest().TotalBytes)
	}

	chunk1Paused := make(chan struct{})
	resumeStaging := make(chan struct{})
	var once sync.Once
	follower.onStageChunk = func(chunk uint64) {
		if chunk == 1 {
			once.Do(func() {
				close(chunk1Paused)
				<-resumeStaging
			})
		}
	}

	installCtx, installCancel := context.WithCancel(ctx)
	installErrCh := make(chan error, 1)
	go func() {
		installErrCh <- follower.InstallSnapshot(installCtx, peer, snapFull)
	}()

	select {
	case <-chunk1Paused:
	case <-time.After(5 * time.Second):
		installCancel()
		close(resumeStaging)
		t.Fatalf("timed out waiting for chunk 1 pause during staging")
	}

	promoteFence := RoleFence{
		Role:              RoleLeader,
		LeaderID:          "follower-promoted",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     2,
		ProvenHeadDigest:  e2.EntryDigest,
	}
	if err := follower.UpdateRole(ctx, promoteFence); !errors.Is(err, ErrInstallInProgress) {
		installCancel()
		close(resumeStaging)
		t.Fatalf("UpdateRole promotion during active snapshot install must fail ErrInstallInProgress, got %v", err)
	}

	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "node-1",
		Term:              1,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + 2*int64(time.Hour),
	}); err != nil {
		installCancel()
		close(resumeStaging)
		t.Fatalf("follower lease renewal during active staging must succeed, got %v", err)
	}

	installCancel()
	close(resumeStaging)
	if err := <-installErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled install expected context.Canceled, got %v", err)
	}
	follower.onStageChunk = nil

	writerPaused := make(chan struct{})
	releaseWriter := make(chan struct{})
	var pauseWriterOnce sync.Once
	afterProofsReady := make(chan struct{})
	resumeEnqueue := make(chan struct{})
	follower.onStageAfterProofs = func() {
		close(afterProofsReady)
		<-resumeEnqueue
	}

	cancelAfterEnqueueCtx, cancelAfterEnqueue := context.WithCancel(ctx)
	cancelAfterErrCh := make(chan error, 1)
	go func() {
		cancelAfterErrCh <- follower.InstallSnapshot(cancelAfterEnqueueCtx, peer, snapFull)
	}()
	select {
	case <-afterProofsReady:
	case <-time.After(5 * time.Second):
		cancelAfterEnqueue()
		close(resumeEnqueue)
		t.Fatalf("timed out waiting for staging completion before enqueue")
	}

	pauseRoleDone := make(chan error, 1)
	go func() {
		pauseRoleDone <- follower.UpdateRole(ctx, RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + 4*int64(time.Hour),
			LeaseCheck: func(int64) bool {
				pauseWriterOnce.Do(func() {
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
		cancelAfterEnqueue()
		close(resumeEnqueue)
		close(releaseWriter)
		t.Fatalf("timed out waiting for writer pause before commit enqueue")
	}

	close(resumeEnqueue)
	deadline := time.Now().Add(5 * time.Second)
	for {
		follower.queue.mu.Lock()
		sysLen := len(follower.queue.systemQueue)
		follower.queue.mu.Unlock()
		if sysLen >= 1 {
			break
		}
		if time.Now().After(deadline) {
			cancelAfterEnqueue()
			close(releaseWriter)
			t.Fatalf("timed out waiting for commitStagedSnapshot envelope to enqueue")
		}
		time.Sleep(time.Millisecond)
	}

	cancelAfterEnqueue()
	if err := <-cancelAfterErrCh; !errors.Is(err, context.Canceled) {
		close(releaseWriter)
		t.Fatalf("expected context.Canceled after commit enqueue, got %v", err)
	}

	close(releaseWriter)
	if err := <-pauseRoleDone; err != nil {
		t.Fatalf("pause UpdateRole failed: %v", err)
	}
	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          "node-1",
		Term:              1,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + 5*int64(time.Hour),
	}); err != nil {
		t.Fatalf("reset follower LeaseCheck failed: %v", err)
	}
	follower.onStageAfterProofs = nil
	if meta, err := follower.ReplicationMeta(); err != nil || meta.HeadSeq != 2 {
		t.Fatalf("canceled install after enqueue must abort without publishing snapshot: meta=%+v err=%v", meta, err)
	}

	if err := follower.InstallSnapshot(ctx, peer, snapFull); err != nil {
		t.Fatalf("clean retry InstallSnapshot after abort failed: %v", err)
	}
	mFull := snapFull.Manifest()
	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          "follower-promoted",
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     mFull.Position.Seq,
		ProvenHeadDigest:  mFull.Position.Digest,
	}); err != nil {
		t.Fatalf("promotion after completed snapshot install must succeed, got %v", err)
	}
}

func TestR4_I_OffWriterProofVerificationAndBaselineAnchor(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock, historyID, datasetID, leader, follower := openClusterPairR3(t, "r4-i", auth)

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("off-writer", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	pm, _ := PrepareRemember(RememberInput{Concept: "doc", Content: "retained history"}, clock)
	if _, err := leader.Submit(ctx, full, pm); err != nil {
		t.Fatal(err)
	}

	baseSnap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows := readSnapshotRows(t, baseSnap)
	_ = baseSnap.Close()

	kvHasher := sha256.New()
	var totalRowBytes uint64
	for _, kv := range rows {
		writeKVToHash(kvHasher, kv.Key, kv.Value)
		totalRowBytes += uint64(len(kv.Key)) + uint64(len(kv.Value))
	}
	var kvSum [32]byte
	kvHasher.Sum(kvSum[:0])

	const baseProofs uint64 = 15000
	const nextProofs uint64 = 15001

	buildSynthSnap := func(name string, total uint64, startSeq uint64) (*VerifiedSnapshot, map[uint64][32]byte) {
		gen := &syntheticProofIterator{historyID: historyID, total: total}
		proofHasher := sha256.New()
		var pBuf [snapshotProofFixedBytes]byte
		var kept []codec.ReplicationChainProof
		digests := make(map[uint64][32]byte)
		var lastDigest [32]byte
		for {
			p, ok, err := gen.Next()
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			if p.Seq == 1 || p.Seq == 7500 || p.Seq == startSeq-1 || p.Seq == startSeq || p.Seq == baseProofs || p.Seq == nextProofs {
				digests[p.Seq] = p.EntryDigest
			}
			lastDigest = p.EntryDigest
			if p.Seq >= startSeq {
				encodeFixedProof(&pBuf, p)
				proofHasher.Write(pBuf[:])
				kept = append(kept, p)
			}
		}
		var proofsSum [32]byte
		proofHasher.Sum(proofsSum[:0])
		pos := ReplicationPosition{Seq: total, Digest: lastDigest}
		m := SnapshotManifest{
			DatasetID:     datasetID,
			HistoryID:     historyID,
			Term:          1,
			LeaderID:      "node-1",
			Position:      pos,
			EntryCount:    uint64(len(rows)),
			TotalBytes:    totalRowBytes,
			ProofCount:    uint64(len(kept)),
			ContentDigest: computeSnapshotContentDigest(datasetID, historyID, pos, uint64(len(rows)), totalRowBytes, kvSum),
			ProofsDigest:  computeSnapshotProofsDigest(datasetID, historyID, pos, uint64(len(kept)), proofsSum),
		}
		m.ManifestDigest = m.ComputeManifestDigest()
		mac, err := auth.SignManifest(m)
		if err != nil {
			t.Fatal(err)
		}
		m.ManifestMAC = mac
		staged, err := StageSnapshot(ctx, m, NewSliceSnapshotIterator(rows), NewSliceProofIterator(kept), auth, vfs.NewMem(), name)
		if err != nil {
			t.Fatal(err)
		}
		return staged, digests
	}

	snapN, digestsN := buildSynthSnap("snap-15k", baseProofs, 1)
	defer snapN.Close()
	snapN1, digestsN1 := buildSynthSnap("snap-15k-plus-1", nextProofs, baseProofs-50)
	defer snapN1.Close()

	peer, _ := policy.IssuePeerGrant("node-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err := follower.InstallSnapshot(ctx, peer, snapN); err != nil {
		t.Fatalf("install base 15k proofs: %v", err)
	}

	verifyStepEntered := make(chan struct{})
	releaseVerifyStep := make(chan struct{})
	var verifyHookCalled atomic.Bool
	follower.onVerifyProofStep = func(step uint64) {
		if step == 5000 && verifyHookCalled.CompareAndSwap(false, true) {
			close(verifyStepEntered)
			<-releaseVerifyStep
		}
	}

	installErrCh := make(chan error, 1)
	go func() {
		installErrCh <- follower.InstallSnapshot(ctx, peer, snapN1)
	}()

	select {
	case <-verifyStepEntered:
	case <-time.After(10 * time.Second):
		close(releaseVerifyStep)
		t.Fatalf("timed out waiting for off-writer proof scan iterator pause")
	}

	renewDone := make(chan error, 1)
	go func() {
		renewDone <- follower.UpdateRole(ctx, RoleFence{
			Role:              RoleFollower,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + 2*int64(time.Hour),
		})
	}()
	select {
	case err := <-renewDone:
		if err != nil {
			close(releaseVerifyStep)
			t.Fatalf("concurrent lease renewal during off-writer proof scan failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseVerifyStep)
		t.Fatalf("writer blocked during off-writer proof scan iterator; UpdateRole could not complete")
	}

	close(releaseVerifyStep)
	if err := <-installErrCh; err != nil {
		t.Fatalf("InstallSnapshot N+1 failed: %v", err)
	}
	follower.onVerifyProofStep = nil
	if !verifyHookCalled.Load() {
		t.Fatalf("expected off-writer proof scan iterator hook to execute")
	}

	for seq, want := range map[uint64][32]byte{
		1:          digestsN[1],
		7500:       digestsN[7500],
		baseProofs: digestsN[baseProofs],
		nextProofs: digestsN1[nextProofs],
	} {
		got, ok, err := follower.lookupRetainedDigest(seq)
		if err != nil || !ok || got != want {
			t.Fatalf("preserved proof %d mismatch after off-writer verify+swap: ok=%v err=%v", seq, ok, err)
		}
	}

	standalone, err := Open(Options{
		Path:             "r4-i-standalone",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer standalone.Close()

	vcS, err := standalone.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcSRes := vcS.Result.(CreateVaultResult)
	fullS, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcSRes.VaultID, Incarnation: vcSRes.IncarnationID, OpClass: policy.OpMutate})
	for i := 0; i < 20; i++ {
		p, _ := PrepareRemember(RememberInput{Concept: fmt.Sprintf("sa-%d", i), Content: "standalone baseline"}, clock)
		if _, err := standalone.Submit(ctx, fullS, p); err != nil {
			t.Fatal(err)
		}
	}

	anchorStepEntered := make(chan struct{})
	releaseAnchorStep := make(chan struct{})
	var anchorHookCalled atomic.Bool
	standalone.onAnchorScanStep = func(step uint64) {
		if step == 5 && anchorHookCalled.CompareAndSwap(false, true) {
			close(anchorStepEntered)
			<-releaseAnchorStep
		}
	}

	type anchorRes struct {
		pos ReplicationPosition
		err error
	}
	anchorCh := make(chan anchorRes, 1)
	go func() {
		pos, err := standalone.AnchorStandaloneBaseline(ctx, RoleFence{
			Role:              RoleLeader,
			LeaderID:          "node-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		})
		anchorCh <- anchorRes{pos: pos, err: err}
	}()

	select {
	case <-anchorStepEntered:
	case <-time.After(5 * time.Second):
		close(releaseAnchorStep)
		t.Fatalf("timed out waiting for AnchorStandaloneBaseline scan iterator pause")
	}

	writerProbeDone := make(chan error, 1)
	go func() {
		writerProbeDone <- standalone.UpdateRole(ctx, RoleFence{
			Role:      RoleStandalone,
			HistoryID: historyID,
		})
	}()
	select {
	case err := <-writerProbeDone:
		if err != nil {
			close(releaseAnchorStep)
			t.Fatalf("concurrent writer op during AnchorStandaloneBaseline scan failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseAnchorStep)
		t.Fatalf("writer blocked during AnchorStandaloneBaseline root scan iterator")
	}

	close(releaseAnchorStep)
	ar := <-anchorCh
	standalone.onAnchorScanStep = nil
	if !anchorHookCalled.Load() {
		t.Fatalf("expected AnchorStandaloneBaseline scan iterator hook to execute")
	}
	pos, err := ar.pos, ar.err
	if err != nil || pos.Seq != 1 || pos.Digest == ([32]byte{}) {
		t.Fatalf("AnchorStandaloneBaseline off-writer failed: pos=%+v err=%v", pos, err)
	}
	pPost, _ := PrepareRemember(RememberInput{Concept: "after-anchor", Content: "entry 2"}, clock)
	if _, err := standalone.Submit(ctx, fullS, pPost); err != nil {
		t.Fatal(err)
	}
	e2, ok, err := standalone.ReplicationEntry(2)
	if err != nil || !ok || e2.PrevDigest != pos.Digest {
		t.Fatalf("post-anchor entry 2 did not chain to anchor digest: ok=%v err=%v", ok, err)
	}
}

func TestR4_J_ExplicitVFSDefaultUsesPrivateDiskStaging(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock := policy.NewManualClock(time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	dbDir := filepath.Join(t.TempDir(), "db-default-fs")
	st, err := Open(Options{
		Path:             dbDir,
		FS:               vfs.Default,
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
		t.Fatalf("Options{FS: vfs.Default} must NOT select in-memory staging")
	}

	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("disk-stage", clock)
	vc, err := st.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	pm, _ := PrepareRemember(RememberInput{Concept: "on-disk", Content: "staged on private disk file"}, clock)
	if _, err := st.Submit(ctx, full, pm); err != nil {
		t.Fatal(err)
	}

	snap, err := st.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.fs != nil || snap.stageDir == "" || filepath.Dir(snap.path) != snap.stageDir {
		_ = snap.Close()
		t.Fatalf("expected private OS disk staging for vfs.Default, got fs=%v stageDir=%q path=%q", snap.fs, snap.stageDir, snap.path)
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
	stageDir := snap.stageDir
	if err := snap.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("Close did not remove OS stageDir %q: err=%v", stageDir, err)
	}
}

func TestR4_K_LeaderNameIndependentFrameBudgetAndClampedMaxSingle(t *testing.T) {
	ctx := context.Background()
	auth := testSnapshotAuth(t)
	clock := policy.NewManualClock(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	clampedStore, err := Open(Options{
		Path:                  "r4-k-clamped",
		FS:                    vfs.NewMem(),
		Clock:                 clock,
		DatasetID:             datasetID,
		HistoryID:             historyID,
		MaxSingleCommandBytes: 32 * 1024 * 1024,
		GroupCommitDelay:      -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer clampedStore.Close()
	if clampedStore.queue.maxSingleBytes != DefaultMaxSingleCommandBytes {
		t.Fatalf("MaxSingleCommandBytes > 16 MiB must clamp to DefaultMaxSingleCommandBytes (%d), got %d", DefaultMaxSingleCommandBytes, clampedStore.queue.maxSingleBytes)
	}

	gateEntered := make(chan struct{})
	gateRelease := make(chan struct{})
	var gateOnce sync.Once
	leaderA, err := Open(Options{
		Path:                  "r4-k-leader-a",
		FS:                    vfs.NewMem(),
		Clock:                 clock,
		DatasetID:             datasetID,
		HistoryID:             historyID,
		SnapshotAuth:          auth,
		MaxSingleCommandBytes: 32 * 1024 * 1024,
		GroupCommitDelay:      5 * time.Millisecond,
		GroupCommitMaxReqs:    32,
		GroupCommitMaxBytes:   32 * 1024 * 1024,
		GrantVerifier: func(g policy.Grant, nowNs int64) error {
			if g.Principal() == "k-gate" {
				gateOnce.Do(func() { close(gateEntered) })
				<-gateRelease
			}
			return nil
		},
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "A",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leaderA.Close()

	leaderB, err := Open(Options{
		Path:             "r4-k-leader-b",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "A",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leaderB.Close()

	follower, err := Open(Options{
		Path:             "r4-k-follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "A",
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
	pv, _ := PrepareCreateVault("budget", clock)
	vc, err := leaderA.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})
	gateGrant, _ := policy.IssueGrant(policy.GrantSpec{Principal: "k-gate", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vcRes.VaultID, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	pProbe, _ := PrepareRemember(RememberInput{Concept: "p", Content: "p"}, clock)
	if _, err := leaderA.Submit(ctx, full, pProbe); err != nil {
		t.Fatal(err)
	}
	eProbe, ok, err := leaderA.ReplicationEntry(2)
	if err != nil || !ok {
		t.Fatalf("missing probe entry: ok=%v err=%v", ok, err)
	}
	singleBaseOpBytes := replicationEntryFrameBytes(eProbe) - int64(unsafe.Sizeof(codec.ReplicationEntry{}))

	const numDocs = 11
	const baseSummaryLen = 1_500_000
	fixedTotal := int64(unsafe.Sizeof(codec.ReplicationEntry{})) + int64(numDocs)*singleBaseOpBytes + int64(numDocs-1)*baseSummaryLen
	lastSummaryLen := int(int64(DefaultMaxSingleCommandBytes) - fixedTotal)
	if lastSummaryLen <= 0 || lastSummaryLen >= codec.MaxSingleRowBytes-4096 {
		t.Fatalf("unexpected computed lastSummaryLen=%d (singleBaseOpBytes=%d)", lastSummaryLen, singleBaseOpBytes)
	}

	preps := make([]*PreparedRemember, numDocs)
	padSummary := strings.Repeat("s", baseSummaryLen)
	for i := 0; i < numDocs; i++ {
		sum := padSummary
		if i == numDocs-1 {
			sum = strings.Repeat("s", lastSummaryLen)
		}
		p, err := PrepareRemember(RememberInput{Concept: "p", Content: "p", Summary: sum}, clock)
		if err != nil {
			t.Fatal(err)
		}
		preps[i] = p
	}

	pGate, _ := PrepareRemember(RememberInput{Concept: "g", Content: "g"}, clock)
	gateDone := make(chan error, 1)
	go func() {
		_, err := leaderA.Submit(ctx, gateGrant, pGate)
		gateDone <- err
	}()
	<-gateEntered

	var wg sync.WaitGroup
	errs := make([]error, numDocs)
	commits := make([]Commit, numDocs)
	for i := 0; i < numDocs; i++ {
		wg.Add(1)
		go func(idx int, cmd *PreparedRemember) {
			defer wg.Done()
			commits[idx], errs[idx] = leaderA.Submit(ctx, full, cmd)
		}(i, preps[i])
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		leaderA.queue.mu.Lock()
		queued := leaderA.queue.curEnvelopes
		leaderA.queue.mu.Unlock()
		if queued == numDocs {
			break
		}
		if time.Now().After(deadline) {
			close(gateRelease)
			t.Fatalf("timed out waiting for %d writes to queue; got %d", numDocs, queued)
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
			t.Fatalf("boundary write %d failed: %v", i, err)
		}
	}

	aMeta, _ := leaderA.ReplicationMeta()
	if aMeta.HeadSeq != 4 {
		t.Fatalf("expected all %d boundary writes grouped into single entry seq 4, got HeadSeq=%d", numDocs, aMeta.HeadSeq)
	}
	eBoundary, ok, err := leaderA.ReplicationEntry(4)
	if err != nil || !ok {
		t.Fatalf("missing boundary entry 4: ok=%v err=%v", ok, err)
	}
	if got := replicationEntryFrameBytes(eBoundary); got != DefaultMaxSingleCommandBytes {
		t.Fatalf("expected exact 16 MiB boundary entry (%d bytes), got %d bytes", DefaultMaxSingleCommandBytes, got)
	}

	peerA, _ := policy.IssuePeerGrant("A", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	for seq := uint64(1); seq <= 4; seq++ {
		e, _, _ := leaderA.ReplicationEntry(seq)
		if _, err := leaderB.Apply(ctx, peerA, e); err != nil {
			t.Fatalf("leaderB apply seq %d: %v", seq, err)
		}
	}

	longLeaderName := "BBBBBBBBBB"
	if err := leaderB.UpdateRole(ctx, RoleFence{
		Role:              RoleLeader,
		LeaderID:          longLeaderName,
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		ProvenHeadSeq:     4,
		ProvenHeadDigest:  eBoundary.EntryDigest,
	}); err != nil {
		t.Fatalf("promote longer-named leader B: %v", err)
	}

	if err := follower.UpdateRole(ctx, RoleFence{
		Role:              RoleFollower,
		LeaderID:          longLeaderName,
		Term:              2,
		HistoryID:         historyID,
		LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
	}); err != nil {
		t.Fatalf("move follower to longer-named leader B: %v", err)
	}
	peerB, _ := policy.IssuePeerGrant(longLeaderName, 2, historyID, clock.MonotonicNano()+int64(time.Hour))
	for seq := uint64(1); seq <= 4; seq++ {
		e, _, _ := leaderB.ReplicationEntry(seq)
		if _, err := follower.Apply(ctx, peerB, e); err != nil {
			t.Fatalf("default follower rejected 16 MiB entry seq %d from longer-named leader %q: %v", seq, longLeaderName, err)
		}
	}
}
