package v2bridge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

type id = storage.ULID

func timestamp(ns int64, ok bool) time.Time {
	if !ok {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

func nanos(t time.Time) *int64 {
	if t.IsZero() {
		return nil
	}
	n := t.UnixNano()
	return &n
}

func meta(h *codec.HeaderV2) *storage.EngramMeta {
	return &storage.EngramMeta{ID: h.ID, CreatedAt: timestamp(h.CreatedAtNs, h.HasCreatedAt()), UpdatedAt: timestamp(h.UpdatedAtNs, h.HasUpdatedAt()), LastAccess: timestamp(h.LastAccessNs, h.HasLastAccess()), ValidFrom: timestamp(h.ValidFromNs, h.HasValidFrom()), ValidUntil: timestamp(h.ValidUntilNs, h.HasValidUntil()), Confidence: h.Confidence, Relevance: h.Relevance, Stability: h.Stability, AccessCount: h.AccessCount, State: storage.LifecycleState(h.State), MemoryType: storage.MemoryType(h.MemoryType), Trust: storage.TrustLevel(h.Trust), Importance: h.Importance}
}

func readEngram(v v2.View, key id) (*storage.Engram, error) {
	return readEngramAt(v, key, 0)
}

func readEngramAt(v v2.View, key id, stamp int64) (*storage.Engram, error) {
	e, err := readRecordAt(v, key, stamp)
	if err != nil || e == nil {
		return nil, err
	}
	vec, found, err := servingVector(v, key)
	if err != nil {
		return nil, err
	}
	if found {
		e.CallerVector = vec.Origin == codec.VectorOriginCaller
		e.Embedding = vec.ToFloat32()
		e.EmbedDim = storage.EmbedDimension(storage.DimFromLen(len(e.Embedding)))
	}
	return e, nil
}
func readRecord(v v2.View, key id) (*storage.Engram, error) {
	return readRecordAt(v, key, 0)
}

func readRecordAt(v v2.View, key id, stamp int64) (*storage.Engram, error) {
	h, body, ok, err := v.Memories().Get(key)
	if err != nil || !ok {
		return nil, err
	}
	if stamp != 0 {
		v2.CacheAccessTime(v, h, stamp)
	}
	return record(h, body), nil
}

func record(h *codec.HeaderV2, body string) *storage.Engram {
	m := meta(h)
	e := &storage.Engram{ID: m.ID, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt, LastAccess: m.LastAccess, ValidFrom: m.ValidFrom, ValidUntil: m.ValidUntil, Confidence: m.Confidence, Relevance: m.Relevance, Stability: m.Stability, AccessCount: m.AccessCount, State: m.State, MemoryType: m.MemoryType, Trust: m.Trust, Importance: m.Importance, Concept: h.Concept, CreatedBy: h.CreatedBy, Content: body, Tags: h.Tags, Summary: h.Summary, KeyPoints: h.KeyPoints, TypeLabel: h.TypeLabel, Classification: h.Classification, DedupMode: storage.DedupIndependent}
	if h.Ownership == codec.OwnershipContent {
		e.DedupMode = storage.DedupByContent
	}
	return e
}

func (s *Store) GetEngram(ctx context.Context, ws [8]byte, key id) (*storage.Engram, error) {
	v, err := s.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer v.Close()
	e, err := readEngramAt(v, key, s.accessStamp(ctx))
	if e == nil && err == nil {
		return nil, storage.ErrNotFound
	}
	return e, err
}

func (s *Store) GetEngramUncached(ctx context.Context, ws [8]byte, key id) (*storage.Engram, error) {
	return s.GetEngram(storage.ContextWithNoAccessCacheStamp(ctx), ws, key)
}

func (s *Store) RequireEngram(ws [8]byte, key id) error {
	_, err := s.GetEngram(context.Background(), ws, key)
	return err
}

func (s *Store) GetEngrams(ctx context.Context, ws [8]byte, ids []id) ([]*storage.Engram, error) {
	v, err := s.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return make([]*storage.Engram, len(ids)), nil
	}
	if err != nil {
		return nil, err
	}
	defer v.Close()
	return readMany(ctx, v, ids, s.accessStamp(ctx))
}

func (s *Store) accessStamp(ctx context.Context) int64 {
	if storage.NoAccessCacheStampFromContext(ctx) {
		return 0
	}
	return s.clock.NowUnixNano()
}

func readMany(ctx context.Context, v v2.View, ids []id, stamp int64) ([]*storage.Engram, error) {
	out := make([]*storage.Engram, len(ids))
	for i, key := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e, err := readRecordAt(v, key, stamp)
		if err != nil {
			return nil, err
		}
		out[i] = e
	}
	return out, nil
}

func (s *Store) GetMetadata(ctx context.Context, ws [8]byte, ids []id) ([]*storage.EngramMeta, error) {
	v, err := s.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return make([]*storage.EngramMeta, len(ids)), nil
	}
	if err != nil {
		return nil, err
	}
	defer v.Close()
	ptr, active, err := v.ActiveSpacePtr()
	if err != nil {
		return nil, err
	}
	out := make([]*storage.EngramMeta, len(ids))
	for i, key := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, ok, err := v.Memories().GetHeader(key)
		if err != nil {
			return nil, err
		}
		if ok {
			out[i] = meta(h)
			if active && ptr.HasServing {
				vec, found, err := v.Vectors().GetVector(ptr.ServingSpaceID, key)
				if err != nil {
					return nil, err
				}
				if found && vec.InputRev == h.InputRev {
					out[i].EmbedDim = storage.EmbedDimension(storage.DimFromLen(int(vec.Dim)))
				}
			}
		}
	}
	return out, nil
}

func (s *Store) GetConfidence(ctx context.Context, ws [8]byte, key id) (float32, error) {
	rows, err := s.GetMetadata(ctx, ws, []id{key})
	if err != nil {
		return 0, err
	}
	if rows[0] == nil {
		return 0, storage.ErrNotFound
	}
	return rows[0].Confidence, nil
}

func (s *Store) UpdateMetadata(ctx context.Context, ws [8]byte, key id, m *storage.EngramMeta) error {
	if m == nil {
		return v2.ErrInvalidRequest
	}
	trust, state := codec.TrustLevel(m.Trust), codec.LifecycleState(m.State)
	u := v2.MetaUpdate{
		ID: key, State: &state, Confidence: &m.Confidence, Stability: &m.Stability, Relevance: &m.Relevance,
		AccessCount: &m.AccessCount, LastAccessNs: nanos(m.LastAccess), UpdatedAtNs: nanos(m.UpdatedAt),
	}
	if m.Trust != storage.TrustUnset {
		u.Trust = &trust
	}
	return s.update(ctx, ws, u)
}

func (s *Store) update(ctx context.Context, ws [8]byte, u v2.MetaUpdate) error {
	p, err := v2.PrepareUpdateMeta(u)
	return s.write(ctx, ws, p, err)
}

func (s *Store) UpdateConfidence(ctx context.Context, ws [8]byte, key id, value float32) error {
	return s.update(ctx, ws, v2.MetaUpdate{ID: key, Confidence: &value})
}

func (s *Store) UpdateTrust(ctx context.Context, ws [8]byte, key id, value storage.TrustLevel) error {
	t := codec.TrustLevel(value)
	return s.update(ctx, ws, v2.MetaUpdate{ID: key, Trust: &t})
}

func (s *Store) UpdateRelevance(ctx context.Context, ws [8]byte, key id, r, st float32) error {
	return s.update(ctx, ws, v2.MetaUpdate{ID: key, Relevance: &r, Stability: &st})
}

func (s *Store) EngramLastAccessNs(ws [8]byte, key id) int64 {
	v, err := s.Pin(context.Background(), ws)
	if err != nil {
		return 0
	}
	defer v.Close()
	h, ok, err := v.Memories().GetHeader(key)
	if err != nil || !ok || !h.HasLastAccess() {
		return 0
	}
	return v2.CacheAccessTime(v, h, 0)
}

func (s *Store) DeleteEngram(ctx context.Context, ws [8]byte, key id) (*storage.Engram, error) {
	e, err := s.GetEngram(ctx, ws, key)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p, err := v2.PrepareHardDelete(key)
	if err != nil {
		return nil, err
	}
	result, err := submit[v2.HardDeleteResult](s, ctx, ws, p, nil)
	if err != nil {
		return nil, err
	}
	if !result.Deleted {
		return nil, storage.ErrNotFound
	}
	return e, nil
}

func (s *Store) UpdateTagsLocked(ctx context.Context, ws [8]byte, key id, tags []string) (*storage.TagChange, error) {
	prev, err := s.GetEngram(ctx, ws, key)
	if err != nil {
		return nil, err
	}
	if err = s.UpdateTags(ctx, ws, key, tags); err != nil {
		return nil, err
	}
	e, err := s.GetEngram(ctx, ws, key)
	if err != nil {
		return nil, err
	}
	return &storage.TagChange{Engram: e, PreviousTags: prev.Tags}, nil
}

func (s *Store) SoftDeleteLocked(ctx context.Context, ws [8]byte, key id) (*storage.Engram, error) {
	if err := s.SoftDelete(ctx, ws, key); err != nil {
		return nil, err
	}
	return s.GetEngram(ctx, ws, key)
}

func (s *Store) RestoreLocked(ctx context.Context, ws [8]byte, key id) (*storage.Engram, error) {
	if err := s.Restore(ctx, ws, key); err != nil {
		if errors.Is(err, v2.ErrInvalidRequest) {
			return nil, fmt.Errorf("engram %s is not soft-deleted or archived: %w", key, err)
		}
		return nil, err
	}
	return s.GetEngram(ctx, ws, key)
}

func (s *Store) WriteEngram(ctx context.Context, ws [8]byte, e *storage.Engram) (id, error) {
	b := &StoreBatch{s: s}
	if err := b.WriteEngram(ctx, ws, e); err != nil {
		return id{}, err
	}
	c, err := b.submit()
	if err != nil {
		return id{}, err
	}
	results := c.Result.([]any)
	result := results[len(results)-1].(v2.RememberResult)
	e.ID = result.ID
	return e.ID, nil
}

func (s *Store) WriteEngramBatch(ctx context.Context, items []storage.EngramBatchItem) ([]id, []error) {
	ids, errs := make([]id, len(items)), make([]error, len(items))
	for start := 0; start < len(items); {
		end := start
		for end < len(items) && end-start < v2.DefaultGroupCommitMaxReqs {
			item := items[end]
			e := item.Engram
			if item.WSPrefix != items[start].WSPrefix || e == nil || e.InitialSpace != nil || len(e.Embedding) > 0 || len(e.Associations) > 0 {
				break
			}
			end++
		}
		if end <= start+1 {
			item := items[start]
			ids[start], errs[start] = s.WriteEngram(ctx, item.WSPrefix, item.Engram)
			start++
			continue
		}
		s.writeRecords(ctx, items[start:end], ids[start:end], errs[start:end])
		start = end
	}
	return ids, errs
}

func (s *Store) writeRecords(ctx context.Context, items []storage.EngramBatchItem, ids []id, errs []error) {
	b := &StoreBatch{s: s}
	for _, item := range items {
		if err := b.WriteEngram(ctx, item.WSPrefix, item.Engram); err != nil {
			break
		}
	}
	c, err := b.submit()
	if err != nil {
		if b.err != nil || errors.Is(err, v2.ErrConflict) || errors.Is(err, v2.ErrTooLarge) {
			for i, item := range items {
				ids[i], errs[i] = s.WriteEngram(ctx, item.WSPrefix, item.Engram)
			}
		} else {
			for i := range errs {
				errs[i] = err
			}
		}
		return
	}
	for i, result := range c.Result.([]any) {
		ids[i] = result.(v2.RememberResult).ID
		items[i].Engram.ID = ids[i]
	}
}

func (s *Store) rememberInput(e *storage.Engram, space [32]byte) (v2.RememberInput, error) {
	if e == nil {
		return v2.RememberInput{}, v2.ErrInvalidRequest
	}
	if err := erf.ValidateFieldSizes(&erf.Engram{Concept: e.Concept, Content: e.Content, CreatedBy: e.CreatedBy}); err != nil {
		return v2.RememberInput{}, err
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = s.now()
	}
	if e.ID == (id{}) {
		e.ID = v2.NewULIDAt(e.CreatedAt.UnixNano())
	}
	if e.State == 0 {
		e.State = storage.StateActive
	}
	if e.Confidence == 0 {
		e.Confidence = 1
	}
	if e.Stability == 0 {
		e.Stability = 30
	}
	if e.UpdatedAt.IsZero() {
		e.UpdatedAt = e.CreatedAt
	}
	if e.LastAccess.IsZero() {
		e.LastAccess = e.CreatedAt
	}
	in := v2.RememberInput{ID: e.ID, Concept: e.Concept, Content: e.Content, CreatedBy: e.CreatedBy, Tags: e.Tags, Summary: e.Summary, KeyPoints: e.KeyPoints, TypeLabel: e.TypeLabel, MemoryType: codec.MemoryType(e.MemoryType), Trust: codec.TrustLevel(e.Trust), Classification: e.Classification, Confidence: e.Confidence, Stability: e.Stability, Importance: e.Importance, CreatedAtNs: nanos(e.CreatedAt), ValidFromNs: nanos(e.ValidFrom), ValidUntilNs: nanos(e.ValidUntil), DedupByContent: e.DedupMode == storage.DedupByContent}
	for _, a := range e.Associations {
		in.Associations = append(in.Associations, v2.InlineAssocInput{CreatedAtNs: archiveEdge(a).CreatedAtNs, TargetID: a.TargetID, RelType: codec.RelType(a.RelType), Weight: a.Weight, Confidence: a.Confidence})
	}
	if len(e.Embedding) > 0 {
		in.SpaceID = space
		in.Embedding = e.Embedding
		in.VectorOrigin = codec.VectorOriginGenerated
		if e.CallerVector {
			in.VectorOrigin = codec.VectorOriginCaller
		}
	}
	return in, nil
}

func (s *Store) EditInput(ctx context.Context, ws [8]byte, e *storage.Engram) error {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return err
	}
	defer v.Close()
	h, found, err := v.Memories().GetHeader(e.ID)
	if err != nil {
		return err
	}
	if !found {
		return storage.ErrNotFound
	}
	cmd, err := v2.PrepareEditInput(e.ID, h.InputRev, e.Concept, e.Content)
	if err != nil {
		return err
	}
	_, err = s.SubmitPinned(ctx, v.Stamp(), cmd)
	return err
}
