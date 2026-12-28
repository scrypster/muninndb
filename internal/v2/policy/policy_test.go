package policy_test

import (
	"errors"
	"testing"
	"time"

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
	if _, err := policy.IssuePeerGrant("", 1, [16]byte{1}); !errors.Is(err, policy.ErrInvalidPeerGrant) {
		t.Fatalf("empty peer ID must fail: %v", err)
	}
	pg, err := policy.IssuePeerGrant("peer-1", 2, [16]byte{1})
	if err != nil || !pg.Valid() || pg.PeerID() != "peer-1" || pg.Term() != 2 {
		t.Fatalf("valid PeerGrant failed: %+v (%v)", pg, err)
	}
}

func TestGrantModeMatrixAndManualClock(t *testing.T) {
	ds := [16]byte{1}
	vid := [16]byte{2}
	clock := policy.NewManualClock(1000)

	if _, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeObserve, DatasetID: ds, VaultID: vid, OpClass: policy.OpAppend}); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Observe mode must not issue OpAppend, got %v", err)
	}
	if _, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeAppend, DatasetID: ds, VaultID: vid, OpClass: policy.OpMutate}); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Append mode must not issue OpMutate, got %v", err)
	}
	if _, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeWrite, DatasetID: ds, VaultID: vid, OpClass: policy.OpRead}); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Write mode must not issue OpRead, got %v", err)
	}

	g, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "p",
		Mode:        policy.ModeFull,
		DatasetID:   ds,
		VaultID:     vid,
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
