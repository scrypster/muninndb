package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

type embedReset struct {
	id        ULID
	hasVector bool
}

// ClearEmbedFlagsForVault clears DigestEmbed and DigestEmbedFailed, stored
// vectors and their dimensions. It returns the number of digest records
// created or updated in committed batches.
func (ps *PebbleStore) ClearEmbedFlagsForVault(ctx context.Context, ws [8]byte) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	live, snapshot := ps.NewSnapshotContext(ctx)
	defer snapshot.Close()
	scan, err := ps.NewEngramScan(live, ws)
	if err != nil {
		return 0, fmt.Errorf("clear embed flags: %w", err)
	}
	defer scan.Close()

	scan.records.First()
	scan.embeddings.First()
	var cleared int64
	rows := make([]embedReset, 0, 64)
	for {
		rows, err = scan.nextEmbedResets(rows[:0])
		if err != nil || len(rows) == 0 {
			break
		}
		var n int64
		n, err = ps.clearEmbedBatch(ctx, ws, rows)
		if err != nil {
			break
		}
		cleared += n
	}
	if err := errors.Join(err, ps.syncWAL()); err != nil {
		return cleared, fmt.Errorf("clear embed flags: %w", err)
	}
	return cleared, nil
}

func (s *EngramScan) nextEmbedResets(rows []embedReset) ([]embedReset, error) {
	records, vectors := s.records, s.embeddings
	for len(rows) < cap(rows) && (records.Valid() || vectors.Valid()) {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		if records.Valid() && len(records.Key()) != 25 || vectors.Valid() && len(vectors.Key()) != 25 {
			return nil, errors.New("invalid engram or embedding key")
		}
		if !vectors.Valid() || records.Valid() && bytes.Compare(records.Key()[9:], vectors.Key()[9:]) < 0 {
			rows = append(rows, embedReset{id: ULID(records.Key()[9:])})
			records.Next()
			continue
		}
		id := ULID(vectors.Key()[9:])
		rows = append(rows, embedReset{id: id, hasVector: true})
		vectors.Next()
		if records.Valid() && ULID(records.Key()[9:]) == id {
			records.Next()
		}
	}
	return rows, errors.Join(records.Error(), vectors.Error())
}

func (ps *PebbleStore) clearEmbedBatch(ctx context.Context, ws [8]byte, rows []embedReset) (int64, error) {
	var stripes stripeSet
	for _, row := range rows {
		stripes.add(row.id[:])
	}
	unlock := stripes.lock(&ps.casLocks)
	defer unlock()

	batch := ps.db.NewBatch()
	defer batch.Close()
	var cleared int64
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		updated, err := ps.queueEmbedReset(batch, ws, row)
		if err != nil {
			return 0, fmt.Errorf("reset embedding for %s: %w", row.id, err)
		}
		if updated {
			cleared++
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !batch.Empty() {
		if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
			return 0, err
		}
		for _, row := range rows {
			testCommittedPoint("ClearEmbedFlagsForVault", ws, row.id)
		}
		ps.replicateBatch(batch)
	}
	return cleared, nil
}

func (ps *PebbleStore) queueEmbedReset(batch *pebble.Batch, ws [8]byte, row embedReset) (bool, error) {
	const embedMask = 0x02 | 0x80
	id := row.id
	engramKey := keys.EngramKey(ws, id)
	raw, err := ps.pointGet(engramKey)
	if err != nil {
		return false, err
	}
	if raw == nil {
		return false, batch.Delete(keys.EmbeddingKey(ws, id), nil)
	}
	if err := erf.CheckID(id, raw); err != nil {
		return false, err
	}
	flagKey := keys.DigestFlagsKey(id)
	digest, err := ps.pointGet(flagKey)
	if err != nil {
		return false, err
	}
	flags := decodeDigestFlags(digest)
	testRMWPoint("ClearEmbedFlagsForVault", ws, id)
	writeDigest := digest == nil || flags&embedMask != 0
	if writeDigest {
		if err := batch.Set(flagKey, encodeDigestFlags(flags&^embedMask), nil); err != nil {
			return false, err
		}
	}
	failKey := keys.DigestFailureKey(ws, id, DigestEmbedFlag)
	failVal, err := ps.pointGet(failKey)
	if err != nil {
		return false, err
	}
	clearFailure := failVal != nil
	if clearFailure {
		if err := batch.Delete(failKey, nil); err != nil {
			return false, err
		}
	}

	patched, err := withoutEmbedding(raw)
	if err != nil {
		return false, err
	}
	if patched != nil {
		if err := batch.Set(engramKey, patched, nil); err != nil {
			return false, err
		}
		if err := batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(patched), nil); err != nil {
			return false, err
		}
	}
	if row.hasVector || patched != nil {
		if err := batch.Delete(keys.EmbeddingKey(ws, id), nil); err != nil {
			return false, err
		}
	}
	return writeDigest || clearFailure, nil
}

func withoutEmbedding(raw []byte) ([]byte, error) {
	if len(raw) < erf.VariableDataStart+erf.TrailerSize || !erf.VerifyCRC16(raw) || !erf.VerifyCRC32(raw) {
		return nil, errors.New("invalid engram record")
	}
	if raw[5]&erf.FlagHasEmbedding != 0 {
		record, err := erf.Decode(raw)
		if err != nil {
			return nil, err
		}
		record.Embedding = nil
		record.EmbedDim = 0
		return erf.Encode(record)
	}
	if raw[erf.OffsetEmbedDim] == 0 {
		return nil, nil
	}
	return raw, erf.PatchEmbedDim(raw, 0)
}

// ClearHNSWForVault range-deletes all 0x07 (HNSW node) keys for the given vault.
func (ps *PebbleStore) ClearHNSWForVault(ws [8]byte) error {
	lo := append([]byte{prefix.HNSWNode}, ws[:]...)
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := batch.DeleteRange(lo, keys.PrefixUpperBound(lo), nil); err != nil {
		return fmt.Errorf("clear hnsw: %w", err)
	}
	return ps.commitVaultBatch(batch)
}

// GetEmbedModel reads the vault-level embed model marker (0x1D key).
// Returns empty string if not set.
func (ps *PebbleStore) GetEmbedModel(ws [8]byte) (string, error) {
	key := keys.EmbedModelKey(ws)
	val, closer, err := ps.db.Get(key)
	if err == pebble.ErrNotFound {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get embed model: %w", err)
	}
	defer closer.Close()
	return string(val), nil
}

// SetEmbedModel writes the vault-level embed model marker (0x1D key).
// Pass empty string to clear it.
func (ps *PebbleStore) SetEmbedModel(ws [8]byte, model string) error {
	key := keys.EmbedModelKey(ws)
	batch := ps.db.NewBatch()
	defer batch.Close()
	if model == "" {
		if err := batch.Delete(key, nil); err != nil {
			return err
		}
	} else if err := batch.Set(key, []byte(model), nil); err != nil {
		return err
	}
	return ps.commitVaultBatch(batch)
}

// VaultEmbedDimOnDisk returns the embedding dimension established by a vault's
// stored vectors, without loading its HNSW graph into memory: it reads the
// first persisted embedding (0x18) key for the vault. The stored value is
// 8 bytes of quantization parameters followed by one byte per vector component
// (the same layout migration v1 derives dimensions from). Returns 0 when the
// vault has no stored embeddings.
func (ps *PebbleStore) VaultEmbedDimOnDisk(ws [8]byte) (int, error) {
	lo := append([]byte{prefix.Embedding}, ws[:]...)
	it, err := PrefixIterator(ps.db, lo)
	if err != nil {
		return 0, fmt.Errorf("vault embed dim: create iter: %w", err)
	}
	iter := ps.scanIter(lo, it)
	defer iter.Close()
	if !iter.First() {
		return 0, iter.Error()
	}
	val, err := iter.ValueAndErr()
	if err != nil {
		return 0, fmt.Errorf("vault embed dim: read value: %w", err)
	}
	return storedEmbeddingWidth(val)
}

func storedEmbeddingWidth(val []byte) (int, error) {
	if len(val) <= 8 {
		return 0, fmt.Errorf("vault embed dim: invalid vector length %d", len(val))
	}
	return len(val) - 8, nil
}
