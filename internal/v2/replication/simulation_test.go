package replication

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"iter"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func want(t *testing.T, err, expected error) {
	t.Helper()
	if !errors.Is(err, expected) {
		t.Fatalf("got %v, want %v", err, expected)
	}
}

type disk struct {
	rows              map[string][]byte
	state             State
	published         Position
	failVote          bool
	prepare           func()
	pinned, installed int
	sizes             map[uint64]uint64
	retention         Retention
	age               time.Duration
	onStage           func()
}

var value = []byte{0x50, 1}
var errDisk = errors.New("sync failed")

func newDisk(t *testing.T, s State) *disk {
	d := &disk{rows: make(map[string][]byte), retention: Retention{Floor: s.Head, Acks: make(map[string]Position)}, sizes: make(map[uint64]uint64)}
	must(t, d.SyncState(s))
	return d
}

func (d *disk) read(k []byte) ([]byte, error) {
	b, ok := d.rows[string(k)]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(b), nil
}

func (d *disk) Load() (State, error) { return d.state, nil }

func (d *disk) SyncState(s State) error {
	if d.failVote && s.VotedFor != "" {
		return errDisk
	}
	d.state = s
	halt := string([]byte{0x49, 4})
	if s.Halted {
		d.rows[halt] = []byte{1}
	} else {
		delete(d.rows, halt)
	}
	return nil
}

func proposal(payload string) []codec.ReplicationOp {
	return []codec.ReplicationOp{{Kind: codec.ReplOpSet, Value: []byte(payload)}}
}

func (d *disk) CommitEntry(ctx context.Context, e Entry, s State, _ AuthoritySnapshot, valid func() bool) error {
	if d.prepare != nil {
		d.prepare()
	}
	raw, err := codec.EncodeReplicationEntry(e.Record())
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !valid() {
		return ErrFenced
	}
	if err := d.SyncState(s); err != nil {
		return errors.Join(ErrUncertain, err)
	}
	d.rows[string(value)] = bytes.Clone(e.Ops[0].Value)
	d.rows[string(EntryKey(e.Seq))] = raw
	return nil
}
func (d *disk) Publish(s State) { d.published = s.Head }
func (d *disk) Entry(seq uint64) (Entry, error) {
	b, err := d.read(EntryKey(seq))
	if err != nil {
		return Entry{}, err
	}
	return DecodeEntry(b)
}
func (d *disk) Proof(seq uint64) (Digest, error) {
	if b, err := d.read(ProofKey(seq)); err == nil {
		return Digest(b), nil
	}
	e, err := d.Entry(seq)
	return e.Digest, err
}
func (d *disk) SizeAndAge(seq uint64) (uint64, time.Duration, error) {
	if size := d.sizes[seq]; size != 0 {
		return size, d.age, nil
	}
	b, err := d.read(EntryKey(seq))
	return uint64(len(b)), d.age, err
}
func (d *disk) Retention() (Retention, error) {
	r := d.retention
	for i := r.Floor.Seq; i < d.state.Head.Seq; i++ {
		size, _, err := d.SizeAndAge(i + 1)
		if err != nil {
			return r, err
		}
		r.Bytes += size
	}
	return r, nil
}
func (d *disk) SyncAck(id string, p Position) error { d.retention.Acks[id] = p; return nil }
func (d *disk) SyncPrune(p PrunePlan) error {
	for _, pos := range p.Retain {
		d.rows[string(ProofKey(pos.Seq))] = bytes.Clone(pos.Digest[:])
	}
	for k := range d.rows {
		if k >= string(p.Start) && k < string(p.End) {
			delete(d.rows, k)
		}
	}
	d.retention.Floor = p.Floor
	return nil
}

type root struct {
	rows map[string][]byte
	pos  Position
}

func (r root) Position() Position { return r.pos }
func (r root) Close()             {}
func (r root) Rows(ctx context.Context) iter.Seq2[Record, error] {
	return func(yield func(Record, error) bool) {
		for _, k := range slices.Sorted(maps.Keys(r.rows)) {
			if err := ctx.Err(); err != nil {
				yield(Record{}, err)
				return
			}
			if !yield(Record{[]byte(k), r.rows[k]}, nil) {
				return
			}
		}
	}
}

func (d *disk) Pin(ctx context.Context) (PinnedRoot, error) {
	d.pinned++
	return root{maps.Clone(d.rows), d.published}, nil
}

type staging struct {
	*disk
	staged map[string][]byte
}

func (d *disk) Stage(_ context.Context, _ Manifest) (Stage, error) {
	if d.onStage != nil {
		d.onStage()
	}
	return &staging{d, make(map[string][]byte)}, nil
}
func (s *staging) Put(r Record) error {
	s.staged[string(r.Key)] = bytes.Clone(r.Value)
	return nil
}
func (s *staging) Close() { s.staged = nil }
func (s *staging) InstallSync(state State, floor Position, _ time.Duration) error {
	if err := s.SyncState(state); err != nil {
		return err
	}
	for k := range s.rows {
		if (Record{Key: []byte(k)}).replicated() {
			delete(s.rows, k)
		}
	}
	maps.Copy(s.rows, s.staged)
	s.installed++
	s.retention.Floor = floor
	return nil
}

type fakeClock struct {
	now       atomic.Int64
	wait      func(time.Duration)
	afterRead func()
}

func (c *fakeClock) Mono() time.Duration {
	now := c.now.Load()
	if c.afterRead != nil {
		c.afterRead()
	}
	return time.Duration(now)
}
func (c *fakeClock) Wait(ctx context.Context, d time.Duration) error { c.wait(d); return ctx.Err() }
func (c *fakeClock) advance(d time.Duration)                         { c.now.Add(int64(d)) }

type network struct {
	nodes     map[string]*Node
	disks     map[string]*disk
	clocks    map[string]*fakeClock
	configs   map[string]Config
	isolated  map[string]bool
	drop      Operation
	intercept func(string, string, Request, *Reply)
}

type route struct {
	*network
	from string
}

func (r route) Call(ctx context.Context, to string, key Digest, q Request) (Reply, error) {
	if r.isolated[to] != r.isolated[r.from] {
		return Reply{}, ErrUnavailable
	}
	reply, err := r.nodes[to].Handle(ctx, r.from, key, q)
	if err == nil && r.intercept != nil {
		r.intercept(r.from, to, q, &reply)
	}
	if q.Op == r.drop {
		return Reply{}, ErrUnavailable
	}
	return reply, err
}

func connect(t *testing.T, a, b *Node) {
	t.Helper()
	i, h := a.Begin(b.cfg.ID)
	r, c, err := b.Challenge(h)
	must(t, err)
	proof, err := i.Join(c)
	must(t, err)
	ack, err := r.Accept(proof)
	must(t, err)
	must(t, i.Finish(ack))
}

func (net *network) restart(t *testing.T, id string) {
	t.Helper()
	d := net.disks[id]
	node, err := New(net.configs[id], net.clocks[id], d, d, d, route{net, id})
	must(t, err)
	net.nodes[id] = node
	for other, n := range net.nodes {
		if other != id {
			connect(t, node, n)
		}
	}
}

const grant = 10 * time.Second

func (net *network) advance(d time.Duration) {
	for _, clock := range net.clocks {
		clock.advance(d)
	}
}

func cluster(t *testing.T, extra ...Member) *network {
	t.Helper()
	return newNetwork(t, append([]Member{{"c", Cortex}, {"a", Lobe}}, extra...)...)
}

func newNetwork(t *testing.T, members ...Member) *network {
	t.Helper()
	net := &network{nodes: map[string]*Node{}, clocks: map[string]*fakeClock{}, disks: map[string]*disk{}, configs: map[string]Config{}, isolated: map[string]bool{}}
	for _, m := range members {
		policy := Policy{ClusterID: "cluster", MembershipGen: 1, HistoryID: [16]byte{1}, ManifestDigest: Digest{2}, Members: slices.Clone(members), GrantDuration: grant, MaxClockDriftPPM: 10000}
		net.configs[m.ID] = Config{ID: m.ID, Secret: bytes.Repeat([]byte{1}, 32), Policy: policy}
		net.clocks[m.ID] = &fakeClock{wait: net.advance}
		net.disks[m.ID] = newDisk(t, State{HistoryID: policy.HistoryID})
		net.restart(t, m.ID)
	}
	return net
}

func (net *network) start(t *testing.T) {
	t.Helper()
	must(t, net.nodes["c"].Promote(t.Context(), 1))
	for _, id := range slices.Sorted(maps.Keys(net.nodes)) {
		if id != "c" && net.nodes[id].members[id] != Sentinel {
			must(t, net.nodes[id].CatchUp(t.Context(), "c"))
		}
	}
}

func write(t *testing.T, n *Node, payload string) Position {
	t.Helper()
	a, err := n.Admit()
	must(t, err)
	p, err := a.Commit(t.Context(), proposal(payload))
	must(t, err)
	return p
}
