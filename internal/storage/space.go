package storage

import (
	"errors"
	"time"

	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/vmihailenco/msgpack/v5"
)

const SpaceBatchLimit = 4 << 20

type SpaceManifest struct {
	State            spaces.State
	Specs            map[spaces.SpaceID]spaces.SpaceSpec
	Frozen           map[spaces.SpaceID]time.Time
	Configured       map[spaces.SpaceID]spaces.SpaceID
	RolledBackFrom   spaces.SpaceID
	Total, Completed int
	SampleRev        uint64
	Legacy           bool
	RepairMissing    bool
}

type InitialSpace struct{ Native *SpaceManifest }

func ActiveManifest(active spaces.Space, spec spaces.SpaceSpec, configured spaces.SpaceID) SpaceManifest {
	return SpaceManifest{
		State:      spaces.State{Active: active, Desired: active, Epoch: 1},
		Specs:      map[spaces.SpaceID]spaces.SpaceSpec{active.ID: spec},
		Configured: map[spaces.SpaceID]spaces.SpaceID{active.ID: configured},
		Frozen:     make(map[spaces.SpaceID]time.Time),
	}
}

func readManifest(raw []byte, model string, width int, identify func(spaces.SpaceSpec) (spaces.SpaceID, error)) (*SpaceManifest, error) {
	if raw == nil {
		return nil, nil
	}
	var m SpaceManifest
	if err := msgpack.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	active := m.State.Active
	if active.ID == (spaces.SpaceID{}) {
		return nil, nil
	}
	spec := m.Specs[active.ID]
	id, err := identify(spec)
	config := m.Configured[active.ID]
	if err != nil || id != active.ID || config == (spaces.SpaceID{}) || spec.Dim != active.Dim || width != 0 && width != spec.Dim || model != "" && model != spec.Model {
		return nil, errors.New("incompatible active embedding space")
	}
	out := ActiveManifest(active, spec, config)
	return &out, nil
}
