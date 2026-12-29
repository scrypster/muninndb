package runtime_test

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
	"github.com/stretchr/testify/require"
)

func config() rt.Config {
	return rt.Config{Storage: storage.Options{Clock: policy.NewManualClock(1700000000000000000), DatasetID: [16]byte{1}, HistoryID: [16]byte{2}, FS: vfs.NewMem(), Path: "primary", InMemoryStaging: true, GroupCommitDelay: time.Nanosecond}, GraphBudget: hnsw.NewMemoryBudget(64 << 20)}
}
func openRuntime(t *testing.T, c rt.Config) *rt.Runtime {
	t.Helper()
	r, err := rt.Open(t.Context(), c)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, r.Close(ctx))
	})
	return r
}
func grant(t *testing.T, r *rt.Runtime, name string) policy.Grant {
	t.Helper()
	id, inc, ok := r.LookupVault(name)
	if name != "" {
		require.True(t, ok)
	}
	g, err := policy.IssueGrant(policy.GrantSpec{Principal: "operator", Mode: policy.ModeAdmin, DatasetID: r.DatasetID(), VaultID: id, Incarnation: inc, OpClass: policy.OpAdmin})
	require.NoError(t, err)
	return g
}
func submit(t *testing.T, r *rt.Runtime, g policy.Grant, p storage.Prepared) any {
	t.Helper()
	commit, err := r.Submit(t.Context(), g, p)
	require.NoError(t, err)
	_, err = r.WaitIdle(t.Context(), commit.Ticket)
	require.NoError(t, err)
	return commit.Result
}
func vault(t *testing.T, r *rt.Runtime, c rt.Config, name string) policy.Grant {
	t.Helper()
	p, err := storage.PrepareCreateVault(name, c.Storage.Clock)
	require.NoError(t, err)
	submit(t, r, grant(t, r, ""), p)
	return grant(t, r, name)
}

func model(dim int) spaces.SpaceSpec {
	return spaces.SpaceSpec{Provider: "fixture", EndpointID: "local", Model: "encoder", Revision: "1", Dim: dim, Pooling: "mean", Truncation: "512", Normalization: "unit", Quantization: "none"}
}
func register(t *testing.T, r *rt.Runtime, g policy.Grant, s spaces.SpaceSpec) [32]byte {
	spec, err := rt.StorageSpec(s)
	require.NoError(t, err)
	p, err := storage.PrepareRegisterSpace(spec)
	require.NoError(t, err)
	return submit(t, r, g, p).(storage.RegisterSpaceResult).SpaceID
}
func remember(t *testing.T, r *rt.Runtime, c rt.Config, g policy.Grant, space [32]byte, i int, vec []float32) [16]byte {
	t.Helper()
	in := storage.RememberInput{Concept: fmt.Sprintf("note %d", i), Content: fmt.Sprintf("private observation %d", i), SpaceID: space, Embedding: vec, VectorOrigin: codec.VectorOriginCaller}
	p, err := storage.PrepareRemember(in, c.Storage.Clock)
	require.NoError(t, err)
	return submit(t, r, g, p).(storage.RememberResult).ID
}
func resolve(t *testing.T, r *rt.Runtime, g policy.Grant, id [16]byte) lineage.Resolution {
	v, err := r.Pin(t.Context(), g)
	require.NoError(t, err)
	defer v.Close()
	res, err := v.Lineage().Resolve(nil, id)
	require.NoError(t, err)
	return res
}

func TestVaultRecallOverlayAndLineage(t *testing.T) {
	c := config()
	r := openRuntime(t, c)
	a, b := vault(t, r, c, "alpha"), vault(t, r, c, "beta")
	space := register(t, r, a, model(2))
	require.Equal(t, space, register(t, r, b, model(2)))
	q := []float32{1, 0}
	isolated := remember(t, r, c, b, space, 0, q)
	require.NoError(t, r.HNSW.Rebuild(t.Context(), b, space))
	hit, err := r.HNSW.Search(t.Context(), b, space, q, 1, 0)
	require.NoError(t, err)
	require.True(t, hit.Stats.ExactScan)
	require.Equal(t, isolated, hit.Live[0].ID)
	var first [16]byte
	for i := range 1025 {
		theta := float64(i) * math.Pi / 1025
		id := remember(t, r, c, a, space, i, []float32{float32(math.Cos(theta)), float32(math.Sin(theta))})
		if i == 0 {
			first = id
		}
	}
	require.NoError(t, r.HNSW.Rebuild(t.Context(), a, space))
	hit, err = r.HNSW.Search(t.Context(), a, space, q, 3, 1)
	require.NoError(t, err)
	require.False(t, hit.Stats.ExactScan)
	require.Equal(t, first, hit.Live[0].ID)
	replacement, err := storage.PreparePutVector(first, space, codec.Vector{Origin: codec.VectorOriginCaller, Codec: codec.VectorCodecRawFloat32, Dim: 2, Float32: []float32{-1, 0}}, storage.PriorityInteractive)
	require.NoError(t, err)
	submit(t, r, a, replacement)
	newest := remember(t, r, c, a, space, 1025, q)
	hit, err = r.HNSW.Search(t.Context(), a, space, q, 3, 1)
	require.NoError(t, err)
	require.Equal(t, 2, hit.Overlay)
	require.Equal(t, newest, hit.Live[0].ID)
	v, err := r.Pin(t.Context(), a)
	require.NoError(t, err)
	oracle, _, err := v.Vectors().ExactSearch(space, q, 3, 1, true)
	v.Close()
	require.NoError(t, err)
	for i, row := range oracle {
		require.Equal(t, row.ID, hit.Live[i].ID)
	}
	current := newest
	for i := range 128 {
		p, err := storage.PrepareEvolve(storage.EvolveInput{TargetID: current, NewConcept: "revision", NewContent: fmt.Sprintf("iteration %d", i)}, c.Storage.Clock)
		require.NoError(t, err)
		current = submit(t, r, a, p).(storage.EvolveResult).SuccessorID
	}
	res := resolve(t, r, a, newest)
	require.Equal(t, current, res.ResolvedID)
	require.LessOrEqual(t, res.LineageReads, 2)
	hit, err = r.HNSW.Search(t.Context(), a, space, q, 1, 1)
	require.NoError(t, err)
	require.Equal(t, newest, hit.Shadows[0].ID)
	require.NotEqual(t, newest, hit.Live[0].ID)
	hit, err = r.HNSW.Search(t.Context(), b, space, q, 3, 0)
	require.NoError(t, err)
	require.Len(t, hit.Live, 1)
	require.Equal(t, isolated, hit.Live[0].ID)
	require.NoError(t, r.Close(t.Context()))
	require.Zero(t, c.GraphBudget.ResidentBytes())
}

func TestLegacyFork(t *testing.T) {
	c := config()
	r := openRuntime(t, c)
	g := vault(t, r, c, "history")
	ids := make([][16]byte, 3)
	for i := range ids {
		ids[i] = remember(t, r, c, g, [32]byte{}, i, nil)
	}
	root, keep, retire := ids[0], ids[1], ids[2]
	lid := [16]byte{99}
	seed, err := storage.PrepareSeedLegacyConflict(lid, codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, ForkPointID: root, BranchIDs: ids[1:]}, []codec.SupersedeDecl{{PredID: root, SuccID: keep, Kind: codec.SupersedeKindEvolve}, {PredID: root, SuccID: retire, Kind: codec.SupersedeKindEvolve}}, ids)
	require.NoError(t, err)
	submit(t, r, g, seed)
	require.Equal(t, "ambiguous_version", resolve(t, r, g, root).AbstainedReason)
	p, err := storage.PrepareResolveFork(lineage.ResolveForkRequest{LineageID: lid, ExpectedRev: 1, Action: lineage.ResolveForkRetireOther, KeepBranchID: keep, RetireBranchIDs: ids[2:]}, c.Storage.Clock)
	require.NoError(t, err)
	submit(t, r, g, p)
	require.Equal(t, keep, resolve(t, r, g, root).ResolvedID)
}

func TestCheckIndexesDuringSpaceTransition(t *testing.T) {
	for _, phase := range []string{"begin", "cutover"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config()
			cfg.Storage.Path = filepath.Join(dir, "pebble-v2")
			cfg.Storage.FS = vfs.Default
			opts := upgrade.Options{Target: upgrade.NewTarget(), AppliedAt: time.Unix(0, cfg.Storage.Clock.NowUnixNano())}
			session, err := upgrade.EnsureV2(dir, opts)
			require.NoError(t, err)
			require.NoError(t, session.Close())
			r := openRuntime(t, cfg)
			ctx := t.Context()
			g := vault(t, r, cfg, "transition")
			remember(t, r, cfg, g, [32]byte{}, 1, nil)
			require.NoError(t, r.Spaces.Begin(ctx, g, model(2)))
			jobs, err := r.Spaces.Pending(ctx, g)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			if phase == "cutover" {
				applied, err := r.Spaces.Complete(ctx, g, jobs[0], []float32{1, 0})
				require.NoError(t, err)
				require.True(t, applied)
				require.NoError(t, r.Spaces.Cutover(ctx, g))
			}
			require.NoError(t, r.Close(ctx))
			session, err = upgrade.EnsureV2(dir, opts)
			require.NoError(t, err)
			defer session.Close()
			require.NoError(t, upgrade.NewTarget().CheckIndexes(dir, session.DB))
		})
	}
}

func TestShadowBackfillRollbackAndReopen(t *testing.T) {
	c := config()
	r := openRuntime(t, c)
	ctx := t.Context()
	g := vault(t, r, c, "switch")
	old, next := model(384), model(2560)
	require.NoError(t, r.Spaces.Begin(ctx, g, old))
	require.NoError(t, r.Spaces.Cutover(ctx, g))
	require.NoError(t, r.Spaces.Begin(ctx, g, next))
	id := remember(t, r, c, g, [32]byte{}, 0, nil)
	jobs, err := r.Spaces.Pending(ctx, g)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	state, err := r.Spaces.State(ctx, g)
	require.NoError(t, err)
	require.Equal(t, 384, state.Active.Dim)
	require.Equal(t, 2560, state.Desired.Dim)
	spec, err := rt.StorageSpec(next)
	require.NoError(t, err)
	vec := make([]float32, 2560)
	vec[0] = 1
	legacy, err := storage.PreparePutVector(id, spec.SpaceID(), codec.Vector{Origin: codec.VectorOriginLegacyUnattributed, Codec: codec.VectorCodecRawFloat32, Float32: vec, Dim: 2560}, storage.PriorityInteractive)
	require.NoError(t, err)
	submit(t, r, g, legacy)
	for i := 1; i <= 32; i++ {
		remember(t, r, c, g, [32]byte{}, i, nil)
	}
	require.ErrorIs(t, r.Spaces.Cutover(ctx, g), spaces.ErrNotReady)
	jobs, err = r.Spaces.Pending(ctx, g)
	require.NoError(t, err)
	require.Len(t, jobs, 33)
	for _, j := range jobs {
		ok, err := r.Spaces.Complete(ctx, g, j, vec)
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.NoError(t, r.Spaces.Cutover(ctx, g))
	require.NoError(t, r.Close(ctx))
	r = openRuntime(t, c)
	state, err = r.Spaces.State(ctx, g)
	require.NoError(t, err)
	require.Equal(t, 2560, state.Active.Dim)
	ok, err := r.Spaces.Complete(ctx, g, jobs[0], vec)
	require.NoError(t, err)
	require.False(t, ok)
	remember(t, r, c, g, [32]byte{}, 34, nil)
	require.NoError(t, r.Spaces.RollbackSpace(ctx, g))
	view, err := r.Pin(ctx, g)
	require.NoError(t, err)
	defer view.Close()
	obsolete, err := view.ListSpaceObligations(spec.SpaceID())
	require.NoError(t, err)
	require.Empty(t, obsolete)
	state, err = r.Spaces.State(ctx, g)
	require.NoError(t, err)
	require.Equal(t, 384, state.Active.Dim)
	c.Storage.Clock.(*policy.ManualClock).Advance(24 * time.Hour)
	require.ErrorIs(t, r.Spaces.RollbackSpace(ctx, g), spaces.ErrNoRollback)
}

func TestSharedGraphBudgetAndIncarnationIsolation(t *testing.T) {
	c := config()
	c.GraphBudget = hnsw.NewMemoryBudget(100)
	r := openRuntime(t, c)
	a, b := vault(t, r, c, "alpha"), vault(t, r, c, "beta")
	space := register(t, r, a, model(2))
	register(t, r, b, model(2))
	q := []float32{1, 0}
	remember(t, r, c, a, space, 1, q)
	other := remember(t, r, c, b, space, 2, q)
	require.NoError(t, r.HNSW.Rebuild(t.Context(), a, space))
	require.ErrorIs(t, r.HNSW.Rebuild(t.Context(), b, space), hnsw.ErrMemoryBudget)
	result, err := r.HNSW.Search(t.Context(), b, space, q, 1, 0)
	require.NoError(t, err)
	require.True(t, result.Stats.ExactScan)
	require.Equal(t, other, result.Live[0].ID)
	submit(t, r, a, storage.PrepareClearVault(c.Storage.Clock))
	require.NoError(t, r.HNSW.Rebuild(t.Context(), b, space))
	_, err = r.HNSW.Search(t.Context(), a, space, q, 1, 0)
	require.ErrorIs(t, err, storage.ErrIncarnationMismatch)
	fresh := grant(t, r, "alpha")
	register(t, r, fresh, model(2))
	result, err = r.HNSW.Search(t.Context(), fresh, space, q, 1, 0)
	require.NoError(t, err)
	require.Empty(t, result.Live)
}

func TestRestoreAfterGraphRebuild(t *testing.T) {
	c := config()
	r := openRuntime(t, c)
	g := vault(t, r, c, "restore")
	space := register(t, r, g, model(2))
	q := []float32{1, 0}
	id := remember(t, r, c, g, space, 1, q)
	other := remember(t, r, c, g, space, 2, []float32{0, 1})
	remove, err := storage.PrepareSoftDelete(id, nil)
	require.NoError(t, err)
	submit(t, r, g, remove)
	require.NoError(t, r.HNSW.Rebuild(t.Context(), g, space))
	result, err := r.HNSW.Search(t.Context(), g, space, q, 2, 1)
	require.NoError(t, err)
	require.Len(t, result.Live, 1)
	require.Equal(t, other, result.Live[0].ID)
	require.Empty(t, result.Shadows)
	restore, err := storage.PrepareRestore(id)
	require.NoError(t, err)
	submit(t, r, g, restore)
	result, err = r.HNSW.Search(t.Context(), g, space, q, 2, 1)
	require.NoError(t, err)
	require.Len(t, result.Live, 2)
	require.Equal(t, id, result.Live[0].ID)
}

func TestTrashedVectorCannotDisplaceSupersededShadow(t *testing.T) {
	for _, n := range []int{2, 1025} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			c := config()
			r := openRuntime(t, c)
			g := vault(t, r, c, "shadows")
			space := register(t, r, g, model(2))
			q := []float32{1, 0}
			trash := remember(t, r, c, g, space, 0, q)
			old := remember(t, r, c, g, space, 1, []float32{0.95, 0.31})
			remove, err := storage.PrepareSoftDelete(trash, nil)
			require.NoError(t, err)
			submit(t, r, g, remove)
			evolve, err := storage.PrepareEvolve(storage.EvolveInput{TargetID: old, NewConcept: "updated", NewContent: "revision"}, c.Storage.Clock)
			require.NoError(t, err)
			submit(t, r, g, evolve)
			for i := range n {
				theta := 0.4 + float64(i)*math.Pi/float64(n)
				remember(t, r, c, g, space, i+2, []float32{float32(math.Cos(theta)), float32(math.Sin(theta))})
			}
			require.NoError(t, r.HNSW.Rebuild(t.Context(), g, space))
			result, err := r.HNSW.Search(t.Context(), g, space, q, 1, 1)
			require.NoError(t, err)
			require.Equal(t, n == 2, result.Stats.ExactScan)
			require.Len(t, result.Live, 1)
			require.Len(t, result.Shadows, 1)
			require.Equal(t, old, result.Shadows[0].ID)
		})
	}
}
