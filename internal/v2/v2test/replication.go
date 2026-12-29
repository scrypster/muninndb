package v2test

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/require"
)

type Replicas struct {
	Leader, Follower *storage.Store
	Clock            *policy.ManualClock
	peer             policy.PeerGrant
}

func NewReplicas(t testing.TB) Replicas {
	t.Helper()
	clock := policy.NewManualClock(time.Unix(1800000000, 0).UnixNano())
	history := [16]byte{1}
	open := func(role storage.RoleKind) *storage.Store {
		return Open(t, storage.Options{Path: t.TempDir(), Clock: clock, HistoryID: history, DatasetID: [16]byte{2}, InitialRole: storage.RoleFence{Role: role, LeaderID: "leader", Term: 1, LeaseValidUntilNs: int64(time.Hour)}})
	}
	peer, err := policy.IssuePeerGrant("leader", 1, history, int64(time.Hour))
	require.NoError(t, err)
	return Replicas{open(storage.RoleLeader), open(storage.RoleFollower), clock, peer}
}
func (r Replicas) Sync(t testing.TB, after func(codec.ReplicationEntry)) {
	t.Helper()
	start, err := r.Follower.ReplicationMeta()
	require.NoError(t, err)
	end, err := r.Leader.ReplicationMeta()
	require.NoError(t, err)
	for seq := start.HeadSeq + 1; seq <= end.HeadSeq; seq++ {
		entry, ok, err := r.Leader.ReplicationEntry(seq)
		require.NoError(t, err)
		require.True(t, ok)
		_, err = r.Follower.Apply(t.Context(), r.peer, entry)
		require.NoError(t, err)
		if after != nil {
			after(entry)
		}
	}
}
