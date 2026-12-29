package codec

import (
	"bytes"
	"math"
	"time"

	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

func (s SpaceSpec) EngineSpec() spaces.SpaceSpec {
	return spaces.SpaceSpec{Provider: s.Provider, EndpointID: s.EndpointID, Model: s.Model, Revision: s.ModelRev, Dim: int(s.Dim), Pooling: s.Pooling, QueryPrefix: s.QueryPrefix, PassagePrefix: s.PassagePrefix, Truncation: s.Truncation, Normalization: s.Normalization, Quantization: s.Quantization}
}

type SpaceProgress struct {
	Total, Completed int
	SampleRev        uint64
	RolledBackFrom   [32]byte
	RepairMissing    bool
	Configured       map[[32]byte][32]byte
}
type SpaceTransitionCursor struct {
	Progress   *SpaceProgress `msgpack:",omitempty"`
	After      string
	Enumerated bool
	Frozen     map[string]time.Time
}

type SpaceObligation struct {
	ID          [16]byte
	InputRev    uint64
	Epoch       uint64
	AwaitCaller bool
}

func (job SpaceObligation) ValidFor(id [16]byte) bool {
	return id != [16]byte{} && job.ID == id && job.InputRev != 0 && job.Epoch != 0
}

func (p ActiveSpacePtr) Valid() bool {
	return p.Epoch != 0 && (p.HasServing || p.HasDesired) &&
		p.HasServing == (p.ServingSpaceID != [32]byte{}) &&
		p.HasDesired == (p.DesiredSpaceID != [32]byte{}) &&
		p.HasPrevious == (p.PreviousSpaceID != [32]byte{})
}

func validatePrivateSpaceValue(key, raw []byte) error {
	payload, err := DecodeImportedFields(key, raw)
	if err != nil {
		return err
	}
	tail := key[prefix.VaultKindPrefixLen:]
	space := [32]byte(tail)
	if space == [32]byte{} {
		return ErrMalformedPayload
	}
	reader := bytes.NewReader(payload)
	dec := msgpack.NewDecoder(reader)
	dec.DisallowUnknownFields(true)
	decode := func(dst any, fields byte) error {
		if len(payload) == 0 || payload[0] != msgpcode.FixedMapLow|fields || dec.Decode(dst) != nil || reader.Len() != 0 {
			return ErrMalformedPayload
		}
		return nil
	}
	switch key[prefix.VaultKindPrefixLen-1] {
	case prefix.KindPrivSpaceObligation:
		var job SpaceObligation
		if decode(&job, 4) != nil || !job.ValidFor([16]byte(tail[prefix.Hash32Len:])) {
			return ErrMalformedPayload
		}
	case prefix.KindPrivSpaceTransitionCursor:
		if len(payload) > 0 && payload[0] == msgpcode.FixedMapLow|4 {
			return decode(&SpaceTransitionCursor{}, 4)
		}
		return decode(&SpaceTransitionCursor{}, 3)
	case prefix.KindPrivCalibrationSnapshot:
		var snapshot calibration.Snapshot
		if decode(&snapshot, 5) != nil {
			return ErrMalformedPayload
		}
		if !ValidCalibrationSnapshot(snapshot) && !importedBaseline(space, snapshot) {
			return ErrMalformedPayload
		}
	default:
		return ErrPrefixKindMismatch
	}
	return nil
}

func importedBaseline(space [32]byte, snapshot calibration.Snapshot) bool {
	dim := snapshot.Target.Profile.Dim
	if snapshot.Target.Vault == "" || dim < 1 || dim > math.MaxUint16 {
		return false
	}
	return snapshot == (calibration.Snapshot{
		Target: calibration.Target{Vault: snapshot.Target.Vault, Profile: calibration.Profile{SpaceID: space, Dim: dim}},
		Basis:  calibration.NoModelBaseline,
	})
}

func ValidCalibrationSnapshot(snapshot calibration.Snapshot) bool {
	if snapshot.Target.SampleRev == 0 || snapshot.Basis != calibration.ModelCorpusPrior && snapshot.Basis != calibration.VaultCalibrated {
		return false
	}
	floor, err := calibration.Resolve(snapshot.Target, calibration.Policy{}, snapshot, calibration.Unavailable)
	return err == nil && floor.Status == calibration.Ready && floor.Basis == snapshot.Basis
}
