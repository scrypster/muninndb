package storage

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

type DuplicateCluster struct {
	Survivor   ULID
	Duplicates []ULID
}

type DuplicateMerge struct {
	Archived int
	Tags     *TagChange
}

func (ps *PebbleStore) LockDuplicateCluster(cluster DuplicateCluster) func() {
	var stripes stripeSet
	stripes.add(cluster.Survivor[:])
	for i := range cluster.Duplicates {
		stripes.add(cluster.Duplicates[i][:])
	}
	return stripes.lock(&ps.casLocks)
}

func (ps *PebbleStore) MergeDuplicatesLocked(ctx context.Context, ws [8]byte, cluster DuplicateCluster) (DuplicateMerge, error) {
	if err := ctx.Err(); err != nil {
		return DuplicateMerge{}, err
	}
	id := cluster.Survivor
	raw, err := Get(ps.db, keys.EngramKey(ws, id))
	if err != nil {
		return DuplicateMerge{}, err
	}
	if raw == nil {
		return DuplicateMerge{}, fmt.Errorf("survivor %s: %w", id, ErrNotFound)
	}
	var scan erf.ScanDecoder
	current, original, err := scan.Decode(id, raw)
	if err != nil {
		return DuplicateMerge{}, fmt.Errorf("survivor %s: %w", id, err)
	}
	before := patchableMeta(current)
	if before.State == StateArchived {
		return DuplicateMerge{}, nil
	}
	knownTags := make(map[string]struct{}, len(original))
	for _, tag := range original {
		knownTags[string(tag)] = struct{}{}
	}
	var added []string
	seen := map[ULID]bool{id: true}
	archived := make([]ULID, 0, len(cluster.Duplicates))
	batch := ps.db.NewBatch()
	defer batch.Close()
	now := ps.now()
	for _, duplicate := range cluster.Duplicates {
		if err := ctx.Err(); err != nil {
			return DuplicateMerge{}, err
		}
		if seen[duplicate] {
			continue
		}
		seen[duplicate] = true
		tags, queued, err := ps.queueArchiveDuplicate(batch, ws, duplicate, &scan, now)
		if err != nil {
			return DuplicateMerge{}, err
		}
		if !queued {
			continue
		}
		archived = append(archived, duplicate)
		for _, tag := range tags {
			if _, ok := knownTags[string(tag)]; ok {
				continue
			}
			name := string(tag)
			knownTags[name] = struct{}{}
			added = append(added, name)
		}
	}

	if len(archived) == 0 {
		return DuplicateMerge{}, nil
	}
	result := DuplicateMerge{Archived: len(archived)}
	after := before
	after.AccessCount += min(uint32(result.Archived), math.MaxUint32-before.AccessCount)
	if len(added) == 0 {
		if err := queueMetaPatch(batch, ws, id, raw, before, after); err != nil {
			return DuplicateMerge{}, err
		}
	} else {
		record, err := erf.Decode(raw)
		if err != nil {
			return DuplicateMerge{}, err
		}
		eng := fromERFEngram(record)
		result.Tags = &TagChange{Engram: eng, PreviousTags: eng.Tags}
		eng.Tags = append(eng.Tags, added...)
		eng.AccessCount = after.AccessCount
		eng.UpdatedAt = now
		if err := queueTagUpdate(batch, ws, result.Tags); err != nil {
			return DuplicateMerge{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return DuplicateMerge{}, err
	}
	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return DuplicateMerge{}, fmt.Errorf("commit duplicate cluster: %w", err)
	}
	ps.replicateBatch(batch)
	ps.recordMetadataUpdate(ws, id)
	for _, duplicate := range archived {
		ps.recordMetadataUpdate(ws, duplicate)
	}
	return result, nil
}

func (ps *PebbleStore) queueArchiveDuplicate(batch *pebble.Batch, ws [8]byte, id ULID, scan *erf.ScanDecoder, now time.Time) ([][]byte, bool, error) {
	data, err := Get(ps.db, keys.EngramKey(ws, id))
	if err != nil {
		return nil, false, err
	}
	if data == nil {
		return nil, false, nil
	}
	meta, tags, err := scan.Decode(id, data)
	if err != nil {
		return nil, false, fmt.Errorf("duplicate %s: %w", id, err)
	}
	old := patchableMeta(meta)
	if old.State == StateSoftDeleted || old.State == StateArchived {
		return nil, false, nil
	}
	next := old
	next.State = StateArchived
	next.UpdatedAt = now
	if err := queueMetaPatch(batch, ws, id, data, old, next); err != nil {
		return nil, false, err
	}
	return tags, true, nil
}
