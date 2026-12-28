package replication

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func TestJoinYieldsToClaimBeforeStreamRegistration(t *testing.T) {
	for _, epoch := range []uint64{5, 6} {
		t.Run(fmt.Sprintf("claim at epoch %d", epoch), func(t *testing.T) {
			replica, _ := newTestCoordinator(t, "replica")
			ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer ln.Close()
			require.NoError(t, ln.SetDeadline(time.Now().Add(5*time.Second)))
			replica.cfg.Seeds = []string{ln.Addr().String()}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- replica.streamReplication(ctx, "lobe") }()
			defer func() { cancel(); <-done }()

			old, err := ln.Accept()
			require.NoError(t, err)
			defer old.Close()
			require.NoError(t, old.SetDeadline(time.Now().Add(5*time.Second)))
			readJoinRequest(t, old)
			func() {
				replica.mgr.mu.Lock()
				defer replica.mgr.mu.Unlock()
				sendJoinResponse(t, old, mbp.JoinResponse{Accepted: true, CortexID: "old", CortexAddr: ln.Addr().String(), Epoch: 5})
				require.Eventually(t, func() bool { return replica.CurrentEpoch() == 5 }, 3*time.Second, time.Millisecond)
				replica.Election().HandleCortexClaim(mbp.CortexClaim{CortexID: "new", Epoch: epoch})
				entry, err := msgpack.Marshal(mbp.ReplEntry{Seq: 1, Op: uint8(OpSet), Key: []byte("stale"), Value: []byte("old")})
				require.NoError(t, err)
				require.NoError(t, (&PeerConn{conn: old}).Send(mbp.TypeReplEntry, entry))
			}()
			frame, err := mbp.ReadFrame(old)
			require.Error(t, err, "old leader got a reply after the claim: %v", frame)
			require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
			require.Zero(t, replica.applier.LastApplied())
			require.Equal(t, "new", replica.CortexID())
		})
	}
}

func TestSnapshotJoinKeepsHeartbeatsOffTheTransfer(t *testing.T) {
	leader := newCluster(t, []string{"leader"}, []string{"primary"})[0]
	leader.coord.joinHandler.db = leader.db
	leader.start()
	require.Eventually(t, leader.coord.IsLeader, 3*time.Second, time.Millisecond)
	leader.write("key", "value")
	epochs := newTestEpochStore(t)
	client := NewJoinClientWithDB("replica", "", leader.coord.ClusterSecret(), epochs, nil, epochs.db, NewConnManager("replica"))
	ping := mustMarshalPingPayload(t, pingPayload{NodeID: leader.id})
	client.applier.SetCommitHooks(nil, sync.OnceFunc(func() {
		leader.coord.MSP().tick(ping, time.Second, 3)
	}))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := client.Join(ctx, leader.addr)
	require.NoError(t, err)
	defer result.Conn.Close()
	require.Equal(t, uint64(1), result.StreamFromSeq)
	value, closer, err := epochs.db.Get([]byte("key"))
	require.NoError(t, err)
	defer closer.Close()
	require.Equal(t, "value", string(value))
}

func serveSnapshotPipe(t *testing.T, leader *ClusterCoordinator) (net.Conn, <-chan struct{}) {
	t.Helper()
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		leader.ServeConn(server)
	}()
	t.Cleanup(func() {
		client.Close()
		<-done
	})
	require.NoError(t, client.SetDeadline(time.Now().Add(3*time.Second)))
	return client, done
}

func sendSnapshotJoin(t *testing.T, client net.Conn) {
	t.Helper()
	payload, err := msgpack.Marshal(mbp.JoinRequest{
		NodeID:          "replica",
		SnapshotSchema:  CurrentSchemaVersion,
		ProtocolVersion: mbp.CurrentProtocolVersion,
	})
	require.NoError(t, err)
	require.NoError(t, (&PeerConn{conn: client}).Send(mbp.TypeJoinRequest, payload))
}

func TestSnapshotJoinRequiresAFreshConnection(t *testing.T) {
	leader := newLeaderForJoinTest(t, 0)
	leader.joinHandler.db = leader.repLog.db
	client, _ := serveSnapshotPipe(t, leader)
	require.NoError(t, writeHelloFrame(client, mbp.PeerHello{NodeID: "peer"}))
	for _, typ := range []uint8{mbp.TypePeerHello, mbp.TypeCortexClaim} {
		frame, err := mbp.ReadFrame(client)
		require.NoError(t, err)
		require.Equal(t, typ, frame.Type)
	}
	sendSnapshotJoin(t, client)
	_, err := mbp.ReadFrame(client)
	require.ErrorIs(t, err, io.EOF)
	require.Empty(t, leader.joinHandler.Members())
}

func TestSnapshotJoinReleasesUnacknowledgedTransferOnCancel(t *testing.T) {
	leader, db := newTestCoordinator(t, "primary")
	leader.joinHandler.db = db
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = leader.Run(ctx)
	}()
	defer func() { cancel(); <-stopped }()
	require.Eventually(t, leader.IsLeader, 3*time.Second, time.Millisecond)
	client, done := serveSnapshotPipe(t, leader)
	sendSnapshotJoin(t, client)
	for _, typ := range []uint8{mbp.TypeJoinResponse, mbp.TypeSnapHeader} {
		frame, err := mbp.ReadFrame(client)
		require.NoError(t, err)
		require.Equal(t, typ, frame.Type)
	}
	cancel()
	_, err := mbp.ReadFrame(client)
	require.ErrorIs(t, err, io.EOF)
	<-done
	require.False(t, leader.SnapshotInProgress())
}

func TestSnapshotJoinRejectsEpochChanges(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		local, reply, snapshot, claim, want uint64
	}{
		{"sender changed term", 1, 5, 6, 0, 5},
		{"claim during transfer", 1, 5, 5, 7, 7},
		{"claim during restore", 49, 2, 2, 50, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := newTestEpochStore(t)
			_, err := source.Advance(tc.snapshot)
			require.NoError(t, err)
			replica, db := newTestCoordinator(t, "replica")
			replica.joinClient.db = db
			_, err = replica.epochStore.Advance(tc.local)
			require.NoError(t, err)
			if tc.claim != 0 {
				replica.applier.SetCommitHooks(nil, sync.OnceFunc(func() {
					replica.Election().HandleCortexClaim(mbp.CortexClaim{CortexID: "new", Epoch: tc.claim})
				}))
			}
			conn, done := mockCortexJoinWithSnapshot(t, source.db, NewReplicationLog(source.db), 0, tc.reply)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err = replica.joinClient.joinConn(ctx, conn)
			conn.Close()
			<-done
			require.Error(t, err)
			require.Equal(t, tc.want, replica.CurrentEpoch())
			reopened, err := NewEpochStore(db)
			require.NoError(t, err)
			require.Equal(t, tc.want, reopened.Load())
			require.ErrorIs(t, replica.Election().StartElection(ctx), errIncompleteSnapshot)
			_, err = CheckSchemaVersion(db)
			require.ErrorIs(t, err, errIncompleteSnapshot)
		})
	}
}
