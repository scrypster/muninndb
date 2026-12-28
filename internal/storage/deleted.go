package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

type DeletedEngram struct {
	ID        ULID
	DeletedAt time.Time
	Concept   string
	Tags      []string
}

func indexState(batch *pebble.Batch, ws [8]byte, id ULID, state LifecycleState, at time.Time) {
	var value []byte
	if state == StateSoftDeleted {
		value = binary.BigEndian.AppendUint64(nil, uint64(at.UnixNano()))
	}
	batch.Set(keys.StateIndexKey(ws, uint8(state), id), value, nil)
}

type deletion struct {
	id ULID
	at time.Time
}

func newestDeletionFirst(a, b deletion) int {
	if order := b.at.Compare(a.at); order != 0 {
		return order
	}
	return bytes.Compare(b.id[:], a.id[:])
}

func deletionTime(reader pebble.Reader, ws [8]byte, id ULID, value []byte) (time.Time, error) {
	switch len(value) {
	case 8:
		return time.Unix(0, int64(binary.BigEndian.Uint64(value))).UTC(), nil
	case 0:
		raw, err := getFromReader(reader, keys.MetaKey(ws, id))
		if err != nil || raw == nil {
			return time.Time{}, err
		}
		meta, err := erf.DecodeMetaAt(id, raw)
		if err != nil {
			return time.Time{}, err
		}
		return meta.UpdatedAt.UTC(), nil
	default:
		return time.Time{}, fmt.Errorf("invalid deletion time for %s", id)
	}
}

func (ps *PebbleStore) ListDeleted(ctx context.Context, ws [8]byte, limit int) ([]DeletedEngram, error) {
	if limit <= 0 {
		return nil, nil
	}
	if snapshotFromContext(ctx) == nil {
		snap := ps.NewSnapshot()
		defer snap.Close()
		ctx = ContextWithSnapshot(ctx, snap)
	}
	reader := ps.pebbleReader(ctx)
	var latest []deletion
	err := scanStateIndex(ctx, reader, ws, StateSoftDeleted, func(id ULID, value []byte) error {
		at, err := deletionTime(reader, ws, id, value)
		if err != nil || at.IsZero() {
			return err
		}
		entry := deletion{id: id, at: at}
		pos, _ := slices.BinarySearchFunc(latest, entry, newestDeletionFirst)
		if pos < limit {
			latest = slices.Insert(latest, pos, entry)
			if len(latest) > limit {
				latest = latest[:limit]
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	rows := make([]DeletedEngram, 0, len(latest))
	for _, entry := range latest {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := getFromReader(reader, keys.EngramKey(ws, entry.id))
		if err != nil {
			return nil, err
		}
		if raw == nil {
			continue
		}
		eng, err := erf.DecodeAt(entry.id, raw)
		if err != nil {
			return nil, err
		}
		if LifecycleState(eng.State) == StateSoftDeleted {
			rows = append(rows, DeletedEngram{ID: entry.id, DeletedAt: entry.at, Concept: eng.Concept, Tags: eng.Tags})
		}
	}
	return rows, nil
}
