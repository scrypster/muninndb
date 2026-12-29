package replication

import (
	"context"
	"crypto/hmac"
	"errors"
	"time"
)

var ErrRediscover = errors.New("leader heartbeat expired, rediscover leader")

type stream struct {
	leader  string
	session Digest
	term    uint64
	until   time.Duration
}

func (s stream) live(n *Node) bool {
	return s.liveFor(n, n.state)
}
func (s stream) liveFor(n *Node, state State) bool {
	return s.term == state.Term && s.leader == state.LeaderID && n.authenticated(s.leader, s.session) && n.clock.Mono() < s.until
}

func (n *Node) fetch(ctx context.Context, peer string, p Position) (Reply, error) {
	if !n.live() || peer == n.cfg.ID || n.members[peer] == Sentinel {
		return Reply{}, ErrFenced
	}
	r := Reply{State: n.state}
	if !n.proven(p) {
		r.Conflict = true
	} else {
		r.ProvenPrefix = &p
		retention, err := n.log.Retention()
		if err != nil {
			return Reply{}, err
		}
		if err := n.syncAck(retention, peer, p); err != nil {
			return Reply{}, err
		}
		if p != n.state.Head {
			if p.Seq < retention.Floor.Seq {
				r.Snapshot, err = n.snapshot(ctx)
				if err != nil {
					return Reply{}, err
				}
				if !n.live() || n.state.Term != r.State.Term {
					r.Snapshot.Close()
					return Reply{}, ErrFenced
				}
			} else {
				e, err := n.log.Entry(p.Seq + 1)
				if err != nil {
					return Reply{}, err
				}
				r.Entry = &e
			}
		}
	}
	r.Remaining = int64(n.authority.LeaseUntilMono - n.clock.Mono())
	if r.Remaining <= 0 {
		if r.Snapshot != nil {
			r.Snapshot.Close()
		}
		return Reply{}, ErrFenced
	}
	return r, nil
}

func (n *Node) CatchUp(ctx context.Context, leader string) error {
	if n.members[n.cfg.ID] == Sentinel || !n.members[leader].candidate() || leader == n.cfg.ID {
		return ErrFenced
	}
	select {
	case n.pulling <- struct{}{}:
		defer func() { <-n.pulling }()
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n.enter()
		before := n.state
		blocked := n.failed || n.live() || before.Incomplete || before.Applied.Seq > before.Head.Seq || before.Applied.Seq == before.Head.Seq && before.Applied != before.Head
		n.leave()
		if blocked {
			return ErrFenced
		}
		key, ok := n.sessions.Load(leader)
		if !ok {
			return ErrAuthentication
		}
		start := n.clock.Mono()
		r, err := n.call(ctx, leader, Request{Op: Fetch, Position: before.Head})
		if err != nil {
			return err
		}
		if r.Snapshot != nil && n.clock.Mono() >= deadline(start, n.conservative(time.Duration(r.Remaining))) {
			start = n.clock.Mono()
			heartbeat, err := n.call(ctx, leader, Request{Op: Validate, Term: r.State.Term, Position: r.State.Head})
			if err != nil {
				r.Snapshot.Close()
				return err
			}
			r.Remaining = heartbeat.Remaining
		}
		link := stream{leader, key.(Digest), r.State.Term, deadline(start, n.conservative(time.Duration(r.Remaining)))}
		done, err := n.receive(ctx, link, before, r)
		if r.Snapshot != nil {
			r.Snapshot.Close()
		}
		if err != nil || done {
			return err
		}
	}
}

func (n *Node) receive(ctx context.Context, link stream, before State, r Reply) (bool, error) {
	n.enter()
	defer n.leave()
	s := r.State
	if n.failed || n.state != before || n.live() || s.LeaderID != link.leader || s.Term != s.LeaderTerm || s.Term < before.Term || s.Term == before.Term && before.VotedFor != "" && before.VotedFor != link.leader || s.HistoryID != before.HistoryID || s.BarrierID != n.policy || !s.eligible() {
		return false, ErrFenced
	}
	if r.Remaining <= 0 || time.Duration(r.Remaining) > n.cfg.GrantDuration || n.clock.Mono() >= link.until || !n.authenticated(link.leader, link.session) {
		return false, ErrRediscover
	}
	if r.Conflict || s.Head.Seq < before.Head.Seq || s.Head.Seq == before.Head.Seq && s.Head != before.Head {
		return false, n.halt()
	}
	if r.ProvenPrefix == nil || *r.ProvenPrefix != before.Head {
		return false, ErrPosition
	}
	var m Manifest
	if r.Snapshot != nil {
		m = r.Snapshot.Manifest()
		if m.Position != s.Head || before.Head.Seq >= s.Head.Seq {
			return false, ErrPosition
		}
	}
	local := before
	local.Applied = before.Head
	local.Term = s.Term
	if n.members[n.cfg.ID] != Observer {
		local.VotedFor = link.leader
	}
	if local.Pending.ID != "" && s.Term >= local.Pending.Term {
		local.resolvePending(s.completedHandoff(local.Pending))
	}
	local.LeaderID = link.leader
	local.LeaderTerm = s.Term
	local.BarrierID = n.policy
	local.UnknownLoss = s.UnknownLoss
	local.Repairing = before.Head != s.Head
	if r.Snapshot != nil {
		local.InstallingSnapshot = true
	} else {
		local.InstallingSnapshot = false
		local.Halted = false
	}
	if r.Snapshot == nil && !before.Halted && local.Head != s.Head && r.Entry != nil {
		previous := n.following
		n.following = link
		err := n.apply(ctx, link, *r.Entry, local)
		if err != nil && n.following == link {
			n.following = previous
		}
		return false, err
	}
	if local != before {
		if err := n.save(local); err != nil {
			return false, err
		}
	}
	n.following = link
	if r.Snapshot != nil {
		n.leave()
		err := n.install(ctx, link, local, r.Snapshot, m)
		n.enter()
		return false, err
	}
	if before.Halted {
		if !link.live(n) {
			return false, errors.Join(ErrRediscover, n.halt())
		}
		n.sink.Publish(local)
	}
	if local.Head == s.Head {
		if !link.live(n) {
			return false, ErrRediscover
		}
		return true, nil
	}
	if r.Entry == nil {
		return false, ErrGap
	}
	return false, n.apply(ctx, link, *r.Entry, local)
}

func (n *Node) Apply(ctx context.Context, peer string, key Digest, leaderTerm uint64, e Entry) (Position, error) {
	n.enter()
	defer n.leave()
	if n.following.term != leaderTerm || n.following.leader != peer || !hmac.Equal(n.following.session[:], key[:]) || !n.authenticated(peer, key) {
		return Position{}, ErrAuthentication
	}
	if err := n.apply(ctx, n.following, e, n.state); err != nil {
		return Position{}, err
	}
	return n.state.Applied, nil
}

func (n *Node) apply(ctx context.Context, link stream, e Entry, s State) error {
	valid := func() bool { return !n.failed && n.following == link && link.liveFor(n, s) }
	if !valid() {
		return ErrRediscover
	}
	if s.Halted || s.InstallingSnapshot || s.Incomplete || s.Head != s.Applied {
		return ErrHalted
	}
	if !e.valid() || e.HistoryID != s.HistoryID || e.Term > link.term {
		return ErrCorrupt
	}
	if e.Seq <= s.Head.Seq {
		if !n.proven(e.Position) {
			return n.halt()
		}
		return nil
	}
	if e.Seq != s.Head.Seq+1 {
		s.Repairing = true
		return errors.Join(ErrGap, n.save(s))
	}
	if e.PrevDigest != s.Head.Digest {
		return n.halt()
	}
	_, err := n.commit(ctx, e, s, valid)
	return err
}
