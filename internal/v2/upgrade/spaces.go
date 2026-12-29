package upgrade

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble"
	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/vmihailenco/msgpack/v5"
)

type importManifest struct {
	ptr       codec.ActiveSpacePtr
	keys      map[spaces.SpaceID][32]byte
	snapshots map[[32]byte]calibration.Snapshot
	cursor    []byte
}

func decodeSpaceRow(raw []byte, dst any) error {
	reader := bytes.NewReader(raw)
	dec := msgpack.NewDecoder(reader)
	dec.DisallowUnknownFields(true)
	if err := dec.Decode(dst); err != nil || reader.Len() != 0 {
		return codec.ErrMalformedPayload
	}
	return nil
}

func (v *importVault) loadManifest(source pebble.Reader, ws [8]byte) error {
	raw, err := get(source, keys.SpaceManifestKey(ws))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	m, err := decodeSpaceManifest(raw)
	if err != nil {
		return err
	}
	s := m.State
	dst := &importManifest{keys: make(map[spaces.SpaceID][32]byte), snapshots: make(map[[32]byte]calibration.Snapshot)}
	for id, spec := range m.Specs {
		converted, err := rt.StorageSpec(spec)
		if err != nil {
			return err
		}
		key := converted.SpaceID()
		dst.keys[id] = key
		v.spaces[key] = converted
	}
	dst.ptr = codec.ActiveSpacePtr{
		HasServing: s.Active.ID != (spaces.SpaceID{}), ServingSpaceID: dst.keys[s.Active.ID],
		HasDesired: true, DesiredSpaceID: dst.keys[s.Desired.ID],
		HasPrevious: s.Previous.ID != (spaces.SpaceID{}), PreviousSpaceID: dst.keys[s.Previous.ID],
		Epoch: s.Epoch,
	}
	frozen := make(map[string]any, len(m.Frozen))
	for id, until := range m.Frozen {
		frozen[hex.EncodeToString(id[:])] = until
	}
	var buf bytes.Buffer
	enc := msgpack.NewEncoder(&buf).SetSortMapKeys(true)
	if err := enc.Encode(map[string]any{"After": s.Cursor, "Enumerated": s.Enumerated, "Frozen": frozen}); err != nil {
		return err
	}
	dst.cursor = buf.Bytes()
	v.manifest = dst
	return nil
}

func (m *importManifest) write(scope prefix.Scope, out rowSink) error {
	if err := out.at(prefix.ActiveSpacePtrKey(scope))(codec.EncodeActiveSpacePtr(m.ptr)); err != nil {
		return err
	}
	key := scoped(scope, prefix.VaultPrivateState, prefix.KindPrivSpaceTransitionCursor)
	return out.fields(append(key, m.ptr.DesiredSpaceID[:]...), m.cursor)
}

func (v *importVault) importCalibration(r Record) error {
	var snap calibration.Snapshot
	id := spaces.SpaceID(r.Fields[0])
	if v.manifest == nil || json.Unmarshal(r.SourceValue, &snap) != nil || !codec.ValidCalibrationSnapshot(snap) {
		return errors.New("invalid legacy calibration snapshot")
	}
	key, ok := v.manifest.keys[id]
	if !ok || snap.Target.Vault != v.name || snap.Target.Profile.SpaceID != id || snap.Target.Profile.Dim != int(v.spaces[key].Dim) {
		return errors.New("legacy calibration target mismatch")
	}
	scope := prefix.EncodeScope(v.scope)
	snap.Target.Vault = hex.EncodeToString(scope[:])
	v.manifest.snapshots[key] = snap
	return nil
}

func (t *productionTarget) spaceVector(v *importVault, r Record, out rowSink) error {
	space, id := spaces.SpaceID(r.Fields[0]), memoryID(r.Fields[1])
	raw, err := get(t.source, keys.EngramKey([8]byte(r.Vault), id))
	if errors.Is(err, pebble.ErrNotFound) {
		return t.seal(r, out)
	}
	if err != nil {
		return err
	}
	var src spaces.Vector
	if err := decodeSpaceRow(r.SourceValue, &src); err != nil {
		return err
	}
	var key [32]byte
	dim := len(src.Values)
	if space != (spaces.SpaceID{}) {
		if v.manifest == nil {
			return errors.New("missing staged vector manifest")
		}
		key = v.manifest.keys[space]
		dim = int(v.spaces[key].Dim)
	}
	if err := spaces.ValidateVector(dim, src.Values); err != nil {
		return err
	}
	if space == (spaces.SpaceID{}) {
		spec := codec.SpaceSpec{Provider: "legacy", Model: r.Family, Dim: uint16(dim)}
		key = spec.SpaceID()
		v.spaces[key] = spec
	}
	t.vectorSeq++
	vec := codec.Vector{
		InputRev: src.InputRev, VectorSeq: t.vectorSeq, Dim: uint16(dim),
		Codec: codec.VectorCodecRawFloat32, Float32: src.Values,
	}
	switch src.Origin {
	case spaces.Generated:
		vec.Origin = codec.VectorOriginGenerated
	case spaces.Caller:
		vec.Origin = codec.VectorOriginCaller
	case spaces.LegacyUnattributed:
		vec.Origin = codec.VectorOriginLegacyUnattributed
	default:
		return codec.ErrInvalidVector
	}
	e, err := erf.DecodeAt(id, raw)
	if err != nil {
		return err
	}
	hash := storage.EnrichmentInputHash(&storage.Engram{Concept: e.Concept, Content: e.Content})
	if src.InputRev == binary.BigEndian.Uint64(hash[:]) {
		vec.InputRev = 1
	}
	return t.uniqueRows(r, out).at(prefix.VectorKey(v.scope, key, id))(codec.EncodeVector(vec))
}
