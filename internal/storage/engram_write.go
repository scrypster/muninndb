package storage

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/provenance"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/wal"
)

func setEngramDefaults(eng *Engram) {
	if eng.ID == (ULID{}) {
		if !eng.CreatedAt.IsZero() {
			eng.ID = NewULIDWithTime(eng.CreatedAt)
		} else {
			eng.ID = NewULID()
		}
	}
	if eng.State == 0 {
		eng.State = StateActive
	}
	if eng.Confidence == 0 {
		eng.Confidence = 1.0
	}
	if eng.Stability == 0 {
		eng.Stability = 30.0
	}
	eng.CreatedAt, eng.UpdatedAt, eng.LastAccess = normalizeEngramTimes(eng.CreatedAt, eng.UpdatedAt, eng.LastAccess)
}

func encodeNewEngram(eng *Engram) ([]byte, error) {
	for _, tag := range eng.Tags {
		if err := ValidateRawTagValue(tag); err != nil {
			return nil, err
		}
	}
	data, err := erf.EncodeV2(toERFEngram(eng))
	if err != nil {
		return nil, fmt.Errorf("encode engram: %w", err)
	}
	return data, nil
}

func encodeEmbedding(vec []float32) []byte {
	params, quantized := erf.Quantize(vec)
	header := erf.EncodeQuantizeParams(params)
	encoded := make([]byte, len(header)+len(quantized))
	copy(encoded, header[:])
	for i, v := range quantized {
		encoded[len(header)+i] = byte(v)
	}
	return encoded
}

func queueEngram(batch *pebble.Batch, ws [8]byte, eng *Engram, data []byte) (hasContradiction bool) {
	id := eng.ID
	batch.Set(keys.EngramKey(ws, id), data, nil)
	batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(data), nil)
	if len(eng.Embedding) > 0 {
		batch.Set(keys.EmbeddingKey(ws, id), encodeEmbedding(eng.Embedding), nil)
	}
	for i := range eng.Associations {
		assoc := &eng.Associations[i]
		queueAssociation(batch, ws, id, assoc.TargetID, assoc)
		hasContradiction = hasContradiction || assoc.RelType == RelContradicts
	}
	indexState(batch, ws, id, eng.State, eng.UpdatedAt)
	for _, tag := range eng.Tags {
		batch.Set(keys.TagIndexKey(ws, keys.Hash(tag), id), nil, nil)
		if key, ok := RawTagIndexKeyFor(ws, tag, id); ok {
			batch.Set(key, nil, nil)
		}
	}
	batch.Set(keys.CreatorIndexKey(ws, keys.Hash(eng.CreatedBy), id), nil, nil)
	batch.Set(keys.RelevanceBucketKey(ws, eng.Relevance, id), nil, nil)
	batch.Set(keys.LastAccessIndexKey(ws, eng.LastAccess.UnixMilli(), id), nil, nil)
	return hasContradiction
}

func queueAssociation(batch *pebble.Batch, ws [8]byte, src, dst ULID, assoc *Association) {
	peak := assoc.PeakWeight
	if peak == 0 {
		peak = assoc.Weight
	}
	value := encodeAssocValue(assoc.RelType, assoc.Confidence, assoc.CreatedAt, assoc.LastActivated, peak, assoc.CoActivationCount)
	batch.Set(keys.AssocFwdKey(ws, src, assoc.Weight, dst), value[:], nil)
	batch.Set(keys.AssocRevKey(ws, dst, assoc.Weight, src), value[:], nil)
	var weight [4]byte
	binary.BigEndian.PutUint32(weight[:], math.Float32bits(assoc.Weight))
	batch.Set(keys.AssocWeightIndexKey(ws, src, dst), weight[:], nil)
}

func (ps *PebbleStore) finishEngramWrite(hold *countHold, ws [8]byte, eng *Engram, operation string, details *provenance.Details) {
	hold.add(ws, 1)
	if ps.gc != nil {
		id := eng.ID
		wal.AppendAsync(ps.gc, &wal.MOLEntry{
			OpType:  wal.OpEngramWrite,
			VaultID: binary.BigEndian.Uint32(ws[:4]),
			Payload: id[:],
		})
	}
	if ps.provWork != nil {
		if operation == "" {
			operation = "create"
		}
		ps.provWork.Submit(ws, eng.ID, provenance.ProvenanceEntry{
			Timestamp: eng.CreatedAt,
			Source:    provenance.SourceHuman,
			AgentID:   eng.CreatedBy,
			Operation: operation,
			Details:   details,
		})
	}
}
