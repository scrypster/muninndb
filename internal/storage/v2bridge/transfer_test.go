package v2bridge_test

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ v2bridge.Backend = (*runtime.Runtime)(nil)

func TestVaultTransfer(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	spec := codec.SpaceSpec{Provider: "local", EndpointID: "test", Model: "primary", ModelRev: "1", Dim: 2, Pooling: "mean", Truncation: "right", Normalization: "unit", Quantization: "none"}
	reg, err := f.RegisterSpace(ctx, ws, spec)
	require.NoError(t, err)
	require.NoError(t, f.SetActiveSpacePtr(ctx, ws, codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: reg.SpaceID, Epoch: 1}, 0))
	a := f.write(t, "orchard", 1, 0)
	b := f.write(t, "pear", 0, 1)
	require.NoError(t, f.WriteAssociation(ctx, ws, a, b, &storage.Association{RelType: storage.RelSupports, Weight: .8, Confidence: .7}))
	require.NoError(t, f.WriteOrdinal(ctx, ws, a, b, 3))
	require.NoError(t, f.WriteEntityEngramLink(ctx, ws, a, "fruit"))
	check := func(dst [8]byte) {
		t.Helper()
		require.Equal(t, int64(2), f.GetVaultCount(ctx, dst))
		got, err := f.GetEngram(ctx, dst, a)
		require.NoError(t, err)
		require.Equal(t, "orchard", got.Concept)
		vec, ok, err := f.GetVector(ctx, dst, reg.SpaceID, a)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, codec.VectorOriginCaller, vec.Origin)
		require.InDelta(t, 1, vec.ToFloat32()[0], .01)
		weight, err := f.GetAssocWeight(ctx, dst, a, b)
		require.NoError(t, err)
		require.InDelta(t, .8, weight, .001)
		ordinal, ok, err := f.ReadOrdinal(ctx, dst, a, b)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, int32(3), ordinal)
	}
	dst := f.VaultPrefix("clone")
	n, err := f.CloneVaultData(ctx, ws, dst, nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
	check(dst)
	n, err = f.MergeVaultData(ctx, ws, dst, nil)
	require.NoError(t, err)
	require.Zero(t, n)
	_, err = f.CloneVaultData(ctx, ws, dst, nil)
	require.ErrorIs(t, err, v2.ErrVaultExists)
	var buf bytes.Buffer
	result, err := f.ExportVaultData(ctx, ws, "sample", storage.ExportOpts{}, &buf)
	require.NoError(t, err)
	require.Equal(t, int64(2), result.EngramCount)
	dst = f.VaultPrefix("copy")
	_, err = f.ImportVaultData(ctx, dst, "copy", storage.ImportOpts{}, bytes.NewReader(buf.Bytes()[:buf.Len()/2]))
	require.Error(t, err)
	_, _, exists := f.db.LookupVault("copy")
	require.False(t, exists)
	result, err = f.ImportVaultData(ctx, dst, "copy", storage.ImportOpts{}, &buf)
	require.NoError(t, err)
	require.Equal(t, int64(2), result.EngramCount)
	check(dst)
	f.check(t)
}

func TestRecordDedupAndEnrichment(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	var key storage.ULID
	for i := range 2 {
		got, err := f.WriteEngram(ctx, ws, &storage.Engram{Concept: "duplicate", Content: "same text", DedupMode: storage.DedupByContent, AccessCount: uint32(i + 1)})
		require.NoError(t, err)
		if i == 0 {
			key = got
		}
		require.Equal(t, key, got)
	}
	require.Equal(t, int64(1), f.GetVaultCount(ctx, ws))
	rev := uint64(1)
	_, err := f.ClaimEnrichment(ctx, ws, v2.ClaimEnrichmentInput{ID: key, Stage: 1, ExpectedInputRev: &rev, ClaimToken: "worker", ProviderGen: 1})
	require.NoError(t, err)
	summary := "summary"
	_, err = f.ApplyEnrichment(ctx, ws, v2.EnrichmentInput{ID: key, Stage: 1, ExpectedInputRev: &rev, ClaimToken: "worker", IsWorker: true, ProviderGen: 1, Summary: &summary})
	require.NoError(t, err)
	_, ok, err := f.GetDigestState(ctx, ws, key, 1, [32]byte{})
	require.NoError(t, err)
	require.True(t, ok)
	got, err := f.GetEngram(ctx, ws, key)
	require.NoError(t, err)
	require.Equal(t, summary, got.Summary)
	require.Equal(t, uint32(1), got.AccessCount)
	f.check(t)
}

func TestCalibrationTiers(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	reg, err := f.RegisterSpace(ctx, ws, codec.SpaceSpec{Provider: "local", Model: "primary", Dim: 384})
	require.NoError(t, err)
	file, err := os.Open("../../plugin/embed/anisotropy_corpus.jsonl")
	require.NoError(t, err)
	defer file.Close()
	corpus, err := calibration.LoadCorpus(file)
	require.NoError(t, err)
	target := calibration.Target{Vault: "sample", Profile: calibration.Profile{SpaceID: reg.SpaceID, Dim: 384}, SampleRev: 1}
	stats := calibration.Stats{Mean: .2, Sigma: .1, Heads: 64, Domains: 20, Pairs: 24320, CIWidth: .02}
	stats.B = stats.Mean + 1.3*stats.Sigma
	for _, basis := range []calibration.Basis{calibration.ModelCorpusPrior, calibration.VaultCalibrated} {
		target.SampleRev++
		snap := calibration.Snapshot{Target: target, CorpusSHA256: corpus.SHA256(), EstimatorVersion: 1, Stats: stats, Basis: basis}
		require.NoError(t, f.SaveCalibrationSnapshot(ctx, ws, reg.SpaceID, snap))
		got, ok, err := f.CalibrationSnapshot(ctx, ws, reg.SpaceID)
		require.NoError(t, err)
		require.True(t, ok)
		floor, err := calibration.Resolve(target, calibration.Policy{}, got, calibration.Unavailable)
		require.NoError(t, err)
		require.Equal(t, basis, floor.Basis)
		require.Equal(t, stats.B, floor.B)
	}
	target.Profile.BundledBGEID = reg.SpaceID
	floor, err := calibration.Resolve(target, calibration.Policy{}, calibration.Snapshot{}, calibration.Unavailable)
	require.NoError(t, err)
	require.Equal(t, calibration.BundledProfile, floor.Basis)
	override := .42
	floor, err = calibration.Resolve(target, calibration.Policy{SemanticFloor: &override}, calibration.Snapshot{}, calibration.Unavailable)
	require.NoError(t, err)
	require.Equal(t, calibration.VaultOverride, floor.Basis)
	require.Equal(t, override, floor.B)
	f.check(t)
}

func TestTransferHistory(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	root := f.write(t, "root")
	f.clock.Advance(time.Hour)
	next, err := f.Evolve(ctx, ws, v2.EvolveInput{TargetID: root, NewConcept: "revision", NewContent: "new text"})
	require.NoError(t, err)
	other := f.write(t, "other")
	f.clock.Advance(time.Hour)
	combined, err := f.Consolidate(ctx, ws, v2.ConsolidateInput{SourceIDs: [][16]byte{next.SuccessorID, other}, Concept: "combined", Content: "summary"})
	require.NoError(t, err)
	peer := f.write(t, "peer")
	require.NoError(t, f.UpdateAssocWeight(ctx, ws, peer, combined.MergedID, .8, 9))
	f.clock.Advance(10 * time.Hour)
	_, err = f.DecayAssocWeights(ctx, ws, time.Hour, .05, .1)
	require.NoError(t, err)
	restored, err := f.RestoreArchivedEdges(ctx, ws, peer, 1)
	require.NoError(t, err)
	require.Len(t, restored, 1)
	keys := []storage.ULID{root, next.SuccessorID, other, combined.MergedID, peer}
	want, err := f.GetAssociations(ctx, ws, keys, 0)
	require.NoError(t, err)
	require.NotZero(t, want[peer][0].RestoredAt)
	require.NotEmpty(t, want[next.SuccessorID])
	f.clock.Advance(time.Hour)
	for _, mode := range []string{"clone", "merge", "import"} {
		t.Run(mode, func(t *testing.T) {
			dst := f.VaultPrefix(mode)
			switch mode {
			case "clone":
				_, err = f.CloneVaultData(ctx, ws, dst, nil)
			case "merge":
				_, err = f.MergeVaultData(ctx, ws, dst, nil)
			case "import":
				var buf bytes.Buffer
				_, err = f.ExportVaultData(ctx, ws, "sample", storage.ExportOpts{}, &buf)
				require.NoError(t, err)
				_, err = f.ImportVaultData(ctx, dst, mode, storage.ImportOpts{}, &buf)
			}
			require.NoError(t, err)
			require.Equal(t, int64(len(keys)), f.GetVaultCount(ctx, dst))
			got, err := f.GetAssociations(ctx, dst, keys, 0)
			require.NoError(t, err)
			require.Equal(t, want, got)
			v, err := f.Pin(ctx, dst)
			require.NoError(t, err)
			defer v.Close()
			for _, key := range keys[:3] {
				res, err := v.Lineage().Resolve(lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: f.clock.NowUnixNano()}, nil), key)
				require.NoError(t, err)
				require.Equal(t, combined.MergedID, res.ResolvedID)
			}
		})
	}
	f.check(t)
}

func TestTransferExistingTarget(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	src, shared := f.write(t, "source"), f.write(t, "shared")
	require.NoError(t, f.WriteAssociation(ctx, ws, src, shared, &storage.Association{RelType: storage.RelSupports, Weight: .8}))
	require.NoError(t, f.WriteOrdinal(ctx, ws, src, shared, 7))
	for _, mode := range []string{"merge", "import"} {
		t.Run(mode, func(t *testing.T) {
			dst := f.VaultPrefix(mode)
			_, err := f.WriteEngram(ctx, dst, &storage.Engram{ID: shared, Concept: "existing", Content: "target"})
			require.NoError(t, err)
			if mode == "merge" {
				_, err = f.MergeVaultData(ctx, ws, dst, nil)
			} else {
				var buf bytes.Buffer
				_, err = f.ExportVaultData(ctx, ws, "sample", storage.ExportOpts{}, &buf)
				require.NoError(t, err)
				_, err = f.ImportVaultData(ctx, dst, mode, storage.ImportOpts{}, &buf)
			}
			require.NoError(t, err)
			weight, err := f.GetAssocWeight(ctx, dst, src, shared)
			require.NoError(t, err)
			assert.Equal(t, float32(.8), weight)
			ordinal, ok, err := f.ReadOrdinal(ctx, dst, src, shared)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, int32(7), ordinal)
		})
	}
	f.check(t)
}

func TestTransferMinimalSpace(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	spec := codec.SpaceSpec{Provider: "local", Model: "primary", Dim: 2}
	reg, err := f.RegisterSpace(ctx, ws, spec)
	require.NoError(t, err)
	require.NoError(t, f.SetActiveSpacePtr(ctx, ws, codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: reg.SpaceID, Epoch: 1}, 0))
	key := f.write(t, "fruit", 1, 0)
	var buf bytes.Buffer
	_, err = f.ExportVaultData(ctx, ws, "sample", storage.ExportOpts{}, &buf)
	require.NoError(t, err)
	dst := f.VaultPrefix("copy")
	_, err = f.ImportVaultData(ctx, dst, "copy", storage.ImportOpts{}, &buf)
	require.NoError(t, err)
	_, ok, err := f.GetVector(ctx, dst, reg.SpaceID, key)
	require.NoError(t, err)
	require.True(t, ok)
	f.check(t)
}
