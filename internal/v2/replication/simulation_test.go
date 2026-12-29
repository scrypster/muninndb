package replication

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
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
	db                *pebble.DB
	published         Position
	failVote          bool
	prepare           func()
	pinned, installed int
	sizes             map[uint64]uint64
	retention         Retention
	age               time.Duration
	onStage           func()
}

var meta = []byte{0x49, 3}
var value = []byte{0x50, 1}

func newDisk(t *testing.T, s State) *disk {
	db, err := pebble.Open("data", &pebble.Options{FS: vfs.NewMem()})
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	d := &disk{db: db, retention: Retention{Floor: s.Head, Acks: make(map[string]Position)}, sizes: make(map[uint64]uint64)}
	must(t, d.SyncState(s))
	return d
}

func (d *disk) read(k []byte) ([]byte, error) {
	b, c, err := d.db.Get(k)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(b), c.Close()
}

type diskState struct {
	State
	Floor Position
}

func (d *disk) metadata() (diskState, error) {
	b, err := d.read(meta)
	if err != nil {
		return diskState{}, err
	}
	var s diskState
	return s, json.Unmarshal(b, &s)
}

func (d *disk) Load() (State, error) {
	s, err := d.metadata()
	return s.State, err
}

func writeState(b *pebble.Batch, s State, floor Position) error {
	buf, err := json.Marshal(diskState{s, floor})
	if err != nil {
		return err
	}
	if s.Halted {
		if err := b.Set([]byte{0x49, 4}, []byte{1}, nil); err != nil {
			return err
		}
	} else if err := b.Delete([]byte{0x49, 4}, nil); err != nil {
		return err
	}
	return b.Set(meta, buf, nil)
}

var errDisk = errors.New("sync failed")

func (d *disk) SyncState(s State) error {
	if d.failVote && s.VotedFor != "" {
		return errDisk
	}
	b := d.db.NewBatch()
	defer b.Close()
	if err := writeState(b, s, d.retention.Floor); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func (d *disk) Prepare(_ context.Context, e Entry, s State) (*pebble.Batch, error) {
	if d.prepare != nil {
		d.prepare()
	}
	b := d.db.NewBatch()
	if err := writeState(b, s, d.retention.Floor); err != nil {
		b.Close()
		return nil, err
	}
	return b, b.Set(value, e.Payload, nil)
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
	s, err := d.metadata()
	if err != nil {
		return r, err
	}
	r.Floor = s.Floor
	for i := r.Floor.Seq; i < s.Head.Seq; i++ {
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
	b := d.db.NewBatch()
	defer b.Close()
	for _, pos := range p.Retain {
		if err := b.Set(ProofKey(pos.Seq), pos.Digest[:], nil); err != nil {
			return err
		}
	}
	if err := b.DeleteRange(p.Start, p.End, nil); err != nil {
		return err
	}
	s, err := d.Load()
	if err != nil {
		return err
	}
	if err := writeState(b, s, p.Floor); err != nil {
		return err
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	d.retention.Floor = p.Floor
	return nil
}

type root struct {
	snap *pebble.Snapshot
	pos  Position
}

func (r root) Position() Position { return r.pos }
func (r root) Close()             { r.snap.Close() }
func (r root) Rows(ctx context.Context) iter.Seq2[Record, error] {
	return func(yield func(Record, error) bool) {
		it, err := r.snap.NewIterWithContext(ctx, nil)
		if err != nil {
			yield(Record{}, err)
			return
		}
		defer it.Close()
		for it.First(); it.Valid(); it.Next() {
			if !yield(Record{it.Key(), it.Value()}, nil) {
				return
			}
		}
		if err := it.Error(); err != nil {
			yield(Record{}, err)
		}
	}
}

func (d *disk) Pin(ctx context.Context) (PinnedRoot, error) {
	d.pinned++
	return root{d.db.NewSnapshot(), d.published}, nil
}

type staging struct {
	*disk
	b *pebble.Batch
}

func (d *disk) Stage(_ context.Context, _ Manifest) (Stage, error) {
	if d.onStage != nil {
		d.onStage()
	}
	b := d.db.NewBatch()
	for _, prefix := range []byte{0x48, 0x50, 0x51, 0x52} {
		if err := b.DeleteRange([]byte{prefix}, []byte{prefix + 1}, nil); err != nil {
			return nil, err
		}
	}
	return &staging{d, b}, nil
}
func (s *staging) Put(r Record) error { return s.b.Set(r.Key, r.Value, nil) }
func (s *staging) Close()             { s.b.Close() }
func (s *staging) InstallSync(state State, floor Position) error {
	if err := writeState(s.b, state, floor); err != nil {
		return err
	}
	if err := s.b.Commit(pebble.Sync); err != nil {
		return err
	}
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
		policy := Policy{ClusterID: "cluster", MembershipGen: 1, HistoryID: Digest{1}, ManifestDigest: Digest{2}, Members: slices.Clone(members), GrantDuration: grant, MaxClockDriftPPM: 10000}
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
	p, err := a.Commit(t.Context(), []byte(payload))
	must(t, err)
	return p
}
