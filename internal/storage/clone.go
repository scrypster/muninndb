package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"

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
	cloneBatchSize = 512
	bulkBatchBytes = 8 << 20
)

type vaultCopy struct {
	source, target [8]byte
	merge          bool
	skipped        map[ULID]bool
	width          int
	model          []byte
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
	if plan.width > 0 {
		if err := ps.CheckEmbeddingDim(plan.target, 0, plan.width); err != nil {
			return 0, err
		}
		targetModel, err := ps.GetEmbedModel(plan.target)
		if err != nil {
			return 0, err
		}
		if len(plan.model) > 0 && targetModel != "" && targetModel != string(plan.model) {
			return 0, fmt.Errorf("embedding model mismatch: source %q, target %q", plan.model, targetModel)
		}
	}
	defer ps.resetRetired(plan.target)
	defer func() {
		if err := ps.resetVaultCount(plan.target); err != nil {
			slog.Warn("vault count reset failed after a bulk copy", "err", err)
		}
	}()
	copied, err := ps.copyRecords(ctx, plan, scan, onCopy)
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
		if err := ps.copyIndex(ctx, plan, snap, p); err != nil {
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

func (ps *PebbleStore) copyRecords(ctx context.Context, plan vaultCopy, scan *EngramScan, onCopy func(int64)) (int64, error) {
	batch := ps.db.NewBatch()
	defer batch.Close()
	var copied, pending int64
	var decoder erf.ScanDecoder
	var record []byte
	var pendingWidth int
	flush := func() error {
		if pending == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ps.commitCopyBatch(batch, plan.target, pendingWidth, plan.model); err != nil {
			return err
		}
		copied += pending
		pending = 0
		pendingWidth = 0
		batch.Reset()
		if onCopy != nil {
			onCopy(copied)
		}
		return ctx.Err()
	}
	scan.embeddings.First()
	if err := scan.embeddings.Error(); err != nil {
		return 0, err
	}
	err := scan.forEachRecord(func(id ULID, raw []byte) error {
		key := keys.EngramKey(plan.target, id)
		if plan.merge {
			existing, err := getFromReader(ps.db, key)
			if err != nil {
				return err
			}
			if existing != nil {
				if !bytes.Equal(existing, raw) {
					plan.skipped[id] = true
				}
				return nil
			}
		}
		meta, _, err := decoder.Decode(raw)
		if err != nil {
			return fmt.Errorf("copy engram %s: %w", id, err)
		}
		if meta.ID != id {
			return fmt.Errorf("copy engram %s: record ID mismatch", id)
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
			vector = encodeEmbedding(legacy.Embedding)
		}
		last := meta.LastAccess
		if !plan.merge {
			record = append(record[:0], raw...)
			raw = record
			created, updated, access := normalizeEngramTimes(meta.CreatedAt, meta.UpdatedAt, meta.LastAccess)
			last = access
			binary.BigEndian.PutUint64(raw[erf.OffsetCreatedAt:], uint64(created.UnixNano()))
			if err := erf.PatchAllMeta(raw, updated, last, meta.Confidence, meta.Relevance, meta.Stability, 0, meta.State); err != nil {
				return err
			}
		}
		if err := batch.Set(key, raw, nil); err != nil {
			return err
		}
		if err := batch.Set(keys.MetaKey(plan.target, id), erf.MetaKeySlice(raw), nil); err != nil {
			return err
		}
		if !last.IsZero() {
			if err := batch.Set(keys.LastAccessIndexKey(plan.target, last.UnixMilli(), id), nil, nil); err != nil {
				return err
			}
		}
		if len(vector) > 0 {
			if err := batch.Set(keys.EmbeddingKey(plan.target, id), vector, nil); err != nil {
				return err
			}
			pendingWidth = plan.width
		}
		pending++
		if pending == cloneBatchSize || batch.Len() >= bulkBatchBytes {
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

func (ps *PebbleStore) copyIndex(ctx context.Context, plan vaultCopy, snap *pebble.Snapshot, p byte) error {
	batch := ps.db.NewBatch()
	defer batch.Close()
	var key []byte
	err := ps.scanVaultPrefix(ctx, snap, plan.source, p, func(k, value []byte) error {
		if p == prefix.VaultCount && len(k) == 9 {
			return nil
		}
		if len(plan.skipped) > 0 && skipCopiedIndex(plan.skipped, k, value) {
			return nil
		}
		key = append(key[:0], k...)
		copy(key[1:9], plan.target[:])
		if plan.merge {
			exists, err := ps.keyExists(key)
			if err != nil || exists {
				return err
			}
		}
		if err := batch.Set(key, value, nil); err != nil {
			return err
		}
		if batch.Count() == cloneBatchSize || batch.Len() >= bulkBatchBytes {
			if err := ps.commitBulkBatch(batch); err != nil {
				return err
			}
			batch.Reset()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if batch.Empty() {
		return nil
	}
	return ps.commitBulkBatch(batch)
}

func skipCopiedIndex(skipped map[ULID]bool, key, value []byte) bool {
	if len(key) < 25 {
		return false
	}
	switch key[0] {
	case prefix.Meta, prefix.Embedding, prefix.Provenance, prefix.HNSWNode, prefix.AssocFwd, prefix.AssocWeightIndex, prefix.Ordinal:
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
