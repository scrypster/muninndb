package replication

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

type Handoff struct {
	ID, From, Target string
	Term             uint64
	Final            Position
}

var ErrHandoffOutcomeUnknown = errors.New("handoff outcome unknown")

func (n *Node) Handoff(ctx context.Context, id, target string) (Handoff, error) {
	n.enter()
	if id == "" || target == n.cfg.ID || !n.members[target].candidate() || n.paused || !n.live() || n.state.Term == math.MaxUint64 || n.cfg.AutoTakeoverDisabled {
		n.leave()
		return Handoff{}, ErrFenced
	}
	h := Handoff{ID: id, From: n.cfg.ID, Target: target, Term: n.state.Term + 1}
	n.paused = true
	var drain chan struct{}
	if n.accepted > 0 {
		drain = n.drained
	}
	n.leave()
	unknown := func(cause error) (Handoff, error) {
		n.enter()
		defer n.leave()
		if n.state.Term < h.Term {
			n.fence()
			s := n.state
			s.Pending = h
			cause = errors.Join(cause, n.save(s))
		}
		return h, fmt.Errorf("%w: %s term %d: %w", ErrHandoffOutcomeUnknown, id, h.Term, cause)
	}
	if drain != nil {
		select {
		case <-ctx.Done():
			return unknown(ctx.Err())
		case <-drain:
		}
	}
	n.enter()
	h.Final = n.state.Head
	n.leave()
	r, err := n.call(ctx, target, Request{Op: Confirm, Handoff: h})
	if err != nil {
		return unknown(err)
	}
	if r.State.Applied != h.Final || r.State.LeaderTerm != h.Term-1 || !r.State.eligible() {
		return unknown(ErrPosition)
	}
	n.enter()
	if !n.live() || n.state.Term != h.Term-1 || n.state.Head != h.Final {
		n.leave()
		return unknown(ErrFenced)
	}
	s := n.state
	s.Pending = h
	err = n.save(s)
	n.fence()
	n.leave()
	if err != nil {
		return unknown(err)
	}
	r, err = n.call(ctx, target, Request{Op: Transfer, Handoff: h})
	if err != nil {
		return unknown(err)
	}
	if !r.State.completedHandoff(h) {
		return unknown(ErrPosition)
	}
	return h, n.recordOutcome(h, true)
}

func (n *Node) confirm(ctx context.Context, peer string, key Digest, q Request) (Reply, error) {
	h := q.Handoff
	if h.Term == 0 || peer != h.From || n.cfg.ID != h.Target || h.ID == "" || !n.members[n.cfg.ID].candidate() {
		return Reply{}, ErrFenced
	}
	if err := n.CatchUp(ctx, peer); err != nil {
		return Reply{}, err
	}
	n.enter()
	defer n.leave()
	if !n.authenticated(peer, key) || !n.following.live(n) || !n.state.eligible() || n.state.Applied != h.Final || n.state.Term != h.Term-1 {
		return Reply{}, ErrPosition
	}
	return Reply{State: n.state}, nil
}

func (n *Node) receiveHandoff(ctx context.Context, peer string, key Digest, h Handoff) (Reply, error) {
	n.enter()
	valid := h.ID != "" && h.From == peer && h.Target == n.cfg.ID && h.Term > n.state.Term && h.Term-1 == n.state.LeaderTerm && peer == n.state.LeaderID && n.state.Head == h.Final
	n.leave()
	if !valid {
		return Reply{}, ErrPosition
	}
	drift := time.Duration(n.cfg.MaxClockDriftPPM)
	wait := (n.cfg.GrantDuration*(1000000+drift) + 999999 - drift) / (1000000 - drift)
	if err := n.clock.Wait(ctx, wait); err != nil {
		return Reply{}, err
	}
	if !n.authenticated(peer, key) {
		return Reply{}, ErrAuthentication
	}
	if err := n.elect(ctx, h.Term, h, false); err != nil {
		return Reply{}, err
	}
	s, _ := n.Status()
	return Reply{State: s}, nil
}

func (s State) completedHandoff(h Handoff) bool {
	return s.Completed == h || slices.Contains(s.PreviousCompletions[:], h)
}

func (s *State) completeHandoff(h Handoff) {
	copy(s.PreviousCompletions[1:], s.PreviousCompletions[:])
	s.PreviousCompletions[0] = s.Completed
	s.Completed = h
}

func (n *Node) resolve(peer string, h Handoff) (Reply, error) {
	if h.ID == "" || h.Term == 0 || h.From != peer || h.Target != n.cfg.ID || !n.members[peer].candidate() || !n.members[n.cfg.ID].candidate() {
		return Reply{}, ErrPosition
	}
	s := n.state
	if s.completedHandoff(h) || s.Term > h.Term {
		return Reply{State: s}, nil
	}
	if n.campaigning.Load() {
		return Reply{}, ErrHandoffOutcomeUnknown
	}
	if s.Term < h.Term {
		if n.live() || s.LeaderTerm == h.Term-1 && s.LeaderID != peer {
			return Reply{}, ErrFenced
		}
		n.fence()
		s.Term = h.Term
		s.VotedFor = ""
		if err := n.save(s); err != nil {
			return Reply{}, err
		}
	}
	return Reply{State: s}, nil
}

func (n *Node) ResolveHandoff(ctx context.Context, id string, term uint64) error {
	if id == "" || term == 0 {
		return ErrPosition
	}
	n.enter()
	s := n.state
	n.leave()
	if s.Completed.ID == id && s.Completed.Term == term || s.Resolved.ID == id && s.Resolved.Term == term {
		return nil
	}
	h := s.Pending
	if h.ID != id || h.Term != term {
		return ErrHandoffOutcomeUnknown
	}
	r, err := n.call(ctx, h.Target, Request{Op: Resolve, Handoff: h})
	if err != nil || r.State.HistoryID != s.HistoryID || r.State.Term < h.Term {
		return errors.Join(ErrHandoffOutcomeUnknown, err)
	}
	return n.recordOutcome(h, r.State.completedHandoff(h))
}

func (s *State) resolvePending(completed bool) {
	h := s.Pending
	if completed {
		s.completeHandoff(h)
	}
	s.Resolved = h
	s.Pending = Handoff{}
}

func (n *Node) recordOutcome(h Handoff, completed bool) error {
	n.enter()
	defer n.leave()
	s := n.state
	if s.Resolved == h {
		return nil
	}
	if s.Pending != h {
		return ErrHandoffOutcomeUnknown
	}
	if s.Term < h.Term {
		s.Term = h.Term
		s.VotedFor = ""
	}
	s.resolvePending(completed)
	return n.save(s)
}
