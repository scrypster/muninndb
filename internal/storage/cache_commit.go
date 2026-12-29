package storage

import (
	"bytes"
	"context"
	"sync"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

// commitBatch is the ONLY way PebbleStore commits a Pebble batch. After the
// commit it walks the batch and, for every key that backs a read-through
// cache, bumps the fill guard and drops the cached entry (cache_guard.go,
// W2+W3). Putting this at the commit — rather than at each write method —
// means a write path cannot forget it: TestNoRawBatchCommitsInStorage fails
// the build of any storage file that calls Commit on a raw batch.
//
// The walk runs even when Commit returns an error: invalidating an entry is
// always safe, and a failed commit's effect on Pebble is not ours to assume.
// (fix/retired-candidates defined its own commitBatch in commit_batch.go for
// the retired set; on merge this became the one implementation.)
func (ps *PebbleStore) commitBatch(b *pebble.Batch, opts *pebble.WriteOptions) error {
	err := b.Commit(opts)
	if f, ok := commitResultForTest.Load(ps); ok {
		err = f.(func(error) error)(err)
	}
	ps.invalidateCommittedRepr(b.Repr())
	// Then the retired set (retired.go), which re-derives each touched
	// engram's entry from the record as stored — read straight from Pebble,
	// never through a cache — so it runs after the invalidation and, like it,
	// whether or not Commit errored.
	ps.noteCommittedBatch(b)
	return err
}

// commitResultForTest is a TEST-ONLY seam, keyed by store so parallel tests
// on other stores are untouched: an entry rewrites that store's Commit
// result, so a test can make a commit that APPLIED report an error and prove
// the invalidation above still runs. Production never stores into it.
var commitResultForTest sync.Map // *PebbleStore -> func(error) error

// InvalidateCommittedRepr applies commitBatch's invalidation to a batch that
// was committed to this store's DB by someone else — the replication applier
// on a follower, which writes the leader's batch reprs straight into Pebble.
//
// It also marks this process's vault counts as not certifiable (STO-30): the
// records in repr were written without moving any count.
func (ps *PebbleStore) InvalidateCommittedRepr(repr []byte) {
	ps.InvalidateCommittedCaches(repr)
	ps.InvalidateCommittedCounts(repr)
}

func (ps *PebbleStore) InvalidateCommittedCaches(repr []byte) {
	ps.countKeysUntrusted.Store(true)
	ps.invalidateCommittedRepr(repr)
}

func (ps *PebbleStore) InvalidateCommittedCounts(repr []byte) {
	ps.countKeysUntrusted.Store(true)
	if len(repr) == 0 {
		return
	}
	r, _ := pebble.ReadBatch(repr)
	for {
		kind, k, v, ok, err := r.Next()
		if err != nil {
			ps.dropAllCounters()
			return
		}
		if !ok {
			return
		}
		switch kind {
		case pebble.InternalKeyKindRangeDelete:
			if bytes.Compare(k, []byte{prefix.Meta}) < 0 && (len(v) == 0 || bytes.Compare(v, []byte{prefix.Engram}) > 0) {
				if ws, scoped := vaultOfRange(k, v); scoped {
					ps.dropCounter(ws)
				} else {
					ps.dropAllCounters()
				}
			}
		case pebble.InternalKeyKindLogData,
			pebble.InternalKeyKindRangeKeySet, pebble.InternalKeyKindRangeKeyUnset,
			pebble.InternalKeyKindRangeKeyDelete:
		default:
			if len(k) >= 25 && k[0] == prefix.Engram {
				ps.dropCounter([8]byte(k[1:9]))
			}
		}
	}
}

// InvalidateAllCaches drops every read-through cache after bumping every
// guard stripe — for a wholesale replacement of the DB contents (a follower
// installing a snapshot from the leader). Like InvalidateCommittedRepr, it
// marks this process's vault counts as not certifiable.
func (ps *PebbleStore) InvalidateAllCaches() {
	ps.ResetAllVaultCounts()
	ps.transCache.persist.RLock()
	defer ps.transCache.persist.RUnlock()
	ps.transCache.invalidate([8]byte{}, false)
	ps.invalidateAllCaches()
}

func (ps *PebbleStore) invalidateVaultCaches() {
	ps.cache.guard.bumpVault()
	ps.vaultOwners.Purge()
	ps.vaultPrefixCache.Purge()
	ps.recentActiveCache.Clear()
}

func (ps *PebbleStore) invalidateAllCaches() {
	ps.invalidateVaultCaches()
	ps.cache.InvalidateAll()
	ps.metaCache.Purge()
	ps.assocCache.Purge()
	ps.revAssocCache.Purge()
}

func (ps *PebbleStore) invalidateCommittedRepr(repr []byte) {
	if len(repr) == 0 {
		return
	}
	r, _ := pebble.ReadBatch(repr)
	for {
		kind, k, v, ok, err := r.Next()
		if err != nil {
			ps.invalidateAllCaches()
			return
		}
		if !ok {
			return
		}
		switch kind {
		case pebble.InternalKeyKindRangeDelete:
			ps.invalidateRange(k, v)
		case pebble.InternalKeyKindLogData,
			pebble.InternalKeyKindRangeKeySet, pebble.InternalKeyKindRangeKeyUnset,
			pebble.InternalKeyKindRangeKeyDelete:
			// No point key, and no cache is derived from range keys.
		default:
			ps.invalidateKey(k)
		}
	}
}

// invalidateKey maps one written key to the cache entries derived from it.
//
//	0x01|ws|id, 0x02|ws|id            → L1 engram cache, metaCache
//	0x03|ws|src|wc|dst, 0x04|ws|dst|wc|src → assocCache(src), revAssocCache(dst)
func (ps *PebbleStore) invalidateKey(k []byte) {
	if len(k) == 9 {
		id := [8]byte(k[1:])
		switch k[0] {
		case prefix.VaultMeta:
			ps.cache.guard.bumpVault()
			ps.vaultOwners.Remove(id)
			ps.recentActiveCache.Delete(id)
		case prefix.VaultNameIndex:
			ps.cache.guard.bumpVault()
			ps.vaultPrefixCache.Remove(id)
		}
		return
	}
	if len(k) < 25 {
		return
	}
	var ws [8]byte
	copy(ws[:], k[1:9])
	switch k[0] {
	case prefix.Engram, prefix.Meta:
		var id [16]byte
		copy(id[:], k[9:25])
		ps.cache.Invalidate(ws, ULID(id)) // bumps before it deletes
		ps.metaCache.Remove(metadataKey{ws, id})
	case prefix.AssocFwd, prefix.AssocRev:
		if len(k) < 45 {
			return
		}
		var a, b [16]byte
		copy(a[:], k[9:25])
		copy(b[:], k[29:45])
		src, dst := a, b
		if k[0] == prefix.AssocRev {
			src, dst = b, a
		}
		g := &ps.cache.guard
		g.bumpAssoc(src)
		g.bumpAssoc(dst)
		ps.assocCache.Remove(assocCacheKey(ws, ULID(src)))
		ps.revAssocCache.Remove(assocCacheKey(ws, ULID(dst)))
	}
}

// invalidateRange handles a range tombstone. Only vault clears write one over
// a cache-backing prefix; they are rare, so the guard response is wholesale:
// every stripe is bumped, so no fill in flight anywhere can install. Entries
// are dropped per vault when the range is vault-scoped.
func (ps *PebbleStore) invalidateRange(start, end []byte) {
	if bytes.Compare(start, []byte{prefix.VaultNameIndex + 1}) < 0 && (len(end) == 0 || bytes.Compare(end, []byte{prefix.VaultMeta}) > 0) {
		ps.invalidateVaultCaches()
	}
	if bytes.Compare(start, []byte{prefix.Transition + 1}) < 0 && (len(end) == 0 || bytes.Compare(end, []byte{prefix.Transition}) > 0) {
		ps.transCache.invalidate(vaultOfRange(start, end))
	}
	lo, hi := []byte{prefix.Engram}, []byte{prefix.AssocRev + 1}
	if bytes.Compare(start, hi) >= 0 || (len(end) > 0 && bytes.Compare(end, lo) <= 0) {
		return // entirely outside 0x01..0x04
	}
	ps.cache.guard.bumpAll()
	ps.cache.guard.bumpVault()
	ws, scoped := vaultOfRange(start, end)
	if !scoped {
		ps.metaCache.Purge()
		ps.recentActiveCache.Clear()
		ps.cache.InvalidateAll()
		ps.assocCache.Purge()
		ps.revAssocCache.Purge()
		return
	}
	ps.recentActiveCache.Delete(ws)
	ps.cache.DeleteByVault(ws)
	for _, key := range ps.metaCache.Keys() {
		if key.ws == ws {
			ps.metaCache.Remove(key)
		}
	}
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
}

// vaultOfRange reports the vault a range tombstone covers when it lies within
// ONE vault of ONE cache-backing prefix: [p|ws, p|ws+1) or narrower. Anything
// wider (several vaults, several prefixes, open-ended) is not scoped.
func vaultOfRange(start, end []byte) ([8]byte, bool) {
	var ws [8]byte
	if len(start) < 9 || len(end) == 0 || bytes.Compare(end, keys.PrefixUpperBound(start[:9])) > 0 {
		return ws, false
	}
	copy(ws[:], start[1:9])
	return ws, true
}

type metadataKey struct {
	ws [8]byte
	id ULID
}

// fillMeta installs meta in metaCache under the guard (R3/R4). metaCache has
// no compare-and-delete, so R4 removes unconditionally — dropping a newer
// entry there is only a miss.
func (ps *PebbleStore) fillMeta(key metadataKey, meta *EngramMeta, tok uint64) {
	g := &ps.cache.guard
	if !g.engramClean(key.id, tok) {
		return
	}
	ps.metaCache.Add(key, meta)
	if !g.engramClean(key.id, tok) {
		ps.metaCache.Remove(key)
	}
}

func (ps *PebbleStore) fillAssoc(ws [8]byte, id ULID, e *assocCacheEntry, tok uint64) {
	g := &ps.cache.guard
	if !g.assocClean(id, tok) {
		return
	}
	ck := assocCacheKey(ws, id)
	ps.assocCache.Add(ck, e)
	if !g.assocClean(id, tok) {
		ps.assocCache.Remove(ck)
	}
}

func (ps *PebbleStore) fillRevAssoc(ws [8]byte, id ULID, e *revAssocCacheEntry, tok uint64) {
	g := &ps.cache.guard
	if !g.assocClean(id, tok) {
		return
	}
	ck := assocCacheKey(ws, id)
	ps.revAssocCache.Add(ck, e)
	if !g.assocClean(id, tok) {
		ps.revAssocCache.Remove(ck)
	}
}

// recacheCommitted re-reads an engram a writer just committed and caches it
// (stamped), the way the writers used to cache the struct they had built.
// They cannot cache that struct safely: it was derived from a read taken
// before their own bump, so no token both admits it and excludes a racing
// unlocked writer that committed after it. A fresh read under a fresh token
// is admissible by construction. Best effort: a failure just leaves a miss.
func (ps *PebbleStore) recacheCommitted(_ context.Context, ws [8]byte, id ULID) {
	tok := ps.cache.guard.token()
	raw, err := Get(ps.db, keys.EngramKey(ws, [16]byte(id)))
	if err != nil || raw == nil {
		return
	}
	dec, err := erf.DecodeAt(id, raw)
	if err != nil {
		return
	}
	ps.cache.fill(ws, id, fromERFEngram(dec), tok, true)
}
