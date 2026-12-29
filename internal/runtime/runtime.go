package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/app"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/work"
	"golang.org/x/sync/semaphore"
)

type Config struct {
	Storage       storage.Options
	MetadataPath  string
	Streams       stream.Config
	RollbackGrace time.Duration
	GraphBudget   *hnsw.MemoryBudget
	Providers     map[spaces.SpaceID]Backend
	Corpus        *calibration.Corpus
	BundledBGE    *spaces.SpaceSpec
	Cluster       *ClusterConfig
}

type Runtime struct {
	Catalog     *app.OpCatalog
	Streams     *stream.Registry
	Spaces      *SpacesAdapter
	Calibration *CalibrationAdapter
	Replication *ReplicationAdapter
	HNSW        *HNSWBridge

	store      *storage.Store
	clock      policy.Clock
	metadata   *pebble.DB
	tracker    *work.Tracker
	background context.Context
	cancel     context.CancelFunc
	managers   map[*provider.Manager]bool
	gates      [64]*semaphore.Weighted
	mu         sync.Mutex
	closing    bool
	done       chan struct{}
	closeErr   error
}

type wallClock struct{ policy.Clock }

func (c wallClock) Now() time.Time { return time.Unix(0, c.NowUnixNano()).UTC() }

func Open(ctx context.Context, c Config) (*Runtime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts := c.Storage
	if opts.Clock == nil || opts.FS == nil || opts.Path == "" || c.MetadataPath == "" || c.MetadataPath == opts.Path || c.GraphBudget == nil {
		return nil, errors.New("runtime requires a clock, filesystem, distinct storage and metadata paths and graph budget")
	}
	manager, err := spaces.NewTransitionManager(wallClock{opts.Clock}, c.RollbackGrace)
	if err != nil {
		return nil, err
	}
	if opts.WorkTracker == nil {
		opts.WorkTracker = work.NewTracker()
	}
	if c.Cluster != nil {
		opts.InitialRole = storage.RoleFence{Role: storage.RoleUnknown}
		if opts.SnapshotAuth == nil || opts.HistoryID == ([16]byte{}) || opts.DatasetID == ([16]byte{}) {
			return nil, storage.ErrInvalidRequest
		}
	} else if opts.InitialRole.Role != storage.RoleStandalone {
		return nil, storage.ErrNotLeader
	}
	r := &Runtime{clock: opts.Clock, tracker: opts.WorkTracker, Catalog: app.DefaultCatalog(), Streams: stream.NewRegistry(c.Streams), done: make(chan struct{}), managers: make(map[*provider.Manager]bool)}
	for i := range r.gates {
		r.gates[i] = semaphore.NewWeighted(storage.DefaultQueueMaxEnvelopes)
	}
	r.store, err = storage.Open(opts)
	if err != nil {
		return nil, err
	}
	r.metadata, err = pebble.Open(c.MetadataPath, &pebble.Options{FS: opts.FS})
	if err != nil {
		return nil, errors.Join(err, r.store.Close())
	}
	r.background, r.cancel = context.WithCancel(context.WithoutCancel(ctx))
	r.HNSW = &HNSWBridge{runtime: r, budget: c.GraphBudget, images: make(map[imageKey]*generation)}
	meta := pebbleMetadata{r.metadata}
	r.Spaces = &SpacesAdapter{runtime: r, manager: manager, metadata: meta}
	if c.Cluster != nil {
		r.Replication, err = newReplication(r, *c.Cluster, opts)
		if err != nil {
			return nil, errors.Join(err, r.Close(context.Background()))
		}
	}
	r.Calibration, err = newCalibration(r, c, meta)
	if err != nil {
		return nil, errors.Join(err, r.Close(context.Background()))
	}
	for m := range r.managers {
		m.Start(r.background)
	}
	return r, nil
}

func (r *Runtime) DatasetID() [16]byte { return r.store.DatasetID() }
func (r *Runtime) LookupVault(name string) ([16]byte, [16]byte, bool) {
	return r.store.LookupVault(name)
}
func (r *Runtime) Pin(ctx context.Context, g policy.Grant) (storage.View, error) {
	t, err := r.admit()
	if err != nil {
		return nil, err
	}
	defer r.tracker.Complete(t)
	return r.store.Pin(ctx, g)
}

func (r *Runtime) admit() (work.Ticket, error) {
	ticket := r.tracker.Admit()
	r.mu.Lock()
	closing := r.closing
	r.mu.Unlock()
	if closing {
		r.tracker.Complete(ticket)
		return 0, storage.ErrStoreClosed
	}
	return ticket, nil
}

func (r *Runtime) enter(ctx context.Context, g policy.Grant, weight int64) (func(), error) {
	gate := r.gates[g.VaultID()[15]%64]
	if err := gate.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	return func() { gate.Release(weight) }, nil
}

func (r *Runtime) Submit(ctx context.Context, g policy.Grant, req storage.Prepared) (storage.Commit, error) {
	t, err := r.admit()
	if err != nil {
		return storage.Commit{}, err
	}
	defer r.tracker.Complete(t)
	release, err := r.enter(ctx, g, 1)
	if err != nil {
		return storage.Commit{}, err
	}
	defer release()
	commit, err := r.submit(ctx, g, req)
	if _, cleared := commit.Result.(storage.ClearVaultResult); cleared && err == nil {
		scope := scopeOf(g)
		r.HNSW.invalidate(&scope)
	}
	return commit, err
}

func (r *Runtime) submit(ctx context.Context, g policy.Grant, req storage.Prepared) (storage.Commit, error) {
	if r.Replication != nil {
		return r.Replication.submit(ctx, g, req)
	}
	if err := ctx.Err(); err != nil {
		return storage.Commit{}, err
	}
	return r.store.Submit(context.WithoutCancel(ctx), g, req)
}

func (r *Runtime) WaitIdle(ctx context.Context, t work.Ticket) (work.DrainReport, error) {
	return r.tracker.WaitIdle(ctx, t)
}

func (r *Runtime) Close(ctx context.Context) error {
	r.mu.Lock()
	if !r.closing {
		r.closing = true
		go r.shutdown()
	}
	r.mu.Unlock()
	select {
	case <-r.done:
		return r.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runtime) shutdown() {
	defer close(r.done)
	r.Streams.SealAndCancel("shutdown")
	r.cancel()
	var wg sync.WaitGroup
	for m := range r.managers {
		wg.Go(m.Stop)
	}
	if r.Replication != nil {
		if stop := r.Replication.journal.config.Stop; stop != nil {
			wg.Go(stop)
		}
	}
	wg.Wait()
	ctx := context.Background()
	_, err := r.WaitIdle(ctx, r.tracker.LatestTicket())
	if r.Replication != nil {
		r.Replication.journal.stopped.Store(true)
	}
	r.HNSW.invalidate(nil)
	r.closeErr = errors.Join(err, r.metadata.Close(), r.store.Close(), r.store.WaitDBClosed(ctx))
}

func scopeOf(g policy.Grant) prefix.Scope {
	return prefix.Scope{DatasetID: g.DatasetID(), VaultID: g.VaultID(), IncarnationID: g.Incarnation()}
}
