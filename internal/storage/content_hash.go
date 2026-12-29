package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func ContentHash(content string) [32]byte {
	return sha256.Sum256([]byte(content))
}

func (ps *PebbleStore) contentOwner(key []byte) (ULID, error) {
	value, err := Get(ps.db, key)
	if err != nil {
		return ULID{}, fmt.Errorf("get content hash: %w", err)
	}
	if value == nil {
		return ULID{}, nil
	}
	if len(value) != len(ULID{}) {
		return ULID{}, fmt.Errorf("content hash value has unexpected length %d", len(value))
	}
	return ULID(value), nil
}

func (ps *PebbleStore) FindDuplicate(ctx context.Context, ws [8]byte, hash [32]byte, content string, now time.Time) (*Engram, error) {
	id, err := ps.contentOwner(keys.ContentHashKey(ws, hash))
	if err != nil || id == (ULID{}) {
		return nil, err
	}
	return ps.currentDuplicate(ctx, ws, id, content, now)
}

func (ps *PebbleStore) FindDuplicates(ctx context.Context, ws [8]byte, contents []string, now time.Time) (map[string]*Engram, error) {
	found := make(map[string]*Engram)
	for _, body := range contents {
		row, err := ps.FindDuplicate(ctx, ws, ContentHash(body), body, now)
		if err != nil {
			return nil, err
		}
		if row != nil {
			found[body] = row
		}
	}
	return found, nil
}

func (ps *PebbleStore) currentDuplicate(ctx context.Context, ws [8]byte, id ULID, content string, now time.Time) (*Engram, error) {
	eng, err := ps.GetEngram(ctx, ws, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read duplicate %s: %w", id, err)
	}
	if eng.DedupMode == DedupIndependent || eng.Content != content || eng.State == StateSoftDeleted || eng.IsExpired(now) {
		return nil, nil
	}
	return eng, nil
}

func (ps *PebbleStore) restoreContent(ctx context.Context, batch *pebble.Batch, ws [8]byte, key []byte, eng *Engram) error {
	id, err := ps.contentOwner(key)
	if err != nil {
		return err
	}
	if eng.DedupMode == DedupIndependent {
		if id == eng.ID {
			return batch.Delete(key, nil)
		}
		return nil
	}
	if id == eng.ID {
		return nil
	}
	if id != (ULID{}) {
		owner, err := ps.currentDuplicate(ctx, ws, id, eng.Content, eng.UpdatedAt)
		if err != nil || owner != nil {
			return err
		}
	}
	return batch.Set(key, eng.ID[:], nil)
}

func (ps *PebbleStore) isUpsertHead(ws [8]byte, id ULID) (bool, error) {
	lower := append([]byte{prefix.UpsertKey}, ws[:]...)
	iter, err := PrefixIterator(ps.db, lower)
	if err != nil {
		return false, err
	}
	defer iter.Close()
	for iter.First(); iter.Valid(); iter.Next() {
		if bytes.Equal(iter.Value(), id[:]) {
			return true, nil
		}
	}
	return false, iter.Error()
}
