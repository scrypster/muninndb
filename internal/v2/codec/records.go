package codec

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/bits"

	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type VectorOrigin uint8

const (
	VectorOriginCaller             VectorOrigin = 1
	VectorOriginGenerated          VectorOrigin = 2
	VectorOriginLegacyUnattributed VectorOrigin = 3
)

type VectorCodec uint8

const (
	VectorCodecRawFloat32       VectorCodec = 1
	VectorCodecLegacyInt8Affine VectorCodec = 2
)

type Vector struct {
	InputRev  uint64
	VectorSeq uint64
	Origin    VectorOrigin
	Dim       uint16
	Codec     VectorCodec
	Float32   []float32
	Scale     float32
	Offset    float32
	Int8      []int8
}

func (v Vector) Validate() error {
	if v.Dim == 0 {
		return ErrInvalidVector
	}
	switch v.Origin {
	case VectorOriginCaller, VectorOriginGenerated, VectorOriginLegacyUnattributed:
	default:
		return ErrInvalidVector
	}
	switch v.Codec {
	case VectorCodecRawFloat32:
		if len(v.Float32) != int(v.Dim) {
			return ErrInvalidVector
		}
		var normSq float64
		for _, f := range v.Float32 {
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				return ErrInvalidVector
			}
			normSq += float64(f) * float64(f)
		}
		if normSq <= 0 || math.IsInf(normSq, 0) || math.IsNaN(normSq) {
			return ErrInvalidVector
		}
	case VectorCodecLegacyInt8Affine:
		if len(v.Int8) != int(v.Dim) {
			return ErrInvalidVector
		}
		if math.IsNaN(float64(v.Scale)) || math.IsInf(float64(v.Scale), 0) || math.IsNaN(float64(v.Offset)) || math.IsInf(float64(v.Offset), 0) {
			return ErrInvalidVector
		}
	default:
		return ErrInvalidVector
	}
	return nil
}

func (v Vector) ToFloat32() []float32 {
	if v.Codec == VectorCodecRawFloat32 {
		out := make([]float32, len(v.Float32))
		copy(out, v.Float32)
		return out
	}
	out := make([]float32, len(v.Int8))
	for i, q := range v.Int8 {
		out[i] = (float32(q)+128)*v.Scale + v.Offset
	}
	return out
}

func EncodeVector(v Vector) ([]byte, error) {
	if err := v.Validate(); err != nil {
		return nil, err
	}
	capHint := 24
	if v.Codec == VectorCodecRawFloat32 {
		capHint += int(v.Dim) * 4
	} else {
		capHint += 8 + int(v.Dim)
	}
	w := newBinWriter(capHint)
	w.u64(v.InputRev)
	w.u64(v.VectorSeq)
	w.u8(uint8(v.Origin))
	w.u16(v.Dim)
	w.u8(uint8(v.Codec))
	switch v.Codec {
	case VectorCodecRawFloat32:
		for _, f := range v.Float32 {
			w.f32(f)
		}
	case VectorCodecLegacyInt8Affine:
		w.f32(v.Scale)
		w.f32(v.Offset)
		for _, q := range v.Int8 {
			w.u8(uint8(q))
		}
	}
	return EncodeEnvelope(KindVector, CurrentVersion, w.buf)
}

func DecodeVector(raw []byte) (Vector, error) {
	payload, err := DecodeEnvelope(raw, KindVector, CurrentVersion)
	if err != nil {
		return Vector{}, err
	}
	r := newBinReader(payload)
	var v Vector
	if v.InputRev, err = r.u64(); err != nil {
		return Vector{}, err
	}
	if v.VectorSeq, err = r.u64(); err != nil {
		return Vector{}, err
	}
	orig, err := r.u8()
	if err != nil {
		return Vector{}, err
	}
	v.Origin = VectorOrigin(orig)
	if v.Dim, err = r.u16(); err != nil {
		return Vector{}, err
	}
	cd, err := r.u8()
	if err != nil {
		return Vector{}, err
	}
	v.Codec = VectorCodec(cd)
	switch v.Codec {
	case VectorCodecRawFloat32:
		if r.remaining() != int(v.Dim)*4 {
			return Vector{}, ErrMalformedPayload
		}
		v.Float32 = make([]float32, v.Dim)
		for i := range v.Float32 {
			if v.Float32[i], err = r.f32(); err != nil {
				return Vector{}, err
			}
		}
	case VectorCodecLegacyInt8Affine:
		if v.Scale, err = r.f32(); err != nil {
			return Vector{}, err
		}
		if v.Offset, err = r.f32(); err != nil {
			return Vector{}, err
		}
		if r.remaining() != int(v.Dim) {
			return Vector{}, ErrMalformedPayload
		}
		v.Int8 = make([]int8, v.Dim)
		for i := range v.Int8 {
			b, err := r.u8()
			if err != nil {
				return Vector{}, err
			}
			v.Int8[i] = int8(b)
		}
	default:
		return Vector{}, ErrInvalidVector
	}
	if err = r.finish(); err != nil {
		return Vector{}, err
	}
	if err = v.Validate(); err != nil {
		return Vector{}, err
	}
	return v, nil
}

type RelType uint16

const (
	RelCoActivated      RelType = 0x0000
	RelSupports         RelType = 0x0001
	RelContradicts      RelType = 0x0002
	RelDependsOn        RelType = 0x0003
	RelSupersedes       RelType = 0x0004
	RelRelatesTo        RelType = 0x0005
	RelIsPartOf         RelType = 0x0006
	RelCauses           RelType = 0x0007
	RelPrecededBy       RelType = 0x0008
	RelFollowedBy       RelType = 0x0009
	RelCreatedByPerson  RelType = 0x000A
	RelBelongsToProject RelType = 0x000B
	RelReferences       RelType = 0x000C
	RelImplements       RelType = 0x000D
	RelBlocks           RelType = 0x000E
	RelResolves         RelType = 0x000F
	RelRefines          RelType = 0x0010
	RelUserDefined      RelType = 0x8000
)

func (r RelType) IsSymmetric() bool {
	switch r {
	case RelCoActivated, RelRelatesTo, RelContradicts:
		return true
	default:
		return false
	}
}

func (r RelType) BidirectionalForRanking() bool {
	return r.IsSymmetric() || r >= RelUserDefined
}

const (
	AssocTimeCreated       uint8 = 1 << 0
	AssocTimeLastActivated uint8 = 1 << 1
	AssocTimeRestored      uint8 = 1 << 2
)

type AssocEdge struct {
	RelType           RelType
	Weight            float32
	Confidence        float32
	PeakWeight        float32
	CoActivationCount uint32
	TimePresenceMask  uint8
	CreatedAtNs       int64
	LastActivatedAtNs int64
	RestoredAtNs      int64
}

func EncodeAssocEdge(e AssocEdge) ([]byte, error) {
	w := newBinWriter(48)
	w.u16(uint16(e.RelType))
	w.f32(e.Weight)
	w.f32(e.Confidence)
	w.f32(e.PeakWeight)
	w.u32(e.CoActivationCount)
	mask := e.TimePresenceMask & 0x07
	w.u8(mask)
	if mask&AssocTimeCreated != 0 {
		w.i64(e.CreatedAtNs)
	}
	if mask&AssocTimeLastActivated != 0 {
		w.i64(e.LastActivatedAtNs)
	}
	if mask&AssocTimeRestored != 0 {
		w.i64(e.RestoredAtNs)
	}
	return EncodeEnvelope(KindAssocEdge, CurrentVersion, w.buf)
}

func DecodeAssocEdge(raw []byte) (AssocEdge, error) {
	payload, err := DecodeEnvelope(raw, KindAssocEdge, CurrentVersion)
	if err != nil {
		return AssocEdge{}, err
	}
	r := newBinReader(payload)
	var e AssocEdge
	rt, err := r.u16()
	if err != nil {
		return AssocEdge{}, err
	}
	e.RelType = RelType(rt)
	if e.Weight, err = r.f32(); err != nil {
		return AssocEdge{}, err
	}
	if e.Confidence, err = r.f32(); err != nil {
		return AssocEdge{}, err
	}
	if e.PeakWeight, err = r.f32(); err != nil {
		return AssocEdge{}, err
	}
	if e.CoActivationCount, err = r.u32(); err != nil {
		return AssocEdge{}, err
	}
	mask, err := r.u8()
	if err != nil {
		return AssocEdge{}, err
	}
	if mask&^uint8(0x07) != 0 {
		return AssocEdge{}, ErrMalformedPayload
	}
	e.TimePresenceMask = mask
	if mask&AssocTimeCreated != 0 {
		if e.CreatedAtNs, err = r.i64(); err != nil {
			return AssocEdge{}, err
		}
	}
	if mask&AssocTimeLastActivated != 0 {
		if e.LastActivatedAtNs, err = r.i64(); err != nil {
			return AssocEdge{}, err
		}
	}
	if mask&AssocTimeRestored != 0 {
		if e.RestoredAtNs, err = r.i64(); err != nil {
			return AssocEdge{}, err
		}
	}
	if err = r.finish(); err != nil {
		return AssocEdge{}, err
	}
	return e, nil
}

type LineageHeadState uint8

const (
	LineageStateClean      LineageHeadState = 0
	LineageStateConflicted LineageHeadState = 1
)

type SupersedeKind uint8

const (
	SupersedeKindEvolve      SupersedeKind = 1
	SupersedeKindConsolidate SupersedeKind = 2
	SupersedeKindLink        SupersedeKind = 3
	SupersedeKindInline      SupersedeKind = 4
)

type ConflictKind uint8

const (
	ConflictMultiSuccessorFork ConflictKind = 1
	ConflictCycle              ConflictKind = 2
)

type LineageMember struct {
	LineageID [16]byte
	Order     uint64
	MemberRev uint64
}

func EncodeLineageMember(m LineageMember) ([]byte, error) {
	w := newBinWriter(32)
	w.fixed16(m.LineageID)
	w.u64(m.Order)
	w.u64(m.MemberRev)
	return EncodeEnvelope(KindLineageMember, CurrentVersion, w.buf)
}

func DecodeLineageMember(raw []byte) (LineageMember, error) {
	payload, err := DecodeEnvelope(raw, KindLineageMember, CurrentVersion)
	if err != nil {
		return LineageMember{}, err
	}
	r := newBinReader(payload)
	var m LineageMember
	if m.LineageID, err = r.fixed16(); err != nil {
		return LineageMember{}, err
	}
	if m.Order, err = r.u64(); err != nil {
		return LineageMember{}, err
	}
	if m.MemberRev, err = r.u64(); err != nil {
		return LineageMember{}, err
	}
	if err = r.finish(); err != nil {
		return LineageMember{}, err
	}
	return m, nil
}

type LineageHead struct {
	LineageID     [16]byte
	CanonicalHead [16]byte
	HeadRev       uint64
	State         LineageHeadState
	MemberCount   uint64
	NextOrder     uint64
}

func EncodeLineageHead(h LineageHead) ([]byte, error) {
	w := newBinWriter(64)
	w.fixed16(h.LineageID)
	w.fixed16(h.CanonicalHead)
	w.u64(h.HeadRev)
	w.u8(uint8(h.State))
	w.u64(h.MemberCount)
	w.u64(h.NextOrder)
	return EncodeEnvelope(KindLineageHead, CurrentVersion, w.buf)
}

func DecodeLineageHead(raw []byte) (LineageHead, error) {
	payload, err := DecodeEnvelope(raw, KindLineageHead, CurrentVersion)
	if err != nil {
		return LineageHead{}, err
	}
	r := newBinReader(payload)
	var h LineageHead
	if h.LineageID, err = r.fixed16(); err != nil {
		return LineageHead{}, err
	}
	if h.CanonicalHead, err = r.fixed16(); err != nil {
		return LineageHead{}, err
	}
	if h.HeadRev, err = r.u64(); err != nil {
		return LineageHead{}, err
	}
	st, err := r.u8()
	if err != nil {
		return LineageHead{}, err
	}
	h.State = LineageHeadState(st)
	if h.MemberCount, err = r.u64(); err != nil {
		return LineageHead{}, err
	}
	if h.NextOrder, err = r.u64(); err != nil {
		return LineageHead{}, err
	}
	if err = r.finish(); err != nil {
		return LineageHead{}, err
	}
	return h, nil
}

type SupersedeDecl struct {
	PredID       [16]byte
	SuccID       [16]byte
	LineageID    [16]byte
	Kind         SupersedeKind
	DeclaredAtNs int64
	Reason       string
}

func EncodeSupersedeDecl(d SupersedeDecl) ([]byte, error) {
	w := newBinWriter(80 + len(d.Reason))
	w.fixed16(d.PredID)
	w.fixed16(d.SuccID)
	w.fixed16(d.LineageID)
	w.u8(uint8(d.Kind))
	w.i64(d.DeclaredAtNs)
	w.str(d.Reason)
	return EncodeEnvelope(KindSupersedeDecl, CurrentVersion, w.buf)
}

func DecodeSupersedeDecl(raw []byte) (SupersedeDecl, error) {
	payload, err := DecodeEnvelope(raw, KindSupersedeDecl, CurrentVersion)
	if err != nil {
		return SupersedeDecl{}, err
	}
	r := newBinReader(payload)
	var d SupersedeDecl
	if d.PredID, err = r.fixed16(); err != nil {
		return SupersedeDecl{}, err
	}
	if d.SuccID, err = r.fixed16(); err != nil {
		return SupersedeDecl{}, err
	}
	if d.LineageID, err = r.fixed16(); err != nil {
		return SupersedeDecl{}, err
	}
	k, err := r.u8()
	if err != nil {
		return SupersedeDecl{}, err
	}
	d.Kind = SupersedeKind(k)
	if d.DeclaredAtNs, err = r.i64(); err != nil {
		return SupersedeDecl{}, err
	}
	if d.Reason, err = r.str(); err != nil {
		return SupersedeDecl{}, err
	}
	if err = r.finish(); err != nil {
		return SupersedeDecl{}, err
	}
	return d, nil
}

type LineageConflict struct {
	LineageID    [16]byte
	Kind         ConflictKind
	ForkPointID  [16]byte
	BranchIDs    [][16]byte
	DetectedAtNs int64
	Rev          uint64
}

func EncodeLineageConflict(c LineageConflict) ([]byte, error) {
	w := newBinWriter(64 + len(c.BranchIDs)*16)
	w.fixed16(c.LineageID)
	w.u8(uint8(c.Kind))
	w.fixed16(c.ForkPointID)
	w.idSlice(c.BranchIDs)
	w.i64(c.DetectedAtNs)
	w.u64(c.Rev)
	return EncodeEnvelope(KindLineageConflict, CurrentVersion, w.buf)
}

func DecodeLineageConflict(raw []byte) (LineageConflict, error) {
	payload, err := DecodeEnvelope(raw, KindLineageConflict, CurrentVersion)
	if err != nil {
		return LineageConflict{}, err
	}
	r := newBinReader(payload)
	var c LineageConflict
	if c.LineageID, err = r.fixed16(); err != nil {
		return LineageConflict{}, err
	}
	k, err := r.u8()
	if err != nil {
		return LineageConflict{}, err
	}
	c.Kind = ConflictKind(k)
	if c.ForkPointID, err = r.fixed16(); err != nil {
		return LineageConflict{}, err
	}
	if c.BranchIDs, err = r.idSlice(); err != nil {
		return LineageConflict{}, err
	}
	if c.DetectedAtNs, err = r.i64(); err != nil {
		return LineageConflict{}, err
	}
	if c.Rev, err = r.u64(); err != nil {
		return LineageConflict{}, err
	}
	if err = r.finish(); err != nil {
		return LineageConflict{}, err
	}
	return c, nil
}

type LineagePath struct {
	ParentIDs     [][16]byte
	HasValidFrom  bool
	ValidFromNs   int64
	HasValidUntil bool
	ValidUntilNs  int64
	State         LifecycleState
}

const (
	lineagePathFixedPayloadBytes = 4 + 1 + 8 + 8 + 1
	MaxLineagePathParents        = (MaxSingleRowBytes - prefix.LineagePathKeyLen - EnvelopeOverheadBytes - lineagePathFixedPayloadBytes) / prefix.ID16Len
)

func EncodeLineagePath(p LineagePath) ([]byte, error) {
	if len(p.ParentIDs) > MaxLineagePathParents {
		return nil, ErrPayloadTooLarge
	}
	w := newBinWriter(32 + len(p.ParentIDs)*16)
	w.idSlice(p.ParentIDs)
	var mask uint8
	if p.HasValidFrom {
		mask |= 1 << 0
	}
	if p.HasValidUntil {
		mask |= 1 << 1
	}
	w.u8(mask)
	if p.HasValidFrom {
		w.i64(p.ValidFromNs)
	}
	if p.HasValidUntil {
		w.i64(p.ValidUntilNs)
	}
	w.u8(uint8(p.State))
	return EncodeEnvelope(KindLineagePath, CurrentVersion, w.buf)
}

func DecodeLineagePath(raw []byte) (LineagePath, error) {
	payload, err := DecodeEnvelope(raw, KindLineagePath, CurrentVersion)
	if err != nil {
		return LineagePath{}, err
	}
	r := newBinReader(payload)
	var p LineagePath
	if p.ParentIDs, err = r.idSlice(); err != nil {
		return LineagePath{}, err
	}
	if len(p.ParentIDs) > MaxLineagePathParents {
		return LineagePath{}, ErrPayloadTooLarge
	}
	mask, err := r.u8()
	if err != nil {
		return LineagePath{}, err
	}
	if mask&^uint8(0x03) != 0 {
		return LineagePath{}, ErrMalformedPayload
	}
	p.HasValidFrom = mask&(1<<0) != 0
	p.HasValidUntil = mask&(1<<1) != 0
	if p.HasValidFrom {
		if p.ValidFromNs, err = r.i64(); err != nil {
			return LineagePath{}, err
		}
	}
	if p.HasValidUntil {
		if p.ValidUntilNs, err = r.i64(); err != nil {
			return LineagePath{}, err
		}
	}
	st, err := r.u8()
	if err != nil {
		return LineagePath{}, err
	}
	p.State = LifecycleState(st)
	if err = r.finish(); err != nil {
		return LineagePath{}, err
	}
	return p, nil
}

type VaultStats struct {
	Total       uint64
	Retired     uint64
	NextOrdinal uint64
	FTSVersion  uint8
}

func EncodeVaultStats(s VaultStats) ([]byte, error) {
	w := newBinWriter(25)
	w.u64(s.Total)
	w.u64(s.Retired)
	w.u64(s.NextOrdinal)
	w.u8(s.FTSVersion)
	return EncodeEnvelope(KindVaultStats, CurrentVersion, w.buf)
}

func DecodeVaultStats(raw []byte) (VaultStats, error) {
	payload, err := DecodeEnvelope(raw, KindVaultStats, CurrentVersion)
	if err != nil {
		return VaultStats{}, err
	}
	r := newBinReader(payload)
	var s VaultStats
	if s.Total, err = r.u64(); err != nil {
		return VaultStats{}, err
	}
	if s.Retired, err = r.u64(); err != nil {
		return VaultStats{}, err
	}
	if s.NextOrdinal, err = r.u64(); err != nil {
		return VaultStats{}, err
	}
	if s.FTSVersion, err = r.u8(); err != nil {
		return VaultStats{}, err
	}
	if err = r.finish(); err != nil {
		return VaultStats{}, err
	}
	return s, nil
}

func EncodeDenseOrdinal(ord uint64) ([]byte, error) {
	w := newBinWriter(8)
	w.u64(ord)
	return EncodeEnvelope(KindDenseOrdinal, CurrentVersion, w.buf)
}

func DecodeDenseOrdinal(raw []byte) (uint64, error) {
	payload, err := DecodeEnvelope(raw, KindDenseOrdinal, CurrentVersion)
	if err != nil {
		return 0, err
	}
	r := newBinReader(payload)
	ord, err := r.u64()
	if err != nil {
		return 0, err
	}
	if err = r.finish(); err != nil {
		return 0, err
	}
	return ord, nil
}

const (
	RetiredBitmapBitsPerPage  = 4096
	RetiredBitmapWordsPerPage = 64
	RetiredBitmapBytesPerPage = 512
)

type RetiredBitmapPage struct {
	Words [RetiredBitmapWordsPerPage]uint64
}

func RetiredPageAndBit(ordinal uint64) (uint64, uint16) {
	return ordinal / RetiredBitmapBitsPerPage, uint16(ordinal % RetiredBitmapBitsPerPage)
}

func (p *RetiredBitmapPage) Set(bit uint16) {
	if bit >= RetiredBitmapBitsPerPage {
		return
	}
	p.Words[bit/64] |= uint64(1) << (bit % 64)
}

func (p *RetiredBitmapPage) Clear(bit uint16) {
	if bit >= RetiredBitmapBitsPerPage {
		return
	}
	p.Words[bit/64] &^= uint64(1) << (bit % 64)
}

func (p *RetiredBitmapPage) Test(bit uint16) bool {
	if bit >= RetiredBitmapBitsPerPage {
		return false
	}
	return p.Words[bit/64]&(uint64(1)<<(bit%64)) != 0
}

func (p *RetiredBitmapPage) Count() int {
	var total int
	for _, w := range p.Words {
		total += bits.OnesCount64(w)
	}
	return total
}

func (p *RetiredBitmapPage) IsEmpty() bool {
	for _, w := range p.Words {
		if w != 0 {
			return false
		}
	}
	return true
}

func EncodeRetiredBitmapPage(p RetiredBitmapPage) ([]byte, error) {
	buf := make([]byte, RetiredBitmapBytesPerPage)
	for i, w := range p.Words {
		binary.LittleEndian.PutUint64(buf[i*8:(i+1)*8], w)
	}
	return EncodeEnvelope(KindRetiredBitmapPage, CurrentVersion, buf)
}

func DecodeRetiredBitmapPage(raw []byte) (RetiredBitmapPage, error) {
	payload, err := DecodeEnvelope(raw, KindRetiredBitmapPage, CurrentVersion)
	if err != nil {
		return RetiredBitmapPage{}, err
	}
	if len(payload) != RetiredBitmapBytesPerPage {
		return RetiredBitmapPage{}, ErrMalformedPayload
	}
	var p RetiredBitmapPage
	for i := range p.Words {
		p.Words[i] = binary.LittleEndian.Uint64(payload[i*8 : (i+1)*8])
	}
	return p, nil
}

type FTSTermEntry struct {
	Term        string
	FieldCounts [5]uint16
}

type FTSDocLedger struct {
	DocLen uint32
	Terms  []FTSTermEntry
}

func EncodeFTSDocLedger(l FTSDocLedger) ([]byte, error) {
	w := newBinWriter(16 + len(l.Terms)*20)
	w.u32(l.DocLen)
	w.u32(uint32(len(l.Terms)))
	for _, t := range l.Terms {
		w.str(t.Term)
		for i := 1; i <= 4; i++ {
			w.u16(t.FieldCounts[i])
		}
	}
	return EncodeEnvelope(KindFTSDocLedger, CurrentVersion, w.buf)
}

func DecodeFTSDocLedger(raw []byte) (FTSDocLedger, error) {
	payload, err := DecodeEnvelope(raw, KindFTSDocLedger, CurrentVersion)
	if err != nil {
		return FTSDocLedger{}, err
	}
	r := newBinReader(payload)
	var l FTSDocLedger
	if l.DocLen, err = r.u32(); err != nil {
		return FTSDocLedger{}, err
	}
	n, err := r.u32()
	if err != nil {
		return FTSDocLedger{}, err
	}
	if uint64(n) > uint64(r.remaining()/12) {
		return FTSDocLedger{}, ErrMalformedPayload
	}
	if n > 0 {
		l.Terms = make([]FTSTermEntry, n)
		for i := range l.Terms {
			if l.Terms[i].Term, err = r.str(); err != nil {
				return FTSDocLedger{}, err
			}
			for f := 1; f <= 4; f++ {
				if l.Terms[i].FieldCounts[f], err = r.u16(); err != nil {
					return FTSDocLedger{}, err
				}
			}
		}
	}
	if err = r.finish(); err != nil {
		return FTSDocLedger{}, err
	}
	return l, nil
}

type FTSPosting struct {
	TF     float32
	Field  uint8
	DocLen uint32
}

func EncodeFTSPosting(p FTSPosting) ([]byte, error) {
	w := newBinWriter(9)
	w.f32(p.TF)
	w.u8(p.Field)
	w.u32(p.DocLen)
	return EncodeEnvelope(KindFTSPosting, CurrentVersion, w.buf)
}

func DecodeFTSPosting(raw []byte) (FTSPosting, error) {
	payload, err := DecodeEnvelope(raw, KindFTSPosting, CurrentVersion)
	if err != nil {
		return FTSPosting{}, err
	}
	r := newBinReader(payload)
	var p FTSPosting
	if p.TF, err = r.f32(); err != nil {
		return FTSPosting{}, err
	}
	if p.Field, err = r.u8(); err != nil {
		return FTSPosting{}, err
	}
	if p.DocLen, err = r.u32(); err != nil {
		return FTSPosting{}, err
	}
	if err = r.finish(); err != nil {
		return FTSPosting{}, err
	}
	return p, nil
}

func EncodeFTSTermDF(df uint64) ([]byte, error) {
	w := newBinWriter(8)
	w.u64(df)
	return EncodeEnvelope(KindFTSTermDF, CurrentVersion, w.buf)
}

func DecodeFTSTermDF(raw []byte) (uint64, error) {
	payload, err := DecodeEnvelope(raw, KindFTSTermDF, CurrentVersion)
	if err != nil {
		return 0, err
	}
	r := newBinReader(payload)
	df, err := r.u64()
	if err != nil {
		return 0, err
	}
	if err = r.finish(); err != nil {
		return 0, err
	}
	return df, nil
}

type FTSStats struct {
	TotalDocs     uint64
	TotalTokenLen uint64
	VocabSize     uint64
}

func (s FTSStats) AvgDocLen() float64 {
	if s.TotalDocs == 0 || s.TotalTokenLen == 0 {
		return 1.0
	}
	return float64(s.TotalTokenLen) / float64(s.TotalDocs)
}

func EncodeFTSStats(s FTSStats) ([]byte, error) {
	w := newBinWriter(24)
	w.u64(s.TotalDocs)
	w.u64(s.TotalTokenLen)
	w.u64(s.VocabSize)
	return EncodeEnvelope(KindFTSStats, CurrentVersion, w.buf)
}

func DecodeFTSStats(raw []byte) (FTSStats, error) {
	payload, err := DecodeEnvelope(raw, KindFTSStats, CurrentVersion)
	if err != nil {
		return FTSStats{}, err
	}
	r := newBinReader(payload)
	var s FTSStats
	if s.TotalDocs, err = r.u64(); err != nil {
		return FTSStats{}, err
	}
	if s.TotalTokenLen, err = r.u64(); err != nil {
		return FTSStats{}, err
	}
	if s.VocabSize, err = r.u64(); err != nil {
		return FTSStats{}, err
	}
	if err = r.finish(); err != nil {
		return FTSStats{}, err
	}
	return s, nil
}

type EntityRecord struct {
	DisplayName, Source, State, MergedInto string
	Name                                   string
	EntityType                             string
	Confidence                             float32
	MentionCount                           uint64
	FirstSeenNs                            int64
	LastSeenNs                             int64
}

func EncodeEntityRecord(e EntityRecord) ([]byte, error) {
	w := newBinWriter(64 + len(e.Name) + len(e.EntityType))
	w.str(e.Name)
	w.str(e.EntityType)
	w.f32(e.Confidence)
	w.u64(e.MentionCount)
	w.i64(e.FirstSeenNs)
	w.i64(e.LastSeenNs)
	if e.DisplayName != "" || e.Source != "" || e.State != "" || e.MergedInto != "" {
		w.str(e.DisplayName)
		w.str(e.Source)
		w.str(e.State)
		w.str(e.MergedInto)
	}
	return EncodeEnvelope(KindEntity, CurrentVersion, w.buf)
}

func DecodeEntityRecord(raw []byte) (EntityRecord, error) {
	payload, err := DecodeEnvelope(raw, KindEntity, CurrentVersion)
	if err != nil {
		return EntityRecord{}, err
	}
	r := newBinReader(payload)
	var e EntityRecord
	if e.Name, err = r.str(); err != nil {
		return EntityRecord{}, err
	}
	if e.EntityType, err = r.str(); err != nil {
		return EntityRecord{}, err
	}
	if e.Confidence, err = r.f32(); err != nil {
		return EntityRecord{}, err
	}
	if e.MentionCount, err = r.u64(); err != nil {
		return EntityRecord{}, err
	}
	if e.FirstSeenNs, err = r.i64(); err != nil {
		return EntityRecord{}, err
	}
	if e.LastSeenNs, err = r.i64(); err != nil {
		return EntityRecord{}, err
	}
	if r.pos < len(r.b) {
		for _, field := range []*string{&e.DisplayName, &e.Source, &e.State, &e.MergedInto} {
			if *field, err = r.str(); err != nil {
				return EntityRecord{}, err
			}
		}
	}
	if err = r.finish(); err != nil {
		return EntityRecord{}, err
	}
	return e, nil
}

type RelationshipRecord struct {
	Source      string
	From        string
	Predicate   string
	To          string
	Confidence  float32
	CreatedAtNs int64
}

func EncodeRelationshipRecord(rel RelationshipRecord) ([]byte, error) {
	w := newBinWriter(48 + len(rel.From) + len(rel.Predicate) + len(rel.To))
	w.str(rel.From)
	w.str(rel.Predicate)
	w.str(rel.To)
	w.f32(rel.Confidence)
	w.i64(rel.CreatedAtNs)
	if rel.Source != "" {
		w.str(rel.Source)
	}
	return EncodeEnvelope(KindRelationship, CurrentVersion, w.buf)
}

func DecodeRelationshipRecord(raw []byte) (RelationshipRecord, error) {
	payload, err := DecodeEnvelope(raw, KindRelationship, CurrentVersion)
	if err != nil {
		return RelationshipRecord{}, err
	}
	r := newBinReader(payload)
	var rel RelationshipRecord
	if rel.From, err = r.str(); err != nil {
		return RelationshipRecord{}, err
	}
	if rel.Predicate, err = r.str(); err != nil {
		return RelationshipRecord{}, err
	}
	if rel.To, err = r.str(); err != nil {
		return RelationshipRecord{}, err
	}
	if rel.Confidence, err = r.f32(); err != nil {
		return RelationshipRecord{}, err
	}
	if rel.CreatedAtNs, err = r.i64(); err != nil {
		return RelationshipRecord{}, err
	}
	if r.pos < len(r.b) {
		if rel.Source, err = r.str(); err != nil {
			return RelationshipRecord{}, err
		}
	}
	if err = r.finish(); err != nil {
		return RelationshipRecord{}, err
	}
	return rel, nil
}

type CoOccurrence struct {
	Count       uint64
	FirstSeenNs int64
	LastSeenNs  int64
}

func EncodeCoOccurrence(c CoOccurrence) ([]byte, error) {
	w := newBinWriter(24)
	w.u64(c.Count)
	w.i64(c.FirstSeenNs)
	w.i64(c.LastSeenNs)
	return EncodeEnvelope(KindCoOccurrence, CurrentVersion, w.buf)
}

func DecodeCoOccurrence(raw []byte) (CoOccurrence, error) {
	payload, err := DecodeEnvelope(raw, KindCoOccurrence, CurrentVersion)
	if err != nil {
		return CoOccurrence{}, err
	}
	r := newBinReader(payload)
	var c CoOccurrence
	if c.Count, err = r.u64(); err != nil {
		return CoOccurrence{}, err
	}
	if c.FirstSeenNs, err = r.i64(); err != nil {
		return CoOccurrence{}, err
	}
	if c.LastSeenNs, err = r.i64(); err != nil {
		return CoOccurrence{}, err
	}
	if err = r.finish(); err != nil {
		return CoOccurrence{}, err
	}
	return c, nil
}

type SpaceSpec struct {
	Provider      string
	EndpointID    string
	Model         string
	ModelRev      string
	Dim           uint16
	Pooling       string
	QueryPrefix   string
	PassagePrefix string
	Truncation    string
	Normalization string
	Quantization  string
}

func (s SpaceSpec) IsDimensionStub() bool {
	return s.Dim > 0 &&
		s.Provider == "" &&
		s.EndpointID == "" &&
		s.Model == "" &&
		s.ModelRev == "" &&
		s.Pooling == "" &&
		s.QueryPrefix == "" &&
		s.PassagePrefix == "" &&
		s.Truncation == "" &&
		s.Normalization == "" &&
		s.Quantization == ""
}

func (s SpaceSpec) SpaceID() [32]byte {
	w := newBinWriter(128)
	w.str(s.Provider)
	w.str(s.EndpointID)
	w.str(s.Model)
	w.str(s.ModelRev)
	w.u16(s.Dim)
	w.str(s.Pooling)
	w.str(s.QueryPrefix)
	w.str(s.PassagePrefix)
	w.str(s.Truncation)
	w.str(s.Normalization)
	w.str(s.Quantization)
	return sha256.Sum256(w.buf)
}

func EncodeSpaceSpec(s SpaceSpec) ([]byte, error) {
	if s.Dim == 0 {
		return nil, ErrInvalidVector
	}
	w := newBinWriter(128)
	w.str(s.Provider)
	w.str(s.EndpointID)
	w.str(s.Model)
	w.str(s.ModelRev)
	w.u16(s.Dim)
	w.str(s.Pooling)
	w.str(s.QueryPrefix)
	w.str(s.PassagePrefix)
	w.str(s.Truncation)
	w.str(s.Normalization)
	w.str(s.Quantization)
	return EncodeEnvelope(KindSpaceSpec, CurrentVersion, w.buf)
}

func DecodeSpaceSpec(raw []byte) (SpaceSpec, error) {
	payload, err := DecodeEnvelope(raw, KindSpaceSpec, CurrentVersion)
	if err != nil {
		return SpaceSpec{}, err
	}
	r := newBinReader(payload)
	var s SpaceSpec
	if s.Provider, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.EndpointID, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.Model, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.ModelRev, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.Dim, err = r.u16(); err != nil {
		return SpaceSpec{}, err
	}
	if s.Dim == 0 {
		return SpaceSpec{}, ErrInvalidVector
	}
	if s.Pooling, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.QueryPrefix, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.PassagePrefix, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.Truncation, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.Normalization, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if s.Quantization, err = r.str(); err != nil {
		return SpaceSpec{}, err
	}
	if err = r.finish(); err != nil {
		return SpaceSpec{}, err
	}
	return s, nil
}

type ActiveSpacePtr struct {
	HasServing      bool
	ServingSpaceID  [32]byte
	HasDesired      bool
	DesiredSpaceID  [32]byte
	HasPrevious     bool
	PreviousSpaceID [32]byte
	Epoch           uint64
	UpdatedAtNs     int64
}

func EncodeActiveSpacePtr(p ActiveSpacePtr) ([]byte, error) {
	w := newBinWriter(120)
	var mask uint8
	if p.HasServing {
		mask |= 1 << 0
	}
	if p.HasDesired {
		mask |= 1 << 1
	}
	if p.HasPrevious {
		mask |= 1 << 2
	}
	w.u8(mask)
	if p.HasServing {
		w.fixed32(p.ServingSpaceID)
	}
	if p.HasDesired {
		w.fixed32(p.DesiredSpaceID)
	}
	if p.HasPrevious {
		w.fixed32(p.PreviousSpaceID)
	}
	w.u64(p.Epoch)
	w.i64(p.UpdatedAtNs)
	return EncodeEnvelope(KindActiveSpacePtr, CurrentVersion, w.buf)
}

func DecodeActiveSpacePtr(raw []byte) (ActiveSpacePtr, error) {
	payload, err := DecodeEnvelope(raw, KindActiveSpacePtr, CurrentVersion)
	if err != nil {
		return ActiveSpacePtr{}, err
	}
	r := newBinReader(payload)
	var p ActiveSpacePtr
	mask, err := r.u8()
	if err != nil {
		return ActiveSpacePtr{}, err
	}
	if mask&^uint8(0x07) != 0 {
		return ActiveSpacePtr{}, ErrMalformedPayload
	}
	p.HasServing = mask&(1<<0) != 0
	p.HasDesired = mask&(1<<1) != 0
	p.HasPrevious = mask&(1<<2) != 0
	if p.HasServing {
		if p.ServingSpaceID, err = r.fixed32(); err != nil {
			return ActiveSpacePtr{}, err
		}
	}
	if p.HasDesired {
		if p.DesiredSpaceID, err = r.fixed32(); err != nil {
			return ActiveSpacePtr{}, err
		}
	}
	if p.HasPrevious {
		if p.PreviousSpaceID, err = r.fixed32(); err != nil {
			return ActiveSpacePtr{}, err
		}
	}
	if p.Epoch, err = r.u64(); err != nil {
		return ActiveSpacePtr{}, err
	}
	if p.UpdatedAtNs, err = r.i64(); err != nil {
		return ActiveSpacePtr{}, err
	}
	if err = r.finish(); err != nil {
		return ActiveSpacePtr{}, err
	}
	return p, nil
}

type VectorDeltaOp uint8

const (
	VectorDeltaUpsert VectorDeltaOp = 1
	VectorDeltaDelete VectorDeltaOp = 2
)

type ChangedVectorDelta struct {
	VectorSeq uint64
	Op        VectorDeltaOp
}

func EncodeChangedVectorDelta(d ChangedVectorDelta) ([]byte, error) {
	w := newBinWriter(9)
	w.u64(d.VectorSeq)
	w.u8(uint8(d.Op))
	return EncodeEnvelope(KindChangedVectorDelta, CurrentVersion, w.buf)
}

func DecodeChangedVectorDelta(raw []byte) (ChangedVectorDelta, error) {
	payload, err := DecodeEnvelope(raw, KindChangedVectorDelta, CurrentVersion)
	if err != nil {
		return ChangedVectorDelta{}, err
	}
	r := newBinReader(payload)
	var d ChangedVectorDelta
	if d.VectorSeq, err = r.u64(); err != nil {
		return ChangedVectorDelta{}, err
	}
	op, err := r.u8()
	if err != nil {
		return ChangedVectorDelta{}, err
	}
	d.Op = VectorDeltaOp(op)
	if err = r.finish(); err != nil {
		return ChangedVectorDelta{}, err
	}
	return d, nil
}

func EncodeOrderedVectorDelta(op VectorDeltaOp) ([]byte, error) {
	w := newBinWriter(1)
	w.u8(uint8(op))
	return EncodeEnvelope(KindOrderedVectorDelta, CurrentVersion, w.buf)
}

func DecodeOrderedVectorDelta(raw []byte) (VectorDeltaOp, error) {
	payload, err := DecodeEnvelope(raw, KindOrderedVectorDelta, CurrentVersion)
	if err != nil {
		return 0, err
	}
	r := newBinReader(payload)
	op, err := r.u8()
	if err != nil {
		return 0, err
	}
	if err = r.finish(); err != nil {
		return 0, err
	}
	return VectorDeltaOp(op), nil
}

type IdempotencyReceipt struct {
	EngramID    [16]byte
	CreatedAtNs int64
	ExpiresAtNs int64
	HasExpiry   bool
}

func EncodeIdempotencyReceipt(rec IdempotencyReceipt) ([]byte, error) {
	w := newBinWriter(33)
	w.fixed16(rec.EngramID)
	w.i64(rec.CreatedAtNs)
	w.bool(rec.HasExpiry)
	if rec.HasExpiry {
		w.i64(rec.ExpiresAtNs)
	}
	return EncodeEnvelope(KindIdempotencyReceipt, CurrentVersion, w.buf)
}

func DecodeIdempotencyReceipt(raw []byte) (IdempotencyReceipt, error) {
	payload, err := DecodeEnvelope(raw, KindIdempotencyReceipt, CurrentVersion)
	if err != nil {
		return IdempotencyReceipt{}, err
	}
	r := newBinReader(payload)
	var rec IdempotencyReceipt
	if rec.EngramID, err = r.fixed16(); err != nil {
		return IdempotencyReceipt{}, err
	}
	if rec.CreatedAtNs, err = r.i64(); err != nil {
		return IdempotencyReceipt{}, err
	}
	if rec.HasExpiry, err = r.bool(); err != nil {
		return IdempotencyReceipt{}, err
	}
	if rec.HasExpiry {
		if rec.ExpiresAtNs, err = r.i64(); err != nil {
			return IdempotencyReceipt{}, err
		}
	}
	if err = r.finish(); err != nil {
		return IdempotencyReceipt{}, err
	}
	return rec, nil
}

type AdvisoryLease struct {
	Owner       string
	HeartbeatNs int64
	TTLNs       int64
}

func (l AdvisoryLease) ExpiresAtNs() int64 {
	if l.TTLNs <= 0 {
		return l.HeartbeatNs
	}
	if l.HeartbeatNs > math.MaxInt64-l.TTLNs {
		return math.MaxInt64
	}
	return l.HeartbeatNs + l.TTLNs
}

func (l AdvisoryLease) Live(nowNs int64) bool {
	if l.Owner == "" || l.TTLNs <= 0 {
		return false
	}
	if l.HeartbeatNs > math.MaxInt64-l.TTLNs {
		return true
	}
	return nowNs < l.HeartbeatNs+l.TTLNs
}

func EncodeAdvisoryLease(l AdvisoryLease) ([]byte, error) {
	if len(l.Owner) > MaxLeaseOwnerBytes {
		return nil, ErrPayloadTooLarge
	}
	w := newBinWriter(24 + len(l.Owner))
	w.str(l.Owner)
	w.i64(l.HeartbeatNs)
	w.i64(l.TTLNs)
	return EncodeEnvelope(KindAdvisoryLease, CurrentVersion, w.buf)
}

func DecodeAdvisoryLease(raw []byte) (AdvisoryLease, error) {
	payload, err := DecodeEnvelope(raw, KindAdvisoryLease, CurrentVersion)
	if err != nil {
		return AdvisoryLease{}, err
	}
	r := newBinReader(payload)
	var l AdvisoryLease
	if l.Owner, err = r.str(); err != nil {
		return AdvisoryLease{}, err
	}
	if len(l.Owner) > MaxLeaseOwnerBytes {
		return AdvisoryLease{}, ErrPayloadTooLarge
	}
	if l.HeartbeatNs, err = r.i64(); err != nil {
		return AdvisoryLease{}, err
	}
	if l.TTLNs, err = r.i64(); err != nil {
		return AdvisoryLease{}, err
	}
	if err = r.finish(); err != nil {
		return AdvisoryLease{}, err
	}
	return l, nil
}

type MigrationLedgerRow struct {
	ID          uint64
	Name        string
	AppliedAtNs int64
}

func EncodeMigrationLedgerRow(row MigrationLedgerRow) ([]byte, error) {
	w := newBinWriter(24 + len(row.Name))
	w.u64(row.ID)
	w.str(row.Name)
	w.i64(row.AppliedAtNs)
	return EncodeEnvelope(KindMigrationRow, CurrentVersion, w.buf)
}

func DecodeMigrationLedgerRow(raw []byte) (MigrationLedgerRow, error) {
	payload, err := DecodeEnvelope(raw, KindMigrationRow, CurrentVersion)
	if err != nil {
		return MigrationLedgerRow{}, err
	}
	r := newBinReader(payload)
	var row MigrationLedgerRow
	if row.ID, err = r.u64(); err != nil {
		return MigrationLedgerRow{}, err
	}
	if row.Name, err = r.str(); err != nil {
		return MigrationLedgerRow{}, err
	}
	if row.AppliedAtNs, err = r.i64(); err != nil {
		return MigrationLedgerRow{}, err
	}
	if err = r.finish(); err != nil {
		return MigrationLedgerRow{}, err
	}
	return row, nil
}

type LegacyFileMeta struct {
	Device  uint64
	Name    string
	Size    int64
	CTimeNs int64
	Inode   uint64
}

type ImportProvenance struct {
	WALDigest   [32]byte
	SrcSchema   uint32
	SrcMigVer   uint32
	SrcDigest   [32]byte
	CutoverPos  uint64
	LegacyFiles []LegacyFileMeta
}

func EncodeImportProvenance(p ImportProvenance) ([]byte, error) {
	w := newBinWriter(64 + len(p.LegacyFiles)*40)
	w.u32(p.SrcSchema)
	w.u32(p.SrcMigVer)
	w.fixed32(p.SrcDigest)
	w.fixed32(p.WALDigest)
	w.u64(p.CutoverPos)
	w.u32(uint32(len(p.LegacyFiles)))
	for _, f := range p.LegacyFiles {
		w.str(f.Name)
		w.i64(f.Size)
		w.i64(f.CTimeNs)
		w.u64(f.Inode)
		w.u64(f.Device)
	}
	return EncodeEnvelope(KindImportProvenance, CurrentVersion, w.buf)
}

func DecodeImportProvenance(raw []byte) (ImportProvenance, error) {
	payload, err := DecodeEnvelope(raw, KindImportProvenance, CurrentVersion)
	if err != nil {
		return ImportProvenance{}, err
	}
	r := newBinReader(payload)
	var p ImportProvenance
	if p.SrcSchema, err = r.u32(); err != nil {
		return ImportProvenance{}, err
	}
	if p.SrcMigVer, err = r.u32(); err != nil {
		return ImportProvenance{}, err
	}
	if p.SrcDigest, err = r.fixed32(); err != nil {
		return ImportProvenance{}, err
	}
	if p.WALDigest, err = r.fixed32(); err != nil {
		return ImportProvenance{}, err
	}
	if p.CutoverPos, err = r.u64(); err != nil {
		return ImportProvenance{}, err
	}
	n, err := r.u32()
	if err != nil {
		return ImportProvenance{}, err
	}
	if uint64(n) > uint64(r.remaining()/36) {
		return ImportProvenance{}, ErrMalformedPayload
	}
	if n > 0 {
		p.LegacyFiles = make([]LegacyFileMeta, n)
		for i := range p.LegacyFiles {
			if p.LegacyFiles[i].Name, err = r.str(); err != nil {
				return ImportProvenance{}, err
			}
			if p.LegacyFiles[i].Size, err = r.i64(); err != nil {
				return ImportProvenance{}, err
			}
			if p.LegacyFiles[i].CTimeNs, err = r.i64(); err != nil {
				return ImportProvenance{}, err
			}
			if p.LegacyFiles[i].Inode, err = r.u64(); err != nil {
				return ImportProvenance{}, err
			}
			if p.LegacyFiles[i].Device, err = r.u64(); err != nil {
				return ImportProvenance{}, err
			}
		}
	}
	if err = r.finish(); err != nil {
		return ImportProvenance{}, err
	}
	return p, nil
}

type ReplicationOpKind uint8

const (
	ReplOpSet         ReplicationOpKind = 1
	ReplOpDelete      ReplicationOpKind = 2
	ReplOpDeleteRange ReplicationOpKind = 3
)

type ReplicationOp struct {
	Kind   ReplicationOpKind
	Key    []byte
	EndKey []byte
	Value  []byte
}

type ReplicationEntry struct {
	Seq         uint64
	Term        uint64
	HistoryID   [16]byte
	TimestampNs int64
	PrevDigest  [32]byte
	EntryDigest [32]byte
	Ops         []ReplicationOp
}

func (e ReplicationEntry) ComputeEntryDigest() [32]byte {
	w := newBinWriter(128)
	w.fixed16(e.HistoryID)
	w.u64(e.Term)
	w.u64(e.Seq)
	w.fixed32(e.PrevDigest)
	w.i64(e.TimestampNs)
	w.u32(uint32(len(e.Ops)))
	for _, op := range e.Ops {
		w.u8(uint8(op.Kind))
		w.bytes(op.Key)
		w.bytes(op.EndKey)
		w.bytes(op.Value)
	}
	return sha256.Sum256(w.buf)
}

func EncodeReplicationEntry(e ReplicationEntry) ([]byte, error) {
	w := newBinWriter(128 + len(e.Ops)*64)
	w.u64(e.Seq)
	w.u64(e.Term)
	w.fixed16(e.HistoryID)
	w.i64(e.TimestampNs)
	w.fixed32(e.PrevDigest)
	w.fixed32(e.EntryDigest)
	w.u32(uint32(len(e.Ops)))
	for _, op := range e.Ops {
		w.u8(uint8(op.Kind))
		w.bytes(op.Key)
		w.bytes(op.EndKey)
		w.bytes(op.Value)
	}
	return EncodeEnvelope(KindReplicationEntry, CurrentVersion, w.buf)
}

func DecodeReplicationEntry(raw []byte) (ReplicationEntry, error) {
	payload, err := DecodeEnvelope(raw, KindReplicationEntry, CurrentVersion)
	if err != nil {
		return ReplicationEntry{}, err
	}
	r := newBinReader(payload)
	var e ReplicationEntry
	if e.Seq, err = r.u64(); err != nil {
		return ReplicationEntry{}, err
	}
	if e.Term, err = r.u64(); err != nil {
		return ReplicationEntry{}, err
	}
	if e.HistoryID, err = r.fixed16(); err != nil {
		return ReplicationEntry{}, err
	}
	if e.TimestampNs, err = r.i64(); err != nil {
		return ReplicationEntry{}, err
	}
	if e.PrevDigest, err = r.fixed32(); err != nil {
		return ReplicationEntry{}, err
	}
	if e.EntryDigest, err = r.fixed32(); err != nil {
		return ReplicationEntry{}, err
	}
	n, err := r.u32()
	if err != nil {
		return ReplicationEntry{}, err
	}
	if uint64(n) > uint64(r.remaining()/13) {
		return ReplicationEntry{}, ErrMalformedPayload
	}
	if n > 0 {
		e.Ops = make([]ReplicationOp, n)
		for i := range e.Ops {
			k, err := r.u8()
			if err != nil {
				return ReplicationEntry{}, err
			}
			e.Ops[i].Kind = ReplicationOpKind(k)
			if e.Ops[i].Key, err = r.bytes(); err != nil {
				return ReplicationEntry{}, err
			}
			if e.Ops[i].EndKey, err = r.bytes(); err != nil {
				return ReplicationEntry{}, err
			}
			if e.Ops[i].Value, err = r.bytes(); err != nil {
				return ReplicationEntry{}, err
			}
		}
	}
	if err = r.finish(); err != nil {
		return ReplicationEntry{}, err
	}
	return e, nil
}

type ReplicationChainProof struct {
	Seq         uint64
	Term        uint64
	HistoryID   [16]byte
	PrevDigest  [32]byte
	EntryDigest [32]byte
}

func EncodeReplicationChainProof(p ReplicationChainProof) ([]byte, error) {
	w := newBinWriter(96)
	w.u64(p.Seq)
	w.u64(p.Term)
	w.fixed16(p.HistoryID)
	w.fixed32(p.PrevDigest)
	w.fixed32(p.EntryDigest)
	return EncodeEnvelope(KindReplChainProof, CurrentVersion, w.buf)
}

func DecodeReplicationChainProof(raw []byte) (ReplicationChainProof, error) {
	payload, err := DecodeEnvelope(raw, KindReplChainProof, CurrentVersion)
	if err != nil {
		return ReplicationChainProof{}, err
	}
	r := newBinReader(payload)
	var p ReplicationChainProof
	if p.Seq, err = r.u64(); err != nil {
		return ReplicationChainProof{}, err
	}
	if p.Term, err = r.u64(); err != nil {
		return ReplicationChainProof{}, err
	}
	if p.HistoryID, err = r.fixed16(); err != nil {
		return ReplicationChainProof{}, err
	}
	if p.PrevDigest, err = r.fixed32(); err != nil {
		return ReplicationChainProof{}, err
	}
	if p.EntryDigest, err = r.fixed32(); err != nil {
		return ReplicationChainProof{}, err
	}
	if err = r.finish(); err != nil {
		return ReplicationChainProof{}, err
	}
	return p, nil
}

type ReplicationMeta struct {
	Term          uint64
	LeaderID      string
	VotedFor      string
	AppliedSeq    uint64
	AppliedDigest [32]byte
	HeadSeq       uint64
	HeadDigest    [32]byte
	PruneFloor    uint64
	HandoffID     [16]byte
	ProofGen      uint64
}

func EncodeReplicationMeta(m ReplicationMeta) ([]byte, error) {
	w := newBinWriter(140 + len(m.LeaderID) + len(m.VotedFor))
	w.u64(m.Term)
	w.str(m.LeaderID)
	w.str(m.VotedFor)
	w.u64(m.AppliedSeq)
	w.fixed32(m.AppliedDigest)
	w.u64(m.HeadSeq)
	w.fixed32(m.HeadDigest)
	w.u64(m.PruneFloor)
	w.fixed16(m.HandoffID)
	w.u64(m.ProofGen)
	return EncodeEnvelope(KindReplicationMeta, CurrentVersion, w.buf)
}

func DecodeReplicationMeta(raw []byte) (ReplicationMeta, error) {
	payload, err := DecodeEnvelope(raw, KindReplicationMeta, CurrentVersion)
	if err != nil {
		return ReplicationMeta{}, err
	}
	r := newBinReader(payload)
	var m ReplicationMeta
	if m.Term, err = r.u64(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.LeaderID, err = r.str(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.VotedFor, err = r.str(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.AppliedSeq, err = r.u64(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.AppliedDigest, err = r.fixed32(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.HeadSeq, err = r.u64(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.HeadDigest, err = r.fixed32(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.PruneFloor, err = r.u64(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.HandoffID, err = r.fixed16(); err != nil {
		return ReplicationMeta{}, err
	}
	if m.ProofGen, err = r.u64(); err != nil {
		return ReplicationMeta{}, err
	}
	if err = r.finish(); err != nil {
		return ReplicationMeta{}, err
	}
	return m, nil
}

type ReplHalt struct {
	Reason       string
	PositionKind string
	LocalSeq     uint64
	LocalDigest  [32]byte
	LeaderID     string
	LeaderTerm   uint64
	RecordedAtNs int64
}

func EncodeReplHalt(h ReplHalt) ([]byte, error) {
	w := newBinWriter(80 + len(h.Reason) + len(h.PositionKind) + len(h.LeaderID))
	w.str(h.Reason)
	w.str(h.PositionKind)
	w.u64(h.LocalSeq)
	w.fixed32(h.LocalDigest)
	w.str(h.LeaderID)
	w.u64(h.LeaderTerm)
	w.i64(h.RecordedAtNs)
	return EncodeEnvelope(KindReplHalt, CurrentVersion, w.buf)
}

func DecodeReplHalt(raw []byte) (ReplHalt, error) {
	payload, err := DecodeEnvelope(raw, KindReplHalt, CurrentVersion)
	if err != nil {
		return ReplHalt{}, err
	}
	r := newBinReader(payload)
	var h ReplHalt
	if h.Reason, err = r.str(); err != nil {
		return ReplHalt{}, err
	}
	if h.PositionKind, err = r.str(); err != nil {
		return ReplHalt{}, err
	}
	if h.LocalSeq, err = r.u64(); err != nil {
		return ReplHalt{}, err
	}
	if h.LocalDigest, err = r.fixed32(); err != nil {
		return ReplHalt{}, err
	}
	if h.LeaderID, err = r.str(); err != nil {
		return ReplHalt{}, err
	}
	if h.LeaderTerm, err = r.u64(); err != nil {
		return ReplHalt{}, err
	}
	if h.RecordedAtNs, err = r.i64(); err != nil {
		return ReplHalt{}, err
	}
	if err = r.finish(); err != nil {
		return ReplHalt{}, err
	}
	return h, nil
}

type NodeRoot struct {
	Format          uint32
	MinReader       uint32
	ActiveDataset   [16]byte
	PhysicalDataset [16]byte
	ActiveSeq       uint64
	HistoryID       [16]byte
	RootRev         uint64
}

func EncodeNodeRoot(n NodeRoot) ([]byte, error) {
	phys := n.PhysicalDataset
	var zero16 [16]byte
	if phys == zero16 {
		phys = n.ActiveDataset
	}
	w := newBinWriter(72)
	w.u32(n.Format)
	w.u32(n.MinReader)
	w.fixed16(n.ActiveDataset)
	w.fixed16(phys)
	w.u64(n.ActiveSeq)
	w.fixed16(n.HistoryID)
	w.u64(n.RootRev)
	return EncodeEnvelope(KindNodeRoot, CurrentVersion, w.buf)
}

func DecodeNodeRoot(raw []byte) (NodeRoot, error) {
	payload, err := DecodeEnvelope(raw, KindNodeRoot, CurrentVersion)
	if err != nil {
		return NodeRoot{}, err
	}
	r := newBinReader(payload)
	var n NodeRoot
	if n.Format, err = r.u32(); err != nil {
		return NodeRoot{}, err
	}
	if n.MinReader, err = r.u32(); err != nil {
		return NodeRoot{}, err
	}
	if n.ActiveDataset, err = r.fixed16(); err != nil {
		return NodeRoot{}, err
	}
	if n.PhysicalDataset, err = r.fixed16(); err != nil {
		return NodeRoot{}, err
	}
	if n.ActiveSeq, err = r.u64(); err != nil {
		return NodeRoot{}, err
	}
	if n.HistoryID, err = r.fixed16(); err != nil {
		return NodeRoot{}, err
	}
	if n.RootRev, err = r.u64(); err != nil {
		return NodeRoot{}, err
	}
	if err = r.finish(); err != nil {
		return NodeRoot{}, err
	}
	return n, nil
}

type VaultRegistration struct {
	AuthOnly      bool
	ReservedBy    [16]byte
	VaultID       [16]byte
	IncarnationID [16]byte
	Rev           uint64
	Name          string
}

func EncodeVaultRegistration(v VaultRegistration) ([]byte, error) {
	w := newBinWriter(48 + len(v.Name))
	w.fixed16(v.VaultID)
	w.fixed16(v.IncarnationID)
	w.u64(v.Rev)
	w.str(v.Name)
	if v.AuthOnly || v.ReservedBy != [16]byte{} {
		w.fixed16(v.ReservedBy)
	}
	return EncodeEnvelope(KindVaultRegistration, CurrentVersion, w.buf)
}

func DecodeVaultRegistration(raw []byte) (VaultRegistration, error) {
	payload, err := DecodeEnvelope(raw, KindVaultRegistration, CurrentVersion)
	if err != nil {
		return VaultRegistration{}, err
	}
	r := newBinReader(payload)
	var v VaultRegistration
	if v.VaultID, err = r.fixed16(); err != nil {
		return VaultRegistration{}, err
	}
	if v.IncarnationID, err = r.fixed16(); err != nil {
		return VaultRegistration{}, err
	}
	if v.Rev, err = r.u64(); err != nil {
		return VaultRegistration{}, err
	}
	if v.Name, err = r.str(); err != nil {
		return VaultRegistration{}, err
	}
	if r.remaining() != 0 {
		v.AuthOnly = true
		if v.ReservedBy, err = r.fixed16(); err != nil {
			return VaultRegistration{}, err
		}
	}
	if err = r.finish(); err != nil {
		return VaultRegistration{}, err
	}
	return v, nil
}
