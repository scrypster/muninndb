package erf

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/vmihailenco/msgpack/v5"
)

type recordFields struct {
	flags        uint8
	concept      []byte
	createdBy    []byte
	content      []byte
	tags         []byte
	associations []byte
	embedding    []byte
	extensions   []byte
}

func CheckID(id [16]byte, data []byte) error {
	if len(data) < OffsetID+len(id) {
		return errors.New("data too short for record ID")
	}
	if [16]byte(data[OffsetID:]) != id {
		return errors.New("record ID mismatch")
	}
	return nil
}

func DecodeAt(id [16]byte, data []byte) (*Engram, error) {
	if err := CheckID(id, data); err != nil {
		return nil, err
	}
	return Decode(data)
}

func CheckHeader(data []byte) error {
	if len(data) < FixedOverhead {
		return errors.New("data too short for ERF record")
	}

	if !VerifyCRC16(data[0:8]) {
		return errors.New("erf crc16 check failed")
	}

	ver := data[4]
	if ver != Version && ver != Version2 {
		return fmt.Errorf("unsupported erf version 0x%02x", ver)
	}

	return nil
}

func readRecord(data, scratch []byte) (fields recordFields, err error) {
	if err := CheckHeader(data); err != nil {
		return fields, err
	}
	flags := data[5]

	// Read offset table
	conceptOff := binary.BigEndian.Uint32(data[OffsetConceptOff : OffsetConceptOff+4])
	conceptLen := binary.BigEndian.Uint16(data[OffsetConceptLen : OffsetConceptLen+2])
	createdByOff := binary.BigEndian.Uint32(data[OffsetCreatedByOff : OffsetCreatedByOff+4])
	createdByLen := binary.BigEndian.Uint16(data[OffsetCreatedByLen : OffsetCreatedByLen+2])
	contentOff := binary.BigEndian.Uint32(data[OffsetContentOff : OffsetContentOff+4])
	contentLen := binary.BigEndian.Uint32(data[OffsetContentLen : OffsetContentLen+4])
	tagsOff := binary.BigEndian.Uint32(data[OffsetTagsOff : OffsetTagsOff+4])
	tagsLen := binary.BigEndian.Uint32(data[OffsetTagsLen : OffsetTagsLen+4])
	assocOff := binary.BigEndian.Uint32(data[OffsetAssocOff : OffsetAssocOff+4])
	assocLen := binary.BigEndian.Uint32(data[OffsetAssocLen : OffsetAssocLen+4])
	embedOff := binary.BigEndian.Uint32(data[OffsetEmbedOff : OffsetEmbedOff+4])
	embedLen := binary.BigEndian.Uint32(data[OffsetEmbedLen : OffsetEmbedLen+4])

	// Bounds-check all variable-length fields before slicing to prevent panics
	// on malformed or truncated records.
	dataLen := uint64(len(data))
	if uint64(conceptOff)+uint64(conceptLen) > dataLen {
		return fields, errors.New("erf: concept field out of bounds")
	}
	if uint64(createdByOff)+uint64(createdByLen) > dataLen {
		return fields, errors.New("erf: createdBy field out of bounds")
	}
	if uint64(contentOff)+uint64(contentLen) > dataLen {
		return fields, errors.New("erf: content field out of bounds")
	}
	if uint64(tagsOff)+uint64(tagsLen) > dataLen {
		return fields, errors.New("erf: tags field out of bounds")
	}
	if uint64(assocOff)+uint64(assocLen) > dataLen {
		return fields, errors.New("erf: associations field out of bounds")
	}
	if uint64(embedOff)+uint64(embedLen) > dataLen {
		return fields, errors.New("erf: embedding field out of bounds")
	}

	if assocLen%AssocRecordSize != 0 {
		return fields, errors.New("erf: association data length not multiple of record size")
	}
	if flags&FlagHasEmbedding != 0 && embedLen > 0 {
		if flags&FlagEmbedQuantized != 0 {
			if embedLen < quantizationHeader {
				return fields, errors.New("erf: quantized embedding too short")
			}
		} else if embedLen%4 != 0 {
			return fields, errors.New("erf: embedding length not multiple of 4")
		}
		fields.embedding = data[embedOff : embedOff+embedLen]
	}
	if !VerifyCRC32(data) {
		return fields, errors.New("erf crc32 check failed")
	}

	fields.flags = flags
	fields.concept = data[conceptOff : conceptOff+uint32(conceptLen)]
	fields.createdBy = data[createdByOff : createdByOff+uint32(createdByLen)]
	fields.content = data[contentOff : contentOff+contentLen]
	if flags&FlagContentCompressed != 0 {
		fields.content, err = decompressInto(fields.content, scratch)
		if err != nil {
			return fields, err
		}
	}
	fields.tags = data[tagsOff : tagsOff+tagsLen]
	fields.associations = data[assocOff : assocOff+assocLen]
	varEnd := maxVarEnd(conceptOff, uint32(conceptLen), createdByOff, uint32(createdByLen),
		contentOff, contentLen, tagsOff, tagsLen, assocOff, assocLen, embedOff, embedLen)
	if trailer := uint32(len(data)) - TrailerSize; varEnd < trailer {
		fields.extensions = data[varEnd:trailer]
	}
	return fields, nil
}

// Decode deserializes ERF bytes into a full Engram.
func Decode(data []byte) (*Engram, error) {
	fields, err := readRecord(data, nil)
	if err != nil {
		return nil, err
	}
	eng := &Engram{
		Concept:   string(fields.concept),
		CreatedBy: string(fields.createdBy),
		Content:   string(fields.content),
	}
	if len(fields.tags) > 0 {
		if err := msgpack.Unmarshal(fields.tags, &eng.Tags); err != nil {
			return nil, err
		}
	}
	if len(fields.associations) > 0 {
		eng.Associations = make([]Association, len(fields.associations)/AssocRecordSize)
		for i := range eng.Associations {
			offset := i * AssocRecordSize
			eng.Associations[i], err = DecodeAssociation(fields.associations[offset : offset+AssocRecordSize])
			if err != nil {
				return nil, err
			}
		}
	}
	if raw := fields.embedding; len(raw) > 0 {
		if fields.flags&FlagEmbedQuantized != 0 {
			eng.Embedding = DecodeQuantizedEmbedding(raw)
		} else {
			eng.Embedding = make([]float32, len(raw)/4)
			for i := range eng.Embedding {
				eng.Embedding[i] = math.Float32frombits(binary.BigEndian.Uint32(raw[i*4:]))
			}
		}
	}

	copy(eng.ID[:], data[OffsetID:OffsetID+16])
	eng.CreatedAt = decodeTimestamp(binary.BigEndian.Uint64(data[OffsetCreatedAt : OffsetCreatedAt+8]))
	eng.UpdatedAt = decodeTimestamp(binary.BigEndian.Uint64(data[OffsetUpdatedAt : OffsetUpdatedAt+8]))
	eng.LastAccess = decodeTimestamp(binary.BigEndian.Uint64(data[OffsetLastAccess : OffsetLastAccess+8]))
	eng.Confidence = math.Float32frombits(binary.BigEndian.Uint32(data[OffsetConfidence : OffsetConfidence+4]))
	eng.Relevance = math.Float32frombits(binary.BigEndian.Uint32(data[OffsetRelevance : OffsetRelevance+4]))
	eng.Stability = math.Float32frombits(binary.BigEndian.Uint32(data[OffsetStability : OffsetStability+4]))
	eng.AccessCount = binary.BigEndian.Uint32(data[OffsetAccessCount : OffsetAccessCount+4])
	eng.State = data[OffsetState]
	eng.EmbedDim = data[OffsetEmbedDim]
	eng.MemoryType = data[OffsetMemoryType]
	eng.Classification = binary.BigEndian.Uint16(data[OffsetClassification : OffsetClassification+2])
	eng.Trust = data[OffsetTrust]
	eng.DedupMode = data[OffsetDedupMode]
	eng.ValidFrom, eng.ValidUntil = decodeValidity(data, eng.CreatedAt)
	eng.Importance = math.Float32frombits(binary.BigEndian.Uint32(data[OffsetImportance : OffsetImportance+4]))

	parseTaggedFields(fields.extensions, eng)
	return eng, nil
}

// ZeroTimeSentinelNanos is the value uint64(time.Time{}.UnixNano()) stores: the
// zero time is year 1, far outside UnixNano's defined range (1678-2262), so the
// call silently overflows to a fixed bit pattern (-6795364578871345152 ns) that
// decodes back as 1754-08-30T22:43:41.128654848Z. Because that IS a valid
// time.Time, IsZero() on it returns FALSE, and every IsZero() guard downstream
// waved it through (#810).
//
// Exported so the write-path floor that keeps decodeTimestamp's mapping
// unambiguous (engine.createdAtFloor) can be pinned strictly above it.
var ZeroTimeSentinelNanos = time.Time{}.UnixNano()

// decodeTimestamp converts a raw big-endian UnixNano metadata field into a
// time.Time, mapping the encoder's zero-time overflow artifact back to the zero
// time so IsZero() works everywhere — including for records already on disk,
// which no write-side fix can repair.
//
// The mapping is ALIASED, not collision-free. ZeroTimeSentinelNanos is itself
// inside UnixNano's defined range, so the instant 1754-08-30T22:43:41.128654848Z
// encodes to exactly those bits and decodes back here as the zero time: that one
// instant is unrepresentable, and a record carrying it loses it on read. It is
// UNREACHABLE, not impossible — and only because engine.createdAtFloor
// (2000-01-01) rejects every pre-2000 caller-supplied CreatedAt before the
// encoder sees it. That cross-package coupling is load-bearing: lowering the
// floor to admit a historical, genealogy or journal-import vault would make the
// collision live and silently destroy the stored instant with no error.
// TestCreatedAtFloor_IsAboveERFZeroTimeSentinel (internal/engine) pins the
// coupling; TestDecodeTimestamp_SentinelInstantAliases (this package) pins the
// aliasing itself so it is documented behaviour rather than a future surprise.
//
// Applied to CreatedAt/UpdatedAt/LastAccess ONLY. ValidFrom/ValidUntil have
// their own documented raw-0 sentinels on both sides (decodeValidity) and must
// not be routed through here — a 1754 ValidUntil would read as permanently
// expired under COG-19, and the sentinel is what prevents it. ValidFrom is
// nonetheless *derived* from CreatedAt when its raw field is 0, so it does
// inherit whatever this function does to CreatedAt; that is deliberate and
// behaviour-neutral, because every ValidFrom.IsZero() consumer treats year-1 and
// year-1754 identically.
//
// Scope, stated precisely (the fix's other two parts cover different ground):
// the SCORING repair is fully covered on its own by the
// storage.IsUnsetTimestamp guards on the read side, since 1754 < 2000. What this
// decode-side repair uniquely buys is that IsZero()-shaped consumers of a
// DECODED time.Time start behaving — engine/tree.go omits last_accessed instead
// of printing the 1754 string, and UpdateMetadata's two LastAccess.IsZero()
// guards on the 0x22 index start firing.
//
// It buys nothing on any path that re-derives a wire integer from the decoded
// value, because time.Time{}.UnixNano() IS ZeroTimeSentinelNanos — the repair is
// invisible through that round trip by construction. Two live consequences,
// stated rather than glossed as "renders honestly":
//
//   - MCP staleness needed its own year guard (augmentAnnotations reads
//     item.LastAccess, unchanged by this function) — FIXED.
//   - MCP's `last_access` rendering needed the same guard, for the same reason,
//     and got it: mcp.Memory.LastAccess is a *time.Time and is OMITTED when the
//     value is not a real instant (mcp/convert.go knownLastAccess). This was
//     first filed as unfixable without "a nullable wire field on four transports
//     at once"; that reason was wrong about this field, which is declared in
//     internal/mcp and referenced nowhere else. Pinned by
//     TestHandleRecall_UnknownLastAccess_OmitsLastAccess.
//   - mbp.ActivationItem.LastAccess still carries the sentinel to REST, gRPC and
//     MBP (which inherit it by type alias) plus openapi.yaml and the SDKs. THAT
//     one really is a four-surface change and stays OPEN.
func decodeTimestamp(raw uint64) time.Time {
	if int64(raw) == ZeroTimeSentinelNanos {
		return time.Time{}
	}
	return time.Unix(0, int64(raw))
}

// decodeValidity reads the valid-time fields from the fixed metadata section.
// Zero-default idiom (no ERF version bump, no rewrite migration): a raw zero
// ValidFrom decodes to CreatedAt ("valid from creation") and a raw zero
// ValidUntil decodes to the zero time ("open / still current"), so every
// legacy record — whose bytes 72-99 are zero-filled — decodes silently correct.
// Semantics are half-open: [ValidFrom, ValidUntil).
func decodeValidity(data []byte, createdAt time.Time) (from, until time.Time) {
	rawFrom := binary.BigEndian.Uint64(data[OffsetValidFrom : OffsetValidFrom+8])
	if rawFrom == 0 {
		from = createdAt
	} else {
		from = time.Unix(0, int64(rawFrom))
	}
	rawUntil := binary.BigEndian.Uint64(data[OffsetValidUntil : OffsetValidUntil+8])
	if rawUntil != 0 {
		until = time.Unix(0, int64(rawUntil))
	}
	return from, until
}

// maxVarEnd returns the maximum offset+length across all variable fields.
func maxVarEnd(pairs ...uint32) uint32 {
	var max uint32
	for i := 0; i < len(pairs)-1; i += 2 {
		end := pairs[i] + pairs[i+1]
		if end > max {
			max = end
		}
	}
	return max
}

// parseTaggedFields reads tag-length-value fields from buf into eng.
func parseTaggedFields(buf []byte, eng *Engram) {
	for len(buf) >= 3 {
		tag := buf[0]
		length := int(buf[1])<<8 | int(buf[2])
		buf = buf[3:]
		if len(buf) < length {
			return
		}
		switch tag {
		case TagTypeLabel:
			eng.TypeLabel = string(buf[:length])
		case TagSummary:
			eng.Summary = string(buf[:length])
		case TagKeyPoints:
			var kp []string
			if err := msgpack.Unmarshal(buf[:length], &kp); err == nil {
				eng.KeyPoints = kp
			}
		}
		buf = buf[length:]
	}
}
