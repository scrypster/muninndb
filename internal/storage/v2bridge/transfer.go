package v2bridge

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/vmihailenco/msgpack/v5"
)

type transferRecord struct {
	memory        *storage.Engram
	stages        []codec.DigestState
	upsert        *[32]byte
	edges         []v2.AssocRecord
	ordinals      []storage.OrdinalEntry
	entities      []v2.InlineEntityInput
	relationships []v2.InlineRelationshipInput
}

type transfer struct {
	episodes v2.View
	space    codec.SpaceSpec
	ids      []id
	read     func(id) (*transferRecord, error)
}

func pinnedTransfer(v v2.View) (transfer, error) {
	var t transfer
	var err error
	t.ids, err = allIDs(v)
	if err != nil {
		return t, err
	}
	slices.SortFunc(t.ids, storage.CompareULIDs)
	ptr, ok, err := v.ActiveSpacePtr()
	if err != nil {
		return t, err
	}
	if ok && ptr.HasServing {
		t.space, ok, err = v.Vectors().GetSpaceSpec(ptr.ServingSpaceID)
		if err != nil {
			return t, err
		}
		if !ok || t.space.IsDimensionStub() {
			return t, v2.ErrNotFound
		}
	}
	t.read = func(key id) (*transferRecord, error) {
		e, err := readEngram(v, key)
		if err != nil {
			return nil, err
		}
		h, ok, err := v.Memories().GetHeader(key)
		if err != nil {
			return nil, err
		}
		if !ok || e == nil {
			return nil, v2.ErrNotFound
		}
		r := &transferRecord{memory: e}
		for bit := uint8(1); bit != 0; bit <<= 1 {
			row, found, err := v.Memories().GetDigestState(key, bit, [32]byte{})
			if err != nil {
				return nil, err
			}
			if found && row.InputRev == h.InputRev && row.Status == codec.DigestStatusApplied {
				r.stages = append(r.stages, row)
			}
		}
		if h.Ownership == codec.OwnershipUpsert && h.HasOwnerHash {
			owner, err := v2.LookupUpsertKey(v, h.OwnerHash)
			if err != nil {
				return nil, err
			}
			if owner == key {
				r.upsert = &h.OwnerHash
			}
		}
		if t.space.Dim > 0 {
			vec, ok, err := v.Vectors().GetVector(ptr.ServingSpaceID, key)
			if err != nil {
				return nil, err
			}
			if ok && vec.InputRev == h.InputRev && vec.Origin != codec.VectorOriginLegacyUnattributed {
				e.Embedding = vec.ToFloat32()
				e.CallerVector = vec.Origin == codec.VectorOriginCaller
			}
		}
		rows, err := v.Relations().GetForward(key, 0)
		if err != nil {
			return nil, err
		}
		r.edges = rows
		ord, err := v.ListOrdinals(key)
		if err != nil {
			return nil, err
		}
		for _, o := range ord {
			r.ordinals = append(r.ordinals, storage.OrdinalEntry{ChildID: o.ChildID, Ordinal: o.Ordinal})
		}
		names, err := v.Entities().ListMentions(key)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			entity, ok, err := v.Entities().GetEntity(name)
			if err != nil {
				return nil, err
			}
			if !ok {
				entity.Name = name
			}
			r.entities = append(r.entities, v2.InlineEntityInput{Name: displayName(entity), Source: entity.Source, State: entity.State, MergedInto: entity.MergedInto, EntityType: entity.EntityType, Confidence: entity.Confidence})
		}
		rels, err := v.Entities().ListRelationships(key)
		if err != nil {
			return nil, err
		}
		for _, rel := range rels {
			r.relationships = append(r.relationships, v2.InlineRelationshipInput{Source: rel.Source, From: rel.From, To: rel.To, Predicate: rel.Predicate, Confidence: rel.Confidence})
		}
		return r, nil
	}
	return t, nil
}

func (s *Store) CloneVaultData(ctx context.Context, source, target [8]byte, onCopy func(int64)) (int64, error) {
	return s.copyVault(ctx, source, target, false, onCopy)
}

func (s *Store) MergeVaultData(ctx context.Context, source, target [8]byte, onCopy func(int64)) (int64, error) {
	return s.copyVault(ctx, source, target, true, onCopy)
}

func (s *Store) copyVault(ctx context.Context, source, target [8]byte, merge bool, onCopy func(int64)) (int64, error) {
	if source == target {
		return 0, v2.ErrInvalidRequest
	}
	v, err := s.Pin(ctx, source)
	if err != nil {
		return 0, err
	}
	defer v.Close()
	t, err := pinnedTransfer(v)
	if err != nil {
		return 0, err
	}
	t.episodes = v
	result, err := s.receive(ctx, target, t, merge, false, onCopy)
	return result.EngramCount, err
}

func (s *Store) receive(ctx context.Context, ws [8]byte, t transfer, merge, reset bool, onCopy func(int64)) (*storage.ExportResult, error) {
	result := &storage.ExportResult{}
	grant, err := s.resolve(ctx, ws, policy.OpMutate, true)
	if err != nil {
		return result, err
	}
	target, err := s.backend.Pin(ctx, grant)
	if err != nil {
		return result, err
	}
	defer target.Close()
	stats, err := target.Stats()
	if err != nil {
		return result, err
	}
	if !merge && stats.Total > 0 {
		return result, v2.ErrVaultExists
	}
	batch := func() *StoreBatch { return &StoreBatch{s: s, ws: ws, ctx: ctx, grant: grant} }
	var space [32]byte
	if t.space.Dim != 0 {
		space = t.space.SpaceID()
		ptr, ok, err := target.ActiveSpacePtr()
		if err != nil {
			return result, err
		}
		if ok && ptr.HasServing {
			if ptr.ServingSpaceID != space {
				return result, errors.New("incompatible embedding spaces")
			}
		} else {
			reg, err := v2.PrepareRegisterSpace(t.space)
			if err != nil {
				return result, err
			}
			active, err := v2.PrepareSetActiveSpacePtr(codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: space, Epoch: ptr.Epoch + 1}, ptr.Epoch)
			if err != nil {
				return result, err
			}
			b := batch()
			b.commands = []v2.Prepared{reg, active}
			if _, err = b.submit(); err != nil {
				return result, err
			}
		}
	}
	copied := make(map[id]bool)
	parents := make(map[id][]id)
	now := s.now()
	for _, key := range t.ids {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if _, found, err := target.Memories().GetHeader(key); err != nil {
			return result, err
		} else if found {
			continue
		}
		r, err := t.read(key)
		if err != nil {
			return result, err
		}
		e := r.memory
		if reset {
			e.CreatedAt = now
			e.UpdatedAt = now
			e.LastAccess = now
			e.AccessCount = 0
		}
		if !merge {
			e.AccessCount = 0
		}
		in, err := s.rememberInput(e, space)
		if err != nil {
			return result, err
		}
		in.Entities = r.entities
		in.Relationships = r.relationships
		meta := recordMetadata(e, codec.ProvenanceRecord{Event: "copy", Actor: e.CreatedBy})
		meta.Stages = r.stages
		p, err := v2.PrepareRecord(in, meta, s.clock)
		if err != nil {
			return result, err
		}
		b := batch()
		b.commands = []v2.Prepared{p}
		if r.upsert != nil {
			owner, err := v2.LookupUpsertKey(target, *r.upsert)
			if err != nil {
				return result, err
			}
			if owner == (id{}) {
				b.RepointUpsertKey(ws, *r.upsert, key)
			}
		}
		c, err := b.submit()
		if err != nil {
			return result, err
		}
		if c.Result.([]any)[0].(v2.RememberResult).DuplicateContent {
			continue
		}
		copied[key] = true
		for _, a := range r.edges {
			if a.Edge.RelType == codec.RelSupersedes {
				parents[key] = append(parents[key], a.TargetID)
			}
		}
		result.EngramCount++
		result.TotalKeys += int64(len(b.commands))
		if onCopy != nil {
			onCopy(result.EngramCount)
		}
	}
	order, err := transferOrder(t.ids, copied, parents)
	if err != nil {
		return result, err
	}
	present := func(key id) (bool, error) {
		if copied[key] {
			return true, nil
		}
		_, ok, err := target.Memories().GetHeader(key)
		return ok, err
	}
	for _, key := range order {
		r, err := t.read(key)
		if err != nil {
			return result, err
		}
		b := batch()
		for _, a := range r.edges {
			if ok, err := present(a.TargetID); err != nil {
				return result, err
			} else if ok {
				p, err := v2.PrepareImportAssociation(a, s.clock)
				if err := b.add(ctx, ws, p, err); err != nil {
					return result, err
				}
			}
		}
		for _, o := range r.ordinals {
			if ok, err := present(o.ChildID); err != nil {
				return result, err
			} else if ok {
				if err := b.WriteOrdinal(ctx, ws, key, o.ChildID, o.Ordinal); err != nil {
					return result, err
				}
			}
		}
		if _, err = b.submit(); err != nil {
			return result, err
		}
		result.TotalKeys += int64(len(b.commands))
	}
	if t.episodes != nil {
		if err := copyEpisodes(t.episodes, target, batch); err != nil {
			return result, err
		}
	}
	return result, nil
}

func copyEpisodes(source, target v2.View, batch func() *StoreBatch) error {
	episodes, err := source.ListEpisodes(0)
	if err != nil {
		return err
	}
	for _, ep := range episodes {
		if _, exists, err := target.GetEpisode(ep.ID); err != nil {
			return err
		} else if exists {
			continue
		}
		frames, err := source.ListEpisodeFrames(ep.ID)
		if err != nil {
			return err
		}
		b := batch()
		open := ep
		open.ClosedAt = nil
		create, err := v2.PreparePutEpisode(open)
		if err != nil {
			return err
		}
		b.commands = append(b.commands, create)
		for _, frame := range frames {
			row, err := v2.PreparePutEpisodeFrame(frame)
			if err != nil {
				return err
			}
			b.commands = append(b.commands, row)
		}
		if ep.ClosedAt != nil {
			closeEpisode, err := v2.PreparePutEpisode(ep)
			if err != nil {
				return err
			}
			b.commands = append(b.commands, closeEpisode)
		}
		if err := b.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ExportVaultData(ctx context.Context, ws [8]byte, name string, opts storage.ExportOpts, w io.Writer) (*storage.ExportResult, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	t, err := pinnedTransfer(v)
	if err != nil {
		return nil, err
	}
	var manifest []byte
	if spec := t.space; spec.Dim != 0 {
		full := spaces.SpaceSpec{Provider: spec.Provider, EndpointID: spec.EndpointID, Model: spec.Model, Revision: spec.ModelRev, Dim: int(spec.Dim), Pooling: spec.Pooling, QueryPrefix: spec.QueryPrefix, PassagePrefix: spec.PassagePrefix, Truncation: spec.Truncation, Normalization: spec.Normalization, Quantization: spec.Quantization}
		space, err := storage.ArchiveSpaceID(full)
		if err != nil {
			return nil, err
		}
		opts.EmbedderModel = spec.Model
		opts.Dimension = full.Dim
		manifest, err = msgpack.Marshal(storage.ActiveManifest(spaces.Space{ID: space, Dim: full.Dim}, full, space))
		if err != nil {
			return nil, err
		}
	}
	scan := func(visit func([]byte, []byte) error) error {
		var callers []id
		for _, key := range t.ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			e, err := readEngram(v, key)
			if err != nil {
				return err
			}
			raw, err := storage.EncodeArchiveEngram(e)
			if err != nil {
				return err
			}
			if err = visit(keys.EngramKey(ws, key), raw); err != nil {
				return err
			}
		}
		for _, reverse := range []bool{false, true} {
			for _, key := range t.ids {
				rows, err := v.Relations().GetForward(key, 0)
				if err != nil {
					return err
				}
				for _, a := range edges(rows, false) {
					k := keys.AssocFwdKey(ws, key, a.Weight, a.TargetID)
					if reverse {
						k = keys.AssocRevKey(ws, a.TargetID, a.Weight, key)
					}
					raw := storage.EncodeArchiveAssociation(a)
					if err = visit(k, raw[:]); err != nil {
						return err
					}
				}
			}
		}
		for _, key := range t.ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			ord, err := v.ListOrdinals(key)
			if err != nil {
				return err
			}
			for _, o := range ord {
				if err = visit(keys.OrdinalKey(ws, key, o.ChildID), binary.BigEndian.AppendUint32(nil, uint32(o.Ordinal))); err != nil {
					return err
				}
			}
		}
		for _, key := range t.ids {
			h, ok, err := v.Memories().GetHeader(key)
			if err != nil {
				return err
			}
			if ok && h.HasOwnerHash && h.Ownership == codec.OwnershipUpsert {
				owner, err := v2.LookupUpsertKey(v, h.OwnerHash)
				if err != nil {
					return err
				}
				if owner == key {
					if err = visit(keys.UpsertKeyKey(ws, h.OwnerHash), key[:]); err != nil {
						return err
					}
				}
			}
		}
		if manifest != nil {
			for _, key := range t.ids {
				if err := ctx.Err(); err != nil {
					return err
				}
				vec, ok, err := v.Vectors().GetVector(t.space.SpaceID(), key)
				if err != nil {
					return err
				}
				if !ok || vec.Origin == codec.VectorOriginLegacyUnattributed {
					continue
				}
				h, found, err := v.Memories().GetHeader(key)
				if err != nil {
					return err
				}
				if !found || h.InputRev != vec.InputRev {
					continue
				}
				if err = visit(keys.EmbeddingKey(ws, key), erf.EncodeQuantizedEmbedding(vec.ToFloat32())); err != nil {
					return err
				}
				if vec.Origin == codec.VectorOriginCaller {
					callers = append(callers, key)
				}
			}
			if err := visit(keys.SpaceManifestKey(ws), manifest); err != nil {
				return err
			}
			for _, key := range callers {
				if err := visit(keys.CallerEmbeddingKey(ws, key), []byte{1}); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	}
	return storage.WriteVaultArchive(name, opts, s.now(), w, scan)
}

func (s *Store) ImportVaultData(ctx context.Context, ws [8]byte, name string, opts storage.ImportOpts, r io.Reader) (*storage.ExportResult, error) {
	if keys.VaultPrefix(name) != ws {
		return nil, storage.ErrVaultNameCollision
	}
	var t transfer
	records := make(map[id]*transferRecord)
	get := func(key id) *transferRecord {
		if records[key] == nil {
			records[key] = &transferRecord{}
		}
		return records[key]
	}
	vectors := false
	m, space, err := storage.ReadVaultArchive(ctx, ws, opts, r, func(k, raw []byte) error {
		switch k[0] {
		case prefix.Engram:
			key := id(k[9:])
			e, err := storage.DecodeArchiveEngram(key, raw)
			if err != nil {
				return err
			}
			e.Associations = nil
			get(key).memory = e
			t.ids = append(t.ids, key)
		case prefix.Embedding:
			e := get(id(k[9:])).memory
			if e == nil {
				return v2.ErrDanglingEndpoint
			}
			e.Embedding = erf.DecodeQuantizedEmbedding(raw)
			if len(e.Embedding) == 0 {
				return codec.ErrInvalidVector
			}
			vectors = true
		case prefix.EmbedModel:
			if k[9] == 'a' {
				e := get(id(k[10:])).memory
				if e == nil {
					return v2.ErrDanglingEndpoint
				}
				e.CallerVector = true
			}
		case prefix.AssocFwd:
			if len(k) != 45 || len(raw) < 18 {
				return v2.ErrInvalidRequest
			}
			a := storage.DecodeArchiveAssociation(raw)
			a.TargetID = id(k[29:])
			a.Weight = keys.WeightFromComplement([4]byte(k[25:29]))
			rec := get(id(k[9:25]))
			rec.edges = append(rec.edges, v2.AssocRecord{SourceID: id(k[9:25]), TargetID: a.TargetID, Edge: archiveEdge(a)})
		case prefix.Ordinal:
			if len(k) != 41 || len(raw) != 4 {
				return v2.ErrInvalidRequest
			}
			rec := get(id(k[9:25]))
			rec.ordinals = append(rec.ordinals, storage.OrdinalEntry{ChildID: id(k[25:]), Ordinal: int32(binary.BigEndian.Uint32(raw))})
		case prefix.UpsertKey:
			if len(k) != 41 || len(raw) != 16 {
				return v2.ErrInvalidRequest
			}
			hash := [32]byte(k[9:])
			get(id(raw)).upsert = &hash
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if space != nil {
		spec := space.Specs[space.State.Active.ID]
		t.space = storage.ArchiveSpaceSpec(spec)
	} else if vectors {
		return nil, errors.New("missing embedding space manifest")
	}
	t.read = func(key id) (*transferRecord, error) { return records[key], nil }
	s.VaultPrefix(name)
	return s.receive(ctx, ws, t, true, opts.ResetMetadata || m.ResetMetadata, nil)
}

func transferOrder(keys []id, copied map[id]bool, parents map[id][]id) ([]id, error) {
	order := make([]id, 0, len(copied))
	pending := make(map[id]int)
	children := make(map[id][]id)
	for _, key := range keys {
		if !copied[key] {
			continue
		}
		for _, parent := range parents[key] {
			if copied[parent] {
				pending[key]++
				children[parent] = append(children[parent], key)
			}
		}
		if pending[key] == 0 {
			order = append(order, key)
		}
	}
	for i := 0; i < len(order); i++ {
		for _, child := range children[order[i]] {
			pending[child]--
			if pending[child] == 0 {
				order = append(order, child)
			}
		}
	}
	if len(order) != len(copied) {
		return nil, v2.ErrInvalidRequest
	}
	return order, nil
}

func archiveEdge(a storage.Association) codec.AssocEdge {
	e := codec.AssocEdge{RelType: codec.RelType(a.RelType), Weight: min(a.Weight, 1), Confidence: a.Confidence, PeakWeight: min(a.PeakWeight, 1), CoActivationCount: a.CoActivationCount}
	if !a.CreatedAt.IsZero() {
		e.TimePresenceMask |= codec.AssocTimeCreated
		e.CreatedAtNs = a.CreatedAt.UnixNano()
	}
	if a.LastActivated != 0 {
		e.TimePresenceMask |= codec.AssocTimeLastActivated
		e.LastActivatedAtNs = int64(a.LastActivated) * int64(time.Second)
	}
	if a.RestoredAt != 0 {
		e.TimePresenceMask |= codec.AssocTimeRestored
		e.RestoredAtNs = int64(a.RestoredAt) * int64(time.Second)
	}
	return e
}
