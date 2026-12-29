package storage

import (
	"context"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/replication"
	"github.com/stretchr/testify/require"
)

func TestRejectedApplyPreservesLeader(t *testing.T) {
	for _, reason := range []string{"stale term", "canceled"} {
		t.Run(reason, func(t *testing.T) {
			clock := policy.NewManualClock(1700000000000000000)
			history, dataset := [16]byte{1}, [16]byte{2}
			st, err := Open(Options{FS: vfs.NewMem(), Clock: clock, HistoryID: history, DatasetID: dataset})
			require.NoError(t, err)
			defer st.Close()
			ctx := t.Context()
			cluster := st.Cluster()
			leader := replication.State{HistoryID: history, Term: 2, LeaderTerm: 2, LeaderID: "leader"}
			require.NoError(t, cluster.SyncState(leader))
			require.NoError(t, cluster.UpdateLeader(ctx, leader.Head, replication.AuthoritySnapshot{LeaderID: leader.LeaderID, Term: leader.Term, HistoryID: history, LeaseUntilMono: time.Hour}))
			term := uint64(1)
			applyCtx := ctx
			want := replication.ErrFenced
			if reason == "canceled" {
				term = 3
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				applyCtx = canceled
				want = context.Canceled
			}
			peer, err := policy.IssuePeerGrant("peer", term, history, int64(time.Hour))
			require.NoError(t, err)
			entry := replication.Entry{HistoryID: history, Term: term, Position: replication.Position{Seq: 1}}
			entry.Digest = entry.Record().ComputeEntryDigest()
			next := replication.State{HistoryID: history, Term: term, LeaderTerm: term, LeaderID: peer.PeerID(), Head: entry.Position, Applied: entry.Position}
			require.ErrorIs(t, cluster.Apply(applyCtx, peer, entry, next, func() bool { return true }), want)
			admin, err := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: dataset, OpClass: policy.OpAdmin})
			require.NoError(t, err)
			create, err := PrepareCreateVault("accepted", clock)
			require.NoError(t, err)
			_, err = st.Submit(ctx, admin, create)
			require.NoError(t, err)
		})
	}
}
