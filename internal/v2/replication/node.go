package replication

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrFenced        = errors.New("no live write authority")
	ErrQuorum        = errors.New("no live majority")
	ErrPosition      = errors.New("missing or incomparable durable history")
	ErrHalted        = errors.New("replication halted")
	ErrBarrier       = errors.New("cluster upgrade barrier incomplete")
	ErrExternalFence = errors.New("externally verified fencing required")
	ErrUnavailable   = errors.New("peer unreachable")
)

type Clock interface {
	Mono() time.Duration
	Wait(context.Context, time.Duration) error
}

type Member struct {
	ID   string
	Role Role
}

type Policy struct {
	ClusterID            string
	MembershipGen        uint64
	ManifestDigest       Digest
	HistoryID            [16]byte
	Anchor               Position
	Members              []Member
	GrantDuration        time.Duration
	MaxClockDriftPPM     uint32
	AutoTakeoverDisabled bool
}

type Config struct {
	Policy
	ID                  string
	Secret              []byte
	VerifyExternalFence func(context.Context, string, uint64) error
}

type Position struct {
	Seq    uint64
	Digest Digest
}

func (p Position) valid() bool { return p.Digest != (Digest{}) || p.Seq == 0 }

type State struct {
	Term                                              uint64
	VotedFor                                          string
	LeaderID                                          string
	LeaderTerm                                        uint64
	HistoryID                                         [16]byte
	Applied, Head, Baseline                           Position
	Halted, InstallingSnapshot, Incomplete, Repairing bool
	BarrierID                                         Digest
	UnknownLoss                                       bool
	Pending, Completed, Resolved                      Handoff
	PreviousCompletions                               [4]Handoff
}

func (s State) eligible() bool {
	return !s.Halted && !s.InstallingSnapshot && !s.Incomplete && s.Head == s.Applied && s.Head.valid()
}

type StateStore interface {
	Load() (State, error)
	SyncState(State) error
}

type AuthoritySnapshot struct {
	LeaderID       string
	Term           uint64
	HistoryID      [16]byte
	LeaseUntilMono time.Duration
}

type Node struct {
	cfg                      Config
	members                  map[string]Role
	policy                   Digest
	voters                   int
	clock                    Clock
	transport                PeerTransport
	store                    StateStore
	sink                     StorageSink
	log                      LogStore
	sessions                 sync.Map
	serial                   chan struct{}
	campaigning              atomic.Bool
	pulling                  chan struct{}
	state                    State
	failed                   bool
	grantUntil, restartUntil time.Duration
	grantedTerm              uint64
	authority                AuthoritySnapshot
	following                stream
	paused                   bool
	accepted                 int
	drained                  chan struct{}
}

func New(c Config, clock Clock, store StateStore, sink StorageSink, log LogStore, transport PeerTransport) (*Node, error) {
	invalid := errors.New("invalid replication membership, upgrade anchor or lease policy")
	if c.ClusterID == "" || c.MembershipGen == 0 || c.ManifestDigest == (Digest{}) || c.HistoryID == ([16]byte{}) || !c.Anchor.valid() || len(c.Secret) < 32 || c.GrantDuration <= 0 || c.GrantDuration > math.MaxInt64/2000000 || c.MaxClockDriftPPM >= 1000000 || clock == nil || store == nil || transport == nil {
		return nil, invalid
	}
	c.Secret = bytes.Clone(c.Secret)
	c.Members = slices.Clone(c.Members)
	slices.SortFunc(c.Members, func(a, b Member) int { return bytes.Compare([]byte(a.ID), []byte(b.ID)) })
	members := make(map[string]Role)
	var primary string
	voters := 0
	for _, m := range c.Members {
		if m.ID == "" || members[m.ID] != RoleUnknown || m.Role < Cortex || m.Role > Observer {
			return nil, invalid
		}
		members[m.ID] = m.Role
		if m.Role == Cortex {
			if primary != "" {
				return nil, invalid
			}
			primary = m.ID
		}
		if m.Role != Observer {
			voters++
		}
	}
	role := members[c.ID]
	if primary == "" || role == RoleUnknown || role != Sentinel && (sink == nil || log == nil) {
		return nil, invalid
	}
	manifest, err := json.Marshal(c.Policy)
	if err != nil {
		return nil, err
	}
	s, err := store.Load()
	if err != nil {
		return nil, err
	}
	policy := sha256.Sum256(manifest)
	if s.HistoryID != c.HistoryID || s.BarrierID != (Digest{}) && s.BarrierID != policy || s.LeaderTerm > s.Term || s.LeaderID != "" && !members[s.LeaderID].candidate() || s.VotedFor != "" && !members[s.VotedFor].candidate() {
		return nil, ErrBarrier
	}
	n := &Node{cfg: c, members: members, policy: policy, voters: voters, clock: clock, transport: transport, store: store, sink: sink, log: log, state: s, serial: make(chan struct{}, 1), pulling: make(chan struct{}, 1), paused: true}
	if s.Term != 0 {
		n.restartUntil = deadline(clock.Mono(), c.GrantDuration)
	}
	return n, nil
}

func deadline(start, d time.Duration) time.Duration {
	if start > math.MaxInt64-d {
		return math.MaxInt64
	}
	return start + d
}

func (n *Node) conservative(d time.Duration) time.Duration {
	drift := time.Duration(n.cfg.MaxClockDriftPPM)
	return d * (1000000 - drift) / (1000000 + drift)
}

func (n *Node) enter() { n.serial <- struct{}{} }
func (n *Node) leave() { <-n.serial }

func (n *Node) save(s State) error {
	if n.failed {
		return ErrFenced
	}
	if err := n.store.SyncState(s); err != nil {
		n.failed = true
		n.fence()
		return err
	}
	n.state = s
	return nil
}

func (n *Node) fence() {
	n.authority = AuthoritySnapshot{}
	n.following = stream{}
	n.paused = true
}

func (n *Node) live() bool {
	a := n.authority
	if n.failed || a.LeaderID != n.cfg.ID || a.Term != n.state.Term || a.HistoryID != n.state.HistoryID || n.clock.Mono() >= a.LeaseUntilMono {
		n.authority = AuthoritySnapshot{}
		return false
	}
	return true
}

func (n *Node) Authority() (AuthoritySnapshot, error) {
	n.enter()
	defer n.leave()
	if !n.live() {
		return AuthoritySnapshot{}, ErrFenced
	}
	return n.authority, nil
}

func (n *Node) FollowerAuthority() (AuthoritySnapshot, error) {
	n.enter()
	defer n.leave()
	if n.failed || n.live() || !n.following.live(n) || !n.state.eligible() || n.state.Repairing {
		return AuthoritySnapshot{}, ErrFenced
	}
	return AuthoritySnapshot{
		LeaderID:       n.following.leader,
		Term:           n.following.term,
		HistoryID:      n.cfg.HistoryID,
		LeaseUntilMono: n.following.until,
	}, nil
}

func (n *Node) Status() (State, int) {
	n.enter()
	defer n.leave()
	code := http.StatusOK
	if n.failed || n.state.Repairing || !n.state.eligible() || n.members[n.cfg.ID] != Sentinel && (n.state.BarrierID != n.policy || !n.live() && !n.following.live(n)) {
		code = http.StatusServiceUnavailable
	}
	return n.state, code
}

func (n *Node) handle(ctx context.Context, peer string, key Digest, q Request) (Reply, error) {
	if q.HistoryID != n.cfg.HistoryID {
		return Reply{}, ErrPosition
	}
	if q.Op == Transfer {
		return n.receiveHandoff(ctx, peer, key, q.Handoff)
	}
	if q.Op == Confirm {
		return n.confirm(ctx, peer, key, q)
	}
	n.enter()
	defer n.leave()
	if n.failed || peer != n.cfg.ID && !n.authenticated(peer, key) {
		return Reply{}, ErrFenced
	}
	switch q.Op {
	case Validate:
		if n.members[peer] == Sentinel || !n.live() || n.state.Term != q.Term || !n.proven(q.Position) {
			return Reply{}, ErrPosition
		}
		return Reply{State: n.state, Remaining: int64(n.authority.LeaseUntilMono - n.clock.Mono())}, nil
	case Fetch:
		return n.fetch(ctx, peer, q.Position)
	case Resolve:
		return n.resolve(peer, q.Handoff)
	case Barrier:
		if n.members[peer] != Cortex || n.members[n.cfg.ID] != Sentinel && (!n.state.eligible() || n.state.Head != n.cfg.Anchor) {
			return Reply{}, ErrBarrier
		}
		if n.members[n.cfg.ID] != Sentinel {
			snap, err := n.snapshot(ctx)
			if err != nil {
				return Reply{}, err
			}
			defer snap.Close()
			return Reply{CanonicalDigest: snap.Manifest().Digest}, nil
		}
	case Grant, Freeze:
		if err := n.vote(peer, q); err != nil {
			return Reply{}, err
		}
	default:
		return Reply{}, ErrAuthentication
	}
	return Reply{State: n.state}, nil
}
