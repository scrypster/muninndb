package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type SpacesAdapter struct {
	runtime  *Runtime
	manager  *spaces.TransitionManager
	metadata metadataStore
}

func StorageSpec(s spaces.SpaceSpec) (codec.SpaceSpec, error) {
	if _, err := s.ID(); err != nil {
		return codec.SpaceSpec{}, err
	}
	return codec.SpaceSpec{Provider: s.Provider, EndpointID: s.EndpointID, Model: s.Model, ModelRev: s.Revision, Dim: uint16(s.Dim), Pooling: s.Pooling, QueryPrefix: s.QueryPrefix, PassagePrefix: s.PassagePrefix, Truncation: s.Truncation, Normalization: s.Normalization, Quantization: s.Quantization}, nil
}

type spaceRecord struct {
	State  spaces.State
	Keys   map[string][32]byte
	Frozen map[string]time.Time
}

func name(id spaces.SpaceID) string { return hex.EncodeToString(id[:]) }
func vaultKey(scope prefix.Scope) string {
	key := prefix.EncodeScope(scope)
	return hex.EncodeToString(key[:])
}
func cursorKey(scope prefix.Scope) []byte {
	return append(prefix.VaultKindRange(prefix.VaultPrivateState, scope, prefix.KindPrivSpaceTransitionCursor).Lower, make([]byte, 32)...)
}

type spaceBatch struct {
	record     spaceRecord
	scope      prefix.Scope
	view       storage.View
	ids        []string
	jobs       map[string]spaces.SpaceObligation
	completion *spaces.SpaceObligation
	vector     *storage.PreparedPutVector
	spec       *storage.PreparedRegisterSpace
	err        error
}

func (a *SpacesAdapter) load(scope prefix.Scope, v storage.View) (*spaceBatch, error) {
	tx := &spaceBatch{view: v, scope: scope, jobs: make(map[string]spaces.SpaceObligation), record: spaceRecord{Keys: make(map[string][32]byte), Frozen: make(map[string]time.Time)}}
	return tx, readJSON(a.metadata, cursorKey(scope), &tx.record)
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
	v, ok, err := tx.view.Vectors().GetVector(tx.record.Keys[name(space)], tx.id(key))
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
	tx.record.Keys[name(id)] = spec.SpaceID()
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
	tx.vector, tx.err = storage.PreparePutVector(tx.id(key), tx.record.Keys[name(space)], codec.Vector{Origin: origin, Codec: codec.VectorCodecRawFloat32, InputRev: v.InputRev, Dim: uint16(len(v.Values)), Float32: v.Values}, storage.PriorityMaintenance)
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
	key, ok := tx.record.Keys[name(id)]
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
	delete(tx.record.Keys, name(id))
}

func (a *SpacesAdapter) persist(tx *spaceBatch) error {
	s := tx.State()
	keys := tx.record.Keys
	ptr, err := codec.EncodeActiveSpacePtr(codec.ActiveSpacePtr{
		HasServing: s.Active.ID != (spaces.SpaceID{}), ServingSpaceID: keys[name(s.Active.ID)],
		HasDesired: s.Desired.ID != (spaces.SpaceID{}), DesiredSpaceID: keys[name(s.Desired.ID)],
		HasPrevious: s.Previous.ID != (spaces.SpaceID{}), PreviousSpaceID: keys[name(s.Previous.ID)],
		Epoch: s.Epoch, UpdatedAtNs: a.runtime.clock.NowUnixNano(),
	})
	if err != nil {
		return err
	}
	return a.metadata.write(func(b *pebble.Batch) error {
		if err := b.Set(prefix.ActiveSpacePtrKey(tx.scope), ptr, nil); err != nil {
			return err
		}
		if err := putJSON(b, cursorKey(tx.scope), tx.record); err != nil {
			return err
		}
		rng := prefix.VaultKindRange(prefix.VaultPrivateState, tx.scope, prefix.KindPrivSpaceObligation)
		if err := b.DeleteRange(rng.Lower, rng.Upper, nil); err != nil {
			return err
		}
		for key, j := range tx.jobs {
			if err := putJSON(b, prefix.SpaceObligationKey(tx.scope, keys[name(j.SpaceID)], tx.id(key)), j); err != nil {
				return err
			}
		}
		return tx.err
	})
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
	if tx.spec != nil {
		if _, err := r.submit(ctx, g, tx.spec); err != nil {
			return err
		}
	}
	if tx.completion != nil {
		if tx.vector == nil {
			return nil
		}
		if _, err := r.submit(ctx, g, tx.vector); err != nil {
			return err
		}
		j := tx.completion
		key := prefix.SpaceObligationKey(tx.scope, tx.record.Keys[name(j.SpaceID)], tx.id(j.ID))
		return a.metadata.write(func(b *pebble.Batch) error { return b.Delete(key, nil) })
	}
	return a.persist(tx)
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
		tx.completion = &j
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
