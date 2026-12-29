package storage

import (
	"bytes"
	"errors"
	"unsafe"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/vmihailenco/msgpack/v5"
)

type SpaceTransitionCursor = codec.SpaceTransitionCursor
type SpaceObligation = codec.SpaceObligation

type spaceRow interface {
	codec.ActiveSpacePtr | SpaceTransitionCursor | SpaceObligation | calibration.Snapshot
}

type preparedSpaceRow[T spaceRow] struct {
	kind        commandKind
	space       [32]byte
	id          [16]byte
	expectedRev uint64
	encoded     []byte
}

type PreparedSetActiveSpacePtr = preparedSpaceRow[codec.ActiveSpacePtr]
type PreparedSetSpaceTransitionCursor = preparedSpaceRow[SpaceTransitionCursor]
type PreparedSetSpaceObligation = preparedSpaceRow[SpaceObligation]
type PreparedSaveCalibrationSnapshot = preparedSpaceRow[calibration.Snapshot]

func (p *preparedSpaceRow[T]) isPrepared() bool                { return p != nil && p.kind != 0 }
func (p *preparedSpaceRow[T]) preparedKind() commandKind       { return p.kind }
func (p *preparedSpaceRow[T]) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *preparedSpaceRow[T]) priority() PriorityClass         { return PriorityMaintenance }
func (p *preparedSpaceRow[T]) estimatedBytes() int64 {
	return int64(unsafe.Sizeof(*p)) + int64(len(p.encoded))
}
func (p *preparedSpaceRow[T]) cloneOwned() Prepared {
	cp := *p
	cp.encoded = bytes.Clone(p.encoded)
	return &cp
}

func PrepareSetActiveSpacePtr(ptr codec.ActiveSpacePtr, expectedRev uint64) (*PreparedSetActiveSpacePtr, error) {
	if ptr.Epoch != expectedRev+1 || !ptr.Valid() {
		return nil, ErrInvalidRequest
	}
	raw, err := codec.EncodeActiveSpacePtr(ptr)
	if err != nil {
		return nil, err
	}
	return &PreparedSetActiveSpacePtr{kind: cmdSetActiveSpacePtr, expectedRev: expectedRev, encoded: raw}, nil
}

func cursorKey(scope prefix.Scope, space [32]byte) []byte {
	return append(prefix.VaultKindRange(prefix.VaultPrivateState, scope, prefix.KindPrivSpaceTransitionCursor).Lower, space[:]...)
}

func preparePrivate[T spaceRow](kind commandKind, space [32]byte, id [16]byte, value *T, key []byte) (*preparedSpaceRow[T], error) {
	if space == ([32]byte{}) {
		return nil, ErrInvalidRequest
	}
	p := &preparedSpaceRow[T]{kind: kind, space: space, id: id}
	if value == nil {
		return p, nil
	}
	raw, err := msgpack.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(key)+len(raw)+codec.EnvelopeOverheadBytes+2 > codec.MaxSingleRowBytes {
		return nil, ErrTooLarge
	}
	p.encoded, err = codec.EncodeImportedFields(key, raw)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func PrepareSetSpaceTransitionCursor(space [32]byte, cursor *SpaceTransitionCursor) (*PreparedSetSpaceTransitionCursor, error) {
	return preparePrivate(cmdSetSpaceTransitionCursor, space, [16]byte{}, cursor, cursorKey(prefix.Scope{}, space))
}

func PrepareSetSpaceObligation(space [32]byte, id [16]byte, job *SpaceObligation) (*PreparedSetSpaceObligation, error) {
	if id == ([16]byte{}) || job != nil && !job.ValidFor(id) {
		return nil, ErrInvalidRequest
	}
	return preparePrivate(cmdSetSpaceObligation, space, id, job, prefix.SpaceObligationKey(prefix.Scope{}, space, id))
}

func PrepareSaveCalibrationSnapshot(space [32]byte, snapshot calibration.Snapshot) (*PreparedSaveCalibrationSnapshot, error) {
	if !codec.ValidCalibrationSnapshot(snapshot) {
		return nil, ErrInvalidRequest
	}
	return preparePrivate(cmdSaveCalibrationSnapshot, space, [16]byte{}, &snapshot, prefix.CalibrationSnapshotKey(prefix.Scope{}, space))
}

type PreparedSpaceUpdate struct {
	changes []Prepared
	bytes   int64
}

func (p *PreparedSpaceUpdate) isPrepared() bool                { return p != nil && len(p.changes) > 0 }
func (p *PreparedSpaceUpdate) preparedKind() commandKind       { return cmdSpaceUpdate }
func (p *PreparedSpaceUpdate) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedSpaceUpdate) priority() PriorityClass         { return PriorityMaintenance }
func (p *PreparedSpaceUpdate) estimatedBytes() int64           { return p.bytes }
func (p *PreparedSpaceUpdate) cloneOwned() Prepared {
	cp := *p
	cp.changes = make([]Prepared, len(p.changes))
	for i, c := range p.changes {
		cp.changes[i] = c.cloneOwned()
	}
	return &cp
}

func PrepareSpaceUpdate(changes ...Prepared) (*PreparedSpaceUpdate, error) {
	p := &PreparedSpaceUpdate{bytes: int64(unsafe.Sizeof(PreparedSpaceUpdate{}))}
	if len(changes) == 0 {
		return nil, ErrInvalidRequest
	}
	for _, c := range changes {
		if c == nil || !c.isPrepared() {
			return nil, ErrInvalidRequest
		}
		switch c.(type) {
		case *PreparedRegisterSpace, *PreparedSetActiveSpacePtr, *PreparedSetSpaceTransitionCursor, *PreparedSetSpaceObligation, *mutation[spaces.SpaceID]:
		default:
			return nil, ErrInvalidRequest
		}
		p.bytes = addSaturatingBytes(p.bytes, c.estimatedBytes()+int64(unsafe.Sizeof(c)))
		p.changes = append(p.changes, c.cloneOwned())
	}
	return p, nil
}

func checkSpace(scratch *cmdScratch, scope prefix.Scope, space [32]byte) error {
	raw, found, err := scratch.Get(prefix.SpaceSpecKey(scope, space))
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	spec, err := codec.DecodeSpaceSpec(raw)
	if err != nil {
		return err
	}
	if spec.IsDimensionStub() || spec.SpaceID() != space {
		return ErrInvalidRequest
	}
	return nil
}

func setActiveSpace(scratch *cmdScratch, scope prefix.Scope, p *PreparedSetActiveSpacePtr) error {
	key := prefix.ActiveSpacePtrKey(scope)
	raw, found, err := scratch.Get(key)
	if err != nil {
		return err
	}
	var current codec.ActiveSpacePtr
	if found {
		current, err = codec.DecodeActiveSpacePtr(raw)
		if err != nil {
			return err
		}
	}
	if current.Epoch != p.expectedRev {
		return ErrConflict
	}
	next, err := codec.DecodeActiveSpacePtr(p.encoded)
	if err != nil {
		return err
	}
	for _, space := range [][32]byte{next.ServingSpaceID, next.DesiredSpaceID, next.PreviousSpaceID} {
		if space != ([32]byte{}) {
			if err := checkSpace(scratch, scope, space); err != nil {
				return err
			}
		}
	}
	scratch.Set(key, p.encoded)
	return nil
}

func setPrivate(scratch *cmdScratch, key, encoded []byte) error {
	if encoded == nil {
		scratch.Delete(key)
	} else {
		scratch.Set(key, encoded)
	}
	return nil
}

func saveCalibration(scratch *cmdScratch, scope prefix.Scope, p *PreparedSaveCalibrationSnapshot) error {
	key := prefix.CalibrationSnapshotKey(scope, p.space)
	raw, found, err := scratch.Get(key)
	if err != nil {
		return err
	}
	if found {
		previous, err := decodePrivate[calibration.Snapshot](key, raw)
		if err != nil {
			return err
		}
		next, err := decodePrivate[calibration.Snapshot](key, p.encoded)
		if err != nil {
			return err
		}
		demotes := previous.Basis == calibration.VaultCalibrated && next.Basis == calibration.ModelCorpusPrior && previous.Target.ProviderGen == next.Target.ProviderGen
		if next.Target.ProviderGen < previous.Target.ProviderGen || previous.Target.SampleRev >= next.Target.SampleRev || demotes {
			return ErrConflict
		}
	}
	scratch.Set(key, p.encoded)
	return nil
}

func decodePrivate[T any](key, raw []byte) (T, error) {
	var value T
	payload, err := codec.DecodeImportedFields(key, raw)
	if err != nil {
		return value, err
	}
	err = msgpack.Unmarshal(payload, &value)
	return value, err
}

func validateSpaceRow(key, raw []byte, dataset [16]byte, validate func([]byte, []byte) error) error {
	if err := validate(key, raw); err != nil {
		return err
	}
	if key[0] != prefix.Replication {
		if id, ok := prefix.KeyDatasetID(key); !ok || id != dataset {
			return ErrReplicationDigest
		}
	}
	return nil
}

func readSpaceRow[T any](v *pinnedView, key []byte, decode func([]byte, []byte) (T, error)) (T, bool, error) {
	var zero T
	raw, closer, err := v.root.snap.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	defer closer.Close()
	value, err := decode(key, raw)
	return value, err == nil, err
}

func (v *pinnedView) ActiveSpacePtr() (codec.ActiveSpacePtr, bool, error) {
	return readSpaceRow(v, prefix.ActiveSpacePtrKey(v.scope), func(_, raw []byte) (codec.ActiveSpacePtr, error) { return codec.DecodeActiveSpacePtr(raw) })
}

func (v *pinnedView) SpaceTransitionCursor(space [32]byte) (SpaceTransitionCursor, bool, error) {
	return readSpaceRow(v, cursorKey(v.scope, space), decodePrivate[SpaceTransitionCursor])
}
func (v *pinnedView) CalibrationSnapshot(space [32]byte) (calibration.Snapshot, bool, error) {
	return readSpaceRow(v, prefix.CalibrationSnapshotKey(v.scope, space), decodePrivate[calibration.Snapshot])
}
func (v *pinnedView) GetSpaceObligation(space [32]byte, id [16]byte) (SpaceObligation, bool, error) {
	return readSpaceRow(v, prefix.SpaceObligationKey(v.scope, space, id), decodePrivate[SpaceObligation])
}
func (v *pinnedView) ListSpaceObligations(space [32]byte) ([]SpaceObligation, error) {
	lo := prefix.SpaceObligationKey(v.scope, space, [16]byte{})[:prefix.VaultKindPrefixLen+prefix.Hash32Len]
	it, err := v.root.snap.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: prefix.PrefixUpperBound(lo)})
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var jobs []SpaceObligation
	for it.First(); it.Valid(); it.Next() {
		job, err := decodePrivate[SpaceObligation](it.Key(), it.Value())
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, it.Error()
}

func nextSpaceRev(base uint64, ops []codec.ReplicationOp) uint64 {
	for _, op := range ops {
		if len(op.Key) == 0 || op.Key[0] != prefix.VaultAuthoritative {
			continue
		}
		if op.Kind == codec.ReplOpDeleteRange || len(op.Key) == prefix.VaultKindPrefixLen && op.Key[prefix.VaultKindPrefixLen-1] == prefix.KindAuthActiveSpacePtr {
			return base + 1
		}
	}
	return base
}

func updateSpaceObligation(scratch *cmdScratch, scope prefix.Scope, id [16]byte) error {
	raw, found, err := scratch.Get(prefix.ActiveSpacePtrKey(scope))
	if err != nil || !found {
		return err
	}
	ptr, err := codec.DecodeActiveSpacePtr(raw)
	if err != nil || !ptr.HasDesired {
		return err
	}
	key := prefix.SpaceObligationKey(scope, ptr.DesiredSpaceID, id)
	h, live, err := readHeaderScratch(scratch, scope, id)
	if err != nil {
		return err
	}
	if !live || h.State == codec.StateSoftDeleted && !h.CarriesSupersessionSignature() {
		scratch.Delete(key)
		return nil
	}
	job := SpaceObligation{ID: id, InputRev: h.InputRev, Epoch: ptr.Epoch}
	raw, found, err = scratch.Get(prefix.VectorKey(scope, ptr.DesiredSpaceID, id))
	if err != nil {
		return err
	}
	if found {
		v, err := codec.DecodeVector(raw)
		if err != nil {
			return err
		}
		if v.InputRev == h.InputRev && (v.Origin == codec.VectorOriginCaller || v.Origin == codec.VectorOriginGenerated) {
			scratch.Delete(key)
			return nil
		}
		job.AwaitCaller = v.Origin == codec.VectorOriginCaller
	}
	change, err := PrepareSetSpaceObligation(ptr.DesiredSpaceID, id, &job)
	if err != nil {
		return err
	}
	scratch.Set(key, change.encoded)
	return nil
}

func PrepareInitializeSpace(space [32]byte) Prepared {
	return newMutation(cmdDomain, space, 0, func(w *cmdScratch, s prefix.Scope, now int64, key [32]byte) (any, error) {
		current, ok, err := scratchRow(w, prefix.ActiveSpacePtrKey(s), codec.DecodeActiveSpacePtr)
		if err != nil {
			return nil, err
		}
		if ok {
			if !current.HasServing || current.ServingSpaceID != key {
				return nil, ErrConflict
			}
			return nil, nil
		}
		ptr := codec.ActiveSpacePtr{ServingSpaceID: key, HasServing: true, DesiredSpaceID: key, HasDesired: true, Epoch: 1, UpdatedAtNs: now}
		command, err := PrepareSetActiveSpacePtr(ptr, 0)
		if err != nil {
			return nil, err
		}
		return nil, setActiveSpace(w, s, command)
	})
}

func PrepareReclaimSpace(id spaces.SpaceID) Prepared {
	return newMutation(cmdDomain, id, 0, reclaimSpace)
}

func reclaimSpace(w *cmdScratch, s prefix.Scope, _ int64, id spaces.SpaceID) (any, error) {
	ptr, _, err := scratchRow(w, prefix.ActiveSpacePtrKey(s), codec.DecodeActiveSpacePtr)
	if err != nil {
		return nil, err
	}
	rng := prefix.VaultKindRange(prefix.VaultAuthoritative, s, prefix.KindAuthSpaceSpec)
	rows, err := w.ScanRange(rng.Lower, rng.Upper)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		spec, err := codec.DecodeSpaceSpec(row.Value)
		if err != nil {
			return nil, err
		}
		key := spec.SpaceID()
		logical, err := spec.EngineSpec().ID()
		if err != nil {
			logical = key
			if id == (spaces.SpaceID{}) && (spec.Provider == "legacy" && spec.Model == "SpaceVector" || spec.Provider == "embedded" && spec.Model == "external") {
				logical = spaces.SpaceID{}
			}
		}
		if logical != id || spec.IsDimensionStub() {
			continue
		}
		if key == ptr.ServingSpaceID || key == ptr.DesiredSpaceID || key == ptr.PreviousSpaceID {
			return nil, ErrConflict
		}
		deletePrefix(w, prefix.VectorSpacePrefix(s, key))
		deletePrefix(w, prefix.ChangedVectorDeltaSpacePrefix(s, key))
		deletePrefix(w, prefix.OrderedVectorDeltaSpacePrefix(s, key))
		deletePrefix(w, prefix.SpaceObligationKey(s, key, [16]byte{})[:prefix.VaultKindPrefixLen+prefix.Hash32Len])
		w.Delete(prefix.CalibrationSnapshotKey(s, key))
		w.Delete(cursorKey(s, key))
		w.Delete(row.Key)
	}
	return nil, nil
}
