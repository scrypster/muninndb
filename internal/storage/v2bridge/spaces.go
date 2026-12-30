package v2bridge

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"time"

	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) LoadManifest(ws [8]byte) (storage.SpaceManifest, error) {
	m := storage.SpaceManifest{Specs: map[spaces.SpaceID]spaces.SpaceSpec{}, Configured: map[spaces.SpaceID]spaces.SpaceID{}, Frozen: map[spaces.SpaceID]time.Time{}}
	v, err := s.Pin(context.Background(), ws)
	if err != nil {
		return m, emptyVaultError(err)
	}
	defer v.Close()
	ptr, ok, err := v.ActiveSpacePtr()
	if err != nil || !ok {
		return m, err
	}
	m.State.Epoch = ptr.Epoch
	for dst, key := range map[*spaces.Space][32]byte{&m.State.Active: ptr.ServingSpaceID, &m.State.Desired: ptr.DesiredSpaceID, &m.State.Previous: ptr.PreviousSpaceID} {
		if key == [32]byte{} {
			continue
		}
		row, found, err := v.Vectors().GetSpaceSpec(key)
		if err != nil {
			return m, err
		}
		if !found || row.SpaceID() != key {
			return m, v2.ErrNotFound
		}
		spec := row.EngineSpec()
		sid, err := spec.ID()
		if err != nil {
			m.Legacy = true
			continue
		}
		*dst = spaces.Space{ID: sid, Dim: spec.Dim}
		m.Specs[sid] = spec
		m.Configured[sid] = sid
	}
	if !ptr.HasDesired {
		m.State.Desired = m.State.Active
	}
	if ptr.HasDesired {
		cursor, _, err := v.SpaceTransitionCursor(ptr.DesiredSpaceID)
		if err != nil {
			return m, err
		}
		m.State.Cursor, m.State.Enumerated = cursor.After, cursor.Enumerated
		for key, until := range cursor.Frozen {
			raw, err := hex.DecodeString(key)
			if err != nil || len(raw) != 32 {
				return m, codec.ErrMalformedPayload
			}
			m.Frozen[spaces.SpaceID(raw)] = until
		}
		if info := cursor.Progress; info != nil {
			m.Total, m.Completed, m.SampleRev = info.Total, info.Completed, info.SampleRev
			m.RepairMissing, m.RolledBackFrom = info.RepairMissing, info.RolledBackFrom
			for sid, configured := range info.Configured {
				m.Configured[sid] = configured
			}
		}
	}
	return m, nil
}

func (s *Store) SaveManifest(ctx context.Context, ws [8]byte, m storage.SpaceManifest, retired ...spaces.SpaceID) error {
	ptr, _, err := s.ActiveSpacePtr(ctx, ws)
	if err != nil {
		return err
	}
	var commands []v2.Prepared
	keys := make(map[spaces.SpaceID][32]byte)
	for sid, spec := range m.Specs {
		row, err := rt.StorageSpec(spec)
		if err != nil {
			return err
		}
		keys[sid] = row.SpaceID()
		cmd, err := v2.PrepareRegisterSpace(row)
		if err != nil {
			return err
		}
		commands = append(commands, cmd)
	}
	state := m.State
	active, desired, prev := keys[state.Active.ID], keys[state.Desired.ID], keys[state.Previous.ID]
	if active == [32]byte{} && ptr.HasServing {
		active = ptr.ServingSpaceID
	}
	if active != ptr.ServingSpaceID || desired != ptr.DesiredSpaceID || prev != ptr.PreviousSpaceID {
		next := codec.ActiveSpacePtr{HasServing: active != [32]byte{}, ServingSpaceID: active, HasDesired: desired != [32]byte{}, DesiredSpaceID: desired, HasPrevious: prev != [32]byte{}, PreviousSpaceID: prev, Epoch: ptr.Epoch + 1, UpdatedAtNs: s.clock.NowUnixNano()}
		change, err := v2.PrepareSetActiveSpacePtr(next, ptr.Epoch)
		if err != nil {
			return err
		}
		commands = append(commands, change)
	}
	info := &codec.SpaceProgress{Total: m.Total, Completed: m.Completed, SampleRev: m.SampleRev, RepairMissing: m.RepairMissing, RolledBackFrom: m.RolledBackFrom, Configured: map[[32]byte][32]byte{}}
	for sid, configured := range m.Configured {
		info.Configured[sid] = configured
	}
	cursor := v2.SpaceTransitionCursor{After: state.Cursor, Enumerated: state.Enumerated, Frozen: map[string]time.Time{}, Progress: info}
	for sid, until := range m.Frozen {
		if sid == (spaces.SpaceID{}) && m.Legacy && state.Previous.ID == sid && ptr.HasServing && active != ptr.ServingSpaceID {
			sid = ptr.ServingSpaceID
		}
		cursor.Frozen[hex.EncodeToString(sid[:])] = until
	}
	progress, err := v2.PrepareSetSpaceTransitionCursor(desired, &cursor)
	if err != nil {
		return err
	}
	commands = append(commands, progress)
	for _, id := range retired {
		if _, reused := m.Specs[id]; reused {
			continue
		}
		commands = append(commands, v2.PrepareReclaimSpace(id))
	}
	cmd, err := v2.PrepareSpaceUpdate(commands...)
	return s.write(ctx, ws, cmd, err)
}

func vectorFor(v v2.View, key id, space [32]byte) (codec.Vector, bool, error) {
	vec, found, err := v.Vectors().GetVector(space, key)
	if err != nil || !found {
		return vec, false, err
	}
	h, ok, err := v.Memories().GetHeader(key)
	return vec, ok && h.InputRev == vec.InputRev, err
}

func servingVector(v v2.View, key id) (codec.Vector, bool, error) {
	ptr, ok, err := v.ActiveSpacePtr()
	if err != nil || !ok || !ptr.HasServing {
		return codec.Vector{}, false, err
	}
	return vectorFor(v, key, ptr.ServingSpaceID)
}

func (s *Store) CallerEmbedding(ws [8]byte, k id) (bool, error) {
	v, err := s.Pin(context.Background(), ws)
	if err != nil {
		return false, emptyVaultError(err)
	}
	defer v.Close()
	vec, ok, err := servingVector(v, k)
	return ok && vec.Origin == codec.VectorOriginCaller, err
}

func legacyCallerSpaces(v v2.View, target codec.SpaceSpec) ([][32]byte, error) {
	ptr, _, err := v.ActiveSpacePtr()
	if err != nil || ptr.HasServing || ptr.DesiredSpaceID != target.SpaceID() {
		return nil, err
	}
	var legacy [][32]byte
	for _, model := range []string{"FloatVector", "AffineVector", "InlineVector", "SpaceVector"} {
		source := codec.SpaceSpec{Provider: "legacy", Model: model, Dim: target.Dim}
		key := source.SpaceID()
		_, found, err := v.Vectors().GetSpaceSpec(key)
		if err != nil {
			return nil, err
		}
		if found {
			legacy = append(legacy, key)
		}
	}
	return legacy, nil
}

func (s *Store) ReadVectors(ctx context.Context, ws [8]byte, spec spaces.SpaceSpec, visit func(string, spaces.Vector)) error {
	row, err := rt.StorageSpec(spec)
	if err != nil {
		return err
	}
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return err
	}
	defer v.Close()
	keys, err := allIDs(v)
	if err != nil {
		return err
	}
	sid := row.SpaceID()
	legacy, err := legacyCallerSpaces(v, row)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		vec, ok, err := vectorFor(v, k, sid)
		if err != nil {
			return err
		}
		if !ok {
			for _, key := range legacy {
				caller, found, err := vectorFor(v, k, key)
				if err != nil {
					return err
				}
				if found && caller.Origin == codec.VectorOriginCaller {
					vec, ok = caller, true
					break
				}
			}
		}
		if !ok {
			continue
		}
		e, err := readEngram(v, k)
		if err != nil {
			return err
		}
		hash := storage.EnrichmentInputHash(e)
		origin := spaces.Generated
		if vec.Origin == codec.VectorOriginCaller {
			origin = spaces.Caller
		} else if vec.Origin == codec.VectorOriginLegacyUnattributed {
			origin = spaces.LegacyUnattributed
		}
		visit(k.String(), spaces.Vector{Values: vec.ToFloat32(), Origin: origin, InputRev: binary.BigEndian.Uint64(hash[:])})
	}
	return nil
}

func (s *Store) StageVectors(ctx context.Context, ws [8]byte, spec spaces.SpaceSpec, vectors map[id]spaces.Vector) error {
	row, err := rt.StorageSpec(spec)
	if err != nil {
		return err
	}
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return err
	}
	defer v.Close()
	for k, vec := range vectors {
		e, err := readEngram(v, k)
		if err != nil {
			return err
		}
		if e == nil {
			return spaces.ErrNotReady
		}
		hash := storage.EnrichmentInputHash(e)
		if binary.BigEndian.Uint64(hash[:]) != vec.InputRev {
			return spaces.ErrNotReady
		}
		h, ok, err := v.Memories().GetHeader(k)
		if err != nil {
			return err
		}
		if !ok {
			return spaces.ErrNotReady
		}
		origin := codec.VectorOriginGenerated
		if vec.Origin == spaces.Caller {
			origin = codec.VectorOriginCaller
		}
		cmd, err := v2.PreparePutVector(k, row.SpaceID(), codec.Vector{InputRev: h.InputRev, Dim: row.Dim, Origin: origin, Codec: codec.VectorCodecRawFloat32, Float32: vec.Values}, v2.PriorityMaintenance)
		if err != nil {
			return err
		}
		if _, err = s.SubmitPinned(ctx, v.Stamp(), cmd); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) calibrationSpace(ws [8]byte, sid spaces.SpaceID) ([32]byte, error) {
	m, err := s.LoadManifest(ws)
	if err != nil {
		return [32]byte{}, err
	}
	row, err := rt.StorageSpec(m.Specs[sid])
	if err != nil {
		return [32]byte{}, err
	}
	return row.SpaceID(), nil
}

func (s *Store) ReadCalibration(ws [8]byte, sid spaces.SpaceID) (calibration.Snapshot, error) {
	key, err := s.calibrationSpace(ws, sid)
	if err != nil {
		return calibration.Snapshot{}, err
	}
	snap, ok, err := s.CalibrationSnapshot(context.Background(), ws, key)
	if ok {
		snap.Target.Vault, err = s.name(context.Background(), ws)
	}
	return snap, err
}

func (s *Store) WriteCalibration(ctx context.Context, ws [8]byte, sid spaces.SpaceID, snap calibration.Snapshot) error {
	key, err := s.calibrationSpace(ws, sid)
	if err != nil {
		return err
	}
	view, err := s.Pin(ctx, ws)
	if err != nil {
		return err
	}
	defer view.Close()
	stamp := view.Stamp()
	scope := prefix.EncodeScope(prefix.Scope{DatasetID: stamp.DatasetID, VaultID: stamp.VaultID, IncarnationID: stamp.IncarnationID})
	snap.Target.Vault = hex.EncodeToString(scope[:])
	cmd, err := v2.PrepareSaveCalibrationSnapshot(key, snap)
	if err != nil {
		return err
	}
	_, err = s.SubmitPinned(ctx, stamp, cmd)
	return err
}

func prepareServing(ptr codec.ActiveSpacePtr, width int) ([32]byte, []v2.Prepared, error) {
	if ptr.HasServing {
		return ptr.ServingSpaceID, nil, nil
	}
	if width <= 0 || width > 65535 {
		return [32]byte{}, nil, codec.ErrInvalidVector
	}
	spec, err := rt.StorageSpec(spaces.EmbeddedSpec(width))
	if err != nil {
		return [32]byte{}, nil, err
	}
	return prepareInitialSpace(spec)
}

func prepareInitialSpace(spec codec.SpaceSpec) ([32]byte, []v2.Prepared, error) {
	register, err := v2.PrepareRegisterSpace(spec)
	if err != nil {
		return [32]byte{}, nil, err
	}
	key := spec.SpaceID()
	return key, []v2.Prepared{register, v2.PrepareInitializeSpace(key)}, nil
}
