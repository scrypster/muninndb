package runtime_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/provider"
	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/replication"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
	"github.com/stretchr/testify/require"
)

type network struct {
	nodes       map[string]*rt.Runtime
	blocked     string
	confirm     func()
	snapshots   int
	beforeFetch func()
}
type transport struct {
	id  string
	net *network
}

func (p transport) Call(ctx context.Context, to string, key replication.Digest, q replication.Request) (replication.Reply, error) {
	if p.net.blocked == to || p.net.blocked == p.id {
		return replication.Reply{}, replication.ErrUnavailable
	}
	if q.Op == replication.Fetch && p.net.beforeFetch != nil {
		p.net.beforeFetch()
	}
	if q.Op == replication.Confirm && p.net.confirm != nil {
		p.net.confirm()
	}
	reply, err := p.net.nodes[to].Replication.Handle(ctx, p.id, key, q)
	if reply.Snapshot != nil {
		p.net.snapshots++
	}
	return reply, err
}

func connect(t *testing.T, n *network, id string) {
	for peer, other := range n.nodes {
		if peer == id {
			continue
		}
		init, h := n.nodes[id].Replication.Begin(peer)
		responder, challenge, err := other.Replication.Challenge(h)
		require.NoError(t, err)
		proof, err := init.Join(challenge)
		require.NoError(t, err)
		ack, err := responder.Accept(proof)
		require.NoError(t, err)
		require.NoError(t, init.Finish(ack))
	}
}

func cluster(t *testing.T) (*network, map[string]rt.Config, *policy.ManualClock) {
	return configuredCluster(t, func(string, *rt.Config) {})
}

func configuredCluster(t *testing.T, configure func(string, *rt.Config)) (*network, map[string]rt.Config, *policy.ManualClock) {
	n := &network{nodes: map[string]*rt.Runtime{}}
	configs := map[string]rt.Config{}
	clock := policy.NewManualClock(1700000000000000000)
	secret := bytes.Repeat([]byte{42}, 32)
	auth, err := storage.NewHMACSnapshotAuthenticator(secret)
	require.NoError(t, err)
	members := []replication.Member{{ID: "a", Role: replication.Cortex}, {ID: "b", Role: replication.Lobe}, {ID: "c", Role: replication.Lobe}}
	p := replication.Policy{ClusterID: "fixture", MembershipGen: 1, ManifestDigest: replication.Digest{7}, Members: members, GrantDuration: time.Second}
	for _, member := range members {
		id := member.ID
		cfg := config()
		cfg.Storage.Clock = clock
		cfg.Storage.SnapshotAuth = auth
		cfg.Cluster = &rt.ClusterConfig{Node: replication.Config{Policy: p, ID: id, Secret: secret}, Transport: transport{id, n}, Wait: func(ctx context.Context, d time.Duration) error { clock.Advance(d); return ctx.Err() }}
		configure(id, &cfg)
		configs[id] = cfg
		n.nodes[id] = openRuntime(t, cfg)
		connect(t, n, id)
	}
	return n, configs, clock
}

func TestClusterHandoffPrunedGapAndLease(t *testing.T) {
	n, cfg, clock := cluster(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	a, b, c := n.nodes["a"], n.nodes["b"], n.nodes["c"]
	cmd, err := storage.PrepareCreateVault("paused", clock)
	require.NoError(t, err)
	admin := grant(t, a, "")
	_, err = a.Submit(ctx, admin, cmd)
	require.ErrorIs(t, err, replication.ErrFenced)
	require.NoError(t, a.Replication.Promote(ctx, 1))
	g := vault(t, a, cfg["a"], "replicated")
	id := remember(t, a, cfg["a"], g, [32]byte{}, 1, nil)
	for _, peer := range []*rt.Runtime{b, c} {
		require.NoError(t, peer.Replication.CatchUp(ctx, "a"))
		require.Equal(t, id, resolve(t, peer, g, id).ResolvedID)
	}
	n.confirm = func() {
		_, err := a.Submit(ctx, admin, cmd)
		require.ErrorIs(t, err, replication.ErrFenced)
	}
	handoff, err := a.Replication.Handoff(ctx, "transfer", "b")
	require.NoError(t, err)
	require.Equal(t, uint64(2), handoff.Final.Seq)
	_, err = a.Submit(ctx, admin, cmd)
	require.ErrorIs(t, err, replication.ErrFenced)
	newest := remember(t, b, cfg["b"], g, [32]byte{}, 2, nil)
	for _, peer := range []*rt.Runtime{a, c} {
		require.NoError(t, peer.Replication.CatchUp(ctx, "b"))
	}
	newest = remember(t, b, cfg["b"], g, [32]byte{}, 4, nil)
	clock.Advance(replication.MaxAge + time.Second)
	_, err = b.Submit(ctx, admin, cmd)
	require.ErrorIs(t, err, replication.ErrFenced)
	require.NoError(t, b.Replication.Promote(ctx, 3))
	require.NoError(t, b.Replication.Prune(ctx))
	require.NoError(t, c.Close(ctx))
	fresh := cfg["c"]
	fresh.Storage.FS = config().Storage.FS
	c = openRuntime(t, fresh)
	n.nodes["c"] = c
	connect(t, n, "c")
	require.NoError(t, c.Replication.CatchUp(ctx, "b"))
	require.Equal(t, 1, n.snapshots)
	require.Equal(t, newest, resolve(t, c, g, newest).ResolvedID)
	next := remember(t, b, cfg["b"], g, [32]byte{}, 3, nil)
	require.NoError(t, c.Replication.CatchUp(ctx, "b"))
	require.Equal(t, next, resolve(t, c, g, next).ResolvedID)
}

func TestDeposedLeaderHaltPersists(t *testing.T) {
	n, cfg, clock := cluster(t)
	ctx := t.Context()
	a, b, c := n.nodes["a"], n.nodes["b"], n.nodes["c"]
	require.NoError(t, a.Replication.Promote(ctx, 1))
	g := vault(t, a, cfg["a"], "replicated")
	require.NoError(t, b.Replication.CatchUp(ctx, "a"))
	require.NoError(t, c.Replication.CatchUp(ctx, "a"))
	n.blocked = "a"
	remember(t, a, cfg["a"], g, [32]byte{}, 1, nil)
	clock.Advance(2 * time.Second)
	require.NoError(t, b.Replication.Promote(ctx, 2))
	remember(t, b, cfg["b"], g, [32]byte{}, 2, nil)
	n.blocked = ""
	require.ErrorIs(t, a.Replication.CatchUp(ctx, "b"), replication.ErrHalted)
	require.NoError(t, a.Close(ctx))
	a = openRuntime(t, cfg["a"])
	state, status := a.Replication.Status()
	require.True(t, state.Halted)
	require.Equal(t, 503, status)
	require.ErrorIs(t, a.Replication.Promote(ctx, 3), replication.ErrFenced)
}

type syncBarrier struct {
	vfs.FS
	remaining atomic.Int32
	reached   chan struct{}
	stopped   chan struct{}
	ctx       context.Context
}

func (b *syncBarrier) Create(name string) (vfs.File, error) {
	f, err := b.FS.Create(name)
	if err != nil || !strings.HasSuffix(name, ".log") {
		return f, err
	}
	return &barrierFile{f, b}, nil
}

type barrierFile struct {
	vfs.File
	barrier *syncBarrier
}

func (f *barrierFile) SyncData() error {
	if err := f.File.SyncData(); err != nil {
		return err
	}
	return f.barrier.pause()
}

type installBarrier struct {
	storage.SnapshotAuthenticator
	barrier *syncBarrier
}

func (a installBarrier) VerifyManifest(m storage.SnapshotManifest) error {
	if err := a.SnapshotAuthenticator.VerifyManifest(m); err != nil {
		return err
	}
	return a.barrier.pause()
}

func (b *syncBarrier) pause() error {
	if b.remaining.Add(-1) == 0 {
		close(b.reached)
		select {
		case <-b.stopped:
		case <-b.ctx.Done():
			return b.ctx.Err()
		}
	}
	return nil
}

func TestCloseDrainsReplicatedCommit(t *testing.T) {
	for _, path := range []string{"leader", "apply", "snapshot"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			target := "b"
			if path == "leader" {
				target = "a"
			}
			barrier := &syncBarrier{FS: vfs.NewMem(), reached: make(chan struct{}), stopped: make(chan struct{}), ctx: ctx}
			install := func(c *rt.Config) {
				if path == "snapshot" {
					c.Storage.FS = barrier.FS
					c.Storage.SnapshotAuth = installBarrier{c.Storage.SnapshotAuth, barrier}
				} else {
					c.Storage.FS = barrier
				}
				c.Cluster.Stop = func() { close(barrier.stopped) }
			}
			n, configs, clock := configuredCluster(t, func(id string, c *rt.Config) {
				if id == target && path != "snapshot" {
					install(c)
				}
			})
			a := n.nodes["a"]
			require.NoError(t, a.Replication.Promote(ctx, 1))
			g := vault(t, a, configs["a"], "replicated")
			cfg := configs[target]
			if path != "leader" {
				require.NoError(t, n.nodes[target].Replication.CatchUp(ctx, "a"))
			}
			if path == "snapshot" {
				require.NoError(t, n.nodes["c"].Replication.CatchUp(ctx, "a"))
				clock.Advance(replication.MaxAge + time.Second)
				require.NoError(t, a.Replication.Promote(ctx, 2))
				require.NoError(t, a.Replication.Prune(ctx))
				require.NoError(t, n.nodes[target].Close(ctx))
				install(&cfg)
				n.nodes[target] = openRuntime(t, cfg)
				connect(t, n, target)
			}
			r := n.nodes[target]
			cmd, err := storage.PrepareRemember(storage.RememberInput{Concept: "commit", Content: "survives shutdown"}, clock)
			require.NoError(t, err)
			if path != "leader" {
				submit(t, a, g, cmd)
			}
			switch path {
			case "leader", "apply":
				barrier.remaining.Store(1)
			case "snapshot":
				barrier.remaining.Store(3)
			}
			done := make(chan error, 1)
			go func() {
				if path == "leader" {
					_, err := a.Submit(ctx, g, cmd)
					done <- err
				} else {
					done <- r.Replication.CatchUp(ctx, "a")
				}
			}()
			select {
			case <-barrier.reached:
			case err := <-done:
				t.Fatalf("commit exited before commit barrier: %v", err)
			case <-ctx.Done():
				t.Fatalf("commit barrier timed out: %v (commit returned %v)", ctx.Err(), <-done)
			}
			require.NoError(t, r.Close(ctx))
			commitErr := <-done
			cfg.Cluster.Stop = nil
			reopened := openRuntime(t, cfg)
			require.NoError(t, commitErr)
			state, _ := reopened.Replication.Status()
			require.Equal(t, uint64(2), state.Head.Seq)
			require.Equal(t, path == "snapshot", n.snapshots == 1)
			v, err := reopened.Pin(ctx, g)
			require.NoError(t, err)
			defer v.Close()
			stats, err := v.Stats()
			require.NoError(t, err)
			require.Equal(t, uint64(1), stats.Total)
		})
	}
}

func TestFollowerClearReleasesGraphBudget(t *testing.T) {
	ctx := t.Context()
	n, configs, clock := configuredCluster(t, func(id string, c *rt.Config) {
		if id == "b" {
			c.GraphBudget = hnsw.NewMemoryBudget(100)
		}
	})
	a, b := n.nodes["a"], n.nodes["b"]
	require.NoError(t, a.Replication.Promote(ctx, 1))
	cfg := configs["a"]
	alpha, beta := vault(t, a, cfg, "alpha"), vault(t, a, cfg, "beta")
	space := register(t, a, alpha, model(2))
	register(t, a, beta, model(2))
	for _, g := range []policy.Grant{alpha, beta} {
		remember(t, a, cfg, g, space, 1, []float32{1, 0})
	}
	require.NoError(t, b.Replication.CatchUp(ctx, "a"))
	require.NoError(t, b.HNSW.Rebuild(ctx, alpha, space))
	require.ErrorIs(t, b.HNSW.Rebuild(ctx, beta, space), hnsw.ErrMemoryBudget)
	submit(t, a, alpha, storage.PrepareClearVault(clock))
	require.NoError(t, b.Replication.CatchUp(ctx, "a"))
	require.Zero(t, n.snapshots)
	require.Zero(t, configs["b"].GraphBudget.ResidentBytes())
	require.NoError(t, b.HNSW.Rebuild(ctx, beta, space))
}

func TestSingleStoreRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	fs := vfs.NewStrictMem()
	leader := &syncBarrier{FS: fs}
	follower := &syncBarrier{FS: vfs.NewMem()}
	n, configs, clock := configuredCluster(t, func(id string, c *rt.Config) {
		c.Storage.Path = "pebble-v2"
		switch id {
		case "a":
			c.Storage.FS = leader
			probes(t, c, nil, nil)
		case "b":
			c.Storage.FS = follower
		}
	})
	root, err := fs.OpenDir("/")
	require.NoError(t, err)
	require.NoError(t, root.Sync())
	require.NoError(t, root.Close())
	a, b := n.nodes["a"], n.nodes["b"]
	require.NoError(t, a.Replication.Promote(ctx, 1))
	cfg := configs["a"]
	g := vault(t, a, cfg, "transitions")
	id := remember(t, a, cfg, g, [32]byte{}, 1, nil)
	s := model(2)
	spec, err := rt.StorageSpec(s)
	require.NoError(t, err)
	space := spec.SpaceID()
	leader.remaining.Store(0)
	require.NoError(t, a.Spaces.Begin(ctx, g, s))
	require.Equal(t, int32(-1), leader.remaining.Load())
	_, done, err := a.Calibration.Schedule(ctx, g, s, calibration.Policy{})
	require.NoError(t, err)
	awaitCalibration(t, ctx, done)
	require.Equal(t, int32(-2), leader.remaining.Load())
	state, _ := a.Replication.Status()
	require.Equal(t, uint64(4), state.Head.Seq)
	var syncs []int32
	n.beforeFetch = func() { syncs = append(syncs, -follower.remaining.Swap(0)) }
	require.NoError(t, b.Replication.CatchUp(ctx, "a"))
	n.beforeFetch = nil
	require.Equal(t, []int32{1, 1, 1, 1}, syncs[1:])
	require.NoError(t, n.nodes["c"].Replication.CatchUp(ctx, "a"))
	clock.Advance(replication.MaxAge + time.Second)
	require.NoError(t, a.Replication.Promote(ctx, 2))
	require.NoError(t, a.Replication.Prune(ctx))
	require.NoError(t, n.nodes["c"].Close(ctx))
	fresh := configs["c"]
	fresh.Storage.FS = vfs.NewMem()
	c := openRuntime(t, fresh)
	n.nodes["c"] = c
	connect(t, n, "c")
	require.NoError(t, c.Replication.CatchUp(ctx, "a"))
	require.Equal(t, 1, n.snapshots)
	for _, peer := range []*rt.Runtime{a, b, c} {
		v, err := peer.Pin(ctx, g)
		require.NoError(t, err)
		job, ok, err := v.GetSpaceObligation(space, id)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(1), job.Epoch)
		cursor, ok, err := v.SpaceTransitionCursor(space)
		require.NoError(t, err)
		require.True(t, ok && cursor.Enumerated)
		prior, ok, err := v.CalibrationSnapshot(space)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, calibration.ModelCorpusPrior, prior.Basis)
		require.NoError(t, v.Close())
	}
	jobs, err := a.Spaces.Pending(ctx, g)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	leader.remaining.Store(0)
	applied, err := a.Spaces.Complete(ctx, g, jobs[0], []float32{0, 1})
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, a.Spaces.Cutover(ctx, g))
	require.Equal(t, int32(-2), leader.remaining.Load())
	head, _ := a.Replication.Status()
	require.NoError(t, c.Replication.CatchUp(ctx, "a"))
	fs.SetIgnoreSyncs(true)
	require.NoError(t, a.Close(ctx))
	fs.ResetToSyncedState()
	fs.SetIgnoreSyncs(false)
	dirs, err := fs.List("/")
	require.NoError(t, err)
	require.Equal(t, []string{"pebble-v2"}, dirs)
	probes(t, &cfg, nil, nil)
	reopened := openRuntime(t, cfg)
	for _, peer := range []*rt.Runtime{reopened, c} {
		st, _ := peer.Replication.Status()
		require.Equal(t, head.Head, st.Head)
		require.Equal(t, st.Head, st.Applied)
		active, err := peer.Spaces.State(ctx, g)
		require.NoError(t, err)
		require.Equal(t, 2, active.Active.Dim)
		v, err := peer.Pin(ctx, g)
		require.NoError(t, err)
		require.Equal(t, head.Head.Seq, v.Stamp().Seq)
		pending, err := v.ListSpaceObligations(space)
		require.NoError(t, err)
		require.Empty(t, pending)
		vec, ok, err := v.Vectors().GetVector(space, id)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []float32{0, 1}, vec.ToFloat32())
		require.NoError(t, v.Close())
	}
	floor, err := reopened.Calibration.Floor(ctx, g, s, calibration.Policy{})
	require.NoError(t, err)
	require.Equal(t, calibration.ModelCorpusPrior, floor.Basis)
}

type expireAfterCheck struct {
	*policy.ManualClock
	armed atomic.Bool
}

func (c *expireAfterCheck) MonotonicNano() int64 {
	now := c.ManualClock.MonotonicNano()
	if c.armed.Swap(false) {
		c.Advance(2 * time.Second)
	}
	return now
}

func TestLeaseExpiresDuringSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, path := range []string{"leader", "apply", "snapshot"} {
		t.Run(path, func(t *testing.T) {
			target := "b"
			if path == "leader" {
				target = "a"
			}
			barrier := &syncBarrier{FS: vfs.NewMem(), ctx: ctx, reached: make(chan struct{}), stopped: make(chan struct{})}
			n, configs, clock := configuredCluster(t, func(id string, c *rt.Config) {
				if id == target && path != "snapshot" {
					c.Storage.FS = barrier
				}
			})
			a := n.nodes["a"]
			require.NoError(t, a.Replication.Promote(ctx, 1))
			g := vault(t, a, configs["a"], "lease")
			var expiry expireAfterCheck
			if path == "snapshot" {
				for _, id := range []string{"b", "c"} {
					require.NoError(t, n.nodes[id].Replication.CatchUp(ctx, "a"))
				}
				clock.Advance(replication.MaxAge + time.Second)
				require.NoError(t, a.Replication.Promote(ctx, 2))
				require.NoError(t, a.Replication.Prune(ctx))
				require.NoError(t, n.nodes[target].Close(ctx))
				cfg := configs[target]
				cfg.Storage.FS = vfs.NewMem()
				cfg.Storage.SnapshotAuth = installBarrier{cfg.Storage.SnapshotAuth, barrier}
				expiry.ManualClock = clock
				cfg.Storage.Clock = &expiry
				configs[target] = cfg
				n.nodes[target] = openRuntime(t, configs[target])
				connect(t, n, target)
			}
			r := n.nodes[target]
			cmd, err := storage.PrepareRemember(storage.RememberInput{Concept: "pending", Content: "during sync"}, clock)
			require.NoError(t, err)
			if path == "apply" {
				require.NoError(t, r.Replication.CatchUp(ctx, "a"))
			}
			if path != "leader" {
				submit(t, a, g, cmd)
			}
			if path == "snapshot" {
				barrier.remaining.Store(3)
			} else {
				barrier.remaining.Store(1)
			}
			done := make(chan error, 1)
			go func() {
				if target == "a" {
					_, err := r.Submit(ctx, g, cmd)
					done <- err
				} else {
					done <- r.Replication.CatchUp(ctx, "a")
				}
			}()
			select {
			case <-barrier.reached:
			case err := <-done:
				t.Fatalf("early exit: %v", err)
			case <-ctx.Done():
				t.Fatalf("sync timed out: %v", <-done)
			}
			if path == "snapshot" {
				expiry.armed.Store(true)
			} else {
				clock.Advance(2 * time.Second)
			}
			close(barrier.stopped)
			err = <-done
			require.ErrorIs(t, err, replication.ErrUncertain)
			require.Equal(t, path == "snapshot", n.snapshots == 1)
			halted, _ := r.Replication.Status()
			require.NoError(t, r.Close(ctx))
			reopened := openRuntime(t, configs[target])
			state, status := reopened.Replication.Status()
			require.Equal(t, 503, status)
			require.Equal(t, uint64(2), state.Head.Seq)
			require.Equal(t, state.Head, halted.Head)
			require.True(t, state.Halted)
			require.True(t, halted.Halted)
			require.ErrorIs(t, err, replication.ErrHalted)
			require.ErrorIs(t, reopened.Replication.Promote(ctx, 3), replication.ErrFenced)
		})
	}
}

func TestClusterOnExistingStore(t *testing.T) {
	cfg := config()
	clock := cfg.Storage.Clock.(*policy.ManualClock)
	standalone := openRuntime(t, cfg)
	g := vault(t, standalone, cfg, "orchard")
	first := remember(t, standalone, cfg, g, [32]byte{}, 1, nil)
	require.NoError(t, standalone.Close(t.Context()))
	secret := bytes.Repeat([]byte{37}, 32)
	auth, err := storage.NewHMACSnapshotAuthenticator(secret)
	require.NoError(t, err)
	cfg.Storage.SnapshotAuth = auth
	cfg.Cluster = &rt.ClusterConfig{Node: replication.Config{ID: "a", Secret: secret, Policy: replication.Policy{ClusterID: "cluster", MembershipGen: 1, ManifestDigest: replication.Digest{7}, Members: []replication.Member{{ID: "a", Role: replication.Cortex}}, GrantDuration: time.Second}}, Transport: transport{}, Wait: func(ctx context.Context, d time.Duration) error { clock.Advance(d); return ctx.Err() }}
	for i := range 2 {
		r := openRuntime(t, cfg)
		state, _ := r.Replication.Status()
		clock.Advance(2 * time.Second)
		require.NoError(t, r.Replication.Promote(t.Context(), state.Term+1))
		require.Equal(t, first, resolve(t, r, g, first).ResolvedID)
		remember(t, r, cfg, g, [32]byte{}, i+2, nil)
		require.NoError(t, r.Close(t.Context()))
	}
}

func TestFollowerHealthPersistsWithoutLogTraffic(t *testing.T) {
	n, _, clock := cluster(t)
	ctx := t.Context()
	leader, follower := n.nodes["a"], n.nodes["b"]
	require.NoError(t, leader.Replication.Promote(ctx, 1))
	require.NoError(t, follower.Replication.CatchUp(ctx, "a"))
	before, code := follower.Replication.Status()
	require.Equal(t, 200, code)
	backend := provider.BackendID{Endpoint: "endpoint", Model: "test", Purpose: "embed"}
	health := provider.NewV2StateStore(follower.Store(), clock)
	require.NoError(t, health.Save(backend, provider.PersistedState{State: provider.StatePausedOperatorAction, UpdatedAt: time.Unix(1700000000, 0).UTC()}))
	_, found, err := health.Load(backend)
	require.NoError(t, err)
	require.True(t, found)
	_, found, err = provider.NewV2StateStore(leader.Store(), clock).Load(backend)
	require.NoError(t, err)
	require.False(t, found)
	after, _ := follower.Replication.Status()
	require.Equal(t, before.Head, after.Head)
}

func TestClusterBootstrapAfterLastVaultDeleted(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	n, cfg, clock := configuredCluster(t, func(id string, c *rt.Config) {
		path := dir
		if id != "a" {
			path = t.TempDir()
		}
		c.Storage.FS = vfs.Default
		c.Storage.Path = filepath.Join(path, "pebble-v2")
		session, err := upgrade.EnsureV2(path, upgrade.Options{Target: upgrade.NewClusterTarget(c.Storage.DatasetID, c.Storage.HistoryID)})
		require.NoError(t, err)
		require.NoError(t, session.Close())
		standalone := *c
		standalone.Cluster = nil
		r := openRuntime(t, standalone)
		g := vault(t, r, standalone, "temporary")
		remember(t, r, standalone, g, [32]byte{}, 1, nil)
		del, err := storage.PrepareDeleteVault("temporary")
		require.NoError(t, err)
		submit(t, r, g, del)
		require.NoError(t, r.Close(ctx))
	})
	a, b := n.nodes["a"], n.nodes["b"]
	clock.Advance(cfg["a"].Cluster.Node.GrantDuration)
	state, _ := a.Replication.Status()
	require.Equal(t, uint64(3), state.Head.Seq)
	require.NoError(t, a.Replication.Promote(ctx, state.Term+1))
	g := vault(t, a, cfg["a"], "after")
	id := remember(t, a, cfg["a"], g, [32]byte{}, 2, nil)
	require.NoError(t, b.Replication.CatchUp(ctx, "a"))
	require.Equal(t, id, resolve(t, b, g, id).ResolvedID)
	require.NoError(t, a.Close(ctx))
	session, err := upgrade.EnsureV2(dir, upgrade.Options{Target: upgrade.NewTarget()})
	require.NoError(t, err)
	require.NoError(t, upgrade.NewTarget().CheckIndexes(dir, session.DB))
	require.NoError(t, session.Close())
	reopened := openRuntime(t, cfg["a"])
	require.Equal(t, id, resolve(t, reopened, g, id).ResolvedID)
}

func TestSentinelLocalProviderHealth(t *testing.T) {
	n, _, clock := configuredCluster(t, func(_ string, c *rt.Config) { c.Cluster.Node.Members[2].Role = replication.Sentinel })
	sentinel := n.nodes["c"]
	health, err := storage.PrepareSetProviderHealth(codec.ProviderHealth{BackendID: [32]byte{1}, Generation: 1, StatusCode: 429})
	require.NoError(t, err)
	admin := grant(t, sentinel, "")
	_, err = sentinel.Submit(t.Context(), admin, health)
	require.NoError(t, err)
	create, err := storage.PrepareCreateVault("denied", clock)
	require.NoError(t, err)
	_, err = sentinel.Submit(t.Context(), admin, create)
	require.ErrorIs(t, err, replication.ErrFenced)
}

func TestClusterNoOpKeepsLeaderLive(t *testing.T) {
	for _, kind := range []string{"decay", "digest"} {
		t.Run(kind, func(t *testing.T) {
			n, cfg, clock := cluster(t)
			ctx := t.Context()
			leader, follower := n.nodes["a"], n.nodes["b"]
			require.NoError(t, leader.Replication.Promote(ctx, 1))
			g := vault(t, leader, cfg["a"], "replicated")
			var cmd storage.Prepared
			var result any
			var err error
			if kind == "digest" {
				id := remember(t, leader, cfg["a"], g, [32]byte{}, 1, nil)
				cmd, err = storage.PrepareDigestUpdate(storage.DigestUpdate{ID: id, InputRev: 1, Applied: storage.DigestEmbed, Live: true})
				require.NoError(t, err)
				submit(t, leader, g, cmd)
			} else {
				cmd, err = storage.PrepareDecayAssocWeights(storage.AssocDecay{HalfLife: time.Hour})
				require.NoError(t, err)
				result = storage.AssocDecayResult{}
			}
			before, _ := leader.Replication.Status()
			commit, err := leader.Submit(ctx, g, cmd)
			after, status := leader.Replication.Status()
			require.NoError(t, err)
			require.Equal(t, 200, status)
			require.Equal(t, before.Head, after.Head)
			require.Equal(t, before.Head.Seq, commit.Seq)
			require.NotZero(t, commit.Ticket)
			require.Equal(t, result, commit.Result)

			id := remember(t, leader, cfg["a"], g, [32]byte{}, 2, nil)
			require.NoError(t, follower.Replication.CatchUp(ctx, "a"))
			require.Equal(t, id, resolve(t, follower, g, id).ResolvedID)
			state, _ := follower.Replication.Status()
			require.Equal(t, before.Head.Seq+1, state.Applied.Seq)
			clock.Advance(2 * time.Second)
			_, err = leader.Submit(ctx, g, cmd)
			require.ErrorIs(t, err, replication.ErrFenced)
		})
	}
}
