package policy_test

import (
	"errors"
	"testing"
	"time"
	"unsafe"

	"github.com/scrypster/muninndb/internal/v2/policy"
)

func TestZeroGrantAndPeerGrantAlwaysDeny(t *testing.T) {
	var zero policy.Grant
	if zero.Valid() {
		t.Fatalf("zero Grant must not be valid")
	}
	if err := zero.ValidAt(100); !errors.Is(err, policy.ErrInvalidGrant) {
		t.Fatalf("zero Grant ValidAt: got %v, want ErrInvalidGrant", err)
	}
	if err := zero.Allows(policy.OpRead, 100); !errors.Is(err, policy.ErrInvalidGrant) {
		t.Fatalf("zero Grant Allows: got %v, want ErrInvalidGrant", err)
	}

	var zeroPeer policy.PeerGrant
	if zeroPeer.Valid() {
		t.Fatalf("zero PeerGrant must not be valid")
	}
	if _, err := policy.IssuePeerGrant("", 1, [16]byte{1}, 500); !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("empty peer ID must fail: %v", err)
	}
	if _, err := policy.IssuePeerGrant("peer-1", 2, [16]byte{1}, 0); !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("zero monotonic deadline must fail: %v", err)
	}
	pg, err := policy.IssuePeerGrant("peer-1", 2, [16]byte{1}, 500)
	if err != nil || !pg.Valid() || pg.PeerID() != "peer-1" || pg.Term() != 2 || !pg.LiveAt(100) || pg.LiveAt(500) {
		t.Fatalf("valid PeerGrant failed: %+v (%v)", pg, err)
	}
	alive := true
	pgAuth, err := policy.IssuePeerGrantWithAuthority("peer-1", 2, [16]byte{1}, 500, func(int64) bool { return alive })
	if err != nil || !pgAuth.LiveAt(499) || pgAuth.LiveAt(500) {
		t.Fatalf("PeerGrant authority expiry failed: %+v (%v)", pgAuth, err)
	}
	alive = false
	if pgAuth.LiveAt(100) {
		t.Fatalf("PeerGrant liveCheck=false must deny")
	}

	var zeroRecovery policy.RecoveryGrant
	if zeroRecovery.Valid() || zeroRecovery.LiveAt(100) {
		t.Fatalf("zero RecoveryGrant must always deny")
	}
	if _, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        [16]byte{1},
		TargetDatasetID:  [16]byte{2},
		TargetSeq:        3,
		TargetDigest:     [32]byte{3},
		ContentDigest:    [32]byte{4},
		ProofsDigest:     [32]byte{5},
		ManifestDigest:   [32]byte{6},
		ClearHalt:        true,
		ValidUntilMonoNs: 0,
	}); !errors.Is(err, policy.ErrInvalidRecoveryGrant) {
		t.Fatalf("RecoveryGrant without finite deadline must fail: %v", err)
	}
	if _, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        [16]byte{1},
		TargetDatasetID:  [16]byte{2},
		TargetSeq:        3,
		TargetDigest:     [32]byte{3},
		ContentDigest:    [32]byte{4},
		ProofsDigest:     [32]byte{5},
		ClearHalt:        true,
		ValidUntilMonoNs: 500,
	}); !errors.Is(err, policy.ErrInvalidRecoveryGrant) {
		t.Fatalf("RecoveryGrant without ManifestDigest must fail: %v", err)
	}
	if _, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        [16]byte{1},
		TargetDatasetID:  [16]byte{2},
		TargetSeq:        3,
		TargetDigest:     [32]byte{3},
		ContentDigest:    [32]byte{4},
		ManifestDigest:   [32]byte{6},
		ClearHalt:        true,
		ValidUntilMonoNs: 500,
	}); !errors.Is(err, policy.ErrInvalidRecoveryGrant) {
		t.Fatalf("RecoveryGrant without ProofsDigest must fail: %v", err)
	}
	recLive := true
	rg, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "op",
		HistoryID:        [16]byte{1},
		TargetDatasetID:  [16]byte{2},
		TargetSeq:        3,
		TargetDigest:     [32]byte{3},
		ContentDigest:    [32]byte{4},
		ProofsDigest:     [32]byte{5},
		ManifestDigest:   [32]byte{6},
		ClearHalt:        true,
		AllowRollback:    true,
		ValidUntilMonoNs: 500,
		LiveCheck:        func(int64) bool { return recLive },
	})
	if err != nil || !rg.Valid() || !rg.LiveAt(499) || rg.LiveAt(500) || rg.ProofsDigest() != [32]byte{5} || rg.ManifestDigest() != [32]byte{6} {
		t.Fatalf("valid RecoveryGrant failed: %+v (%v)", rg, err)
	}
	recLive = false
	if rg.LiveAt(100) {
		t.Fatalf("revoked RecoveryGrant must deny")
	}
}

func TestGrantModeMatrixAndManualClock(t *testing.T) {
	ds := [16]byte{1}
	vid := [16]byte{2}
	inc := [16]byte{3}
	clock := policy.NewManualClock(1000)

	if _, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeFull, DatasetID: ds, VaultID: vid, OpClass: policy.OpMutate}); !errors.Is(err, policy.ErrInvalidGrant) {
		t.Fatalf("P2-1: vault-scoped grant without incarnation must be rejected, got %v", err)
	}
	if _, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeAdmin, DatasetID: ds, OpClass: policy.OpAdmin}); err != nil {
		t.Fatalf("dataset-level admin grant (VaultID=0) must succeed: %v", err)
	}

	if _, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeObserve, DatasetID: ds, VaultID: vid, Incarnation: inc, OpClass: policy.OpAppend}); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Observe mode must not issue OpAppend, got %v", err)
	}
	if _, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeAppend, DatasetID: ds, VaultID: vid, Incarnation: inc, OpClass: policy.OpMutate}); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Append mode must not issue OpMutate, got %v", err)
	}
	if _, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeWrite, DatasetID: ds, VaultID: vid, Incarnation: inc, OpClass: policy.OpRead}); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Write mode must not issue OpRead, got %v", err)
	}

	g, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "p",
		Mode:        policy.ModeFull,
		DatasetID:   ds,
		VaultID:     vid,
		Incarnation: inc,
		OpClass:     policy.OpMutate,
		HasExpiry:   true,
		ExpiresAtNs: clock.NowUnixNano() + int64(time.Second),
	})
	if err != nil || !g.Valid() {
		t.Fatalf("IssueGrant full failed: %v", err)
	}
	if err := g.Allows(policy.OpMutate, clock.NowUnixNano()); err != nil {
		t.Fatalf("expected Allows before expiry, got %v", err)
	}
	clock.Advance(2 * time.Second)
	if err := g.Allows(policy.OpRead, clock.NowUnixNano()); !errors.Is(err, policy.ErrGrantExpired) {
		t.Fatalf("expected ErrGrantExpired after advancing clock, got %v", err)
	}
}

func TestGrantConstructorsCloneSubstrings(t *testing.T) {
	makeBig := func(prefix string) (string, string) {
		b := make([]byte, len(prefix)+1024)
		copy(b, prefix)
		for i := len(prefix); i < len(b); i++ {
			b[i] = 'z'
		}
		big := string(b)
		return big, big[:len(prefix)]
	}

	ds := [16]byte{1}
	vid := [16]byte{2}
	inc := [16]byte{3}
	hist := [16]byte{4}

	bigPrincipal, subPrincipal := makeBig("user-1")
	g, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   subPrincipal,
		Mode:        policy.ModeFull,
		DatasetID:   ds,
		VaultID:     vid,
		Incarnation: inc,
		OpClass:     policy.OpMutate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if g.Principal() != subPrincipal {
		t.Fatalf("Grant principal mismatch: got %q want %q", g.Principal(), subPrincipal)
	}
	if unsafe.StringData(g.Principal()) == unsafe.StringData(bigPrincipal) {
		t.Fatalf("IssueGrant aliased caller backing string")
	}

	bigPeer, subPeer := makeBig("node-1")
	pg, err := policy.IssuePeerGrant(subPeer, 1, hist, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if pg.PeerID() != subPeer {
		t.Fatalf("PeerGrant peerID mismatch: got %q want %q", pg.PeerID(), subPeer)
	}
	if unsafe.StringData(pg.PeerID()) == unsafe.StringData(bigPeer) {
		t.Fatalf("IssuePeerGrant aliased caller backing string")
	}

	bigPeerAuth, subPeerAuth := makeBig("node-2")
	pgAuth, err := policy.IssuePeerGrantWithAuthority(subPeerAuth, 1, hist, 1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pgAuth.PeerID() != subPeerAuth {
		t.Fatalf("PeerGrantWithAuthority peerID mismatch: got %q want %q", pgAuth.PeerID(), subPeerAuth)
	}
	if unsafe.StringData(pgAuth.PeerID()) == unsafe.StringData(bigPeerAuth) {
		t.Fatalf("IssuePeerGrantWithAuthority aliased caller backing string")
	}

	bigOp, subOp := makeBig("ops-1")
	rg, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         subOp,
		HistoryID:        hist,
		TargetDatasetID:  ds,
		TargetSeq:        1,
		TargetDigest:     [32]byte{1},
		ContentDigest:    [32]byte{2},
		ProofsDigest:     [32]byte{3},
		ManifestDigest:   [32]byte{4},
		ValidUntilMonoNs: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rg.Operator() != subOp {
		t.Fatalf("RecoveryGrant operator mismatch: got %q want %q", rg.Operator(), subOp)
	}
	if unsafe.StringData(rg.Operator()) == unsafe.StringData(bigOp) {
		t.Fatalf("IssueRecoveryGrant aliased caller backing string")
	}
}
