package replication

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/migrate"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func relationshipFixture(t *testing.T, predicate string, code byte) (legacy, current, value []byte) {
	t.Helper()
	ws, id := [8]byte{1}, [16]byte{2}
	rec := storage.RelationshipRecord{FromEntity: "service", ToEntity: "platform", RelType: predicate, Weight: 0.5}
	from, to := keys.EntityNameHash(rec.FromEntity), keys.EntityNameHash(rec.ToEntity)
	legacy = keys.RelationshipEngramPrefix(ws, id)
	legacy = append(legacy, from[:]...)
	legacy = append(legacy, code)
	legacy = append(legacy, to[:]...)
	current = keys.RelationshipKey(ws, id, from, keys.PredicateHash(predicate), to)
	value, err := msgpack.Marshal(rec)
	require.NoError(t, err)
	return legacy, current, value
}

func requireRelationshipValue(t *testing.T, db *pebble.DB, key, expected []byte) {
	t.Helper()
	value, closer, err := db.Get(key)
	if expected == nil {
		if closer != nil {
			closer.Close()
		}
		require.ErrorIs(t, err, pebble.ErrNotFound)
		return
	}
	require.NoError(t, err)
	defer closer.Close()
	require.Equal(t, expected, value)
}

func TestApplier_LegacyRelationshipLog(t *testing.T) {
	db := newTestDB(t)
	runner := migrate.NewRunner(db)
	migrate.RegisterMigrations(runner)
	_, err := runner.Run()
	require.NoError(t, err)
	old, a, first := relationshipFixture(t, "deployed_on", 0xff)
	_, b, second := relationshipFixture(t, "integrates_with", 0xff)
	mapped, c, third := relationshipFixture(t, "uses", 2)
	log := NewReplicationLog(newTestDB(t))
	_, err = log.Append(OpSet, old, first)
	require.NoError(t, err)
	updates := db.NewBatch()
	defer updates.Close()
	require.NoError(t, updates.Set(old, second, nil))
	require.NoError(t, updates.Delete(old, nil))
	require.NoError(t, updates.Set(mapped, third, nil))
	require.NoError(t, updates.Set(old, first, nil))
	require.NoError(t, updates.Set(old, second, nil))
	require.NoError(t, updates.Set([]byte("sibling"), []byte("present"), nil))
	_, err = log.Append(OpBatch, nil, updates.Repr())
	require.NoError(t, err)
	_, err = log.Append(OpDelete, old, nil)
	require.NoError(t, err)
	entries, err := log.ReadSince(0, 3)
	require.NoError(t, err)
	require.Len(t, entries, 3)

	applier := NewApplier(db)
	require.NoError(t, applier.Apply(entries[0]))
	requireRelationshipValue(t, db, old, nil)
	requireRelationshipValue(t, db, a, first)
	sum := entrySum(entries[1])
	require.NoError(t, applier.Apply(entries[1]))
	seq, actual, ok := NewApplier(db).LastAppliedMark()
	require.True(t, ok)
	require.Equal(t, entries[1].Seq, seq)
	require.Equal(t, sum, actual)
	requireRelationshipValue(t, db, a, nil)
	requireRelationshipValue(t, db, b, second)
	requireRelationshipValue(t, db, c, third)
	requireRelationshipValue(t, db, []byte("sibling"), []byte("present"))
	require.NoError(t, applier.Apply(entries[2]))
	require.NoError(t, NewApplier(db).Apply(entries[1]))
	requireRelationshipValue(t, db, old, nil)
	requireRelationshipValue(t, db, mapped, nil)
	requireRelationshipValue(t, db, b, nil)
	requireRelationshipValue(t, db, c, third)
}

func TestApplier_AmbiguousLegacyDeleteStopsStream(t *testing.T) {
	coord, db := newTestCoordinator(t, "replica")
	before := ReplicationEntry{Seq: 40, Op: OpSet, Key: []byte("prior"), Value: []byte("written")}
	require.NoError(t, coord.applier.Apply(before))
	old, a, first := relationshipFixture(t, "deployed_on", 0xff)
	_, b, second := relationshipFixture(t, "integrates_with", 0xff)
	require.NoError(t, db.Set(a, first, nil))
	require.NoError(t, db.Set(b, second, nil))
	batch := db.NewBatch()
	defer batch.Close()
	require.NoError(t, batch.Set([]byte("sibling"), []byte("invalid"), nil))
	require.NoError(t, batch.Delete(old, nil))
	failed := ReplicationEntry{Seq: 41, Op: OpBatch, Value: bytes.Clone(batch.Repr())}
	payload, err := msgpack.Marshal(mbp.ReplEntry{Seq: failed.Seq, Op: uint8(failed.Op), Value: failed.Value})
	require.NoError(t, err)
	sender, receiver := net.Pipe()
	defer sender.Close()
	defer receiver.Close()
	deadline := time.Now().Add(3 * time.Second)
	require.NoError(t, sender.SetDeadline(deadline))
	require.NoError(t, receiver.SetDeadline(deadline))
	done := make(chan error, 1)
	go func() { done <- coord.streamFromCortex(t.Context(), receiver, "primary") }()
	require.NoError(t, mbp.WriteFrame(sender, &mbp.Frame{Version: 1, Type: mbp.TypeReplEntry, Payload: payload, PayloadLength: uint32(len(payload))}))
	sender.Close()
	require.ErrorContains(t, <-done, "ambiguous")
	next := ReplicationEntry{Seq: 42, Op: OpSet, Key: []byte("next"), Value: []byte("later")}
	require.Error(t, coord.applier.Apply(next))
	require.Equal(t, before.Seq, NewApplier(db).LastApplied())
	requireRelationshipValue(t, db, a, first)
	requireRelationshipValue(t, db, b, second)
	requireRelationshipValue(t, db, []byte("sibling"), nil)

	restarted := NewClusterCoordinator(coord.cfg, coord.repLog, NewApplier(db), coord.epochStore)
	defer restarted.Stop()
	refusing, _ := mockCortexJoin(t, mbp.JoinResponse{CortexID: "diverged", Epoch: 1, Diverged: true, LeaderHeadSeq: headPtr(39)})
	defer refusing.Close()
	_, err = restarted.joinClient.joinConn(t.Context(), refusing)
	require.ErrorIs(t, err, ErrFollowerAhead)
	require.ErrorIs(t, restarted.applier.Apply(failed), ErrApplierHalted)
	conn, _ := mockCortexJoin(t, mbp.JoinResponse{Accepted: true, Epoch: 2, CortexID: "primary", Matched: true, LeaderHeadSeq: headPtr(42)})
	defer conn.Close()
	_, err = restarted.joinClient.joinConn(t.Context(), conn)
	require.NoError(t, err)
	require.NoError(t, restarted.applier.Apply(before))
	for i := range uint64(200) {
		later := next
		later.Seq += i
		require.Error(t, restarted.applier.Apply(later))
	}
	requireRelationshipValue(t, db, next.Key, nil)
	require.Error(t, restarted.applier.Apply(ReplicationEntry{Seq: failed.Seq, Op: OpDelete, Key: a}))
	requireRelationshipValue(t, db, a, first)
	reason, stopped := restarted.ReplicationHalt()
	require.True(t, stopped)
	require.Contains(t, reason, "ambiguous")
	require.Contains(t, reason, "41")

	handoff, err := msgpack.Marshal(mbp.HandoffMessage{TargetID: coord.cfg.NodeID, Epoch: 2, CortexSeq: next.Seq})
	require.NoError(t, err)
	require.Error(t, restarted.HandleHandoff("primary", handoff))
	require.False(t, restarted.IsLeader())
	require.Error(t, restarted.Election().StartElection(t.Context()))
	require.Equal(t, uint64(2), restarted.CurrentEpoch())

	require.ErrorContains(t, restarted.applier.Apply(failed), "ambiguous")
	require.Equal(t, before.Seq, NewApplier(db).LastApplied())
	requireRelationshipValue(t, db, a, first)
	requireRelationshipValue(t, db, b, second)
	requireRelationshipValue(t, db, []byte("sibling"), nil)
}

func TestReplica_RetryAfterStorageRecoveryAllowsPromotion(t *testing.T) {
	var fault atomic.Bool
	fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
		if fault.Load() && op == errorfs.OpFileReadAt && strings.HasSuffix(path, ".sst") {
			return errorfs.ErrInjected
		}
		return nil
	}))
	nodes := newClusterWithFS(t, []string{"leader", "joining"}, []string{"primary", "replica"}, map[string]vfs.FS{"joining": fs})
	leader, replica := nodes[0], nodes[1]
	var joins atomic.Int32
	stream := leader.coord.joinHandler.OnLobeJoined
	leader.coord.joinHandler.OnLobeJoined = func(n NodeInfo) {
		joins.Add(1)
		stream(n)
	}
	replica.start()
	leader.start()
	waitUntil(t, leader.coord.IsLeader, func() string { return "no leader" })
	leader.write("before", "before")
	waitUntil(t, func() bool { return replica.has("before") }, func() string { return "no initial replication" })
	old, current, value := relationshipFixture(t, "deployed_on", 0xff)
	require.NoError(t, replica.db.Set(current, value, nil))
	require.NoError(t, replica.db.Flush())
	n := joins.Load()
	fault.Store(true)
	seq, err := leader.log.Append(OpDelete, old, nil)
	require.NoError(t, err)
	leader.write("after", "after")
	waitUntil(t, func() bool { _, h := replica.coord.ReplicationHalt(); return h }, func() string { return "storage failure did not halt replication" })
	require.Error(t, replica.coord.Election().StartElection(t.Context()))
	require.Never(t, func() bool { return joins.Load() != n }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, seq-1, replica.applier.LastApplied())
	replica.stop()
	fault.Store(false)
	requireRelationshipValue(t, replica.db, current, value)
	require.False(t, replica.has("after"))
	back := restartNode(t, replica)
	_, halted := back.coord.ReplicationHalt()
	require.True(t, halted)
	back.start()
	waitUntil(t, func() bool { return back.has("after") }, func() string { return "replication did not resume" })
	requireRelationshipValue(t, back.db, current, nil)
	_, halted = NewApplier(back.db).Halt()
	require.False(t, halted)
	promote(t, back)
	back.write("after-promotion", "valid")
	require.Equal(t, seq+2, back.log.CurrentSeq())
}

func TestFailedApplyWhileElectionInProgress(t *testing.T) {
	coord, db := newTestCoordinator(t, "primary")
	election := coord.Election()
	election.RegisterVoter(coord.cfg.NodeID)
	election.RegisterVoter("peer")
	require.NoError(t, election.StartElection(t.Context()))
	require.Equal(t, ElectionCandidate, election.State())
	require.Error(t, coord.applier.Apply(ReplicationEntry{Seq: 7, Op: OpBatch, Value: []byte("bad")}))
	election.HandleVoteResponse(mbp.VoteResponse{VoterID: "peer", Epoch: coord.CurrentEpoch(), Granted: true})
	require.False(t, coord.IsLeader())
	require.NotEqual(t, ElectionLeader, election.State())
	require.Empty(t, election.CurrentLeader())
	require.NoError(t, coord.epochStore.PersistRole("cortex"))
	restarted := NewClusterCoordinator(coord.cfg, coord.repLog, NewApplier(db), coord.epochStore)
	defer restarted.Stop()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, restarted.runAsCortex(ctx))
	require.False(t, restarted.IsLeader())
	_, halted := restarted.ReplicationHalt()
	require.True(t, halted)
}

func TestApplier_FailedCommitBlocksLaterEntries(t *testing.T) {
	db, err := pebble.Open(t.TempDir(), &pebble.Options{FormatMajorVersion: pebble.FormatNewest})
	require.NoError(t, err)
	defer db.Close()
	batch := db.NewBatch()
	defer batch.Close()
	require.NoError(t, batch.RangeKeySet([]byte("a"), []byte("c"), []byte("range"), []byte("v"), nil))
	applier := NewApplier(db)
	commits := 0
	applier.SetCommitHooks(func([]byte) { commits++ }, nil)
	require.Error(t, applier.Apply(ReplicationEntry{Seq: 42, Op: OpBatch, Value: bytes.Clone(batch.Repr())}))
	require.Equal(t, 1, commits)
	next := ReplicationEntry{Seq: 43, Op: OpSet, Key: []byte("next"), Value: []byte("later")}
	require.Error(t, applier.Apply(next))
	require.Error(t, NewApplier(db).Apply(next))
	require.Zero(t, NewApplier(db).LastApplied())
	requireRelationshipValue(t, db, next.Key, nil)
}

func TestSnapshot_LegacyRelationships(t *testing.T) {
	leader, follower := newTestDB(t), newTestDB(t)
	legacy, current, value := relationshipFixture(t, "deployed_on", 0xff)
	require.NoError(t, leader.Set(legacy, value, nil))
	require.NoError(t, leader.Set([]byte("\xffmig_ver"), binary.BigEndian.AppendUint64(nil, 6), nil))
	require.NoError(t, leader.Set(snapCompleteKey, []byte("previous snapshot"), nil))
	require.NoError(t, leader.Set(lastAppliedKey(), binary.BigEndian.AppendUint64(nil, 1024), nil))
	sender, receiver := snapPipeConn(t)
	done := make(chan error, 1)
	go func() {
		_, err := NewSnapshotSender(leader, NewReplicationLog(leader)).Send(t.Context(), sender)
		done <- err
	}()
	sink := NewSnapshotReceiver(follower)
	_, err := sink.Receive(t.Context(), receiver)
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.True(t, sink.IsSnapshotComplete())
	require.Zero(t, NewApplier(follower).LastApplied())
	requireRelationshipValue(t, follower, legacy, nil)
	requireRelationshipValue(t, follower, current, value)
	runner := migrate.NewRunner(follower)
	migrate.RegisterMigrations(runner)
	applied, err := runner.Run()
	require.NoError(t, err)
	require.Zero(t, applied)
}

func TestJoin_RefusesIncompatibleReplicaBeforeRegistration(t *testing.T) {
	for _, mode := range []string{"incremental", "snapshot"} {
		t.Run(mode, func(t *testing.T) {
			leader := newLeaderForJoinTest(t, 1)
			if mode == "snapshot" {
				leader.joinHandler.db = leader.repLog.db
			}
			standing, remote := net.Pipe()
			defer remote.Close()
			peer, ok := leader.mgr.RegisterConnKind("legacy", "peer", standing, kindHello, true)
			require.True(t, ok)
			resp, adopted, conn := serveJoin(t, leader, mbp.JoinRequest{NodeID: "legacy", ProtocolVersion: mbp.CurrentProtocolVersion})
			conn.Close()
			require.False(t, resp.Accepted)
			require.Contains(t, resp.RejectReason, "schema")
			require.False(t, adopted)
			require.True(t, peer.IsConnected())
			require.Empty(t, leader.joinHandler.Members())
		})
	}
}

func TestRecovery_DoesNotStreamOverDiscoveryConnection(t *testing.T) {
	leader := newLeaderForJoinTest(t, 1)
	synctest.Test(t, func(t *testing.T) {
		defer stopInsideBubble(leader)
		conn := newPacedConn(1<<20, 0)
		defer conn.Close()
		hello, err := msgpack.Marshal(mbp.PeerHello{NodeID: "legacy", Addr: "peer", Role: uint8(RoleReplica)})
		require.NoError(t, err)
		id, adopted, err := leader.HandleIncomingHello(conn, hello)
		require.NoError(t, err)
		require.True(t, adopted)
		leader.msp.peers[id].SDown = true
		require.NoError(t, leader.HandleIncomingFrame(id, mbp.TypePong, nil))
		synctest.Wait()
		require.False(t, leader.msp.IsSDown(id))
		require.Empty(t, decodeReplEntries(t, conn.Frames()))
	})
}

func TestSnapshot_RejectsNewerSchemaBeforeWipe(t *testing.T) {
	epochs := newTestEpochStore(t)
	db := epochs.db
	require.NoError(t, db.Set([]byte("local"), []byte("keep"), nil))
	client := NewJoinClientWithDB("node", "", "", epochs, NewApplier(db), db, NewConnManager("node"))
	src, dst := net.Pipe()
	defer src.Close()
	defer dst.Close()
	deadline := time.Now().Add(3 * time.Second)
	require.NoError(t, src.SetDeadline(deadline))
	require.NoError(t, dst.SetDeadline(deadline))
	done := make(chan error, 1)
	go func() {
		defer src.Close()
		_, err := mbp.ReadFrame(src)
		peer := &PeerConn{conn: src}
		if err == nil {
			payload, _ := msgpack.Marshal(mbp.JoinResponse{Accepted: true, NeedsSnapshot: true, Epoch: 2, CortexID: "newer", CortexAddr: "127.0.0.1:9004"})
			err = peer.Send(mbp.TypeJoinResponse, payload)
		}
		if err == nil {
			payload, _ := msgpack.Marshal(map[string]uint64{"schema_version": CurrentSchemaVersion + 1})
			err = peer.Send(mbp.TypeSnapHeader, payload)
		}
		done <- err
	}()
	_, err := client.joinConn(t.Context(), dst)
	require.NoError(t, <-done)
	require.Error(t, err)
	requireRelationshipValue(t, db, []byte("local"), []byte("keep"))
	_, found := client.mgr.GetPeer("newer")
	require.False(t, found)
}

func TestRelationshipUpgrade_UnknownLayout(t *testing.T) {
	db := newTestDB(t)
	legacy, _, value := relationshipFixture(t, "uses", 2)
	key := append(legacy, 1)
	batch := db.NewBatch()
	defer batch.Close()
	require.NoError(t, batch.Delete(key, nil))
	for _, entry := range []ReplicationEntry{
		{Seq: 1, Op: OpSet, Key: key, Value: value},
		{Seq: 1, Op: OpBatch, Value: batch.Repr()},
	} {
		target := newTestDB(t)
		require.ErrorContains(t, NewApplier(target).Apply(entry), "unknown relationship key")
		require.Zero(t, NewApplier(target).LastApplied())
		requireRelationshipValue(t, target, key, nil)
	}
	receiver := NewSnapshotReceiver(db)
	requireRelationshipValue(t, db, key, nil)
	require.NoError(t, receiver.applyChunk([]mbp.KVPair{{Key: key, Value: value}}))
	require.Error(t, receiver.finishSnapshot(1))
	require.False(t, receiver.IsSnapshotComplete())
}

func TestSnapshot_FailedMigrationRequiresCompleteRetry(t *testing.T) {
	leader := newTestDB(t)
	coord, db := newTestCoordinator(t, "replica")
	log := NewReplicationLog(leader)
	legacy, current, value := relationshipFixture(t, "uses", 2)
	require.NoError(t, leader.Set(legacy, []byte{0xc1}, nil))
	require.NoError(t, leader.Set(clusterEpochKey(), binary.BigEndian.AppendUint64(nil, 2), nil))
	require.NoError(t, leader.Set(nodeRoleKey(), []byte("primary"), nil))
	require.NoError(t, leader.Set(snapCompleteKey, binary.BigEndian.AppendUint64(nil, 999), nil))
	require.NoError(t, leader.Set(schemaVersionKey(), binary.BigEndian.AppendUint64(nil, 1), nil))
	seq, err := log.Append(OpSet, legacy, value)
	require.NoError(t, err)
	epoch, applier := coord.epochStore, coord.applier
	_, err = epoch.Advance(50)
	require.NoError(t, err)
	require.NoError(t, applier.Apply(ReplicationEntry{Seq: 40, Op: OpSet, Key: []byte("old"), Value: []byte("old")}))
	cacheValid := true
	applier.SetCommitHooks(nil, func() { cacheValid = false })
	client := NewJoinClientWithDB(coord.cfg.NodeID, "", "", epoch, applier, db, coord.mgr)
	join := func() error {
		conn, done := mockCortexJoinWithSnapshot(t, leader, log, seq, 2)
		_, err := client.joinConn(t.Context(), conn)
		conn.Close()
		<-done
		return err
	}
	require.ErrorContains(t, join(), "version 7")
	require.False(t, cacheValid)
	reason, halted := coord.ReplicationHalt()
	require.True(t, halted)
	require.Contains(t, reason, "incomplete snapshot")
	coord.Election().RegisterVoter(coord.cfg.NodeID)
	require.ErrorContains(t, coord.Election().StartElection(t.Context()), "incomplete snapshot")
	require.False(t, NewSnapshotReceiver(db).IsSnapshotComplete())
	require.ErrorContains(t, CheckAndSetSchemaVersion(db), "incomplete snapshot")
	stored, err := readSchemaVersion(db)
	require.NoError(t, err)
	require.Equal(t, CurrentSchemaVersion, stored)
	reopened, err := NewEpochStore(db)
	require.NoError(t, err)
	require.Equal(t, uint64(50), reopened.Load())
	role, err := reopened.LoadRole()
	require.NoError(t, err)
	require.Empty(t, role)
	for _, a := range []*Applier{applier, NewApplier(db)} {
		position, sum, known := a.LastAppliedMark()
		require.Zero(t, position)
		require.Zero(t, sum)
		require.False(t, known)
		require.Error(t, a.Apply(ReplicationEntry{Seq: 41, Op: OpSet, Key: []byte("skipped")}))
	}
	conn, requests := mockCortexJoin(t, mbp.JoinResponse{Accepted: true, Matched: true, Epoch: 51})
	_, err = client.joinConn(t.Context(), conn)
	conn.Close()
	request := <-requests
	require.Zero(t, request.LastApplied)
	require.Empty(t, request.LastAppliedSum)
	require.ErrorContains(t, err, "incomplete snapshot")
	require.NoError(t, leader.Set(legacy, value, nil))
	require.NoError(t, join())
	require.True(t, NewSnapshotReceiver(db).IsSnapshotComplete())
	require.NoError(t, CheckAndSetSchemaVersion(db))
	require.Equal(t, uint64(2), epoch.Load())
	_, halted = coord.ReplicationHalt()
	require.False(t, halted)
	require.Equal(t, seq, NewApplier(db).LastApplied())
	requireRelationshipValue(t, db, legacy, nil)
	requireRelationshipValue(t, db, current, value)
	require.NoError(t, applier.Apply(ReplicationEntry{Seq: seq + 1, Op: OpSet, Key: []byte("after"), Value: value}))
	requireRelationshipValue(t, db, []byte("after"), value)
	require.NoError(t, coord.Election().StartElection(t.Context()))
	require.True(t, coord.IsLeader())
}

func TestSnapshot_RejectsIncompleteTransfer(t *testing.T) {
	pair := mbp.KVPair{Key: []byte("first"), Value: []byte("value")}
	for _, tc := range []struct {
		name  string
		chunk mbp.SnapChunk
	}{
		{"missing keys", mbp.SnapChunk{LastChunk: true}},
		{"skipped chunk", mbp.SnapChunk{ChunkNum: 1, LastChunk: true, Pairs: []mbp.KVPair{pair}}},
		{"missing final chunk", mbp.SnapChunk{Pairs: []mbp.KVPair{pair}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			sender, receiver := snapPipeConn(t)
			header, err := msgpack.Marshal(mbp.SnapHeader{SnapshotSeq: 1000, TotalKeys: 1})
			require.NoError(t, err)
			chunk, err := msgpack.Marshal(tc.chunk)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				defer sender.Close()
				err := sender.Send(mbp.TypeSnapHeader, header)
				if err == nil {
					_, _, err = sender.Receive()
				}
				if err == nil {
					err = sender.Send(mbp.TypeSnapChunk, chunk)
				}
				if err == nil {
					_ = sender.Send(mbp.TypeSnapComplete, nil)
				}
				done <- err
			}()
			_, err = NewSnapshotReceiver(db).Receive(t.Context(), receiver)
			receiver.Close()
			require.NoError(t, <-done)
			require.Error(t, err)
			require.ErrorContains(t, CheckAndSetSchemaVersion(db), "incomplete snapshot")
			require.Zero(t, NewApplier(db).LastApplied())
		})
	}
}
