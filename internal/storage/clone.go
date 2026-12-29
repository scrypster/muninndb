package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
)

var vaultScopedSwapPrefixes = []byte{
	prefix.AssocFwd, prefix.AssocRev, prefix.FTSPosting, prefix.Trigram, prefix.FTSStats, prefix.TermStats,
	prefix.Contradiction, prefix.StateIndex, prefix.TagIndex, prefix.CreatorIndex,
	prefix.RelevanceBucket, prefix.AssocWeightIndex, prefix.VaultCount, prefix.Provenance,
	prefix.BucketMigration, prefix.Episode, prefix.Ordinal, prefix.ContentHash, prefix.RawTagRange, prefix.UpsertKey,
}

const (
	bulkBatchSize  = 512
	bulkBatchBytes = 8 << 20
)

type copySource interface {
	forEachRecord(func(ULID, []byte) error) error
	advanceEmbedding(ULID) ([]byte, error)
}

type vaultCopy struct {
	resetAt        time.Time
	source, target [8]byte
	merge          bool
	fromArchive    bool
	skipped        map[ULID]bool
	width          int
	model          []byte
	active         []byte
	sourceReader   pebble.Reader
	archiveCallers map[ULID]bool
}

func (ps *PebbleStore) CloneVaultData(ctx context.Context, source, target [8]byte, onCopy func(int64)) (int64, error) {
	return ps.copyVault(ctx, vaultCopy{source: source, target: target}, onCopy)
}

func (ps *PebbleStore) MergeVaultData(ctx context.Context, source, target [8]byte, onCopy func(int64)) (int64, error) {
	return ps.copyVault(ctx, vaultCopy{source: source, target: target, merge: true, skipped: make(map[ULID]bool)}, onCopy)
}

func (ps *PebbleStore) copyVault(ctx context.Context, plan vaultCopy, onCopy func(int64)) (int64, error) {
	if plan.source == plan.target {
		return 0, fmt.Errorf("source and target vault must be different")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ctx, snap := ps.NewSnapshotContext(ctx)
	defer snap.Close()
	scan, err := ps.NewEngramScan(ctx, plan.source)
	if err != nil {
		return 0, err
	}
	defer scan.Close()
	plan.width, err = scan.embeddingWidth()
	if err != nil {
		return 0, err
	}
	plan.model, err = getFromReader(snap, keys.EmbedModelKey(plan.source))
	if err != nil {
		return 0, fmt.Errorf("read source embedding model: %w", err)
	}
	if err := ps.checkCopyTarget(plan.target, plan.width, string(plan.model)); err != nil {
		return 0, err
	}
	raw, err := getFromReader(snap, keys.SpaceManifestKey(plan.source))
	if err != nil {
		return 0, err
	}
	if err := ps.prepareSpaceCopy(&plan, raw); err != nil {
		return 0, err
	}
	plan.sourceReader = snap
	defer ps.resetRetired(plan.target)
	defer func() {
		if err := ps.resetVaultCount(plan.target); err != nil {
			slog.Warn("vault count reset failed after a bulk copy", "err", err)
		}
	}()
	scan.embeddings.First()
	if err := scan.embeddings.Error(); err != nil {
		return 0, err
	}
	result, err := ps.copyRecords(ctx, plan, scan, onCopy)
	copied := result.EngramCount
	if err != nil {
		return copied, err
	}
	if len(plan.skipped) > 0 {
		slog.Warn("merge: kept target versions of existing engrams", "count", len(plan.skipped))
	}
	for _, p := range vaultScopedSwapPrefixes {
		if plan.merge {
			switch p {
			case prefix.FTSPosting, prefix.Trigram, prefix.FTSStats, prefix.TermStats, prefix.BucketMigration:
				continue
			}
		}
		scanIndex := func(ctx context.Context, visit func([]byte, []byte) error) error {
			return ps.scanVaultPrefix(ctx, snap, plan.source, p, visit)
		}
		if _, err := ps.copyIndex(ctx, plan, plan.merge, scanIndex); err != nil {
			return copied, fmt.Errorf("copy prefix 0x%02x: %w", p, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return copied, err
	}
	if plan.merge && copied == 0 {
		return 0, nil
	}
	var counters [7]int64
	if plan.merge {
		source, _, err := ps.ReadCoherence(plan.source)
		if err != nil {
			return copied, err
		}
		target, _, err := ps.ReadCoherence(plan.target)
		if err != nil {
			return copied, err
		}
		for i := range counters {
			counters[i] = source[i] + target[i]
		}
	}
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(keys.CoherenceKey(plan.target), encodeCoherence(counters), nil); err != nil {
		return copied, err
	}
	return copied, ps.commitBulkBatch(batch)
}

func (s *EngramScan) embeddingWidth() (int, error) {
	var width int
	for ok := s.embeddings.First(); ok; ok = s.embeddings.Next() {
		if err := s.ctx.Err(); err != nil {
			return 0, err
		}
		v, err := s.embeddings.ValueAndErr()
		if err != nil {
			return 0, err
		}
		size, err := storedEmbeddingWidth(v)
		if err != nil {
			return 0, err
		}
		if err := types.CheckDim(width, size); err != nil {
			return 0, err
		}
		width = size
	}
	return width, s.embeddings.Error()
}

func (ps *PebbleStore) copyRecords(ctx context.Context, plan vaultCopy, scan copySource, onCopy func(int64)) (ExportResult, error) {
	batch := ps.db.NewBatch()
	defer batch.Close()
	var copied ExportResult
	if plan.active != nil {
		if err := batch.Set(keys.SpaceManifestKey(plan.target), plan.active, nil); err != nil {
			return copied, err
		}
	}
	var pending int64
	var decoder erf.ScanDecoder
	var record []byte
	var pendingWidth int
	flush := func() error {
		if batch.Empty() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		nKeys := int64(batch.Count())
		if err := ps.commitCopyBatch(batch, plan.target, pendingWidth, plan.model); err != nil {
			return err
		}
		copied.EngramCount += pending
		copied.TotalKeys += nKeys
		pending = 0
		pendingWidth = 0
		batch.Reset()
		if onCopy != nil {
			onCopy(copied.EngramCount)
		}
		return ctx.Err()
	}
	err := scan.forEachRecord(func(id ULID, raw []byte) error {
		meta, _, err := decoder.Decode(id, raw)
		if err != nil {
			return fmt.Errorf("copy engram %s: %w", id, err)
		}
		if !plan.merge || !plan.resetAt.IsZero() {
			record = append(record[:0], raw...)
			raw = record
		}
		key := keys.EngramKey(plan.target, id)
		last, write, err := ps.prepareCopiedRecord(plan, key, raw, meta)
		if err != nil || !write {
			return err
		}
		vector, err := scan.advanceEmbedding(id)
		if err != nil {
			return err
		}
		if len(vector) == 0 && raw[4] == erf.Version && raw[5]&erf.FlagHasEmbedding != 0 {
			legacy, err := erf.Decode(raw)
			if err != nil {
				return err
			}
			if err := types.CheckDim(plan.width, len(legacy.Embedding)); err != nil {
				return err
			}
			plan.width = len(legacy.Embedding)
			vector = erf.EncodeQuantizedEmbedding(legacy.Embedding)
		}
		if err := putCopiedRecord(batch, plan.target, key, raw, last); err != nil {
			return err
		}
		if !plan.fromArchive {
			if err := ps.seedCopiedDigestState(ctx, batch, plan.source, plan.target, id); err != nil {
				return err
			}
		}
		if len(vector) > 0 {
			if err := batch.Set(keys.EmbeddingKey(plan.target, id), vector, nil); err != nil {
				return err
			}
			if err := plan.copyVectorMetadata(batch, id, vector); err != nil {
				return err
			}
			pendingWidth = plan.width
		}
		pending++
		if pending == bulkBatchSize || batch.Len() >= bulkBatchBytes {
			return flush()
		}
		return nil
	})
	if err != nil {
		return copied, err
	}
	err = flush()
	return copied, err
}

func (plan vaultCopy) copyVectorMetadata(batch *pebble.Batch, id ULID, quantized []byte) error {
	caller := plan.archiveCallers[id]
	var raw []byte
	if plan.sourceReader != nil {
		marker, err := getFromReader(plan.sourceReader, keys.CallerEmbeddingKey(plan.source, id))
		if err != nil {
			return err
		}
		caller = marker != nil
		if caller || plan.active != nil {
			raw, err = getFromReader(plan.sourceReader, keys.HNSWNodeKey(plan.source, id, 0xff))
			if err != nil {
				return err
			}
		}
	}
	if caller {
		if err := batch.Set(keys.CallerEmbeddingKey(plan.target, id), []byte{1}, nil); err != nil {
			return err
		}
	}
	if !caller && plan.active == nil {
		return nil
	}
	if raw == nil {
		raw = encodeHNSWVector(erf.DecodeQuantizedEmbedding(quantized))
	}
	if len(raw) != 4*plan.width {
		return fmt.Errorf("invalid source vector width for %s", id)
	}
	return batch.Set(keys.HNSWNodeKey(plan.target, id, 0xff), raw, nil)
}

func (ps *PebbleStore) prepareCopiedRecord(plan vaultCopy, key, raw []byte, meta *erf.EngramMeta) (time.Time, bool, error) {
	if !plan.merge {
		created, updated, last := normalizeEngramTimes(meta.CreatedAt, meta.UpdatedAt, meta.LastAccess)
		return last, true, resetCopiedMetadata(raw, meta, created, updated, last)
	}
	existing, err := ps.pointGet(key)
	if err != nil {
		return time.Time{}, false, err
	}
	last := meta.LastAccess
	if !plan.resetAt.IsZero() {
		last = plan.resetAt
		if existing != nil {
			prior, err := erf.DecodeMetaAt(meta.ID, existing)
			if err != nil {
				return time.Time{}, false, err
			}
			last = prior.CreatedAt
		}
		if !meta.ValidFrom.IsZero() {
			binary.BigEndian.PutUint64(raw[erf.OffsetValidFrom:], uint64(meta.ValidFrom.UnixNano()))
		}
		if err := resetCopiedMetadata(raw, meta, last, last, last); err != nil {
			return time.Time{}, false, err
		}
	}
	if existing != nil && !bytes.Equal(existing, raw) {
		plan.skipped[meta.ID] = true
	}
	return last, existing == nil, nil
}

func (ps *PebbleStore) checkCopyTarget(target [8]byte, width int, model string) error {
	if width == 0 {
		return nil
	}
	if err := ps.CheckEmbeddingDim(target, 0, width); err != nil {
		return err
	}
	targetModel, err := ps.GetEmbedModel(target)
	if err != nil {
		return err
	}
	if model != "" && targetModel != "" && targetModel != model {
		return fmt.Errorf("embedding model mismatch: source %q, target %q", model, targetModel)
	}
	return nil
}

func resetCopiedMetadata(raw []byte, meta *erf.EngramMeta, created, updated, last time.Time) error {
	binary.BigEndian.PutUint64(raw[erf.OffsetCreatedAt:], uint64(created.UnixNano()))
	return erf.PatchAllMeta(raw, updated, last, meta.Confidence, meta.Relevance, meta.Stability, 0, meta.State)
}

func putCopiedRecord(batch *pebble.Batch, ws [8]byte, key, raw []byte, last time.Time) error {
	if err := batch.Set(key, raw, nil); err != nil {
		return err
	}
	id := ULID(key[9:])
	if err := batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(raw), nil); err != nil {
		return err
	}
	if !last.IsZero() {
		return batch.Set(keys.LastAccessIndexKey(ws, last.UnixMilli(), id), nil, nil)
	}
	return nil
}

func (ps *PebbleStore) commitCopyBatch(batch *pebble.Batch, ws [8]byte, width int, model []byte) error {
	if width != 0 {
		dim := ps.holdEmbeddingDim(ws)
		defer dim.release()
		if err := dim.check(width); err != nil {
			return err
		}
		if dim.size == 0 && len(model) > 0 {
			if err := batch.Set(keys.EmbedModelKey(ws), model, nil); err != nil {
				return err
			}
		}
	}
	return ps.commitBulkBatch(batch)
}

type indexScan func(context.Context, func(key, value []byte) error) error

func (ps *PebbleStore) copyIndex(ctx context.Context, plan vaultCopy, preserveExisting bool, scan indexScan) (int64, error) {
	var written int64
	batch := ps.db.NewBatch()
	defer batch.Close()
	flush := func() error {
		if batch.Empty() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		n := int64(batch.Count())
		if err := ps.commitBulkBatch(batch); err != nil {
			return err
		}
		written += n
		batch.Reset()
		return nil
	}
	var key []byte
	err := scan(ctx, func(k, value []byte) error {
		if k[0] == prefix.VaultCount && len(k) == 9 {
			return nil
		}
		if len(plan.skipped) > 0 && skipCopiedIndex(plan.skipped, k, value) {
			return nil
		}
		key = append(key[:0], k...)
		copy(key[1:9], plan.target[:])
		if preserveExisting {
			exists, err := ps.keyExists(key)
			if err != nil || exists {
				return err
			}
		}
		if err := batch.Set(key, value, nil); err != nil {
			return err
		}
		if batch.Count() == bulkBatchSize || batch.Len() >= bulkBatchBytes {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	return written, err
}

func skipCopiedIndex(skipped map[ULID]bool, key, value []byte) bool {
	if len(key) < 25 {
		return false
	}
	switch key[0] {
	case prefix.Meta, prefix.Embedding, prefix.Provenance, prefix.HNSWNode, prefix.AssocFwd, prefix.AssocWeightIndex, prefix.Ordinal, prefix.EnrichmentStageRev:
		return skipped[ULID(key[9:])]
	case prefix.AssocRev, prefix.RelevanceBucket, prefix.CreatorIndex, prefix.TagIndex, prefix.StateIndex, prefix.RawTagRange, prefix.Contradiction, prefix.FTSPosting, prefix.Trigram, prefix.LastAccess:
		return skipped[ULID(key[len(key)-16:])]
	case prefix.ContentHash, prefix.UpsertKey:
		return len(value) == 16 && skipped[ULID(value)]
	}
	return false
}

func (ps *PebbleStore) scanVaultPrefix(ctx context.Context, reader pebble.Reader, ws [8]byte, p byte, visit func(key, value []byte) error) error {
	lo := append([]byte{p}, ws[:]...)
	it, err := PrefixIterator(reader, lo)
	if err != nil {
		return err
	}
	iter := ps.scanIter(lo, it)
	defer iter.Close()
	for ok := iter.First(); ok; ok = iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		value, err := iter.ValueAndErr()
		if err != nil {
			return err
		}
		if err := visit(iter.Key(), value); err != nil {
			return err
		}
	}
	return iter.Error()
}

func (ps *PebbleStore) commitBulkBatch(batch *pebble.Batch) error {
	if ps.repLogCommit != nil {
		return ps.repLogCommit(batch, func() error { return ps.commitBatch(batch, pebble.Sync) })
	}
	if ps.repLogAppend != nil {
		return fmt.Errorf("replicated vault copies require RepLogCommit to record each batch atomically")
	}
	return ps.commitBatch(batch, pebble.NoSync)
}
