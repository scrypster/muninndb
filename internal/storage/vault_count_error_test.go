package storage

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/stretchr/testify/require"
)

func countFaultDB(t *testing.T) (func() *pebble.DB, *atomic.Bool) {
	t.Helper()
	failReads := new(atomic.Bool)
	fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
		if op == errorfs.OpFileReadAt && strings.HasSuffix(path, ".sst") && failReads.Load() {
			return errorfs.ErrInjected
		}
		return nil
	}))
	cache := pebble.NewCache(0)
	t.Cleanup(cache.Unref)
	return func() *pebble.DB {
		t.Helper()
		db, err := pebble.Open("counts", &pebble.Options{FS: fs, Cache: cache, DisableAutomaticCompactions: true})
		require.NoError(t, err)
		return db
	}, failReads
}

func TestVaultCount_RetryAfterFailedScan(t *testing.T) {
	open, failReads := countFaultDB(t)
	ps := NewPebbleStore(open(), PebbleStoreConfig{})
	defer ps.Close()
	ctx := t.Context()
	ws := ps.VaultPrefix("orchard")
	id := ULID{15: 1}
	seedEndpoints(t, ps, ws, id, ULID{15: 2}, ULID{15: 3})
	ps.DrainProvenance()
	ps.FlushCounters()
	require.NoError(t, ps.db.Flush())
	ps.ResetAllVaultCounts()
	require.NoError(t, ps.db.Delete(keys.VaultCountKey(ws), nil))

	failReads.Store(true)
	require.Zero(t, ps.GetVaultCount(ctx, ws))
	failReads.Store(false)
	require.EqualValues(t, 3, ps.GetVaultCount(ctx, ws))

	ps.ResetAllVaultCounts()
	failReads.Store(true)
	_, err := ps.DeleteEngram(ctx, ws, id)
	failReads.Store(false)
	require.ErrorIs(t, err, errorfs.ErrInjected)
	ps.FlushCounters()
	_, saved := mustGet(t, ps, keys.VaultCountKey(ws))
	require.False(t, saved)
	require.EqualValues(t, 3, vmStored(t, ps, ws))
	_, err = ps.DeleteEngram(ctx, ws, id)
	require.NoError(t, err)
	require.EqualValues(t, 2, ps.GetVaultCount(ctx, ws))
	ps.FlushCounters()
	require.EqualValues(t, 2, savedCount(t, ps.db, ws))
}

func TestVaultCount_DeleteDuringFirstWrite(t *testing.T) {
	ps := openTestStore(t)
	ws := ps.VaultPrefix("orchard")
	id := ULID{15: 1}
	ps.repLogAppend = func(uint8, []byte, []byte) error {
		ps.repLogAppend = nil
		_, err := ps.DeleteEngram(t.Context(), ws, id)
		require.NoError(t, err)
		ps.FlushCounters()
		require.Zero(t, ps.GetVaultCount(t.Context(), ws))
		if raw, ok := mustGet(t, ps, keys.VaultCountKey(ws)); ok {
			require.Equal(t, make([]byte, 8), raw)
		}
		return nil
	}
	seedEndpoints(t, ps, ws, id)
	ps.FlushCounters()
	require.Zero(t, vmStored(t, ps, ws))
	require.Zero(t, ps.GetVaultCount(t.Context(), ws))
	require.Zero(t, savedCount(t, ps.db, ws))
}

func TestVaultCount_FailedSeedAbortsWrites(t *testing.T) {
	open, failReads := countFaultDB(t)
	ps := NewPebbleStore(open(), PebbleStoreConfig{})
	defer ps.Close()
	ctx := t.Context()
	warm, cold := vcWS("a"), vcWS("b")
	seedEndpoints(t, ps, cold, ULID{15: 1})
	ps.DrainProvenance()
	ps.FlushCounters()
	require.NoError(t, ps.db.Flush())
	ps.ResetAllVaultCounts()
	require.Zero(t, ps.GetVaultCount(ctx, warm))

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := ps.WriteEngram(cancelled, cold, vcEngram(0))
	require.ErrorIs(t, err, context.Canceled)

	items := []EngramBatchItem{{warm, vcEngram(1)}, {cold, vcEngram(2)}}
	failReads.Store(true)
	_, errs := ps.WriteEngramBatch(ctx, items)
	failReads.Store(false)
	for _, err := range errs {
		require.ErrorIs(t, err, errorfs.ErrInjected)
	}
	batch := ps.NewBatch()
	defer batch.Discard()
	for _, item := range items {
		require.NoError(t, batch.WriteEngram(ctx, item.WSPrefix, item.Engram))
	}
	failReads.Store(true)
	require.ErrorIs(t, batch.Commit(), errorfs.ErrInjected)
	_, err = ps.ClearVault(ctx, cold)
	failReads.Store(false)
	require.ErrorIs(t, err, errorfs.ErrInjected)
	require.Zero(t, vmStored(t, ps, warm))
	require.EqualValues(t, 1, vmStored(t, ps, cold))

	require.NoError(t, batch.Commit())
	require.EqualValues(t, 1, vmStored(t, ps, warm))
	require.EqualValues(t, 2, vmStored(t, ps, cold))
	require.EqualValues(t, 1, ps.GetVaultCount(ctx, warm))
	require.EqualValues(t, 2, ps.GetVaultCount(ctx, cold))
}

func TestVaultCount_FailedStartupRecountCannotCertifyStaleCounts(t *testing.T) {
	open, failReads := countFaultDB(t)
	ps := NewPebbleStore(open(), PebbleStoreConfig{})
	defer ps.Close()
	ws := ps.VaultPrefix("orchard")
	id := ULID{15: 1}
	seedEndpoints(t, ps, ws, id, ULID{15: 2})
	require.NoError(t, ps.Close())

	db := open()
	require.NoError(t, db.Flush())
	require.NoError(t, db.Delete(keys.EngramKey(ws, id), nil))
	failReads.Store(true)
	recovered := NewPebbleStore(db, PebbleStoreConfig{})
	defer recovered.Close()
	failReads.Store(false)
	require.NoError(t, recovered.InitializeVaults(func() ([]string, error) { return []string{"orchard"}, nil }))
	total, err := recovered.TotalEngramCount(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.True(t, recovered.VaultNameExists("orchard"))
	require.EqualValues(t, 1, recovered.GetVaultCount(t.Context(), ws))
	require.NoError(t, recovered.Close())

	reopened := NewPebbleStore(open(), PebbleStoreConfig{})
	defer reopened.Close()
	require.EqualValues(t, 1, reopened.GetVaultCount(t.Context(), ws))
}
