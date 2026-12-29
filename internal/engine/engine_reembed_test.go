package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/writetwin"
	"github.com/stretchr/testify/require"
)

// TestStartReembedVault_VaultNotFound verifies that StartReembedVault with a
// vault that does not exist returns an error wrapping ErrVaultNotFound.
func TestStartReembedVault_VaultNotFound(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	_, err := eng.StartReembedVault(ctx, "does-not-exist", "test-model")
	if err == nil {
		t.Fatal("expected error for nonexistent vault, got nil")
	}
	if !errors.Is(err, ErrVaultNotFound) {
		t.Errorf("expected error to wrap ErrVaultNotFound, got: %v", err)
	}
}

func TestStartReembedVault_Success(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	const vault = "reembed-success"
	ws := eng.store.ResolveVaultPrefix(vault)
	ids := make([]storage.ULID, 3)
	for i := range ids {
		resp, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault: vault, Concept: "concept", Content: fmt.Sprintf("record %d", i),
		})
		require.NoError(t, err)
		ids[i], err = storage.ParseULID(resp.ID)
		require.NoError(t, err)
		require.NoError(t, eng.store.SetDigestFlag(ctx, ws, ids[i], plugin.DigestEmbed))
	}
	setTestModel(t, eng.store.(*v2bridge.Store), vault, "original", 384)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := eng.StartReembedVault(canceled, vault, "next")
	require.ErrorIs(t, err, context.Canceled)
	model, err := eng.store.GetEmbedModel(ws)
	require.NoError(t, err)
	require.Equal(t, "original", model)

	job, err := eng.StartReembedVault(ctx, vault, "next")
	require.NoError(t, err)
	require.NotEmpty(t, job.ID)
	snapshot := waitForJob(t, eng, job.ID, 5*time.Second).Snapshot()
	require.Equal(t, string(vaultjob.StatusDone), snapshot.Status, snapshot.Error)
	require.Equal(t, int64(len(ids)), snapshot.CopyTotal)
	require.Equal(t, snapshot.CopyTotal, snapshot.CopyCurrent)
	model, err = eng.store.GetEmbedModel(ws)
	require.NoError(t, err)
	require.Empty(t, model)
	for _, id := range ids {
		flags, err := eng.store.GetDigestFlags(ctx, ws, id)
		require.NoError(t, err)
		require.Zero(t, flags&plugin.DigestEmbed)
	}
}

type pausedEmbedder struct {
	batchJitterPlugin
	started, resume chan struct{}
	first           atomic.Bool
}

func (p *pausedEmbedder) Embed(ctx context.Context, texts []string) ([]float32, error) {
	vector := twinUnit(20)
	if !p.first.Swap(true) {
		close(p.started)
		select {
		case <-p.resume:
			vector = twinUnit(10)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out := make([]float32, 0, len(texts)*len(vector))
	for range texts {
		out = append(out, vector...)
	}
	return out, nil
}

func TestStartReembedVault_ReplacesInFlightEmbedding(t *testing.T) {
	env := newTwinEnv(t, writetwin.Shadow, "bge-small-en-v1.5")
	ctx := t.Context()
	const vault = "reset"
	ws := env.store.ResolveVaultPrefix(vault)
	id := env.write(vault, "crossing", "bridge")
	env.eng.WaitWriteTimeIdle()
	provider := &pausedEmbedder{started: make(chan struct{}), resume: make(chan struct{})}
	proc := plugin.NewRetroactiveProcessor(plugin.NewStoreAdapter(env.store, env.reg), provider, plugin.DigestEmbed)
	env.eng.SetRetroactiveProcessors(proc)
	env.eng.SetOnWrite(proc.Notify)
	proc.Start(ctx)
	defer proc.Stop()
	resume := sync.OnceFunc(func() { close(provider.resume) })
	defer resume()
	select {
	case <-provider.started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not request the original embedding")
	}

	job, err := env.eng.StartReembedVault(ctx, vault, "next")
	require.NoError(t, err)
	_, err = env.eng.StartReembedVault(ctx, vault, "next")
	require.ErrorIs(t, err, auth.ErrVaultBusy)
	resume()
	waitForJob(t, env.eng, job.ID, 5*time.Second)
	require.Equal(t, vaultjob.StatusDone, job.GetStatus(), job.GetErr())
	var hitScore float64
	require.Eventually(t, func() bool {
		flags, err := env.store.GetDigestFlags(ctx, ws, id)
		if err != nil || flags&plugin.DigestEmbed == 0 {
			return false
		}
		hits, err := env.reg.Search(ctx, ws, twinUnit(20), 1)
		if err != nil || len(hits) != 1 {
			return false
		}
		hitScore = hits[0].Score
		return true
	}, 5*time.Second, 5*time.Millisecond)
	require.Greater(t, hitScore, 0.9999)
}

func TestReembedReleasesVaultBeforePublishingCompletion(t *testing.T) {
	e, _ := openV2SpaceEngine(t, t.TempDir(), "orchard", &spaceClient{dim: 2}, new(spaceClock), true)
	const name = "library"
	ws := e.store.ResolveVaultPrefix(name)
	unlock, err := e.lockVaultForJob(name)
	require.NoError(t, err)
	require.NoError(t, e.store.WriteVaultName(ws, name))
	job, err := e.jobManager.Create("reembed", name, name)
	require.NoError(t, err)
	var status vaultjob.Status
	e.runReembed(job, ws, func() { status = job.GetStatus(); unlock() })
	require.Equal(t, vaultjob.StatusRunning, status)
	require.Equal(t, vaultjob.StatusDone, job.GetStatus(), job.GetErr())
}

func setTestModel(t *testing.T, store *v2bridge.Store, vault, model string, width int) {
	t.Helper()
	ws := store.VaultPrefix(vault)
	require.NoError(t, store.WriteVaultName(ws, vault))
	spec := codec.SpaceSpec{Provider: "local", Model: model, Dim: uint16(width)}
	_, err := store.RegisterSpace(t.Context(), ws, spec)
	require.NoError(t, err)
	require.NoError(t, store.SetActiveSpacePtr(t.Context(), ws, codec.ActiveSpacePtr{ServingSpaceID: spec.SpaceID(), HasServing: true, Epoch: 1}, 0))
}
