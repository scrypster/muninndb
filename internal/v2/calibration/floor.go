package calibration

import (
	"errors"
	"fmt"
	"math"
)

type Profile struct {
	SpaceID      [32]byte
	Dim          int
	BundledBGEID [32]byte
}

func (p Profile) bundled() bool {
	return p.Dim == 384 && p.SpaceID != ([32]byte{}) && p.SpaceID == p.BundledBGEID
}

type Target struct {
	Vault                  string
	Profile                Profile
	ProviderGen, SampleRev uint64
}

type Policy struct {
	SemanticFloor           *float64
	ModelCorpusPriorEnabled *bool
}

func (p Policy) priorEnabled() bool {
	return p.ModelCorpusPriorEnabled == nil || *p.ModelCorpusPriorEnabled
}

type Basis string

const (
	VaultOverride    Basis = "vault_override"
	FloorDisabled    Basis = "semantic_floor_disabled"
	BundledProfile   Basis = "bundled_profile"
	VaultCalibrated  Basis = "vault_calibrated"
	ModelCorpusPrior Basis = "model_corpus_prior"
	NoModelBaseline  Basis = "no_model_baseline"
)

type Status string

const (
	Ready       Status = "ready"
	Pending     Status = "pending"
	Disabled    Status = "disabled"
	Unavailable Status = "unavailable"
)

type Snapshot struct {
	Target           Target
	CorpusSHA256     [32]byte
	EstimatorVersion int
	Basis            Basis
	Stats            Stats
}

func (t Target) sameGeneration(other Target) bool {
	return t.Vault == other.Vault && t.Profile == other.Profile && t.ProviderGen == other.ProviderGen
}

func (s Snapshot) valid(target Target) bool {
	if !s.Target.sameGeneration(target) || s.Target.SampleRev > target.SampleRev {
		return false
	}
	if s.EstimatorVersion != estimatorVersion || fmt.Sprintf("%x", s.CorpusSHA256) != corpusDigest {
		return false
	}
	v := s.Stats
	if !(v.B >= 0 && v.B < 1 && v.Pairs > 0 && v.Sigma > 0 && v.Mean >= -1 && v.Mean <= 1 && v.B == v.Mean+1.3*v.Sigma) {
		return false
	}
	switch s.Basis {
	case VaultCalibrated:
		return v.Heads >= minHeads && v.Heads <= maxHeads && v.Domains >= 12 && v.CIWidth >= 0 && v.CIWidth <= 0.06
	case ModelCorpusPrior:
		return v.Pairs == 24320 && v.Domains == 20
	}
	return false
}

type Floor struct {
	B                  float64
	Basis              Basis
	Status             Status
	RelevanceBand      string
	RelevanceBandBasis Basis
}

func (f Floor) Rescale(cosine float64) float64 {
	return max(0, min(1, (cosine-f.B)/(1-f.B)))
}

func (f Floor) AllowWeakOnlyAbstention() bool { return f.Status == Ready }

func Resolve(target Target, p Policy, s Snapshot, status Status) (Floor, error) {
	if target.Profile.Dim < 1 || target.Profile.Dim > math.MaxUint16 || target.Profile.SpaceID == ([32]byte{}) {
		return Floor{}, errors.New("invalid serving space")
	}
	f := Floor{Basis: NoModelBaseline, Status: status, RelevanceBand: "uncalibrated", RelevanceBandBasis: NoModelBaseline}
	if status != Pending && status != Disabled {
		f.Status = Unavailable
	}
	if p.SemanticFloor != nil {
		b := *p.SemanticFloor
		if !(b >= 0 && b < 1) {
			return f, errors.New("semantic_floor must be in [0, 1)")
		}
		if b == 0 {
			f.Status = Disabled
			f.Basis = FloorDisabled
			f.RelevanceBandBasis = FloorDisabled
			return f, nil
		}
		return Floor{B: b, Basis: VaultOverride, Status: Ready}, nil
	}
	if target.Profile.bundled() {
		return Floor{B: 0.520, Basis: BundledProfile, Status: Ready}, nil
	}
	if s.valid(target) && (s.Basis == VaultCalibrated || p.priorEnabled()) {
		return Floor{B: s.Stats.B, Basis: s.Basis, Status: Ready}, nil
	}
	if !p.priorEnabled() && status != Pending {
		f.Status = Disabled
	}
	return f, nil
}
