package calibration

import (
	"math"
	"slices"
)

type OrdinaryWrite struct {
	Sequence           uint64
	EarlierNeighborMax float64
}

type TwinThreshold struct {
	Value             float64
	Source            string
	Training, Holdout int
	GuardStatus       string
	Share             float64
}

func (t TwinThreshold) ShadowOnly() bool { return t.GuardStatus != "ok" }

func validCosine(score float64) bool {
	return score >= -1 && score <= 1
}

func GuardVerdict(maxima []float64, threshold float64) (string, float64) {
	if !validCosine(threshold) {
		return "invalid_sample", 0
	}
	count := 0
	for _, score := range maxima {
		if !validCosine(score) {
			return "invalid_sample", 0
		}
		if score >= threshold {
			count++
		}
	}
	if len(maxima) < 500 {
		return "cold_start", 0
	}
	share := float64(count) / float64(len(maxima))
	if share > 0.05 {
		return "too_homogeneous", share
	}
	return "ok", share
}

func ResolveTwin(profile Profile, override *float64, ordinary []OrdinaryWrite) TwinThreshold {
	ordinary = ordinary[max(0, len(ordinary)-2000):]
	scores := make([]float64, len(ordinary))
	for i, w := range ordinary {
		if (i > 0 && w.Sequence <= ordinary[i-1].Sequence) || !validCosine(w.EarlierNeighborMax) {
			return TwinThreshold{GuardStatus: "invalid_sample"}
		}
		scores[i] = w.EarlierNeighborMax
	}
	t := TwinThreshold{GuardStatus: "cold_start"}
	switch {
	case override != nil:
		t.Source = "override"
		t.Value = max(0.50, min(0.999, *override))
		if math.IsNaN(t.Value) {
			t.Value = 0.999
		}
	case profile.bundled():
		t.Source = "model_hint:bge-small-en-v1.5"
		t.Value = 0.93
	default:
		t.Training = len(scores) / 2
		if t.Training < 500 {
			return t
		}
		training := scores[:t.Training]
		scores = scores[t.Training:]
		slices.Sort(training)
		cutoff := training[len(training)-1-len(training)/50]
		t.Value = 0.50
		if cutoff >= t.Value {
			t.Value = math.Nextafter(cutoff, 1)
		}
		if t.Value > 0.999 {
			return TwinThreshold{Training: t.Training, GuardStatus: "too_homogeneous"}
		}
		t.Source = "estimated"
	}
	holdout := scores[max(0, len(scores)-1000):]
	t.Holdout = len(holdout)
	t.GuardStatus, t.Share = GuardVerdict(holdout, t.Value)
	return t
}
