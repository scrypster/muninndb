package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/vmihailenco/msgpack/v5"
)

type spacePersistence interface {
	get([]byte) ([]byte, error)
	prefix([]byte) (*pebble.Iterator, error)
	newBatch() *pebble.Batch
	commitVault([8]byte, string, *pebble.Batch) error
}

type nativeSpaces interface {
	LoadManifest([8]byte) (storage.SpaceManifest, error)
	SaveManifest(context.Context, [8]byte, storage.SpaceManifest, ...spaces.SpaceID) error
	StageVectors(context.Context, [8]byte, spaces.SpaceSpec, map[storage.ULID]spaces.Vector) error
	ReadVectors([8]byte, spaces.SpaceSpec, func(string, spaces.Vector)) error
	CallerEmbedding([8]byte, storage.ULID) (bool, error)
	ReadCalibration([8]byte, spaces.SpaceID) (calibration.Snapshot, error)
	WriteCalibration(context.Context, [8]byte, spaces.SpaceID, calibration.Snapshot) error
}

type legacySpaces interface {
	CommitSpaceBatch([8]byte, string, *pebble.Batch) error
	CommitVaultRegistration([8]byte, string, *pebble.Batch) error
}

type pebbleSpaces struct {
	db    *pebble.DB
	store legacySpaces
}

func (p pebbleSpaces) get(key []byte) ([]byte, error) {
	return storage.Get(p.db, key)
}

func (p pebbleSpaces) prefix(key []byte) (*pebble.Iterator, error) {
	return storage.PrefixIterator(p.db, key)
}

func (p pebbleSpaces) newBatch() *pebble.Batch {
	return p.db.NewBatch()
}

func (p pebbleSpaces) commitVault(ws [8]byte, name string, batch *pebble.Batch) error {
	return p.store.CommitSpaceBatch(ws, name, batch)
}

type spaceManifest storage.SpaceManifest

func (m spaceManifest) matches(spec spaces.SpaceSpec) bool {
	id, err := spec.ID()
	return err == nil && m.Configured[m.State.Active.ID] == id
}

func (s *semanticEngine) manifest(ws [8]byte) (spaceManifest, error) {
	if s.native != nil {
		m, err := s.native.LoadManifest(ws)
		return spaceManifest(m), err
	}
	raw, err := s.persistence.get(keys.SpaceManifestKey(ws))
	if err != nil {
		return spaceManifest{}, err
	}
	return decodeManifest(raw)
}

func decodeManifest(raw []byte) (spaceManifest, error) {
	var m spaceManifest
	if raw == nil {
		m.Specs = make(map[spaces.SpaceID]spaces.SpaceSpec)
		m.Frozen = make(map[spaces.SpaceID]time.Time)
		m.Configured = make(map[spaces.SpaceID]spaces.SpaceID)
		return m, nil
	}
	if err := msgpack.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	for _, space := range []spaces.Space{m.State.Active, m.State.Desired, m.State.Previous} {
		if space.ID == (spaces.SpaceID{}) {
			continue
		}
		spec := m.Specs[space.ID]
		id, err := spec.ID()
		if err != nil || id != space.ID || space.Dim != spec.Dim {
			return m, errors.New("invalid persisted embedding space")
		}
	}
	return m, nil
}

func (s *semanticEngine) commit(ctx context.Context, name string, ws [8]byte, batch *pebble.Batch) error {
	if err := s.writable(ctx); err != nil {
		return err
	}
	if !s.engine.store.VaultNameExists(name) {
		return ErrVaultNotFound
	}
	return s.persistence.commitVault(ws, name, batch)
}

type spaceBatch struct {
	spaceManifest
	name     string
	ws       [8]byte
	ids      []string
	rows     map[string]*storage.Engram
	vectors  map[spaces.SpaceID]map[string]spaces.Vector
	jobs     map[string]spaces.SpaceObligation
	ready    spaces.SpaceID
	revision uint64
	deleted  []spaces.SpaceID
}

func newSpaceBatch(name string, ws [8]byte, m spaceManifest) *spaceBatch {
	return &spaceBatch{
		spaceManifest: m,
		name:          name,
		ws:            ws,
		rows:          make(map[string]*storage.Engram),
		vectors:       make(map[spaces.SpaceID]map[string]spaces.Vector),
		jobs:          make(map[string]spaces.SpaceObligation),
	}
}

func (b *spaceBatch) Vault() string               { return b.name }
func (b *spaceBatch) State() spaces.State         { return b.spaceManifest.State }
func (b *spaceBatch) SetState(state spaces.State) { b.spaceManifest.State = state }
func (b *spaceBatch) SearchRevision() uint64      { return b.revision }
func (b *spaceBatch) SearchableAfter(cursor string, limit int) ([]string, error) {
	i := sort.Search(len(b.ids), func(i int) bool { return b.ids[i] > cursor })
	return b.ids[i:min(i+limit, len(b.ids))], nil
}

func (b *spaceBatch) SearchableRevision(id string) (uint64, bool) {
	eng, ok := b.rows[id]
	if !ok {
		return 0, false
	}
	hash := storage.EnrichmentInputHash(eng)
	return binary.BigEndian.Uint64(hash[:]), true
}

func (b *spaceBatch) Vector(space spaces.SpaceID, id string) (spaces.Vector, bool) {
	v, ok := b.vectors[space][id]
	return v, ok
}

func (b *spaceBatch) PutVector(space spaces.SpaceID, id string, v spaces.Vector) {
	if b.vectors[space] == nil {
		b.vectors[space] = make(map[string]spaces.Vector)
	}
	b.vectors[space][id] = v
}

func (b *spaceBatch) PutSpec(id spaces.SpaceID, spec spaces.SpaceSpec) { b.Specs[id] = spec }
func (b *spaceBatch) PutObligation(job spaces.SpaceObligation)         { b.jobs[job.ID] = job }
func (b *spaceBatch) ClearObligation(space spaces.SpaceID, id string) {
	if b.jobs[id].SpaceID == space {
		delete(b.jobs, id)
	}
}

func (b *spaceBatch) ClearObligations(space spaces.SpaceID) {
	for id := range b.jobs {
		b.ClearObligation(space, id)
	}
}

func (b *spaceBatch) Remaining(space spaces.SpaceID) uint64 {
	var count uint64
	for _, j := range b.jobs {
		if j.SpaceID == space {
			count++
		}
	}
	return count
}

func (b *spaceBatch) IndexReady(id spaces.SpaceID) bool {
	return id != (spaces.SpaceID{}) && id == b.ready
}

func (b *spaceBatch) Freeze(id spaces.SpaceID, until time.Time) { b.Frozen[id] = until }
func (b *spaceBatch) FrozenUntil(id spaces.SpaceID) (time.Time, bool) {
	t, ok := b.Frozen[id]
	return t, ok
}

func (b *spaceBatch) Thaw(id spaces.SpaceID) { delete(b.Frozen, id) }
func (b *spaceBatch) DeleteSpaceRange(id spaces.SpaceID) {
	b.deleted = append(b.deleted, id)
	delete(b.Frozen, id)
	delete(b.Specs, id)
	delete(b.Configured, id)
	delete(b.vectors, id)
	b.ClearObligations(id)
}

func (s *semanticEngine) save(ctx context.Context, b *spaceBatch, batch *pebble.Batch) error {
	if s.native != nil {
		if err := s.writable(ctx); err != nil {
			return err
		}
		if err := s.native.SaveManifest(ctx, b.ws, storage.SpaceManifest(b.spaceManifest), b.deleted...); err != nil {
			return err
		}
		b.deleted = nil
		return nil
	}
	for _, id := range b.deleted {
		prefix := keys.SpaceVectorPrefix(b.ws, id)
		if err := batch.DeleteRange(prefix, keys.PrefixUpperBound(prefix), nil); err != nil {
			return err
		}
		if err := batch.Delete(calibrationKey(b.ws, id), nil); err != nil {
			return err
		}
	}
	raw, err := msgpack.Marshal(b.spaceManifest)
	if err != nil {
		return err
	}
	if err := batch.Set(keys.SpaceManifestKey(b.ws), raw, nil); err != nil {
		return err
	}
	if err := s.commit(ctx, b.name, b.ws, batch); err != nil {
		return err
	}
	b.deleted = nil
	return nil
}

func (s *semanticEngine) stageVector(ctx context.Context, b *spaceBatch, batch *pebble.Batch, space spaces.SpaceID, id string, v spaces.Vector) error {
	raw, err := msgpack.Marshal(v)
	if err != nil {
		return err
	}
	key := append(keys.SpaceVectorPrefix(b.ws, space), id...)
	if batch.Len()+len(key)+len(raw)+16 > storage.SpaceBatchLimit {
		if err := s.commit(ctx, b.name, b.ws, batch); err != nil {
			return err
		}
		batch.Reset()
	}
	return batch.Set(key, raw, nil)
}

func (s *semanticEngine) checkpoint(ctx context.Context, b *spaceBatch, ids []string) error {
	if s.native != nil {
		if err := s.stageNative(ctx, b, b.State().Desired.ID, ids); err != nil {
			return err
		}
		return s.save(ctx, b, nil)
	}
	batch := s.persistence.newBatch()
	defer batch.Close()
	target := b.State().Desired.ID
	for _, id := range ids {
		if err := s.stageVector(ctx, b, batch, target, id, b.vectors[target][id]); err != nil {
			return err
		}
	}
	if !batch.Empty() {
		if err := s.commit(ctx, b.name, b.ws, batch); err != nil {
			return err
		}
		batch.Reset()
	}
	return s.save(ctx, b, batch)
}

func (s *semanticEngine) readVectors(b *spaceBatch, id spaces.SpaceID) error {
	if s.native != nil {
		return s.native.ReadVectors(b.ws, b.Specs[id], func(key string, v spaces.Vector) { b.PutVector(id, key, v) })
	}
	prefix := keys.SpaceVectorPrefix(b.ws, id)
	it, err := s.persistence.prefix(prefix)
	if err != nil {
		return err
	}
	defer it.Close()
	for it.First(); it.Valid(); it.Next() {
		key := string(it.Key()[len(prefix):])
		raw, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		var v spaces.Vector
		if err := msgpack.Unmarshal(raw, &v); err != nil {
			return err
		}
		if err := spaces.ValidateVector(b.Specs[id].Dim, v.Values); err != nil {
			return err
		}
		b.PutVector(id, key, v)
	}
	return it.Error()
}

func spaceSearchable(eng *storage.Engram) bool {
	return eng.State != storage.StateSoftDeleted || activation.CarriesSupersessionSignature(eng)
}

func (s *semanticEngine) scan(ctx context.Context, b *spaceBatch) error {
	b.revision = s.vault(b.ws).revision.Load()
	b.ids = nil
	clear(b.rows)
	return s.engine.store.ScanEngrams(ctx, b.ws, func(eng *storage.Engram) error {
		if !spaceSearchable(eng) {
			return nil
		}
		id := eng.ID.String()
		b.ids = append(b.ids, id)
		b.rows[id] = eng
		return nil
	})
}

func (s *semanticEngine) currentVector(b *spaceBatch, id string) (spaces.Vector, error) {
	row := b.rows[id]
	rev, _ := b.SearchableRevision(id)
	v := spaces.Vector{Origin: spaces.Generated, InputRev: rev, Values: row.Embedding}
	if s.native != nil {
		if row.CallerVector {
			v.Origin = spaces.Caller
		}
		return v, nil
	}
	raw, err := s.persistence.get(keys.HNSWNodeKey(b.ws, row.ID, 0xff))
	if err != nil {
		return v, err
	}
	if len(raw) > 0 {
		if len(raw)%4 != 0 {
			return v, errors.New("malformed stored embedding")
		}
		v.Values = make([]float32, len(raw)/4)
		for i := range v.Values {
			v.Values[i] = math.Float32frombits(binary.BigEndian.Uint32(raw[4*i:]))
		}
	}
	marker, err := s.persistence.get(keys.CallerEmbeddingKey(b.ws, row.ID))
	if marker != nil {
		v.Origin = spaces.Caller
	}
	if b.State().Active.ID == (spaces.SpaceID{}) && marker == nil {
		v.Origin = spaces.LegacyUnattributed
	}
	return v, err
}

func (s *semanticEngine) stageNative(ctx context.Context, b *spaceBatch, space spaces.SpaceID, ids []string) error {
	vectors := make(map[storage.ULID]spaces.Vector)
	for _, key := range ids {
		if v, ok := b.Vector(space, key); ok {
			vectors[b.rows[key].ID] = v
		}
	}
	if len(vectors) == 0 {
		return nil
	}
	return s.native.StageVectors(ctx, b.ws, b.Specs[space], vectors)
}

func (s *semanticEngine) callerEmbedding(ws [8]byte, id storage.ULID) (bool, error) {
	if s.native != nil {
		return s.native.CallerEmbedding(ws, id)
	}
	raw, err := s.persistence.get(keys.CallerEmbeddingKey(ws, id))
	return raw != nil, err
}

func (s *semanticEngine) stageSwitch(ctx context.Context, b *spaceBatch, target spaces.Space) error {
	if s.native != nil {
		var callers []string
		for _, key := range b.ids {
			if v, ok := b.Vector(target.ID, key); ok && v.Origin == spaces.Caller {
				callers = append(callers, key)
			}
		}
		return s.stageNative(ctx, b, target.ID, callers)
	}
	batch := s.persistence.newBatch()
	defer batch.Close()
	active := b.State().Active.ID
	prefix := keys.SpaceVectorPrefix(b.ws, active)
	if err := batch.DeleteRange(prefix, keys.PrefixUpperBound(prefix), nil); err != nil {
		return err
	}
	for id, next := range b.vectors[target.ID] {
		rev, ok := b.SearchableRevision(id)
		if ok && next.InputRev == rev {
			continue
		}
		if err := batch.Delete(append(keys.SpaceVectorPrefix(b.ws, target.ID), id...), nil); err != nil {
			return err
		}
		if batch.Len() >= storage.SpaceBatchLimit-128 {
			if err := s.commit(ctx, b.name, b.ws, batch); err != nil {
				return err
			}
			batch.Reset()
		}
	}
	for _, id := range b.ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		old, err := s.currentVector(b, id)
		if err != nil {
			return err
		}
		if len(old.Values) > 0 {
			if err := s.stageVector(ctx, b, batch, active, id, old); err != nil {
				return err
			}
		}
		if next, ok := b.Vector(target.ID, id); ok && next.InputRev == old.InputRev && next.Origin == spaces.Caller {
			if err := s.stageVector(ctx, b, batch, target.ID, id, next); err != nil {
				return err
			}
		}
	}
	if batch.Empty() {
		return nil
	}
	return s.commit(ctx, b.name, b.ws, batch)
}

func (e *Engine) BeginReplicatedSpaces(repr []byte) func() {
	reader, _ := pebble.ReadBatch(repr)
	var affected map[[8]byte]bool
	for {
		kind, key, _, ok, _ := reader.Next()
		if !ok {
			break
		}
		if len(key) < 9 || kind == pebble.InternalKeyKindLogData {
			continue
		}
		modelChanged := key[0] == prefix.EmbedModel && len(key) == 9
		if key[0] == prefix.HNSWNode || key[0] == prefix.Embedding || modelChanged {
			if affected == nil {
				affected = make(map[[8]byte]bool)
			}
			ws := [8]byte(key[1:9])
			affected[ws] = affected[ws] || modelChanged
		}
	}
	if len(affected) == 0 {
		return nil
	}
	for ws := range affected {
		if e.semantic != nil {
			e.semantic.vault(ws).gate.Lock()
		}
		if e.hnswRegistry != nil {
			e.hnswRegistry.BeginClear(ws)
		}
	}
	return func() {
		for ws, modelChanged := range affected {
			if e.hnswRegistry != nil {
				e.hnswRegistry.EndClear(ws)
			}
			e.resetReplicatedSpace(ws, modelChanged)
			if e.semantic != nil {
				e.semantic.vault(ws).gate.Unlock()
			}
		}
	}
}

func (e *Engine) resetReplicatedSpace(ws [8]byte, modelChanged bool) {
	if e.semantic != nil {
		v := e.semantic.vault(ws)
		v.revision.Add(1)
		if modelChanged {
			v.sampleRev.Add(1)
			v.probes.Clear()
		}
		v.unavailable.Store(false)
	}
	e.resetTwinVault(ws)
}

func (e *Engine) ResetReplicatedSpaces() {
	vaults := make(map[[8]byte]bool)
	if e.semantic != nil {
		e.semantic.vaults.Range(func(ws, _ any) bool { vaults[ws.([8]byte)] = true; return true })
	}
	names, _ := e.store.ListVaultNames()
	for _, name := range names {
		vaults[e.store.ResolveVaultPrefix(name)] = true
	}
	for ws := range vaults {
		if e.semantic != nil {
			e.semantic.vault(ws).gate.Lock()
		}
		if e.hnswRegistry != nil {
			e.hnswRegistry.ResetVault(ws)
		}
		e.resetReplicatedSpace(ws, true)
		if e.semantic != nil {
			e.semantic.vault(ws).gate.Unlock()
		}
	}
}
