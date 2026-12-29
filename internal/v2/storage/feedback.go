package storage

import (
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type labelInput struct{ label, header []byte }

func PrepareRecallLabel(l codec.RecallLabel, header *codec.RecallReadOnlyHeader) (Prepared, error) {
	raw, err := codec.EncodeRecallLabel(l)
	if err != nil {
		return nil, err
	}
	in := labelInput{label: raw}
	if header != nil {
		if header.EventID != l.EventID {
			return nil, ErrInvalidRequest
		}
		in.header, err = codec.EncodeRecallReadOnlyHeader(*header)
		if err != nil {
			return nil, err
		}
	}
	return newMutation(cmdDomain, in, len(raw)+len(in.header), applyLabel), nil
}

func applyLabel(w *cmdScratch, s prefix.Scope, _ int64, in labelInput) (any, error) {
	l, err := codec.DecodeRecallLabel(in.label)
	if err != nil {
		return nil, err
	}
	key := prefix.RecallLabelKey(s, l.EventID, l.EngramID, l.CredHash)
	old, found, err := scratchRow(w, key, codec.DecodeRecallLabel)
	if err != nil {
		return nil, err
	}
	if found {
		old.Polarity, old.LastAt = l.Polarity, l.LastAt
		old.Count++
		l = old
	} else {
		l.Count = 1
		l.FirstAt = l.LastAt
	}
	raw, err := codec.EncodeRecallLabel(l)
	if err != nil {
		return nil, err
	}
	if in.header != nil {
		hk := prefix.RecallReadOnlyHeaderKey(s, l.EventID)
		if _, ok, err := w.Get(hk); err != nil {
			return nil, err
		} else if !ok {
			w.Set(hk, in.header)
		}
	}
	w.Set(key, raw)
	return l, nil
}

type markerInput struct {
	marker codec.RecallDayMarker
	bump   bool
}

type MarkerResult struct {
	Marker  codec.RecallDayMarker
	Granted bool
}

func PrepareRecallMarker(post codec.RecallDayMarker, bump bool) Prepared {
	return newMutation(cmdDomain, markerInput{post, bump}, 0, applyMarker)
}

func applyMarker(w *cmdScratch, s prefix.Scope, _ int64, in markerInput) (any, error) {
	post := in.marker
	key := prefix.RecallDayMarkerKey(s, post.DayID, post.EngramID, post.CredHash)
	r, found, err := scratchRow(w, key, codec.DecodeRecallDayMarker)
	if err != nil {
		return nil, err
	}
	if !found {
		r = post
	} else {
		r.Positive += post.Positive
		r.Negative += post.Negative
		r.Verified += post.Verified
		r.Token += post.Token
		r.Legacy += post.Legacy
	}
	r.Posts++
	granted := in.bump && r.BumpedAt == 0
	if granted {
		r.BumpedAt = post.FirstAt
	}
	raw, err := codec.EncodeRecallDayMarker(r)
	if err != nil {
		return nil, err
	}
	w.Set(key, raw)
	return MarkerResult{r, granted}, nil
}

func ScanRecallMarkers(view View, from, until [16]byte, fn func(codec.RecallDayMarker) error) error {
	v := view.(*pinnedView)
	lo := prefix.RecallDayMarkerKey(v.scope, from, [16]byte{}, [8]byte{})
	hi := prefix.RecallDayMarkerKey(v.scope, until, [16]byte{}, [8]byte{})
	return scanView(v, lo, hi, false, func(key, raw []byte) (bool, error) {
		r, err := codec.DecodeDomainRow(key, raw, codec.DecodeRecallDayMarker)
		if err != nil {
			return false, err
		}
		return false, fn(r)
	})
}

func ScanRecallLabels(view View, fn func(codec.RecallLabel) error) error {
	v := view.(*pinnedView)
	bounds := prefix.VaultKindRange(prefix.VaultPrivateState, v.scope, prefix.KindPrivRecallLabel)
	return scanView(v, bounds.Lower, bounds.Upper, false, func(key, raw []byte) (bool, error) {
		r, err := codec.DecodeDomainRow(key, raw, codec.DecodeRecallLabel)
		if err != nil {
			return false, err
		}
		return false, fn(r)
	})
}
