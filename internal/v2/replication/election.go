package replication

import (
	"context"
	"errors"
	"fmt"
	"time"
)

func (n *Node) vote(candidate string, q Request) error {
	role := n.members[n.cfg.ID]
	s := n.state
	if !n.members[candidate].candidate() || role == Observer || q.Term == 0 || q.Term < s.Term || q.Op == Freeze && role == Sentinel {
		return ErrFenced
	}
	same := q.Term == s.Term && s.VotedFor == candidate
	now := n.clock.Mono()
	if now < n.restartUntil || !same && q.Term == s.Term || now < n.grantUntil && q.Term != n.grantedTerm {
		return ErrFenced
	}
	if !same {
		n.fence()
		s.Term = q.Term
		s.VotedFor = candidate
		if err := n.save(s); err != nil {
			return err
		}
	}
	if q.Op == Grant {
		n.grantedTerm = q.Term
		n.grantUntil = deadline(n.clock.Mono(), n.cfg.GrantDuration)
	}
	return nil
}

func (n *Node) preferPeer(id string, peer State) bool {
	return peer.Head == n.state.Head && peer.LeaderTerm == n.state.LeaderTerm && peer.eligible() && peer.Pending.ID == "" && id < n.cfg.ID
}

func (s State) resumingLeadership(id string) bool {
	return s.LeaderID == id && s.Resolved.Term > s.LeaderTerm && s.Resolved != s.Completed
}

func (n *Node) ShouldCampaign(peers map[string]State) bool {
	n.enter()
	defer n.leave()
	if n.state.BarrierID != n.policy {
		return n.members[n.cfg.ID] == Cortex
	}
	if n.state.resumingLeadership(n.cfg.ID) {
		return true
	}
	for id, peer := range peers {
		if !n.members[id].candidate() || !peer.eligible() || peer.Pending.ID != "" {
			continue
		}
		if peer.LeaderTerm > n.state.LeaderTerm ||
			peer.LeaderTerm == n.state.LeaderTerm && peer.Head.Seq > n.state.Head.Seq ||
			n.preferPeer(id, peer) {
			return false
		}
	}
	return n.members[n.cfg.ID].candidate()
}

func (n *Node) Promote(ctx context.Context, term uint64) error {
	return n.elect(ctx, term, Handoff{}, false)
}

func (n *Node) PromoteExternallyFenced(ctx context.Context, term uint64) error {
	if n.cfg.VerifyExternalFence == nil {
		return ErrExternalFence
	}
	if err := n.cfg.VerifyExternalFence(ctx, n.cfg.ID, term); err != nil {
		return err
	}
	return n.elect(ctx, term, Handoff{}, true)
}

func (n *Node) quorum(ctx context.Context, term uint64) (time.Duration, error) {
	until := deadline(n.clock.Mono(), n.conservative(n.cfg.GrantDuration))
	votes := 0
	for _, m := range n.cfg.Members {
		if m.Role == Observer {
			continue
		}
		r, err := n.call(ctx, m.ID, Request{Op: Grant, Term: term})
		if err == nil && r.State.Term == term && r.State.VotedFor == n.cfg.ID {
			votes++
		}
		if m.ID == n.cfg.ID && err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if votes <= n.voters/2 || n.clock.Mono() >= until {
		return 0, ErrQuorum
	}
	return until, nil
}

func (n *Node) elect(ctx context.Context, term uint64, h Handoff, external bool) error {
	if !n.campaigning.CompareAndSwap(false, true) {
		return ErrFenced
	}
	defer n.campaigning.Store(false)
	if n.cfg.AutoTakeoverDisabled && !external {
		return ErrExternalFence
	}
	n.enter()
	before := n.state
	blocked := n.failed || n.live() || before.Pending.ID != "" || !before.eligible() || !n.members[n.cfg.ID].candidate() || term <= before.Term
	n.leave()
	if blocked {
		return ErrFenced
	}
	bootstrap := before.BarrierID != n.policy
	if bootstrap {
		if n.members[n.cfg.ID] != Cortex {
			return ErrBarrier
		}
		var canonical Digest
		for _, m := range n.cfg.Members {
			r, err := n.call(ctx, m.ID, Request{Op: Barrier})
			if err != nil {
				return fmt.Errorf("%w: %s: %w", ErrBarrier, m.ID, err)
			}
			if m.Role == Sentinel {
				continue
			}
			if r.CanonicalDigest == (Digest{}) || canonical != (Digest{}) && canonical != r.CanonicalDigest {
				return fmt.Errorf("%w: replicated data differs on %s", ErrBarrier, m.ID)
			}
			canonical = r.CanonicalDigest
		}
	}
	until, err := n.quorum(ctx, term)
	if err != nil {
		return err
	}
	positions := make(map[string]State)
	for _, m := range n.cfg.Members {
		if !m.Role.candidate() {
			continue
		}
		r, err := n.call(ctx, m.ID, Request{Op: Freeze, Term: term})
		if err != nil {
			if m.ID == before.LeaderID && (errors.Is(err, ErrUnavailable) || errors.Is(err, ErrAuthentication)) {
				continue
			}
			return fmt.Errorf("%w: %s: %w", ErrPosition, m.ID, err)
		}
		s := r.State
		if s.Term != term || s.VotedFor != n.cfg.ID || s.HistoryID != before.HistoryID || s.LeaderTerm > before.LeaderTerm || s.LeaderTerm == before.LeaderTerm && s.LeaderID != before.LeaderID {
			return ErrPosition
		}
		positions[m.ID] = s
	}
	n.enter()
	defer n.leave()
	if n.failed || n.state != positions[n.cfg.ID] || !n.state.eligible() || n.state.Pending.ID != "" {
		return ErrFenced
	}
	if h.ID != "" && (n.state.Head != h.Final || h.From != before.LeaderID || h.Term != term || h.Target != n.cfg.ID) {
		return ErrPosition
	}
	delete(positions, n.cfg.ID)
	automatic := !bootstrap && !before.resumingLeadership(n.cfg.ID) && h.ID == ""
	for id, s := range positions {
		if !n.proven(s.Head) || s.Applied.Seq > s.Head.Seq || s.Applied != s.Head && !n.proven(s.Applied) {
			return fmt.Errorf("%w: %s", ErrPosition, id)
		}
		if automatic && n.preferPeer(id, s) {
			return fmt.Errorf("%w: prefer %s", ErrPosition, id)
		}
	}
	_, leaderFrozen := positions[before.LeaderID]
	retainPriorHead := !leaderFrozen && before.LeaderID != "" && before.LeaderID != n.cfg.ID && n.state.Head != (Position{})
	if len(positions) > 0 || retainPriorHead {
		retention, err := n.log.Retention()
		if err != nil {
			return err
		}
		for id, s := range positions {
			if err := n.syncAck(retention, id, s.Head); err != nil {
				return err
			}
		}
		if retainPriorHead {
			if err := n.syncAck(retention, before.LeaderID, n.state.Head); err != nil {
				return err
			}
		}
	}
	if n.clock.Mono() >= until || ctx.Err() != nil {
		return ErrQuorum
	}
	s := n.state
	s.Repairing = false
	s.LeaderID = n.cfg.ID
	s.LeaderTerm = term
	s.BarrierID = n.policy
	s.UnknownLoss = s.UnknownLoss || !bootstrap && h.ID == "" && before.LeaderID != n.cfg.ID
	if h.ID != "" {
		s.completeHandoff(h)
	}
	if err := n.save(s); err != nil {
		return err
	}
	if n.clock.Mono() >= until {
		return ErrQuorum
	}
	n.authority = AuthoritySnapshot{n.cfg.ID, term, s.HistoryID, until}
	n.paused = false
	return nil
}

func (n *Node) Renew(ctx context.Context) error {
	a, err := n.Authority()
	if err != nil {
		return err
	}
	until, err := n.quorum(ctx, a.Term)
	if err != nil {
		return err
	}
	n.enter()
	defer n.leave()
	if !n.live() || n.authority != a || n.paused || n.clock.Mono() >= until {
		return ErrFenced
	}
	n.authority.LeaseUntilMono = until
	return nil
}
