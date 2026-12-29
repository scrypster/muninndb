package engine

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/provider"
	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spaceClock struct{ seconds atomic.Int64 }

func (c *spaceClock) Now() time.Time { return time.Unix(1800000000+c.seconds.Load(), 0) }

type spaceClient struct {
	manager   *provider.Manager
	query     chan struct{}
	dimension func() int
	bundled   bool
	prior     chan struct{}
	dim       int
	calls     atomic.Int64
	block     chan struct{}
	failEmbed bool
	started   chan struct{}
	once      sync.Once
}

func (c *spaceClient) ProviderManager() *provider.Manager { return c.manager }
func (c *spaceClient) Tokenize(t string) []string         { return strings.Fields(t) }
func (c *spaceClient) Embed(ctx context.Context, texts []string) ([]float32, error) {
	if len(texts) == 160 {
		c.calls.Add(1)
		if c.query != nil {
			c.once.Do(func() { close(c.started) })
			select {
			case <-c.query:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	out := make([]float32, len(texts)*c.dim)
	for i := range texts {
		if len(texts) == 160 {
			if i%2 == 0 {
				out[i*c.dim], out[(i+1)*c.dim-1] = 3, 4
			} else {
				out[i*c.dim], out[(i+1)*c.dim-1] = 4, 3
			}
		} else {
			if c.block != nil && strings.HasPrefix(texts[i], "orchard ") {
				c.once.Do(func() { close(c.started) })
				select {
				case <-c.block:
					if c.failEmbed {
						return nil, fmt.Errorf("passage failed")
					}
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			out[(i+1)*c.dim-1] = 1
		}
	}
	return out, nil
}

type passageClient struct{ *spaceClient }

func (p passageClient) Embed(ctx context.Context, texts []string) ([]float32, error) {
	if len(texts) != 160 {
		return p.spaceClient.Embed(ctx, texts)
	}
	p.calls.Add(1)
	if p.prior != nil {
		p.once.Do(func() { close(p.started) })
		select {
		case <-p.prior:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out := make([]float32, len(texts)*p.dim)
	for i := range texts {
		out[(i+1)*p.dim-1] = 2
	}
	return out, nil
}

func openLegacySpaceEngine(t *testing.T, dir, model string, c *spaceClient, clock *spaceClock, off bool) (*Engine, func()) {
	t.Helper()
	db, err := storage.OpenPebble(dir, nil)
	require.NoError(t, err)
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 128})
	index := fts.New(db)
	reg := hnsw.NewRegistry(db)
	spec := spaces.SpaceSpec{Provider: "test", EndpointID: "test", Model: model, Dim: c.dim, Revision: "1", Truncation: "256", Pooling: "cls", Quantization: "float32", Normalization: "l2"}
	e := NewEngine(EngineConfig{Store: store, AuthStore: auth.NewStore(db), FTSIndex: index, HNSWRegistry: reg, Embedder: c, ActivationEngine: activation.New(store, activation.NewFTSAdapter(index), activation.NewHNSWAdapter(reg), c), Spaces: &SpaceConfig{DB: db, Clock: clock, Bundled: c.bundled, Dimension: c.dimension, Spec: spec, Passage: passageClient{c}, CalibrationDisabled: off}})
	closeEngine := sync.OnceFunc(func() { e.Stop(); require.NoError(t, store.Close()) })
	t.Cleanup(closeEngine)
	return e, closeEngine
}

func spaceWait(t *testing.T, e *Engine, match func(SpaceStatus) bool) SpaceStatus {
	t.Helper()
	var status SpaceStatus
	require.Eventually(t, func() bool {
		var err error
		status, err = e.VaultSpaceStatus(t.Context(), "library")
		return err == nil && match(status)
	}, 5*time.Second, 5*time.Millisecond)
	return status
}

func openV2SpaceEngine(t *testing.T, dir, model string, c *spaceClient, clock *spaceClock, off bool) (*Engine, func()) {
	t.Helper()
	wall := policy.NewManualClock(clock.Now().UnixNano())
	budget := hnsw.NewMemoryBudget(64 << 20)
	runtime, err := rt.Open(t.Context(), rt.Config{Storage: v2.Options{Path: dir, FS: vfs.Default, Clock: wall}, GraphBudget: budget})
	require.NoError(t, err)
	store := v2bridge.New(runtime, wall)
	index := fts.NewV2Index(store)
	reg := hnsw.NewV2Registry(store, budget)
	spec := spaces.SpaceSpec{Provider: "test", EndpointID: "test", Model: model, Dim: c.dim, Revision: "1", Truncation: "256", Pooling: "cls", Quantization: "float32", Normalization: "l2"}
	cfg := EngineConfig{
		Store: store, AuthStore: auth.NewV2Store(runtime, wall), FTSIndex: index, HNSWRegistry: reg, Embedder: c,
		ActivationEngine: activation.New(store, activation.NewFTSAdapter(index), activation.NewHNSWAdapter(reg), c),
	}
	if model != "" {
		cfg.Spaces = &SpaceConfig{Clock: clock, Bundled: c.bundled, Dimension: c.dimension, Spec: spec, Passage: passageClient{c}, CalibrationDisabled: off}
	}
	e := NewEngine(cfg)
	stop := sync.OnceFunc(func() { e.Stop(); require.NoError(t, store.Close()) })
	t.Cleanup(stop)
	return e, stop
}

func TestLiveSpaceCalibrationAndRollback(t *testing.T) {
	t.Run("legacy", func(t *testing.T) { testSpaceRollback(t, openLegacySpaceEngine) })
	t.Run("v2", func(t *testing.T) { testSpaceRollback(t, openV2SpaceEngine) })
}

type spaceOpener func(*testing.T, string, string, *spaceClient, *spaceClock, bool) (*Engine, func())

func testSpaceRollback(t *testing.T, openSpaceEngine spaceOpener) {
	dir := t.TempDir()
	clock := new(spaceClock)
	first := &spaceClient{dim: 2}
	e, stop := openSpaceEngine(t, dir, "custom", first, clock, false)
	ctx := t.Context()
	require.NoError(t, e.RegisterVaultName("library"))
	spaceWait(t, e, func(s SpaceStatus) bool { return s.Basis == "model_corpus_prior" })
	for i := range 63 {
		_, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: fmt.Sprintf("pear tree %d", i), Embedding: []float32{0, 1}})
		require.NoError(t, err)
	}
	e.WaitWriteTimeIdle()
	status, err := e.VaultSpaceStatus(ctx, "library")
	require.NoError(t, err)
	require.Equal(t, "model_corpus_prior", status.Basis)
	_, err = e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "pear tree 63", Embedding: []float32{0, 1}})
	require.NoError(t, err)
	spaceWait(t, e, func(s SpaceStatus) bool { return s.Basis == "vault_calibrated" })
	require.Equal(t, int64(2), first.calls.Load())
	stop()
	second := &spaceClient{dim: 3, block: make(chan struct{}), started: make(chan struct{})}
	e, stop = openSpaceEngine(t, dir, "custom-next", second, clock, false)
	select {
	case <-second.started:
	case <-time.After(5 * time.Second):
		t.Fatal("shadow did not start")
	}
	status, err = e.VaultSpaceStatus(ctx, "library")
	require.NoError(t, err)
	require.Equal(t, 2, status.Active.RawDim)
	require.Equal(t, 3, status.Shadow.RawDim)
	_, err = e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "quince blossom"})
	require.NoError(t, err)
	e.WaitWriteTimeIdle()
	req := &mbp.ActivateRequest{Vault: "library", Context: []string{"quince blossom"}, ReadOnly: true, IncludeWeak: true}
	res, err := e.Activate(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "space_reembedding", res.SemanticDegradedReason)
	require.NotEmpty(t, res.Activations)
	require.Equal(t, "quince blossom", res.Activations[0].Content)
	require.Equal(t, "semantic_degraded", res.Activations[0].RelevanceBandBasis)
	close(second.block)
	status = spaceWait(t, e, func(s SpaceStatus) bool { return s.RollbackEligible && s.Basis == "vault_calibrated" })
	require.Equal(t, 3, status.Active.RawDim)
	require.Equal(t, 65, e.hnswRegistry.VaultVectors(e.store.ResolveVaultPrefix("library")))
	require.True(t, status.RollbackUntil.Equal(clock.Now().Add(24*time.Hour)))
	res, err = e.Activate(ctx, req)
	require.NoError(t, err)
	require.False(t, res.SemanticDegraded)
	require.NotEmpty(t, res.Activations)
	require.Equal(t, "quince blossom", res.Activations[0].Content)
	_, err = e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "lime blossom", Embedding: []float32{0, 0, 1}})
	require.NoError(t, err)
	stop()
	e, stop = openSpaceEngine(t, dir, "custom-next", &spaceClient{dim: 3}, clock, false)
	spaceWait(t, e, func(s SpaceStatus) bool {
		return s.RollbackEligible && !e.semantic.vault(e.store.ResolveVaultPrefix("library")).running.Load()
	})
	status, err = e.RollbackVaultSpace(ctx, "library")
	require.NoError(t, err)
	require.Equal(t, 2, status.Active.RawDim)
	require.Equal(t, 2, e.GetVaultEmbedDim(ctx, "library"))
	require.Equal(t, "vault_calibrated", status.Basis)
	stop()
	e, _ = openSpaceEngine(t, dir, "custom", &spaceClient{dim: 2}, clock, false)
	require.Eventually(t, func() bool {
		ws := e.store.ResolveVaultPrefix("library")
		return !e.semantic.vault(ws).running.Load() && e.hnswRegistry.VaultVectors(ws) == 66
	}, 5*time.Second, 5*time.Millisecond)
	clock.seconds.Add(86400)
	_, err = e.RollbackVaultSpace(ctx, "library")
	require.ErrorIs(t, err, spaces.ErrNoRollback)
	if bridge, ok := e.store.(*v2bridge.Store); ok {
		ws := bridge.ResolveVaultPrefix("library")
		ptr, _, err := bridge.ActiveSpacePtr(ctx, ws)
		require.NoError(t, err)
		require.True(t, ptr.HasPrevious)
		manifest, err := bridge.LoadManifest(ws)
		require.NoError(t, err)
		_, err = bridge.Submit(ctx, ws, v2.PrepareReclaimSpace(manifest.State.Active.ID))
		require.ErrorIs(t, err, v2.ErrConflict)
		_, found, err := bridge.CalibrationSnapshot(ctx, ws, ptr.PreviousSpaceID)
		require.NoError(t, err)
		require.True(t, found)
		require.NoError(t, e.semantic.reconcile(ctx, "library", ws, nil))
		_, found, err = bridge.CalibrationSnapshot(ctx, ws, ptr.PreviousSpaceID)
		require.NoError(t, err)
		require.False(t, found)
		view, err := bridge.Pin(ctx, ws)
		require.NoError(t, err)
		defer view.Close()
		deltas, err := view.Vectors().ListChangedDeltas(ptr.PreviousSpaceID)
		require.NoError(t, err)
		require.Empty(t, deltas)
		deltas, err = view.Vectors().ListChangedDeltas(ptr.ServingSpaceID)
		require.NoError(t, err)
		require.Len(t, deltas, 66)
		_, found, err = view.Vectors().GetVector(ptr.PreviousSpaceID, deltas[0].ID)
		require.NoError(t, err)
		require.False(t, found)
	}
}

func TestLiveCalibrationOptOut(t *testing.T) {
	c := &spaceClient{dim: 2}
	e, _ := openV2SpaceEngine(t, t.TempDir(), "unlisted", c, new(spaceClock), true)
	_, err := e.Write(t.Context(), &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "blossom", Embedding: []float32{0, 1}})
	require.NoError(t, err)
	e.WaitWriteTimeIdle()
	spaceWait(t, e, func(s SpaceStatus) bool { return s.Calibration == "disabled" })
	for range 200 {
		res, err := e.Activate(t.Context(), &mbp.ActivateRequest{Vault: "library", Context: []string{"blossom"}, ReadOnly: true})
		require.NoError(t, err)
		require.NotEmpty(t, res.Activations)
		require.Equal(t, "uncalibrated", res.Activations[0].RelevanceBand)
		require.Equal(t, "calibration_disabled", res.Activations[0].RelevanceBandBasis)
	}
	require.Zero(t, c.calls.Load())
}

func TestLiveCalibrationLatePrior(t *testing.T) {
	client := &spaceClient{dim: 2, prior: make(chan struct{}), started: make(chan struct{})}
	e, _ := openV2SpaceEngine(t, t.TempDir(), "unlisted", client, new(spaceClock), false)
	ctx := t.Context()
	write := func(i int) {
		_, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: fmt.Sprintf("quince blossom %d", i), Embedding: []float32{0, 1}})
		require.NoError(t, err)
	}
	for i := range 63 {
		write(i)
	}
	e.WaitWriteTimeIdle()
	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("prior did not start")
	}
	res, err := e.Activate(ctx, &mbp.ActivateRequest{Vault: "library", Context: []string{"quince"}, ReadOnly: true})
	require.NoError(t, err)
	require.NotEmpty(t, res.Activations)
	require.Equal(t, "calibration_pending", res.Activations[0].RelevanceBandBasis)
	write(63)
	spaceWait(t, e, func(s SpaceStatus) bool { return s.Basis == "vault_calibrated" })
	close(client.prior)
	v := e.semantic.vault(e.store.ResolveVaultPrefix("library"))
	require.Eventually(t, func() bool {
		idle := true
		v.probes.Range(func(_, _ any) bool { idle = false; return false })
		return idle
	}, 5*time.Second, 5*time.Millisecond)
	status, err := e.VaultSpaceStatus(ctx, "library")
	require.NoError(t, err)
	require.Equal(t, "vault_calibrated", status.Basis)
	require.Equal(t, int64(2), client.calls.Load())
}

func TestLiveSpaceOperatorRefresh(t *testing.T) {
	client := &spaceClient{dim: 2, block: make(chan struct{}), started: make(chan struct{})}
	e, _ := openV2SpaceEngine(t, t.TempDir(), "custom", client, new(spaceClock), false)
	ctx := t.Context()
	require.NoError(t, e.RegisterVaultName("library"))
	initial := spaceWait(t, e, func(s SpaceStatus) bool { return s.Basis == "model_corpus_prior" })
	caller, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "apricot blossom", Embedding: []float32{1, 0}})
	require.NoError(t, err)
	_, err = e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "quince blossom"})
	require.NoError(t, err)
	e.WaitWriteTimeIdle()
	ws := e.store.ResolveVaultPrefix("library")
	require.Eventually(t, func() bool { return !e.semantic.vault(ws).running.Load() }, 5*time.Second, 5*time.Millisecond)
	_, err = e.StartReembedVault(ctx, "library", "different")
	require.ErrorIs(t, err, ErrInvalidArgument)
	job, err := e.StartReembedVault(ctx, "library", "custom")
	require.NoError(t, err)
	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not start")
	}
	status, err := e.VaultSpaceStatus(ctx, "library")
	require.NoError(t, err)
	require.Equal(t, initial.Active, status.Active)
	require.NotNil(t, status.Shadow)
	require.Equal(t, 1, status.Completed)
	res, err := e.Activate(ctx, &mbp.ActivateRequest{Vault: "library", Context: []string{"apricot"}, ReadOnly: true, IncludeWeak: true})
	require.NoError(t, err)
	require.False(t, res.SemanticDegraded)
	require.NotEmpty(t, res.Activations)
	require.Equal(t, caller.ID, res.Activations[0].ID)
	close(client.block)
	snapshot := waitForJob(t, e, job.ID, 5*time.Second).Snapshot()
	require.Empty(t, snapshot.Error)
	status, err = e.VaultSpaceStatus(ctx, "library")
	require.NoError(t, err)
	require.Equal(t, initial.Active, status.Previous)
	require.Equal(t, 2, e.hnswRegistry.VaultVectors(ws))
	id, err := storage.ParseULID(caller.ID)
	require.NoError(t, err)
	vec, err := e.store.GetEmbedding(ctx, ws, id)
	require.NoError(t, err)
	require.InDeltaSlice(t, []float32{1, 0}, vec, 0.01)
}

func TestLiveSpaceInvalidCaller(t *testing.T) {
	e, _ := openLegacySpaceEngine(t, t.TempDir(), "custom", &spaceClient{dim: 2}, new(spaceClock), true)
	ctx := t.Context()
	ws := e.store.ResolveVaultPrefix("library")
	for i, vec := range [][]float32{{0, 0}, {float32(math.NaN()), 1}, {float32(math.Inf(1)), 1}, {float32(math.Inf(-1)), 1}} {
		_, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: fmt.Sprintf("fruit %d", i), Embedding: vec})
		assert.ErrorIs(t, err, ErrInvalidRequest)
	}
	e.WaitWriteTimeIdle()
	for _, prefix := range [][]byte{keys.HNSWNodeKey(ws, storage.ULID{}, 0xff)[:9], keys.CallerEmbeddingKey(ws, storage.ULID{})[:10]} {
		it, err := e.semantic.persistence.prefix(prefix)
		require.NoError(t, err)
		assert.False(t, it.First(), "unexpected row under %x", prefix)
		require.NoError(t, it.Close())
	}
	assert.Zero(t, e.store.GetVaultCount(ctx, ws))
	_, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "pear", Embedding: []float32{1, 0}})
	require.NoError(t, err)
	e.WaitWriteTimeIdle()
	spaceWait(t, e, func(s SpaceStatus) bool { return !e.semantic.vault(ws).running.Load() })
	job, err := e.StartReembedVault(ctx, "library", "custom")
	require.NoError(t, err)
	require.Empty(t, waitForJob(t, e, job.ID, 5*time.Second).Snapshot().Error)
	status, err := e.RollbackVaultSpace(ctx, "library")
	require.NoError(t, err)
	require.NotNil(t, status.Active)
}

func TestLiveSpaceRejectedWrite(t *testing.T) {
	for name, open := range map[string]spaceOpener{"legacy": openLegacySpaceEngine, "v2": openV2SpaceEngine} {
		t.Run(name, func(t *testing.T) {
			e, _ := open(t, t.TempDir(), "custom", &spaceClient{dim: 2}, new(spaceClock), true)
			testRejectedSpaceWrite(t, e)
		})
	}
}

func testRejectedSpaceWrite(t *testing.T, e *Engine) {
	ctx := t.Context()
	_, err := e.Write(ctx, &mbp.WriteRequest{Vault: "ghost-dim", Concept: "orchard", Content: "pear", Embedding: []float32{1, 0, 0}})
	require.ErrorIs(t, err, ErrInvalidRequest)
	req := supersedingReq(viaRelationships, "orchard", "peach", storage.NewULID().String())
	req.Vault = "ghost-sup"
	_, err = e.Write(ctx, req)
	require.Error(t, err)
	for _, name := range []string{"ghost-dim", "ghost-sup"} {
		assert.False(t, e.VaultNameExists(name))
		ws := e.store.ResolveVaultPrefix(name)
		if bridge, ok := e.store.(*v2bridge.Store); ok {
			_, found, err := bridge.ActiveSpacePtr(ctx, ws)
			require.NoError(t, err)
			assert.False(t, found)
		} else {
			raw, err := e.semantic.persistence.get(keys.SpaceManifestKey(ws))
			require.NoError(t, err)
			assert.Nil(t, raw)
		}
	}
	require.NoError(t, e.RegisterVaultName("src"))
	job, err := e.StartClone(ctx, "src", "ghost-dim")
	require.NoError(t, err)
	require.Empty(t, waitForJob(t, e, job.ID, 5*time.Second).Snapshot().Error)
}

func TestLiveSpaceTree(t *testing.T) {
	e, _ := openV2SpaceEngine(t, t.TempDir(), "custom", &spaceClient{dim: 2}, new(spaceClock), true)
	ctx := t.Context()
	root, err := e.RememberTree(ctx, &RememberTreeRequest{Vault: "library", Root: TreeNodeInput{Concept: "orchard", Content: "pear"}})
	require.NoError(t, err)
	status, err := e.VaultSpaceStatus(ctx, "library")
	require.NoError(t, err)
	assert.NotNil(t, status.Active)
	_, err = e.AddChild(ctx, "library", root.RootID, &AddChildInput{Concept: "tree", Content: "blossom", Embedding: []float32{0, 1}})
	require.NoError(t, err)
	ws := e.store.ResolveVaultPrefix("library")
	status = spaceWait(t, e, func(s SpaceStatus) bool { return !e.semantic.vault(ws).running.Load() })
	require.NotNil(t, status.Active)
	require.False(t, status.Legacy)
}

func TestLiveSpaceLegacyMerge(t *testing.T) {
	e, _ := openLegacySpaceEngine(t, t.TempDir(), "custom", &spaceClient{dim: 2}, new(spaceClock), true)
	ctx := t.Context()
	require.NoError(t, e.RegisterVaultName("library"))
	src, dst := e.store.ResolveVaultPrefix("legacy"), e.store.ResolveVaultPrefix("library")
	_, err := e.store.WriteEngram(ctx, src, &storage.Engram{Concept: "orchard", Content: "pear", Embedding: []float32{1, 0}})
	require.NoError(t, err)
	n, err := e.store.MergeVaultData(ctx, src, dst, nil)
	require.ErrorContains(t, err, "unattributed source embeddings")
	require.Zero(t, n)
	require.Zero(t, e.store.GetVaultCount(ctx, dst))
}

func TestLiveSpaceFirstWrite(t *testing.T) {
	for name, open := range map[string]spaceOpener{"legacy": openLegacySpaceEngine, "v2": openV2SpaceEngine} {
		t.Run(name, func(t *testing.T) {
			e, _ := open(t, t.TempDir(), "custom", &spaceClient{dim: 2}, new(spaceClock), true)
			testFirstSpaceWrite(t, e)
		})
	}
}

func testFirstSpaceWrite(t *testing.T, e *Engine) {
	_, err := e.Write(t.Context(), &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "apricot", Embedding: []float32{1, 0}})
	require.NoError(t, err)
	status, err := e.VaultSpaceStatus(t.Context(), "library")
	require.NoError(t, err)
	require.NotNil(t, status.Active)
	require.False(t, status.Legacy)
	status = spaceWait(t, e, func(s SpaceStatus) bool {
		return !e.semantic.vault(e.store.ResolveVaultPrefix("library")).running.Load()
	})
	require.False(t, status.Legacy)
	require.Nil(t, status.Previous)
}

func TestLiveSpaceHistory(t *testing.T) {
	dir := t.TempDir()
	clock := new(spaceClock)
	ctx := t.Context()
	e, stop := openV2SpaceEngine(t, dir, "a", &spaceClient{dim: 2}, clock, true)
	require.NoError(t, e.RegisterVaultName("library"))
	spaceWait(t, e, func(s SpaceStatus) bool { return s.Active != nil })
	r, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "pears", Embedding: []float32{0, 1}})
	require.NoError(t, err)
	id, err := storage.ParseULID(r.ID)
	require.NoError(t, err)
	_, err = e.Evolve(ctx, "library", r.ID, "apples", "harvest", []float32{1, 0}, "")
	require.NoError(t, err)
	stop()
	e, stop = openV2SpaceEngine(t, dir, "b", &spaceClient{dim: 3}, clock, true)
	ws := e.store.ResolveVaultPrefix("library")
	spaceWait(t, e, func(s SpaceStatus) bool { return s.RollbackEligible && !e.semantic.vault(ws).running.Load() })
	check := func(dim int) {
		v, err := e.store.GetEmbedding(ctx, ws, id)
		require.NoError(t, err)
		require.Len(t, v, dim)
		retired, err := e.store.RetiredIDs(ctx, ws)
		require.NoError(t, err)
		_, shadows, _, err := e.hnswRegistry.SearchLive(ctx, ws, v, 2, retired.Contains, 2)
		require.NoError(t, err)
		require.Len(t, shadows, 1)
		require.Equal(t, [16]byte(id), shadows[0].ID)
	}
	check(3)
	added, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "garden", Content: "cedar", Embedding: []float32{0, 1, 0}})
	require.NoError(t, err)
	later, err := storage.ParseULID(added.ID)
	require.NoError(t, err)
	_, err = e.Evolve(ctx, "library", added.ID, "maple", "planting", []float32{1, 0, 0}, "")
	require.NoError(t, err)
	e.WaitWriteTimeIdle()
	spaceWait(t, e, func(s SpaceStatus) bool { return !e.semantic.vault(ws).running.Load() })
	_, err = e.RollbackVaultSpace(ctx, "library")
	require.NoError(t, err)
	check(2)
	stop()
	e, _ = openV2SpaceEngine(t, dir, "a", &spaceClient{dim: 2}, clock, true)
	require.Eventually(t, func() bool {
		v, err := e.store.GetEmbedding(ctx, ws, later)
		return err == nil && len(v) == 2 && !e.semantic.vault(ws).running.Load()
	}, 5*time.Second, 5*time.Millisecond)
}

func TestLiveSpaceLifecycle(t *testing.T) {
	e, _ := openV2SpaceEngine(t, t.TempDir(), "custom", &spaceClient{dim: 2}, new(spaceClock), false)
	ctx := t.Context()
	require.NoError(t, e.RegisterVaultName("library"))
	spaceWait(t, e, func(s SpaceStatus) bool { return s.Basis == "model_corpus_prior" })
	r, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: "apricot", Embedding: []float32{1, 0}})
	require.NoError(t, err)
	id, err := storage.ParseULID(r.ID)
	require.NoError(t, err)
	e.WaitWriteTimeIdle()
	for _, op := range []string{"clone", "merge", "import", "clear", "rename"} {
		t.Run(op, func(t *testing.T) {
			switch op {
			case "clear":
				require.NoError(t, e.ClearVault(ctx, "library"))
				status, err := e.VaultSpaceStatus(ctx, "library")
				require.NoError(t, err)
				require.NotNil(t, status.Active)
				spaceWait(t, e, func(s SpaceStatus) bool { return s.Basis == "model_corpus_prior" })
				return
			case "rename":
				spaceWait(t, e, func(s SpaceStatus) bool {
					v := e.semantic.vault(e.store.ResolveVaultPrefix("library"))
					idle := !v.running.Load()
					v.probes.Range(func(_, _ any) bool { idle = false; return false })
					return idle
				})
				require.NoError(t, e.RenameVault(ctx, "library", op))
			case "clone":
				job, err := e.StartClone(ctx, "library", op)
				require.NoError(t, err)
				require.Empty(t, waitForJob(t, e, job.ID, 5*time.Second).Snapshot().Error)
			case "merge":
				require.NoError(t, e.RegisterVaultName(op))
				job, err := e.StartMerge(ctx, "library", op, false)
				require.NoError(t, err)
				require.Empty(t, waitForJob(t, e, job.ID, 5*time.Second).Snapshot().Error)
			case "import":
				var archive bytes.Buffer
				_, err := e.ExportVault(ctx, "library", "custom", 2, false, &archive)
				require.NoError(t, err)
				job, err := e.StartImport(ctx, op, "custom", 2, false, &archive)
				require.NoError(t, err)
				require.Empty(t, waitForJob(t, e, job.ID, 5*time.Second).Snapshot().Error)
			}
			if op != "rename" {
				res, err := e.Activate(ctx, &mbp.ActivateRequest{Vault: op, Context: []string{"apricot"}, ReadOnly: true, IncludeWeak: true})
				require.NoError(t, err)
				require.False(t, res.SemanticDegraded, res.SemanticDegradedReason)
				require.NotEmpty(t, res.Activations)
				require.Equal(t, r.ID, res.Activations[0].ID)
			}
			ws := e.store.ResolveVaultPrefix(op)
			require.Eventually(t, func() bool {
				status, err := e.VaultSpaceStatus(ctx, op)
				return err == nil && status.Basis == "model_corpus_prior" && !status.Legacy && !e.semantic.vault(ws).running.Load()
			}, time.Second, 5*time.Millisecond)
			if op == "rename" {
				return
			}
			record, err := e.store.GetEngram(ctx, ws, id)
			require.NoError(t, err)
			require.True(t, record.CallerVector)
			job, err := e.StartReembedVault(ctx, op, "custom")
			require.NoError(t, err)
			require.Empty(t, waitForJob(t, e, job.ID, 5*time.Second).Snapshot().Error)
			vec, err := e.store.GetEmbedding(ctx, ws, id)
			require.NoError(t, err)
			require.InDeltaSlice(t, []float32{1, 0}, vec, 0.01)
		})
	}
}

type spaceOutage struct{}

func (spaceOutage) Error() string                             { return "service unavailable" }
func (spaceOutage) ProviderStatusCode() int                   { return 503 }
func (spaceOutage) ProviderName() string                      { return "test" }
func (spaceOutage) ProviderRetryAfter() (time.Duration, bool) { return 0, false }

func TestLiveCalibrationTrafficAndRecovery(t *testing.T) {
	dir := t.TempDir()
	clock := new(spaceClock)
	ctx := t.Context()
	e, stop := openV2SpaceEngine(t, dir, "custom", &spaceClient{dim: 2}, clock, true)
	require.NoError(t, e.RegisterVaultName("library"))
	spaceWait(t, e, func(s SpaceStatus) bool { return s.Active != nil })
	write := func(i int) {
		_, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "orchard", Content: fmt.Sprintf("apples %d", i), Embedding: []float32{0, 1}})
		require.NoError(t, err)
	}
	for i := range 64 {
		write(i)
	}
	stop()
	m := provider.NewManager(provider.ManagerConfig{Name: "test", InitialState: provider.StateHealthy})
	defer m.Stop()
	c := &spaceClient{dim: 2, manager: m, started: make(chan struct{}), query: make(chan struct{})}
	e, stop = openV2SpaceEngine(t, dir, "custom", c, clock, false)
	select {
	case <-c.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no calibration probe")
	}
	ws := e.store.ResolveVaultPrefix("library")
	manifest, err := e.semantic.manifest(ws)
	require.NoError(t, err)
	target := e.semantic.target("library", ws, manifest)
	for i := range 32 {
		write(64 + i)
	}
	close(c.query)
	spaceWait(t, e, func(s SpaceStatus) bool { return s.Basis == "vault_calibrated" })
	saved, err := e.semantic.snapshot(ws, manifest.State.Active.ID)
	require.NoError(t, err)
	assert.Equal(t, target.SampleRev, saved.Target.SampleRev)
	require.Equal(t, provider.StateDegradedTransient, m.RecordProbeOutcome(m.Generation(), spaceOutage{}))
	check := func() {
		status, err := e.VaultSpaceStatus(ctx, "library")
		require.NoError(t, err)
		assert.Equal(t, "ready", status.Calibration)
		assert.Equal(t, "vault_calibrated", status.Basis)
	}
	check()
	require.Equal(t, provider.StateHealthy, m.RecordProbeOutcome(m.Generation(), nil))
	assert.NoError(t, e.semantic.AwaitPermit(ctx, target.Profile, target.ProviderGen))
	check()
	stop()
	fresh := provider.NewManager(provider.ManagerConfig{Name: "test", InitialState: provider.StateHealthy})
	defer fresh.Stop()
	reopened := &spaceClient{dim: 2, manager: fresh}
	e, stop = openV2SpaceEngine(t, dir, "custom", reopened, clock, false)
	check()
	stop()
	require.Zero(t, reopened.calls.Load())
}

func TestLiveSpaceBootRecovery(t *testing.T) {
	m := provider.NewManager(provider.ManagerConfig{Name: "test", InitialState: provider.StateDegradedTransient})
	defer m.Stop()
	var dim atomic.Int32
	c := &spaceClient{manager: m, dim: 2, dimension: func() int { return int(dim.Load()) }}
	e, _ := openV2SpaceEngine(t, t.TempDir(), "custom", c, new(spaceClock), true)
	require.NoError(t, e.RegisterVaultName("library"))
	v := e.semantic.vault(e.store.ResolveVaultPrefix("library"))
	require.Eventually(t, func() bool { return !v.running.Load() }, time.Second, time.Millisecond)
	dim.Store(2)
	require.Equal(t, provider.StateHealthy, m.RecordProbeOutcome(m.Generation(), nil))
	require.Eventually(t, func() bool {
		status, err := e.VaultSpaceStatus(t.Context(), "library")
		return err == nil && status.Active != nil && status.Active.RawDim == 2
	}, time.Second, time.Millisecond)
}

func TestLiveCalibrationBundledOptOut(t *testing.T) {
	c := &spaceClient{dim: 384, bundled: true}
	e, _ := openV2SpaceEngine(t, t.TempDir(), "bge-small-en-v1.5", c, new(spaceClock), true)
	require.NoError(t, e.RegisterVaultName("library"))
	s := spaceWait(t, e, func(s SpaceStatus) bool { return s.Active != nil })
	require.Equal(t, "bundled_profile", s.Basis)
	ws := e.store.ResolveVaultPrefix("library")
	m, err := e.semantic.manifest(ws)
	require.NoError(t, err)
	require.Equal(t, 0.520, e.semantic.floor("library", ws, m, e.ResolveVaultPlasticity("library")).B)
	require.Zero(t, c.calls.Load())
}

func TestReplicatedSpaceRevisions(t *testing.T) {
	e, _ := openLegacySpaceEngine(t, t.TempDir(), "custom", &spaceClient{dim: 2}, new(spaceClock), true)
	ws := e.store.ResolveVaultPrefix("library")
	v := e.semantic.vault(ws)
	batch := e.semantic.persistence.newBatch()
	defer batch.Close()
	id := storage.NewULID()
	require.NoError(t, batch.Set(calibrationKey(ws, spaces.SpaceID{}), []byte{1}, nil))
	require.Nil(t, e.BeginReplicatedSpaces(batch.Repr()))
	require.NoError(t, batch.Set(keys.EmbeddingKey(ws, id), []byte{1}, nil))
	require.NoError(t, batch.Set(keys.CallerEmbeddingKey(ws, id), []byte{1}, nil))
	for range 1000 {
		release := e.BeginReplicatedSpaces(batch.Repr())
		require.NotNil(t, release)
		release()
	}
	require.Equal(t, uint64(1000), v.revision.Load())
	require.Zero(t, v.sampleRev.Load())
	require.NoError(t, batch.Set(keys.EmbedModelKey(ws), []byte("replacement"), nil))
	require.NoError(t, batch.Set(keys.SpaceManifestKey(ws), []byte{1}, nil))
	release := e.BeginReplicatedSpaces(batch.Repr())
	require.NotNil(t, release)
	release()
	require.Equal(t, uint64(1), v.sampleRev.Load())
}

func TestV2WorkflowVaultCopyAndRetirement(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1800000000, 0).UTC()
	clock := policy.NewManualClock(now.UnixNano())
	budget := hnsw.NewMemoryBudget(64 << 20)
	runtime, err := rt.Open(ctx, rt.Config{Storage: v2.Options{Path: t.TempDir(), FS: vfs.Default, Clock: clock}, GraphBudget: budget})
	require.NoError(t, err)
	store := v2bridge.New(runtime, clock)
	defer func() { require.NoError(t, store.Close()) }()
	users := auth.NewV2Store(runtime, clock)
	index := fts.NewV2Index(store)
	reg := hnsw.NewV2Registry(store, budget)
	act := activation.New(store, activation.NewFTSAdapter(index), activation.NewHNSWAdapter(reg), activation.NewNoopEmbedder())
	e := NewEngine(EngineConfig{Store: store, AuthStore: users, FTSIndex: index, HNSWRegistry: reg, ActivationEngine: act})
	defer e.Stop()
	token, _, err := e.CreateWorkflowVault(ctx, "wf-copy", "test", now, now.Add(time.Hour))
	require.NoError(t, err)
	written, err := e.Write(ctx, &mbp.WriteRequest{Vault: "wf-copy", Concept: "orchard", Content: "pear tree", Embedding: []float32{0, 1}})
	require.NoError(t, err)
	e.WaitWriteTimeIdle()
	job, err := e.StartClone(ctx, "wf-copy", "copy")
	require.NoError(t, err)
	snapshot := waitForJob(t, e, job.ID, 5*time.Second).Snapshot()
	require.Equal(t, "done", snapshot.Status, snapshot.Error)
	oldWS := store.VaultPrefix("wf-copy")
	require.Equal(t, 1, reg.VaultVectors(oldWS))
	require.NoError(t, e.RenameVault(ctx, "wf-copy", "saved"))
	assert.Zero(t, reg.CachedVaultDim(oldWS))
	require.Equal(t, 1, reg.VaultVectors(store.VaultPrefix("saved")))
	_, err = users.ValidateCapability(token)
	require.Error(t, err)
	for _, name := range []string{"saved", "copy"} {
		read, err := e.Read(ctx, &mbp.ReadRequest{Vault: name, ID: written.ID})
		require.NoError(t, err)
		require.Equal(t, "pear tree", read.Content)
		require.NoError(t, e.DeleteVault(ctx, name))
		require.False(t, store.VaultNameExists(name))
	}
}

func TestV2RejectedEmbeddedWrite(t *testing.T) {
	e, _ := openV2SpaceEngine(t, t.TempDir(), "", &spaceClient{dim: 2}, new(spaceClock), true)
	_, err := e.Write(t.Context(), &mbp.WriteRequest{Vault: "dangling", Concept: "tree", Content: "pear", Embedding: []float32{1, 0}, Associations: []mbp.Association{{TargetID: storage.NewULID().String(), RelType: uint16(storage.RelSupports), Weight: .5}}})
	require.Error(t, err)
	require.False(t, e.VaultNameExists("dangling"))
}

func TestEmbeddedSpaceTransition(t *testing.T) {
	for _, origin := range []string{"embedded", "legacy"} {
		t.Run(origin, func(t *testing.T) {
			ctx := t.Context()
			clock := new(spaceClock)
			dir := t.TempDir()
			opts := upgrade.Options{Target: upgrade.NewTarget(), AppliedAt: clock.Now()}
			session, err := upgrade.EnsureV2(dir, opts)
			require.NoError(t, err)
			require.NoError(t, session.Close())
			path := filepath.Join(dir, "pebble-v2")
			e, stop := openV2SpaceEngine(t, path, "", &spaceClient{dim: 2}, clock, true)
			bridge := e.store.(*v2bridge.Store)
			ws := bridge.VaultPrefix("library")
			if origin == "legacy" {
				reg, err := bridge.RegisterSpace(ctx, ws, codec.SpaceSpec{Provider: "legacy", Model: "SpaceVector", Dim: 2})
				require.NoError(t, err)
				require.NoError(t, bridge.SetActiveSpacePtr(ctx, ws, codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: reg.SpaceID, Epoch: 1}, 0))
			}
			written, err := e.Write(ctx, &mbp.WriteRequest{Vault: "library", Concept: "fruit", Content: "pear", Embedding: []float32{1, 0}})
			require.NoError(t, err)
			e.WaitWriteTimeIdle()
			key, err := storage.ParseULID(written.ID)
			require.NoError(t, err)
			_, err = bridge.WriteEngram(ctx, ws, &storage.Engram{Concept: "orchard", Content: "apple", Embedding: []float32{0, 1}})
			require.NoError(t, err)
			old, _, err := bridge.ActiveSpacePtr(ctx, ws)
			require.NoError(t, err)
			require.True(t, old.HasServing)
			if origin == "embedded" {
				row, found, err := bridge.SpaceSpec(ctx, ws, old.ServingSpaceID)
				require.NoError(t, err)
				require.True(t, found)
				_, err = row.EngineSpec().ID()
				assert.NoError(t, err)
			}
			stop()
			client := &spaceClient{dim: 2, block: make(chan struct{}), started: make(chan struct{}), failEmbed: true}
			e, stop = openV2SpaceEngine(t, path, "configured", client, clock, true)
			bridge = e.store.(*v2bridge.Store)
			select {
			case <-client.started:
			case <-time.After(5 * time.Second):
				t.Fatal("backfill did not start")
			}
			checkCaller := func() {
				t.Helper()
				row, err := bridge.GetEngram(ctx, ws, key)
				require.NoError(t, err)
				assert.True(t, row.CallerVector)
				assert.Equal(t, []float32{1, 0}, row.Embedding)
				hits, err := e.hnswRegistry.Search(ctx, ws, []float32{1, 0}, 1)
				assert.NoError(t, err)
				if assert.Len(t, hits, 1) {
					assert.Equal(t, [16]byte(key), hits[0].ID)
				}
			}
			checkServing := func() {
				t.Helper()
				ptr, _, err := bridge.ActiveSpacePtr(ctx, ws)
				require.NoError(t, err)
				assert.True(t, ptr.HasServing)
				assert.Equal(t, old.ServingSpaceID, ptr.ServingSpaceID)
				checkCaller()
			}
			checkServing()
			close(client.block)
			require.Eventually(t, func() bool { return !e.semantic.vault(ws).running.Load() }, 5*time.Second, time.Millisecond)
			checkServing()
			stop()
			e, stop = openV2SpaceEngine(t, path, "configured", &spaceClient{dim: 2}, clock, true)
			bridge = e.store.(*v2bridge.Store)
			require.Eventually(t, func() bool {
				ptr, _, err := bridge.ActiveSpacePtr(ctx, ws)
				return err == nil && ptr.HasServing && ptr.ServingSpaceID != old.ServingSpaceID && !e.semantic.vault(ws).running.Load()
			}, 5*time.Second, time.Millisecond)
			checkCaller()
			_, found, err := bridge.GetVector(ctx, ws, old.ServingSpaceID, key)
			require.NoError(t, err)
			require.True(t, found)
			clock.seconds.Add(86401)
			require.NoError(t, e.semantic.reconcile(ctx, "library", ws, nil))
			_, found, err = bridge.GetVector(ctx, ws, old.ServingSpaceID, key)
			require.NoError(t, err)
			assert.False(t, found)
			_, found, err = bridge.SpaceSpec(ctx, ws, old.ServingSpaceID)
			require.NoError(t, err)
			assert.False(t, found)
			stop()
			session, err = upgrade.EnsureV2(dir, opts)
			require.NoError(t, err)
			defer session.Close()
			require.NoError(t, opts.Target.CheckIndexes(dir, session.DB))
		})
	}
}
