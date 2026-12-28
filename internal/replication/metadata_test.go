package replication

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func TestMalformedCountersCannotRestartHistory(t *testing.T) {
	for _, size := range []int{0, 7, 9} {
		_, db := newTestCoordinator(t, "replica")
		log := NewReplicationLog(db)
		_, err := log.Append(OpSet, []byte("key"), []byte("original"))
		require.NoError(t, err)
		for _, key := range [][]byte{seqCounterKey(), clusterEpochKey(), schemaVersionKey()} {
			require.NoError(t, db.Set(key, make([]byte, size), nil))
		}
		_, err = NewEpochStore(db)
		require.Error(t, err)
		require.Error(t, CheckAndSetSchemaVersion(db))
		_, err = NewReplicationLog(db).Append(OpSet, []byte("key"), []byte("replacement"))
		require.Error(t, err)
		entries, err := log.ReadSince(0, 10)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, "original", string(entries[0].Value))
	}
}

func TestUnreadablePositionSurvivesJoinAndPromotion(t *testing.T) {
	encode := func(record HaltRecord) []byte {
		data, err := msgpack.Marshal(record)
		require.NoError(t, err)
		return data
	}
	for _, tc := range []struct {
		name       string
		key, value []byte
	}{
		{"short cursor", lastAppliedKey(), []byte{1}},
		{"partial checksum", lastAppliedKey(), make([]byte, 11)},
		{"extended cursor", lastAppliedKey(), make([]byte, 13)},
		{"newer format", replHaltKey(), encode(HaltRecord{Version: haltRecordVersion + 1})},
		{"unknown position", replHaltKey(), encode(HaltRecord{Version: haltRecordVersion, Position: "unknown", Why: "unknown"})},
		{"missing entry", replHaltKey(), encode(HaltRecord{Version: haltRecordVersion, Position: positionFailedApply})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, db := newTestCoordinator(t, "replica")
			require.NoError(t, db.Set(tc.key, tc.value, nil))
			node := NewClusterCoordinator(base.cfg, base.repLog, NewApplier(db), base.epochStore)
			defer node.Stop()
			_, halted := node.ReplicationHalt()
			require.True(t, halted)
			conn, _ := mockCortexJoin(t, mbp.JoinResponse{Accepted: true, CortexID: "peer", Epoch: 1, Matched: true})
			defer conn.Close()
			_, err := node.joinClient.joinConn(t.Context(), conn)
			require.Error(t, err)
			require.Error(t, node.applier.SetHalt(inventedHalt(0)))
			_, cleared, err := node.applier.ClearHalt()
			require.Error(t, err)
			require.False(t, cleared)
			require.Error(t, node.Election().StartElection(t.Context()))
			simulatePromotion(node, 2)
			require.False(t, node.IsLeader())
			value, closer, err := db.Get(tc.key)
			require.NoError(t, err)
			defer closer.Close()
			require.Equal(t, tc.value, value)
			reopened := NewApplier(db)
			require.ErrorIs(t, reopened.Apply(otherLeadersEntry(1, "peer")), ErrApplierHalted)
			require.NoError(t, reopened.ResetTo(40))
			require.NoError(t, NewApplier(db).Apply(otherLeadersEntry(41, "peer")))
		})
	}
}
