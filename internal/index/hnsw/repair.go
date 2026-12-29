package hnsw

import (
	"time"
)

type RebuildStatus struct {
	State            string    `json:"state"`
	Kind             string    `json:"kind"`
	Vectors          int       `json:"vectors"`
	ClosedNodes      int       `json:"closed_nodes"`      // at load
	UnreachableNodes int       `json:"unreachable_nodes"` // at load
	Done             int       `json:"done"`              // vectors re-inserted so far
	Total            int       `json:"total"`             // vectors to re-insert
	ReplayedInserts  int       `json:"replayed_inserts"`  // inserts that landed during the repair
	EscapeEdges      int       `json:"escape_edges"`      // edges added to make the result navigable (see ensureNavigable)
	StartedAt        time.Time `json:"started_at"`
	DurationSeconds  float64   `json:"duration_seconds,omitempty"`
	Error            string    `json:"error,omitempty"`
}
