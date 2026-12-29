package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/scrypster/muninndb/internal/config"
	legacy "github.com/scrypster/muninndb/internal/replication"
	"github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/transport/rest"
	"github.com/scrypster/muninndb/internal/v2/clusterwire"
	"github.com/scrypster/muninndb/internal/v2/replication"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
)

type daemonCluster struct {
	cfg              config.ClusterConfig
	node             replication.Config
	dataset, history [16]byte
	addresses        map[string]string
	tls              *legacy.ClusterTLS
	tokens           *legacy.JoinTokenManager
	rt               *runtime.Runtime
	wire             *clusterwire.Transport
	cancel           context.CancelFunc
	wg               sync.WaitGroup
	transferring     atomic.Bool
	mu               sync.RWMutex
	peers            map[string]replication.State
	sampled          time.Time
	roleMu           sync.Mutex
	cognition        *daemonCognition
}

func configureCluster(cfg config.ClusterConfig) (*daemonCluster, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	members, err := cfg.Protocol3Members()
	if err != nil {
		return nil, err
	}
	c := &daemonCluster{cfg: cfg, addresses: make(map[string]string), tokens: legacy.NewJoinTokenManager(cfg.ClusterSecret, time.Duration(cfg.JoinTokenTTLMin)*time.Minute)}
	identity := sha256.Sum256([]byte("muninn-cluster-v3\x00" + cfg.ClusterSecret))
	c.dataset = [16]byte(identity[:16])
	c.history = [16]byte(identity[16:])
	c.node = replication.Config{ID: cfg.NodeID, Secret: []byte(cfg.ClusterSecret), Policy: replication.Policy{
		ClusterID: fmt.Sprintf("%x", c.dataset), MembershipGen: 1, ManifestDigest: upgrade.ManifestDigest(),
		GrantDuration: time.Duration(cfg.LeaseTTL) * time.Second, MaxClockDriftPPM: 1000,
	}}
	for _, m := range members {
		role := map[string]replication.Role{"primary": replication.Cortex, "replica": replication.Lobe, "auto": replication.Lobe, "sentinel": replication.Sentinel, "observer": replication.Observer}[m.Role]
		c.addresses[m.ID] = m.Addr
		c.node.Members = append(c.node.Members, replication.Member{ID: m.ID, Role: role})
	}
	return c, nil
}

func waitLease(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *daemonCluster) configureRuntime(cfg *runtime.Config, dir string) error {
	wire := &clusterwire.Config{Timeout: 5 * time.Second, MaxSnapshotBytes: 1 << 40, Peers: map[string]string{}}
	scheme := "http://"
	if c.cfg.TLS.Enabled {
		scheme = "https://"
		c.tls = legacy.NewClusterTLS(c.cfg.TLS)
		if err := c.tls.Bootstrap(c.node.ID, dir); err != nil {
			return err
		}
		var err error
		wire.ServerTLS, err = c.tls.ServerTLSConfig()
		if err != nil {
			return err
		}
		wire.ClientTLS, err = c.tls.ClientTLSConfig()
		if err != nil {
			return err
		}
	}
	for id, addr := range c.addresses {
		wire.Peers[id] = scheme + addr
	}
	auth, err := storage.NewHMACSnapshotAuthenticator(c.node.Secret)
	if err != nil {
		return err
	}
	cfg.Storage.SnapshotAuth = auth
	cfg.Cluster = &runtime.ClusterConfig{Node: c.node, Wire: wire, Wait: waitLease}
	return nil
}

func (c *daemonCluster) formationTimeout() time.Duration {
	if c == nil {
		return 0
	}
	return max(30*time.Second, 3*c.node.GrantDuration)
}

func (c *daemonCluster) start(rt *runtime.Runtime, ln net.Listener) error {
	c.rt = rt
	c.wire = rt.Replication.Wire
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	failed := make(chan error, 1)
	c.wg.Go(func() {
		if err := c.wire.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
			cancel()
			slog.Error("peer listener stopped", "err", err)
		}
	})
	ready := make(chan struct{})
	c.wg.Go(func() { c.run(ctx, ready) })
	timeout := time.NewTimer(c.formationTimeout())
	defer timeout.Stop()
	select {
	case <-ready:
		return nil
	case err := <-failed:
		return err
	case <-timeout.C:
		return errors.New("timed out waiting for protocol-3 membership and a healthy leader")
	}
}

func (c *daemonCluster) setCognition(d *daemonCognition) {
	c.roleMu.Lock()
	defer c.roleMu.Unlock()
	c.cognition = d
	if d != nil {
		d.setLeader(!c.IsFollower())
	}
}

func (c *daemonCluster) updateRole() {
	c.roleMu.Lock()
	defer c.roleMu.Unlock()
	if c.cognition != nil {
		c.cognition.setLeader(!c.IsFollower())
	}
}

func (c *daemonCluster) drainCognition(ctx context.Context) error {
	c.roleMu.Lock()
	defer c.roleMu.Unlock()
	if !c.IsLeader() {
		return replication.ErrFenced
	}
	if c.cognition == nil {
		return nil
	}
	c.cognition.setLeader(false)
	return c.cognition.store.TransitionCache().Flush(ctx)
}

func (c *daemonCluster) waitForFollowers(ctx context.Context) error {
	for c.IsLeader() {
		peers, err := c.wire.Node.Peers()
		if err != nil {
			return err
		}
		caughtUp := true
		for _, peer := range peers {
			if peer.Lag > 0 {
				caughtUp = false
				break
			}
		}
		if caughtUp {
			return nil
		}
		if err := waitLease(ctx, 10*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func (c *daemonCluster) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), min(3*time.Second, 2*c.interval()+time.Second))
	defer cancel()
	if err := c.waitForFollowers(ctx); err != nil {
		slog.Warn("cluster followers have not confirmed final writes", "err", err)
	}
	c.cancel()
	err := c.rt.Replication.StopWire()
	c.wg.Wait()
	return err
}

func (c *daemonCluster) interval() time.Duration {
	return min(time.Duration(c.cfg.HeartbeatMS)*time.Millisecond, c.node.GrantDuration/4)
}

func (c *daemonCluster) run(ctx context.Context, ready chan struct{}) {
	tick := time.NewTicker(c.interval())
	defer tick.Stop()
	var prune <-chan time.Time
	if c.cfg.PruneIntervalSec > 0 {
		timer := time.NewTicker(time.Duration(c.cfg.PruneIntervalSec) * time.Second)
		defer timer.Stop()
		prune = timer.C
	}
	lastHealthy := time.Now()
	holdoff := c.node.GrantDuration
	for ctx.Err() == nil {
		c.sync(ctx, time.Since(lastHealthy) >= holdoff)
		c.updateRole()
		state, code := c.rt.Replication.Status()
		if code == http.StatusOK {
			lastHealthy = time.Now()
			holdoff = 2 * c.node.GrantDuration
		}
		if ready != nil && (code == http.StatusOK || state.Halted) {
			close(ready)
			ready = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-prune:
			if c.IsLeader() {
				if err := c.rt.Replication.Prune(ctx); err != nil {
					slog.Warn("cluster pruning", "err", err)
				}
			}
		}
	}
}

func (c *daemonCluster) sync(ctx context.Context, electionDue bool) {
	if c.IsLeader() && !c.transferring.Load() {
		if err := c.rt.Replication.Renew(ctx); err != nil {
			slog.Debug("cluster lease renewal", "err", err)
		}
	}
	peers := make(map[string]replication.State)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, member := range c.node.Members {
		id := member.ID
		if id == c.node.ID {
			continue
		}
		wg.Go(func() {
			probe, cancel := context.WithTimeout(ctx, c.node.GrantDuration/4)
			defer cancel()
			s, _, err := c.wire.Status(probe, id)
			if err != nil {
				if err = c.wire.Connect(probe, id); err != nil {
					return
				}
				s, _, err = c.wire.Status(probe, id)
			}
			if err == nil {
				mu.Lock()
				peers[id] = s
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	c.mu.Lock()
	c.peers = peers
	c.sampled = time.Now()
	c.mu.Unlock()
	if c.IsLeader() || c.transferring.Load() {
		return
	}
	s, _ := c.rt.Replication.Status()
	if s.Pending.ID != "" {
		if err := c.wire.Node.ResolveHandoff(ctx, s.Pending.ID, s.Pending.Term); err != nil {
			return
		}
	}
	for _, member := range c.node.Members {
		p, ok := peers[member.ID]
		if !ok || p.LeaderID != member.ID || p.LeaderTerm < p.Term || p.Term < s.Term {
			continue
		}
		if err := c.rt.Replication.CatchUp(ctx, member.ID); err == nil {
			return
		}
	}
	if (s.BarrierID == (replication.Digest{}) || electionDue) && c.wire.Node.ShouldCampaign(peers) {
		if err := c.Promote(ctx); err != nil {
			slog.Debug("cluster election", "err", err)
		}
	}
}

func (c *daemonCluster) Promote(ctx context.Context) error {
	s, _ := c.rt.Replication.Status()
	return c.rt.Replication.Promote(ctx, s.Term+1)
}

func (c *daemonCluster) GracefulFailover(ctx context.Context, target string) error {
	if !c.transferring.CompareAndSwap(false, true) {
		return replication.ErrFenced
	}
	defer func() { c.transferring.Store(false); c.updateRole() }()
	if err := c.drainCognition(ctx); err != nil {
		return err
	}
	_, err := c.rt.Replication.Handoff(ctx, uuid.NewString(), target)
	return err
}

func (c *daemonCluster) writeGate() error {
	s, code := c.rt.Replication.Status()
	if code != http.StatusOK || s.LeaderID == "" || c.rt.Store().Fenced() || c.transferring.Load() {
		return rest.ErrClusterUnavailable
	}
	if s.LeaderID == c.node.ID {
		return nil
	}
	return &mbp.NotLeaderError{Role: c.Role().String(), LeaderID: s.LeaderID, LeaderAddr: c.addresses[s.LeaderID]}
}

func (c *daemonCluster) IsLeader() bool {
	s, code := c.rt.Replication.Status()
	return code == http.StatusOK && s.LeaderID == c.node.ID
}

func (c *daemonCluster) IsFollower() bool { return c.transferring.Load() || !c.IsLeader() }

func (c *daemonCluster) CurrentEpoch() uint64 { s, _ := c.rt.Replication.Status(); return s.Term }

func (c *daemonCluster) CortexID() string { s, _ := c.rt.Replication.Status(); return s.LeaderID }

func (c *daemonCluster) FencingToken() uint64 { return c.CurrentEpoch() }

func (c *daemonCluster) ClusterSecret() string { return c.cfg.ClusterSecret }

func (c *daemonCluster) TLSManager() *legacy.ClusterTLS { return c.tls }

func (c *daemonCluster) JoinTokenManager() *legacy.JoinTokenManager { return c.tokens }

func (c *daemonCluster) UnknownLoss() bool {
	s, _ := c.rt.Replication.Status()
	return s.UnknownLoss
}

func (c *daemonCluster) ReplicationHalt() (string, bool) {
	s, code := c.rt.Replication.Status()
	if s.Halted {
		return "replication halted", true
	}
	if code != http.StatusOK || c.rt.Store().Fenced() {
		return rest.ErrClusterUnavailable.Error(), true
	}
	return "", false
}

func (c *daemonCluster) ReplicationLag() uint64 {
	s, _ := c.rt.Replication.Status()
	c.mu.RLock()
	defer c.mu.RUnlock()
	head := c.peers[s.LeaderID].Head.Seq
	return head - min(head, s.Applied.Seq)
}

func (c *daemonCluster) Role() legacy.NodeRole { return c.KnownNodes()[0].Role }

func (c *daemonCluster) ReconciledMembers() []legacy.NodeInfo { return c.KnownNodes() }

func (c *daemonCluster) KnownNodes() []legacy.NodeInfo {
	s, _ := c.rt.Replication.Status()
	c.mu.RLock()
	defer c.mu.RUnlock()
	nodes := make([]legacy.NodeInfo, 1, len(c.node.Members))
	for _, m := range c.node.Members {
		role := legacy.RoleReplica
		switch {
		case m.ID == s.LeaderID:
			role = legacy.RolePrimary
		case m.Role == replication.Sentinel:
			role = legacy.RoleSentinel
		case m.Role == replication.Observer:
			role = legacy.RoleObserver
		}
		n := legacy.NodeInfo{NodeID: m.ID, Addr: c.addresses[m.ID], Role: role, LastSeq: c.peers[m.ID].Applied.Seq}
		if m.ID == c.node.ID {
			n.LastSeq = s.Applied.Seq
			nodes[0] = n
		} else {
			nodes = append(nodes, n)
		}
	}
	return nodes
}

func (c *daemonCluster) CognitiveConsistency() legacy.CCSResult {
	s, _ := c.rt.Replication.Status()
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := legacy.CCSResult{NodeScores: map[string]float64{}, SampledAt: c.sampled, Assessment: "unknown"}
	for _, m := range c.node.Members {
		if m.ID == c.node.ID || m.Role == replication.Sentinel {
			continue
		}
		result.NodeScores[m.ID] = 0
		if p, ok := c.peers[m.ID]; ok && p.Applied == s.Applied && !p.Halted {
			result.NodeScores[m.ID] = 1
			result.Score++
		}
	}
	if len(result.NodeScores) > 0 {
		result.Score /= float64(len(result.NodeScores))
		result.Assessment = "degraded"
		if result.Score == 1 {
			result.Assessment = "excellent"
		}
	}
	return result
}

func (c *daemonCluster) Subscribe() (<-chan struct{}, func()) {
	return c.rt.Replication.Subscribe()
}

func (c *daemonCluster) ReadSince(after uint64, limit int) ([]legacy.ReplicationEntry, error) {
	log := c.rt.Store().Cluster()
	retention, err := log.Retention()
	if err != nil {
		return nil, err
	}
	s, _ := c.rt.Replication.Status()
	var result []legacy.ReplicationEntry
	for seq := max(after, retention.Floor.Seq) + 1; seq <= s.Head.Seq && len(result) < limit; seq++ {
		entry, err := log.Entry(seq)
		if err != nil {
			return nil, err
		}
		result = append(result, legacy.ReplicationEntry{Seq: seq, Op: legacy.OpBatch, TimestampNS: entry.TimestampNs})
	}
	return result, nil
}
