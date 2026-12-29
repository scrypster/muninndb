package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/v2/clusterwire"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/replication"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type ClusterConfig struct {
	Node      replication.Config
	Wire      *clusterwire.Config
	Transport replication.PeerTransport
	Wait      func(context.Context, time.Duration) error
	Stop      func()
}

type ReplicationAdapter struct {
	draining atomic.Bool
	stopWire func() error
	node     *replication.Node
	Wire     *clusterwire.Transport
	runtime  *Runtime
	sink     *replicaSink
}

type replicaSink struct {
	subscribers sync.Map
	runtime     *Runtime
	config      ClusterConfig
	opts        storage.Options
	stopped     atomic.Bool
	published   atomic.Pointer[replication.Position]
}

func newReplication(r *Runtime, c ClusterConfig, opts storage.Options) (*ReplicationAdapter, error) {
	if (c.Transport == nil) == (c.Wire == nil) || c.Wait == nil {
		return nil, errors.New("cluster requires a transport and lease timer")
	}
	if c.Node.HistoryID != ([16]byte{}) && c.Node.HistoryID != opts.HistoryID || r.store.HistoryID() != opts.HistoryID || r.store.DatasetID() != opts.DatasetID {
		return nil, replication.ErrPosition
	}
	c.Node.HistoryID = opts.HistoryID
	sink := &replicaSink{runtime: r, opts: opts, config: c}
	cluster := r.store.Cluster()
	anchor, err := cluster.Bootstrap(r.background)
	if err != nil {
		return nil, err
	}
	if anchor != (replication.Position{}) {
		if c.Node.Anchor != (replication.Position{}) && c.Node.Anchor != anchor {
			return nil, replication.ErrPosition
		}
		c.Node.Anchor = anchor
	}
	a := &ReplicationAdapter{runtime: r, sink: sink}
	if c.Wire != nil {
		wire, err := clusterwire.New(*c.Wire, c.Node, sink, cluster, sink, cluster)
		if err != nil {
			return nil, err
		}
		a.Wire = wire
		a.node = wire.Node
		wire.Handle = a.Handle
		a.stopWire = sync.OnceValue(func() error {
			a.draining.Store(true)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			return errors.Join(a.node.DrainWrites(ctx), wire.Shutdown(ctx))
		})
	} else {
		n, err := replication.New(c.Node, sink, cluster, sink, cluster, c.Transport)
		if err != nil {
			return nil, err
		}
		a.node = n
	}
	state, _ := a.node.Status()
	sink.Publish(state)
	return a, nil
}

func (a *replicaSink) Mono() time.Duration { return time.Duration(a.opts.Clock.MonotonicNano()) }
func (a *replicaSink) Wait(ctx context.Context, d time.Duration) error {
	return a.config.Wait(ctx, d)
}

func (a *replicaSink) live(int64) bool { return !a.stopped.Load() }

func (a *replicaSink) follow(s replication.State, until time.Duration) (policy.PeerGrant, error) {
	if s.LeaderID == a.config.Node.ID || s.LeaderTerm != s.Term || s.HistoryID != a.opts.HistoryID || until <= a.Mono() || a.stopped.Load() {
		return policy.PeerGrant{}, replication.ErrFenced
	}
	return policy.IssuePeerGrantWithAuthority(s.LeaderID, s.Term, s.HistoryID, int64(until), a.live)
}

func (a *ReplicationAdapter) submit(ctx context.Context, g policy.Grant, req storage.Prepared) (storage.Commit, error) {
	if a.draining.Load() {
		return storage.Commit{}, replication.ErrFenced
	}
	admission, err := a.node.Admit()
	if err != nil {
		return storage.Commit{}, err
	}
	var commit storage.Commit
	_, err = admission.CommitWrite(ctx, func(state replication.State, auth replication.AuthoritySnapshot, valid func() bool) (replication.Position, error) {
		var pos replication.Position
		var err error
		commit, pos, err = a.runtime.store.Cluster().Submit(ctx, g, req, state, auth, valid)
		return pos, err
	})
	if err != nil {
		return storage.Commit{}, err
	}
	return commit, nil
}

func (a *replicaSink) Publish(s replication.State) {
	a.published.Store(&s.Head)
	a.subscribers.Range(func(key, _ any) bool {
		select {
		case key.(chan struct{}) <- struct{}{}:
		default:
		}
		return true
	})
}

func (a *ReplicationAdapter) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	a.sink.subscribers.Store(ch, struct{}{})
	return ch, func() { a.sink.subscribers.Delete(ch) }
}

func (a *replicaSink) CommitEntry(ctx context.Context, e replication.Entry, s replication.State, auth replication.AuthoritySnapshot, valid func() bool) error {
	peer, err := a.follow(s, auth.LeaseUntilMono)
	if err != nil {
		return err
	}
	if err := a.runtime.store.Cluster().Apply(ctx, peer, e, s, valid); err != nil {
		return err
	}
	for _, op := range e.Ops {
		if op.Kind != codec.ReplOpDeleteRange || op.Key[0] != prefix.VaultAuthoritative {
			continue
		}
		scope, err := prefix.DecodeScope(op.Key[1:])
		if err != nil {
			a.runtime.HNSW.invalidate(nil)
			break
		}
		a.runtime.HNSW.invalidate(&scope)
	}
	return nil
}

func (a *ReplicationAdapter) Begin(peer string) (*replication.Initiator, replication.Hello) {
	return a.node.Begin(peer)
}
func (a *ReplicationAdapter) Challenge(h replication.Hello) (*replication.Responder, replication.Challenge, error) {
	return a.node.Challenge(h)
}
func (a *ReplicationAdapter) StopWire() error {
	if a.stopWire == nil {
		return nil
	}
	return a.stopWire()
}

func (a *ReplicationAdapter) Status() (replication.State, int) {
	s, code := a.node.Status()
	if a.draining.Load() || a.sink.stopped.Load() {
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
		err = a.updateLeader(ctx)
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
	return a.updateLeader(ctx)
}
func (a *ReplicationAdapter) updateLeader(ctx context.Context) error {
	auth, err := a.node.Authority()
	if err != nil {
		return err
	}
	return a.runtime.store.Cluster().UpdateLeader(ctx, *a.sink.published.Load(), auth)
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
	if err := a.node.CatchUp(ctx, id); err != nil {
		return err
	}
	auth, err := a.node.FollowerAuthority()
	if err != nil {
		return err
	}
	return a.runtime.store.UpdateRole(ctx, storage.RoleFence{
		Role: storage.RoleFollower, LeaderID: auth.LeaderID, Term: auth.Term,
		HistoryID: auth.HistoryID, LeaseValidUntilNs: int64(auth.LeaseUntilMono),
	})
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
