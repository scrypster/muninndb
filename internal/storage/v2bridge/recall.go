package v2bridge

import (
	"context"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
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

func (s *Store) UpsertRecallLabel(ctx context.Context, ws [8]byte, event, k id, cred [8]byte, l storage.RecallLabel, h *storage.RecallROHeader) (storage.RecallLabel, bool, error) {
	row := codec.RecallLabel{EventID: event, EngramID: k, CredHash: cred, Polarity: l.Polarity, Count: 1, FirstAt: l.LastAt, LastAt: l.LastAt, Membership: l.Membership, Rank: l.Rank, SetSize: l.SetSize, Source: l.Source, RecallCred: l.RecallCred, RecallSess: l.RecallSess, LabelSess: l.LabelSess, Self: l.Self, Superseded: l.Superseded, Channel: l.Channel}
	var header *codec.RecallReadOnlyHeader
	if h != nil {
		header = &codec.RecallReadOnlyHeader{EventID: event, Unverified: h.Unverified, RecallCred: h.RecallCred, RecallSess: h.RecallSess, At: h.At}
	}
	cmd, err := v2.PrepareRecallLabel(row, header)
	r, err := submit[codec.RecallLabel](s, ctx, ws, cmd, err)
	return recallLabel(r), r.Count == 1, err
}

func marker(r codec.RecallDayMarker) storage.RecallDayMarker {
	return storage.RecallDayMarker{Posts: r.Posts, FirstAt: r.FirstAt, BumpedAt: r.BumpedAt, Verified: r.Verified, Token: r.Token, Legacy: r.Legacy, Positive: r.Positive, Negative: r.Negative}
}

func (s *Store) UpsertRecallDayMarker(ctx context.Context, ws [8]byte, day int64, k id, cred [8]byte, now int64, bump bool, post storage.DayMarkerPost) (storage.RecallDayMarker, bool, bool, error) {
	r := codec.RecallDayMarker{DayID: keys.RecallDayEventID(day), EngramID: k, CredHash: cred, FirstAt: now}
	switch post.Membership {
	case storage.LabelMembershipVerified:
		r.Verified++
	case storage.LabelMembershipToken:
		r.Token++
	default:
		r.Legacy++
	}
	if post.Positive {
		r.Positive++
	} else {
		r.Negative++
	}
	result, err := submit[v2.MarkerResult](s, ctx, ws, v2.PrepareRecallMarker(r, bump), nil)
	return marker(result.Marker), result.Marker.Posts == 1, result.Granted, err
}

func (s *Store) ScanRecallDayMarkers(ctx context.Context, ws [8]byte, from, to int64, fn func(id, [8]byte, *storage.RecallDayMarker) error) error {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return emptyVaultError(err)
	}
	defer v.Close()
	return v2.ScanRecallMarkers(v, keys.RecallDayEventID(from), keys.RecallDayEventID(to+1), func(r codec.RecallDayMarker) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		m := marker(r)
		return fn(r.EngramID, r.CredHash, &m)
	})
}

func recallLabel(r codec.RecallLabel) storage.RecallLabel {
	return storage.RecallLabel{Polarity: r.Polarity, Count: r.Count, FirstAt: r.FirstAt, LastAt: r.LastAt, Membership: r.Membership, Rank: r.Rank, SetSize: r.SetSize, Source: r.Source, RecallCred: r.RecallCred, RecallSess: r.RecallSess, LabelSess: r.LabelSess, Self: r.Self, Superseded: r.Superseded, Channel: r.Channel}
}

func (s *Store) ScanRecallLabels(ctx context.Context, ws [8]byte, purpose storage.RecallEventPurpose, fn func(storage.RecallLabelRow) error) error {
	if err := storage.AuthorizeRecallRead("scan recall labels", purpose); err != nil {
		return err
	}
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return emptyVaultError(err)
	}
	defer v.Close()
	return v2.ScanRecallLabels(v, func(r codec.RecallLabel) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn(storage.RecallLabelRow{EventID: r.EventID, EngramID: r.EngramID, LabelCred: r.CredHash, Label: recallLabel(r)})
	})
}
