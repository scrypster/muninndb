package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/provider"
	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/require"
)

func probes(t *testing.T, c *rt.Config, started chan struct{}, resume chan struct{}) *provider.Manager {
	t.Helper()
	f, err := os.Open("../plugin/embed/anisotropy_corpus.jsonl")
	require.NoError(t, err)
	defer f.Close()
	c.Corpus, err = calibration.LoadCorpus(f)
	require.NoError(t, err)
	manager := provider.NewManager(provider.ManagerConfig{Clock: provider.SystemClock(), InitialState: provider.StateHealthy})
	id, err := model(2).ID()
	require.NoError(t, err)
	c.Providers = map[spaces.SpaceID]rt.Backend{id: {
		Manager: manager,
		Queries: func(ctx context.Context, texts []string) ([][]float32, error) {
			vs := make([][]float32, len(texts))
			for i, text := range texts {
				if strings.Contains(text, "private observation") {
					return nil, errors.New("private text leaked to query probe")
				}
				vs[i] = []float32{3, 4}
				if i%2 == 1 {
					vs[i] = []float32{4, 3}
				}
			}
			return vs, nil
		},
		Passages: func(ctx context.Context, texts []string) ([][]float32, error) {
			if started != nil {
				select {
				case started <- struct{}{}:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				select {
				case <-resume:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			vs := make([][]float32, len(texts))
			for i, text := range texts {
				if strings.Contains(text, "private observation") {
					return nil, errors.New("private text leaked to passage probe")
				}
				vs[i] = []float32{0, 2}
			}
			return vs, nil
		},
	}}
	return manager
}

func TestLateColdPriorCannotDemoteMatureVault(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	c := config()
	started, resume := make(chan struct{}, 1), make(chan struct{})
	probes(t, &c, started, resume)
	r := openRuntime(t, c)
	g := vault(t, r, c, "mature")
	s := model(2)
	space := register(t, r, g, s)
	for i := range 63 {
		remember(t, r, c, g, space, i, []float32{5, 0})
	}
	p := calibration.Policy{}
	ticket, cold, err := r.Calibration.Schedule(ctx, g, s, p)
	require.NoError(t, err)
	select {
	case <-started:
	case err := <-cold:
		t.Fatalf("cold probe exited early: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	expired, stop := context.WithCancel(ctx)
	stop()
	_, err = r.WaitIdle(expired, ticket)
	require.ErrorIs(t, err, context.Canceled)
	cmd, err := storage.PrepareRemember(storage.RememberInput{Concept: "last", Content: "private observation", Embedding: []float32{5, 0}, SpaceID: space}, c.Storage.Clock)
	require.NoError(t, err)
	_, err = r.Submit(ctx, g, cmd)
	require.NoError(t, err)
	_, mature, err := r.Calibration.Schedule(ctx, g, s, p)
	require.NoError(t, err)
	select {
	case err := <-mature:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	check := func() {
		floor, err := r.Calibration.Floor(ctx, g, s, p)
		require.NoError(t, err)
		require.Equal(t, calibration.VaultCalibrated, floor.Basis)
	}
	check()
	close(resume)
	require.NoError(t, <-cold)
	_, err = r.WaitIdle(ctx, ticket)
	require.NoError(t, err)
	check()
	prior := vault(t, r, c, "cold")
	register(t, r, prior, s)
	_, done, err := r.Calibration.Schedule(ctx, prior, s, p)
	require.NoError(t, err)
	require.NoError(t, <-done)
	floor, err := r.Calibration.Floor(ctx, prior, s, p)
	require.NoError(t, err)
	require.Equal(t, calibration.ModelCorpusPrior, floor.Basis)
	override := 0.37
	floor, err = r.Calibration.Floor(ctx, prior, s, calibration.Policy{SemanticFloor: &override})
	require.NoError(t, err)
	require.Equal(t, calibration.VaultOverride, floor.Basis)
	require.Equal(t, override, floor.B)
}

func TestBundledIdentityAndIndependentTwinGuard(t *testing.T) {
	c := config()
	bundled := model(384)
	bundled.Model = "bge-small-en-v1.5"
	c.BundledBGE = &bundled
	r := openRuntime(t, c)
	g := vault(t, r, c, "prior")
	floor, err := r.Calibration.Floor(t.Context(), g, bundled, calibration.Policy{})
	require.NoError(t, err)
	require.Equal(t, calibration.BundledProfile, floor.Basis)
	require.Equal(t, 0.520, floor.B)
	external := bundled
	external.QueryPrefix = "search: "
	floor, err = r.Calibration.Floor(t.Context(), g, external, calibration.Policy{})
	require.NoError(t, err)
	require.Equal(t, calibration.NoModelBaseline, floor.Basis)
	writes := make([]calibration.OrdinaryWrite, 1000)
	for i := range writes {
		writes[i] = calibration.OrdinaryWrite{Sequence: uint64(i + 1), EarlierNeighborMax: 0.25}
	}
	for i := 975; i < 1000; i++ {
		writes[i].EarlierNeighborMax = 0.86
	}
	twin, err := r.Calibration.Twin(external, nil, writes)
	require.NoError(t, err)
	require.False(t, twin.ShadowOnly())
	require.Equal(t, 0.05, twin.Share)
	require.Equal(t, 500, twin.Holdout)
	writes[974].EarlierNeighborMax = 0.86
	twin, err = r.Calibration.Twin(external, nil, writes)
	require.NoError(t, err)
	require.True(t, twin.ShadowOnly())
	require.Equal(t, 0.052, twin.Share)
}

func TestShutdownSealsStreamsAndDrainsProviderBeforeStorage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c := config()
	started := make(chan struct{}, 1)
	manager := probes(t, &c, started, nil)
	r := openRuntime(t, c)
	g := vault(t, r, c, "shutdown")
	register(t, r, g, model(2))
	handles := make([]*stream.Handle, 200)
	for i := range handles {
		h, err := r.Streams.Register(ctx, stream.StreamMeta{Kind: stream.KindMCPSSE})
		require.NoError(t, err)
		handles[i] = h
	}
	require.Equal(t, 200, r.Streams.ActiveCount())
	ticket, done, err := r.Calibration.Schedule(ctx, g, model(2), calibration.Policy{})
	require.NoError(t, err)
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("early exit: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	pin, err := r.Pin(ctx, g)
	require.NoError(t, err)
	shutdown := make(chan error, 1)
	go func() { shutdown <- r.Close(ctx) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for _, h := range handles {
		require.True(t, h.Closed())
		require.Equal(t, "shutdown", h.CloseReason())
	}
	_, err = r.WaitIdle(ctx, ticket)
	require.NoError(t, err)
	_, err = pin.Stats()
	require.NoError(t, err)
	require.NoError(t, pin.Close())
	require.NoError(t, <-shutdown)
	_, _, _, err = manager.Admit(ctx)
	require.Error(t, err)
	_, err = r.Pin(ctx, g)
	require.ErrorIs(t, err, storage.ErrStoreClosed)
	_, err = r.Streams.Register(ctx, stream.StreamMeta{})
	require.ErrorIs(t, err, stream.ErrRegistrySealed)
}

func TestBackfillAllowsConcurrentCallerVectorAndNewWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := config()
	probes(t, &cfg, nil, nil)
	s := model(2)
	sid, err := s.ID()
	require.NoError(t, err)
	backend := cfg.Providers[sid]
	started, resume := make(chan struct{}, 1), make(chan struct{})
	backend.Passages = func(ctx context.Context, texts []string) ([][]float32, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-resume:
			return [][]float32{{0, 1}}, nil
		}
	}
	cfg.Providers[sid] = backend
	r := openRuntime(t, cfg)
	g := vault(t, r, cfg, "backfill")
	first := remember(t, r, cfg, g, [32]byte{}, 1, nil)
	require.NoError(t, r.Spaces.Begin(ctx, g, s))
	done := make(chan error, 1)
	go func() { done <- r.Spaces.Backfill(ctx, g, s) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("early exit: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	spec, err := rt.StorageSpec(s)
	require.NoError(t, err)
	vector, err := storage.PreparePutVector(first, spec.SpaceID(), codec.Vector{Origin: codec.VectorOriginCaller, Dim: 2, Codec: codec.VectorCodecRawFloat32, Float32: []float32{1, 0}}, storage.PriorityInteractive)
	require.NoError(t, err)
	_, err = r.Submit(ctx, g, vector)
	require.NoError(t, err)
	for i := range 100 {
		cmd, err := storage.PrepareRemember(storage.RememberInput{Concept: "later", Content: fmt.Sprint(i)}, cfg.Storage.Clock)
		require.NoError(t, err)
		_, err = r.Submit(ctx, g, cmd)
		require.NoError(t, err)
	}
	close(resume)
	require.NoError(t, <-done)
	require.ErrorIs(t, r.Spaces.Cutover(ctx, g), spaces.ErrNotReady)
	require.NoError(t, r.Spaces.Backfill(ctx, g, s))
	require.NoError(t, r.Spaces.Cutover(ctx, g))
	res, err := r.HNSW.Search(ctx, g, spec.SpaceID(), []float32{1, 0}, 101, 0)
	require.NoError(t, err)
	require.Len(t, res.Live, 101)
	require.Equal(t, first, res.Live[0].ID)
	require.Equal(t, 1.0, res.Live[0].Score)
}

type denied int

func (d denied) Error() string                             { return "provider unavailable" }
func (d denied) ProviderName() string                      { return "fixture" }
func (d denied) ProviderStatusCode() int                   { return int(d) }
func (d denied) ProviderRetryAfter() (time.Duration, bool) { return time.Hour, true }

func TestCalibrationManagerDenialsAndReload(t *testing.T) {
	for _, status := range []denied{403, 429} {
		t.Run(fmt.Sprint(int(status)), func(t *testing.T) {
			cfg := config()
			m := probes(t, &cfg, nil, nil)
			r := openRuntime(t, cfg)
			g := vault(t, r, cfg, "restricted")
			register(t, r, g, model(2))
			m.RecordProbeOutcome(m.Generation(), status)
			_, done, err := r.Calibration.Schedule(t.Context(), g, model(2), calibration.Policy{})
			require.NoError(t, err)
			var failure *provider.StateError
			require.ErrorAs(t, <-done, &failure)
			require.Equal(t, int(status), failure.StatusCode)
			floor, err := r.Calibration.Floor(t.Context(), g, model(2), calibration.Policy{})
			require.NoError(t, err)
			require.Equal(t, calibration.Unavailable, floor.Status)
		})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := config()
	started := make(chan struct{}, 1)
	m := probes(t, &cfg, started, nil)
	r := openRuntime(t, cfg)
	g := vault(t, r, cfg, "reload")
	register(t, r, g, model(2))
	_, done, err := r.Calibration.Schedule(ctx, g, model(2), calibration.Policy{})
	require.NoError(t, err)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	m.Reload(provider.BackendID{Model: "replacement"}, nil, nil)
	require.Error(t, <-done)
	floor, err := r.Calibration.Floor(ctx, g, model(2), calibration.Policy{})
	require.NoError(t, err)
	require.Equal(t, calibration.NoModelBaseline, floor.Basis)
}

func TestCalibrationSurvivesConcurrentWrite(t *testing.T) {
	for _, name := range []string{"alpha", "beta"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cfg := config()
			probes(t, &cfg, nil, nil)
			s := model(2)
			id, err := s.ID()
			require.NoError(t, err)
			started, resume := make(chan struct{}), make(chan struct{})
			backend := cfg.Providers[id]
			queries := backend.Queries
			backend.Queries = func(ctx context.Context, texts []string) ([][]float32, error) {
				close(started)
				select {
				case <-resume:
					return queries(ctx, texts)
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			cfg.Providers[id] = backend
			r := openRuntime(t, cfg)
			alpha := vault(t, r, cfg, "alpha")
			space := register(t, r, alpha, s)
			dest := alpha
			if name == "beta" {
				dest = vault(t, r, cfg, name)
				register(t, r, dest, s)
			}
			for i := range 64 {
				remember(t, r, cfg, alpha, space, i, []float32{5, 0})
			}
			p := calibration.Policy{}
			_, done, err := r.Calibration.Schedule(ctx, alpha, s, p)
			require.NoError(t, err)
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("probe exited before queries: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			cmd, err := storage.PrepareRemember(storage.RememberInput{Concept: "concurrent", Content: "new observation", SpaceID: space, Embedding: []float32{5, 0}}, cfg.Storage.Clock)
			require.NoError(t, err)
			_, err = r.Submit(ctx, dest, cmd)
			require.NoError(t, err)
			close(resume)
			require.NoError(t, <-done)
			floor, err := r.Calibration.Floor(ctx, alpha, s, p)
			require.NoError(t, err)
			require.Equal(t, calibration.VaultCalibrated, floor.Basis)
		})
	}
}

func TestCalibrationFloorStatus(t *testing.T) {
	cfg := config()
	manager := probes(t, &cfg, nil, nil)
	r := openRuntime(t, cfg)
	g := vault(t, r, cfg, "cold")
	s := model(2)
	space := register(t, r, g, s)
	check := func(space spaces.SpaceSpec, p calibration.Policy, want calibration.Status) {
		t.Helper()
		floor, err := r.Calibration.Floor(t.Context(), g, space, p)
		require.NoError(t, err)
		require.Equal(t, calibration.NoModelBaseline, floor.Basis)
		if floor.Status != want {
			t.Errorf("got status %q, want %q", floor.Status, want)
		}
	}
	disabled := false
	optOut := calibration.Policy{ModelCorpusPriorEnabled: &disabled}
	check(s, optOut, calibration.Disabled)
	check(s, calibration.Policy{}, calibration.Pending)
	check(model(4), calibration.Policy{}, calibration.Unavailable)
	for i := range 63 {
		remember(t, r, cfg, g, space, i, []float32{5, 0})
	}
	check(s, optOut, calibration.Disabled)
	remember(t, r, cfg, g, space, 63, []float32{5, 0})
	check(s, optOut, calibration.Pending)
	manager.Stop()
	check(s, calibration.Policy{}, calibration.Unavailable)
}

func awaitCalibration(t *testing.T, ctx context.Context, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestOverlappingMatureCalibrations(t *testing.T) {
	for _, order := range []string{"newer first", "older first"} {
		t.Run(order, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cfg := config()
			probes(t, &cfg, nil, nil)
			r := openRuntime(t, cfg)
			ready := make(chan chan struct{})
			require.NoError(t, r.Calibration.PauseUpdates(cfg.Corpus, ready))
			alpha := vault(t, r, cfg, "alpha")
			s := model(2)
			space := register(t, r, alpha, s)
			ids := make([][16]byte, 250)
			for i := range ids {
				ids[i] = remember(t, r, cfg, alpha, space, i, []float32{5, 0})
			}
			p := calibration.Policy{}
			schedule := func() func() {
				t.Helper()
				_, done, err := r.Calibration.Schedule(ctx, alpha, s, p)
				require.NoError(t, err)
				select {
				case resume := <-ready:
					return func() {
						t.Helper()
						close(resume)
						awaitCalibration(t, ctx, done)
					}
				case err := <-done:
					t.Fatalf("probe exited before save: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				return nil
			}
			older := schedule()
			for i, id := range ids {
				var cmd storage.Prepared
				var err error
				if i < 64 {
					cmd, err = storage.PreparePutVector(id, space, codec.Vector{Origin: codec.VectorOriginCaller, Dim: 2, Codec: codec.VectorCodecRawFloat32, Float32: []float32{5, 1}}, storage.PriorityInteractive)
				} else {
					cmd, err = storage.PrepareSoftDelete(id, nil)
				}
				require.NoError(t, err)
				_, err = r.Submit(ctx, alpha, cmd)
				require.NoError(t, err)
			}
			newer := schedule()
			check := func(want float64) {
				t.Helper()
				floor, err := r.Calibration.Floor(ctx, alpha, s, p)
				require.NoError(t, err)
				require.Equal(t, calibration.VaultCalibrated, floor.Basis)
				require.InDelta(t, want, floor.B, 0.000001)
			}
			if order == "newer first" {
				newer()
				check(0.925668)
				older()
			} else {
				older()
				check(0.830000)
				newer()
			}
			check(0.925668)
		})
	}
}

func TestCalibrationRevisionsAcrossVaultsAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cfg := config()
	probes(t, &cfg, nil, nil)
	r := openRuntime(t, cfg)
	s := model(2)
	alpha := vault(t, r, cfg, "alpha")
	beta := vault(t, r, cfg, "beta")
	space := register(t, r, alpha, s)
	register(t, r, beta, s)
	for i := range 64 {
		remember(t, r, cfg, alpha, space, i, []float32{5, 1})
	}
	p := calibration.Policy{}
	calibrate := func(g policy.Grant) uint64 {
		t.Helper()
		_, done, err := r.Calibration.Schedule(ctx, g, s, p)
		require.NoError(t, err)
		awaitCalibration(t, ctx, done)
		rev, err := r.Calibration.SavedSampleRev(g, space)
		require.NoError(t, err)
		return rev
	}
	first := calibrate(alpha)
	require.Positive(t, first)
	saved := calibrate(alpha)
	require.Greater(t, saved, first)
	require.Equal(t, first, calibrate(beta))
	snapshot := func(g policy.Grant) calibration.Snapshot {
		t.Helper()
		v, err := r.Pin(ctx, g)
		require.NoError(t, err)
		defer v.Close()
		value, ok, err := v.CalibrationSnapshot(space)
		require.NoError(t, err)
		require.True(t, ok)
		return value
	}
	established := snapshot(alpha)
	stale := established
	stale.Target.SampleRev = first
	demotion := snapshot(beta)
	demotion.Target = established.Target
	demotion.Target.SampleRev = saved + 1
	for _, value := range []calibration.Snapshot{stale, demotion} {
		cmd, err := storage.PrepareSaveCalibrationSnapshot(space, value)
		require.NoError(t, err)
		_, err = r.Submit(ctx, alpha, cmd)
		require.ErrorIs(t, err, storage.ErrConflict)
		require.Equal(t, established, snapshot(alpha))
	}
	prior, err := r.Calibration.Floor(ctx, beta, s, p)
	require.NoError(t, err)
	require.Equal(t, calibration.ModelCorpusPrior, prior.Basis)
	mature, err := r.Calibration.Floor(ctx, alpha, s, p)
	require.NoError(t, err)
	require.Equal(t, calibration.VaultCalibrated, mature.Basis)
	require.InDelta(t, 0.925668, mature.B, 0.000001)

	oldPrior := snapshot(beta)
	newer := established
	newer.Target = oldPrior.Target
	newer.Target.ProviderGen = 2
	newer.Target.SampleRev = 2
	cmd, err := storage.PrepareSaveCalibrationSnapshot(space, newer)
	require.NoError(t, err)
	submit(t, r, beta, cmd)
	oldPrior.Target.ProviderGen = 1
	oldPrior.Target.SampleRev = 3
	cmd, err = storage.PrepareSaveCalibrationSnapshot(space, oldPrior)
	require.NoError(t, err)
	_, err = r.Submit(ctx, beta, cmd)
	require.ErrorIs(t, err, storage.ErrConflict)
	require.Equal(t, newer, snapshot(beta))
	require.NoError(t, r.Close(ctx))
	probes(t, &cfg, nil, nil)
	r = openRuntime(t, cfg)
	require.Equal(t, newer, snapshot(beta))
	restored, err := r.Calibration.SavedSampleRev(alpha, space)
	require.NoError(t, err)
	require.Equal(t, saved, restored)
	require.Greater(t, calibrate(alpha), restored)

	submit(t, r, alpha, storage.PrepareClearVault(cfg.Storage.Clock))
	fresh := grant(t, r, "alpha")
	register(t, r, fresh, s)
	require.Equal(t, first, calibrate(fresh))
}
