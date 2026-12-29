package replication

import (
	"bytes"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/stretchr/testify/require"
)

func vaultPeers(t *testing.T) (*storage.PebbleStore, *auth.Store, *storage.PebbleStore, *auth.Store) {
	t.Helper()
	open := func() (*storage.PebbleStore, *auth.Store, *Applier, func(*Applier)) {
		db, err := storage.OpenPebble(t.TempDir(), storage.DefaultOptions())
		require.NoError(t, err)
		var peer *Applier
		apply := func(op uint8, key, value []byte) error {
			return peer.Apply(ReplicationEntry{Seq: peer.LastApplied() + 1, Op: WALOp(op), Key: bytes.Clone(key), Value: bytes.Clone(value)})
		}
		ps := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 100,
			RepLogAppend: apply,
			RepLogCommit: func(batch *pebble.Batch, commit func() error) error {
				if err := commit(); err != nil {
					return err
				}
				return apply(uint8(OpBatch), nil, batch.Repr())
			},
		})
		t.Cleanup(func() { require.NoError(t, ps.Close()) })
		applier := NewApplier(db)
		applier.SetApplyGuard(ps.ApplyGuard())
		applier.SetCommitHooks(ps.InvalidateCommittedCaches, ps.InvalidateAllCaches)
		applier.SetPostCommitHook(ps.InvalidateCommittedCounts)
		return ps, auth.NewStore(db), applier, func(dst *Applier) { peer = dst }
	}
	first, original, a, sendFromA := open()
	second, promoted, b, sendFromB := open()
	sendFromA(b)
	sendFromB(a)
	return first, original, second, promoted
}

func TestApplierVaultClearBeforeNameReuse(t *testing.T) {
	first, _, second, _ := vaultPeers(t)
	ctx := t.Context()
	ws := first.VaultPrefix("source")
	id, err := first.WriteEngram(ctx, ws, &storage.Engram{Concept: "old", Content: "private"})
	require.NoError(t, err)
	got, err := second.GetEngram(ctx, ws, id)
	require.NoError(t, err)
	require.NotNil(t, got)
	cache := second.TransitionCache()
	cache.IncrBy(ws, id, [16]byte{1}, 1000)
	_, err = first.ClearVault(ctx, ws)
	require.NoError(t, err)
	got, err = second.GetEngram(ctx, ws, id)
	require.ErrorIs(t, err, storage.ErrNotFound)
	require.Nil(t, got)
	require.NoError(t, cache.Flush(ctx))
	targets, err := second.GetTopTransitions(ctx, ws, id, 1)
	require.NoError(t, err)
	require.Empty(t, targets)
}

func TestApplierVaultRegistrationAfterFailback(t *testing.T) {
	first, original, second, promoted := vaultPeers(t)
	const name = "wf-daily"
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	token, _, err := original.CreateWorkflowVault(first, name, "worker", start, expiry)
	require.NoError(t, err)
	require.NoError(t, first.WriteVaultName(first.VaultPrefix(name), name))
	require.True(t, second.VaultNameExists(name))
	_, err = promoted.ValidateCapability(token)
	require.NoError(t, err)

	reclaimed, err := promoted.ReclaimWorkflowVault(second, name, expiry.Add(time.Second), func() (func(), error) { return func() {}, nil })
	require.NoError(t, err)
	require.True(t, reclaimed)
	require.False(t, first.VaultNameExists(name))
	_, err = original.ValidateCapability(token)
	require.Error(t, err)

	require.NoError(t, first.WriteVaultName(first.VaultPrefix(name), name))
	names, err := first.ListVaultNames()
	require.NoError(t, err)
	require.Equal(t, []string{name}, names)
	require.True(t, second.VaultNameExists(name))
	_, _, err = original.CreateWorkflowVault(first, name, "other", expiry, expiry.Add(time.Hour))
	require.ErrorIs(t, err, auth.ErrWorkflowVaultExists)
}

func TestApplierVaultNameResolutionAfterReplacement(t *testing.T) {
	db, err := storage.OpenPebble(t.TempDir(), storage.DefaultOptions())
	require.NoError(t, err)
	ps := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 100})
	defer ps.Close()
	applier := NewApplier(db)
	applier.SetApplyGuard(ps.ApplyGuard())
	applier.SetCommitHooks(ps.InvalidateCommittedCaches, ps.InvalidateAllCaches)
	applier.SetPostCommitHook(ps.InvalidateCommittedCounts)
	const name = "renamed"
	ws := ps.VaultPrefix("source")
	require.NoError(t, ps.WriteVaultName(ws, "source"))
	require.Equal(t, ps.VaultPrefix(name), ps.ResolveVaultPrefix(name))

	batch := db.NewBatch()
	defer batch.Close()
	require.NoError(t, batch.Set(keys.VaultMetaKey(ws), []byte(name), nil))
	require.NoError(t, batch.Delete(keys.VaultNameIndexKey("source"), nil))
	require.NoError(t, batch.Set(keys.VaultNameIndexKey(name), ws[:], nil))
	require.NoError(t, applier.Apply(ReplicationEntry{Seq: 1, Op: OpBatch, Value: bytes.Clone(batch.Repr())}))
	require.Equal(t, ws, ps.ResolveVaultPrefix(name))
	require.NoError(t, ps.WriteVaultName(ws, name))

	require.NoError(t, db.Delete(keys.VaultMetaKey(ws), nil))
	require.NoError(t, db.Delete(keys.VaultNameIndexKey(name), nil))
	require.NoError(t, applier.ResetTo(2))
	require.Equal(t, ps.VaultPrefix(name), ps.ResolveVaultPrefix(name))
	require.NoError(t, ps.WriteVaultName(ws, "source"))
	require.True(t, ps.VaultNameExists("source"))
}

func TestVaultCopySurvivesLogFailureAndSourceRemoval(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := storage.OpenPebble(dir, storage.DefaultOptions())
	require.NoError(t, err)
	seed := storage.NewPebbleStore(db, storage.PebbleStoreConfig{})
	a, b := seed.VaultPrefix("cedar"), seed.VaultPrefix("lake")
	id, err := seed.WriteEngram(ctx, a, &storage.Engram{Concept: "survey", Content: "path", Embedding: []float32{0, 1, 0}})
	require.NoError(t, err)
	require.NoError(t, seed.Close())

	db, err = storage.OpenPebble(dir, storage.DefaultOptions())
	require.NoError(t, err)
	log := NewReplicationLog(db)
	leader := storage.NewPebbleStore(db, storage.PebbleStoreConfig{
		RepLogAppend: LocalAppendFunc(nil, log),
		RepLogCommit: LocalCommitFunc(nil, log),
	})
	defer leader.Close()
	require.NoError(t, db.Set(seqCounterKey(), []byte{0}, pebble.Sync))
	_, err = leader.MergeVaultData(ctx, a, b, nil)
	require.Error(t, err)
	require.Zero(t, leader.GetVaultCount(ctx, b))
	require.NoError(t, db.Delete(seqCounterKey(), pebble.Sync))
	n, err := leader.MergeVaultData(ctx, a, b, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, err = leader.ClearVault(ctx, a)
	require.NoError(t, err)

	followerDB := newTestDB(t)
	follower := NewApplier(followerDB)
	entries, err := log.ReadSince(0, 100)
	require.NoError(t, err)
	for _, entry := range entries {
		require.NoError(t, follower.Apply(entry))
	}
	for _, key := range [][]byte{keys.EngramKey(b, id), keys.MetaKey(b, id), keys.EmbeddingKey(b, id)} {
		want, err := storage.Get(db, key)
		require.NoError(t, err)
		require.NotEmpty(t, want)
		got, err := storage.Get(followerDB, key)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	localLog := NewReplicationLog(followerDB)
	seq, err := localLog.Head()
	require.NoError(t, err)
	require.Zero(t, seq)
}

func TestImportedVaultMetadataOnReplica(t *testing.T) {
	ctx := t.Context()
	leader, _, replica, _ := vaultPeers(t)
	src := leader.VaultPrefix("annual")
	created := time.Date(2020, 1, 3, 4, 5, 6, 0, time.UTC)
	until := created.AddDate(1, 0, 0)
	id, err := leader.WriteEngram(ctx, src, &storage.Engram{
		Concept: "survey", Content: "marsh", Embedding: []float32{1, 0, 0},
		AccessCount: 37, CreatedAt: created, UpdatedAt: created, LastAccess: created, ValidUntil: until,
	})
	require.NoError(t, err)
	other, err := leader.WriteEngram(ctx, src, &storage.Engram{Concept: "survey", Content: "delta"})
	require.NoError(t, err)
	require.NoError(t, leader.SetEmbedModel(src, "coast-v1"))
	require.NoError(t, leader.WriteOrdinal(ctx, src, id, other, 27))
	for _, name := range []string{"preserve", "reset-on-import", "reset-on-export"} {
		t.Run(name, func(t *testing.T) {
			dst := leader.VaultPrefix(name)
			var archive bytes.Buffer
			_, err := leader.ExportVaultData(ctx, src, "annual", storage.ExportOpts{ResetMetadata: name == "reset-on-export"}, &archive)
			require.NoError(t, err)
			_, err = leader.ImportVaultData(ctx, dst, name, storage.ImportOpts{
				ExpectedModel: "coast-v1", ExpectedDimension: 3, ResetMetadata: name == "reset-on-import",
			}, &archive)
			require.NoError(t, err)
			first, err := leader.GetEngram(ctx, dst, id)
			require.NoError(t, err)
			got, err := replica.GetEngram(ctx, dst, id)
			require.NoError(t, err)
			require.Equal(t, first, got)
			if name == "preserve" {
				require.EqualValues(t, 37, got.AccessCount)
				require.True(t, created.Equal(got.CreatedAt))
			} else {
				require.Zero(t, got.AccessCount)
				require.False(t, created.Equal(got.CreatedAt))
			}
			require.Equal(t, got.CreatedAt, got.UpdatedAt)
			require.Equal(t, got.CreatedAt, got.LastAccess)
			require.True(t, created.Equal(got.ValidFrom))
			require.True(t, until.Equal(got.ValidUntil))
			meta, err := replica.GetMetadata(ctx, dst, []storage.ULID{id})
			require.NoError(t, err)
			require.NotNil(t, meta[0])
			require.Equal(t, got.AccessCount, meta[0].AccessCount)
			model, err := replica.GetEmbedModel(dst)
			require.NoError(t, err)
			require.Equal(t, "coast-v1", model)
			ordinal, ok, err := replica.ReadOrdinal(ctx, dst, id, other)
			require.NoError(t, err)
			require.True(t, ok)
			require.EqualValues(t, 27, ordinal)
			var recent []storage.ULID
			require.NoError(t, replica.ScanLastAccessDesc(ctx, dst, func(id storage.ULID, _ int64) error { recent = append(recent, id); return nil }))
			require.ElementsMatch(t, []storage.ULID{id, other}, recent)
		})
	}
}
