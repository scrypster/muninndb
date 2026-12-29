package storage

import (
	"math"
	"strings"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type ConditionalUpdate struct {
	ID                   [16]byte
	ExpectedState, State *codec.LifecycleState
	ExpectedLease, Lease *codec.AdvisoryLease
}

type ConditionalResult struct {
	Applied bool
	State   codec.LifecycleState
	Lease   codec.AdvisoryLease
}

type PreparedConditionalUpdate = mutation[ConditionalUpdate]

func PrepareConditionalUpdate(u ConditionalUpdate) (*PreparedConditionalUpdate, error) {
	if u.ID == [16]byte{} {
		return nil, ErrInvalidRequest
	}
	u.ExpectedState = copyOptional(u.ExpectedState)
	u.State = copyOptional(u.State)
	if u.State != nil {
		if _, err := PrepareUpdateMeta(MetaUpdate{ID: u.ID, State: u.State}); err != nil {
			return nil, err
		}
	}
	u.ExpectedLease = copyOptional(u.ExpectedLease)
	u.Lease = copyOptional(u.Lease)
	size := 64
	for _, l := range []*codec.AdvisoryLease{u.ExpectedLease, u.Lease} {
		if l == nil {
			continue
		}
		if l.Owner == "" {
			*l = codec.AdvisoryLease{}
			continue
		}
		p, err := PrepareSetLease(u.ID, *l)
		if err != nil {
			return nil, err
		}
		*l = p.lease
		size += len(l.Owner)
	}
	return newMutation(cmdDomain, u, size, conditionalUpdate), nil
}

func conditionalUpdate(w *cmdScratch, s prefix.Scope, now int64, u ConditionalUpdate) (any, error) {
	h, ok, err := readHeaderScratch(w, s, u.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	key := prefix.AdvisoryLeaseKey(s, u.ID)
	lease, _, err := scratchRow(w, key, codec.DecodeAdvisoryLease)
	if err != nil {
		return nil, err
	}
	out := ConditionalResult{State: h.State, Lease: lease}
	if u.ExpectedState != nil && *u.ExpectedState != h.State || u.ExpectedLease != nil && *u.ExpectedLease != lease {
		return out, nil
	}
	if u.State != nil {
		if _, err := updateMeta(w, s, now, MetaUpdate{ID: u.ID, State: u.State}); err != nil {
			return nil, err
		}
		out.State = *u.State
	}
	if u.Lease != nil {
		out.Lease = *u.Lease
		if u.Lease.Owner == "" {
			w.Delete(key)
		} else {
			encoded, err := codec.EncodeAdvisoryLease(*u.Lease)
			if err != nil {
				return nil, err
			}
			w.Set(key, encoded)
		}
	}
	out.Applied = true
	return out, nil
}

type confidenceChange struct {
	id    [16]byte
	delta float32
}
type PreparedAdjustConfidence = mutation[confidenceChange]

func PrepareAdjustConfidence(id [16]byte, delta float32) (*PreparedAdjustConfidence, error) {
	if id == [16]byte{} || math.IsNaN(float64(delta)) || math.IsInf(float64(delta), 0) {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, confidenceChange{id, delta}, 0, func(w *cmdScratch, s prefix.Scope, now int64, c confidenceChange) (any, error) {
		h, ok, err := readHeaderScratch(w, s, c.id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNotFound
		}
		next := min(float32(1), max(float32(0), h.Confidence+c.delta))
		_, err = updateMeta(w, s, now, MetaUpdate{ID: c.id, Confidence: &next})
		return [2]float32{h.Confidence, next}, err
	}), nil
}

type PreparedFireIntention = mutation[intentKey]

func PrepareFireIntention(cue string, id [16]byte) (*PreparedFireIntention, error) {
	if _, err := PrepareDeleteProspectiveIntent(cue, id); err != nil {
		return nil, err
	}
	return newMutation(cmdDomain, intentKey{strings.Clone(cue), id}, len(cue), func(w *cmdScratch, s prefix.Scope, now int64, k intentKey) (any, error) {
		key := prefix.ProspectiveIntentKey(s, k.cue, k.id)
		row, found, err := scratchRow(w, key, codec.DecodeProspectiveIntent)
		if err != nil || !found {
			return nil, err
		}
		row.FiredCount++
		row.LastFiredAt = now
		raw, err := codec.EncodeProspectiveIntent(row)
		if err != nil {
			return nil, err
		}
		w.Set(key, raw)
		return nil, nil
	}), nil
}
