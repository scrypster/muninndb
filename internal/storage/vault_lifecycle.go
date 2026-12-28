package storage

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

// clearVaultDataPrefixes lists every vault-scoped data prefix that ClearVault
// deletes via range tombstones. It is hoisted to package scope so that the
// per-list partition guard (TestClearVaultDataPrefixes_Scope) can pin its
// membership directly.
//
// 0x0E (vault meta key), 0x0F (name index) and 0x11 (digest flags) are
// intentionally excluded — they are global or name keys cleared separately by
// DeleteVaultNameOnly. 0x1F (entity records) IS cleared here since #683 made it
// vault-scoped (0x1F|ws|nameHash): a range tombstone now removes exactly this
// vault's records, replacing the old per-mention decrement walk that a
// globally-keyed record forced. 0x23 (entity reverse index) is still deleted
// row-by-row in deleteVaultEntityReverseIndex (the row layout embeds the vault
// prefix mid-key, so a prefix-range tombstone cannot target it).
var clearVaultDataPrefixes = []byte{
	prefix.Engram, prefix.Meta, prefix.AssocFwd, prefix.AssocRev,
	prefix.FTSPosting, prefix.Trigram, prefix.HNSWNode, prefix.FTSStats,
	prefix.TermStats, prefix.Contradiction, prefix.StateIndex, prefix.TagIndex,
	prefix.CreatorIndex, prefix.RelevanceBucket, prefix.Coherence, prefix.VaultWeights,
	prefix.AssocWeightIndex, prefix.VaultCount, prefix.Provenance, prefix.BucketMigration,
	prefix.Entity, prefix.EntityEngramLink, prefix.Relationship, prefix.LastAccess, prefix.CoOccurrence,
	prefix.ArchiveAssoc, prefix.RelEntityIndex, prefix.DreamState, prefix.ContentHash,
	prefix.RecallEvent, // recall events hold raw query text; must not outlive a cleared vault
	prefix.Lease,
	prefix.EvolveRepairMark,      // cleared vault has nothing to repair; next boot re-scans and re-marks
	prefix.RawTagRange,           // S1 ordered raw-tag index; must not resurrect on vault-name reuse
	prefix.ProspectiveIntent,     // armed intentions (THE PUSH); a cleared vault must not keep firing notices
	prefix.AssocWeightRepairMark, // a cleared vault has no associations left to repair
	prefix.UpsertKey,             // upsert forward-index pins — must not outlive a cleared vault
	prefix.SupersedesRestoreMark, // a cleared vault has no archived supersedes rows left to restore
}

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
//
// Prefixes cleared (vault-scoped): 0x01–0x0D, 0x10, 0x12–0x17, 0x1F,
// 0x20–0x22, 0x24–0x2E, 0x30, 0x31
// Prefixes NOT cleared (global or name keys):
//   - 0x0E vault meta key (preserved by Clear, deleted by DeleteVaultNameOnly)
//   - 0x0F name index    (global by name hash, deleted by DeleteVaultNameOnly)
//   - 0x11 digest flags  (globally keyed by ULID — orphans are acceptable)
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
	dataPrefixes := clearVaultDataPrefixes
	wsPlus, err := incrementWS(ws)
	if err != nil {
		return 0, fmt.Errorf("clear vault: %w", err)
	}
	for _, p := range dataPrefixes {
		lo := make([]byte, 9)
		lo[0] = p
		copy(lo[1:], ws[:])
		hi := make([]byte, 9)
		hi[0] = p
		copy(hi[1:], wsPlus[:])
		if err := batch.DeleteRange(lo, hi, nil); err != nil {
			// Nothing committed. The deferred count reset still runs, and the
			// next access seeds from a scan of what is stored.
			return 0, fmt.Errorf("clear vault: delete range 0x%02X: %w", p, err)
		}
	}
	if err := ps.deleteVaultEntityReverseIndex(batch, ws); err != nil {
		return 0, fmt.Errorf("clear vault: delete entity reverse index: %w", err)
	}
	if h := ps.clearBeforeRangeDeleteForTest; h != nil {
		h()
	}
	if err := ps.commitVaultBatch(batch); err != nil {
		return 0, fmt.Errorf("clear vault: commit: %w", err)
	}
	if h := ps.clearAfterRangeDeleteForTest; h != nil {
		h()
	}

	// Step 4: evict all in-memory caches.

	// L1 engram cache — vault-scoped by hex prefix.
	ps.cache.InvalidateVault(ws) // bumps every stripe first: an in-flight fill from before the clear is rejected

	// assocCache: keys are [24]byte = ws[8] + engramID[16].
	// Purge all entries whose first 8 bytes match the cleared vault prefix.
	for _, k := range ps.assocCache.Keys() {
		if [8]byte(k[:8]) == ws {
			ps.assocCache.Remove(k)
		}
	}
	for _, k := range ps.revAssocCache.Keys() {
		if [8]byte(k[:8]) == ws {
			ps.revAssocCache.Remove(k)
		}
	}

	// metaCache: keys are [16]byte (engramID only — not vault-scoped).
	// We cannot filter by vault, so clear all entries (commitBatch's range
	// invalidation already did; this is belt and braces). The cache is a
	// read-through; evicting unrelated vaults only costs one extra Pebble read
	// per metadata access. Scoping it needs a vault in the key (an on-disk-
	// neutral but cache-shape change), not done here.
	ps.metaCache.Purge()

	// recentActiveCache: keys are [8]byte (wsPrefix).
	ps.recentActiveCache.Delete(ws)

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
