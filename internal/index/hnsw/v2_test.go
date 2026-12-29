package hnsw

import (
	"context"
	"encoding/binary"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

type vectorBackend struct {
	t           *testing.T
	clock       policy.Clock
	space       [32]byte
	db          *v2.Store
	grant       policy.Grant
	duringBuild func()
	pinned      v2.View
	vectorReads atomic.Int32
}

func (b *vectorBackend) Pin(ctx context.Context, _ [8]byte) (v2.View, error) {
	if b.pinned != nil {
		pinned := b.pinned
		b.pinned = nil
		return pinned, nil
	}
	v, err := b.db.Pin(ctx, b.grant)
	if err != nil {
		return nil, err
	}
	if b.duringBuild == nil {
		return vectorReadView{v, &b.vectorReads}, nil
	}
	hook := b.duringBuild
	b.duringBuild = nil
	return buildView{v, hook}, nil
}

func (b *vectorBackend) SubmitPinned(ctx context.Context, _ v2.Stamp, p v2.Prepared) (v2.Commit, error) {
	return b.db.Submit(ctx, b.grant, p)
}

type vectorReadView struct {
	v2.View
	reads *atomic.Int32
}

func (v vectorReadView) Vectors() v2.VectorReader {
	v.reads.Add(1)
	return v.View.Vectors()
}

type buildView struct {
	v2.View
	hook func()
}

func (v buildView) LoadHNSWManifest(space [32]byte) (codec.HNSWManifest, bool, error) {
	v.hook()
	return v.View.LoadHNSWManifest(space)
}

func newVectorBackend(t *testing.T) *vectorBackend {
	t.Helper()
	clock := policy.NewManualClock(1700000000000000000)
	db := v2test.Open(t, v2.Options{FS: vfs.NewMem(), Clock: clock})
	spec := policy.GrantSpec{Mode: policy.ModeAdmin, OpClass: policy.OpAdmin, DatasetID: db.DatasetID()}
	admin, err := policy.IssueGrant(spec)
	require.NoError(t, err)
	b := &vectorBackend{t: t, db: db, grant: admin, clock: clock}
	created := b.submit(v2.PrepareCreateVault("vectors", clock)).(v2.CreateVaultResult)
	spec.VaultID, spec.Incarnation = created.VaultID, created.IncarnationID
	b.grant, err = policy.IssueGrant(spec)
	require.NoError(t, err)
	return b
}

func (b *vectorBackend) submit(p v2.Prepared, err error) any {
	b.t.Helper()
	require.NoError(b.t, err)
	c, err := b.db.Submit(b.t.Context(), b.grant, p)
	require.NoError(b.t, err)
	return c.Result
}

func (b *vectorBackend) startServing() {
	spec := codec.SpaceSpec{Provider: "local", Model: "sample", Dim: 2}
	b.space = b.submit(v2.PrepareRegisterSpace(spec)).(v2.RegisterSpaceResult).SpaceID
	b.submit(v2.PrepareInitializeSpace(b.space), nil)
}

func (b *vectorBackend) insert(n int, vec []float32) [16]byte {
	b.t.Helper()
	var id [16]byte
	binary.BigEndian.PutUint64(id[:], uint64(n))
	b.submit(v2.PrepareRemember(v2.RememberInput{
		ID: id, Concept: "test", Content: "data",
		SpaceID: b.space, Embedding: vec, VectorOrigin: codec.VectorOriginCaller,
	}, b.clock))
	return id
}

func TestV2CompactionDuringSearch(t *testing.T) {
	ctx := t.Context()
	backend := newVectorBackend(t)
	backend.startServing()
	budget := NewMemoryBudget(0)
	r := NewV2Registry(backend, budget)
	t.Cleanup(func() {
		r.Close()
		require.Zero(t, budget.ResidentBytes())
	})
	ws := [8]byte{1}
	vault, err := r.vault(ws)
	require.NoError(t, err)
	count := 0
	insert := func(vec []float32) [16]byte {
		t.Helper()
		count++
		return backend.insert(count, vec)
	}
	query := []float32{1, 0}
	insert(query)
	insert(query)
	_, err = r.Search(ctx, ws, query, 1)
	require.NoError(t, err)
	for cycle := range 3 {
		base := vault.current
		for count-len(base.graph.ids) < rebuildThreshold(len(base.graph.ids)) {
			insert(query)
		}
		want := count
		backend.duringBuild = func() {
			resident := budget.ResidentBytes()
			q := []float32{float32(cycle), 1}
			id := insert(q)
			hits, err := r.Search(ctx, ws, q, 1)
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.Equal(t, id, hits[0].ID)
			require.Same(t, base.graph, vault.current.graph)
			require.Equal(t, resident+vault.current.delta.bytes, budget.ResidentBytes())
		}
		_, err = r.Search(ctx, ws, query, 1)
		require.NoError(t, err)
		require.Equal(t, want+1, count)
		if len(vault.current.graph.ids) != want || vault.current.delta.size != 0 {
			t.Errorf("cycle %d: graph=%d delta=%d, want graph=%d delta=0", cycle, len(vault.current.graph.ids), vault.current.delta.size, want)
		}
	}
	backend.duringBuild = func() {
		insert(query)
		_, err := r.Search(ctx, ws, query, 1)
		require.NoError(t, err)
	}
	require.NoError(t, r.RebuildVault(ws))
	require.Len(t, vault.current.graph.ids, count-1)
	require.Zero(t, vault.current.delta.size)
}

func TestV2OverThresholdOverlayReuse(t *testing.T) {
	ctx := t.Context()
	backend := newVectorBackend(t)
	backend.startServing()
	budget := NewMemoryBudget(0)
	r := NewV2Registry(backend, budget)
	t.Cleanup(func() {
		r.Close()
		require.Zero(t, budget.ResidentBytes())
	})
	ws := [8]byte{1}
	vault, err := r.vault(ws)
	require.NoError(t, err)
	query := []float32{1, 0}
	_, err = r.Search(ctx, ws, query, 1)
	require.NoError(t, err)
	count := rebuildThreshold(0)
	for i := 1; i < count; i++ {
		backend.insert(i, []float32{0, 1})
	}
	want := backend.insert(count, query)

	searchDuringBuild := func() {
		vault.buildMu.Lock()
		defer vault.buildMu.Unlock()
		hits, err := r.Search(ctx, ws, query, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, want, hits[0].ID)
		backend.vectorReads.Store(0)
		var searches sync.WaitGroup
		for range 50 {
			searches.Go(func() {
				hits, err := r.Search(ctx, ws, query, 1)
				if err != nil || len(hits) != 1 || hits[0].ID != want {
					t.Errorf("search returned %v, %v, want %v", hits, err, want)
				}
			})
		}
		searches.Wait()
		require.Zero(t, backend.vectorReads.Load())
		require.Equal(t, count, vault.current.delta.size)

		overlay := vault.current
		resident := budget.ResidentBytes()
		backend.submit(v2.PrepareRemember(v2.RememberInput{
			ID: [16]byte{1}, Concept: "no vector", Content: "data",
		}, backend.clock))
		_, err = r.Search(ctx, ws, query, 1)
		require.NoError(t, err)
		require.Greater(t, vault.current.stamp.Seq, overlay.stamp.Seq)
		require.Same(t, overlay.hold, vault.current.hold)
		require.Equal(t, resident, budget.ResidentBytes())
	}
	searchDuringBuild()

	_, err = r.Search(ctx, ws, query, 1)
	require.NoError(t, err)
	require.Len(t, vault.current.graph.ids, count)
	require.Zero(t, vault.current.delta.size)
}

func TestV2StalePinBeforeServing(t *testing.T) {
	ctx := t.Context()
	backend := newVectorBackend(t)
	ws := [8]byte{1}
	stale, err := backend.Pin(ctx, ws)
	require.NoError(t, err)
	defer stale.Close()
	backend.startServing()
	r := NewV2Registry(backend, NewMemoryBudget(0))
	defer r.Close()
	vault, err := r.vault(ws)
	require.NoError(t, err)
	require.NoError(t, r.withGraph(ctx, ws, false, nil))
	current := vault.current
	require.NotNil(t, current)
	backend.pinned = stale
	hits, err := r.Search(ctx, ws, []float32{1, 0}, 1)
	require.NoError(t, err)
	require.Empty(t, hits)
	require.Same(t, current, vault.current)
}

func TestV2OverlayAfterClose(t *testing.T) {
	ctx := t.Context()
	backend := newVectorBackend(t)
	ws := [8]byte{1}
	backend.startServing()
	budget := NewMemoryBudget(0)
	r := NewV2Registry(backend, budget)
	vault, err := r.vault(ws)
	require.NoError(t, err)
	v, err := backend.Pin(ctx, ws)
	require.NoError(t, err)
	defer v.Close()
	base, err := r.generation(ctx, vault, v, backend.space, false)
	require.NoError(t, err)
	r.Close()
	changes := []v2.VectorDeltaRecord{{ID: [16]byte{1}, VectorSeq: 1, Op: codec.VectorDeltaDelete}}
	next, err := r.overlayGeneration(ctx, vault, v, base, changes)
	base.unpin()
	if next != nil {
		next.unpin()
	}
	require.ErrorIs(t, err, v2.ErrStoreClosed)
	require.Zero(t, budget.ResidentBytes())
}
