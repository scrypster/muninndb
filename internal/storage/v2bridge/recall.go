package v2bridge

import (
	"context"

	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) WriteRecallEvent(ctx context.Context, ws [8]byte, key id, e *storage.RecallEvent) error {
	if e == nil {
		return v2.ErrInvalidRequest
	}
	row := codec.RecallEvent{ID: key, Context: e.Context, Threshold: e.Threshold, SurfacedAt: e.SurfacedAt, Version: e.Version, RecallCred: e.RecallCred, RecallSess: e.RecallSess}
	for _, entry := range e.Entries {
		row.Entries = append(row.Entries, codec.RecallSurfacedEntry(entry))
	}
	return s.PutRecallEvent(ctx, ws, v2.RecallEventInput{Event: &row})
}

func recallEvent(r codec.RecallEvent) *storage.RecallEvent {
	e := &storage.RecallEvent{Context: r.Context, Threshold: r.Threshold, SurfacedAt: r.SurfacedAt, Version: r.Version, RecallCred: r.RecallCred, RecallSess: r.RecallSess}
	for _, entry := range r.Entries {
		e.Entries = append(e.Entries, storage.RecallSurfacedEntry(entry))
	}
	return e
}

func (s *Store) RecallEventEntries(ctx context.Context, ws [8]byte, keys []id, purpose storage.RecallEventPurpose) (map[id]*storage.RecallEvent, error) {
	if err := storage.AuthorizeRecallRead("entries", purpose); err != nil {
		return nil, err
	}
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	out := make(map[id]*storage.RecallEvent, len(keys))
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row, ok, err := v2.LookupRecallEvent(v, key)
		if err != nil {
			return nil, err
		}
		if ok {
			out[key] = recallEvent(row)
		}
	}
	return out, nil
}

func (s *Store) GetRecallEvent(ctx context.Context, ws [8]byte, key id, purpose storage.RecallEventPurpose) (*storage.RecallEvent, error) {
	out, err := s.RecallEventEntries(ctx, ws, []id{key}, purpose)
	return out[key], err
}

func (s *Store) RecallEventExists(ws [8]byte, key id) bool {
	v, err := s.Pin(context.Background(), ws)
	if err != nil {
		return false
	}
	defer v.Close()
	_, ok, err := v2.LookupRecallEvent(v, key)
	return err == nil && ok
}

func (s *Store) ScanRecallEvents(ctx context.Context, ws [8]byte, purpose storage.RecallEventPurpose, fn func(id, *storage.RecallEvent) error) error {
	if err := storage.AuthorizeRecallRead("scan", purpose); err != nil {
		return err
	}
	rows, err := s.listRecallEvents(ctx, ws, 0)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(row.ID, recallEvent(row)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CountRecallEventsSince(ctx context.Context, ws [8]byte, since time.Time) (int, error) {
	rows, err := s.listRecallEvents(ctx, ws, 0)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, row := range rows {
		if keyMillis(row.ID) >= since.UnixMilli() {
			n++
		}
	}
	return n, nil
}
