package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
)

type PendingRange struct {
	exclude      uint16
	lower, upper []byte
}

type PendingWork struct {
	Total  int64
	Ranges []PendingRange
}

func (ps *PebbleStore) PendingEngrams(ctx context.Context, exclude uint16, limit int) (PendingWork, error) {
	if limit <= 0 {
		return PendingWork{}, fmt.Errorf("invalid pending range limit %d", limit)
	}
	it := ps.ScanPending(ctx, PendingRange{
		exclude: exclude,
		lower:   []byte{prefix.Engram},
		upper:   []byte{prefix.Meta},
	})
	var work PendingWork
	var current *PendingRange
	for it.nextCandidate() {
		data := it.iter.Value()
		if erf.CheckHeader(data) != nil || !erf.VerifyCRC32(data) {
			continue
		}
		key := it.iter.Key()
		if work.Total%int64(limit) == 0 || !bytes.Equal(current.lower[:9], key[:9]) {
			work.Ranges = append(work.Ranges, PendingRange{
				exclude: exclude,
				lower:   bytes.Clone(key),
				upper:   make([]byte, len(key)+1),
			})
			current = &work.Ranges[len(work.Ranges)-1]
		}
		copy(current.upper, key)
		work.Total++
	}
	return work, it.Close()
}

// CountWithFlag returns the number of engrams across all vaults that have the
// given digest flag bit set. It scans the 0x11 DigestFlags key space directly
// (a global key space — no vault scope needed).
func (ps *PebbleStore) CountWithFlag(ctx context.Context, flag uint16) (int64, error) {
	iter, err := PrefixIterator(ps.db, []byte{prefix.DigestFlags})
	if err != nil {
		return 0, err
	}
	defer iter.Close()

	var count int64
	for valid := iter.First(); valid; valid = iter.Next() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		value, err := iter.ValueAndErr()
		if err != nil {
			return 0, err
		}
		if decodeDigestFlags(value)&flag != 0 {
			count++
		}
	}
	return count, errors.Join(iter.Error(), ctx.Err())
}

// CountEmbeddedInVault returns the number of engrams IN THE GIVEN VAULT that
// have the given digest flag bit set. Unlike CountWithFlag (which scans the
// global 0x11 DigestFlags keyspace directly — that keyspace is deliberately
// NOT vault-scoped, see docs/internals/keyspace-registry.md), this scans the
// vault's own 0x01 Engram keyspace for its member IDs and looks up each one's
// digest flags individually, so it costs O(engrams in this vault) rather than
// O(all engrams in the store). Mirrors countEngramsForVault's bound
// construction so the numerator and denominator of an embedding-coverage
// ratio agree on which rows are "in the vault" (#802).
func (ps *PebbleStore) CountEmbeddedInVault(ctx context.Context, wsPrefix [8]byte, flag uint16) (int64, error) {
	iter, err := PrefixIterator(ps.db, keys.EngramKey(wsPrefix, ULID{})[:9])
	if err != nil {
		return 0, err
	}
	defer iter.Close()

	var count int64
	for valid := iter.First(); valid; valid = iter.Next() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		key := iter.Key()
		if len(key) < 25 {
			continue
		}
		flags, err := ps.getDigestFlagsRaw([16]byte(key[9:]))
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("count embedded in vault: read flags: %w", err)
		}
		if flags&flag != 0 {
			count++
		}
	}
	if err := iter.Error(); err != nil {
		return 0, fmt.Errorf("count embedded in vault scan: %w", err)
	}
	return count, ctx.Err()
}

func (ps *PebbleStore) ScanPending(ctx context.Context, span PendingRange) *PluginEngramIterator {
	iter, err := ps.db.NewIter(&pebble.IterOptions{
		LowerBound: span.lower,
		UpperBound: span.upper,
	})
	return &PluginEngramIterator{ctx: ctx, ps: ps, iter: iter, iterErr: err, span: span}
}

// SetDigestFlag sets a digest flag bit on an engram's digest flags record.
func (ps *PebbleStore) SetDigestFlag(ctx context.Context, id ULID, flag uint16) error {
	unlock := ps.LockEngram(id)
	defer unlock()

	key := keys.DigestFlagsKey(id)
	previous, err := ps.pointGet(key)
	if err != nil {
		return fmt.Errorf("SetDigestFlag: read current flags: %w", err)
	}
	next := encodeDigestFlags(decodeDigestFlags(previous) | flag)
	if bytes.Equal(previous, next) {
		return nil
	}
	testRMWPoint("SetDigestFlag", [8]byte{}, id)
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(key, next, nil); err != nil {
		return err
	}
	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("SetDigestFlag: commit: %w", err)
	}
	testCommittedPoint("SetDigestFlag", [8]byte{}, id)
	ps.replicateBatch(batch)
	return nil
}

// GetDigestFlags returns the current digest flags for an engram.
func (ps *PebbleStore) GetDigestFlags(ctx context.Context, id ULID) (uint16, error) {
	return ps.getDigestFlagsRaw([16]byte(id))
}

func (ps *PebbleStore) getDigestFlagsRaw(id [16]byte) (uint16, error) {
	key := keys.DigestFlagsKey(id)
	val, closer, err := ps.db.Get(key)
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	return decodeDigestFlags(val), nil
}

// decodeDigestFlags decodes a raw DigestFlagsKey value into the 16-bit flags
// space. Tolerant of the legacy 1-byte encoding (#605): before the bit split,
// DigestEmbedFailed and DigestEnrichFailed were literally the same bit
// (0x80), so a legacy record carrying that bit cannot say which stage failed.
// Rather than rewrite every existing record (a repair-pass migration), reads
// reinterpret a legacy 0x80 as BOTH failure bits set — the same outcome the
// old aliasing already produced (skipped by both the embed and enrich
// retroactive passes), so no previously-flagged engram becomes newly stuck or
// newly eligible on upgrade. Only NEW failures, recorded after this fix, are
// distinguished. Any write through SetDigestFlag re-encodes as 2 bytes, so a
// legacy record widens the first time it is touched.
// legacyDigestEmbedFailed and legacyDigestEnrichFailed mirror
// plugin.DigestEmbedFailed / plugin.DigestEnrichFailed. Duplicated here
// (rather than imported) because internal/storage cannot depend on
// internal/plugin (plugin already depends on storage) — internal/storage's
// own embed_migration.go and entity.go carry the same kind of local mirror
// for the same reason.
const (
	legacyDigestEmbedFailed  uint16 = 0x80
	legacyDigestEnrichFailed uint16 = 0x100
)

func decodeDigestFlags(val []byte) uint16 {
	switch len(val) {
	case 0:
		return 0
	case 1:
		raw := uint16(val[0])
		if raw&legacyDigestEmbedFailed != 0 {
			raw |= legacyDigestEmbedFailed | legacyDigestEnrichFailed
		}
		return raw
	default:
		return uint16(val[0]) | uint16(val[1])<<8
	}
}

// encodeDigestFlags encodes the 16-bit flags space as the 2-byte
// DigestFlagsKey value (low byte, then high byte).
func encodeDigestFlags(flags uint16) []byte {
	return []byte{byte(flags), byte(flags >> 8)}
}

// UpdateEmbedding stores an embedding vector for an engram.
// For ERF v2, only the 0x18 embedding key is written; the full engram is not re-encoded.
// It also patches EmbedDim in the ERF record so the UI reflects embedding status.
func (ps *PebbleStore) UpdateEmbedding(ctx context.Context, wsPrefix [8]byte, id ULID, vec []float32) error {
	params, quantized := erf.Quantize(vec)
	paramsBuf := erf.EncodeQuantizeParams(params)
	embedBytes := make([]byte, 8+len(quantized))
	copy(embedBytes[:8], paramsBuf[:])
	for i, v := range quantized {
		embedBytes[8+i] = byte(v)
	}

	// Stripe lock across the 0x01 read-patch-commit below: unlocked, the
	// EmbedDim patch wrote back a record read before a concurrent forget (or
	// any other writer) committed, reverting it
	// (TestUpdateEmbedding_ConcurrentForgetStaysForgotten).
	//
	// The lock covers the read, the patch and the memtable apply ONLY. The
	// write's durability is unchanged — it is Sync, and this method does not
	// return until the WAL holding it is synced — but the fsync runs after
	// the lock is released (commit NoSync under the lock, then LogData(Sync),
	// which syncs the WAL up to and including this batch). Holding a stripe
	// across an fsync serialised every writer that hashed to the stripe
	// (stripes are shared with other engrams and recall-label keys): with 4
	// of 16 mixed writers embedding on 64 memories the other writers fell
	// from 51.5k to 5.1k ops/s and their p99 rose from 0.2 ms to 34 ms.
	unlock := ps.LockEngram(id)
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()

	batch := ps.db.NewBatch()
	defer batch.Close()

	// Write the quantized embedding vector.
	batch.Set(keys.EmbeddingKey(wsPrefix, [16]byte(id)), embedBytes, nil)

	// Patch EmbedDim in the ERF record so the UI reflects embedding status.
	// EmbedDim lives at byte offset erf.OffsetEmbedDim (67) from the record start.
	// PatchEmbedDim also recomputes the CRC32 trailer so the record stays valid.
	dim := DimFromLen(len(vec))
	if dim != types.EmbedNone {
		erfKey := keys.EngramKey(wsPrefix, [16]byte(id))
		val, closer, err := ps.db.Get(erfKey)
		if err == nil {
			buf := make([]byte, len(val))
			copy(buf, val)
			closer.Close()

			if patchErr := erf.PatchEmbedDim(buf, uint8(dim)); patchErr != nil {
				slog.Warn("UpdateEmbedding: failed to patch EmbedDim in ERF record",
					"id", id,
					"err", patchErr,
				)
			} else {
				batch.Set(erfKey, buf, nil)
				// Also update the 0x02 meta key so GetMetadata sees the new EmbedDim.
				metaKey := keys.MetaKey(wsPrefix, [16]byte(id))
				batch.Set(metaKey, erf.MetaKeySlice(buf), nil)
				// Invalidate both caches so the next read re-fetches from Pebble.
				ps.cache.Delete(wsPrefix, id)
				ps.metaCache.Remove([16]byte(id))
			}
		}
		// If the ERF record doesn't exist (race), skip — WriteEngram will set it.
	}

	testRMWPoint("UpdateEmbedding", wsPrefix, id)
	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("update embedding: commit: %w", err)
	}
	// Replicate BEFORE releasing the stripe: the replication log must see
	// same-engram batches in commit order, or a forget committing in the gap
	// ships first and a follower applies this older record on top of it
	// (TestReplication_SameEngramBatchesShipInCommitOrder).
	testCommittedPoint("UpdateEmbedding", wsPrefix, id)
	ps.replicateBatch(batch)
	locked = false
	unlock()
	// Make the commit durable before returning, as the Sync commit did. A
	// failure here is returned; the batch is applied and already shipped.
	if err := ps.syncWAL(); err != nil {
		return fmt.Errorf("update embedding: sync: %w", err)
	}
	return nil
}

func (ps *PebbleStore) RequireEngram(ws [8]byte, id ULID) error {
	_, closer, err := ps.db.Get(keys.EngramKey(ws, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return fmt.Errorf("engram %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("check engram %s: %w", id, err)
	}
	return closer.Close()
}

// PluginEngramIterator is a forward-only iterator over engrams missing a digest flag.
// It implements plugin.EngramIterator.
type PluginEngramIterator struct {
	ctx       context.Context
	ps        *PebbleStore
	iter      *pebble.Iterator
	iterErr   error
	span      PendingRange
	started   bool
	current   *Engram
	currentWS [8]byte
}

func (it *PluginEngramIterator) nextCandidate() bool {
	for it.iterErr == nil {
		if err := it.ctx.Err(); err != nil {
			it.iterErr = err
			return false
		}
		var valid bool
		if it.started {
			valid = it.iter.Next()
		} else {
			valid = it.iter.First()
			it.started = true
		}
		if !valid {
			return false
		}
		key := it.iter.Key()
		if len(key) != 25 {
			continue
		}
		flags, err := it.ps.getDigestFlagsRaw([16]byte(key[9:]))
		if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			it.iterErr = err
			return false
		}
		if flags&it.span.exclude != 0 {
			continue
		}
		data := it.iter.Value()
		if len(data) < erf.FixedOverhead {
			continue
		}
		state := LifecycleState(data[erf.OffsetState])
		if state != StateSoftDeleted && state != StateArchived {
			return true
		}
	}
	return false
}

func (it *PluginEngramIterator) Next() bool {
	it.current = nil
	for it.nextCandidate() {
		record, err := erf.Decode(it.iter.Value())
		if err != nil {
			continue
		}
		it.current = fromERFEngram(record)
		it.currentWS = [8]byte(it.iter.Key()[1:9])
		return true
	}
	return false
}

func (it *PluginEngramIterator) SplitRemainder() []PendingRange {
	if it.current == nil {
		return nil
	}
	lower := append(bytes.Clone(it.iter.Key()), 0)
	upper := it.span.upper
	if bytes.Compare(lower, upper) >= 0 {
		return nil
	}
	sum := new(big.Int).Add(new(big.Int).SetBytes(lower), new(big.Int).SetBytes(upper))
	midpoint := sum.Rsh(sum, 1).Bytes()
	return []PendingRange{
		{exclude: it.span.exclude, lower: midpoint, upper: upper},
		{exclude: it.span.exclude, lower: lower, upper: midpoint},
	}
}

// Engram returns the current engram. Only valid after Next() returns true.
func (it *PluginEngramIterator) Engram() *Engram {
	return it.current
}

// CurrentWS returns the vault workspace prefix of the current engram.
func (it *PluginEngramIterator) CurrentWS() [8]byte {
	return it.currentWS
}

// Close releases the underlying Pebble iterator.
func (it *PluginEngramIterator) Close() error {
	if it.iter == nil {
		return it.iterErr
	}
	return errors.Join(it.iterErr, it.iter.Close())
}
