package v2bridge

import (
	"context"
	"math"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func leaseValue(l *storage.Lease) (*codec.AdvisoryLease, error) {
	if l == nil {
		return nil, nil
	}
	if l.Owner == "" {
		return &codec.AdvisoryLease{}, nil
	}
	if l.TTLSeconds <= 0 || l.TTLSeconds > math.MaxInt64/int64(time.Second) {
		return nil, v2.ErrInvalidRequest
	}
	return &codec.AdvisoryLease{Owner: l.Owner, HeartbeatNs: l.Heartbeat, TTLNs: l.TTLSeconds * int64(time.Second)}, nil
}

func (s *Store) CompareAndSet(ctx context.Context, ws [8]byte, key id, cond storage.CASCondition, mut storage.CASMutation) (storage.CASOutcome, error) {
	unlock := s.LockEngram(key)
	defer unlock()
	prev, err := leaseValue(cond.Lease)
	if err != nil {
		return storage.CASOutcome{}, err
	}
	next, err := leaseValue(mut.Lease)
	if err != nil {
		return storage.CASOutcome{}, err
	}
	p, err := v2.PrepareConditionalUpdate(v2.ConditionalUpdate{ID: key, ExpectedState: (*codec.LifecycleState)(cond.State), State: (*codec.LifecycleState)(mut.State), ExpectedLease: prev, Lease: next})
	result, err := submit[v2.ConditionalResult](s, ctx, ws, p, err)
	l := result.Lease
	return storage.CASOutcome{Applied: result.Applied, State: storage.LifecycleState(result.State), Lease: storage.Lease{Owner: l.Owner, Heartbeat: l.HeartbeatNs, TTLSeconds: l.TTLNs / int64(time.Second)}}, err
}

func (s *Store) UpdateConfidenceWithContradiction(ctx context.Context, ws [8]byte, key id, delta float32, other id, flag bool) (float32, float32, error) {
	b := &StoreBatch{s: s}
	adjust, err := v2.PrepareAdjustConfidence(key, delta)
	if err = b.add(ctx, ws, adjust, err); err != nil {
		return 0, 0, err
	}
	if flag {
		mark, err := v2.PrepareFlagContradiction(key, other)
		if err = b.add(ctx, ws, mark, err); err != nil {
			return 0, 0, err
		}
	}
	c, err := b.submit()
	if err != nil {
		return 0, 0, err
	}
	change := c.Result.([]any)[0].([2]float32)
	return change[0], change[1], nil
}

func (s *Store) ArmIntention(ctx context.Context, ws [8]byte, key id, cues []string, oneShot bool) error {
	if len(cues) == 0 {
		return v2.ErrInvalidRequest
	}
	b := &StoreBatch{s: s}
	now := s.clock.NowUnixNano()
	for _, cue := range cues {
		p, err := v2.PreparePutProspectiveIntent(codec.ProspectiveIntent{ID: key, Cue: keys.NormalizeEntityName(cue), CreatedAt: now, Cues: cues, OneShot: oneShot})
		if err = b.add(ctx, ws, p, err); err != nil {
			return err
		}
	}
	_, err := b.submit()
	return err
}

func (s *Store) ScanArmedForEntity(ctx context.Context, ws [8]byte, name string) ([]storage.ArmedIntention, error) {
	all, err := s.ListProspectiveIntents(ctx, ws, 0)
	if err != nil {
		return nil, err
	}
	name = keys.NormalizeEntityName(name)
	var out []storage.ArmedIntention
	for _, r := range all {
		if keys.NormalizeEntityName(r.Cue) == name {
			out = append(out, storage.ArmedIntention{ID: r.ID, OneShot: r.OneShot, CreatedAt: r.CreatedAt, FiredCount: r.FiredCount, LastFiredAt: r.LastFiredAt, Cues: r.Cues})
		}
	}
	return out, nil
}

func (s *Store) IsIntentionArmedOnCue(ctx context.Context, ws [8]byte, name string, key id) (bool, error) {
	rows, err := s.ScanArmedForEntity(ctx, ws, name)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.ID == key {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) MarkIntentionFired(ctx context.Context, ws [8]byte, key id, cues []string, oneShot bool) error {
	b := &StoreBatch{s: s}
	seen := make(map[string]bool)
	for _, cue := range cues {
		cue = keys.NormalizeEntityName(cue)
		if seen[cue] {
			continue
		}
		seen[cue] = true
		var p v2.Prepared
		var err error
		if oneShot {
			p, err = v2.PrepareDeleteProspectiveIntent(cue, key)
		} else {
			p, err = v2.PrepareFireIntention(cue, key)
		}
		if err = b.add(ctx, ws, p, err); err != nil {
			return err
		}
	}
	_, err := b.submit()
	return err
}
