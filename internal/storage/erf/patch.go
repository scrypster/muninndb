package erf

import (
	"encoding/binary"
	"errors"
	"math"
	"time"
)

// PatchEmbedDim updates the EmbedDim byte in a raw ERF record in-place and
// recomputes the CRC32 trailer. Does NOT touch the CRC16 (covers bytes 0-5 only).
// raw must be a mutable copy of the 0x01 record (Get() already returns a copy).
func PatchEmbedDim(raw []byte, dim uint8) error {
	if len(raw) < VariableDataStart+TrailerSize {
		return errors.New("erf: record too short for PatchEmbedDim")
	}
	raw[OffsetEmbedDim] = dim
	crc32val := ComputeCRC32(raw[:len(raw)-TrailerSize])
	binary.BigEndian.PutUint32(raw[len(raw)-TrailerSize:], crc32val)
	return nil
}

func PatchUpdatedAt(raw []byte, updatedAt time.Time) error {
	if len(raw) < VariableDataStart+TrailerSize {
		return errors.New("erf: record too short for PatchUpdatedAt")
	}
	binary.BigEndian.PutUint64(raw[OffsetUpdatedAt:OffsetUpdatedAt+8], uint64(updatedAt.UnixNano()))
	crc32val := ComputeCRC32(raw[:len(raw)-TrailerSize])
	binary.BigEndian.PutUint32(raw[len(raw)-TrailerSize:], crc32val)
	return nil
}

// PatchRelevance updates Relevance, Stability, and UpdatedAt fields in a raw ERF record
// in-place. Recomputes the CRC32 trailer. Does NOT touch the CRC16 (covers bytes 0-5 only).
// raw must be a mutable copy of the 0x01 record (Get() already returns a copy).
func PatchRelevance(raw []byte, updatedAt time.Time, relevance, stability float32) error {
	if len(raw) < VariableDataStart+TrailerSize {
		return errors.New("erf: record too short for PatchRelevance")
	}
	binary.BigEndian.PutUint64(raw[OffsetUpdatedAt:OffsetUpdatedAt+8], uint64(updatedAt.UnixNano()))
	binary.BigEndian.PutUint32(raw[OffsetRelevance:OffsetRelevance+4], math.Float32bits(relevance))
	binary.BigEndian.PutUint32(raw[OffsetStability:OffsetStability+4], math.Float32bits(stability))
	crc32val := ComputeCRC32(raw[:len(raw)-TrailerSize])
	binary.BigEndian.PutUint32(raw[len(raw)-TrailerSize:], crc32val)
	return nil
}

// PatchAllMeta updates all mutable metadata fields in a raw ERF record in-place.
// Recomputes the CRC32 trailer. Does NOT touch the CRC16 (covers bytes 0-5 only).
// raw must be a mutable copy of the 0x01 record (Get() already returns a copy).
func PatchAllMeta(raw []byte, updatedAt, lastAccess time.Time, confidence, relevance, stability float32, accessCount uint32, state uint8) error {
	if len(raw) < VariableDataStart+TrailerSize {
		return errors.New("erf: record too short for PatchAllMeta")
	}
	binary.BigEndian.PutUint64(raw[OffsetUpdatedAt:OffsetUpdatedAt+8], uint64(updatedAt.UnixNano()))
	binary.BigEndian.PutUint64(raw[OffsetLastAccess:OffsetLastAccess+8], uint64(lastAccess.UnixNano()))
	binary.BigEndian.PutUint32(raw[OffsetConfidence:OffsetConfidence+4], math.Float32bits(confidence))
	binary.BigEndian.PutUint32(raw[OffsetRelevance:OffsetRelevance+4], math.Float32bits(relevance))
	binary.BigEndian.PutUint32(raw[OffsetStability:OffsetStability+4], math.Float32bits(stability))
	binary.BigEndian.PutUint32(raw[OffsetAccessCount:OffsetAccessCount+4], accessCount)
	raw[OffsetState] = state
	crc32val := ComputeCRC32(raw[:len(raw)-TrailerSize])
	binary.BigEndian.PutUint32(raw[len(raw)-TrailerSize:], crc32val)
	return nil
}

func PatchRestore(raw []byte, updatedAt time.Time, state, dedupMode uint8) error {
	if len(raw) < VariableDataStart+TrailerSize {
		return errors.New("erf: record too short for restore")
	}
	binary.BigEndian.PutUint64(raw[OffsetUpdatedAt:], uint64(updatedAt.UnixNano()))
	raw[OffsetState] = state
	raw[OffsetDedupMode] = dedupMode
	return PatchValidUntil(raw, time.Time{})
}

// GetValidUntil reads the ValidUntil field from a raw ERF record without a
// full decode. Returns the zero time (open / "current") when the raw field is
// zero — the legacy default — or when the record is too short.
func GetValidUntil(raw []byte) time.Time {
	if len(raw) < VariableDataStart+TrailerSize {
		return time.Time{}
	}
	rawUntil := binary.BigEndian.Uint64(raw[OffsetValidUntil : OffsetValidUntil+8])
	if rawUntil == 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(rawUntil))
}

// PatchValidUntil updates the ValidUntil field in a raw ERF record in-place and
// recomputes the CRC32 trailer. Does NOT touch the CRC16 (covers bytes 0-5 only).
// Passing the zero time clears the stamp (re-opens the record — the restore path).
// raw must be a mutable copy of the 0x01 record (Get() already returns a copy).
func PatchValidUntil(raw []byte, until time.Time) error {
	if len(raw) < VariableDataStart+TrailerSize {
		return errors.New("erf: record too short for PatchValidUntil")
	}
	var rawUntil uint64
	if !until.IsZero() {
		rawUntil = uint64(until.UnixNano())
	}
	binary.BigEndian.PutUint64(raw[OffsetValidUntil:OffsetValidUntil+8], rawUntil)
	crc32val := ComputeCRC32(raw[:len(raw)-TrailerSize])
	binary.BigEndian.PutUint32(raw[len(raw)-TrailerSize:], crc32val)
	return nil
}

// GetTrust reads the trust byte from a raw ERF record without a full decode.
// Returns 0x00 (unset/inferred) if the record is too short.
func GetTrust(raw []byte) uint8 {
	if len(raw) < VariableDataStart+TrailerSize {
		return 0x00
	}
	return raw[OffsetTrust]
}

// PatchTrust updates the trust byte in a raw ERF record in-place and
// recomputes the CRC32 trailer. Does NOT touch the CRC16 (covers bytes 0-5 only).
// raw must be a mutable copy of the 0x01 record (Get() already returns a copy).
func PatchTrust(raw []byte, trust uint8) error {
	if len(raw) < VariableDataStart+TrailerSize {
		return errors.New("erf: record too short for PatchTrust")
	}
	raw[OffsetTrust] = trust
	crc32val := ComputeCRC32(raw[:len(raw)-TrailerSize])
	binary.BigEndian.PutUint32(raw[len(raw)-TrailerSize:], crc32val)
	return nil
}
