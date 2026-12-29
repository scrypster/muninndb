package runtime

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/replication"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type ClusterConfig struct {
	Node      replication.Config
	Transport replication.PeerTransport
	Wait      func(context.Context, time.Duration) error
	Stop      func()
}

type replicaStore interface {
	storage.ReplicaSink
	Submit(context.Context, policy.Grant, storage.Prepared) (storage.Commit, error)
	ReplicationMeta() (codec.ReplicationMeta, error)
	ReplicationEntry(uint64) (codec.ReplicationEntry, bool, error)
	ExportSnapshot(context.Context) (*storage.VerifiedSnapshot, error)
	SetReplicationHalt(context.Context, codec.ReplHalt) error
}

type ReplicationAdapter struct {
	node    *replication.Node
	runtime *Runtime
	journal *replicaJournal
	writes  chan struct{}
}

type replicaJournal struct {
	pebbleMetadata
	store            replicaStore
	invalidateGraphs func(*prefix.Scope)
	opts             storage.Options
	config           ClusterConfig
	lease            atomic.Pointer[storage.RoleFence]
	stopped          atomic.Bool
	published        atomic.Pointer[replication.Position]
}

func newReplication(r *Runtime, c ClusterConfig, opts storage.Options) (*ReplicationAdapter, error) {
	if c.Transport == nil || c.Wait == nil {
		return nil, errors.New("cluster requires a transport and lease timer")
	}
	history := sha256.Sum256(opts.HistoryID[:])
	if c.Node.HistoryID != (replication.Digest{}) && c.Node.HistoryID != history {
		return nil, replication.ErrPosition
	}
	c.Node.HistoryID = history
	j := &replicaJournal{pebbleMetadata: pebbleMetadata{r.metadata}, store: r.store, opts: opts, config: c, invalidateGraphs: r.HNSW.invalidate}
	n, err := replication.New(c.Node, j, j, j, j, j)
	if err != nil {
		return nil, err
	}
	return &ReplicationAdapter{runtime: r, node: n, journal: j, writes: make(chan struct{}, 1)}, nil
}

func (j *replicaJournal) Mono() time.Duration { return time.Duration(j.opts.Clock.MonotonicNano()) }
func (j *replicaJournal) Wait(ctx context.Context, d time.Duration) error {
	return j.config.Wait(ctx, d)
}

func (j *replicaJournal) Call(ctx context.Context, id string, key replication.Digest, q replication.Request) (replication.Reply, error) {
	if j.stopped.Load() {
		return replication.Reply{}, replication.ErrFenced
	}
	start := j.Mono()
	reply, err := j.config.Transport.Call(ctx, id, key, q)
	if err == nil && (q.Op == replication.Fetch || q.Op == replication.Validate) && reply.Remaining > 0 && reply.Remaining <= int64(j.config.Node.GrantDuration) {
		drift := int64(j.config.Node.MaxClockDriftPPM)
		until := int64(start) + reply.Remaining*(1000000-drift)/(1000000+drift)
		j.lease.Store(&storage.RoleFence{Role: storage.RoleFollower, HistoryID: j.opts.HistoryID, Term: reply.State.Term, LeaderID: id, LeaseValidUntilNs: until, LeaseCheck: j.live})
	}
	return reply, err
}
func (j *replicaJournal) live(int64) bool { return !j.stopped.Load() }

func (j *replicaJournal) follow(ctx context.Context, s replication.State) (policy.PeerGrant, error) {
	f := j.lease.Load()
	if f == nil || s.LeaderID != f.LeaderID || s.Term != f.Term || !f.FollowerActive(j.opts.Clock.MonotonicNano()) {
		return policy.PeerGrant{}, replication.ErrFenced
	}
	if err := j.store.UpdateRole(ctx, *f); err != nil {
		return policy.PeerGrant{}, err
	}
	return policy.IssuePeerGrantWithAuthority(f.LeaderID, f.Term, f.HistoryID, f.LeaseValidUntilNs, j.live)
}

func (j *replicaJournal) position() (storage.ReplicationPosition, error) {
	m, err := j.store.ReplicationMeta()
	if err != nil {
		return storage.ReplicationPosition{}, err
	}
	if m.AppliedSeq > m.HeadSeq {
		return storage.ReplicationPosition{Seq: m.AppliedSeq, Digest: m.AppliedDigest}, nil
	}
	return storage.ReplicationPosition{Seq: m.HeadSeq, Digest: m.HeadDigest}, nil
}

func (a *ReplicationAdapter) submit(ctx context.Context, g policy.Grant, req storage.Prepared) (storage.Commit, error) {
	var zero storage.Commit
	select {
	case a.writes <- struct{}{}:
		defer func() { <-a.writes }()
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	admission, err := a.node.Admit()
	if err != nil {
		return zero, err
	}
	defer admission.Cancel()
	pos, err := a.updateLeader(ctx)
	if err != nil {
		return zero, err
	}
	j := a.journal
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	commitCtx := context.WithoutCancel(ctx)
	commit, err := j.store.Submit(commitCtx, g, req)
	if err != nil {
		return zero, err
	}
	entry, found, err := j.store.ReplicationEntry(pos.Seq + 1)
	if err == nil && !found {
		var current storage.ReplicationPosition
		current, err = j.position()
		if err == nil && current == pos {
			return commit, nil
		}
		err = errors.Join(err, replication.ErrPosition)
	}
	if err == nil {
		var payload []byte
		payload, err = codec.EncodeReplicationEntry(entry)
		if err == nil {
			_, err = admission.Commit(commitCtx, payload)
		}
	}
	if err != nil {
		j.stopped.Store(true)
		return zero, errors.Join(replication.ErrUncertain, err)
	}
	return commit, nil
}

var retentionKey = append(prefix.ReplicationMetaKey(), 1)
var positionKey = append(prefix.ReplicationMetaKey(), 2)

func (j *replicaJournal) Load() (replication.State, error) {
	s := replication.State{HistoryID: j.config.Node.HistoryID}
	if err := readJSON(j, prefix.ReplicationMetaKey(), &s); err != nil {
		return s, err
	}
	var saved storage.ReplicationPosition
	if err := readJSON(j, positionKey, &saved); err != nil {
		return s, err
	}
	actual, err := j.position()
	if err != nil {
		return s, err
	}
	if actual != saved || actual.Seq != s.Head.Seq {
		return s, replication.ErrPosition
	}
	j.Publish(s)
	return s, nil
}
func (j *replicaJournal) SyncState(s replication.State) error {
	if j.stopped.Load() {
		return replication.ErrFenced
	}
	if !s.Halted {
		halt, err := j.read(prefix.ReplicationHaltKey())
		if err != nil {
			return err
		}
		if halt != nil {
			return replication.ErrHalted
		}
	}
	if s.Halted {
		pos, err := j.position()
		if err != nil {
			return err
		}
		halt := codec.ReplHalt{Reason: "unproven_replication_history", PositionKind: "head", LocalSeq: pos.Seq, LocalDigest: pos.Digest, LeaderID: s.LeaderID, LeaderTerm: s.LeaderTerm, RecordedAtNs: j.opts.Clock.NowUnixNano()}
		if err := j.store.SetReplicationHalt(context.Background(), halt); err != nil {
			return err
		}
	}
	return j.write(func(b *pebble.Batch) error {
		if s.Halted {
			if err := putJSON(b, prefix.ReplicationHaltKey(), s.Head); err != nil {
				return err
			}
		}
		if s.InstallingSnapshot {
			if err := putJSON(b, prefix.ReplicationSnapshotProgressKey(), s.Head); err != nil {
				return err
			}
		}
		return putJSON(b, prefix.ReplicationMetaKey(), s)
	})
}

func (j *replicaJournal) Publish(s replication.State) { j.published.Store(&s.Head) }

func saveHead(b *pebble.Batch, s replication.State, pos storage.ReplicationPosition, ret replication.Retention) error {
	if err := putJSON(b, prefix.ReplicationMetaKey(), s); err != nil {
		return err
	}
	if err := putJSON(b, positionKey, pos); err != nil {
		return err
	}
	if err := putJSON(b, retentionKey, ret); err != nil {
		return err
	}
	return b.Set(replication.ProofKey(s.Head.Seq), s.Head.Digest[:], nil)
}

func (j *replicaJournal) Prepare(ctx context.Context, e replication.Entry, s replication.State) (*pebble.Batch, error) {
	if j.stopped.Load() {
		return nil, replication.ErrFenced
	}
	entry, err := codec.DecodeReplicationEntry(e.Payload)
	if err != nil {
		return nil, err
	}
	if entry.Seq != e.Seq || entry.HistoryID != j.opts.HistoryID || entry.Term != e.Term || entry.ComputeEntryDigest() != entry.EntryDigest {
		return nil, replication.ErrCorrupt
	}
	ret, err := j.Retention()
	if err != nil {
		return nil, err
	}
	ret.Bytes += uint64(len(e.Payload) + len(e.HistoryID) + 8 + 8 + len(e.PrevDigest) + len(e.Digest) + 4)
	if s.LeaderID != j.config.Node.ID {
		peer, err := j.follow(ctx, s)
		if err != nil {
			return nil, err
		}
		if _, err := j.store.Apply(ctx, peer, entry); err != nil {
			return nil, err
		}
		for _, op := range entry.Ops {
			if op.Kind != codec.ReplOpDeleteRange || op.Key[0] != prefix.VaultAuthoritative {
				continue
			}
			scope, err := prefix.DecodeScope(op.Key[1:])
			if err != nil {
				j.invalidateGraphs(nil)
				break
			}
			j.invalidateGraphs(&scope)
		}
	}
	pos, err := j.position()
	if err != nil {
		return nil, err
	}
	if pos.Seq != e.Seq || pos.Digest != entry.EntryDigest {
		return nil, replication.ErrPosition
	}
	b := j.db.NewBatch()
	if err := saveHead(b, s, pos, ret); err != nil {
		b.Close()
		return nil, err
	}
	return b, nil
}

func (j *replicaJournal) Entry(seq uint64) (replication.Entry, error) {
	data, err := j.read(replication.EntryKey(seq))
	if err != nil {
		return replication.Entry{}, err
	}
	return replication.DecodeEntry(data)
}
func (j *replicaJournal) Proof(seq uint64) (replication.Digest, error) {
	data, err := j.read(replication.ProofKey(seq))
	if err != nil {
		return replication.Digest{}, err
	}
	if len(data) != 32 {
		return replication.Digest{}, replication.ErrPosition
	}
	return replication.Digest(data), nil
}
func (j *replicaJournal) Retention() (replication.Retention, error) {
	r := replication.Retention{Acks: make(map[string]replication.Position)}
	err := readJSON(j, retentionKey, &r)
	return r, err
}
func (j *replicaJournal) SizeAndAge(seq uint64) (uint64, time.Duration, error) {
	raw, err := j.read(replication.EntryKey(seq))
	if err != nil {
		return 0, 0, err
	}
	e, err := replication.DecodeEntry(raw)
	if err != nil {
		return 0, 0, err
	}
	entry, err := codec.DecodeReplicationEntry(e.Payload)
	if err != nil {
		return 0, 0, err
	}
	return uint64(len(raw)), time.Duration(j.opts.Clock.NowUnixNano() - entry.TimestampNs), nil
}
func (j *replicaJournal) SyncAck(id string, pos replication.Position) error {
	ret, err := j.Retention()
	if err != nil {
		return err
	}
	ret.Acks[id] = pos
	return j.write(func(b *pebble.Batch) error { return putJSON(b, retentionKey, ret) })
}
func (j *replicaJournal) SyncPrune(plan replication.PrunePlan) error {
	ret, err := j.Retention()
	if err != nil {
		return err
	}
	for seq := ret.Floor.Seq; seq < plan.Floor.Seq; seq++ {
		size, _, err := j.SizeAndAge(seq + 1)
		if err != nil {
			return err
		}
		ret.Bytes -= size
	}
	ret.Floor = plan.Floor
	return j.write(func(b *pebble.Batch) error {
		if err := b.DeleteRange(plan.Start, plan.End, nil); err != nil {
			return err
		}
		return putJSON(b, retentionKey, ret)
	})
}

func (a *ReplicationAdapter) updateLeader(ctx context.Context) (storage.ReplicationPosition, error) {
	auth, err := a.node.Authority()
	if err != nil {
		return storage.ReplicationPosition{}, err
	}
	j := a.journal
	pos, err := j.position()
	if err != nil {
		return storage.ReplicationPosition{}, err
	}
	if pos.Seq != j.published.Load().Seq {
		return storage.ReplicationPosition{}, replication.ErrPosition
	}
	fence := storage.RoleFence{Role: storage.RoleLeader, LeaderID: auth.LeaderID, Term: auth.Term, HistoryID: j.opts.HistoryID, LeaseValidUntilNs: int64(auth.LeaseUntilMono), ProvenHeadSeq: pos.Seq, ProvenHeadDigest: pos.Digest, LeaseCheck: j.live}
	if err := j.store.UpdateRole(ctx, fence); err != nil {
		return storage.ReplicationPosition{}, err
	}

	return pos, nil
}

func (a *ReplicationAdapter) Begin(peer string) (*replication.Initiator, replication.Hello) {
	return a.node.Begin(peer)
}
func (a *ReplicationAdapter) Challenge(h replication.Hello) (*replication.Responder, replication.Challenge, error) {
	return a.node.Challenge(h)
}
func (a *ReplicationAdapter) Status() (replication.State, int) {
	s, code := a.node.Status()
	if a.journal.stopped.Load() {
		return s, 503
	}
	return s, code
}
func (a *ReplicationAdapter) Handle(ctx context.Context, peer string, key replication.Digest, q replication.Request) (replication.Reply, error) {
	t, err := a.runtime.admit()
	if err != nil {
		return replication.Reply{}, err
	}
	defer a.runtime.tracker.Complete(t)
	reply, err := a.node.Handle(ctx, peer, key, q)
	if err == nil && q.Op == replication.Transfer {
		_, err = a.updateLeader(ctx)
	}
	return reply, err
}
func (a *ReplicationAdapter) Promote(ctx context.Context, term uint64) error {
	t, err := a.runtime.admit()
	if err != nil {
		return err
	}
	defer a.runtime.tracker.Complete(t)
	if err := a.node.Promote(ctx, term); err != nil {
		return err
	}
	_, err = a.updateLeader(ctx)
	return err
}
func (a *ReplicationAdapter) Renew(ctx context.Context) error {
	t, err := a.runtime.admit()
	if err != nil {
		return err
	}
	defer a.runtime.tracker.Complete(t)
	return a.node.Renew(ctx)
}
func (a *ReplicationAdapter) CatchUp(ctx context.Context, id string) error {
	t, err := a.runtime.admit()
	if err != nil {
		return err
	}
	defer a.runtime.tracker.Complete(t)
	return a.node.CatchUp(ctx, id)
}
func (a *ReplicationAdapter) Handoff(ctx context.Context, id, to string) (replication.Handoff, error) {
	t, err := a.runtime.admit()
	if err != nil {
		return replication.Handoff{}, err
	}
	defer a.runtime.tracker.Complete(t)
	return a.node.Handoff(ctx, id, to)
}
func (a *ReplicationAdapter) Prune(ctx context.Context) error {
	t, err := a.runtime.admit()
	if err != nil {
		return err
	}
	defer a.runtime.tracker.Complete(t)
	return a.node.Prune(ctx)
}
