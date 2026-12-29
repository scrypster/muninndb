package calibration

import (
	"math"
	"testing"
)

func TestExactProfileAndOverridePrecedence(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 0)
	f.target.Profile = Profile{SpaceID: [32]byte{1}, BundledBGEID: [32]byte{1}, Dim: 384}
	for _, tc := range []struct {
		override *float64
		b        float64
		basis    Basis
	}{
		{nil, 0.520, BundledProfile},
		{new(0.0), 0, FloorDisabled},
		{new(0.4), 0.4, VaultOverride},
	} {
		f.policy.SemanticFloor = tc.override
		f.run(t, c)
		floor, err := Resolve(f.target, f.policy, Snapshot{}, Pending)
		if err != nil || floor.B != tc.b || floor.Basis != tc.basis || floor.AllowWeakOnlyAbstention() != (tc.b > 0) {
			t.Fatalf("floor %+v, error %v", floor, err)
		}
		if math.Abs(floor.Rescale((1+tc.b)/2)-0.5) > 1e-12 {
			t.Fatalf("incorrect scaling for %+v", floor)
		}
	}
	if f.queries.Load() != 0 {
		t.Fatal("probed despite known floor")
	}
	f.target.Profile.SpaceID[31]++
	floor, err := Resolve(f.target, Policy{}, Snapshot{}, Pending)
	if err != nil || floor.Basis != NoModelBaseline {
		t.Fatalf("used hint for a different space: %+v", floor)
	}
	for _, invalid := range []float64{-1, 1, math.NaN()} {
		if _, err := Resolve(f.target, Policy{SemanticFloor: &invalid}, Snapshot{}, Pending); err == nil {
			t.Fatalf("accepted %v", invalid)
		}
	}
}

func TestIdentityUntilValidBaseline(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 0)
	prior := f.run(t, c)
	floor, err := Resolve(f.target, Policy{}, prior, Pending)
	if err != nil || floor.Basis != ModelCorpusPrior || !floor.AllowWeakOnlyAbstention() {
		t.Fatalf("valid prior %+v, %v", floor, err)
	}
	stale := prior
	stale.Target.SampleRev++
	for _, tc := range []struct {
		stored Snapshot
		policy Policy
		status Status
	}{
		{Snapshot{}, Policy{}, Pending},
		{stale, Policy{}, Unavailable},
		{prior, Policy{ModelCorpusPriorEnabled: new(false)}, Disabled},
	} {
		floor, err := Resolve(f.target, tc.policy, tc.stored, tc.status)
		if err != nil || floor.Status != tc.status || floor.B != 0 || floor.Rescale(.42) != .42 || floor.RelevanceBand != "uncalibrated" || floor.RelevanceBandBasis != "no_model_baseline" || floor.AllowWeakOnlyAbstention() {
			t.Fatalf("unexpected floor %+v, %v", floor, err)
		}
	}
}

func TestTwinDisjointGuardAtBudget(t *testing.T) {
	writes := make([]OrdinaryWrite, 1000)
	for i := range writes {
		writes[i] = OrdinaryWrite{uint64(i + 1), 0.2}
	}
	for i := range 10 {
		writes[i].EarlierNeighborMax = 0.98
	}
	writes[10].EarlierNeighborMax = 0.75
	for i := range 25 {
		writes[500+i].EarlierNeighborMax = 0.96
	}
	pass := ResolveTwin(Profile{}, nil, writes)
	if pass.Value != math.Nextafter(.75, 1) || pass.Training != 500 || pass.Holdout != 500 || pass.Share != 0.05 || pass.ShadowOnly() {
		t.Fatalf("25/500 %+v", pass)
	}
	writes[525].EarlierNeighborMax = pass.Value
	veto := ResolveTwin(Profile{}, nil, writes)
	if veto.Value != pass.Value || veto.Share != 0.052 || !veto.ShadowOnly() {
		t.Fatalf("26/500 %+v", veto)
	}
	if got := ResolveTwin(Profile{}, nil, writes[:999]); !got.ShadowOnly() || got.Value != 0 {
		t.Fatalf("short sample %+v", got)
	}
	for i := range 11 {
		writes[i].EarlierNeighborMax = 0.999
	}
	if got := ResolveTwin(Profile{}, nil, writes); !got.ShadowOnly() || got.Value != 0 {
		t.Fatalf("no feasible threshold %+v", got)
	}
}

func TestTwinUsesLatestOrdinaryWritesAndClampedHints(t *testing.T) {
	writes := make([]OrdinaryWrite, 3000)
	for i := range writes {
		writes[i].Sequence = uint64(i + 1)
		if i < 1000 {
			writes[i].EarlierNeighborMax = 1
		}
	}
	got := ResolveTwin(Profile{}, nil, writes)
	if got.Value != 0.5 || got.Training != 1000 || got.Holdout != 1000 || got.ShadowOnly() {
		t.Fatalf("bounded sample %+v", got)
	}
	bundled := Profile{Dim: 384, SpaceID: [32]byte{1}, BundledBGEID: [32]byte{1}}
	for _, tc := range []struct {
		override *float64
		want     float64
	}{
		{nil, .93}, {new(.4), .5}, {new(.72), .72}, {new(1.0), .999}, {new(math.NaN()), .999},
	} {
		got := ResolveTwin(bundled, tc.override, writes)
		if got.Value != tc.want || got.Training != 0 || got.ShadowOnly() {
			t.Fatalf("hint %+v", got)
		}
	}
	writes[2999].Sequence = writes[2998].Sequence
	if got := ResolveTwin(Profile{}, nil, writes); !got.ShadowOnly() {
		t.Fatal("repeated sequence counted twice")
	}
}

func TestSnapshotSurvivesOnlyForwardSampleRevisions(t *testing.T) {
	for _, n := range []int{0, 64} {
		f, c := setup(t, StandaloneBackground, n)
		s := f.run(t, c)
		current := f.target
		current.SampleRev++
		floor, err := Resolve(current, Policy{}, s, Pending)
		if err != nil || floor.Status != Ready || floor.Basis != s.Basis || floor.B != s.Stats.B {
			t.Errorf("%s lost on new writes: %+v, %v", s.Basis, floor, err)
		}
		for _, change := range []func(*Snapshot){
			func(s *Snapshot) { s.Target.Vault = "other" },
			func(s *Snapshot) { s.Target.Profile.SpaceID[0]++ },
			func(s *Snapshot) { s.Target.ProviderGen++ },
			func(s *Snapshot) { s.Target.SampleRev = current.SampleRev + 1 },
			func(s *Snapshot) { s.Stats.Sigma = 0; s.Stats.B = s.Stats.Mean },
		} {
			invalid := s
			invalid.Target = current
			change(&invalid)
			if got, err := Resolve(current, Policy{}, invalid, Pending); err != nil || got.Basis != NoModelBaseline {
				t.Errorf("accepted %+v: %+v, %v", invalid, got, err)
			}
		}
	}
}

func TestInvalidTwinSamplesStayShadowOnly(t *testing.T) {
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 1.01, -1.01} {
		writes := make([]OrdinaryWrite, 1000)
		for i := range writes {
			writes[i] = OrdinaryWrite{uint64(i + 1), bad}
		}
		for _, count := range []int{1000, 1} {
			for i := range len(writes) - count {
				writes[i].EarlierNeighborMax = 0.2
			}
			if got := ResolveTwin(Profile{}, nil, writes); got.GuardStatus != "invalid_sample" || !got.ShadowOnly() || got.Value != 0 {
				t.Errorf("%d scores of %v: %+v", count, bad, got)
			}
		}
		maxima := make([]float64, 500)
		if status, share := GuardVerdict(maxima, bad); status != "invalid_sample" || share != 0 {
			t.Errorf("threshold %v: %s %v", bad, status, share)
		}
		maxima[499] = bad
		if status, share := GuardVerdict(maxima, 0.5); status != "invalid_sample" || share != 0 {
			t.Errorf("score %v: %s %v", bad, status, share)
		}
	}
}
