package engine

import (
	"crypto/sha256"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkflowVaultRetirement(t *testing.T) {
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	const name = "wf-daily"
	for _, action := range []string{"delete", "merge", "rename"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			eng, as, _, cleanup := testEnvWithAuth(t)
			defer cleanup()
			old, _, err := eng.CreateWorkflowVault(ctx, name, "worker", start, expiry)
			require.NoError(t, err)
			switch action {
			case "delete":
				require.NoError(t, eng.DeleteVault(ctx, name))
			case "merge":
				require.NoError(t, eng.RegisterVaultName("target"))
				job, err := eng.StartMerge(ctx, name, "target", true)
				require.NoError(t, err)
				done := waitForJob(t, eng, job.ID, 5*time.Second)
				require.Equal(t, vaultjob.StatusDone, done.GetStatus(), done.GetErr())
			case "rename":
				require.NoError(t, eng.RenameVault(ctx, name, "archive"))
			}
			_, err = as.ValidateCapability(old)
			require.Error(t, err)
			caps, err := as.ListCapabilities(name)
			require.NoError(t, err)
			require.Empty(t, caps)
			if action == "rename" {
				_, _, err := eng.CreateWorkflowVault(ctx, name, "other", start, expiry)
				require.ErrorIs(t, err, auth.ErrWorkflowVaultExists)
				require.NoError(t, eng.DeleteVault(ctx, "archive"))
			}
			fresh, _, err := eng.CreateWorkflowVault(ctx, name, "next", start, expiry)
			require.NoError(t, err)
			_, err = as.ValidateCapability(fresh)
			require.NoError(t, err)
		})
	}
}

func TestRenamedVaultRefusesWritesThroughOriginalName(t *testing.T) {
	eng, _, store, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	const original, current = "wf-original", "archive"
	first, err := eng.Write(ctx, writeReq(original, "first", "original content"))
	require.NoError(t, err)
	eng.waitWriteTimeIdle()
	require.NoError(t, eng.RenameVault(ctx, original, current))
	_, err = eng.Write(ctx, writeReq(original, "second", "wrong owner"))
	require.ErrorIs(t, err, ErrVaultNameCollision)
	_, errs := eng.WriteBatch(ctx, []*mbp.WriteRequest{writeReq(original, "third", "wrong batch owner"), writeReq("other", "valid", "unrelated content")})
	require.ErrorIs(t, errs[0], ErrVaultNameCollision)
	require.NoError(t, errs[1])
	_, err = eng.RememberTree(ctx, &RememberTreeRequest{Vault: original, Root: TreeNodeInput{Concept: "tree", Content: "wrong tree owner"}})
	require.ErrorIs(t, err, ErrVaultNameCollision)
	require.ErrorIs(t, eng.RegisterVaultName(original), ErrVaultNameCollision)
	_, err = eng.StartClone(ctx, "other", original)
	require.ErrorIs(t, err, ErrVaultNameCollision)
	id, err := storage.ParseULID(first.ID)
	require.NoError(t, err)
	_, err = eng.AdjustConfidence(ctx, original, id, -0.1, storage.ULID{}, false, "review", "operator")
	assert.ErrorIs(t, err, ErrVaultNameCollision)
	_, err = eng.ListEngrams(ctx, ListEngramsParams{Vault: original})
	assert.ErrorIs(t, err, ErrVaultNameCollision)
	_, err = eng.Forget(ctx, &mbp.ForgetRequest{Vault: original, ID: first.ID})
	assert.ErrorIs(t, err, ErrVaultNameCollision)
	_, err = eng.GetEngram(ctx, original, id)
	require.ErrorIs(t, err, ErrVaultNameCollision)
	keep, err := eng.GetEngram(ctx, current, id)
	require.NoError(t, err)
	require.Equal(t, "original content", keep.Content)
	require.Equal(t, int64(1), store.GetVaultCount(ctx, store.ResolveVaultPrefix(current)))
	require.NoError(t, eng.RenameVault(ctx, current, original))
	_, err = eng.Write(ctx, writeReq(original, "new", "allowed after renaming back"))
	require.NoError(t, err)
}

func TestWorkflowPublicConfigSurvivesExpiry(t *testing.T) {
	eng, as, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	const name = "wf-managed"
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	_, _, err := eng.CreateWorkflowVault(ctx, name, "worker", start, expiry)
	require.NoError(t, err)
	require.NoError(t, as.SetVaultConfig(auth.VaultConfig{Name: name, Public: true}))
	eng.pruneVaults(ctx, []string{name}, expiry.Add(time.Second))
	require.True(t, eng.VaultNameExists(name))
	cfg, err := as.GetVaultConfig(name)
	require.NoError(t, err)
	require.True(t, cfg.Public)
}

func TestVaultDestinationCredentials(t *testing.T) {
	eng, as, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	const target = "wf-existing"
	key, _, err := as.GenerateAPIKey(target, "operator", auth.ModeFull, nil)
	require.NoError(t, err)
	require.NoError(t, eng.RegisterVaultName("source"))
	require.ErrorIs(t, eng.RenameVault(ctx, "source", target), ErrVaultNameCollision)
	_, err = eng.StartClone(ctx, "source", target)
	require.ErrorIs(t, err, ErrVaultNameCollision)
	_, err = eng.StartImport(ctx, target, "", 0, false, strings.NewReader(""))
	require.ErrorIs(t, err, ErrVaultNameCollision)
	_, err = as.ValidateAPIKey(key)
	require.NoError(t, err)
	require.True(t, eng.VaultNameExists("source"))
	require.False(t, eng.VaultNameExists(target))
}

func TestWorkflowPendingWrite(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			const name = "wf-pending"
			ctx := t.Context()
			eng, as, ps, cleanup := testEnvWithAuth(t)
			defer cleanup()
			start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
			expiry := start.Add(time.Hour)
			token, _, err := eng.CreateWorkflowVault(ctx, name, "worker", start, expiry)
			require.NoError(t, err)
			after := expiry.Add(time.Second)
			req := writeReq(name, "pending", "protected memory")
			req.IdempotentID = "request"
			req.UpsertMode = batch
			var release func()
			if batch {
				lock := eng.upsertKeyLock(ps.ResolveVaultPrefix(name), sha256.Sum256([]byte(req.IdempotentID)))
				lock.Lock()
				release = lock.Unlock
			} else {
				release = eng.operationLocks.Lock(req.IdempotentID)
			}
			done := make(chan error, 1)
			go func() {
				if batch {
					_, errs := eng.WriteBatch(ctx, []*mbp.WriteRequest{req})
					done <- errs[0]
					return
				}
				_, err := eng.Write(ctx, req)
				done <- err
			}()
			active := assert.Eventually(t, func() bool { return eng.ActivityTracker().IdleSince(ps.ResolveVaultPrefix(name)) < time.Minute }, 5*time.Second, time.Millisecond)
			if active {
				other := make(chan error, 1)
				go func() {
					_, err := eng.Write(ctx, writeReq("unrelated", "other", "independent write"))
					other <- err
				}()
				select {
				case err := <-other:
					assert.NoError(t, err)
				case <-time.After(5 * time.Second):
					release()
					<-done
					<-other
					t.Fatal("independent write stalled")
				}
				eng.pruneVaults(ctx, []string{name}, after)
				assert.True(t, eng.VaultNameExists(name), "pruned during an admitted write")
				assert.Error(t, eng.RenameVault(ctx, name, "busy"))
				assert.Error(t, eng.DeleteVault(ctx, name))
				_, _, err := eng.CreateWorkflowVault(ctx, name, "another", after, after.Add(time.Hour))
				assert.ErrorIs(t, err, auth.ErrWorkflowVaultExists, "another caller took the name mid-write")
			}
			release()
			require.NoError(t, <-done)
			_, err = as.ValidateCapability(token)
			assert.NoError(t, err)
			require.Equal(t, int64(1), ps.GetVaultCount(ctx, ps.ResolveVaultPrefix(name)))
		})
	}
}

func TestFailedImportPreservesAdoptedVault(t *testing.T) {
	for _, action := range []string{"write", "configure"} {
		t.Run(action, func(t *testing.T) {
			eng, as, _, cleanup := testEnvWithAuth(t)
			defer cleanup()
			ctx := t.Context()
			const name = "wf-incoming"
			reader, writer := io.Pipe()
			defer writer.Close()
			job, err := eng.StartImport(ctx, name, "", 0, false, reader)
			require.NoError(t, err)
			if action == "write" {
				_, err = eng.Write(ctx, writeReq(name, "keep", "accepted during import"))
			} else {
				err = as.SetVaultConfig(auth.VaultConfig{Name: name, Public: true})
			}
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			failed := waitForJob(t, eng, job.ID, 5*time.Second)
			require.Equal(t, vaultjob.StatusError, failed.GetStatus())
			require.True(t, eng.VaultNameExists(name))
		})
	}
}

func TestWorkflowReclamationDoesNotBlockUnrelatedVaults(t *testing.T) {
	eng, as, store, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	const name = "wf-clearing"
	_, _, err := eng.CreateWorkflowVault(ctx, name, "worker", start, expiry)
	require.NoError(t, err)

	waiting, resume := make(chan struct{}), make(chan struct{})
	var calls sync.WaitGroup
	defer calls.Wait()
	defer close(resume)
	calls.Go(func() {
		reclaimed, err := as.ReclaimWorkflowVault(store, name, expiry.Add(time.Second), func() (func(), error) {
			close(waiting)
			<-resume
			return func() {}, nil
		})
		assert.NoError(t, err)
		assert.True(t, reclaimed)
	})
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("reclamation did not reach the processor")
	}

	result := make(chan error, 1)
	calls.Go(func() {
		_, _, err := eng.CreateWorkflowVault(ctx, "wf-other", "worker", start, expiry)
		result <- err
	})
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("another vault waited on the blocked processor")
	}
}

type exportWriterFunc func([]byte) (int, error)

func (write exportWriterFunc) Write(p []byte) (int, error) {
	return write(p)
}

func TestExportProtectsWorkflowUntilLastWrite(t *testing.T) {
	eng, _, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	const name = "wf-export"
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	_, _, err := eng.CreateWorkflowVault(ctx, name, "export", start, expiry)
	require.NoError(t, err)

	var writes int
	_, err = eng.ExportVault(ctx, name, "", 0, false, exportWriterFunc(func(data []byte) (int, error) {
		writes++
		eng.pruneVaults(ctx, []string{name}, expiry.Add(time.Second))
		require.True(t, eng.VaultNameExists(name))
		require.ErrorIs(t, eng.DeleteVault(ctx, name), auth.ErrVaultBusy)
		return len(data), nil
	}))
	require.NoError(t, err)
	require.Positive(t, writes)
	eng.pruneVaults(ctx, []string{name}, expiry.Add(time.Second))
	require.False(t, eng.VaultNameExists(name))
}

func TestDeletingMergeIncludesPendingSourceWrite(t *testing.T) {
	eng, as, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	const source, target = "manifest", "archive"
	require.NoError(t, eng.RegisterVaultName(source))
	require.NoError(t, eng.RegisterVaultName(target))

	var job *vaultjob.Job
	func() {
		release, err := as.BeginVaultUse(source)
		require.NoError(t, err)
		defer release()
		job, err = eng.StartMerge(ctx, source, target, true)
		require.NoError(t, err)
		require.Never(t, func() bool { return job.GetStatus() != vaultjob.StatusRunning }, 50*time.Millisecond, time.Millisecond)
		require.ErrorIs(t, eng.ClearVault(ctx, target), ErrVaultJobActive)
		_, err = eng.StartReembedVault(ctx, target, "different")
		require.ErrorIs(t, err, ErrVaultJobActive)
		_, err = eng.ReindexFTSVault(ctx, target)
		require.ErrorIs(t, err, ErrVaultJobActive)
		_, err = eng.StartMerge(ctx, source, target, false)
		require.ErrorIs(t, err, ErrVaultJobActive)
		_, err = eng.Write(ctx, writeReq(source, "last entry", "cargo at pier nine"))
		require.NoError(t, err)
	}()

	done := waitForJob(t, eng, job.ID, 5*time.Second)
	require.Equal(t, vaultjob.StatusDone, done.GetStatus(), done.GetErr())
	require.False(t, eng.VaultNameExists(source))
	records, err := eng.ListEngrams(ctx, ListEngramsParams{Vault: target})
	require.NoError(t, err)
	require.Len(t, records.Engrams, 1)
	require.Equal(t, "cargo at pier nine", records.Engrams[0].Content)
	require.NoError(t, eng.RegisterVaultName(source))
}

func TestDeletingMergeLosesLeadershipWhileWaiting(t *testing.T) {
	e, as, _, cleanup := testEnvWithAuth(t)
	defer cleanup()
	ctx := t.Context()
	_, err := e.Write(ctx, writeReq("source", "bridge", "timber"))
	require.NoError(t, err)
	require.NoError(t, e.RegisterVaultName("target"))
	e.WaitWriteTimeIdle()
	var demoted atomic.Bool
	e.SetWriteGate(func() error {
		if demoted.Load() {
			return ErrNotLeader
		}
		return nil
	})
	release, err := as.BeginVaultUse("source")
	require.NoError(t, err)
	job, err := e.StartMerge(ctx, "source", "target", true)
	demoted.Store(true)
	release()
	require.NoError(t, err)
	job = waitForJob(t, e, job.ID, 5*time.Second)
	require.Equal(t, vaultjob.StatusError, job.GetStatus())
	require.EqualValues(t, 1, e.store.GetVaultCount(ctx, e.store.VaultPrefix("source")))
	require.Zero(t, e.store.GetVaultCount(ctx, e.store.VaultPrefix("target")))
}
