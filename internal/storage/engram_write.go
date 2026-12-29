package storage

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/provenance"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func (eng *Engram) EnsureID() {
	if eng.ID == (ULID{}) {
		if !eng.CreatedAt.IsZero() {
			eng.ID = NewULIDWithTime(eng.CreatedAt)
		} else {
			eng.ID = NewULID()
		}
	}
}

func setEngramDefaults(eng *Engram) {
	eng.EnsureID()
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
	data, err := encodeRecordV2(eng)
	if err != nil {
		return nil, fmt.Errorf("encode engram: %w", err)
	}
	return data, nil
}

func queueEngram(batch *pebble.Batch, ws [8]byte, eng *Engram, data []byte, contentKeys *[]string) (hasContradiction bool) {
	if eng.InitialSpace != nil {
		eng.InitialSpace.Queue(batch, ws)
	}
	id := eng.ID
	batch.Set(keys.EngramKey(ws, id), data, nil)
	if eng.DedupMode == DedupByContent {
		key := keys.ContentHashKey(ws, ContentHash(eng.Content))
		*contentKeys = append(*contentKeys, string(key))
		batch.Set(key, id[:], nil)
	}
	batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(data), nil)
	if len(eng.Embedding) > 0 {
		batch.Set(keys.EmbeddingKey(ws, id), erf.EncodeQuantizedEmbedding(eng.Embedding), nil)
		if eng.CallerVector {
			batch.Set(keys.CallerEmbeddingKey(ws, id), []byte{1}, nil)
			batch.Set(keys.HNSWNodeKey(ws, id, 0xff), encodeHNSWVector(eng.Embedding), nil)
		}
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
	queueAssociationValue(batch, ws, src, dst, assoc.Weight, value[:])
}

func queueAssociationValue(batch *pebble.Batch, ws [8]byte, src, dst ULID, weight float32, value []byte) {
	batch.Set(keys.AssocFwdKey(ws, src, weight, dst), value, nil)
	batch.Set(keys.AssocRevKey(ws, dst, weight, src), value, nil)
	var index [4]byte
	binary.BigEndian.PutUint32(index[:], math.Float32bits(weight))
	batch.Set(keys.AssocWeightIndexKey(ws, src, dst), index[:], nil)
}

func (ps *PebbleStore) finishEngramWrite(hold *countHold, ws [8]byte, eng *Engram, operation string, details *provenance.Details) {
	hold.add(ws, 1)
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
