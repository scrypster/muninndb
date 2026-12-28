package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/provenance"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

// GetEngram reads a full engram record by ID.
func (ps *PebbleStore) GetEngram(ctx context.Context, wsPrefix [8]byte, id ULID) (*Engram, error) {
	noStamp := noAccessCacheStampFromContext(ctx)

	// Check L1 cache first (vault-scoped to prevent cross-vault cache hits).
	if noStamp {
		if eng, found := ps.cache.GetNoStamp(wsPrefix, id); found {
			return eng, nil
		}
	} else if eng, found := ps.cache.Get(wsPrefix, id); found {
		return eng, nil
	}

	// Get from pebble. The fill token is taken BEFORE the read (cache_guard.go).
	tok := ps.cache.guard.token()
	key := keys.EngramKey(wsPrefix, [16]byte(id))
	val, err := Get(ps.db, key)
	if err != nil {
		return nil, fmt.Errorf("get engram: %w", err)
	}
	if val == nil {
		return nil, fmt.Errorf("engram %w", ErrNotFound)
	}

	// Decode
	erfEng, err := erf.Decode(val)
	if err != nil {
		return nil, fmt.Errorf("decode engram: %w", err)
	}

	// Convert back to storage.Engram
	eng := fromERFEngram(erfEng)

	// Cache it (vault-scoped). A suppressed ctx caches the value (so a
	// same-call re-read is still served without a Pebble round-trip) but
	// does not stamp recency — see cache.go's SetNoStamp doc.
	testFillPoint(wsPrefix, id)
	ps.cache.fill(wsPrefix, id, eng, tok, !noStamp)

	return eng, nil
}

// EngramLastAccessNs returns the nanosecond timestamp of the last time the engram
// was served from the L1 cache. Returns 0 if not cached (caller should fall back to eng.LastAccess).
func (ps *PebbleStore) EngramLastAccessNs(wsPrefix [8]byte, id ULID) int64 {
	return ps.cache.LastAccessNs(wsPrefix, id)
}

// GetEngrams batch-reads full engram records.
//
// Fast path: L1-cached engrams are served without touching Pebble.
// Slow path: cache-cold IDs are read with a SINGLE Pebble iterator using
// sorted forward seeks — O(1) iterator open + N seeks instead of N snapshot
// acquisitions and N separate bloom-filter probes. OS readahead also kicks in
// as the seeks are sequential in key order.
//
// Missing engrams (deleted or dangling association edges) are returned as nil.
// Callers must check for nil before dereferencing.
func (ps *PebbleStore) GetEngrams(ctx context.Context, wsPrefix [8]byte, ids []ULID) ([]*Engram, error) {
	result := make([]*Engram, len(ids))
	noStamp := noAccessCacheStampFromContext(ctx)

	// Phase 1: serve L1-cached engrams without touching Pebble.
	type uncachedEntry struct {
		resultIdx int
		id        ULID
		key       []byte
	}
	var uncached []uncachedEntry
	for i, id := range ids {
		var eng *Engram
		var found bool
		if noStamp {
			eng, found = ps.cache.GetNoStamp(wsPrefix, id)
		} else {
			eng, found = ps.cache.Get(wsPrefix, id)
		}
		if found {
			result[i] = eng
		} else {
			uncached = append(uncached, uncachedEntry{
				resultIdx: i,
				id:        id,
				key:       keys.EngramKey(wsPrefix, [16]byte(id)),
			})
		}
	}
	if len(uncached) == 0 {
		return result, nil
	}

	// Phase 2: sort by key order so all Pebble seeks are strictly forward.
	sort.Slice(uncached, func(i, j int) bool {
		return bytes.Compare(uncached[i].key, uncached[j].key) < 0
	})

	// Phase 3: open ONE iterator spanning the range of needed keys.
	lower := uncached[0].key
	// Upper bound: copy the last key and increment its last byte.
	lastKey := uncached[len(uncached)-1].key
	upper := make([]byte, len(lastKey)+1) // +1 guarantees we include lastKey
	copy(upper, lastKey)
	carried := true
	for i := len(lastKey) - 1; i >= 0; i-- {
		upper[i]++
		if upper[i] != 0 {
			upper = upper[:len(lastKey)]
			carried = false
			break
		}
	}
	if carried {
		// All bytes were 0xFF and wrapped; restore lastKey and keep the +1 trailing 0x00.
		copy(upper, lastKey)
	}

	tok := ps.readFillToken(ctx) // before NewIter (cache_guard.go R1)
	iter, err := ps.pebbleReader(ctx).NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	if err != nil {
		// Fallback: individual GetEngram calls.
		slog.Warn("storage: GetEngrams iterator open failed, falling back to individual reads", "err", err)
		for _, u := range uncached {
			eng, engErr := ps.GetEngram(ctx, wsPrefix, u.id)
			if engErr != nil {
				slog.Warn("storage: GetEngrams fallback read failed", "id", u.id, "err", engErr)
				continue
			}
			result[u.resultIdx] = eng
		}
		return result, nil
	}
	defer iter.Close()

	for _, u := range uncached {
		if iter.SeekGE(u.key); !iter.Valid() || !bytes.Equal(iter.Key(), u.key) {
			// Engram not found — dangling edge or soft-deleted; leave result[i] = nil.
			continue
		}
		val := make([]byte, len(iter.Value()))
		copy(val, iter.Value())
		erfEng, err := erf.Decode(val)
		if err != nil {
			continue
		}
		eng := fromERFEngram(erfEng)
		testFillPoint(wsPrefix, u.id)
		ps.cache.fill(wsPrefix, u.id, eng, tok, !noStamp)
		result[u.resultIdx] = eng
	}

	return result, nil
}

// GetMetadata reads only the metadata fields for a batch of engrams.
// Uses a two-level cache: metaCache (metadata-only) → L1 engram cache → Pebble.
// Hot engrams (repeatedly activated) are served entirely from in-memory caches.
// Missing engrams (deleted or dangling) are returned as nil; callers must check.
func (ps *PebbleStore) GetMetadata(ctx context.Context, wsPrefix [8]byte, ids []ULID) ([]*EngramMeta, error) {
	result := make([]*EngramMeta, len(ids))
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// Level 1: metadata-only cache (populated after first Pebble read).
		if meta, ok := ps.metaCache.Get([16]byte(id)); ok {
			result[i] = meta
			continue
		}

		// Level 2: full engram L1 cache — extract metadata fields without Pebble read.
		if entry, found := ps.cache.getEntry(wsPrefix, id, true); found {
			eng := entry.eng
			meta := &EngramMeta{
				ID:          eng.ID,
				CreatedAt:   eng.CreatedAt,
				UpdatedAt:   eng.UpdatedAt,
				LastAccess:  eng.LastAccess,
				Confidence:  eng.Confidence,
				Relevance:   eng.Relevance,
				Stability:   eng.Stability,
				AccessCount: eng.AccessCount,
				State:       eng.State,
				AssocCount:  uint16(len(eng.Associations)),
				EmbedDim:    eng.EmbedDim,
				MemoryType:  eng.MemoryType,
				Trust:       eng.Trust,
				ValidFrom:   eng.ValidFrom,
				ValidUntil:  eng.ValidUntil,
				Importance:  eng.Importance,
			}
			// Derived from the L1 entry, so it carries that entry's token.
			ps.fillMeta([16]byte(id), meta, entry.token)
			result[i] = meta
			continue
		}

		// Slow path: read compact metadata key from Pebble (snapshot-aware).
		key := keys.MetaKey(wsPrefix, [16]byte(id))
		tok := ps.readFillToken(ctx) // before the read (cache_guard.go R1)
		val, err := getFromReader(ps.pebbleReader(ctx), key)
		if err != nil {
			// Unexpected storage error — return it.
			return nil, fmt.Errorf("get metadata: %w", err)
		}
		if val == nil {
			// Engram not found — append nil and continue (matching GetEngrams pattern).
			result[i] = nil
			continue
		}

		erfMeta, err := erf.DecodeMeta(val)
		if err != nil {
			// Decode error is unexpected — return it (not a missing entry).
			return nil, fmt.Errorf("decode metadata: %w", err)
		}

		meta := &EngramMeta{
			ID:          ULID(erfMeta.ID),
			CreatedAt:   erfMeta.CreatedAt,
			UpdatedAt:   erfMeta.UpdatedAt,
			LastAccess:  erfMeta.LastAccess,
			Confidence:  erfMeta.Confidence,
			Relevance:   erfMeta.Relevance,
			Stability:   erfMeta.Stability,
			AccessCount: erfMeta.AccessCount,
			State:       LifecycleState(erfMeta.State),
			AssocCount:  erfMeta.AssocCount,
			EmbedDim:    EmbedDimension(erfMeta.EmbedDim),
			MemoryType:  MemoryType(erfMeta.MemoryType),
			Trust:       TrustLevel(erfMeta.Trust),
			ValidFrom:   erfMeta.ValidFrom,
			ValidUntil:  erfMeta.ValidUntil,
			Importance:  erfMeta.Importance,
		}
		// Populate metaCache so subsequent calls for this engram skip Pebble.
		testFillPoint(wsPrefix, id)
		ps.fillMeta([16]byte(id), meta, tok)
		result[i] = meta
	}
	return result, nil
}

// UpdateMetadata patches the fixed-size metadata fields of an engram record
// (UpdatedAt, LastAccess, Confidence, Relevance, Stability, AccessCount,
// State) to the values in meta, and moves the 0x0B state, 0x10 relevance and
// 0x22 last-access indexes to match.
//
// The caller OWNS every one of those seven fields: they are written as given.
// That is only correct when the caller derived them from a read it made under
// the engram's stripe lock; a struct read earlier (a recall, a consolidation
// pass) reverts whatever another writer committed since. Callers that change
// one field use the field-scoped writers (TouchAccess, AddAccessCount,
// CompareAndSet, UpdateRelevance, UpdateConfidence); Engine.Restore reads and
// writes under LockEngram via UpdateMetadataLocked.
//
// Takes the stripe lock across the read of the committed record and the
// commit, so the index moves key on the values the record held at commit
// time and no other locked writer can land between them (STO-2/STO-3).
func (ps *PebbleStore) UpdateMetadata(ctx context.Context, wsPrefix [8]byte, id ULID, meta *EngramMeta) error {
	unlock := ps.LockEngram(id)
	defer unlock()
	return ps.UpdateMetadataLocked(ctx, wsPrefix, id, meta)
}

// UpdateMetadataLocked is UpdateMetadata for a caller that already holds the
// engram's stripe lock via LockEngram (the lock is not reentrant).
func (ps *PebbleStore) UpdateMetadataLocked(ctx context.Context, wsPrefix [8]byte, id ULID, meta *EngramMeta) error {
	return ps.patchMetaLocked(ctx, wsPrefix, id, func(m *EngramMeta) {
		m.UpdatedAt = meta.UpdatedAt
		m.LastAccess = meta.LastAccess
		m.Confidence = meta.Confidence
		m.Relevance = meta.Relevance
		m.Stability = meta.Stability
		m.AccessCount = meta.AccessCount
		m.State = meta.State
	})
}

// AddAccessCount adds delta to an engram's AccessCount and changes nothing
// else. Dream dedup's frequency absorption uses it: it used to write the
// representative's whole metadata from a copy read at the start of the
// pass, so a forget, relevance or confidence change committed during the pass
// was reverted (and a forgotten representative came back active).
func (ps *PebbleStore) AddAccessCount(ctx context.Context, wsPrefix [8]byte, id ULID, delta uint32) error {
	unlock := ps.LockEngram(id)
	defer unlock()
	return ps.patchMetaLocked(ctx, wsPrefix, id, func(m *EngramMeta) {
		m.AccessCount += delta
	})
}

// patchMetaLocked is the one read-modify-write of the fixed-size metadata
// fields. The caller MUST hold the engram's stripe lock. It reads the
// committed 0x01 record straight from Pebble — never a cache, never a value
// the caller read earlier — hands fn the record's current metadata, patches
// the seven patchable fields fn leaves there (fn's changes to any other field
// are ignored), and moves the 0x0B, 0x10 and 0x22 indexes from what the
// RECORD held to what it now holds.
//
// Index moves key on the record because the alternatives are stale: the
// metaCache copy the old UpdateMetadata gated on could predate a forget (a
// restore then skipped its 0x0B move), and a caller's earlier read predates
// whatever committed since. Under the lock the record IS the last commit.
func (ps *PebbleStore) patchMetaLocked(ctx context.Context, wsPrefix [8]byte, id ULID, fn func(m *EngramMeta)) error {
	engramKey := keys.EngramKey(wsPrefix, [16]byte(id))
	rawBytes, err := Get(ps.db, engramKey)
	if err != nil {
		return fmt.Errorf("get engram raw: %w", err)
	}
	if rawBytes == nil {
		return fmt.Errorf("engram %w", ErrNotFound)
	}
	cur, err := erf.DecodeMeta(erf.MetaKeySlice(rawBytes))
	if err != nil {
		return fmt.Errorf("decode metadata: %w", err)
	}
	old := EngramMeta{
		UpdatedAt:   cur.UpdatedAt,
		LastAccess:  cur.LastAccess,
		Confidence:  cur.Confidence,
		Relevance:   cur.Relevance,
		Stability:   cur.Stability,
		AccessCount: cur.AccessCount,
		State:       LifecycleState(cur.State),
	}
	next := old
	fn(&next)

	var prevLastAccessMillis int64
	if !old.LastAccess.IsZero() {
		prevLastAccessMillis = old.LastAccess.UnixMilli()
	}

	// Patch all mutable metadata fields in-place and recompute CRC32.
	if err := erf.PatchAllMeta(rawBytes,
		next.UpdatedAt, next.LastAccess,
		next.Confidence, next.Relevance, next.Stability,
		next.AccessCount, uint8(next.State),
	); err != nil {
		return fmt.Errorf("patch metadata: %w", err)
	}

	batch := ps.db.NewBatch()
	defer batch.Close()

	if old.State != next.State {
		batch.Delete(keys.StateIndexKey(wsPrefix, uint8(old.State), [16]byte(id)), nil)
		indexState(batch, wsPrefix, id, next.State, next.UpdatedAt)
	}
	// A caller that changes Relevance here gets the same bucket move
	// UpdateRelevance makes; the old method left the 0x10 entry behind.
	if oldB, newB := keys.RelevanceBucketKey(wsPrefix, old.Relevance, [16]byte(id)),
		keys.RelevanceBucketKey(wsPrefix, next.Relevance, [16]byte(id)); string(oldB) != string(newB) {
		batch.Delete(oldB, nil)
		batch.Set(newB, []byte{}, nil)
	}

	batch.Set(engramKey, rawBytes, nil)
	batch.Set(keys.MetaKey(wsPrefix, [16]byte(id)), erf.MetaKeySlice(rawBytes), nil)

	testRMWPoint("UpdateMetadata", wsPrefix, id)

	// Invalidate L1 cache and metadata cache BEFORE commit — cached structs are stale.
	ps.cache.Delete(wsPrefix, id)
	ps.metaCache.Remove([16]byte(id))

	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("commit batch: %w", err)
	}
	ps.replicateBatch(batch)

	// LastAccess index (best effort — index inconsistency is non-fatal). Still
	// under the stripe lock, so two bumps cannot interleave their index moves
	// and strand an entry.
	if !next.LastAccess.IsZero() {
		newMillis := next.LastAccess.UnixMilli()
		if newMillis != prevLastAccessMillis {
			_ = ps.WriteLastAccessEntry(ctx, wsPrefix, id, prevLastAccessMillis, newMillis)
		}
	}

	// Append provenance entry via persistent worker (best effort — drops if full).
	ps.provWork.Submit(wsPrefix, id, provenance.ProvenanceEntry{
		Timestamp: time.Now(),
		Source:    provenance.SourceInferred,
		AgentID:   "system:metadata-update",
		Operation: "update-meta",
		Note:      "",
	})

	return nil
}

// UpdateRelevance updates the relevance and stability of an engram.
// It moves the relevance bucket key (0x10) from the old bucket to the new bucket,
// and patches the raw 0x01 bytes in-place (no full re-encode).
//
// Holds the engram's stripe lock across the read and the commit, and takes
// the bucket to move FROM out of the record it is about to patch. Unlocked,
// it reverted any change committed inside its window (a forget came back
// active), and two concurrent calls each moved the bucket from the same
// stale value, orphaning one (TestUpdateRelevance_Concurrent*).
func (ps *PebbleStore) UpdateRelevance(ctx context.Context, wsPrefix [8]byte, id ULID, relevance, stability float32) error {
	unlock := ps.LockEngram(id)
	defer unlock()

	// Read raw 0x01 bytes without decoding the full ERF structure.
	engramKey := keys.EngramKey(wsPrefix, [16]byte(id))
	rawBytes, err := Get(ps.db, engramKey)
	if err != nil {
		return fmt.Errorf("get engram raw: %w", err)
	}
	if rawBytes == nil {
		return fmt.Errorf("engram %w", ErrNotFound)
	}
	if len(rawBytes) < erf.OffsetRelevance+4 {
		return fmt.Errorf("get engram raw: record too short (%d bytes)", len(rawBytes))
	}
	oldRelevance := math.Float32frombits(binary.BigEndian.Uint32(rawBytes[erf.OffsetRelevance : erf.OffsetRelevance+4]))

	// Patch relevance/stability/updatedAt in-place and recompute CRC32.
	if err := erf.PatchRelevance(rawBytes, time.Now(), relevance, stability); err != nil {
		return fmt.Errorf("patch relevance: %w", err)
	}

	batch := ps.db.NewBatch()
	defer batch.Close()

	// Move relevance bucket key.
	batch.Delete(keys.RelevanceBucketKey(wsPrefix, oldRelevance, [16]byte(id)), nil)
	batch.Set(keys.RelevanceBucketKey(wsPrefix, relevance, [16]byte(id)), []byte{}, nil)

	// Write patched records.
	batch.Set(engramKey, rawBytes, nil)
	batch.Set(keys.MetaKey(wsPrefix, [16]byte(id)), erf.MetaKeySlice(rawBytes), nil)

	testRMWPoint("UpdateRelevance", wsPrefix, id)

	// Invalidate L1 cache and metadata cache BEFORE commit — cached structs are stale.
	ps.cache.Delete(wsPrefix, id)
	ps.metaCache.Remove([16]byte(id))

	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("commit batch: %w", err)
	}
	ps.replicateBatch(batch)

	// Append provenance entry via persistent worker (best effort — drops if full).
	ps.provWork.Submit(wsPrefix, id, provenance.ProvenanceEntry{
		Timestamp: time.Now(),
		Source:    provenance.SourceInferred,
		AgentID:   "system:relevance-update",
		Operation: "update-relevance",
		Note:      "",
	})

	return nil
}

// UpdateTrust updates the trust label of an engram in-place using PatchTrust.
// Appends a provenance entry. Holds the engram's stripe lock across the read
// and the commit (unlocked, it reverted a concurrent confidence write and a
// supersede's reads of it; TestUpdateTrust_ConcurrentUpdateConfidenceIsKept).
func (ps *PebbleStore) UpdateTrust(ctx context.Context, wsPrefix [8]byte, id ULID, trust TrustLevel) error {
	unlock := ps.LockEngram(id)
	defer unlock()

	engramKey := keys.EngramKey(wsPrefix, [16]byte(id))
	rawBytes, err := Get(ps.db, engramKey)
	if err != nil {
		return fmt.Errorf("get engram raw: %w", err)
	}
	if rawBytes == nil {
		return fmt.Errorf("engram %w", ErrNotFound)
	}

	if err := erf.PatchTrust(rawBytes, uint8(trust)); err != nil {
		return fmt.Errorf("patch trust: %w", err)
	}

	batch := ps.db.NewBatch()
	defer batch.Close()

	batch.Set(engramKey, rawBytes, nil)
	metaKey := keys.MetaKey(wsPrefix, [16]byte(id))
	batch.Set(metaKey, erf.MetaKeySlice(rawBytes), nil)

	testRMWPoint("UpdateTrust", wsPrefix, id)

	// Invalidate L1 cache and metadata cache BEFORE commit — cached structs are stale.
	ps.cache.Delete(wsPrefix, id)
	ps.metaCache.Remove([16]byte(id))

	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("commit batch: %w", err)
	}
	ps.replicateBatch(batch)

	ps.provWork.Submit(wsPrefix, id, provenance.ProvenanceEntry{
		Timestamp: time.Now(),
		Source:    provenance.SourceHuman,
		AgentID:   "system:set-trust",
		Operation: "update-trust",
		Note:      trust.String(),
	})

	return nil
}

// StampValidUntil sets (or clears, with the zero time) the ValidUntil field of
// an engram in place — the single invalidation primitive (COG-19: invalidation
// is always a stamp, never a delete). When onlyIfOpen is true, an
// already-closed window is left untouched and (false, nil) is returned —
// used by the RelSupersedes link stamp, which must not destroy an earlier
// window end. Patches the raw 0x01 bytes (no full re-encode), mirroring
// UpdateTrust, under the engram's stripe lock (unlocked, it reverted an access
// bump committed inside its window; TestStampValidUntil_ConcurrentTouchAccessIsKept).
func (ps *PebbleStore) StampValidUntil(ctx context.Context, wsPrefix [8]byte, id ULID, until time.Time, onlyIfOpen bool) (bool, error) {
	unlock := ps.LockEngram(id)
	defer unlock()
	return ps.StampValidUntilLocked(ctx, wsPrefix, id, until, onlyIfOpen)
}

// StampValidUntilLocked is StampValidUntil for a caller that already holds
// the engram's stripe lock via LockEngram.
func (ps *PebbleStore) StampValidUntilLocked(ctx context.Context, wsPrefix [8]byte, id ULID, until time.Time, onlyIfOpen bool) (bool, error) {
	engramKey := keys.EngramKey(wsPrefix, [16]byte(id))
	rawBytes, err := Get(ps.db, engramKey)
	if err != nil {
		return false, fmt.Errorf("get engram raw: %w", err)
	}
	if rawBytes == nil {
		return false, fmt.Errorf("engram %w", ErrNotFound)
	}

	if onlyIfOpen && !erf.GetValidUntil(rawBytes).IsZero() {
		return false, nil
	}

	if err := erf.PatchValidUntil(rawBytes, until); err != nil {
		return false, fmt.Errorf("patch valid_until: %w", err)
	}

	batch := ps.db.NewBatch()
	defer batch.Close()

	batch.Set(engramKey, rawBytes, nil)
	metaKey := keys.MetaKey(wsPrefix, [16]byte(id))
	batch.Set(metaKey, erf.MetaKeySlice(rawBytes), nil)

	testRMWPoint("StampValidUntil", wsPrefix, id)

	// Invalidate L1 cache and metadata cache BEFORE commit — cached structs are stale.
	ps.cache.Delete(wsPrefix, id)
	ps.metaCache.Remove([16]byte(id))

	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return false, fmt.Errorf("commit batch: %w", err)
	}
	ps.replicateBatch(batch)

	note := "cleared"
	if !until.IsZero() {
		note = until.UTC().Format(time.RFC3339Nano)
	}
	ps.provWork.Submit(wsPrefix, id, provenance.ProvenanceEntry{
		Timestamp: time.Now(),
		Source:    provenance.SourceHuman,
		AgentID:   "system:valid-until",
		Operation: "stamp-valid-until",
		Note:      note,
	})

	return true, nil
}

// DeleteEngram performs a hard delete: removes the engram, all association keys,
// and all secondary indexes. Reads the engram first to gather index data.
func (ps *PebbleStore) DeleteEngram(ctx context.Context, ws [8]byte, id ULID) error {
	hold, err := ps.holdCounts(ctx, ws)
	if err != nil {
		return err
	}
	defer hold.release()

	unlock := ps.LockEngram(id)
	entityNames, removed, err := ps.deleteEngramLocked(ctx, ws, id)
	unlock()
	if err != nil {
		return fmt.Errorf("delete engram: %w", err)
	}

	ps.decrementEntityCounts(ctx, ws, id, entityNames)
	if removed {
		if h := ps.deleteBeforeCountForTest; h != nil {
			h()
		}
		hold.add(ws, -1)
	}
	return nil
}

func (ps *PebbleStore) deleteEngramLocked(ctx context.Context, ws [8]byte, id ULID) ([]string, bool, error) {
	eng, err := ps.GetEngramUncached(ctx, ws, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}

	batch := ps.db.NewBatch()
	defer batch.Close()
	batch.Delete(keys.EngramKey(ws, id), nil)
	batch.Delete(keys.MetaKey(ws, id), nil)
	batch.Delete(keys.LeaseKey(ws, id), nil)
	batch.Delete(keys.EmbeddingKey(ws, id), nil)
	entityNames, err := ps.deleteEntityLinks(ws, id, batch)
	if err != nil {
		return nil, false, err
	}

	if eng != nil {
		batch.Delete(keys.StateIndexKey(ws, uint8(eng.State), id), nil)
		batch.Delete(keys.CreatorIndexKey(ws, keys.Hash(eng.CreatedBy), id), nil)
		batch.Delete(keys.RelevanceBucketKey(ws, eng.Relevance, id), nil)
		batch.Delete(keys.LastAccessIndexKey(ws, eng.LastAccess.UnixMilli(), id), nil)
		for _, tag := range eng.Tags {
			batch.Delete(keys.TagIndexKey(ws, keys.Hash(tag), id), nil)
			DeleteRawTagIndexEntry(batch, ws, tag, id)
		}
		for _, lower := range [][]byte{
			keys.AssocFwdPrefixForID(ws, id),
			keys.AssocRevPrefixForID(ws, id),
			keys.ArchiveAssocRangeStart(ws),
			keys.OrdinalWorkspacePrefix(ws),
		} {
			if err := ps.deleteEngramEdges(batch, ws, id, lower); err != nil {
				return nil, false, fmt.Errorf("scan 0x%02x: %w", lower[0], err)
			}
		}
	}

	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return nil, false, err
	}
	ps.replicateBatch(batch)
	return entityNames, eng != nil, nil
}

func (ps *PebbleStore) deleteEngramEdges(batch *pebble.Batch, ws [8]byte, id ULID, lower []byte) error {
	raw, err := PrefixIterator(ps.db, lower)
	if err != nil {
		return err
	}
	iter := ps.scanIter(lower, raw)
	for iter.SeekGE(lower); iter.Valid(); iter.Next() {
		k := iter.Key()
		if !bytes.HasPrefix(k, lower) {
			break
		}
		switch k[0] {
		case prefix.AssocFwd, prefix.AssocRev:
			if len(k) < 45 {
				continue
			}
			peer := ULID(k[29:45])
			src, dst := id, peer
			mirror := [45]byte(k)
			mirror[0] = prefix.AssocRev
			if k[0] == prefix.AssocRev {
				src, dst = peer, id
				mirror[0] = prefix.AssocFwd
			}
			copy(mirror[9:25], peer[:])
			copy(mirror[29:45], id[:])
			batch.Delete(k, nil)
			batch.Delete(mirror[:], nil)
			batch.Delete(keys.AssocWeightIndexKey(ws, src, dst), nil)
		case prefix.ArchiveAssoc, prefix.Ordinal:
			if len(k) == 41 && (bytes.Equal(k[9:25], id[:]) || bytes.Equal(k[25:], id[:])) {
				batch.Delete(k, nil)
			}
		}
	}
	if err := iter.Error(); err != nil {
		iter.Close()
		return err
	}
	return iter.Close()
}

func (ps *PebbleStore) decrementEntityCounts(ctx context.Context, wsPrefix [8]byte, id ULID, entityNames []string) {
	// Decrement MentionCount on each entity that was linked to this engram.
	// Done post-commit: if the process crashes here, counts will be slightly
	// high (stale) but no links remain, so the worst case is an entity
	// that isn't recognized as orphaned until the next decrement.
	// DecrementEntityMentionCount automatically deletes the 0x1F record when
	// the count reaches 0 and the 0x23 reverse index confirms no live links remain.
	for _, name := range entityNames {
		if err := ps.DecrementEntityMentionCount(ctx, wsPrefix, name); err != nil {
			slog.Warn("storage: failed to decrement entity mention count on delete", "entity", name, "engram", id.String(), "err", err)
		}
	}

	// Decrement co-occurrence counts for every pair of entities that appeared
	// in this engram. Deletes the 0x24 key when the pair count reaches 0.
	// Capped at maxCoOccurrenceEntities to bound the O(n²) work on pathological
	// engrams; entities beyond the cap have stale counts (minor, consistent with
	// counts being best-effort across restarts).
	const maxCoOccurrenceEntities = 50
	coNames := entityNames
	if len(coNames) > maxCoOccurrenceEntities {
		slog.Warn("storage: engram has unusually many entities, co-occurrence cleanup capped",
			"engram", id.String(), "entity_count", len(entityNames), "cap", maxCoOccurrenceEntities)
		coNames = coNames[:maxCoOccurrenceEntities]
	}
	for i := 0; i < len(coNames); i++ {
		for j := i + 1; j < len(coNames); j++ {
			if err := ps.DecrementEntityCoOccurrence(ctx, wsPrefix, coNames[i], coNames[j]); err != nil {
				slog.Warn("storage: failed to decrement co-occurrence on delete", "a", coNames[i], "b", coNames[j], "engram", id.String(), "err", err)
			}
		}
	}
}

func (ps *PebbleStore) SoftDelete(ctx context.Context, wsPrefix [8]byte, id ULID) error {
	unlock := ps.LockEngram(id)
	defer unlock()
	_, err := ps.SoftDeleteLocked(ctx, wsPrefix, id)
	return err
}

func (ps *PebbleStore) SoftDeleteLocked(ctx context.Context, ws [8]byte, id ULID) (*Engram, error) {
	eng, err := ps.GetEngramUncached(ctx, ws, id)
	if err != nil || eng.State == StateSoftDeleted {
		return eng, err
	}
	oldState := eng.State
	eng.State = StateSoftDeleted
	eng.UpdatedAt = time.Now()
	raw, err := erf.Encode(toERFEngram(eng))
	if err != nil {
		return nil, fmt.Errorf("encode engram: %w", err)
	}

	batch := ps.db.NewBatch()
	defer batch.Close()
	batch.Delete(keys.StateIndexKey(ws, uint8(oldState), id), nil)
	indexState(batch, ws, id, eng.State, eng.UpdatedAt)
	batch.Set(keys.EngramKey(ws, id), raw, nil)
	batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(raw), nil)
	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return nil, fmt.Errorf("commit batch: %w", err)
	}
	ps.replicateBatch(batch)
	ps.recacheCommitted(ctx, ws, id)
	ps.metaCache.Remove([16]byte(id))
	return eng, nil
}

// UpdateTags REPLACES the tag list on an engram (an empty slice clears all
// tags), re-encodes the full record, and writes 0x0C/0x2C index entries for the
// new set. A soft-deleted engram is retaggable: the read below does not filter
// by state, which is deliberate — Restore exists, and refusing to fix a label on
// a recoverable memory would be a worse contract than allowing it.
//
// Tag index entries for REMOVED tags are left behind as orphans. That is not a
// correctness bug — activation.PassesMetaFilter re-checks tags_all/tags_any/
// tag_prefix against the engram's real Tags, so a stale seeding entry can never
// produce a false positive — but it is not free either: the orphans consume the
// bounded candidate-seeding budget in ListByTagInRange/ListByTagsAllInRange
// (query.go) and in ScanRawTagRange (raw_tag_range.go), so a heavily-retagged
// vault can crowd genuine matches out of a tag-filtered recall. The 0x2C
// raw-tag-range orphans are the sharper edge of the two: every value of a given
// tag key shares Hash(tagKey), so N retags of ONE engram leave N orphans inside
// the SAME scanned range, ScanRawTagRange iterates it ascending — oldest value
// first, exactly where a `due:<=today` scan starts — and breaks on a hard limit
// with no dedup. The seeding budget is k*3, i.e. 90 with the default
// CandidatesPerIndex of 30 (activation/engine.go seedTagCandidates call sites),
// so roughly 90 retags of a SINGLE engram can consume the entire tag-seeding
// budget for that filter and starve every other engram out of the seed set.
// Deleting the orphans on removal is deliberately out of scope here (#720).
// The FTS posting lists are a different story and are NOT self-correcting —
// Engine.UpdateTags reindexes them (see its doc comment).
//
// Takes the per-engram stripe lock (casLocks.For(id) — the SAME striped mutex
// CompareAndSet/DeleteEngram/SoftDelete/UpdateConfidence/TouchAccess use) across
// the whole read-mutate-write. Previously this ran unlocked, which reopened the
// #594 resurrection race ([STO-2]/[STO-3]): because this method re-encodes the
// FULL record, it writes back every field from its snapshot — State,
// Confidence, AccessCount, LastAccess — so a snapshot taken before a concurrent
// SoftDelete committed resurrected the record to active while the 0x0B state
// index still read soft_deleted (measured: 35/200 engrams resurrected and
// diverged, and a concurrent TouchAccess reinforcement reverted on 95/200).
// [STO-2] says "state or lease" and tags are neither, but the code here writes
// State unconditionally, so the invariant applies. It follows SoftDelete's
// locking shape — drop the cache entry before the authoritative GetEngram read
// so a racing DeleteEngram's stale entry can't be reused, mutate the cache under
// the stripe lock, re-cache the committed record post-commit — with two
// deliberate additions SoftDelete does not need: an invalidate BEFORE the commit
// (SoftDelete's only cache write is post-commit, so it has no pre-commit window
// to close), and a deferred invalidation covering every failure exit, because
// this method can reject a tag AFTER it has already mutated the cached record
// (see the comment at that mutation).
func (ps *PebbleStore) UpdateTags(ctx context.Context, wsPrefix [8]byte, id ULID, tags []string) error {
	unlock := ps.LockEngram(id)
	defer unlock()
	return ps.UpdateTagsLocked(ctx, wsPrefix, id, tags)
}

// LockEngram acquires the per-engram stripe lock — the SAME casLocks mutex
// CompareAndSet, SoftDelete, UpdateConfidence and UpdateTags take — and returns
// its unlock function.
//
// Exported for one purpose: a caller whose write is only half-durable inside
// storage needs to serialize its WHOLE sequence against concurrent writers, not
// just the storage half. engine.UpdateTags is that caller — its
// read-previous-tags → store.UpdateTags → fts.ReindexEngram triple derives the
// FTS delta from the pre-write tag set, so two concurrent retags of the same
// engram interleaved between the read and the reindex strand the loser's
// postings and double-decrement df_t for the terms both passes think they
// removed (#720 review, finding 3: 36 of 40 trials with no artificial delay,
// and a 6.5% full-text score move on an UNINVOLVED third engram, since df_t is
// corpus-wide).
//
// The mutex is NOT reentrant. A caller holding it must use UpdateTagsLocked;
// calling UpdateTags under it self-deadlocks.
//
// Lock ordering: casLocks is the OUTER lock. engine.UpdateTags takes it and
// then fts.ReindexEngram takes the index's idx.mu; nothing in internal/index/fts
// reaches back into PebbleStore (it imports only storage/keys), so the order
// cannot invert.
func (ps *PebbleStore) LockEngram(id ULID) func() {
	mu := ps.casLocks.For(id[:])
	mu.Lock()
	return mu.Unlock
}

// UpdateTagsLocked is UpdateTags without acquiring the stripe lock. The caller
// MUST already hold it via LockEngram for this engram id; see UpdateTags for
// the full contract and the resurrection-race reasoning that applies equally
// here.
func (ps *PebbleStore) UpdateTagsLocked(ctx context.Context, wsPrefix [8]byte, id ULID, tags []string) error {
	ps.cache.Delete(wsPrefix, id)

	eng, err := ps.GetEngram(ctx, wsPrefix, id)
	if err != nil {
		return err
	}

	// GetEngram hands back the L1 cache's LIVE entry, so every mutation below
	// goes to a private clone (#858, STO-20). Before that clone existed the
	// mutation poisoned the cached copy the instant it ran — before anything
	// had been validated, let alone committed — and the invalidation below was
	// the only thing undoing it. It used to return early from the
	// WriteRawTagIndexEntry error branch, ahead of that invalidation: the call
	// reported failure (a NUL byte in a key:value tag's value is rejected by
	// ValidateRawTagValue, reachable straight from MCP since normalizeTags only
	// checks type/emptiness/length), Pebble still held the old tags, and until
	// eviction GetEngram served the REJECTED ones — so muninn_read echoed tags
	// that were never stored and activation.PassesMetaFilter, which re-checks
	// the poisoned eng.Tags, filtered the engram out of a recall on its REAL
	// tags. An error-returning call producing a silent false negative is the
	// worst failure class there is.
	//
	// The clone closes that at the source; the invalidation below STAYS because
	// it also covers the invalidate-before-commit window further down (see the
	// re-cache comment there), which the clone does not touch.
	eng = eng.Clone()

	committed := false
	defer func() {
		if committed {
			return // success path already re-cached the committed record below
		}
		ps.cache.Delete(wsPrefix, id)
		ps.metaCache.Remove([16]byte(id))
	}()

	// Snapshot the OLD tag set BEFORE the assignment below overwrites it — the
	// removal diff further down is derived from it.
	oldTags := append([]string(nil), eng.Tags...)

	// Copy rather than alias: this slice becomes a field of the record this
	// method re-caches on success, so keeping the caller's backing array would
	// hand every reader a window into memory the caller still owns.
	eng.Tags = make([]string, len(tags))
	copy(eng.Tags, tags)
	eng.UpdatedAt = time.Now()

	erfEng := toERFEngram(eng)
	erfBytes, err := erf.Encode(erfEng)
	if err != nil {
		return fmt.Errorf("encode engram: %w", err)
	}

	batch := ps.db.NewBatch()
	defer batch.Close()

	engramKey := keys.EngramKey(wsPrefix, [16]byte(id))
	batch.Set(engramKey, erfBytes, nil)

	metaKey := keys.MetaKey(wsPrefix, [16]byte(id))
	metaSlice := erfBytes
	if len(metaSlice) > erf.MetaKeySize {
		metaSlice = metaSlice[:erf.MetaKeySize]
	}
	batch.Set(metaKey, metaSlice, nil)

	// Retire index entries for tags that are GOING AWAY, then write the ones
	// that stay. Deletes are queued FIRST so that a hash collision between a
	// departing and an arriving tag self-heals within the batch (delete then
	// set), rather than depending on the diff alone.
	//
	// This is not housekeeping. UpdateTags REPLACES a set, so unlike the
	// create path it can strand entries, and the 0x0C/0x2C indexes are
	// CANDIDATE SEEDS with a bounded budget: phase-6's passesMetaFilter
	// re-checks the real tag on the engram, so an orphan can never produce a
	// false positive — it burns a seed slot instead. That is a false NEGATIVE
	// at the pool boundary, which is the silently-wrong class. Measured (#720
	// review, finding 2): ninety retags of ONE recurring due-date task
	// starved the tag-seeding budget outright, crowding out ten genuinely
	// matching engrams. Due-date tags are precisely the workload this tool's
	// own description and muninn_guide recommend, so the residual is not
	// deferrable here even though it is invisible in a small vault.
	//
	// The diff is computed on the DERIVED KEY, not the tag string — see
	// RawTagIndexKeyFor for why a string diff is collision-unsafe. The 0x0C
	// index gets the identical treatment: its key hashes the whole tag.
	keptTagKeys := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		keptTagKeys[string(keys.TagIndexKey(wsPrefix, keys.Hash(tag), [16]byte(id)))] = struct{}{}
	}
	keptRawKeys := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		if k, ok := RawTagIndexKeyFor(wsPrefix, tag, [16]byte(id)); ok {
			keptRawKeys[string(k)] = struct{}{}
		}
	}
	for _, tag := range oldTags {
		k := keys.TagIndexKey(wsPrefix, keys.Hash(tag), [16]byte(id))
		if _, kept := keptTagKeys[string(k)]; !kept {
			batch.Delete(k, nil)
		}
		rawKey, indexed := RawTagIndexKeyFor(wsPrefix, tag, [16]byte(id))
		if !indexed {
			continue
		}
		if _, kept := keptRawKeys[string(rawKey)]; !kept {
			batch.Delete(rawKey, nil)
		}
	}

	// Write tag index entries for all tags (idempotent for existing tags).
	for _, tag := range tags {
		batch.Set(keys.TagIndexKey(wsPrefix, keys.Hash(tag), [16]byte(id)), []byte{}, nil)
	}

	// Write raw-tag-range index entries for all tags (idempotent for existing
	// tags).
	for _, tag := range tags {
		if err := WriteRawTagIndexEntry(batch, wsPrefix, tag, [16]byte(id)); err != nil {
			return err
		}
	}

	// Invalidate L1 cache BEFORE commit — the in-memory struct already carries
	// the new tags while Pebble still holds the old ones.
	ps.cache.Delete(wsPrefix, id)
	ps.metaCache.Remove([16]byte(id))

	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("commit batch: %w", err)
	}

	// Re-cache the committed record, under the stripe lock, as SoftDelete and
	// UpdateConfidence do. Without this the invalidate-above/commit-here window
	// is open to an unlocked reader — recall calls GetEngram/GetEngrams
	// constantly and readers do not take casLocks — which would miss the cache,
	// read the PRE-commit Pebble value, and re-cache it, leaving a stale tag set
	// cached indefinitely against a committed new one. The Set stays INSIDE the
	// lock for the reason UpdateConfidence gives: outside it, a racing
	// DeleteEngram's post-commit cache.Delete can land first and this Set would
	// re-cache an engram Pebble has already deleted.
	ps.recacheCommitted(ctx, wsPrefix, id)
	ps.metaCache.Remove([16]byte(id))
	committed = true

	ps.replicateBatch(batch)

	return nil
}

// GetEmbedding reads the quantized embedding from the 0x18 standalone key (ERF v2).
// Returns nil if no embedding is stored for this engram.
func (ps *PebbleStore) GetEmbedding(ctx context.Context, wsPrefix [8]byte, id ULID) ([]float32, error) {
	key := keys.EmbeddingKey(wsPrefix, [16]byte(id))
	val, err := Get(ps.db, key)
	if err != nil {
		return nil, fmt.Errorf("get embedding: %w", err)
	}
	if val == nil || len(val) < 8 {
		return nil, nil // no embedding stored
	}
	params := erf.DecodeQuantizeParams([8]byte(val[:8]))
	quantized := make([]int8, len(val)-8)
	for i := range quantized {
		quantized[i] = int8(val[8+i])
	}
	return erf.Dequantize(quantized, params), nil
}

// GetEmbeddings reads the quantized embeddings from the 0x18 standalone keys (ERF v2)
// for a batch of engrams in a single round-trip (via MultiGet), instead of one
// point-read per id. The returned slice is positionally aligned with ids: entry i
// is the dequantized vector for ids[i], or nil if no embedding is stored for that
// id. An unknown id is treated exactly like a missing embedding (nil, no error) --
// GetEmbedding's own convention -- never an error for a single absent id.
func (ps *PebbleStore) GetEmbeddings(ctx context.Context, wsPrefix [8]byte, ids []ULID) ([][]float32, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	keyList := make([][]byte, len(ids))
	for i, id := range ids {
		keyList[i] = keys.EmbeddingKey(wsPrefix, [16]byte(id))
	}
	vals, err := MultiGet(ps.db, keyList)
	if err != nil {
		return nil, fmt.Errorf("get embeddings: %w", err)
	}
	out := make([][]float32, len(ids))
	for i, val := range vals {
		if val == nil || len(val) < 8 {
			continue // no embedding stored
		}
		params := erf.DecodeQuantizeParams([8]byte(val[:8]))
		quantized := make([]int8, len(val)-8)
		for j := range quantized {
			quantized[j] = int8(val[8+j])
		}
		out[i] = erf.Dequantize(quantized, params)
	}
	return out, nil
}

// GetConfidence reads the confidence value from 0x02 metadata for an engram.
func (ps *PebbleStore) GetConfidence(ctx context.Context, wsPrefix [8]byte, id ULID) (float32, error) {
	key := keys.MetaKey(wsPrefix, [16]byte(id))
	val, err := Get(ps.db, key)
	if err != nil {
		return 0.0, fmt.Errorf("get metadata: %w", err)
	}
	if val == nil {
		return 0.0, fmt.Errorf("metadata %w", ErrNotFound)
	}

	// Decode metadata to extract confidence
	erfMeta, err := erf.DecodeMeta(val)
	if err != nil {
		return 0.0, fmt.Errorf("decode metadata: %w", err)
	}

	return erfMeta.Confidence, nil
}

// UpdateConfidence updates the confidence in 0x02 metadata (and 0x01 full engram).
// UpdateConfidence performs an ABSOLUTE set of an engram's confidence (unlike the
// delta-based UpdateConfidenceWithContradiction). It is a read-modify-write over
// the 0x01/0x02 keys and therefore races a concurrent DeleteEngram exactly like
// the delta primitive: a delete committing between this method's GetEngram read
// and its batch.Commit would be undone by the batch.Set(0x01|0x02), resurrecting
// the deleted engram's payload/meta keys without its 0x0B state index (the #594 /
// #626 resurrection class). The per-engram stripe lock (casLocks.For(id) — the
// SAME striped mutex CompareAndSet, DeleteEngram, and the delta primitive use)
// is held across the whole critical section, and the engram cache is dropped
// before the authoritative GetEngram read, so this path serializes with same-id
// delete/CAS and always reads committed Pebble state. Mirrors the locking shape
// of UpdateConfidenceWithContradiction above; only the set semantics differ.
func (ps *PebbleStore) UpdateConfidence(ctx context.Context, wsPrefix [8]byte, id ULID, confidence float32) error {
	mu := ps.casLocks.For(id[:])
	mu.Lock()
	// Drop any stale cache entry left by a racing DeleteEngram between its
	// batch.Commit and its post-commit cache.Delete, so the GetEngram below
	// reads authoritative Pebble state (see UpdateConfidenceWithContradiction).
	ps.cache.Delete(wsPrefix, id)

	// Read current engram, then clone: the stripe lock serialises this against
	// other WRITERS, but recall's readers do not take casLocks, so mutating the
	// pointer GetEngram re-cached would race them (#858, STO-20).
	eng, err := ps.GetEngram(ctx, wsPrefix, id)
	if err != nil {
		mu.Unlock()
		return err
	}
	eng = eng.Clone()

	// Update confidence
	eng.Confidence = confidence
	eng.UpdatedAt = time.Now()

	// Re-encode full engram
	erfEng := toERFEngram(eng)
	erfBytes, err := erf.Encode(erfEng)
	if err != nil {
		mu.Unlock()
		return fmt.Errorf("encode engram: %w", err)
	}

	// Write both keys
	batch := ps.db.NewBatch()
	defer batch.Close()

	engramKey := keys.EngramKey(wsPrefix, [16]byte(id))
	batch.Set(engramKey, erfBytes, nil)

	metaKey := keys.MetaKey(wsPrefix, [16]byte(id))
	metaSlice505 := erfBytes
	if len(metaSlice505) > erf.MetaKeySize {
		metaSlice505 = metaSlice505[:erf.MetaKeySize]
	}
	batch.Set(metaKey, metaSlice505, nil)

	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		mu.Unlock()
		return fmt.Errorf("commit batch: %w", err)
	}
	// Cache mutation under the stripe lock (see UpdateConfidenceWithContradiction):
	// otherwise a racing DeleteEngram's post-commit cache.Delete can land before
	// this cache.Set, re-caching an engram Pebble has already deleted.
	ps.recacheCommitted(ctx, wsPrefix, id)
	// Invalidate metadata cache — cached metadata is stale.
	ps.metaCache.Remove([16]byte(id))
	// Replicated under the stripe so the replication log sees same-engram
	// batches in commit order (TestReplication_SameEngramBatchesShipInCommitOrder).
	testCommittedPoint("UpdateConfidence", wsPrefix, id)
	ps.replicateBatch(batch)
	mu.Unlock()

	return nil
}

// TouchAccess bumps AccessCount (+1) and LastAccess (=now) for an engram,
// leaving every other metadata field untouched. It is the single reinforcement
// primitive for #682: RecordAccess, the content-hash dedup "reinforce" path,
// and the Read/feedback wiring all funnel through this method instead of doing
// their own unlocked GetEngram→UpdateMetadata round trip.
//
// Locking mirrors UpdateConfidence exactly (engram.go:799): the per-engram
// stripe lock (casLocks.For(id) — the SAME striped mutex CompareAndSet,
// DeleteEngram, and UpdateConfidence use) is held across the whole read-then-
// write, and the committed record is read straight from Pebble under it
// (patchMetaLocked), so this serializes with a same-id CompareAndSet/DeleteEngram
// instead of racing it (STO-2). All other fields (State, Confidence, Relevance,
// Stability, UpdatedAt) are read fresh under the lock and written back
// unchanged, so the 0x0B state index stays consistent with
// whatever state a concurrent CAS just committed (STO-3) — TouchAccess never
// has a stale view of State to accidentally index against.
//
// Trust, Confidence, and Importance are never part of the write: reinforcement
// moves only AccessCount/LastAccess, by construction — access frequency is not
// evidence of correctness (COG-10: co-activation never updates confidence) and
// not evidence of priority (COG-10 amendment: access never moves importance).
// NOTE: Stability deliberately passes through unchanged. An earlier draft added
// an inverse-retrieval-strength Stability gain here; it was deferred because
// Stability feeds the weighted_sum/RRF DecayFactor score component, so a
// write-on-read would silently change recall results in those modes. Any
// future reinforcement write here must be designed against all three scoring
// modes (ACT-R, weighted_sum, RRF) first.
func (ps *PebbleStore) TouchAccess(ctx context.Context, wsPrefix [8]byte, id ULID) error {
	mu := ps.casLocks.For(id[:])
	mu.Lock()
	defer mu.Unlock()

	// Field-scoped: only AccessCount and LastAccess move; every other field
	// is whatever the committed record holds under this lock (patchMetaLocked
	// reads Pebble directly, so no cache entry is consulted).
	return ps.patchMetaLocked(ctx, wsPrefix, id, func(m *EngramMeta) {
		m.AccessCount++
		m.LastAccess = time.Now()
	})
}

// UpdateConfidenceWithContradiction atomically applies a confidence delta and,
// when hasContra, writes the 0x0A contradiction marker for the (id, other) pair
// in a single Pebble batch — no partial-failure window between the confidence
// write and the marker. Mirrors UpdateConfidence (0x01+0x02 via erf.Encode) and
// FlagContradiction (canonical-ordered 0x0A pair), composed.
//
// Delta-based (closes #559's lost-update race): the read+add+clamp happens
// INSIDE the locked section, not in the caller. The per-engram stripe lock
// (casLocks.For(id)) is acquired before the GetEngram read and held across
// batch.Commit — the same shape as PebbleStore.CompareAndSet (lease.go:157) and
// DeleteEngram. So N concurrent +delta calls on the same id serialize: each
// observes the prior writer's committed state and accumulates, instead of all
// reading the same pre-write value and overwriting each other. The method
// returns (prior, newConf) so the engine can audit without a second unlocked
// read that would re-open the race.
//
// Two failure classes the lock defends against:
//
//   - Lost update (#559): concurrent callers race the RMW. With the read inside
//     the lock, each +delta call sees its predecessor's commit and adds to it.
//   - Resurrection (#594 class): a racing DeleteEngram can commit between this
//     function's GetEngram read and its batch.Commit, after which the
//     batch.Set(0x01|0x02) + Commit resurrects the deleted engram's keys.
//
// Under the lock the function serializes with same-id CAS and delete paths.
// Post-commit cleanup (replicateBatch, cache, metaCache) runs unlocked to keep
// the stripe free during O(n) work — same shape as DeleteEngram.
//
// Cache invalidation before the read: DeleteEngram populates the engram cache
// during its own locked GetEngram read and only invalidates it AFTER mu.Unlock
// (post-commit). Without dropping the cache here, a racing DeleteEngram that
// committed-then-unlocked (but has not yet reached its post-commit cache.Delete)
// would leave this function's GetEngram reading a stale cached entry — which
// then gets written back via batch.Set(0x01|0x02), resurrecting the deleted
// engram. Dropping the cache under the lock forces a fresh Pebble read that
// observes the delete's committed state. Mirrors the authoritative-read-under-
// lock expectation without altering DeleteEngram's post-commit cleanup order.
//
// The caller is responsible for rejecting NaN/Inf deltas before invoking; this
// method assumes delta is finite.
func (ps *PebbleStore) UpdateConfidenceWithContradiction(ctx context.Context, wsPrefix [8]byte, id ULID, delta float32, other ULID, hasContra bool) (prior, newConf float32, err error) {
	mu := ps.casLocks.For(id[:])
	mu.Lock()
	// Drop any stale cache entry left by a racing DeleteEngram between its
	// batch.Commit and its post-commit cache.Delete, so the GetEngram below
	// reads authoritative Pebble state.
	ps.cache.Delete(wsPrefix, id)

	eng, err := ps.GetEngram(ctx, wsPrefix, id)
	if err != nil {
		mu.Unlock()
		return 0, 0, err
	}
	// Clone before mutating: recall's readers do not take casLocks, so the
	// stripe lock does not make an in-place write to the cached struct safe
	// (#858, STO-20).
	eng = eng.Clone()
	// Read+add+clamp UNDER the stripe lock — the lost-update fix (#559). The
	// engine-side read that used to live in Engine.AdjustConfidence is gone;
	// the prior value returned below comes from this locked read.
	prior = eng.Confidence
	newConf = prior + delta
	if newConf < 0 {
		newConf = 0
	} else if newConf > 1 {
		newConf = 1
	}
	eng.Confidence = newConf
	eng.UpdatedAt = time.Now()

	erfEng := toERFEngram(eng)
	erfBytes, err := erf.Encode(erfEng)
	if err != nil {
		mu.Unlock()
		return 0, 0, fmt.Errorf("encode engram: %w", err)
	}

	batch := ps.db.NewBatch()
	defer batch.Close()

	id16 := [16]byte(id)
	batch.Set(keys.EngramKey(wsPrefix, id16), erfBytes, nil)
	metaSlice := erfBytes
	if len(metaSlice) > erf.MetaKeySize {
		metaSlice = metaSlice[:erf.MetaKeySize]
	}
	batch.Set(keys.MetaKey(wsPrefix, id16), metaSlice, nil)

	if hasContra {
		aBytes := [16]byte(id)
		bBytes := [16]byte(other)
		if CompareULIDs(id, other) > 0 {
			aBytes, bBytes = bBytes, aBytes
		}
		// Same encoding and carry-forward as FlagContradiction. This site used
		// to write bare 16-byte legacy values and OVERWRITE unconditionally, so
		// a pair flagged through the confidence path reported detection time
		// "unknown" forever, and a marker that already carried a stamp had it
		// erased on the next confidence adjustment — violating the "moment it
		// FIRST became known" invariant (adversarial review of #754, finding 6).
		//
		// FAILS OPEN ON THE MARKER ONLY (#804), the opposite call from
		// FlagContradiction and for a reason specific to this site: the
		// confidence delta is the caller's request and is already computed;
		// refusing the whole batch because the 0x0A stamp was unreadable would
		// drop a write that has nothing to do with the faulting key. But a
		// stamp that could not be read must never be REPLACED with `now` —
		// that is the plausible-wrong-value failure. So the confidence keys are
		// written and the marker rewrite is skipped, leaving whatever is on
		// disk intact.
		//
		// A pair whose marker read fails and whose marker does not yet exist
		// therefore goes unflagged this time; the contradiction detector
		// re-observes and FlagContradiction writes it. A missed marker is
		// recoverable; a restamped one is not.
		detectedAt := time.Now()
		contraKey := keys.ContradictionKey(wsPrefix, 0, 0, aBytes)
		prior, exists, rerr := ps.readContradictionMarker(contraKey)
		if rerr != nil {
			slog.Warn("storage: contradiction marker read failed; leaving the existing 0x0A marker untouched rather than restamping it",
				"engram", id.String(), "other", other.String(),
				"vault_prefix", fmt.Sprintf("%x", wsPrefix), "err", rerr)
		} else {
			if exists {
				// Carry the prior stamp forward verbatim — including a zero one
				// from a legacy marker (re-stamping invents a wrong time).
				detectedAt = prior
			}
			batch.Set(contraKey, encodeContradictionValue(bBytes, detectedAt), nil)
			batch.Set(keys.ContradictionKey(wsPrefix, 0, 0, bBytes), encodeContradictionValue(aBytes, detectedAt), nil)
		}
	}

	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		mu.Unlock()
		return 0, 0, fmt.Errorf("commit batch: %w", err)
	}
	// Cache mutation under the stripe lock (was post-Unlock): otherwise a
	// racing DeleteEngram's post-commit cache.Delete can land before this
	// cache.Set, which then re-caches an engram Pebble has already deleted
	// -- resurrecting it under a post-Wait read (caught on CI). Inside the
	// critical section the cache mutation is atomic with the commit;
	// DeleteEngram's cache.Delete always runs after we release.
	// replicateBatch stays post-commit (no local-cache effect).
	ps.recacheCommitted(ctx, wsPrefix, id)
	ps.metaCache.Remove(id16)
	ps.replicateBatch(batch) // under the stripe: commit order == log order
	mu.Unlock()

	return prior, newConf, nil
}

// toERFEngram converts storage.Engram to erf.Engram.
func toERFEngram(eng *Engram) *erf.Engram {
	erfAssocs := make([]erf.Association, len(eng.Associations))
	for i, a := range eng.Associations {
		erfAssocs[i] = erf.Association{
			TargetID:      [16]byte(a.TargetID),
			RelType:       uint16(a.RelType),
			Weight:        a.Weight,
			Confidence:    a.Confidence,
			CreatedAt:     a.CreatedAt,
			LastActivated: a.LastActivated,
		}
	}

	return &erf.Engram{
		ID:             [16]byte(eng.ID),
		CreatedAt:      eng.CreatedAt,
		UpdatedAt:      eng.UpdatedAt,
		LastAccess:     eng.LastAccess,
		Confidence:     eng.Confidence,
		Relevance:      eng.Relevance,
		Stability:      eng.Stability,
		AccessCount:    eng.AccessCount,
		State:          uint8(eng.State),
		EmbedDim:       uint8(eng.EmbedDim),
		Concept:        eng.Concept,
		CreatedBy:      eng.CreatedBy,
		Content:        eng.Content,
		Tags:           eng.Tags,
		Associations:   erfAssocs,
		Embedding:      eng.Embedding,
		Summary:        eng.Summary,
		KeyPoints:      eng.KeyPoints,
		MemoryType:     uint8(eng.MemoryType),
		TypeLabel:      eng.TypeLabel,
		Classification: eng.Classification,
		Trust:          uint8(eng.Trust),
		ValidFrom:      eng.ValidFrom,
		ValidUntil:     eng.ValidUntil,
		Importance:     eng.Importance,
	}
}

// fromERFEngram converts erf.Engram back to storage.Engram.
func fromERFEngram(e *erf.Engram) *Engram {
	assocs := make([]Association, len(e.Associations))
	for i, a := range e.Associations {
		assocs[i] = Association{
			TargetID:      ULID(a.TargetID),
			RelType:       RelType(a.RelType),
			Weight:        a.Weight,
			Confidence:    a.Confidence,
			CreatedAt:     a.CreatedAt,
			LastActivated: a.LastActivated,
		}
	}

	return &Engram{
		ID:             ULID(e.ID),
		CreatedAt:      e.CreatedAt,
		UpdatedAt:      e.UpdatedAt,
		LastAccess:     e.LastAccess,
		Confidence:     e.Confidence,
		Relevance:      e.Relevance,
		Stability:      e.Stability,
		AccessCount:    e.AccessCount,
		State:          LifecycleState(e.State),
		EmbedDim:       EmbedDimension(e.EmbedDim),
		Concept:        e.Concept,
		CreatedBy:      e.CreatedBy,
		Content:        e.Content,
		Tags:           e.Tags,
		Associations:   assocs,
		Embedding:      e.Embedding,
		Summary:        e.Summary,
		KeyPoints:      e.KeyPoints,
		MemoryType:     MemoryType(e.MemoryType),
		TypeLabel:      e.TypeLabel,
		Classification: e.Classification,
		Trust:          TrustLevel(e.Trust),
		ValidFrom:      e.ValidFrom,
		ValidUntil:     e.ValidUntil,
		Importance:     e.Importance,
	}
}

// ScanEngrams iterates over all engrams in the given vault workspace, calling fn for each.
// Iteration stops early if fn returns a non-nil error.
// For ERF v2 records, populates Embedding from the parallel 0x18 key space using a forward-seek join.
// Corrupt ERF records are skipped with a warning log.
func (ps *PebbleStore) ScanEngrams(ctx context.Context, ws [8]byte, fn func(*Engram) error) error {
	scan, err := ps.NewEngramScan(ctx, ws)
	if err != nil {
		return err
	}
	defer scan.Close()

	scan.embeddings.First()
	if err := scan.embeddings.Error(); err != nil {
		return err
	}
	return scan.forEachRecord(func(id ULID, raw []byte) error {
		record, err := erf.Decode(raw)
		if err != nil {
			scan.warnCorrupt(id, err)
			return nil
		}
		vector, err := scan.advanceEmbedding(id)
		if err != nil {
			return err
		}
		return fn(fromScannedEngram(record, vector))
	})
}

// ScanEngramsByState scans the 0x0B state secondary index for all engrams in
// vault ws currently in the given lifecycle state, calling fn with each ID.
// Index-only: no engram records are read.
func (ps *PebbleStore) ScanEngramsByState(ctx context.Context, ws [8]byte, state LifecycleState, fn func(id ULID) error) error {
	return scanStateIndex(ctx, ps.pebbleReader(ctx), ws, state, func(id ULID, _ []byte) error {
		return fn(id)
	})
}

func scanStateIndex(ctx context.Context, reader pebble.Reader, ws [8]byte, state LifecycleState, visit func(ULID, []byte) error) error {
	prefix := keys.StateIndexKey(ws, uint8(state), ULID{})[:10]
	iter, err := reader.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: keys.PrefixUpperBound(prefix)})
	if err != nil {
		return fmt.Errorf("scan engrams by state: %w", err)
	}
	defer iter.Close()
	for valid := iter.First(); valid; valid = iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := iter.Key()
		if len(key) != len(prefix)+len(ULID{}) {
			continue
		}
		if err := visit(ULID(key[len(prefix):]), iter.Value()); err != nil {
			return err
		}
	}
	return iter.Error()
}
