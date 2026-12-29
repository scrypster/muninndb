package v2bridge

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) GetEmbedding(ctx context.Context, ws [8]byte, key id) ([]float32, error) {
	rows, err := s.GetEmbeddings(ctx, ws, []id{key})
	if err != nil {
		return nil, err
	}
	return rows[0], nil
}

func (s *Store) GetEmbeddings(ctx context.Context, ws [8]byte, keys []id) ([][]float32, error) {
	v, err := s.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return make([][]float32, len(keys)), nil
	}
	if err != nil {
		return nil, err
	}
	defer v.Close()
	out := make([][]float32, len(keys))
	ptr, ok, err := v.ActiveSpacePtr()
	if err != nil || !ok || !ptr.HasServing {
		return out, err
	}
	for i, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		vec, ok, err := v.Vectors().GetVector(ptr.ServingSpaceID, k)
		if err != nil {
			return nil, err
		}
		if !ok || vec.Origin == codec.VectorOriginLegacyUnattributed {
			continue
		}
		h, ok, err := v.Memories().GetHeader(k)
		if err != nil {
			return nil, err
		}
		if ok && vec.InputRev == h.InputRev {
			out[i] = vec.ToFloat32()
		}
	}
	return out, nil
}

func (s *Store) GetLease(ctx context.Context, ws [8]byte, key id) (storage.Lease, error) {
	rows, err := s.GetLeases(ctx, ws, []id{key})
	if err != nil {
		return storage.Lease{}, err
	}
	return rows[0], nil
}

func (s *Store) GetLeases(ctx context.Context, ws [8]byte, keys []id) ([]storage.Lease, error) {
	v, err := s.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return make([]storage.Lease, len(keys)), nil
	}
	if err != nil {
		return nil, err
	}
	defer v.Close()
	out := make([]storage.Lease, len(keys))
	for i, k := range keys {
		l, _, err := v.Memories().GetLease(k)
		if err != nil {
			return nil, err
		}
		out[i] = storage.Lease{Owner: l.Owner, Heartbeat: l.HeartbeatNs, TTLSeconds: l.TTLNs / 1e9}
	}
	return out, nil
}

func (s *Store) WriteCoherence(ws [8]byte, data [7]int64) error {
	p, err := v2.PreparePutCoherence(codec.Coherence{Counters: data})
	return s.write(context.Background(), ws, p, err)
}

func (s *Store) ReadCoherence(ws [8]byte) ([7]int64, bool, error) {
	v, err := s.Pin(context.Background(), ws)
	if err != nil {
		return [7]int64{}, false, emptyVaultError(err)
	}
	defer v.Close()
	c, ok, err := v.GetCoherence()
	return c.Counters, ok, err
}

func (s *Store) ListChildOrdinals(ctx context.Context, ws [8]byte, parent id) ([]storage.OrdinalEntry, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.ListOrdinals(parent)
	if err != nil {
		return nil, err
	}
	out := make([]storage.OrdinalEntry, len(rows))
	for i, r := range rows {
		out[i] = storage.OrdinalEntry{ChildID: r.ChildID, Ordinal: r.Ordinal}
	}
	return out, nil
}

func (s *Store) ReadOrdinal(ctx context.Context, ws [8]byte, parent, child id) (int32, bool, error) {
	rows, err := s.ListChildOrdinals(ctx, ws, parent)
	if err != nil {
		return 0, false, err
	}
	for _, r := range rows {
		if r.ChildID == child {
			return r.Ordinal, true, nil
		}
	}
	return 0, false, nil
}

func (s *Store) DeleteEngramOrdinal(ctx context.Context, ws [8]byte, parent, child id) error {
	return s.DeleteOrdinal(ctx, ws, parent, child)
}

func (s *Store) GetContradictionRecords(ctx context.Context, ws [8]byte) ([]storage.ContradictionRecord, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.ListContradictions(0)
	if err != nil {
		return nil, err
	}
	out := make([]storage.ContradictionRecord, len(rows))
	for i, r := range rows {
		out[i] = storage.ContradictionRecord{A: r.A, B: r.B, DetectedAt: timestamp(r.DetectedAtNs, true)}
	}
	return out, nil
}

func (s *Store) GetContradictions(ctx context.Context, ws [8]byte) ([][2]id, error) {
	rows, err := s.GetContradictionRecords(ctx, ws)
	if err != nil {
		return nil, err
	}
	out := make([][2]id, len(rows))
	for i, r := range rows {
		out[i] = [2]id{r.A, r.B}
	}
	return out, nil
}

func (s *Store) GetTopTransitions(ctx context.Context, ws [8]byte, src [16]byte, k int) ([]storage.TransitionTarget, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.ListPASTransitions(0)
	if err != nil {
		return nil, err
	}
	var out []storage.TransitionTarget
	for _, r := range rows {
		if r.Src == src {
			out = append(out, storage.TransitionTarget{ID: r.Dst, Count: r.Count})
		}
	}
	slices.SortFunc(out, func(a, b storage.TransitionTarget) int {
		if d := cmp.Compare(b.Count, a.Count); d != 0 {
			return d
		}
		return storage.CompareULIDs(b.ID, a.ID)
	})
	return take(out, k), nil
}

func (s *Store) SetTransitionBatch(ctx context.Context, sets []storage.TransitionSet) error {
	groups := make(map[[8]byte][]v2.Prepared)
	for _, row := range sets {
		p, err := v2.PreparePutPASTransition(codec.PASTransition{Src: row.Src, Dst: row.Dst, Count: row.Count})
		if err != nil {
			return err
		}
		groups[row.WS] = append(groups[row.WS], p)
	}
	for ws, group := range groups {
		p, err := v2.PrepareBatch(group...)
		if err = s.write(ctx, ws, p, err); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) TransitionCache() *storage.TransitionCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transitions == nil {
		s.transitions = storage.NewTransitionCache(s, s.now)
	}
	return s.transitions
}

func (s *Store) GetUpsertKey(ctx context.Context, ws [8]byte, hash [32]byte) (id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return id{}, emptyVaultError(err)
	}
	defer v.Close()
	return v2.LookupUpsertKey(v, hash)
}

func (s *Store) FindDuplicate(ctx context.Context, ws [8]byte, hash [32]byte, content string, now time.Time) (*storage.Engram, error) {
	if storage.ContentHash(content) != hash {
		return nil, nil
	}
	rows, err := s.FindDuplicates(ctx, ws, []string{content}, now)
	return rows[content], err
}
func (s *Store) FindDuplicates(ctx context.Context, ws [8]byte, contents []string, now time.Time) (map[string]*storage.Engram, error) {
	pending := make(map[string]bool, len(contents))
	for _, content := range contents {
		pending[content] = true
	}
	found := make(map[string]*storage.Engram)
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	err = v.Memories().ScanBodies(func(k [16]byte, body string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !pending[body] {
			return false, nil
		}
		h, ok, err := v.Memories().GetHeader(k)
		if err != nil {
			return false, err
		}
		if !ok || h.Ownership != codec.OwnershipContent || h.State == codec.StateSoftDeleted || meta(h).IsExpired(now) {
			return false, nil
		}
		e, err := readEngram(v, k)
		if err != nil {
			return false, err
		}
		found[body] = e
		delete(pending, body)
		return len(pending) == 0, nil
	})
	return found, err
}

func (s *Store) CheckIdempotency(ctx context.Context, op string) (*storage.IdempotencyReceipt, error) {
	names, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	var match *storage.IdempotencyReceipt
	for _, name := range names {
		v, err := s.Pin(ctx, s.VaultPrefix(name))
		if err != nil {
			return nil, err
		}
		rec, ok, err := v2.LookupReceipt(v, op)
		v.Close()
		if err != nil {
			return nil, err
		}
		if !ok || rec.HasExpiry && rec.ExpiresAtNs <= s.clock.NowUnixNano() {
			continue
		}
		if match != nil {
			return nil, v2.ErrConflict
		}
		match = &storage.IdempotencyReceipt{EngramID: id(rec.EngramID).String(), CreatedAt: rec.CreatedAtNs}
	}
	return match, nil
}

func (s *Store) WriteIdempotency(ctx context.Context, op, key string) error {
	k, err := storage.ParseULID(key)
	if err != nil {
		return err
	}
	names, err := s.list(ctx)
	if err != nil {
		return err
	}
	var target *v2.Stamp
	for _, name := range names {
		v, err := s.Pin(ctx, s.VaultPrefix(name))
		if err != nil {
			return err
		}
		stamp := v.Stamp()
		_, ok, err := v.Memories().GetHeader(k)
		v.Close()
		if err != nil {
			return err
		}
		if ok {
			if target != nil {
				return v2.ErrConflict
			}
			target = &stamp
		}
	}
	if target == nil {
		return storage.ErrNotFound
	}
	p, err := v2.PreparePutIdempotencyReceipt(op, codec.IdempotencyReceipt{EngramID: k, CreatedAtNs: s.clock.NowUnixNano()})
	if err != nil {
		return err
	}
	_, err = s.SubmitPinned(ctx, *target, p)
	return err
}
