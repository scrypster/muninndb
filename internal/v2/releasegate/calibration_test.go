package releasegate

import (
	"context"
	"iter"
	"os"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/stretchr/testify/require"
)

type calibrationSource struct {
	target   calibration.Target
	heads    int
	release  chan struct{}
	mu       sync.Mutex
	snapshot calibration.Snapshot
}

func (s *calibrationSource) Heads(_ context.Context, target calibration.Target) iter.Seq2[calibration.Head, error] {
	return func(yield func(calibration.Head, error) bool) {
		for i := range s.heads {
			head := calibration.Head{
				ID: strconv.Itoa(i), Active: true, SpaceID: target.Profile.SpaceID,
				Domain: "fixture", Text: "quartzitesample", InputRev: 1, VectorRev: 1, Vector: []float32{1, 0},
			}
			if !yield(head, nil) {
				return
			}
		}
	}
}

func (s *calibrationSource) Update(_ context.Context, _ calibration.Target, apply func(calibration.Target, calibration.Policy, calibration.Snapshot) (calibration.Snapshot, bool)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if next, ok := apply(s.target, calibration.Policy{}, s.snapshot); ok {
		s.snapshot = next
	}
	return nil
}
func (*calibrationSource) AwaitPermit(ctx context.Context, _ calibration.Profile, _ uint64) error {
	return ctx.Err()
}
func (*calibrationSource) EmbedQueries(_ context.Context, _ calibration.Profile, _ uint64, texts []string) ([][]float32, error) {
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		if i%2 == 0 {
			vectors[i] = []float32{3, 4}
		} else {
			vectors[i] = []float32{4, 3}
		}
	}
	return vectors, nil
}
func (s *calibrationSource) EmbedPassages(ctx context.Context, _ calibration.Profile, _ uint64, texts []string) ([][]float32, error) {
	if s.release != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.release:
		}
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, -0.25}
	}
	return vectors, nil
}

func TestGate_Issue08_ThreeTierCalibrationAndTwinGuard(t *testing.T) {
	f, err := os.Open("../../plugin/embed/anisotropy_corpus.jsonl")
	require.NoError(t, err)
	defer f.Close()
	corpus, err := calibration.LoadCorpus(f)
	require.NoError(t, err)
	target := calibration.Target{Vault: "sample", Profile: calibration.Profile{SpaceID: [32]byte{1}, Dim: 2}, ProviderGen: 1, SampleRev: 1}
	cold := &calibrationSource{target: target, heads: 63}
	c, err := calibration.NewCoordinator(calibration.StandaloneBackground, cold, cold, corpus)
	require.NoError(t, err)
	require.NoError(t, <-c.Schedule(t.Context(), target, calibration.Policy{}))
	prior, err := calibration.Resolve(target, calibration.Policy{}, cold.snapshot, calibration.Ready)
	require.NoError(t, err)
	require.Equal(t, calibration.ModelCorpusPrior, prior.Basis)
	require.Equal(t, 24320, cold.snapshot.Stats.Pairs)

	synctest.Test(t, func(t *testing.T) {
		s := &calibrationSource{target: target, heads: 63, release: make(chan struct{})}
		c, err := calibration.NewCoordinator(calibration.CortexBackground, s, s, corpus)
		require.NoError(t, err)
		late := c.Schedule(t.Context(), s.target, calibration.Policy{})
		synctest.Wait()
		select {
		case <-late:
			t.Fatal("prior finished before passage embedding")
		default:
		}
		s.target.SampleRev++
		s.heads++
		current := c.Schedule(t.Context(), s.target, calibration.Policy{})
		synctest.Wait()
		published := s.snapshot
		close(s.release)
		require.NoError(t, <-current)
		require.NoError(t, <-late)
		require.Equal(t, 64, published.Stats.Heads)
		require.InDelta(t, 0.7, published.Stats.Mean, 1e-8)
		require.Equal(t, published, s.snapshot)
		floor, err := calibration.Resolve(s.target, calibration.Policy{}, s.snapshot, calibration.Ready)
		require.NoError(t, err)
		require.Equal(t, calibration.VaultCalibrated, floor.Basis)
		override, err := calibration.Resolve(s.target, calibration.Policy{SemanticFloor: new(0.42)}, s.snapshot, calibration.Ready)
		require.NoError(t, err)
		require.Equal(t, calibration.VaultOverride, override.Basis)
		require.Equal(t, 0.42, override.B)
	})

	maxima := make([]float64, 500)
	for i := range 25 {
		maxima[i] = 0.93
	}
	status, share := calibration.GuardVerdict(maxima, 0.93)
	require.Equal(t, "ok", status)
	require.Equal(t, 0.05, share)
	maxima[25] = 0.93
	status, share = calibration.GuardVerdict(maxima, 0.93)
	require.Equal(t, "too_homogeneous", status)
	require.Equal(t, 0.052, share)
}
