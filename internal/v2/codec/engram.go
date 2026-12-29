package codec

import (
	"bytes"
	"encoding/binary"
	"io"
	"math/bits"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type LifecycleState uint8

const (
	StatePlanning    LifecycleState = 0x00
	StateActive      LifecycleState = 0x01
	StatePaused      LifecycleState = 0x02
	StateBlocked     LifecycleState = 0x03
	StateCompleted   LifecycleState = 0x04
	StateCancelled   LifecycleState = 0x05
	StateArchived    LifecycleState = 0x06
	StateSoftDeleted LifecycleState = 0x7F
)

func (s LifecycleState) IsRetired() bool {
	return s == StateSoftDeleted || s == StateArchived
}

type OwnershipKind uint8

const (
	OwnershipIndependent OwnershipKind = 0
	OwnershipContent     OwnershipKind = 1
	OwnershipUpsert      OwnershipKind = 2
	OwnershipFormer      OwnershipKind = 3
)

type TrustLevel uint8

const (
	TrustUnset     TrustLevel = 0x00
	TrustVerified  TrustLevel = 0x01
	TrustInferred  TrustLevel = 0x02
	TrustExternal  TrustLevel = 0x03
	TrustUntrusted TrustLevel = 0x04
)

type MemoryType uint8

const (
	TypeFact        MemoryType = 0
	TypeDecision    MemoryType = 1
	TypeObservation MemoryType = 2
	TypePreference  MemoryType = 3
	TypeIssue       MemoryType = 4
	TypeTask        MemoryType = 5
	TypeProcedure   MemoryType = 6
	TypeEvent       MemoryType = 7
	TypeGoal        MemoryType = 8
	TypeConstraint  MemoryType = 9
	TypeIdentity    MemoryType = 10
	TypeReference   MemoryType = 11
)

const (
	TimeMaskCreatedAt  uint8 = 1 << 0
	TimeMaskUpdatedAt  uint8 = 1 << 1
	TimeMaskLastAccess uint8 = 1 << 2
	TimeMaskValidFrom  uint8 = 1 << 3
	TimeMaskValidUntil uint8 = 1 << 4
	TimeMaskDeletedAt  uint8 = 1 << 5
)

type HeaderV2 struct {
	ID               [16]byte
	RecordRev        uint64
	BodyRev          uint64
	InputRev         uint64
	DenseOrdinal     uint64
	State            LifecycleState
	Ownership        OwnershipKind
	HasOwnerHash     bool
	OwnerHash        [32]byte
	Trust            TrustLevel
	MemoryType       MemoryType
	Classification   uint16
	TimePresenceMask uint8
	CreatedAtNs      int64
	UpdatedAtNs      int64
	LastAccessNs     int64
	ValidFromNs      int64
	ValidUntilNs     int64
	DeletedAtNs      int64
	AccessCount      uint32
	Confidence       float32
	Relevance        float32
	Stability        float32
	Importance       float32
	LineageID        [16]byte
	Concept          string
	CreatedBy        string
	Tags             []string
	Summary          string
	KeyPoints        []string
	TypeLabel        string
}

func (h *HeaderV2) HasCreatedAt() bool  { return h.TimePresenceMask&TimeMaskCreatedAt != 0 }
func (h *HeaderV2) HasUpdatedAt() bool  { return h.TimePresenceMask&TimeMaskUpdatedAt != 0 }
func (h *HeaderV2) HasLastAccess() bool { return h.TimePresenceMask&TimeMaskLastAccess != 0 }
func (h *HeaderV2) HasValidFrom() bool  { return h.TimePresenceMask&TimeMaskValidFrom != 0 }
func (h *HeaderV2) HasValidUntil() bool { return h.TimePresenceMask&TimeMaskValidUntil != 0 }
func (h *HeaderV2) HasDeletedAt() bool  { return h.TimePresenceMask&TimeMaskDeletedAt != 0 }

func (h *HeaderV2) SetCreatedAt(ns int64) {
	h.TimePresenceMask |= TimeMaskCreatedAt
	h.CreatedAtNs = ns
}

func (h *HeaderV2) SetUpdatedAt(ns int64) {
	h.TimePresenceMask |= TimeMaskUpdatedAt
	h.UpdatedAtNs = ns
}

func (h *HeaderV2) SetLastAccess(ns int64) {
	h.TimePresenceMask |= TimeMaskLastAccess
	h.LastAccessNs = ns
}

func (h *HeaderV2) SetValidFrom(ns int64) {
	h.TimePresenceMask |= TimeMaskValidFrom
	h.ValidFromNs = ns
}

func (h *HeaderV2) SetValidUntil(ns int64) {
	h.TimePresenceMask |= TimeMaskValidUntil
	h.ValidUntilNs = ns
}

func (h *HeaderV2) ClearValidUntil() {
	h.TimePresenceMask &^= TimeMaskValidUntil
	h.ValidUntilNs = 0
}

func (h *HeaderV2) SetDeletedAt(ns int64) {
	h.TimePresenceMask |= TimeMaskDeletedAt
	h.DeletedAtNs = ns
}

func (h *HeaderV2) ClearDeletedAt() {
	h.TimePresenceMask &^= TimeMaskDeletedAt
	h.DeletedAtNs = 0
}

func (h *HeaderV2) EffectiveValidFromNs() (int64, bool) {
	if h.HasValidFrom() {
		return h.ValidFromNs, true
	}
	if h.HasCreatedAt() {
		return h.CreatedAtNs, true
	}
	return 0, false
}

func (h *HeaderV2) ValidAt(tNs int64) bool {
	if from, ok := h.EffectiveValidFromNs(); ok && tNs < from {
		return false
	}
	if h.HasValidUntil() && tNs >= h.ValidUntilNs {
		return false
	}
	return true
}

func (h *HeaderV2) IsExpired(nowNs int64) bool {
	return h.HasValidUntil() && h.ValidUntilNs <= nowNs
}

func (h *HeaderV2) CarriesSupersessionSignature() bool {
	return h != nil && h.HasValidUntil()
}

func (h *HeaderV2) Clone() *HeaderV2 {
	if h == nil {
		return nil
	}
	cp := *h
	if h.Tags != nil {
		cp.Tags = make([]string, len(h.Tags))
		copy(cp.Tags, h.Tags)
	}
	if h.KeyPoints != nil {
		cp.KeyPoints = make([]string, len(h.KeyPoints))
		copy(cp.KeyPoints, h.KeyPoints)
	}
	return &cp
}

const (
	headerV2TimestampFieldCount = 6
	headerV2TimestampFieldBytes = 8
)

func headerV2ExceedsRowLimit(payloadLen int, timePresenceMask uint8) bool {
	missingTimestamps := headerV2TimestampFieldCount - bits.OnesCount8(timePresenceMask&0x3F)
	maxPayload := MaxSingleRowBytes - prefix.HeaderV2KeyLen - EnvelopeOverheadBytes - missingTimestamps*headerV2TimestampFieldBytes
	return payloadLen > maxPayload
}

func EncodeHeaderV2(h *HeaderV2) ([]byte, error) {
	if h == nil {
		return nil, ErrMalformedPayload
	}
	w := newBinWriter(256)
	w.fixed16(h.ID)
	w.u64(h.RecordRev)
	w.u64(h.BodyRev)
	w.u64(h.InputRev)
	w.u64(h.DenseOrdinal)
	w.u8(uint8(h.State))
	w.u8(uint8(h.Ownership))
	w.bool(h.HasOwnerHash)
	if h.HasOwnerHash {
		w.fixed32(h.OwnerHash)
	}
	w.u8(uint8(h.Trust))
	w.u8(uint8(h.MemoryType))
	w.u16(h.Classification)
	mask := h.TimePresenceMask & 0x3F
	w.u8(mask)
	if mask&TimeMaskCreatedAt != 0 {
		w.i64(h.CreatedAtNs)
	}
	if mask&TimeMaskUpdatedAt != 0 {
		w.i64(h.UpdatedAtNs)
	}
	if mask&TimeMaskLastAccess != 0 {
		w.i64(h.LastAccessNs)
	}
	if mask&TimeMaskValidFrom != 0 {
		w.i64(h.ValidFromNs)
	}
	if mask&TimeMaskValidUntil != 0 {
		w.i64(h.ValidUntilNs)
	}
	if mask&TimeMaskDeletedAt != 0 {
		w.i64(h.DeletedAtNs)
	}
	w.u32(h.AccessCount)
	w.f32(h.Confidence)
	w.f32(h.Relevance)
	w.f32(h.Stability)
	w.f32(h.Importance)
	w.fixed16(h.LineageID)
	w.str(h.Concept)
	w.str(h.CreatedBy)
	w.strSlice(h.Tags)
	w.str(h.Summary)
	w.strSlice(h.KeyPoints)
	w.str(h.TypeLabel)
	if headerV2ExceedsRowLimit(len(w.buf), mask) {
		return nil, ErrPayloadTooLarge
	}
	return EncodeEnvelope(KindHeaderV2, CurrentVersion, w.buf)
}

func DecodeHeaderV2(raw []byte) (*HeaderV2, error) {
	payload, err := DecodeEnvelope(raw, KindHeaderV2, CurrentVersion)
	if err != nil {
		return nil, err
	}
	r := newBinReader(payload)
	h := &HeaderV2{}
	if h.ID, err = r.fixed16(); err != nil {
		return nil, err
	}
	if h.RecordRev, err = r.u64(); err != nil {
		return nil, err
	}
	if h.BodyRev, err = r.u64(); err != nil {
		return nil, err
	}
	if h.InputRev, err = r.u64(); err != nil {
		return nil, err
	}
	if h.DenseOrdinal, err = r.u64(); err != nil {
		return nil, err
	}
	st, err := r.u8()
	if err != nil {
		return nil, err
	}
	h.State = LifecycleState(st)
	own, err := r.u8()
	if err != nil {
		return nil, err
	}
	h.Ownership = OwnershipKind(own)
	if h.HasOwnerHash, err = r.bool(); err != nil {
		return nil, err
	}
	if h.HasOwnerHash {
		if h.OwnerHash, err = r.fixed32(); err != nil {
			return nil, err
		}
	}
	tr, err := r.u8()
	if err != nil {
		return nil, err
	}
	h.Trust = TrustLevel(tr)
	mt, err := r.u8()
	if err != nil {
		return nil, err
	}
	h.MemoryType = MemoryType(mt)
	if h.Classification, err = r.u16(); err != nil {
		return nil, err
	}
	mask, err := r.u8()
	if err != nil {
		return nil, err
	}
	if mask&^uint8(0x3F) != 0 {
		return nil, ErrMalformedPayload
	}
	h.TimePresenceMask = mask
	if mask&TimeMaskCreatedAt != 0 {
		if h.CreatedAtNs, err = r.i64(); err != nil {
			return nil, err
		}
	}
	if mask&TimeMaskUpdatedAt != 0 {
		if h.UpdatedAtNs, err = r.i64(); err != nil {
			return nil, err
		}
	}
	if mask&TimeMaskLastAccess != 0 {
		if h.LastAccessNs, err = r.i64(); err != nil {
			return nil, err
		}
	}
	if mask&TimeMaskValidFrom != 0 {
		if h.ValidFromNs, err = r.i64(); err != nil {
			return nil, err
		}
	}
	if mask&TimeMaskValidUntil != 0 {
		if h.ValidUntilNs, err = r.i64(); err != nil {
			return nil, err
		}
	}
	if mask&TimeMaskDeletedAt != 0 {
		if h.DeletedAtNs, err = r.i64(); err != nil {
			return nil, err
		}
	}
	if h.AccessCount, err = r.u32(); err != nil {
		return nil, err
	}
	if h.Confidence, err = r.f32(); err != nil {
		return nil, err
	}
	if h.Relevance, err = r.f32(); err != nil {
		return nil, err
	}
	if h.Stability, err = r.f32(); err != nil {
		return nil, err
	}
	if h.Importance, err = r.f32(); err != nil {
		return nil, err
	}
	if h.LineageID, err = r.fixed16(); err != nil {
		return nil, err
	}
	if h.Concept, err = r.str(); err != nil {
		return nil, err
	}
	if h.CreatedBy, err = r.str(); err != nil {
		return nil, err
	}
	if h.Tags, err = r.strSlice(); err != nil {
		return nil, err
	}
	if h.Summary, err = r.str(); err != nil {
		return nil, err
	}
	if h.KeyPoints, err = r.strSlice(); err != nil {
		return nil, err
	}
	if h.TypeLabel, err = r.str(); err != nil {
		return nil, err
	}
	if err = r.finish(); err != nil {
		return nil, err
	}
	if headerV2ExceedsRowLimit(len(payload), h.TimePresenceMask) {
		return nil, ErrPayloadTooLarge
	}
	return h, nil
}

const (
	MaxBodyRawLen         uint32 = 16384
	BodyFlagZstd          uint8  = 1 << 0
	BodyCompressThreshold int    = 512
)

type BodyV2 struct {
	Compressed bool
	Content    []byte
}

var (
	zstdEncOnce sync.Once
	zstdEnc     *zstd.Encoder
	zstdEncErr  error
)

func bodyEncoder() (*zstd.Encoder, error) {
	zstdEncOnce.Do(func() {
		zstdEnc, zstdEncErr = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	})
	return zstdEnc, zstdEncErr
}

func EncodeBodyV2(content []byte, allowCompress bool) ([]byte, error) {
	if uint64(len(content)) > uint64(MaxBodyRawLen) {
		return nil, ErrBodyTooLarge
	}
	var flags uint8
	stored := content
	if allowCompress && len(content) >= BodyCompressThreshold {
		enc, err := bodyEncoder()
		if err != nil {
			return nil, err
		}
		compressed := enc.EncodeAll(content, nil)
		if len(compressed) < len(content) {
			flags |= BodyFlagZstd
			stored = compressed
		}
	}
	payload := make([]byte, 1+4+len(stored))
	payload[0] = flags
	binary.BigEndian.PutUint32(payload[1:5], uint32(len(content)))
	copy(payload[5:], stored)
	return EncodeEnvelope(KindBodyV2, CurrentVersion, payload)
}

func DecodeBodyV2(raw []byte) (BodyV2, error) {
	payload, err := DecodeEnvelope(raw, KindBodyV2, CurrentVersion)
	if err != nil {
		return BodyV2{}, err
	}
	if len(payload) < 5 {
		return BodyV2{}, ErrMalformedPayload
	}
	flags := payload[0]
	if flags&^BodyFlagZstd != 0 {
		return BodyV2{}, ErrMalformedPayload
	}
	rawLen := binary.BigEndian.Uint32(payload[1:5])
	if rawLen > MaxBodyRawLen {
		return BodyV2{}, ErrBodyTooLarge
	}
	data := payload[5:]
	if flags&BodyFlagZstd == 0 {
		if uint64(len(data)) != uint64(rawLen) {
			return BodyV2{}, ErrMalformedPayload
		}
		out := make([]byte, rawLen)
		copy(out, data)
		return BodyV2{Compressed: false, Content: out}, nil
	}
	var hdr zstd.Header
	if err := hdr.Decode(data); err != nil {
		return BodyV2{}, ErrMalformedPayload
	}
	if hdr.HasFCS && hdr.FrameContentSize > uint64(MaxBodyRawLen) {
		return BodyV2{}, ErrBodyTooLarge
	}
	if hdr.WindowSize > uint64(MaxBodyRawLen)*4 {
		return BodyV2{}, ErrBodyTooLarge
	}
	zr, err := zstd.NewReader(bytes.NewReader(data), zstd.WithDecoderMaxWindow(uint64(MaxBodyRawLen)*4), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return BodyV2{}, err
	}
	defer zr.Close()
	limited := io.LimitReader(zr, int64(MaxBodyRawLen)+1)
	decoded, err := io.ReadAll(limited)
	if err != nil {
		return BodyV2{}, ErrMalformedPayload
	}
	if uint64(len(decoded)) > uint64(MaxBodyRawLen) {
		return BodyV2{}, ErrBodyTooLarge
	}
	if uint64(len(decoded)) != uint64(rawLen) {
		return BodyV2{}, ErrMalformedPayload
	}
	return BodyV2{Compressed: true, Content: decoded}, nil
}

type HardDeleteFence struct {
	DeletedAtNs int64
	FinalRev    uint64
}

func EncodeHardDeleteFence(f HardDeleteFence) ([]byte, error) {
	w := newBinWriter(16)
	w.i64(f.DeletedAtNs)
	w.u64(f.FinalRev)
	return EncodeEnvelope(KindHardDeleteFence, CurrentVersion, w.buf)
}

func DecodeHardDeleteFence(raw []byte) (HardDeleteFence, error) {
	payload, err := DecodeEnvelope(raw, KindHardDeleteFence, CurrentVersion)
	if err != nil {
		return HardDeleteFence{}, err
	}
	r := newBinReader(payload)
	var f HardDeleteFence
	if f.DeletedAtNs, err = r.i64(); err != nil {
		return HardDeleteFence{}, err
	}
	if f.FinalRev, err = r.u64(); err != nil {
		return HardDeleteFence{}, err
	}
	if err = r.finish(); err != nil {
		return HardDeleteFence{}, err
	}
	return f, nil
}

type OwnerPointer struct {
	OwnerID [16]byte
}

func EncodeOwnerPointer(p OwnerPointer) ([]byte, error) {
	w := newBinWriter(16)
	w.fixed16(p.OwnerID)
	return EncodeEnvelope(KindOwnerPointer, CurrentVersion, w.buf)
}

func DecodeOwnerPointer(raw []byte) (OwnerPointer, error) {
	payload, err := DecodeEnvelope(raw, KindOwnerPointer, CurrentVersion)
	if err != nil {
		return OwnerPointer{}, err
	}
	r := newBinReader(payload)
	var p OwnerPointer
	if p.OwnerID, err = r.fixed16(); err != nil {
		return OwnerPointer{}, err
	}
	if err = r.finish(); err != nil {
		return OwnerPointer{}, err
	}
	return p, nil
}

const (
	DigestStatusApplied uint8 = 1
	DigestStatusRetired uint8 = 2
	DigestStatusFailed  uint8 = 3
)

type DigestState struct {
	Stage             uint8
	InputRev          uint64
	StageRev          uint64
	Status            uint8
	UpdatedAtNs       int64
	ProviderGen       uint64
	ClaimToken        string
	LeaderTerm        uint64
	Detail            string
	FencedInputRev    uint64
	FencedProviderGen uint64
	FencedLeaderTerm  uint64
	FencedClaimToken  string
}

const (
	digestStateFixedPayloadBytes = 1 + 8 + 8 + 1 + 8 + 8 + 4 + 8 + 4 + 8 + 8 + 8 + 4
	MaxDigestDetailBytes         = MaxSingleRowBytes - prefix.DigestStateKeyLen - EnvelopeOverheadBytes - digestStateFixedPayloadBytes - 2*MaxClaimTokenBytes
)

func EncodeDigestState(d DigestState) ([]byte, error) {
	if len(d.ClaimToken) > MaxClaimTokenBytes || len(d.FencedClaimToken) > MaxClaimTokenBytes || len(d.Detail) > MaxDigestDetailBytes {
		return nil, ErrPayloadTooLarge
	}
	w := newBinWriter(100 + len(d.ClaimToken) + len(d.Detail) + len(d.FencedClaimToken))
	w.u8(d.Stage)
	w.u64(d.InputRev)
	w.u64(d.StageRev)
	w.u8(d.Status)
	w.i64(d.UpdatedAtNs)
	w.u64(d.ProviderGen)
	w.str(d.ClaimToken)
	w.u64(d.LeaderTerm)
	w.str(d.Detail)
	w.u64(d.FencedInputRev)
	w.u64(d.FencedProviderGen)
	w.u64(d.FencedLeaderTerm)
	w.str(d.FencedClaimToken)
	return EncodeEnvelope(KindDigestState, CurrentVersion, w.buf)
}

func DecodeDigestState(raw []byte) (DigestState, error) {
	payload, err := DecodeEnvelope(raw, KindDigestState, CurrentVersion)
	if err != nil {
		return DigestState{}, err
	}
	r := newBinReader(payload)
	var d DigestState
	if d.Stage, err = r.u8(); err != nil {
		return DigestState{}, err
	}
	if d.InputRev, err = r.u64(); err != nil {
		return DigestState{}, err
	}
	if d.StageRev, err = r.u64(); err != nil {
		return DigestState{}, err
	}
	if d.Status, err = r.u8(); err != nil {
		return DigestState{}, err
	}
	if d.UpdatedAtNs, err = r.i64(); err != nil {
		return DigestState{}, err
	}
	if d.ProviderGen, err = r.u64(); err != nil {
		return DigestState{}, err
	}
	if d.ClaimToken, err = r.str(); err != nil {
		return DigestState{}, err
	}
	if len(d.ClaimToken) > MaxClaimTokenBytes {
		return DigestState{}, ErrPayloadTooLarge
	}
	if d.LeaderTerm, err = r.u64(); err != nil {
		return DigestState{}, err
	}
	if d.Detail, err = r.str(); err != nil {
		return DigestState{}, err
	}
	if len(d.Detail) > MaxDigestDetailBytes {
		return DigestState{}, ErrPayloadTooLarge
	}
	if d.FencedInputRev, err = r.u64(); err != nil {
		return DigestState{}, err
	}
	if d.FencedProviderGen, err = r.u64(); err != nil {
		return DigestState{}, err
	}
	if d.FencedLeaderTerm, err = r.u64(); err != nil {
		return DigestState{}, err
	}
	if d.FencedClaimToken, err = r.str(); err != nil {
		return DigestState{}, err
	}
	if len(d.FencedClaimToken) > MaxClaimTokenBytes {
		return DigestState{}, ErrPayloadTooLarge
	}
	if err = r.finish(); err != nil {
		return DigestState{}, err
	}
	return d, nil
}

type ProvenanceRecord struct {
	Event        string
	LineageID    [16]byte
	PredID       [16]byte
	SuccID       [16]byte
	Actor        string
	RecordedAtNs int64
	Detail       string
}

func EncodeProvenance(p ProvenanceRecord) ([]byte, error) {
	w := newBinWriter(80 + len(p.Event) + len(p.Actor) + len(p.Detail))
	w.str(p.Event)
	w.fixed16(p.LineageID)
	w.fixed16(p.PredID)
	w.fixed16(p.SuccID)
	w.str(p.Actor)
	w.i64(p.RecordedAtNs)
	w.str(p.Detail)
	return EncodeEnvelope(KindProvenance, CurrentVersion, w.buf)
}

func DecodeProvenance(raw []byte) (ProvenanceRecord, error) {
	payload, err := DecodeEnvelope(raw, KindProvenance, CurrentVersion)
	if err != nil {
		return ProvenanceRecord{}, err
	}
	r := newBinReader(payload)
	var p ProvenanceRecord
	if p.Event, err = r.str(); err != nil {
		return ProvenanceRecord{}, err
	}
	if p.LineageID, err = r.fixed16(); err != nil {
		return ProvenanceRecord{}, err
	}
	if p.PredID, err = r.fixed16(); err != nil {
		return ProvenanceRecord{}, err
	}
	if p.SuccID, err = r.fixed16(); err != nil {
		return ProvenanceRecord{}, err
	}
	if p.Actor, err = r.str(); err != nil {
		return ProvenanceRecord{}, err
	}
	if p.RecordedAtNs, err = r.i64(); err != nil {
		return ProvenanceRecord{}, err
	}
	if p.Detail, err = r.str(); err != nil {
		return ProvenanceRecord{}, err
	}
	if err = r.finish(); err != nil {
		return ProvenanceRecord{}, err
	}
	return p, nil
}

const (
	EnrichFieldSummary       uint16 = 1 << 0
	EnrichFieldKeyPoints     uint16 = 1 << 1
	EnrichFieldTags          uint16 = 1 << 2
	EnrichFieldMemoryType    uint16 = 1 << 3
	EnrichFieldTypeLabel     uint16 = 1 << 4
	EnrichFieldEntities      uint16 = 1 << 5
	EnrichFieldRelationships uint16 = 1 << 6
)

type WorkJob struct {
	Stage             uint8
	SpaceID           [32]byte
	EngramID          [16]byte
	InputRev          uint64
	ClaimToken        string
	ProviderGen       uint64
	LeaderTerm        uint64
	ClaimedAtNs       int64
	DueAtNs           int64
	InvalidatedFields uint16
}

func EncodeWorkJob(j WorkJob) ([]byte, error) {
	if len(j.ClaimToken) > MaxClaimTokenBytes {
		return nil, ErrPayloadTooLarge
	}
	w := newBinWriter(106 + len(j.ClaimToken))
	w.u8(j.Stage)
	w.fixed32(j.SpaceID)
	w.fixed16(j.EngramID)
	w.u64(j.InputRev)
	w.str(j.ClaimToken)
	w.u64(j.ProviderGen)
	w.u64(j.LeaderTerm)
	w.i64(j.ClaimedAtNs)
	w.i64(j.DueAtNs)
	w.u16(j.InvalidatedFields)
	return EncodeEnvelope(KindWorkJob, CurrentVersion, w.buf)
}

func DecodeWorkJob(raw []byte) (WorkJob, error) {
	payload, err := DecodeEnvelope(raw, KindWorkJob, CurrentVersion)
	if err != nil {
		return WorkJob{}, err
	}
	r := newBinReader(payload)
	var j WorkJob
	if j.Stage, err = r.u8(); err != nil {
		return WorkJob{}, err
	}
	if j.SpaceID, err = r.fixed32(); err != nil {
		return WorkJob{}, err
	}
	if j.EngramID, err = r.fixed16(); err != nil {
		return WorkJob{}, err
	}
	if j.InputRev, err = r.u64(); err != nil {
		return WorkJob{}, err
	}
	if j.ClaimToken, err = r.str(); err != nil {
		return WorkJob{}, err
	}
	if len(j.ClaimToken) > MaxClaimTokenBytes {
		return WorkJob{}, ErrPayloadTooLarge
	}
	if j.ProviderGen, err = r.u64(); err != nil {
		return WorkJob{}, err
	}
	if j.LeaderTerm, err = r.u64(); err != nil {
		return WorkJob{}, err
	}
	if j.ClaimedAtNs, err = r.i64(); err != nil {
		return WorkJob{}, err
	}
	if j.DueAtNs, err = r.i64(); err != nil {
		return WorkJob{}, err
	}
	if j.InvalidatedFields, err = r.u16(); err != nil {
		return WorkJob{}, err
	}
	if err = r.finish(); err != nil {
		return WorkJob{}, err
	}
	return j, nil
}
