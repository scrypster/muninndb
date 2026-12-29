package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/provenance"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func (ps *PebbleStore) LineageReadVersion(ctx context.Context) (uint64, bool) {
	token := ps.readFillToken(ctx)
	return token, token != noFillToken && token == ps.cache.guard.token()
}

var ErrForkChanged = errors.New("expected a fork with exactly the specified branches")

type ForkResolution struct {
	Root, Keep      ULID
	KeepDescendants []ULID
	Rivals          []ULID
	Retire          bool
}

func (req ForkResolution) Targets() []ULID {
	return slices.Concat([]ULID{req.Root, req.Keep}, req.KeepDescendants, req.Rivals)
}

func (ps *PebbleStore) ForkKeepDescendants(ctx context.Context, ws [8]byte, root, keep ULID) ([]ULID, error) {
	seen := map[ULID]bool{root: true}
	var descendants []ULID
	for id := keep; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, ErrForkChanged
		}
		seen[id] = true
		next, err := ps.SupersedersOf(ctx, ws, id)
		if err != nil {
			return nil, err
		}
		switch len(next) {
		case 0:
			return descendants, nil
		case 1:
			id = next[0]
			descendants = append(descendants, id)
		default:
			return nil, ErrForkChanged
		}
	}
}

func (ps *PebbleStore) ResolveFork(ctx context.Context, ws [8]byte, req ForkResolution) error {
	ctx = ContextWithSnapshot(ctx, nil)
	var records stripeSet
	for _, id := range req.Targets() {
		records.add(id[:])
	}
	unlock := records.lock(&ps.casLocks)
	defer unlock()

	pairs := [][]byte{assocPairLockKey(ws, req.Keep, req.Root)}
	selected := make(map[ULID]bool, len(req.Rivals))
	for _, id := range req.Rivals {
		if id == req.Keep || id == req.Root || selected[id] {
			return ErrForkChanged
		}
		selected[id] = true
		pairs = append(pairs, assocPairLockKey(ws, id, req.Root))
	}
	unlockPairs := ps.assocGuardLocks.lockMany(pairs)
	defer unlockPairs()

	if _, err := ps.GetEngramUncached(ctx, ws, req.Root); err != nil {
		return err
	}
	branches, err := ps.SupersedersOf(ctx, ws, req.Root)
	if err != nil {
		return err
	}
	if len(branches) < 2 || !slices.Contains(branches, req.Keep) {
		return ErrForkChanged
	}
	now := ps.now()
	kept, err := ps.validateForkKeep(ctx, ws, req, now)
	if err != nil {
		return err
	}
	if req.Retire {
		if err := ps.validateRetirements(ctx, ws, branches, req.Keep, kept, selected); err != nil {
			return err
		}
	} else if len(selected) != len(branches)-1 {
		return ErrForkChanged
	}

	batch := ps.db.NewBatch()
	defer batch.Close()
	for _, branch := range branches {
		if branch == req.Keep {
			continue
		}
		if !selected[branch] {
			return ErrForkChanged
		}
		if err := ps.withdrawSupersedes(ctx, batch, ws, branch, req.Root); err != nil {
			return err
		}
	}
	for _, id := range req.Rivals {
		if req.Retire {
			eng, raw, err := ps.readEngramWithRaw(ctx, ws, id)
			if err != nil {
				return err
			}
			if err := retireForkMember(batch, ws, eng, raw, now); err != nil {
				return err
			}
		}
		if err := auditForkMember(ctx, batch, ws, id, req, now); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return ps.commitRepairBatch(batch, pebble.Sync)
}

func (ps *PebbleStore) validateForkKeep(ctx context.Context, ws [8]byte, req ForkResolution, now time.Time) (map[ULID]bool, error) {
	descendants, err := ps.ForkKeepDescendants(ctx, ws, req.Root, req.Keep)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(descendants, req.KeepDescendants) {
		return nil, ErrForkChanged
	}
	keepVisited := map[ULID]bool{req.Root: true}
	for i, id := range append([]ULID{req.Keep}, descendants...) {
		keepVisited[id] = true
		eng, err := ps.GetEngramUncached(ctx, ws, id)
		if errors.Is(err, ErrNotFound) {
			return nil, ErrForkChanged
		}
		if err != nil {
			return nil, err
		}
		head := i == len(descendants)
		if eng.State == StateArchived || head && eng.IsExpired(now) {
			return nil, ErrForkChanged
		}
		if eng.State == StateSoftDeleted && (eng.ValidUntil.IsZero() || head) {
			return nil, ErrForkChanged
		}
	}
	return keepVisited, nil
}

func (ps *PebbleStore) validateRetirements(ctx context.Context, ws [8]byte, branches []ULID, keep ULID, kept, selected map[ULID]bool) error {
	firstBranch := make(map[ULID]ULID, len(selected))
	for _, branch := range branches {
		if branch == keep {
			continue
		}
		for id := branch; ; {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !selected[id] || kept[id] {
				return ErrForkChanged
			}
			if first, seen := firstBranch[id]; seen {
				if first == branch {
					return ErrForkChanged
				}
				break
			}
			firstBranch[id] = branch
			next, err := ps.SupersedersOf(ctx, ws, id)
			if err != nil {
				return err
			}
			if len(next) == 0 {
				break
			}
			if len(next) > 1 {
				return ErrForkChanged
			}
			id = next[0]
		}
	}
	if len(firstBranch) != len(selected) {
		return ErrForkChanged
	}
	return nil
}

func (ps *PebbleStore) withdrawSupersedes(ctx context.Context, batch *pebble.Batch, ws [8]byte, src, dst ULID) error {
	iter, err := PrefixIterator(ps.db, keys.AssocFwdPrefixForID(ws, src))
	if err != nil {
		return err
	}
	defer iter.Close()
	var remaining [4]byte
	found, retained := false, false
	for iter.First(); iter.Valid(); iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		k := iter.Key()
		if len(k) != 45 || ULID(k[29:]) != dst {
			continue
		}
		rel, _, _, _, _, _, _ := decodeAssocValue(iter.Value())
		if rel != RelSupersedes {
			if !retained {
				retained = true
				binary.BigEndian.PutUint32(remaining[:], math.Float32bits(keys.WeightFromComplement([4]byte(k[25:29]))))
			}
			continue
		}
		found = true
		reverse := keys.AssocRevKey(ws, dst, 0, src)
		copy(reverse[25:29], k[25:29])
		if err := batch.Delete(k, nil); err != nil {
			return err
		}
		if err := batch.Delete(reverse, nil); err != nil {
			return err
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	if !found {
		return ErrForkChanged
	}
	index := keys.AssocWeightIndexKey(ws, src, dst)
	if retained {
		return batch.Set(index, remaining[:], nil)
	}
	return batch.Delete(index, nil)
}

func retireForkMember(batch *pebble.Batch, ws [8]byte, eng *Engram, originalRaw []byte, now time.Time) error {
	if eng.State == StateArchived {
		return ErrForkChanged
	}
	if eng.State == StateSoftDeleted && !eng.ValidUntil.IsZero() {
		return nil
	}
	if err := batch.Delete(keys.StateIndexKey(ws, uint8(eng.State), eng.ID), nil); err != nil {
		return err
	}
	eng.State = StateSoftDeleted
	eng.UpdatedAt = now
	if eng.ValidUntil.IsZero() {
		eng.ValidUntil = now
	}
	raw, err := encodeRecordPreservingInline(eng, originalRaw)
	if err != nil {
		return err
	}
	indexState(batch, ws, eng.ID, eng.State, now)
	if err := batch.Set(keys.EngramKey(ws, eng.ID), raw, nil); err != nil {
		return err
	}
	return batch.Set(keys.MetaKey(ws, eng.ID), erf.MetaKeySlice(raw), nil)
}

func auditForkMember(ctx context.Context, batch *pebble.Batch, ws [8]byte, id ULID, req ForkResolution, now time.Time) error {
	action := "unlink"
	if req.Retire {
		action = "retire_other"
	}
	entry := provenance.ProvenanceEntry{
		Timestamp: now, Source: provenance.SourceHuman, Operation: "resolve-fork",
		Note:    action + " at " + req.Root.String() + ", kept " + req.Keep.String(),
		Details: stampWriterIdentity(ctx, &provenance.Details{EffectiveAt: &now}),
	}
	return provenance.AppendToBatch(batch, ws, id, entry)
}
