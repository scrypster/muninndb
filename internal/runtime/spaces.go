package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type SpacesAdapter struct {
	runtime *Runtime
	manager *spaces.TransitionManager
}

func StorageSpec(s spaces.SpaceSpec) (codec.SpaceSpec, error) {
	if _, err := s.ID(); err != nil {
		return codec.SpaceSpec{}, err
	}
	return codec.SpaceSpec{Provider: s.Provider, EndpointID: s.EndpointID, Model: s.Model, ModelRev: s.Revision, Dim: uint16(s.Dim), Pooling: s.Pooling, QueryPrefix: s.QueryPrefix, PassagePrefix: s.PassagePrefix, Truncation: s.Truncation, Normalization: s.Normalization, Quantization: s.Quantization}, nil
}

type spaceRecord struct {
	State  spaces.State
	Keys   map[spaces.SpaceID][32]byte
	Frozen map[string]time.Time
}

func name(id spaces.SpaceID) string { return hex.EncodeToString(id[:]) }
func vaultKey(scope prefix.Scope) string {
	key := prefix.EncodeScope(scope)
	return hex.EncodeToString(key[:])
}

type spaceBatch struct {
	record     spaceRecord
	original   codec.ActiveSpacePtr
	scope      prefix.Scope
	view       storage.View
	ids        []string
	jobs       map[string]spaces.SpaceObligation
	completion bool
	vector     *storage.PreparedPutVector
	spec       *storage.PreparedRegisterSpace
	err        error
}

func (a *SpacesAdapter) load(scope prefix.Scope, v storage.View) (*spaceBatch, error) {
	tx := &spaceBatch{view: v, scope: scope, jobs: make(map[string]spaces.SpaceObligation), record: spaceRecord{Keys: make(map[spaces.SpaceID][32]byte), Frozen: make(map[string]time.Time)}}
	ptr, found, err := v.ActiveSpacePtr()
	if err != nil || !found {
		return tx, err
	}
	tx.original = ptr
	tx.record.State.Epoch = ptr.Epoch
	loadSpace := func(key [32]byte) (spaces.Space, error) {
		if key == ([32]byte{}) {
			return spaces.Space{}, nil
		}
		spec, ok, err := v.Vectors().GetSpaceSpec(key)
		if err != nil {
			return spaces.Space{}, err
		}
		if !ok || spec.SpaceID() != key {
			return spaces.Space{}, storage.ErrNotFound
		}
		s := spaces.SpaceSpec{Provider: spec.Provider, EndpointID: spec.EndpointID, Model: spec.Model, Revision: spec.ModelRev, Dim: int(spec.Dim), Pooling: spec.Pooling, QueryPrefix: spec.QueryPrefix, PassagePrefix: spec.PassagePrefix, Truncation: spec.Truncation, Normalization: spec.Normalization, Quantization: spec.Quantization}
		id, err := s.ID()
		if err != nil {
			return spaces.Space{}, err
		}
		tx.record.Keys[id] = key
		return spaces.Space{ID: id, Dim: s.Dim}, nil
	}
	state := &tx.record.State
	if state.Active, err = loadSpace(ptr.ServingSpaceID); err != nil {
		return tx, err
	}
	if state.Desired, err = loadSpace(ptr.DesiredSpaceID); err != nil {
		return tx, err
	}
	if state.Previous, err = loadSpace(ptr.PreviousSpaceID); err != nil {
		return tx, err
	}
	if ptr.HasDesired {
		cursor, _, err := v.SpaceTransitionCursor(ptr.DesiredSpaceID)
		if err != nil {
			return tx, err
		}
		state.Cursor, state.Enumerated = cursor.After, cursor.Enumerated
		if cursor.Frozen != nil {
			tx.record.Frozen = cursor.Frozen
		}
	}
	return tx, nil
}

func (tx *spaceBatch) Vault() string           { return vaultKey(tx.scope) }
func (tx *spaceBatch) State() spaces.State     { return tx.record.State }
func (tx *spaceBatch) SetState(s spaces.State) { tx.record.State = s }
func (tx *spaceBatch) SearchRevision() uint64  { return tx.view.Stamp().Seq }
func (tx *spaceBatch) SearchableAfter(cursor string, limit int) ([]string, error) {
	i, found := slices.BinarySearch(tx.ids, cursor)
	if found {
		i++
	}
	return tx.ids[i:min(len(tx.ids), i+limit)], tx.err
}

func (tx *spaceBatch) id(key string) (id [16]byte) {
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != len(id) {
		tx.err = storage.ErrInvalidRequest
		return id
	}
	return [16]byte(raw)
}
func (tx *spaceBatch) SearchableRevision(key string) (uint64, bool) {
	h, ok, err := tx.view.Memories().GetHeader(tx.id(key))
	if err != nil {
		tx.err = err
	}
	if !ok || h.State == codec.StateSoftDeleted && !h.CarriesSupersessionSignature() {
		return 0, false
	}
	return h.InputRev, true
}

func (tx *spaceBatch) Vector(space spaces.SpaceID, key string) (spaces.Vector, bool) {
	v, ok, err := tx.view.Vectors().GetVector(tx.record.Keys[space], tx.id(key))
	if err != nil {
		tx.err = err
	}
	origin := spaces.LegacyUnattributed
	switch v.Origin {
	case codec.VectorOriginCaller:
		origin = spaces.Caller
	case codec.VectorOriginGenerated:
		origin = spaces.Generated
	}
	return spaces.Vector{Origin: origin, InputRev: v.InputRev, Values: v.ToFloat32()}, ok
}

func (tx *spaceBatch) PutSpec(id spaces.SpaceID, s spaces.SpaceSpec) {
	spec, err := StorageSpec(s)
	if err != nil {
		tx.err = err
		return
	}
	tx.record.Keys[id] = spec.SpaceID()
	tx.spec, tx.err = storage.PrepareRegisterSpace(spec)
}
func (tx *spaceBatch) PutVector(space spaces.SpaceID, key string, v spaces.Vector) {
	origin := codec.VectorOriginGenerated
	if v.Origin == spaces.LegacyUnattributed {
		origin = codec.VectorOriginLegacyUnattributed
	}
	if tx.err != nil {
		return
	}
	tx.vector, tx.err = storage.PreparePutVector(tx.id(key), tx.record.Keys[space], codec.Vector{Origin: origin, Codec: codec.VectorCodecRawFloat32, InputRev: v.InputRev, Dim: uint16(len(v.Values)), Float32: v.Values}, storage.PriorityMaintenance)
}
func (tx *spaceBatch) PutObligation(j spaces.SpaceObligation) { tx.jobs[j.ID] = j }
func (tx *spaceBatch) ClearObligation(space spaces.SpaceID, key string) {
	if tx.jobs[key].SpaceID == space {
		delete(tx.jobs, key)
	}
}
func (tx *spaceBatch) ClearObligations(space spaces.SpaceID) {
	for k := range tx.jobs {
		tx.ClearObligation(space, k)
	}
}
func (tx *spaceBatch) Remaining(space spaces.SpaceID) uint64 {
	var n uint64
	for _, j := range tx.jobs {
		if j.SpaceID == space {
			n++
		}
	}
	return n
}
func (tx *spaceBatch) IndexReady(id spaces.SpaceID) bool {
	key, ok := tx.record.Keys[id]
	if !ok {
		return false
	}
	spec, found, err := tx.view.Vectors().GetSpaceSpec(key)
	if err != nil {
		tx.err = err
	}
	return found && spec.SpaceID() == key
}
func (tx *spaceBatch) Freeze(id spaces.SpaceID, t time.Time) { tx.record.Frozen[name(id)] = t }
func (tx *spaceBatch) FrozenUntil(id spaces.SpaceID) (time.Time, bool) {
	t, ok := tx.record.Frozen[name(id)]
	return t, ok
}
func (tx *spaceBatch) Thaw(id spaces.SpaceID) { delete(tx.record.Frozen, name(id)) }
func (tx *spaceBatch) DeleteSpaceRange(id spaces.SpaceID) {
	tx.Thaw(id)
	tx.ClearObligations(id)
	delete(tx.record.Keys, id)
}

func (a *SpacesAdapter) persist(ctx context.Context, g policy.Grant, tx *spaceBatch) error {
	if tx.completion {
		if tx.vector == nil {
			return nil
		}
		_, err := a.runtime.submit(ctx, g, tx.vector)
		return err
	}
	var changes []storage.Prepared
	if tx.spec != nil {
		changes = append(changes, tx.spec)
	}
	s := tx.State()
	keys := tx.record.Keys
	desired := keys[s.Desired.ID]
	if s.Epoch != tx.original.Epoch {
		ptr, err := storage.PrepareSetActiveSpacePtr(codec.ActiveSpacePtr{
			HasServing: s.Active.ID != (spaces.SpaceID{}), ServingSpaceID: keys[s.Active.ID],
			HasDesired: s.Desired.ID != (spaces.SpaceID{}), DesiredSpaceID: desired,
			HasPrevious: s.Previous.ID != (spaces.SpaceID{}), PreviousSpaceID: keys[s.Previous.ID],
			Epoch: s.Epoch, UpdatedAtNs: a.runtime.clock.NowUnixNano(),
		}, tx.original.Epoch)
		if err != nil {
			return err
		}
		changes = append(changes, ptr)
	}
	if tx.original.HasDesired && tx.original.DesiredSpaceID != desired {
		clear, err := storage.PrepareSetSpaceTransitionCursor(tx.original.DesiredSpaceID, nil)
		if err != nil {
			return err
		}
		changes = append(changes, clear)
		obsolete, err := tx.view.ListSpaceObligations(tx.original.DesiredSpaceID)
		if err != nil {
			return err
		}
		for _, job := range obsolete {
			remove, err := storage.PrepareSetSpaceObligation(tx.original.DesiredSpaceID, job.ID, nil)
			if err != nil {
				return err
			}
			changes = append(changes, remove)
		}
	}
	cursor, err := storage.PrepareSetSpaceTransitionCursor(desired, &storage.SpaceTransitionCursor{After: s.Cursor, Enumerated: s.Enumerated, Frozen: tx.record.Frozen})
	if err != nil {
		return err
	}
	changes = append(changes, cursor)
	jobs, err := tx.obligationChanges(desired)
	if err != nil {
		return err
	}
	changes = append(changes, jobs...)

	if tx.err != nil {
		return tx.err
	}
	update, err := storage.PrepareSpaceUpdate(changes...)
	if err != nil {
		return err
	}
	_, err = a.runtime.submit(ctx, g, update)
	return err
}

func (tx *spaceBatch) obligationChanges(desired [32]byte) ([]storage.Prepared, error) {
	var changes []storage.Prepared
	existing, err := tx.view.ListSpaceObligations(desired)
	if err != nil {
		return nil, err
	}
	for _, row := range existing {
		key := hex.EncodeToString(row.ID[:])
		if job, ok := tx.jobs[key]; ok {
			if job.InputRev == row.InputRev && job.Epoch == row.Epoch && job.AwaitCaller == row.AwaitCaller {
				delete(tx.jobs, key)
			}
			continue
		}
		clear, err := storage.PrepareSetSpaceObligation(desired, row.ID, nil)
		if err != nil {
			return nil, err
		}
		changes = append(changes, clear)
	}
	for _, key := range tx.ids {
		job, ok := tx.jobs[key]
		if !ok {
			continue
		}
		id := tx.id(key)
		set, err := storage.PrepareSetSpaceObligation(desired, id, &storage.SpaceObligation{ID: id, InputRev: job.InputRev, Epoch: job.Epoch, AwaitCaller: job.AwaitCaller})
		if err != nil {
			return nil, err
		}
		changes = append(changes, set)
	}
	return changes, nil
}

func (a *SpacesAdapter) transaction(ctx context.Context, g policy.Grant, fn func(*spaceBatch) error) error {
	r := a.runtime
	t, err := r.admit()
	if err != nil {
		return err
	}
	defer r.tracker.Complete(t)
	release, err := r.enter(ctx, g, storage.DefaultQueueMaxEnvelopes)
	if err != nil {
		return err
	}
	defer release()
	if err := g.Allows(policy.OpMutate, r.clock.NowUnixNano()); err != nil {
		return err
	}
	if r.Replication != nil {
		if _, err := r.Replication.node.Authority(); err != nil {
			return err
		}
	}
	v, err := r.store.Pin(ctx, g)
	if err != nil {
		return err
	}
	defer v.Close()
	tx, err := a.load(scopeOf(g), v)
	if err != nil {
		return err
	}
	err = fn(tx)
	if err != nil || tx.err != nil {
		return errors.Join(err, tx.err)
	}
	return a.persist(ctx, g, tx)
}

func (a *SpacesAdapter) State(ctx context.Context, g policy.Grant) (spaces.State, error) {
	t, err := a.runtime.admit()
	if err != nil {
		return spaces.State{}, err
	}
	defer a.runtime.tracker.Complete(t)
	v, err := a.runtime.store.Pin(ctx, g)
	if err != nil {
		return spaces.State{}, err
	}
	defer v.Close()
	tx, err := a.load(scopeOf(g), v)
	return tx.State(), err
}

func (a *SpacesAdapter) Begin(ctx context.Context, g policy.Grant, s spaces.SpaceSpec) error {
	return a.transaction(ctx, g, func(tx *spaceBatch) error {
		if err := a.manager.Begin(tx, s); err != nil {
			return err
		}
		return a.enumerate(ctx, tx)
	})
}

func (a *SpacesAdapter) enumerate(ctx context.Context, tx *spaceBatch) error {
	ids, err := memoryIDs(ctx, tx.view, false)
	if err != nil {
		return err
	}
	for _, id := range ids {
		tx.ids = append(tx.ids, hex.EncodeToString(id[:]))
	}
	slices.Sort(tx.ids)
	tx.record.State.Cursor = ""
	tx.record.State.Enumerated = false
	if tx.State().Desired.ID == (spaces.SpaceID{}) {
		return spaces.ErrTransition
	}
	for !tx.State().Enumerated {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := a.manager.Enumerate(tx); err != nil {
			return err
		}
	}
	return tx.err
}

func (a *SpacesAdapter) Pending(ctx context.Context, g policy.Grant) ([]spaces.SpaceObligation, error) {
	var jobs []spaces.SpaceObligation
	err := a.transaction(ctx, g, func(tx *spaceBatch) error {
		if err := a.enumerate(ctx, tx); err != nil {
			return err
		}
		for _, key := range tx.ids {
			if j, ok := tx.jobs[key]; ok {
				jobs = append(jobs, j)
			}
		}
		return nil
	})
	return jobs, err
}

func (a *SpacesAdapter) Complete(ctx context.Context, g policy.Grant, j spaces.SpaceObligation, values []float32) (bool, error) {
	var applied bool
	err := a.transaction(ctx, g, func(tx *spaceBatch) error {
		var err error
		tx.completion = true
		applied, err = a.manager.Complete(tx, j, values)
		return err
	})
	return applied && err == nil, err
}

func (a *SpacesAdapter) Cutover(ctx context.Context, g policy.Grant) error {
	return a.transaction(ctx, g, func(tx *spaceBatch) error {
		if err := a.enumerate(ctx, tx); err != nil {
			return err
		}
		proof, err := spaces.Verify(tx)
		if err != nil {
			return err
		}
		return a.manager.Cutover(tx, proof)
	})
}

func (a *SpacesAdapter) RollbackSpace(ctx context.Context, g policy.Grant) error {
	return a.transaction(ctx, g, func(tx *spaceBatch) error { return a.manager.Rollback(tx) })
}

func (a *SpacesAdapter) Backfill(ctx context.Context, g policy.Grant, s spaces.SpaceSpec) error {
	id, err := s.ID()
	if err != nil {
		return err
	}
	r := a.runtime
	backend := r.Calibration.backends[id]
	if backend.Manager == nil {
		return storage.ErrNotFound
	}
	ticket, err := r.admit()
	if err != nil {
		return err
	}
	defer r.tracker.Complete(ticket)
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.background, cancel)()
	gen := backend.Manager.ConfigGeneration()
	jobs, err := a.Pending(run, g)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.SpaceID != id {
			return spaces.ErrTransition
		}
		if job.AwaitCaller {
			continue
		}
		raw, err := hex.DecodeString(job.ID)
		if err != nil || len(raw) != 16 {
			return storage.ErrInvalidRequest
		}
		v, err := r.store.Pin(run, g)
		if err != nil {
			return err
		}
		h, body, ok, err := v.Memories().Get([16]byte(raw))
		v.Close()
		if err != nil {
			return err
		}
		if !ok || h.InputRev != job.InputRev || h.State == codec.StateSoftDeleted && !h.CarriesSupersessionSignature() {
			continue
		}
		if err := r.Calibration.checkAuthority(); err != nil {
			return err
		}
		values, err := backend.embed(run, gen, []string{h.Concept + "\n" + body}, backend.Passages, job.ID)
		if err != nil {
			return err
		}
		if len(values) != 1 {
			return codec.ErrInvalidVector
		}
		if _, err := a.Complete(run, g, job, values[0]); err != nil {
			return err
		}
	}
	return nil
}
