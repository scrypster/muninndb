package v2bridge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"slices"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func ids(raw [][16]byte, err error) ([]id, error) {
	if err != nil {
		return nil, err
	}
	out := make([]id, len(raw))
	for i, k := range raw {
		out[i] = k
	}
	return out, nil
}

func take[T any](rows []T, n int) []T {
	if n > 0 && len(rows) > n {
		return rows[:n]
	}
	return rows
}

func (s *Store) ListByState(ctx context.Context, ws [8]byte, state storage.LifecycleState, limit int) ([]id, error) {
	return s.ListByStateFrom(ctx, ws, state, id{}, limit)
}

func (s *Store) ListByStateFrom(ctx context.Context, ws [8]byte, state storage.LifecycleState, after id, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return ids(v.ListByState(codec.LifecycleState(state), limit, after))
}

func (s *Store) ListByTag(ctx context.Context, ws [8]byte, tag string, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return ids(v.ListByTag(tag, limit))
}

func (s *Store) ListByCreator(ctx context.Context, ws [8]byte, creator string, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return ids(v.ListByCreator(creator, limit))
}

func (s *Store) ListByRawTagRange(ctx context.Context, ws [8]byte, raw string, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return ids(v.ListByRawTagRange(raw, limit))
}

func (s *Store) RecentActive(ctx context.Context, ws [8]byte, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return ids(v.RecentActive(limit))
}

func (s *Store) ListByCreatedDesc(ctx context.Context, ws [8]byte, limit int, before id) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return ids(v.ListByCreatedDesc(limit, before))
}

func (s *Store) ScanRawTagRange(ctx context.Context, ws [8]byte, tag string, lower, upper []byte, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	raw, err := v.ListByRawTagRange(tag+":", 0)
	if err != nil {
		return nil, err
	}
	var out []id
	for _, key := range raw {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, ok, err := v.Memories().GetHeader(key)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for _, t := range h.Tags {
			k, val, ok := storage.SplitRawTagKV(t)
			if !ok || k != tag {
				continue
			}
			encoded := keys.RawTagRangeKey(ws, keys.Hash(k), []byte(val), key)
			if bytes.Compare(encoded, lower) >= 0 && (len(upper) == 0 || bytes.Compare(encoded, upper) < 0) {
				out = append(out, key)
				break
			}
		}
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func allIDs(v v2.View) ([]id, error) {
	live, err := ids(v.ListByCreatedDesc(0, [16]byte{}))
	if err != nil {
		return nil, err
	}
	trash, err := ids(v.Memories().ListByState(codec.StateSoftDeleted))
	if err != nil {
		return nil, err
	}
	return append(live, trash...), nil
}

func keyMillis(key id) int64 {
	return int64(binary.BigEndian.Uint64(key[:8]) >> 16)
}

func pageSize(limit int) int {
	if limit <= 0 {
		return 50
	}
	return limit
}

func inRange(ctx context.Context, candidates []id, since, until time.Time, newest bool, limit int) ([]id, error) {
	var rows []id
	for _, key := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ms := keyMillis(key)
		if ms >= since.UnixMilli() && (until.IsZero() || ms <= until.UnixMilli()) {
			rows = append(rows, key)
		}
	}
	slices.SortFunc(rows, storage.CompareULIDs)
	if newest {
		slices.Reverse(rows)
	}
	return take(rows, limit), nil
}

func created(ctx context.Context, v v2.View, since, until time.Time, newest bool, limit int) ([]id, error) {
	candidates, err := allIDs(v)
	if err != nil {
		return nil, err
	}
	return inRange(ctx, candidates, since, until, newest, limit)
}

func (s *Store) EngramIDsByCreatedRangeNewestFirst(ctx context.Context, ws [8]byte, since, until time.Time, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return created(ctx, v, since, until, true, pageSize(limit))
}

func (s *Store) EngramIDsByCreatedRange(ctx context.Context, ws [8]byte, since, until time.Time, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return created(ctx, v, since, until, false, pageSize(limit))
}

func (s *Store) EngramsByCreatedSince(ctx context.Context, ws [8]byte, since time.Time, offset, limit int) ([]*storage.Engram, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	keys, err := created(ctx, v, since, time.Time{}, false, 0)
	if err != nil {
		return nil, err
	}
	return readMany(ctx, v, take(keys[min(len(keys), max(0, offset)):], pageSize(limit)), 0)
}

func (s *Store) LiveEngramsCreatedSinceNewestFirst(ctx context.Context, ws [8]byte, since time.Time, before *id, offset, limit int) ([]*storage.Engram, int, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, 0, emptyVaultError(err)
	}
	defer v.Close()
	var cursor id
	if before != nil {
		cursor = *before
	}
	candidates, err := ids(v.ListByCreatedDesc(0, cursor))
	if err != nil {
		return nil, 0, err
	}
	keys, err := inRange(ctx, candidates, since, time.Time{}, true, 0)
	if err != nil {
		return nil, 0, err
	}
	rows, err := readMany(ctx, v, take(keys[min(len(keys), max(0, offset)):], pageSize(limit)), 0)
	return rows, len(keys), err
}

func (s *Store) CountEngramsByDay(ctx context.Context, ws [8]byte, since, until time.Time) (map[string]int64, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	keys, err := allIDs(v)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64)
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ms := keyMillis(k)
		if ms >= since.UnixMilli() && (until.IsZero() || ms <= until.UnixMilli()) {
			t := time.UnixMilli(ms).In(since.Location())
			out[t.Format(time.DateOnly)]++
		}
	}
	return out, nil
}

func (s *Store) ListByStateInRange(ctx context.Context, ws [8]byte, state storage.LifecycleState, since, until time.Time, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	candidates, err := ids(v.Memories().ListByState(codec.LifecycleState(state)))
	if err != nil {
		return nil, err
	}
	return inRange(ctx, candidates, since, until, false, pageSize(limit))
}

func (s *Store) ListByCreatorInRange(ctx context.Context, ws [8]byte, creator string, since, until time.Time, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	candidates, err := ids(v.ListByCreator(creator, 0))
	if err != nil {
		return nil, err
	}
	return inRange(ctx, candidates, since, until, false, pageSize(limit))
}

func (s *Store) ListByTagInRange(ctx context.Context, ws [8]byte, tag string, since, until time.Time, limit int) ([]id, error) {
	return s.ListByTagsAllInRange(ctx, ws, []string{tag}, since, until, limit)
}

func (s *Store) ListByTagsAllInRange(ctx context.Context, ws [8]byte, tags []string, since, until time.Time, limit int) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	var candidates []id
	for i, t := range tags {
		list, err := ids(v.ListByTag(t, 0))
		if err != nil {
			return nil, err
		}
		if i == 0 {
			candidates = list
			continue
		}
		matches := make(map[id]bool, len(list))
		for _, k := range list {
			matches[k] = true
		}
		candidates = slices.DeleteFunc(candidates, func(k id) bool { return !matches[k] })
	}
	return inRange(ctx, candidates, since, until, true, pageSize(limit))
}

func (s *Store) ScanLastAccessDesc(ctx context.Context, ws [8]byte, fn func(id, int64) error) error {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return emptyVaultError(err)
	}
	defer v.Close()
	keys, err := allIDs(v)
	if err != nil {
		return err
	}
	type entry struct {
		k  id
		ns int64
	}
	var rows []entry
	for _, k := range keys {
		h, ok, err := v.Memories().GetHeader(k)
		if err != nil {
			return err
		}
		if ok && h.HasLastAccess() {
			rows = append(rows, entry{k, h.LastAccessNs})
		}
	}
	slices.SortFunc(rows, func(a, b entry) int {
		if c := cmp.Compare(b.ns, a.ns); c != 0 {
			return c
		}
		return storage.CompareULIDs(a.k, b.k)
	})
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(row.k, time.Unix(0, row.ns).UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ScanEngrams(ctx context.Context, ws [8]byte, fn func(*storage.Engram) error) error {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return emptyVaultError(err)
	}
	defer v.Close()
	keys, err := allIDs(v)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		e, err := readEngram(v, key)
		if err != nil {
			return err
		}
		if e != nil {
			if err = fn(e); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) RetiredIDs(ctx context.Context, ws [8]byte) (storage.RetiredView, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return storage.RetiredView{}, emptyVaultError(err)
	}
	defer v.Close()
	deleted, err := v.Memories().ListByState(codec.StateSoftDeleted)
	if err != nil {
		return storage.RetiredView{}, err
	}
	archived, err := v.Memories().ListByState(codec.StateArchived)
	if err != nil {
		return storage.RetiredView{}, err
	}
	return storage.NewRetiredView(append(deleted, archived...)), nil
}
