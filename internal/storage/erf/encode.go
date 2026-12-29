package erf

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/vmihailenco/msgpack/v5"
)

type FieldSizeError struct {
	field  string
	limit  int
	actual int
}

func (e *FieldSizeError) Error() string {
	return fmt.Sprintf("%s exceeds the limit of %d bytes (got %d bytes)", e.field, e.limit, e.actual)
}

func validateFieldSizes(eng *Engram) error {
	if len(eng.Concept) > MaxConceptBytes {
		return &FieldSizeError{"concept", MaxConceptBytes, len(eng.Concept)}
	}
	if len(eng.CreatedBy) > MaxCreatedByBytes {
		return &FieldSizeError{"created_by", MaxCreatedByBytes, len(eng.CreatedBy)}
	}
	if len(eng.Content) > MaxContentBytes {
		return &FieldSizeError{"content", MaxContentBytes, len(eng.Content)}
	}
	return nil
}

// Encode serializes an Engram into ERF v1 binary format.
func Encode(eng *Engram) ([]byte, error) {
	return encodeRecord(eng, Version, nil, false)
}

// EncodeV2 serializes an Engram into ERF v2 binary format.
// V2 does NOT write inline associations or embeddings — both live in separate Pebble keys.
// Callers are responsible for writing the embedding to the 0x18 key separately.
func EncodeV2(eng *Engram) ([]byte, error) {
	return encodeRecord(eng, Version2, nil, false)
}

func EncodePreservingInline(eng *Engram, originalRaw []byte) ([]byte, error) {
	if len(originalRaw) >= FixedOverhead && originalRaw[4] == Version {
		flags := originalRaw[5]
		if len(eng.Embedding) > 0 && flags&FlagHasEmbedding != 0 {
			embedOff := binary.BigEndian.Uint32(originalRaw[OffsetEmbedOff : OffsetEmbedOff+4])
			embedLen := binary.BigEndian.Uint32(originalRaw[OffsetEmbedLen : OffsetEmbedLen+4])
			if embedLen > 0 && uint64(embedOff)+uint64(embedLen) <= uint64(len(originalRaw)-TrailerSize) {
				rawEmbed := originalRaw[embedOff : embedOff+embedLen]
				return encodeRecord(eng, Version, rawEmbed, flags&FlagEmbedQuantized != 0)
			}
		}
		if len(eng.Associations) > 0 {
			return encodeRecord(eng, Version, []byte{}, false)
		}
		if len(eng.Embedding) > 0 {
			return encodeRecord(eng, Version, nil, false)
		}
		return encodeRecord(eng, Version2, nil, false)
	}
	if len(eng.Embedding) > 0 || len(eng.Associations) > 0 {
		return encodeRecord(eng, Version, nil, false)
	}
	return encodeRecord(eng, Version2, nil, false)
}

func encodeRecord(eng *Engram, version uint8, rawEmbed []byte, rawEmbedQuantized bool) ([]byte, error) {
	if err := validateFieldSizes(eng); err != nil {
		return nil, err
	}
	compressed := compressContent(eng.Content)
	contentLength := len(eng.Content)
	if compressed != nil {
		contentLength = len(compressed)
	}
	tags, err := msgpack.Marshal(eng.Tags)
	if err != nil {
		return nil, err
	}
	var points []byte
	if len(eng.KeyPoints) > 0 {
		points, err = msgpack.Marshal(eng.KeyPoints)
		if err != nil {
			return nil, err
		}
	}

	size := uint64(VariableDataStart + len(eng.Concept) + len(eng.CreatedBy) + contentLength + TrailerSize)
	size += uint64(len(tags)) + taggedSize(len(eng.TypeLabel)) + taggedSize(len(eng.Summary)) + taggedSize(len(points))
	if version == Version {
		embedBytes := uint64(quantizedSize(eng.Embedding))
		if rawEmbed != nil {
			embedBytes = uint64(len(rawEmbed))
		}
		size += uint64(len(eng.Associations))*AssocRecordSize + embedBytes
	}
	if size > math.MaxUint32 || size > math.MaxInt {
		return nil, fmt.Errorf("erf: record too large (%d bytes)", size)
	}

	data := make([]byte, VariableDataStart, size)
	binary.BigEndian.PutUint32(data, Magic)
	data[4] = version
	encodeMetadata(data, eng)
	binary.BigEndian.PutUint32(data[OffsetConceptOff:], uint32(len(data)))
	binary.BigEndian.PutUint16(data[OffsetConceptLen:], uint16(len(eng.Concept)))
	data = append(data, eng.Concept...)
	binary.BigEndian.PutUint32(data[OffsetCreatedByOff:], uint32(len(data)))
	binary.BigEndian.PutUint16(data[OffsetCreatedByLen:], uint16(len(eng.CreatedBy)))
	data = append(data, eng.CreatedBy...)
	binary.BigEndian.PutUint32(data[OffsetContentOff:], uint32(len(data)))
	binary.BigEndian.PutUint32(data[OffsetContentLen:], uint32(contentLength))
	if compressed != nil {
		data[5] |= FlagContentCompressed
		data = append(data, compressed...)
	} else {
		data = append(data, eng.Content...)
	}
	binary.BigEndian.PutUint32(data[OffsetTagsOff:], uint32(len(data)))
	binary.BigEndian.PutUint32(data[OffsetTagsLen:], uint32(len(tags)))
	data = append(data, tags...)
	if version == Version {
		data, err = appendInlineFields(data, eng, rawEmbed, rawEmbedQuantized)
		if err != nil {
			return nil, err
		}
	}
	data = appendTaggedBytes(data, TagTypeLabel, []byte(eng.TypeLabel))
	data = appendTaggedBytes(data, TagSummary, []byte(eng.Summary))
	data = appendTaggedBytes(data, TagKeyPoints, points)
	binary.BigEndian.PutUint16(data[6:], ComputeCRC16(data[:6]))
	return binary.BigEndian.AppendUint32(data, ComputeCRC32(data)), nil
}

func appendInlineFields(data []byte, eng *Engram, rawEmbed []byte, rawEmbedQuantized bool) ([]byte, error) {
	binary.BigEndian.PutUint16(data[OffsetAssocCount:], uint16(len(eng.Associations)))
	binary.BigEndian.PutUint32(data[OffsetAssocOff:], uint32(len(data)))
	binary.BigEndian.PutUint32(data[OffsetAssocLen:], uint32(len(eng.Associations)*AssocRecordSize))
	for i := range eng.Associations {
		start := len(data)
		data = data[:start+AssocRecordSize]
		if err := EncodeAssociation(data[start:], &eng.Associations[i]); err != nil {
			return nil, err
		}
	}
	binary.BigEndian.PutUint32(data[OffsetEmbedOff:], uint32(len(data)))
	if rawEmbed != nil {
		binary.BigEndian.PutUint32(data[OffsetEmbedLen:], uint32(len(rawEmbed)))
		if len(rawEmbed) > 0 {
			data[5] |= FlagHasEmbedding
			if rawEmbedQuantized {
				data[5] |= FlagEmbedQuantized
			}
			data = append(data, rawEmbed...)
		}
		return data, nil
	}
	binary.BigEndian.PutUint32(data[OffsetEmbedLen:], uint32(quantizedSize(eng.Embedding)))
	if len(eng.Embedding) != 0 {
		data[5] |= FlagHasEmbedding | FlagEmbedQuantized
		data = appendQuantizedEmbedding(data, eng.Embedding)
	}
	return data, nil
}

func encodeMetadata(data []byte, eng *Engram) {
	copy(data[OffsetID:OffsetID+16], eng.ID[:])
	binary.BigEndian.PutUint64(data[OffsetCreatedAt:OffsetCreatedAt+8], uint64(eng.CreatedAt.UnixNano()))
	binary.BigEndian.PutUint64(data[OffsetUpdatedAt:OffsetUpdatedAt+8], uint64(eng.UpdatedAt.UnixNano()))
	binary.BigEndian.PutUint64(data[OffsetLastAccess:OffsetLastAccess+8], uint64(eng.LastAccess.UnixNano()))
	binary.BigEndian.PutUint32(data[OffsetConfidence:OffsetConfidence+4], math.Float32bits(eng.Confidence))
	binary.BigEndian.PutUint32(data[OffsetRelevance:OffsetRelevance+4], math.Float32bits(eng.Relevance))
	binary.BigEndian.PutUint32(data[OffsetStability:OffsetStability+4], math.Float32bits(eng.Stability))
	binary.BigEndian.PutUint32(data[OffsetAccessCount:OffsetAccessCount+4], eng.AccessCount)
	data[OffsetState] = eng.State
	data[OffsetEmbedDim] = eng.EmbedDim
	data[OffsetMemoryType] = eng.MemoryType
	binary.BigEndian.PutUint16(data[OffsetClassification:OffsetClassification+2], eng.Classification)
	data[OffsetTrust] = eng.Trust
	data[OffsetDedupMode] = eng.DedupMode
	encodeValidityAndImportance(data, eng)
}

// encodeValidityAndImportance writes the valid-time fields and Importance into
// the formerly-reserved metadata area (bytes 72-91).
// Zero values encode as raw zeros — byte-identical to legacy records — so a
// record with no validity set keeps the legacy decode semantics
// (ValidFrom = CreatedAt, ValidUntil open). See decodeValidity.
func encodeValidityAndImportance(buf []byte, eng *Engram) {
	var rawFrom, rawUntil uint64
	if !eng.ValidFrom.IsZero() {
		rawFrom = uint64(eng.ValidFrom.UnixNano())
	}
	if !eng.ValidUntil.IsZero() {
		rawUntil = uint64(eng.ValidUntil.UnixNano())
	}
	binary.BigEndian.PutUint64(buf[OffsetValidFrom:OffsetValidFrom+8], rawFrom)
	binary.BigEndian.PutUint64(buf[OffsetValidUntil:OffsetValidUntil+8], rawUntil)
	binary.BigEndian.PutUint32(buf[OffsetImportance:OffsetImportance+4], math.Float32bits(eng.Importance))
}
