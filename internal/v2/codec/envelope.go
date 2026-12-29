package codec

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
)

const (
	EnvelopeMagic0        byte   = 'M'
	EnvelopeMagic1        byte   = '2'
	EnvelopeHeaderLen     int    = 8
	EnvelopeTrailerLen    int    = 4
	EnvelopeOverheadBytes int    = EnvelopeHeaderLen + EnvelopeTrailerLen
	MaxPayloadLen         uint32 = 16 * 1024 * 1024
	MaxSingleRowBytes     int    = 2 * 1024 * 1024
	MaxLeaseOwnerBytes    int    = 4096
	MaxClaimTokenBytes    int    = 4096
	CurrentVersion        byte   = 1
)

const (
	KindNodeRoot           byte = 0x01
	KindMigrationRow       byte = 0x02
	KindImportProvenance   byte = 0x03
	KindVaultRegistration  byte = 0x04
	KindVaultConfig        byte = 0x05
	KindReplicationEntry   byte = 0x06
	KindReplicationMeta    byte = 0x07
	KindReplHalt           byte = 0x08
	KindReplChainProof     byte = 0x09
	KindHeaderV2           byte = 0x10
	KindBodyV2             byte = 0x11
	KindHardDeleteFence    byte = 0x12
	KindOwnerPointer       byte = 0x13
	KindDigestState        byte = 0x14
	KindProvenance         byte = 0x15
	KindAssocEdge          byte = 0x16
	KindLineageMember      byte = 0x17
	KindLineageHead        byte = 0x18
	KindSupersedeDecl      byte = 0x19
	KindLineageConflict    byte = 0x1A
	KindLineagePath        byte = 0x1B
	KindEntity             byte = 0x1C
	KindRelationship       byte = 0x1D
	KindCoOccurrence       byte = 0x1E
	KindSpaceSpec          byte = 0x1F
	KindVector             byte = 0x20
	KindActiveSpacePtr     byte = 0x21
	KindVaultStats         byte = 0x22
	KindDenseOrdinal       byte = 0x23
	KindRetiredBitmapPage  byte = 0x24
	KindFTSDocLedger       byte = 0x25
	KindFTSPosting         byte = 0x26
	KindFTSTermDF          byte = 0x27
	KindFTSStats           byte = 0x28
	KindChangedVectorDelta byte = 0x29
	KindOrderedVectorDelta byte = 0x2A
	KindIdempotencyReceipt byte = 0x2B
	KindAdvisoryLease      byte = 0x2C
	KindMarker             byte = 0x2D
	KindWorkJob            byte = 0x2E
	KindImportedFields     byte = 0x2F
)

func IsValidEnvelopeKind(kind byte) bool {
	return (kind >= KindNodeRoot && kind <= KindReplChainProof) ||
		(kind >= KindHeaderV2 && kind <= KindImportedFields)
}

func ValidateEnvelope(raw []byte) error {
	kind, ver, _, err := InspectEnvelope(raw)
	if err != nil {
		return err
	}
	if !IsValidEnvelopeKind(kind) {
		return ErrPrefixKindMismatch
	}
	if ver != CurrentVersion {
		return ErrUnsupportedVersion
	}
	return nil
}

var (
	ErrEnvelopeTooShort   = errors.New("codec: envelope too short")
	ErrBadMagic           = errors.New("codec: invalid M2 magic")
	ErrPayloadTooLarge    = errors.New("codec: payload exceeds 16 MiB limit")
	ErrLengthMismatch     = errors.New("codec: envelope length mismatch")
	ErrChecksumMismatch   = errors.New("codec: CRC32C checksum mismatch")
	ErrPrefixKindMismatch = errors.New("codec: unexpected envelope prefix kind")
	ErrUnsupportedVersion = errors.New("codec: unsupported envelope version")
	ErrMalformedPayload   = errors.New("codec: malformed payload")
	ErrBodyTooLarge       = errors.New("codec: body exceeds 16384 byte limit")
	ErrInvalidVector      = errors.New("codec: invalid vector")
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func EncodeEnvelope(prefixKind byte, version byte, payload []byte) ([]byte, error) {
	if uint64(len(payload)) > uint64(MaxPayloadLen) {
		return nil, ErrPayloadTooLarge
	}
	out := make([]byte, EnvelopeOverheadBytes+len(payload))
	out[0] = EnvelopeMagic0
	out[1] = EnvelopeMagic1
	out[2] = prefixKind
	out[3] = version
	binary.BigEndian.PutUint32(out[4:8], uint32(len(payload)))
	copy(out[8:8+len(payload)], payload)
	sum := crc32.Checksum(out[:8+len(payload)], crc32cTable)
	binary.BigEndian.PutUint32(out[8+len(payload):], sum)
	return out, nil
}

func InspectEnvelope(raw []byte) (byte, byte, []byte, error) {
	if len(raw) < EnvelopeOverheadBytes {
		return 0, 0, nil, ErrEnvelopeTooShort
	}
	if raw[0] != EnvelopeMagic0 || raw[1] != EnvelopeMagic1 {
		return 0, 0, nil, ErrBadMagic
	}
	payloadLen := binary.BigEndian.Uint32(raw[4:8])
	if payloadLen > MaxPayloadLen {
		return 0, 0, nil, ErrPayloadTooLarge
	}
	expectedTotal := EnvelopeOverheadBytes + int(payloadLen)
	if len(raw) != expectedTotal {
		return 0, 0, nil, ErrLengthMismatch
	}
	wantCRC := binary.BigEndian.Uint32(raw[EnvelopeHeaderLen+int(payloadLen):])
	gotCRC := crc32.Checksum(raw[:EnvelopeHeaderLen+int(payloadLen)], crc32cTable)
	if wantCRC != gotCRC {
		return 0, 0, nil, ErrChecksumMismatch
	}
	return raw[2], raw[3], raw[EnvelopeHeaderLen : EnvelopeHeaderLen+int(payloadLen)], nil
}

func DecodeEnvelope(raw []byte, expectedPrefixKind byte, expectedVersion byte) ([]byte, error) {
	kind, ver, payload, err := InspectEnvelope(raw)
	if err != nil {
		return nil, err
	}
	if kind != expectedPrefixKind {
		return nil, ErrPrefixKindMismatch
	}
	if ver != expectedVersion {
		return nil, ErrUnsupportedVersion
	}
	return payload, nil
}

func EncodeMarker() []byte {
	out, _ := EncodeEnvelope(KindMarker, CurrentVersion, nil)
	return out
}

func DecodeMarker(raw []byte) error {
	payload, err := DecodeEnvelope(raw, KindMarker, CurrentVersion)
	if err != nil {
		return err
	}
	if len(payload) != 0 {
		return ErrMalformedPayload
	}
	return nil
}

type binWriter struct {
	buf []byte
}

func newBinWriter(capHint int) *binWriter {
	return &binWriter{buf: make([]byte, 0, capHint)}
}

func (w *binWriter) u8(v uint8) {
	w.buf = append(w.buf, v)
}

func (w *binWriter) bool(v bool) {
	if v {
		w.buf = append(w.buf, 1)
	} else {
		w.buf = append(w.buf, 0)
	}
}

func (w *binWriter) u16(v uint16) {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	w.buf = append(w.buf, b[:]...)
}

func (w *binWriter) u32(v uint32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	w.buf = append(w.buf, b[:]...)
}

func (w *binWriter) u64(v uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	w.buf = append(w.buf, b[:]...)
}

func (w *binWriter) i64(v int64) {
	w.u64(uint64(v))
}

func (w *binWriter) f32(v float32) {
	w.u32(math.Float32bits(v))
}

func (w *binWriter) fixed16(v [16]byte) {
	w.buf = append(w.buf, v[:]...)
}

func (w *binWriter) fixed32(v [32]byte) {
	w.buf = append(w.buf, v[:]...)
}

func (w *binWriter) bytes(v []byte) {
	w.u32(uint32(len(v)))
	w.buf = append(w.buf, v...)
}

func (w *binWriter) str(s string) {
	w.u32(uint32(len(s)))
	w.buf = append(w.buf, s...)
}

func (w *binWriter) strSlice(xs []string) {
	w.u32(uint32(len(xs)))
	for _, s := range xs {
		w.str(s)
	}
}

func (w *binWriter) idSlice(xs [][16]byte) {
	w.u32(uint32(len(xs)))
	for _, id := range xs {
		w.fixed16(id)
	}
}

type binReader struct {
	b   []byte
	pos int
}

func newBinReader(b []byte) *binReader {
	return &binReader{b: b}
}

func (r *binReader) remaining() int {
	return len(r.b) - r.pos
}

func (r *binReader) finish() error {
	if r.pos != len(r.b) {
		return ErrMalformedPayload
	}
	return nil
}

func (r *binReader) u8() (uint8, error) {
	if r.remaining() < 1 {
		return 0, ErrMalformedPayload
	}
	v := r.b[r.pos]
	r.pos++
	return v, nil
}

func (r *binReader) bool() (bool, error) {
	v, err := r.u8()
	if err != nil {
		return false, err
	}
	if v > 1 {
		return false, ErrMalformedPayload
	}
	return v == 1, nil
}

func (r *binReader) u16() (uint16, error) {
	if r.remaining() < 2 {
		return 0, ErrMalformedPayload
	}
	v := binary.BigEndian.Uint16(r.b[r.pos : r.pos+2])
	r.pos += 2
	return v, nil
}

func (r *binReader) u32() (uint32, error) {
	if r.remaining() < 4 {
		return 0, ErrMalformedPayload
	}
	v := binary.BigEndian.Uint32(r.b[r.pos : r.pos+4])
	r.pos += 4
	return v, nil
}

func (r *binReader) u64() (uint64, error) {
	if r.remaining() < 8 {
		return 0, ErrMalformedPayload
	}
	v := binary.BigEndian.Uint64(r.b[r.pos : r.pos+8])
	r.pos += 8
	return v, nil
}

func (r *binReader) i64() (int64, error) {
	v, err := r.u64()
	return int64(v), err
}

func (r *binReader) f32() (float32, error) {
	v, err := r.u32()
	return math.Float32frombits(v), err
}

func (r *binReader) fixed16() ([16]byte, error) {
	var out [16]byte
	if r.remaining() < 16 {
		return out, ErrMalformedPayload
	}
	copy(out[:], r.b[r.pos:r.pos+16])
	r.pos += 16
	return out, nil
}

func (r *binReader) fixed32() ([32]byte, error) {
	var out [32]byte
	if r.remaining() < 32 {
		return out, ErrMalformedPayload
	}
	copy(out[:], r.b[r.pos:r.pos+32])
	r.pos += 32
	return out, nil
}

func (r *binReader) bytes() ([]byte, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	if int(n) < 0 || r.remaining() < int(n) {
		return nil, ErrMalformedPayload
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, n)
	copy(out, r.b[r.pos:r.pos+int(n)])
	r.pos += int(n)
	return out, nil
}

func (r *binReader) str() (string, error) {
	n, err := r.u32()
	if err != nil {
		return "", err
	}
	if int(n) < 0 || r.remaining() < int(n) {
		return "", ErrMalformedPayload
	}
	s := string(r.b[r.pos : r.pos+int(n)])
	r.pos += int(n)
	return s, nil
}

func (r *binReader) strSlice() ([]string, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()/4) {
		return nil, ErrMalformedPayload
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]string, n)
	for i := range out {
		s, err := r.str()
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

func (r *binReader) idSlice() ([][16]byte, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()/16) {
		return nil, ErrMalformedPayload
	}
	if n == 0 {
		return nil, nil
	}
	out := make([][16]byte, n)
	for i := range out {
		id, err := r.fixed16()
		if err != nil {
			return nil, err
		}
		out[i] = id
	}
	return out, nil
}
