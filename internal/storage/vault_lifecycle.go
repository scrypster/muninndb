package storage

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

var clearVaultDataPrefixes = prefix.VaultDataPrefixes()

// ClearVault deletes all data keys for a vault using Pebble range tombstones.
// The vault name registration (0x0E, 0x0F) is preserved — use DeleteVaultNameOnly
// to remove those after clearing.
// Returns the vault engram count captured before deletion.
//
// Ordering:
//  1. Commit the range tombstones for all vault-scoped data prefixes (0x15 is
//     one of them).
//  2. Evict all in-memory caches (L1, assocCache, metaCache, recentActiveCache).
//  3. On every exit, reset the vault's count (resetVaultCount): under the
//     exclusive count lock, drop the counter and the coalescer entry and delete
//     the 0x15 key. The count used to be dropped BEFORE the range delete. A
//     write racing the clear then re-seeded from the records about to be
//     deleted, and the empty vault kept that count across restarts. Under
//     max_engrams the pruner then deleted new memories to make room for the
//     phantom ones. A write that commits before the reset is either deleted by
//     the range delete or counted by the next seed's scan, never both.
func (ps *PebbleStore) ClearVault(ctx context.Context, ws [8]byte) (int64, error) {
	batch := ps.db.NewBatch()
	defer batch.Close()
	return ps.clearVault(ctx, ws, batch)
}

func (ps *PebbleStore) DeleteVault(ctx context.Context, ws [8]byte, name string, retire VaultRetirement) (int64, error) {
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := ps.queueVaultNameRemoval(batch, ws, name); err != nil {
		return 0, err
	}
	if retire != nil {
		if err := retire(batch, name, ""); err != nil {
			return 0, err
		}
	}
	return ps.clearVault(ctx, ws, batch)
}

func (ps *PebbleStore) clearVault(ctx context.Context, ws [8]byte, batch *pebble.Batch) (int64, error) {
	// Retired set (retired.go): derived from the records this range-deletes.
	// Deferred so it runs on every exit, including a failed commit that may
	// still have landed — dropping the set is always safe (it is rebuilt).
	defer ps.resetRetired(ws)
	// Deferred so it runs after the range delete below, on every exit,
	// including a failed commit that may still have landed.
	defer func() {
		if err := ps.resetVaultCount(ws); err != nil {
			slog.Warn("clear vault: count reset failed", "err", err)
		}
	}()
	// Capture count before anything is deleted.
	vaultCount, err := ps.vaultCount(ctx, ws)
	if err != nil {
		return 0, fmt.Errorf("clear vault: %w", err)
	}

	// Drain any in-flight provenance writes (0x16 keys) so they land
	// BEFORE the range tombstones, not after. If they landed after the tombstones
	// they would be visible to iterators despite the vault being cleared.
	if ps.provWork != nil {
		ps.provWork.Drain()
	}

	// Step 3: DeleteRange for all vault-scoped data prefixes.
	// 0x0E (vault meta), 0x0F (name index), 0x11 (digest flags) are intentionally excluded.
	for _, p := range clearVaultDataPrefixes {
		lo := append([]byte{p}, ws[:]...)
		if err := batch.DeleteRange(lo, keys.PrefixUpperBound(lo), nil); err != nil {
			return 0, fmt.Errorf("clear vault: delete range 0x%02X: %w", p, err)
		}
	}
	if err := ps.deleteVaultEntityReverseIndex(batch, ws); err != nil {
		return 0, fmt.Errorf("clear vault: delete entity reverse index: %w", err)
	}
	if err := batch.Set(keys.VaultIncarnationKey(ws), []byte(NewULID().String()), nil); err != nil {
		return 0, fmt.Errorf("clear vault: rotate incarnation: %w", err)
	}
	if h := ps.clearBeforeRangeDeleteForTest; h != nil {
		h()
	}
	ps.transCache.persist.RLock()
	defer ps.transCache.persist.RUnlock()
	if err := ps.commitVaultBatch(batch); err != nil {
		return 0, fmt.Errorf("clear vault: commit: %w", err)
	}
	if h := ps.clearAfterRangeDeleteForTest; h != nil {
		h()
	}

	return vaultCount, nil
}

func (ps *PebbleStore) deleteVaultEntityReverseIndex(batch *pebble.Batch, ws [8]byte) error {
	iter, err := ps.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{prefix.EntityReverseIndex},
		UpperBound: []byte{prefix.CoOccurrence},
	})
	if err != nil {
		return err
	}
	defer iter.Close()

	for valid := iter.First(); valid; valid = iter.Next() {
		k := iter.Key()
		if len(k) != 33 {
			continue
		}
		var gotWS [8]byte
		copy(gotWS[:], k[9:17])
		if gotWS != ws {
			continue
		}
		keyCopy := make([]byte, len(k))
		copy(keyCopy, k)
		if err := batch.Delete(keyCopy, nil); err != nil {
			return err
		}
	}
	return iter.Error()
}

// DeleteVaultNameOnly removes the vault name registration keys (0x0E and 0x0F)
// and evicts the in-memory vault name caches.
// Must be called AFTER ClearVault so that the data keys are already gone.
func (ps *PebbleStore) DeleteVaultNameOnly(ctx context.Context, name string, ws [8]byte) error {
	lock := ps.countLock(ws)
	lock.Lock()
	defer lock.Unlock()
	if present, err := ps.vaultHasEngrams(ws); present || err != nil {
		return err
	}
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := ps.queueVaultNameRemoval(batch, ws, name); err != nil {
		return err
	}
	return ps.commitVaultBatch(batch)
}

func (ps *PebbleStore) queueVaultNameRemoval(batch *pebble.Batch, ws [8]byte, name string) error {
	current, registered, err := ps.ResolveVault(name)
	if err != nil {
		return err
	}
	if !registered || current != ws {
		return ErrVaultNameCollision
	}
	if err := batch.Delete(keys.VaultMetaKey(ws), nil); err != nil {
		return err
	}
	return batch.Delete(keys.VaultNameIndexKey(name), nil)
}
