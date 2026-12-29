package storage

import (
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

func TestSpaceTransitionAtomicity(t *testing.T) {
	ctx := t.Context()
	e := newTestEnv(t)
	spec := codec.SpaceSpec{Provider: "local", Model: "sample", Dim: 2}
	space := spec.SpaceID()
	ptr := codec.ActiveSpacePtr{Epoch: 1, HasDesired: true, DesiredSpaceID: space}
	change, err := PrepareSetActiveSpacePtr(ptr, 0)
	require.NoError(t, err)
	register, err := PrepareRegisterSpace(spec)
	require.NoError(t, err)
	cursor, err := PrepareSetSpaceTransitionCursor(space, &SpaceTransitionCursor{After: "first"})
	require.NoError(t, err)
	rejected, err := PrepareSpaceUpdate(cursor, change)
	require.NoError(t, err)
	_, err = e.store.Submit(ctx, e.full, rejected)
	require.ErrorIs(t, err, ErrNotFound)
	before, err := e.store.Pin(ctx, e.read)
	require.NoError(t, err)
	defer before.Close()
	_, found, err := before.SpaceTransitionCursor(space)
	require.NoError(t, err)
	require.False(t, found)
	update, err := PrepareSpaceUpdate(register, change, cursor)
	require.NoError(t, err)
	_, err = e.store.Submit(ctx, e.read, update)
	require.Error(t, err)
	_, err = e.store.Submit(ctx, e.full, update)
	require.NoError(t, err)
	_, found, err = before.ActiveSpacePtr()
	require.NoError(t, err)
	require.False(t, found)
	clear, err := PrepareSetSpaceTransitionCursor(space, nil)
	require.NoError(t, err)
	stale, err := PrepareSpaceUpdate(clear, change)
	require.NoError(t, err)
	_, err = e.store.Submit(ctx, e.full, stale)
	require.ErrorIs(t, err, ErrConflict)
	after, err := e.store.Pin(ctx, e.read)
	require.NoError(t, err)
	defer after.Close()
	require.Greater(t, after.Stamp().SpaceRev, before.Stamp().SpaceRev)
	active, found, err := after.ActiveSpacePtr()
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, ptr, active)
	current, found, err := after.SpaceTransitionCursor(space)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "first", current.After)
	_, err = PrepareSetSpaceTransitionCursor(space, &SpaceTransitionCursor{After: strings.Repeat("x", codec.MaxSingleRowBytes)})
	require.ErrorIs(t, err, ErrTooLarge)

	remember, err := PrepareRemember(RememberInput{Concept: "new", Content: "arrived during backfill"}, e.clock)
	require.NoError(t, err)
	written, err := e.store.Submit(ctx, e.full, remember)
	require.NoError(t, err)
	id := written.Result.(RememberResult).ID
	pending, err := e.store.Pin(ctx, e.read)
	require.NoError(t, err)
	defer pending.Close()
	job, found, err := pending.GetSpaceObligation(space, id)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, SpaceObligation{ID: id, InputRev: 1, Epoch: 1}, job)
	_, err = e.store.Submit(ctx, e.admin, PrepareClearVault(e.clock))
	require.NoError(t, err)
	_, err = e.store.Submit(ctx, e.full, cursor)
	require.ErrorIs(t, err, ErrIncarnationMismatch)
	rows, err := pending.ListSpaceObligations(space)
	require.NoError(t, err)
	require.Equal(t, []SpaceObligation{job}, rows)
	scope := prefix.Scope{DatasetID: e.store.PhysicalDatasetID(), VaultID: e.vaultID, IncarnationID: e.incID}
	for _, rng := range prefix.VaultClearRanges(scope) {
		it, err := e.store.db.NewIter(nil)
		require.NoError(t, err)
		it.SetBounds(rng.Lower, rng.Upper)
		require.False(t, it.First())
		require.NoError(t, it.Close())
	}
}

func TestMalformedCalibrationRejectedOnReplication(t *testing.T) {
	ctx := t.Context()
	auth := testSnapshotAuth(t)
	clock, history, dataset, leader, follower := openClusterPairR3(t, "calibration", auth)
	admin, err := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: dataset, OpClass: policy.OpAdmin})
	require.NoError(t, err)
	create, err := PrepareCreateVault("calibration", clock)
	require.NoError(t, err)
	commit, err := leader.Submit(ctx, admin, create)
	require.NoError(t, err)
	vault := commit.Result.(CreateVaultResult)
	snap, err := leader.ExportSnapshot(ctx)
	require.NoError(t, err)
	defer snap.Close()
	peer, err := policy.IssuePeerGrant("node-1", 1, history, clock.MonotonicNano()+int64(time.Hour))
	require.NoError(t, err)
	scope := prefix.Scope{DatasetID: dataset, VaultID: vault.VaultID, IncarnationID: vault.IncarnationID}
	space := [32]byte{3}
	key := prefix.CalibrationSnapshotKey(scope, space)
	bad := calibration.Snapshot{Target: calibration.Target{Profile: calibration.Profile{SpaceID: space, Dim: 2}, SampleRev: 1}, Basis: calibration.VaultCalibrated}
	payload, err := msgpack.Marshal(bad)
	require.NoError(t, err)
	raw, err := codec.EncodeImportedFields(key, payload)
	require.NoError(t, err)
	rows := append(readSnapshotRows(t, snap), KV{Key: key, Value: raw})
	proofs := readSnapshotProofs(t, snap)
	m, err := buildTestSnapshotManifest(dataset, history, peer.Term(), peer.PeerID(), snap.Manifest().Position, proofs, rows, auth)
	require.NoError(t, err)
	t.Run("stage", func(t *testing.T) {
		staged, err := StageSnapshot(ctx, m, NewSliceSnapshotIterator(rows), NewSliceProofIterator(proofs), auth, vfs.NewMem(), "stage")
		if staged != nil {
			defer staged.Close()
		}
		require.ErrorIs(t, err, codec.ErrMalformedPayload)
	})
	t.Run("install", func(t *testing.T) {
		staged := buildRawStagedSnapshotForTest(t, m, rows, proofs)
		require.ErrorIs(t, follower.InstallSnapshot(ctx, peer, staged), codec.ErrMalformedPayload)
	})
	t.Run("apply", func(t *testing.T) {
		replica, err := Open(Options{
			FS: vfs.NewMem(), Clock: clock, HistoryID: history, DatasetID: dataset,
			InitialRole: RoleFence{
				Role: RoleFollower, Term: peer.Term(), LeaderID: peer.PeerID(),
				HistoryID: history, LeaseValidUntilNs: peer.ValidUntilMonoNs(),
			},
		})
		require.NoError(t, err)
		defer replica.Close()
		entry := codec.ReplicationEntry{HistoryID: history, Term: 1, Seq: 1, Ops: []codec.ReplicationOp{{Kind: codec.ReplOpSet, Key: key, Value: raw}}}
		entry.EntryDigest = entry.ComputeEntryDigest()
		_, err = replica.Apply(ctx, peer, entry)
		require.ErrorIs(t, err, codec.ErrMalformedPayload)
	})
}
