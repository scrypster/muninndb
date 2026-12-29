package replication

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"iter"
	"sync"
	"testing"
	"time"
)

func TestLostHandoffReply(t *testing.T) {
	net := cluster(t, Member{"b", Lobe}, Member{"s", Sentinel})
	net.start(t)
	c, b := net.nodes["c"], net.nodes["b"]
	p := write(t, c, "last")
	net.drop = Transfer
	net.intercept = func(from, to string, q Request, _ *Reply) {
		if q.Op == Confirm {
			if _, err := c.Admit(); !errors.Is(err, ErrFenced) {
				t.Fatal("admission open during handoff")
			}
		}
	}
	h, err := c.Handoff(t.Context(), "transfer", "b")
	want(t, err, ErrHandoffOutcomeUnknown)
	if h.Final != p || h.Term != 2 || h.ID != "transfer" {
		t.Fatal(h)
	}
	if p := write(t, b, "new term"); p.Seq != 2 {
		t.Fatal(p)
	}
	_, err = c.Admit()
	want(t, err, ErrFenced)
	net.restart(t, "c")
	c = net.nodes["c"]
	want(t, c.Promote(t.Context(), 3), ErrFenced)
	want(t, c.ResolveHandoff(t.Context(), h.ID, h.Term+1), ErrHandoffOutcomeUnknown)
	must(t, c.ResolveHandoff(t.Context(), h.ID, h.Term))
	_, err = c.Admit()
	want(t, err, ErrFenced)
	s, err := net.disks["c"].Load()
	must(t, err)
	if s.Pending.ID != "" || s.Completed != h {
		t.Fatal(s)
	}
}

func TestHandoffDrainsAcceptedBatches(t *testing.T) {
	net := cluster(t)
	net.start(t)
	c := net.nodes["c"]
	const count = 200
	accepted := make([]*Admission, count)
	for i := range accepted {
		a, err := c.Admit()
		must(t, err)
		accepted[i] = a
	}
	results := make(chan error, count)
	var group sync.WaitGroup
	for _, a := range accepted {
		group.Go(func() { _, err := a.Commit(t.Context(), proposal("work")); results <- err })
	}
	h, err := c.Handoff(t.Context(), "drain", "a")
	group.Wait()
	must(t, err)
	for range count {
		must(t, <-results)
	}
	if h.Final.Seq != count {
		t.Fatal(h)
	}
	s, _ := net.nodes["a"].Status()
	if s.Head != h.Final || s.Completed != h {
		t.Fatal(s)
	}
}

func TestHandoffDrainTimeout(t *testing.T) {
	net := cluster(t)
	net.start(t)
	c := net.nodes["c"]
	a, err := c.Admit()
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h, err := c.Handoff(ctx, "timeout", "a")
	want(t, err, ErrHandoffOutcomeUnknown)
	_, err = a.Commit(t.Context(), nil)
	want(t, err, ErrFenced)
	_, err = c.Admit()
	want(t, err, ErrFenced)
	checkAbortedHandoff(t, net, h)
}

func checkAbortedHandoff(t *testing.T, net *network, h Handoff) {
	t.Helper()
	c := net.nodes["c"]
	must(t, c.ResolveHandoff(t.Context(), h.ID, h.Term))
	s, err := net.disks["c"].Load()
	must(t, err)
	if s.Pending != (Handoff{}) || s.Completed == h {
		t.Fatal(s)
	}
	_, err = c.Admit()
	want(t, err, ErrFenced)
	net.restart(t, "a")
	net.advance(grant)
	if _, err := c.call(t.Context(), "a", Request{Op: Transfer, Handoff: h}); err == nil {
		t.Fatal("delayed transfer succeeded")
	}
	must(t, c.Promote(t.Context(), h.Term+1))
	write(t, c, "resumed")
}

func TestResolveUndeliveredHandoff(t *testing.T) {
	for _, phase := range []string{"confirm", "transfer"} {
		t.Run(phase, func(t *testing.T) {
			net := cluster(t)
			net.start(t)
			c := net.nodes["c"]
			if phase == "confirm" {
				net.isolated["a"] = true
			} else {
				net.intercept = func(_, _ string, q Request, _ *Reply) {
					if q.Op == Confirm {
						net.isolated["a"] = true
					}
				}
			}
			h, err := c.Handoff(t.Context(), "lost", "a")
			want(t, err, ErrHandoffOutcomeUnknown)
			want(t, c.ResolveHandoff(t.Context(), h.ID, h.Term), ErrHandoffOutcomeUnknown)
			delete(net.isolated, "a")
			checkAbortedHandoff(t, net, h)
		})
	}
}

func TestResolveAfterSubsequentHandoff(t *testing.T) {
	net := cluster(t, Member{"b", Lobe})
	net.start(t)
	c, a := net.nodes["c"], net.nodes["a"]
	net.drop = Transfer
	h, err := c.Handoff(t.Context(), "first", "a")
	want(t, err, ErrHandoffOutcomeUnknown)
	net.drop = 0
	_, err = a.Handoff(t.Context(), "second", "b")
	must(t, err)
	net.restart(t, "a")
	must(t, c.ResolveHandoff(t.Context(), h.ID, h.Term))
	if s, _ := c.Status(); s.Pending != (Handoff{}) || s.Completed != h {
		t.Fatal(s)
	}
}

func TestCatchUpResolvesPendingHandoff(t *testing.T) {
	net := cluster(t)
	net.start(t)
	c, a := net.nodes["c"], net.nodes["a"]
	net.drop = Transfer
	h, err := c.Handoff(t.Context(), "first", "a")
	want(t, err, ErrHandoffOutcomeUnknown)
	net.drop = 0
	must(t, c.CatchUp(t.Context(), "a"))
	if s, _ := c.Status(); s.Pending != (Handoff{}) || s.Completed != h {
		t.Fatal("pending handoff survived catch-up")
	}
	_, err = a.Handoff(t.Context(), "back", "c")
	must(t, err)
}

func TestContinuityAndRediscovery(t *testing.T) {
	net := cluster(t)
	net.start(t)
	c, a := net.nodes["c"], net.nodes["a"]
	key, _ := a.sessions.Load("c")
	apply := func(e Entry) error { _, err := a.Apply(t.Context(), "c", key.(Digest), 1, e); return err }
	first := write(t, c, "first")
	second := write(t, c, "second")
	one, err := net.disks["c"].Entry(1)
	must(t, err)
	two, err := net.disks["c"].Entry(2)
	must(t, err)
	_, err = a.Apply(t.Context(), "c", key.(Digest), 2, one)
	want(t, err, ErrAuthentication)
	bad := one
	bad.CRC32C++
	want(t, apply(bad), ErrCorrupt)
	bad = one
	bad.Digest[0]++
	want(t, apply(bad), ErrCorrupt)
	want(t, apply(two), ErrGap)
	if s, status := a.Status(); s.Head.Seq != 0 || status != 503 {
		t.Fatal(s, status)
	}
	must(t, a.CatchUp(t.Context(), "c"))
	must(t, apply(one))
	if s, status := a.Status(); s.Head != second || status != 200 {
		t.Fatal(s, status)
	}
	if first.Digest != two.PrevDigest {
		t.Fatal("chain")
	}
	net.advance(5 * time.Second)
	must(t, c.Renew(t.Context()))
	net.advance(5 * time.Second)
	want(t, apply(two), ErrRediscover)
	connect(t, a, c)
	want(t, apply(one), ErrAuthentication)
	must(t, a.CatchUp(t.Context(), "c"))
	key, _ = a.sessions.Load("c")
	other := cluster(t)
	other.start(t)
	write(t, other.nodes["c"], "diverged")
	conflict, err := other.disks["c"].Entry(1)
	must(t, err)
	want(t, apply(conflict), ErrHalted)
	if s, status := a.Status(); !s.Halted || status != 503 {
		t.Fatal(s, status)
	}
}

func TestSoftPruneByAgeAndBytes(t *testing.T) {
	for _, age := range []time.Duration{0, MaxAge} {
		net := cluster(t)
		net.start(t)
		c, a := net.nodes["c"], net.nodes["a"]
		d := net.disks["c"]
		d.age = age
		for i := range 33 {
			write(t, c, "record")
			d.sizes[uint64(i+1)] = MaxFrame
		}
		must(t, c.Prune(t.Context()))
		if d.retention.Floor.Seq != 0 {
			t.Fatal("crossed durable ACK")
		}
		must(t, a.CatchUp(t.Context(), "c"))
		must(t, c.Prune(t.Context()))
		expected := uint64(1)
		if age != 0 {
			expected = 33
		}
		if d.retention.Floor.Seq != expected {
			t.Fatal(d.retention)
		}
		_, err := d.read(ProofKey(expected))
		must(t, err)
		_, err = d.Entry(expected)
		want(t, err, fs.ErrNotExist)
	}
}

type brokenSnapshot struct{ Snapshot }

func (s brokenSnapshot) Chunks(ctx context.Context) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		for c, err := range s.Snapshot.Chunks(ctx) {
			c.CRC32C++
			if !yield(c, err) {
				return
			}
		}
	}
}

func TestPrunedGapSnapshotAndSuffix(t *testing.T) {
	net := cluster(t)
	net.start(t)
	c := net.nodes["c"]
	d, replica := net.disks["c"], net.disks["a"]
	prefix := write(t, c, "prefix")
	must(t, net.nodes["a"].CatchUp(t.Context(), "c"))
	before, err := replica.Load()
	must(t, err)
	before.Halted = true
	must(t, replica.SyncState(before))
	net.restart(t, "a")
	a := net.nodes["a"]
	for i := range 66 {
		write(t, c, "at root")
		d.sizes[uint64(i+1)] = MaxFrame
	}
	d.sizes[67] = MaxFrame
	for _, k := range []byte{0x46, 0x47, 0x48, 0x4a, 0x4b, 0x51, 0x52, 0x53} {
		d.rows[string([]byte{k})] = []byte("copy")
	}
	must(t, c.Prune(t.Context()))
	if d.retention.Floor.Seq != 3 {
		t.Fatal(d.retention)
	}
	for _, i := range []uint64{1, 3} {
		_, err := d.read(ProofKey(i))
		must(t, err)
	}
	peers, err := c.Peers()
	must(t, err)
	if len(peers) != 1 || !peers[0].SnapshotRequired || peers[0].Lag != 66 || peers[0].Durable != prefix {
		t.Fatal(peers)
	}
	net.intercept = func(_, _ string, _ Request, r *Reply) {
		if r.Snapshot != nil {
			r.Snapshot = brokenSnapshot{r.Snapshot}
		}
	}
	want(t, a.CatchUp(t.Context(), "c"), ErrCorrupt)
	s, status := a.Status()
	if status != 503 || !s.InstallingSnapshot || !s.Halted || s.Head != prefix || replica.installed != 0 {
		t.Fatal(s)
	}
	net.intercept = nil
	var suffix Position
	replica.onStage = func() {
		if _, status := a.Status(); status != 503 {
			t.Fatal("healthy during staging")
		}
		suffix = write(t, c, "after pin")
	}
	net.intercept = func(from, to string, q Request, r *Reply) {
		if q.Op == Fetch && q.Position.Seq == 67 {
			s, err := replica.Load()
			must(t, err)
			if !s.Halted || s.Term != before.Term || s.VotedFor != before.VotedFor || !s.Repairing {
				t.Fatal(s)
			}
			b, err := replica.read(value)
			must(t, err)
			if string(b) != "at root" {
				t.Fatal(string(b))
			}
		}
	}
	must(t, a.CatchUp(t.Context(), "c"))
	s, status = a.Status()
	if s.Head != suffix || s.Head.Seq != 68 || s.Halted || status != 200 || replica.installed != 1 || d.pinned != 3 {
		t.Fatal(s, status)
	}
	for _, k := range []byte{0x46, 0x47, 0x4a, 0x4b, 0x53} {
		_, err = replica.read([]byte{k})
		want(t, err, fs.ErrNotExist)
	}
	for _, k := range []byte{0x48, 0x51, 0x52} {
		b, err := replica.read([]byte{k})
		must(t, err)
		if !bytes.Equal(b, []byte("copy")) {
			t.Fatal(b)
		}
	}
}

func TestUpgradeBarrierComparesReplicatedDataAtEqualPositions(t *testing.T) {
	net := cluster(t, Member{"o", Observer})
	observer := net.disks["o"]
	observer.rows[string([]byte{0x48, 1})] = []byte("different")
	want(t, net.nodes["c"].Promote(t.Context(), 1), ErrBarrier)
	delete(observer.rows, string([]byte{0x48, 1}))
	observer.rows[string([]byte{0x53, 1})] = []byte("local")
	net.start(t)
}

func TestSnapshotRequiresExplicitPrefixAndLiveAuthority(t *testing.T) {
	net := cluster(t)
	net.start(t)
	c, a := net.nodes["c"], net.nodes["a"]
	d := net.disks["c"]
	for i := range 65 {
		write(t, c, "entry")
		d.sizes[uint64(i+1)] = MaxFrame
	}
	must(t, c.Prune(t.Context()))
	net.intercept = func(_, _ string, q Request, r *Reply) {
		if q.Op == Fetch {
			r.ProvenPrefix = nil
		}
	}
	want(t, a.CatchUp(t.Context(), "c"), ErrPosition)
	net.intercept = func(_, _ string, _ Request, r *Reply) {
		if r.Snapshot != nil {
			r.Snapshot.(*sender).manifest.Position.Seq++
		}
	}
	before, _ := a.Status()
	link := a.following
	want(t, a.CatchUp(t.Context(), "c"), ErrPosition)
	if s, _ := a.Status(); s != before || a.following != link {
		t.Fatal("malformed manifest changed follower state")
	}
	net.intercept = nil
	net.disks["a"].onStage = func() { net.advance(grant) }
	want(t, a.CatchUp(t.Context(), "c"), ErrPosition)
	s, status := a.Status()
	if s.Head != (Position{}) || status != 503 || net.disks["a"].installed != 0 {
		t.Fatal(s, status)
	}
}

func TestSnapshotBoundaryAfterSuffixAndPromotion(t *testing.T) {
	net := cluster(t, Member{"b", Lobe})
	net.start(t)
	c, a, b := net.nodes["c"], net.nodes["a"], net.nodes["b"]
	for range 67 {
		p := write(t, c, "base")
		net.disks["c"].sizes[p.Seq] = MaxFrame
	}
	must(t, c.Prune(t.Context()))
	must(t, b.CatchUp(t.Context(), "c"))
	must(t, a.CatchUp(t.Context(), "c"))
	base, err := net.disks["c"].Entry(67)
	must(t, err)
	head := write(t, c, "suffix")
	must(t, a.CatchUp(t.Context(), "c"))
	p, err := a.Apply(t.Context(), "c", a.following.session, 1, base)
	must(t, err)
	if p != head {
		t.Fatal(p)
	}
	net.restart(t, "a")
	a = net.nodes["a"]
	net.isolated["c"] = true
	net.advance(grant)
	must(t, a.Promote(t.Context(), 2))
	r, err := b.call(t.Context(), "a", Request{Op: Fetch, Position: base.Position})
	must(t, err)
	if r.Conflict || r.Entry == nil || r.Entry.Position != head {
		t.Fatal("missing replay from snapshot boundary")
	}
	must(t, b.CatchUp(t.Context(), "a"))
	d := net.disks["a"]
	proof, err := d.read(ProofKey(67))
	must(t, err)
	if Digest(proof) != base.Digest || d.retention.Floor != base.Position {
		t.Fatal("missing snapshot proof or floor")
	}
}

func TestFollowerRepublishesAfterLeaseExpiresDuringSync(t *testing.T) {
	for _, kind := range []string{"entry", "snapshot"} {
		t.Run(kind, func(t *testing.T) {
			net := cluster(t)
			net.start(t)
			c, a := net.nodes["c"], net.nodes["a"]
			d, clock := net.disks["a"], net.clocks["a"]
			head := write(t, c, "base")
			expireAfterCheck := func() {
				clock.afterRead = func() { clock.advance(grant); clock.afterRead = nil }
			}
			if kind == "snapshot" {
				for range 65 {
					head = write(t, c, "large")
					net.disks["c"].sizes[head.Seq] = MaxFrame
				}
				must(t, c.Prune(t.Context()))
				net.intercept = func(_, _ string, q Request, _ *Reply) {
					if q.Op == Validate {
						expireAfterCheck()
					}
				}
			} else {
				d.prepare = expireAfterCheck
			}
			want(t, a.CatchUp(t.Context(), "c"), ErrUncertain)
			if s, code := a.Status(); !s.Halted || code != 503 || s.Head != head || d.published == head {
				t.Fatal("expected unpublished durable head", s.Head, code)
			}
			must(t, a.CatchUp(t.Context(), "c"))
			if s, code := a.Status(); s.Halted || code != 200 || d.published != head {
				t.Fatal("recovery failed to publish", d.published, code)
			}
			a.enter()
			snap, err := a.snapshot(t.Context())
			a.leave()
			must(t, err)
			snap.Close()
		})
	}
}

func TestResolveDuringTransfer(t *testing.T) {
	for _, phase := range []string{"waiting", "campaigning"} {
		t.Run(phase, func(t *testing.T) {
			net := cluster(t)
			net.start(t)
			c := net.nodes["c"]
			var resolved bool
			if phase == "waiting" {
				net.clocks["a"].wait = func(d time.Duration) {
					must(t, c.ResolveHandoff(t.Context(), "move", 2))
					resolved = true
					net.advance(d)
				}
			} else {
				net.intercept = func(from, _ string, q Request, _ *Reply) {
					if from == "a" && q.Op == Grant {
						want(t, c.ResolveHandoff(t.Context(), "move", 2), ErrHandoffOutcomeUnknown)
						resolved = true
					}
				}
			}
			h, err := c.Handoff(t.Context(), "move", "a")
			if phase == "waiting" {
				want(t, err, ErrHandoffOutcomeUnknown)
				_, err = net.nodes["a"].Admit()
				want(t, err, ErrFenced)
			} else {
				must(t, err)
				write(t, net.nodes["a"], "transferred")
			}
			if !resolved {
				t.Fatal("transfer did not reach resolution point")
			}
			must(t, c.ResolveHandoff(t.Context(), h.ID, h.Term))
			if s, _ := c.Status(); s.Pending != (Handoff{}) || (s.Completed == h) != (phase == "campaigning") {
				t.Fatal(s)
			}
		})
	}
}

func TestCanceledCatchUpPreservesFollowerStream(t *testing.T) {
	net := cluster(t)
	net.start(t)
	c, a := net.nodes["c"], net.nodes["a"]
	write(t, c, "entry")
	before, _ := a.Status()
	link := a.following
	connect(t, a, c)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	net.disks["a"].prepare = cancel
	want(t, a.CatchUp(ctx, "c"), context.Canceled)
	if s, _ := a.Status(); s != before || a.following != link {
		t.Fatal("canceled entry changed follower state or stream")
	}
	net.disks["a"].prepare = nil
	must(t, a.CatchUp(t.Context(), "c"))
}

func TestCommitWriteRequiresExplicitNoOp(t *testing.T) {
	for _, kind := range []string{"zero", "stale"} {
		t.Run(kind, func(t *testing.T) {
			net := cluster(t)
			net.start(t)
			leader := net.nodes["c"]
			head := write(t, leader, "initial")
			a, err := leader.Admit()
			must(t, err)
			_, err = a.CommitWrite(t.Context(), func(State, AuthoritySnapshot, func() bool) (Position, error) {
				if kind == "zero" {
					return Position{}, nil
				}
				return head, nil
			})
			want(t, err, ErrUncertain)
			want(t, err, ErrPosition)
			_, err = leader.Admit()
			want(t, err, ErrFenced)
		})
	}
}

func TestCommitWriteNoOpRechecksLease(t *testing.T) {
	net := cluster(t)
	net.start(t)
	leader := net.nodes["c"]
	head := write(t, leader, "initial")
	a, err := leader.Admit()
	must(t, err)
	_, err = a.CommitWrite(t.Context(), func(State, AuthoritySnapshot, func() bool) (Position, error) {
		net.advance(grant)
		return head, ErrNoOp
	})
	want(t, err, ErrFenced)
	state, _ := leader.Status()
	if state.Head != head || state.Halted {
		t.Fatal(state)
	}
	must(t, leader.Promote(t.Context(), 2))
}
