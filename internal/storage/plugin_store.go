package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

type PendingRange struct {
	Workspace    [8]byte
	IDs          []ULID
	Exclude      uint16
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
		Exclude: exclude,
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
				Exclude: exclude,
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
// given digest flag bit set. Global-only flags scan the 0x11 DigestFlags key
// space directly; masks that include vault-scoped enrichment bits scan the
// 0x01 Engram key space and merge per-vault 0x32 state with 0x11.
func (ps *PebbleStore) CountWithFlag(ctx context.Context, flag uint16) (int64, error) {
	if flag&digestVaultScopedMask != 0 {
		iter, err := PrefixIterator(ps.db, []byte{prefix.Engram})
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
			if len(key) != 25 {
				continue
			}
			flags, _, err := ps.getDigestStateRaw([8]byte(key[1:9]), [16]byte(key[9:]))
			if errors.Is(err, pebble.ErrNotFound) {
				continue
			}
			if err != nil {
				return 0, fmt.Errorf("count with flag: read flags: %w", err)
			}
			if flags&flag != 0 {
				count++
			}
		}
		return count, errors.Join(iter.Error(), ctx.Err())
	}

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
		flags, _, err := ps.getDigestStateRaw(wsPrefix, [16]byte(key[9:]))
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

// SetDigestFlag sets digest flag bits on an engram, writing vault-scoped
// enrichment stage bits to 0x32 and non-enrichment bits to 0x11.
func (ps *PebbleStore) SetDigestFlag(ctx context.Context, ws [8]byte, id ULID, flag uint16) error {
	unlock := ps.LockEngram(id)
	defer unlock()
	return ps.SetDigestFlagLocked(ctx, ws, id, flag)
}

func (ps *PebbleStore) SetDigestFlagLocked(ctx context.Context, ws [8]byte, id ULID, flag uint16) error {
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := ps.queueDigestFlags(batch, ws, id, flag); err != nil {
		return err
	}
	if batch.Count() == 0 {
		return nil
	}
	testRMWPoint("SetDigestFlag", ws, id)
	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("SetDigestFlag: commit: %w", err)
	}
	testCommittedPoint("SetDigestFlag", ws, id)
	ps.replicateBatch(batch)
	return nil
}

func (ps *PebbleStore) queueDigestFlags(batch *pebble.Batch, ws [8]byte, id ULID, flag uint16) error {
	stageBits := flag & digestVaultScopedMask
	globalBits := flag &^ digestVaultScopedMask

	var stageDirty, globalDirty bool
	var nextVault, nextGlobal []byte

	if stageBits != 0 {
		vKey := keys.EnrichmentStageRevKey(ws, [16]byte(id))
		existingVault, err := ps.pointGet(vKey)
		if err != nil {
			return fmt.Errorf("SetDigestFlag: read current stage state: %w", err)
		}
		var curFlags uint16
		var revs DigestStageRevs
		if existingVault != nil {
			curFlags, revs = decodeVaultDigestState(existingVault)
		} else {
			legacy, err := ps.pointGet(keys.DigestFlagsKey(id))
			if err != nil {
				return fmt.Errorf("SetDigestFlag: read legacy flags: %w", err)
			}
			if legacy != nil {
				lFlags, lRevs := decodeDigestState(legacy)
				curFlags = lFlags & digestVaultScopedMask
				revs = lRevs
			}
		}
		nextFlags := curFlags | stageBits
		if stageBits&digestEntitiesFlag != 0 && revs.Entities == 0 {
			revs.Entities = 1
		}
		if stageBits&digestRelationshipsFlag != 0 && revs.Relationships == 0 {
			revs.Relationships = 1
		}
		if stageBits&digestClassifiedFlag != 0 && revs.Classification == 0 {
			revs.Classification = 1
		}
		if stageBits&digestSummarizedFlag != 0 && revs.Summary == 0 {
			revs.Summary = 1
		}
		nextVault = encodeVaultDigestState(nextFlags, revs)
		if !bytes.Equal(existingVault, nextVault) {
			stageDirty = true
		}
	}

	if globalBits != 0 {
		gKey := keys.DigestFlagsKey(id)
		previous, err := ps.pointGet(gKey)
		if err != nil {
			return fmt.Errorf("SetDigestFlag: read current flags: %w", err)
		}
		prevFlags := decodeDigestFlags(previous)
		nextFlags := prevFlags | globalBits
		nextGlobal = encodeDigestFlags(nextFlags)
		if !bytes.Equal(previous, nextGlobal) {
			globalDirty = true
		}
	}

	if stageDirty {
		if err := batch.Set(keys.EnrichmentStageRevKey(ws, [16]byte(id)), nextVault, nil); err != nil {
			return err
		}
	}
	if globalDirty {
		if err := batch.Set(keys.DigestFlagsKey(id), nextGlobal, nil); err != nil {
			return err
		}
	}
	return nil
}

// GetDigestFlags returns the current vault-scoped digest flags for an engram.
func (ps *PebbleStore) GetDigestFlags(ctx context.Context, ws [8]byte, id ULID) (uint16, error) {
	flags, _, err := ps.getDigestStateRaw(ws, [16]byte(id))
	return flags, err
}

func (ps *PebbleStore) GetDigestState(ctx context.Context, ws [8]byte, id ULID) (uint16, DigestStageRevs, error) {
	return ps.getDigestStateRaw(ws, [16]byte(id))
}

func (ps *PebbleStore) getDigestStateRaw(ws [8]byte, id [16]byte) (uint16, DigestStageRevs, error) {
	vVal, err := ps.pointGet(keys.EnrichmentStageRevKey(ws, id))
	if err != nil {
		return 0, DigestStageRevs{}, err
	}
	if vVal != nil {
		flags, revs := decodeVaultDigestState(vVal)
		gVal, gErr := ps.pointGet(keys.DigestFlagsKey(id))
		if gErr != nil {
			return 0, DigestStageRevs{}, gErr
		}
		if gVal != nil {
			flags |= decodeDigestFlags(gVal) &^ digestVaultScopedMask
		}
		return flags, revs, nil
	}

	gVal, gErr := ps.pointGet(keys.DigestFlagsKey(id))
	if gErr != nil {
		return 0, DigestStageRevs{}, gErr
	}
	if gVal == nil {
		return 0, DigestStageRevs{}, pebble.ErrNotFound
	}
	flags, revs := decodeDigestState(gVal)
	return flags, revs, nil
}

func (ps *PebbleStore) writeVaultDigestState(batch *pebble.Batch, ws [8]byte, id [16]byte, vaultFlags uint16, revs DigestStageRevs) error {
	return batch.Set(keys.EnrichmentStageRevKey(ws, id), encodeVaultDigestState(vaultFlags, revs), nil)
}

func (ps *PebbleStore) seedCopiedDigestState(ctx context.Context, batch *pebble.Batch, srcWS, dstWS [8]byte, id ULID) error {
	reader := ps.pebbleReader(ctx)
	existing, err := getFromReader(reader, keys.EnrichmentStageRevKey(srcWS, [16]byte(id)))
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		flags, revs := decodeVaultDigestState(existing)
		return batch.Set(keys.EnrichmentStageRevKey(dstWS, [16]byte(id)), encodeVaultDigestState(flags, revs), nil)
	}
	legacy, err := getFromReader(reader, keys.DigestFlagsKey([16]byte(id)))
	if err != nil || len(legacy) == 0 {
		return err
	}
	flags, revs := decodeDigestState(legacy)
	stageFlags := flags & digestVaultScopedMask
	if stageFlags == 0 && revs == (DigestStageRevs{}) {
		return nil
	}
	return batch.Set(keys.EnrichmentStageRevKey(dstWS, [16]byte(id)), encodeVaultDigestState(stageFlags, revs), nil)
}

const (
	legacyDigestEmbedFailed   uint16 = 0x80
	legacyDigestEnrichFailed  uint16 = 0x100
	digestEnrichFlag          uint16 = 0x04
	digestEntitiesFlag        uint16 = 0x08
	digestRelationshipsFlag   uint16 = 0x10
	digestEnrichmentStageMask uint16 = digestEntitiesFlag | digestRelationshipsFlag | digestClassifiedFlag | digestSummarizedFlag
	digestVaultScopedMask     uint16 = digestEnrichFlag | digestEnrichmentStageMask | legacyDigestEnrichFailed
	digestStateEncodedLen            = 2 + 4*8
)

type DigestStageRevs struct {
	Entities       uint64
	Relationships  uint64
	Classification uint64
	Summary        uint64
}

func encodeVaultDigestState(flags uint16, revs DigestStageRevs) []byte {
	flags &= digestVaultScopedMask
	buf := make([]byte, digestStateEncodedLen)
	buf[0] = byte(flags)
	buf[1] = byte(flags >> 8)
	binary.BigEndian.PutUint64(buf[2:10], revs.Entities)
	binary.BigEndian.PutUint64(buf[10:18], revs.Relationships)
	binary.BigEndian.PutUint64(buf[18:26], revs.Classification)
	binary.BigEndian.PutUint64(buf[26:34], revs.Summary)
	return buf
}

func decodeVaultDigestState(val []byte) (uint16, DigestStageRevs) {
	flags, revs := decodeDigestState(val)
	return flags & digestVaultScopedMask, revs
}

func decodeDigestState(val []byte) (uint16, DigestStageRevs) {
	flags := decodeDigestFlags(val)
	var revs DigestStageRevs
	if len(val) >= digestStateEncodedLen {
		revs.Entities = binary.BigEndian.Uint64(val[2:10])
		revs.Relationships = binary.BigEndian.Uint64(val[10:18])
		revs.Classification = binary.BigEndian.Uint64(val[18:26])
		revs.Summary = binary.BigEndian.Uint64(val[26:34])
	}
	if flags&digestEntitiesFlag != 0 && revs.Entities == 0 {
		revs.Entities = 1
	}
	if flags&digestRelationshipsFlag != 0 && revs.Relationships == 0 {
		revs.Relationships = 1
	}
	if flags&digestClassifiedFlag != 0 && revs.Classification == 0 {
		revs.Classification = 1
	}
	if flags&digestSummarizedFlag != 0 && revs.Summary == 0 {
		revs.Summary = 1
	}
	return flags, revs
}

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

func (ps *PebbleStore) UpdateEmbedding(ctx context.Context, ws [8]byte, id ULID, vec []float32) error {
	return ps.writeEmbedding(ctx, ws, id, vec, false)
}

func (ps *PebbleStore) UpdateExistingEmbedding(ctx context.Context, ws [8]byte, id ULID, vec []float32) error {
	return ps.writeEmbedding(ctx, ws, id, vec, true)
}

func (ps *PebbleStore) writeEmbedding(ctx context.Context, ws [8]byte, id ULID, vec []float32, requireRecord bool) error {
	if len(vec) == 0 {
		return errors.New("update embedding: empty vector")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ps.applyEmbedding(ws, id, vec, requireRecord); err != nil {
		return fmt.Errorf("update embedding: %w", err)
	}
	if err := ps.syncWAL(); err != nil {
		return fmt.Errorf("update embedding: sync: %w", err)
	}
	return nil
}

func (ps *PebbleStore) applyEmbedding(ws [8]byte, id ULID, vec []float32, requireRecord bool) error {
	dimension := ps.holdEmbeddingDim(ws)
	defer dimension.release()
	if err := dimension.check(len(vec)); err != nil {
		return err
	}
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(keys.EmbeddingKey(ws, id), erf.EncodeQuantizedEmbedding(vec), nil); err != nil {
		return err
	}

	unlock := ps.LockEngram(id)
	defer unlock()
	key := keys.EngramKey(ws, id)
	raw, err := ps.pointGet(key)
	if err != nil {
		return err
	}
	if raw == nil && requireRecord {
		return fmt.Errorf("engram %s: %w", id, ErrNotFound)
	}
	if raw != nil {
		if err := erf.CheckID(id, raw); err != nil {
			return err
		}
		if err := erf.CheckHeader(raw); err != nil {
			return err
		}
		if !erf.VerifyCRC32(raw) {
			return errors.New("invalid engram checksum")
		}
		if err := erf.PatchEmbedDim(raw, uint8(DimFromLen(len(vec)))); err != nil {
			return err
		}
		if err := batch.Set(key, raw, nil); err != nil {
			return err
		}
		if err := batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(raw), nil); err != nil {
			return err
		}
	}
	testRMWPoint("UpdateEmbedding", ws, id)
	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	testCommittedPoint("UpdateEmbedding", ws, id)
	ps.replicateBatch(batch)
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
		flags, _, err := it.ps.getDigestStateRaw([8]byte(key[1:9]), [16]byte(key[9:]))
		if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			it.iterErr = err
			return false
		}
		if flags&it.span.Exclude&^legacyDigestEnrichFailed != 0 {
			continue
		}
		data := it.iter.Value()
		if len(data) < erf.FixedOverhead || erf.CheckID([16]byte(key[9:]), data) != nil {
			continue
		}
		state := LifecycleState(data[erf.OffsetState])
		if state == StateSoftDeleted || state == StateArchived {
			continue
		}
		if it.span.Exclude&DigestEnrichFlag != 0 {
			if validUntil := erf.GetValidUntil(data); !validUntil.IsZero() && !validUntil.After(it.ps.now()) {
				continue
			}
		}
		ws := [8]byte(key[1:9])
		id := ULID([16]byte(key[9:]))
		failedEnrich := flags&it.span.Exclude&legacyDigestEnrichFailed != 0
		if failedEnrich || it.span.Exclude&(DigestEmbedFlag|DigestEnrichFlag) != 0 {
			hasFailure, err := it.hasAnyDigestFailure(ws, id)
			if err != nil {
				it.iterErr = err
				return false
			}
			if failedEnrich && !hasFailure {
				continue
			}
			if hasFailure {
				record, err := erf.Decode(data)
				if err != nil {
					continue
				}
				eng := fromERFEngram(record)
				failed, err := it.ps.FailedStagesForEngram(it.ctx, ws, eng)
				if err != nil {
					it.iterErr = err
					return false
				}
				if it.span.Exclude&DigestEmbedFlag != 0 && failed&DigestEmbedFlag != 0 {
					continue
				}
				if failedEnrich || it.span.Exclude&DigestEnrichFlag != 0 {
					remaining := MissingEnrichmentStagesForScan(eng, flags)
					effectiveFailed := failed
					if effectiveFailed&DigestEntitiesFlag != 0 && flags&DigestEntitiesFlag == 0 {
						effectiveFailed |= DigestRelationshipsFlag
					}
					if remaining != 0 && remaining&^effectiveFailed == 0 {
						continue
					}
				}
			}
		}
		return true
	}
	return false
}

func (it *PluginEngramIterator) hasAnyDigestFailure(ws [8]byte, id ULID) (bool, error) {
	pfx := keys.DigestFailureEngramPrefix(ws, [16]byte(id))
	iter, err := it.ps.db.NewIter(&pebble.IterOptions{
		LowerBound: pfx,
		UpperBound: keys.PrefixUpperBound(pfx),
	})
	if err != nil {
		return false, err
	}
	defer iter.Close()
	ok := iter.First()
	return ok, iter.Error()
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
		{Exclude: it.span.Exclude, lower: midpoint, upper: upper},
		{Exclude: it.span.Exclude, lower: lower, upper: midpoint},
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
