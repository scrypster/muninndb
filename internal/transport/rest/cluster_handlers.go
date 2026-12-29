package rest

import (
	"context"
	"net/http"

	"github.com/scrypster/muninndb/internal/replication"
)

type Coordinator interface {
	Role() replication.NodeRole
	IsLeader() bool
	CurrentEpoch() uint64
	FencingToken() uint64
	CortexID() string
	ClusterSecret() string
	KnownNodes() []replication.NodeInfo
	ReconciledMembers() []replication.NodeInfo
	ReplicationLag() uint64
	ReplicationHalt() (string, bool)
	UnknownLoss() bool
	CognitiveConsistency() replication.CCSResult
	GracefulFailover(context.Context, string) error
	Promote(context.Context) error
	TLSManager() *replication.ClusterTLS
	JoinTokenManager() *replication.JoinTokenManager
	Subscribe() (<-chan struct{}, func())
	ReadSince(uint64, int) ([]replication.ReplicationEntry, error)
}

type dynamicMembership interface {
	ConnManager() *replication.ConnManager
	RemoveNode(string) error
	ReplicaLag(string) uint64
	MSP() *replication.MSP
	CCSProbe() *replication.CCSProbe
	SetReconcileOnHeal(bool)
}

const fixedMembershipMessage = "protocol 3 fixes membership at the first election and does not support live reconfiguration"

// clusterInfoResponse is the response for GET /v1/cluster/info.
type clusterInfoResponse struct {
	NodeID       string              `json:"node_id"`
	Role         string              `json:"role"`
	IsLeader     bool                `json:"is_leader"`
	Epoch        uint64              `json:"epoch"`
	FencingToken uint64              `json:"fencing_token"`
	CortexID     string              `json:"cortex_id"`
	Members      []clusterMemberInfo `json:"members"`
}

// clusterDisabledResponse is returned when the coordinator is nil.
type clusterDisabledResponse struct {
	Enabled bool `json:"enabled"`
}

// clusterMemberInfo describes a single member in the cluster.
type clusterMemberInfo struct {
	NodeID  string `json:"node_id"`
	Addr    string `json:"addr"`
	Role    string `json:"role"`
	LastSeq uint64 `json:"last_seq"`
}

// clusterHealthResponse is the response for GET /v1/cluster/health.
type clusterHealthResponse struct {
	UnknownLoss    bool   `json:"unknown_loss,omitempty"`
	Status         string `json:"status"`
	Role           string `json:"role,omitempty"`
	IsLeader       bool   `json:"is_leader,omitempty"`
	Epoch          uint64 `json:"epoch,omitempty"`
	ReplicationLag uint64 `json:"replication_lag,omitempty"`
	// Reason says why the status is not ok when the lag thresholds alone would
	// not explain it. Set only for a follower that has stopped replicating.
	Reason string `json:"reason,omitempty"`
}

// clusterNodesResponse is the response for GET /v1/cluster/nodes.
type clusterNodesResponse struct {
	Nodes []clusterMemberInfo `json:"nodes"`
	Count int                 `json:"count"`
}

// handleClusterInfo returns cluster topology and current node status.
// GET /v1/cluster/info
func (s *Server) handleClusterInfo(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendJSON(w, http.StatusOK, clusterDisabledResponse{Enabled: false})
		return
	}
	s.sendJSON(w, http.StatusOK, s.clusterInfo())
}

func (s *Server) clusterInfo() clusterInfoResponse {
	members := membersFromCoordinator(s.coordinator)
	selfID := ""
	if len(members) > 0 {
		selfID = members[0].NodeID
	}

	return clusterInfoResponse{
		NodeID:       selfID,
		Role:         s.coordinator.Role().String(),
		IsLeader:     s.coordinator.IsLeader(),
		Epoch:        s.coordinator.CurrentEpoch(),
		FencingToken: s.coordinator.FencingToken(),
		CortexID:     s.coordinator.CortexID(),
		Members:      members,
	}
}

// handleClusterHealth returns a health check suitable for load balancer probes.
// GET /v1/cluster/health
func (s *Server) handleClusterHealth(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendJSON(w, http.StatusOK, clusterHealthResponse{Status: "ok", Role: "standalone"})
		return
	}

	health := s.clusterHealth()
	httpStatus := http.StatusOK
	if health.Status == "down" {
		httpStatus = http.StatusServiceUnavailable
	}
	s.sendJSON(w, httpStatus, health)
}

func (s *Server) clusterHealth() clusterHealthResponse {
	role := s.coordinator.Role()
	lag := s.coordinator.ReplicationLag()

	status := clusterStatus(role, lag)
	// A follower that has refused to follow its leader is replicating nothing.
	// The lag above cannot show that: it is measured against this node's own
	// log, and reads 0. Report the node down, with the reason, so a probe stops
	// routing reads to it and an operator sees why.
	reason, halted := s.coordinator.ReplicationHalt()
	if halted {
		status = "down"
	}
	return clusterHealthResponse{
		Status:         status,
		Role:           role.String(),
		IsLeader:       s.coordinator.IsLeader(),
		UnknownLoss:    s.coordinator.UnknownLoss(),
		Epoch:          s.coordinator.CurrentEpoch(),
		ReplicationLag: lag,
		Reason:         reason,
	}
}

// handleClusterNodes returns the member list for cluster discovery.
// GET /v1/cluster/nodes
func (s *Server) handleClusterNodes(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendJSON(w, http.StatusOK, clusterNodesResponse{Nodes: []clusterMemberInfo{}, Count: 0})
		return
	}

	members := membersFromCoordinator(s.coordinator)
	s.sendJSON(w, http.StatusOK, clusterNodesResponse{Nodes: members, Count: len(members)})
}

// membersFromCoordinator converts coordinator node info into clusterMemberInfo slices.
func membersFromCoordinator(coord Coordinator) []clusterMemberInfo {
	nodes := coord.ReconciledMembers()
	members := make([]clusterMemberInfo, 0, len(nodes))
	for _, n := range nodes {
		members = append(members, clusterMemberInfo{
			NodeID:  n.NodeID,
			Addr:    n.Addr,
			Role:    n.Role.String(),
			LastSeq: n.LastSeq,
		})
	}
	return members
}

// cognitiveConsistencyResponse is the response for GET /v1/cluster/cognitive/consistency.
type cognitiveConsistencyResponse struct {
	Score      float64            `json:"score"`
	Assessment string             `json:"assessment"`
	NodeScores map[string]float64 `json:"node_scores"`
	SampledAt  string             `json:"sampled_at"`
}

// handleCognitiveConsistency returns the last computed CCS measurement.
// GET /v1/cluster/cognitive/consistency
func (s *Server) handleCognitiveConsistency(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendJSON(w, http.StatusOK, cognitiveConsistencyResponse{
			Score:      1.0,
			Assessment: "excellent",
			NodeScores: map[string]float64{},
			SampledAt:  "",
		})
		return
	}

	s.sendJSON(w, http.StatusOK, s.clusterConsistency())
}

func (s *Server) clusterConsistency() cognitiveConsistencyResponse {
	result := s.coordinator.CognitiveConsistency()
	return cognitiveConsistencyResponse{
		Score:      result.Score,
		Assessment: result.Assessment,
		NodeScores: result.NodeScores,
		SampledAt:  result.SampledAt.UTC().Format("2006-01-02T15:04:05.999999999Z"),
	}
}

// clusterStatus derives the health status string from role and replication lag.
func clusterStatus(role replication.NodeRole, lag uint64) string {
	if role == replication.RoleUnknown {
		return "down"
	}
	if role == replication.RolePrimary {
		return "ok"
	}
	// Lobe (replica/observer/sentinel) lag thresholds
	if lag >= 10000 {
		return "down"
	}
	if lag >= 1000 {
		return "degraded"
	}
	return "ok"
}
