package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"gopkg.in/yaml.v3"
)

// ClusterConfig holds configuration for multi-node cluster mode.
type ClusterConfig struct {
	Members  []ClusterMember `yaml:"members,omitempty" json:"members,omitempty"`
	Enabled  bool            `yaml:"enabled" json:"enabled"`
	NodeID   string          `yaml:"node_id" json:"node_id"`
	BindAddr string          `yaml:"bind_addr" json:"bind_addr"`
	// AdvertiseAddr is the host:port other nodes use to reach this one. Defaults
	// to BindAddr; set it explicitly when BindAddr is a wildcard (e.g.
	// 0.0.0.0:8479 in containers) so peer-identity reconciliation and dials use a
	// routable address rather than the unmatchable wildcard.
	AdvertiseAddr string   `yaml:"advertise_addr" json:"advertise_addr"`
	Seeds         []string `yaml:"seeds" json:"seeds"`
	ClusterSecret string   `yaml:"cluster_secret" json:"cluster_secret"`
	// "auto" | "primary" | "replica" | "sentinel" | "observer"
	// Default: "auto" — node participates in election and takes whichever role it wins
	Role string `yaml:"role" json:"role"`
	// LeaseTTL is how long a Cortex holds leadership before renewal is required (seconds)
	LeaseTTL int `yaml:"lease_ttl" json:"lease_ttl"`
	// HeartbeatMS is the MSP heartbeat interval in milliseconds
	HeartbeatMS int `yaml:"heartbeat_ms" json:"heartbeat_ms"`
	// SDOWNBeats is the number of missed heartbeats before marking a peer SDOWN. Default: 3.
	SDOWNBeats int `yaml:"sdown_beats" json:"sdown_beats"`
	// CCSIntervalS is the interval in seconds between cross-cluster consistency checks. Default: 30.
	CCSIntervalS int `yaml:"ccs_interval_seconds" json:"ccs_interval_seconds"`
	// ReconcileHeal controls whether reconciliation runs after a partition heals. Default: true.
	ReconcileHeal bool `yaml:"reconcile_on_heal" json:"reconcile_on_heal"`
	// TLS holds mutual-TLS settings for inter-node connections.
	TLS TLSConfig `yaml:"tls" json:"tls"`
	// QuorumLossTimeoutSec is how long a Cortex tolerates lost quorum before
	// self-demoting. Default: 5.
	QuorumLossTimeoutSec int `yaml:"quorum_loss_timeout_sec" json:"quorum_loss_timeout_sec"`
	// JoinTokenTTLMin is the lifetime of join tokens in minutes. Default: 15.
	JoinTokenTTLMin int `yaml:"join_token_ttl_min" json:"join_token_ttl_min"`
	// FailoverConvergenceTimeoutSec is how long graceful failover waits for
	// all Lobes to catch up. Default: 30.
	FailoverConvergenceTimeoutSec int `yaml:"failover_convergence_timeout_sec" json:"failover_convergence_timeout_sec"`
	// HandoffAckTimeoutSec is how long to wait for a HANDOFF_ACK during
	// graceful failover. Default: 5.
	HandoffAckTimeoutSec int `yaml:"handoff_ack_timeout_sec" json:"handoff_ack_timeout_sec"`
	// PruneIntervalSec is how often the Cortex prunes fully-replicated WAL
	// segments. Default: 60.
	PruneIntervalSec int `yaml:"prune_interval_sec" json:"prune_interval_sec"`
	// ReconDelayMs is how long to wait after a Lobe reconnects before
	// triggering reconciliation (ms). Default: 2000.
	ReconDelayMs int `yaml:"recon_delay_ms" json:"recon_delay_ms"`
	// MaxLogBacklog is the hard ceiling on replication log entries retained
	// behind the head, regardless of replica progress. Replica acks are the
	// preferred prune watermark, but a Lobe that never catches up must not be
	// able to pin the log forever — the Cortex would grow without bound. When
	// the backlog exceeds this, the log is pruned anyway and any Lobe left
	// behind the prune point rejoins via snapshot, which is the documented
	// consequence of pruning past a replica.
	//
	// Sizing note: this is an entry count, but entries are not small — each
	// one carries the full key AND value of the replicated write, so a store
	// holding embeddings or HNSW blobs averages hundreds of KB per entry. On a
	// real deployment the mean was 658 KB, which made a 50000-entry ceiling
	// worth ~34 GB. A byte-based bound would be the better long-term design;
	// until then the default is deliberately conservative.
	//
	// 0 disables the ceiling (unbounded retention — the old behaviour).
	// Default: 5000.
	MaxLogBacklog int `yaml:"max_log_backlog" json:"max_log_backlog"`
}

type ClusterMember struct {
	ID   string `yaml:"id" json:"id"`
	Addr string `yaml:"addr" json:"addr"`
	Role string `yaml:"role" json:"role"`
}

type muninnYAML struct {
	Cluster ClusterConfig `yaml:"cluster"`
}

// ClusterDefaults returns a ClusterConfig with all default values applied.
// Use this as the base when constructing a new cluster config programmatically
// to avoid accidentally persisting zero-values for required fields such as
// LeaseTTL and HeartbeatMS.
func ClusterDefaults() ClusterConfig { return clusterDefaults() }

// clusterDefaults returns a ClusterConfig with default values applied.
func clusterDefaults() ClusterConfig {
	return ClusterConfig{
		Enabled:                       false,
		Role:                          "auto",
		LeaseTTL:                      10,
		HeartbeatMS:                   1000,
		SDOWNBeats:                    3,
		CCSIntervalS:                  30,
		ReconcileHeal:                 true,
		QuorumLossTimeoutSec:          5,
		JoinTokenTTLMin:               15,
		FailoverConvergenceTimeoutSec: 30,
		HandoffAckTimeoutSec:          5,
		PruneIntervalSec:              60,
		ReconDelayMs:                  2000,
		MaxLogBacklog:                 5000,
	}
}

// LoadClusterConfig reads the cluster configuration from dataDir.
// It looks for a cluster: section in {dataDir}/muninn.yaml first, then
// falls back to {dataDir}/cluster.yaml. If neither file exists the defaults
// are returned — cluster mode is simply disabled. Environment variables are
// applied after the file (env vars always take priority).
func LoadClusterConfig(dataDir string) (ClusterConfig, error) {
	cfg := clusterDefaults()

	// Try muninn.yaml (cluster: section) then cluster.yaml (top-level).
	if loaded, ok, err := tryLoadMuninnYAML(dataDir); err != nil {
		return cfg, err
	} else if ok {
		cfg = loaded
	} else if loaded, ok, err := tryLoadClusterYAML(dataDir); err != nil {
		return cfg, err
	} else if ok {
		cfg = loaded
	}

	applyEnvOverrides(&cfg)
	autoNodeID(&cfg, dataDir)

	// AdvertiseAddr defaults to BindAddr — most deployments bind a routable
	// address and need no separate advertise address.
	if cfg.AdvertiseAddr == "" {
		cfg.AdvertiseAddr = cfg.BindAddr
	}

	// Default AutoGenDir to dataDir/cluster-tls if TLS is enabled but no dir specified.
	if cfg.TLS.Enabled && cfg.TLS.AutoGenDir == "" {
		cfg.TLS.AutoGenDir = filepath.Join(dataDir, "cluster-tls")
	}

	return cfg, nil
}

// SaveClusterConfig writes cfg to {dataDir}/cluster.yaml with mode 0600.
// Sensitive fields (ClusterSecret) are written as-is; ensure the file
// has appropriate filesystem permissions.
func SaveClusterConfig(dataDir string, cfg ClusterConfig) error {
	if dataDir == "" {
		return fmt.Errorf("config: SaveClusterConfig: dataDir is empty")
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("config: marshal cluster config: %w", err)
	}
	path := filepath.Join(dataDir, "cluster.yaml")
	if err := os.WriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("config: write cluster.yaml: %w", err)
	}
	return nil
}

// tryLoadMuninnYAML attempts to read the cluster: stanza from muninn.yaml.
// Returns (config, true, nil) on success, (defaults, false, nil) if file absent.
func tryLoadMuninnYAML(dataDir string) (ClusterConfig, bool, error) {
	path := filepath.Join(dataDir, "muninn.yaml")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return clusterDefaults(), false, nil
	}
	if err != nil {
		return clusterDefaults(), false, err
	}
	var doc muninnYAML
	// Seed the cluster section with defaults before unmarshalling so that
	// fields absent from the file keep their default values.
	doc.Cluster = clusterDefaults()
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return clusterDefaults(), false, fmt.Errorf("parse %s: %w", path, err)
	}
	return doc.Cluster, true, nil
}

// tryLoadClusterYAML attempts to read a standalone cluster.yaml file.
// Returns (config, true, nil) on success, (defaults, false, nil) if file absent.
func tryLoadClusterYAML(dataDir string) (ClusterConfig, bool, error) {
	path := filepath.Join(dataDir, "cluster.yaml")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return clusterDefaults(), false, nil
	}
	if err != nil {
		return clusterDefaults(), false, err
	}
	cfg := clusterDefaults()
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return clusterDefaults(), false, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, true, nil
}

// applyEnvOverrides overwrites cfg fields with environment variable values
// when those variables are set. Env vars always take priority over YAML.
func applyEnvOverrides(cfg *ClusterConfig) {
	if v := os.Getenv("MUNINN_CLUSTER_ENABLED"); v != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1":
			cfg.Enabled = true
		case "false", "0":
			cfg.Enabled = false
		}
	}
	if v := os.Getenv("MUNINN_CLUSTER_NODE_ID"); v != "" {
		cfg.NodeID = v
	}
	if v := os.Getenv("MUNINN_CLUSTER_BIND_ADDR"); v != "" {
		cfg.BindAddr = v
	}
	if v := os.Getenv("MUNINN_CLUSTER_ADVERTISE_ADDR"); v != "" {
		cfg.AdvertiseAddr = v
	}
	if v := os.Getenv("MUNINN_CLUSTER_SEEDS"); v != "" {
		var seeds []string
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				seeds = append(seeds, s)
			}
		}
		cfg.Seeds = seeds
	}
	if v := os.Getenv("MUNINN_CLUSTER_SECRET"); v != "" {
		cfg.ClusterSecret = v
	}
	if v := os.Getenv("MUNINN_CLUSTER_ROLE"); v != "" {
		cfg.Role = v
	}
	if v := os.Getenv("MUNINN_CLUSTER_LEASE_TTL"); v != "" {
		trimmed := strings.TrimSpace(v)
		if n, err := strconv.Atoi(trimmed); err == nil {
			cfg.LeaseTTL = n
		} else {
			slog.Warn("config: invalid MUNINN_CLUSTER_LEASE_TTL env var, using default",
				"value", trimmed,
				"err", err,
				"default", cfg.LeaseTTL,
			)
		}
	}
	if v := os.Getenv("MUNINN_CLUSTER_HEARTBEAT_MS"); v != "" {
		trimmed := strings.TrimSpace(v)
		if n, err := strconv.Atoi(trimmed); err == nil {
			cfg.HeartbeatMS = n
		} else {
			slog.Warn("config: invalid MUNINN_CLUSTER_HEARTBEAT_MS env var, using default",
				"value", trimmed,
				"err", err,
				"default", cfg.HeartbeatMS,
			)
		}
	}
}

// hostnameFn resolves this host's hostname. A package variable so tests can
// simulate a hostname change without touching the real OS hostname. Retained
// only as the fallback identity source (see autoNodeID) — the primary source
// is the persisted node identity file.
var hostnameFn = os.Hostname

// nodeIdentityFilename is the file in the data directory that persists a
// stable node identity across restarts, independent of hostname (#630).
const nodeIdentityFilename = "node-identity"

// autoNodeID assigns a stable NodeID when cluster is enabled but NodeID is
// not explicitly configured (via muninn.yaml, cluster.yaml, or
// MUNINN_CLUSTER_NODE_ID — applyEnvOverrides runs before this, so an explicit
// operator-set id always wins per the project's "explicit config is never
// silently substituted" rule).
//
// The identity is a random ULID persisted to {dataDir}/node-identity on first
// use and reused on every subsequent start, so it survives a hostname change.
// The previous scheme derived NodeID from os.Hostname() at every startup:
// macOS hostnames flap with network changes (mDNS renaming, captive
// portals) and container hostnames can change across restarts, so the same
// physical node minted a brand-new cluster identity each time — the old
// registration was never reaped, poisoning quorum counting and pinning
// MinReplicatedSeq at its last ack forever (SafePrune never advances) (#630).
//
// Existing deployments that already have ghost registrations from the old
// hostname-derived scheme are NOT migrated automatically: this node's own
// past registrations under old hostnames can't be distinguished from a
// different real peer without an operator asserting "these are the same
// machine", and reaping the wrong entry would silently drop a live node from
// quorum — worse than leaving a known ghost for manual cleanup.
// `muninn cluster remove-node` (DELETE /api/admin/cluster/nodes/{id}, already
// shipped) remains the supported way to clear a confirmed ghost after
// upgrading to this release. A node upgraded in place picks up a *new*
// stable identity on its first start under this code (its data directory has
// no node-identity file yet) — that registration event is itself indistinguishable
// from a hostname flap to a running cluster, so it is still an operator's
// call to remove the node's pre-upgrade registration(s) once confirmed dead.
func autoNodeID(cfg *ClusterConfig, dataDir string) {
	if !cfg.Enabled || cfg.NodeID != "" {
		return
	}
	id, err := loadOrCreateNodeIdentity(dataDir)
	if err != nil {
		// Falling back to the legacy hostname-derived scheme keeps a node
		// startable even if the data directory is unwritable for some reason;
		// an id that doesn't survive a hostname change is still better than a
		// cluster node that refuses to start.
		slog.Warn("autoNodeID: could not persist stable node identity, falling back to hostname-derived id",
			"err", err, "dataDir", dataDir)
		cfg.NodeID = legacyHostnameNodeID(dataDir)
		return
	}
	cfg.NodeID = id
}

// loadOrCreateNodeIdentity returns the node identity persisted at
// {dataDir}/node-identity, generating and persisting one on first use.
func loadOrCreateNodeIdentity(dataDir string) (string, error) {
	path := filepath.Join(dataDir, nodeIdentityFilename)
	if data, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(data)); id != "" {
			return id, nil
		}
		// Empty/corrupt file: fall through and regenerate rather than
		// persisting (or returning) a blank identity.
	} else if !os.IsNotExist(err) {
		return "", err
	}

	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return "", fmt.Errorf("create data dir: %w", err)
	}
	id := "nid-" + ulid.Make().String()
	if err := os.WriteFile(path, []byte(id+"\n"), 0600); err != nil {
		return "", fmt.Errorf("persist node identity: %w", err)
	}
	return id, nil
}

// legacyHostnameNodeID reproduces the pre-#630 hostname-derived scheme, used
// only when the data directory is unwritable and a persisted identity can't
// be created.
func legacyHostnameNodeID(dataDir string) string {
	hostname, err := hostnameFn()
	if err != nil {
		hostname = "node"
	}
	sum := sha256.Sum256([]byte(dataDir))
	return hostname + "-" + fmt.Sprintf("%x", sum[:4])
}

var validRoles = map[string]bool{
	"auto":     true,
	"primary":  true,
	"replica":  true,
	"sentinel": true,
	"observer": true,
}

// Validate checks that the cluster configuration is internally consistent.
// If Enabled is false, Validate always returns nil.
func (c ClusterConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.NodeID) == "" {
		return errors.New("cluster: node_id must not be empty when cluster is enabled")
	}
	// Seeds are only required for non-primary roles; a primary starting fresh doesn't need seeds
	if len(c.Members) == 0 && len(c.Seeds) == 0 && c.Role != "primary" {
		return errors.New("cluster: seeds must have at least one entry when cluster is enabled and role is not primary")
	}
	if !validRoles[c.Role] {
		return fmt.Errorf("cluster: invalid role %q — must be one of: auto, primary, replica, sentinel, observer", c.Role)
	}
	if c.LeaseTTL <= 0 {
		return errors.New("cluster: lease_ttl must be > 0")
	}
	if c.HeartbeatMS <= 0 {
		return errors.New("cluster: heartbeat_ms must be > 0")
	}
	if c.QuorumLossTimeoutSec < 0 {
		return errors.New("cluster: quorum_loss_timeout_sec must not be negative")
	}
	if c.JoinTokenTTLMin < 0 {
		return errors.New("cluster: join_token_ttl_min must not be negative")
	}
	if c.FailoverConvergenceTimeoutSec < 0 {
		return errors.New("cluster: failover_convergence_timeout_sec must not be negative")
	}
	if c.HandoffAckTimeoutSec < 0 {
		return errors.New("cluster: handoff_ack_timeout_sec must not be negative")
	}
	if c.PruneIntervalSec < 0 {
		return errors.New("cluster: prune_interval_sec must not be negative")
	}
	if c.ReconDelayMs < 0 {
		return errors.New("cluster: recon_delay_ms must not be negative")
	}
	return nil
}

func (cfg ClusterConfig) Protocol3Members() ([]ClusterMember, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.LeaseTTL > math.MaxInt64/2000000/int(time.Second) {
		return nil, errors.New("cluster lease_ttl exceeds protocol 3 clock bounds")
	}
	if len(cfg.ClusterSecret) < 32 {
		return nil, errors.New("protocol 3 requires a cluster_secret of at least 32 bytes")
	}
	host, _, err := net.SplitHostPort(cfg.BindAddr)
	if err != nil {
		return nil, fmt.Errorf("cluster bind_addr: %w", err)
	}
	if !cfg.TLS.Enabled && !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("cluster TLS is required outside loopback")
	}
	members := slices.Clone(cfg.Members)
	if len(members) == 0 {
		members = append(members, ClusterMember{ID: cfg.NodeID, Addr: cfg.AdvertiseAddr, Role: cfg.Role})
		for i, seed := range cfg.Seeds {
			id, addr, ok := strings.Cut(seed, "@")
			if !ok {
				return nil, errors.New("protocol 3 requires fixed members or seeds in node_id@host:port form")
			}
			role := "replica"
			if i == 0 && cfg.Role != "primary" {
				role = "primary"
			}
			members = append(members, ClusterMember{ID: id, Addr: addr, Role: role})
		}
	}
	slices.SortFunc(members, func(a, b ClusterMember) int { return strings.Compare(a.ID, b.ID) })
	seen := make(map[string]bool)
	primary, local := 0, false
	for _, m := range members {
		host, port, err := net.SplitHostPort(m.Addr)
		number, numErr := strconv.ParseUint(port, 10, 16)
		if err != nil || host == "" || numErr != nil || number == 0 || net.ParseIP(host).IsUnspecified() {
			return nil, fmt.Errorf("invalid cluster member address %q", m.Addr)
		}
		if !cfg.TLS.Enabled && !net.ParseIP(host).IsLoopback() {
			return nil, errors.New("cluster TLS is required outside loopback")
		}
		if strings.TrimSpace(m.ID) == "" || seen["id:"+m.ID] || seen["addr:"+m.Addr] {
			return nil, errors.New("cluster members require unique IDs and addresses")
		}
		seen["id:"+m.ID], seen["addr:"+m.Addr] = true, true
		if !validRoles[m.Role] {
			return nil, fmt.Errorf("unknown member role %q", m.Role)
		}
		if m.Role == "primary" {
			primary++
		}
		if m.ID == cfg.NodeID {
			local = true
		}
	}
	if primary != 1 || !local {
		return nil, errors.New("cluster membership must include this node and exactly one initial primary")
	}
	return members, nil
}
