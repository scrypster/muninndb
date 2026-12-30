package engine

import (
	"context"
	"encoding/binary"
	"sort"
	"time"

	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/spaces"
)

type nativeSpaces interface {
	VaultStats(context.Context, [8]byte) (codec.VaultStats, error)
	LoadManifest([8]byte) (storage.SpaceManifest, error)
	SaveManifest(context.Context, [8]byte, storage.SpaceManifest, ...spaces.SpaceID) error
	StageVectors(context.Context, [8]byte, spaces.SpaceSpec, map[storage.ULID]spaces.Vector) error
	ReadVectors(context.Context, [8]byte, spaces.SpaceSpec, func(string, spaces.Vector)) error
	CallerEmbedding([8]byte, storage.ULID) (bool, error)
	ReadCalibration([8]byte, spaces.SpaceID) (calibration.Snapshot, error)
	WriteCalibration(context.Context, [8]byte, spaces.SpaceID, calibration.Snapshot) error
}

type spaceManifest storage.SpaceManifest

func (m spaceManifest) matches(spec spaces.SpaceSpec) bool {
	id, err := spec.ID()
	return err == nil && m.Configured[m.State.Active.ID] == id
}

func (s *semanticEngine) manifest(ws [8]byte) (spaceManifest, error) {
	m, err := s.native.LoadManifest(ws)
	return spaceManifest(m), err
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

func (s *semanticEngine) save(ctx context.Context, b *spaceBatch) error {
	if err := s.writable(ctx); err != nil {
		return err
	}
	if err := s.native.SaveManifest(ctx, b.ws, storage.SpaceManifest(b.spaceManifest), b.deleted...); err != nil {
		return err
	}
	b.deleted = nil
	return nil
}

func (s *semanticEngine) checkpoint(ctx context.Context, b *spaceBatch, ids []string) error {
	if err := s.stageNative(ctx, b, b.State().Desired.ID, ids); err != nil {
		return err
	}
	return s.save(ctx, b)
}

func (s *semanticEngine) readVectors(ctx context.Context, b *spaceBatch, id spaces.SpaceID) error {
	clear(b.vectors[id])
	return s.native.ReadVectors(ctx, b.ws, b.Specs[id], func(key string, v spaces.Vector) { b.PutVector(id, key, v) })
}

func spaceSearchable(eng *storage.Engram) bool {
	return eng.State != storage.StateSoftDeleted || activation.CarriesSupersessionSignature(eng)
}

func (s *semanticEngine) scan(ctx context.Context, b *spaceBatch) error {
	b.revision = s.vault(b.ws).revision.Load()
	b.ids = nil
	clear(b.rows)
	err := s.engine.store.ScanEngrams(ctx, b.ws, func(eng *storage.Engram) error {
		if !spaceSearchable(eng) {
			return nil
		}
		id := eng.ID.String()
		b.ids = append(b.ids, id)
		b.rows[id] = eng
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(b.ids)
	return nil
}

func (s *semanticEngine) currentVector(b *spaceBatch, id string) (spaces.Vector, error) {
	row := b.rows[id]
	rev, _ := b.SearchableRevision(id)
	v := spaces.Vector{Origin: spaces.Generated, InputRev: rev, Values: row.Embedding}
	if row.CallerVector {
		v.Origin = spaces.Caller
	}
	return v, nil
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
	return s.native.CallerEmbedding(ws, id)
}

func (s *semanticEngine) stageSwitch(ctx context.Context, b *spaceBatch, target spaces.Space) error {
	var callers []string
	for _, key := range b.ids {
		if v, ok := b.Vector(target.ID, key); ok && v.Origin == spaces.Caller {
			callers = append(callers, key)
		}
	}
	return s.stageNative(ctx, b, target.ID, callers)
}
