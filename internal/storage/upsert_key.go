package storage

import (
	"context"
	"fmt"

	"github.com/scrypster/muninndb/internal/storage/keys"
)

// GetUpsertKey looks up the engram ID pinned to a given upsert key (the sha256
// of the caller's idempotent_id) within a vault. Returns (ULID{}, nil) when no
// mapping exists — the caller then creates a fresh engram. A present-but-malformed
// value is an error, never a silent miss (a corrupted index entry must fail loud).
func (ps *PebbleStore) GetUpsertKey(ctx context.Context, wsPrefix [8]byte, keyHash [32]byte) (ULID, error) {
	key := keys.UpsertKeyKey(wsPrefix, keyHash)
	val, err := Get(ps.db, key)
	if err != nil {
		return ULID{}, fmt.Errorf("get upsert key: %w", err)
	}
	if val == nil {
		return ULID{}, nil
	}
	if len(val) != 16 {
		return ULID{}, fmt.Errorf("upsert key value has unexpected length %d", len(val))
	}
	var id ULID
	copy(id[:], val)
	return id, nil
}
