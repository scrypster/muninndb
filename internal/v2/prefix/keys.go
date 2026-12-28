package prefix

import (
	"encoding/binary"
	"math"
)

const (
	ID16Len   = 16
	Hash32Len = 32
	ScopeLen  = 48
)

type ID16 [ID16Len]byte

type Hash32 [Hash32Len]byte

type Scope struct {
	DatasetID     ID16
	VaultID       ID16
	IncarnationID ID16
}

type KeyRange struct {
	Lower []byte
	Upper []byte
}

func EncodeScope(s Scope) [ScopeLen]byte {
	var out [ScopeLen]byte
	copy(out[0:16], s.DatasetID[:])
	copy(out[16:32], s.VaultID[:])
	copy(out[32:48], s.IncarnationID[:])
	return out
}

func DecodeScope(b []byte) (Scope, error) {
	if len(b) < ScopeLen {
		return Scope{}, ErrInvalidKey
	}
	var s Scope
	copy(s.DatasetID[:], b[0:16])
	copy(s.VaultID[:], b[16:32])
	copy(s.IncarnationID[:], b[32:48])
	return s, nil
}

func EncodeSignedTime(ns int64) [8]byte {
	var out [8]byte
	binary.BigEndian.PutUint64(out[:], uint64(ns)^(uint64(1)<<63))
	return out
}

func DecodeSignedTime(b []byte) (int64, error) {
	if len(b) < 8 {
		return 0, ErrInvalidKey
	}
	v := binary.BigEndian.Uint64(b[:8]) ^ (uint64(1) << 63)
	return int64(v), nil
}

func EncodeInvertedSignedTime(ns int64) [8]byte {
	var out [8]byte
	binary.BigEndian.PutUint64(out[:], ^(uint64(ns) ^ (uint64(1) << 63)))
	return out
}

func DecodeInvertedSignedTime(b []byte) (int64, error) {
	if len(b) < 8 {
		return 0, ErrInvalidKey
	}
	v := (^binary.BigEndian.Uint64(b[:8])) ^ (uint64(1) << 63)
	return int64(v), nil
}

func EncodeEscapedString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		if s[i] == 0x00 {
			dst = append(dst, 0x00, 0xFF)
		} else {
			dst = append(dst, s[i])
		}
	}
	return append(dst, 0x00, 0x00)
}

func DecodeEscapedString(b []byte) (string, []byte, error) {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != 0x00 {
			out = append(out, b[i])
			continue
		}
		if i+1 >= len(b) {
			return "", nil, ErrMalformedEscape
		}
		switch b[i+1] {
		case 0x00:
			return string(out), b[i+2:], nil
		case 0xFF:
			out = append(out, 0x00)
			i++
		default:
			return "", nil, ErrMalformedEscape
		}
	}
	return "", nil, ErrMalformedEscape
}

func WeightComplement(w float32) uint32 {
	if math.IsNaN(float64(w)) || w <= 0 {
		return math.MaxUint32
	}
	if w >= 1 {
		return 0
	}
	scaled := uint64(math.Round(float64(w) * float64(math.MaxUint32)))
	if scaled >= math.MaxUint32 {
		return 0
	}
	return math.MaxUint32 - uint32(scaled)
}

func WeightFromComplement(c uint32) float32 {
	return float32(float64(math.MaxUint32-c) / float64(math.MaxUint32))
}

func PrefixUpperBound(p []byte) []byte {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] < 0xFF {
			upper := make([]byte, i+1)
			copy(upper, p[:i+1])
			upper[i]++
			return upper
		}
	}
	return nil
}

func NodeRootKey() []byte {
	return []byte{NodeRoot}
}

func MigrationRowKey(id uint64) []byte {
	buf := make([]byte, 10)
	buf[0] = MigrationLedger
	buf[1] = KindMigrationRow
	binary.BigEndian.PutUint64(buf[2:10], id)
	return buf
}

func ParseMigrationRowKey(key []byte) (uint64, error) {
	if len(key) != 10 || key[0] != MigrationLedger || key[1] != KindMigrationRow {
		return 0, ErrInvalidKey
	}
	return binary.BigEndian.Uint64(key[2:10]), nil
}

func ImportProvenanceKey() []byte {
	return []byte{MigrationLedger, KindImportProvenance}
}

func GlobalVaultByNameKey(datasetID ID16, name string) []byte {
	buf := make([]byte, 0, 2+ID16Len+len(name)+2)
	buf = append(buf, DatasetGlobal, KindGlobalVaultByName)
	buf = append(buf, datasetID[:]...)
	return EncodeEscapedString(buf, name)
}

func ParseGlobalVaultByNameKey(key []byte) (ID16, string, error) {
	if len(key) < 2+ID16Len+2 || key[0] != DatasetGlobal || key[1] != KindGlobalVaultByName {
		return ID16{}, "", ErrInvalidKey
	}
	var datasetID ID16
	copy(datasetID[:], key[2:18])
	name, rest, err := DecodeEscapedString(key[18:])
	if err != nil || len(rest) != 0 {
		return ID16{}, "", ErrInvalidKey
	}
	return datasetID, name, nil
}

func GlobalVaultNameByIDKey(datasetID, vaultID ID16) []byte {
	buf := make([]byte, 2+ID16Len+ID16Len)
	buf[0] = DatasetGlobal
	buf[1] = KindGlobalVaultNameByID
	copy(buf[2:18], datasetID[:])
	copy(buf[18:34], vaultID[:])
	return buf
}

func GlobalVaultConfigKey(datasetID, vaultID ID16) []byte {
	buf := make([]byte, 2+ID16Len+ID16Len)
	buf[0] = DatasetGlobal
	buf[1] = KindGlobalVaultConfig
	copy(buf[2:18], datasetID[:])
	copy(buf[18:34], vaultID[:])
	return buf
}

func GlobalAPIKeyKey(datasetID ID16, keyHash Hash32) []byte {
	buf := make([]byte, 2+ID16Len+Hash32Len)
	buf[0] = DatasetGlobal
	buf[1] = KindGlobalAPIKey
	copy(buf[2:18], datasetID[:])
	copy(buf[18:50], keyHash[:])
	return buf
}

func GlobalCapabilityKey(datasetID ID16, capHash Hash32) []byte {
	buf := make([]byte, 2+ID16Len+Hash32Len)
	buf[0] = DatasetGlobal
	buf[1] = KindGlobalCapability
	copy(buf[2:18], datasetID[:])
	copy(buf[18:50], capHash[:])
	return buf
}

func ReplicationEntryKey(seq uint64) []byte {
	buf := make([]byte, 10)
	buf[0] = Replication
	buf[1] = KindReplEntry
	binary.BigEndian.PutUint64(buf[2:10], seq)
	return buf
}

func ParseReplicationEntryKey(key []byte) (uint64, error) {
	if len(key) != 10 || key[0] != Replication || key[1] != KindReplEntry {
		return 0, ErrInvalidKey
	}
	return binary.BigEndian.Uint64(key[2:10]), nil
}

func ReplicationChainProofKey(seq uint64) []byte {
	buf := make([]byte, 10)
	buf[0] = Replication
	buf[1] = KindReplChainProof
	binary.BigEndian.PutUint64(buf[2:10], seq)
	return buf
}

func ReplicationMetaKey() []byte {
	return []byte{Replication, KindReplMeta}
}

func ReplicationHaltKey() []byte {
	return []byte{Replication, KindReplHalt}
}

func ReplicationSnapshotProgressKey() []byte {
	return []byte{Replication, KindReplSnapshotProgress}
}

func ReplicationPruneRange(fromSeq, untilSeq uint64) KeyRange {
	lower := ReplicationEntryKey(fromSeq)
	if untilSeq == math.MaxUint64 {
		return KeyRange{
			Lower: lower,
			Upper: []byte{Replication, KindReplChainProof},
		}
	}
	return KeyRange{
		Lower: lower,
		Upper: ReplicationEntryKey(untilSeq + 1),
	}
}

func ProviderHealthKey(backendHash Hash32) []byte {
	buf := make([]byte, 1+Hash32Len)
	buf[0] = ProviderHealth
	copy(buf[1:], backendHash[:])
	return buf
}

func StagingScratchKey(migID ID16, kind byte, srcKeyHex string) []byte {
	buf := make([]byte, 0, 1+ID16Len+1+len(srcKeyHex)+2)
	buf = append(buf, StagingScratch)
	buf = append(buf, migID[:]...)
	buf = append(buf, kind)
	return EncodeEscapedString(buf, srcKeyHex)
}

func vaultScopePrefix(top byte, scope Scope) []byte {
	buf := make([]byte, 1+ScopeLen)
	buf[0] = top
	s := EncodeScope(scope)
	copy(buf[1:], s[:])
	return buf
}

func vaultKindPrefix(top byte, scope Scope, kind byte) []byte {
	buf := make([]byte, 1+ScopeLen+1)
	buf[0] = top
	s := EncodeScope(scope)
	copy(buf[1:49], s[:])
	buf[49] = kind
	return buf
}

func VaultClearRanges(scope Scope) [4]KeyRange {
	tops := [4]byte{VaultAuthoritative, VaultDerivedIndex, VaultPrivateState, VaultLocalAccelerator}
	var out [4]KeyRange
	for i, top := range tops {
		lo := vaultScopePrefix(top, scope)
		out[i] = KeyRange{Lower: lo, Upper: PrefixUpperBound(lo)}
	}
	return out
}

func VaultExportRange(scope Scope) KeyRange {
	lo := vaultScopePrefix(VaultAuthoritative, scope)
	return KeyRange{Lower: lo, Upper: PrefixUpperBound(lo)}
}

func VaultKindRange(top byte, scope Scope, kind byte) KeyRange {
	lo := vaultKindPrefix(top, scope, kind)
	return KeyRange{Lower: lo, Upper: PrefixUpperBound(lo)}
}

func HeaderV2Key(scope Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthHeaderV2), id[:]...)
}

func ParseHeaderV2Key(key []byte) (Scope, ID16, error) {
	return parseVaultIDKey(key, VaultAuthoritative, KindAuthHeaderV2)
}

func BodyV2Key(scope Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthBodyV2), id[:]...)
}

func HardDeleteFenceKey(scope Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthHardDeleteFence), id[:]...)
}

func ContentOwnerKey(scope Scope, contentHash Hash32) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthContentOwner), contentHash[:]...)
}

func UpsertOwnerKey(scope Scope, upsertHash Hash32) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthUpsertOwner), upsertHash[:]...)
}

func DigestStateKey(scope Scope, id ID16, stage byte, spaceID Hash32) []byte {
	buf := make([]byte, 0, 50+ID16Len+1+Hash32Len)
	buf = append(buf, vaultKindPrefix(VaultAuthoritative, scope, KindAuthDigestState)...)
	buf = append(buf, id[:]...)
	buf = append(buf, stage)
	buf = append(buf, spaceID[:]...)
	return buf
}

func ProvenanceKey(scope Scope, id ID16, tsNs int64, seq uint64) []byte {
	buf := make([]byte, 0, 50+ID16Len+8+8)
	buf = append(buf, vaultKindPrefix(VaultAuthoritative, scope, KindAuthProvenance)...)
	buf = append(buf, id[:]...)
	ts := EncodeSignedTime(tsNs)
	buf = append(buf, ts[:]...)
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], seq)
	return append(buf, seqBuf[:]...)
}

func AssocEdgeKey(scope Scope, src ID16, relType uint16, dst ID16) []byte {
	buf := make([]byte, 0, 50+ID16Len+2+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultAuthoritative, scope, KindAuthAssocEdge)...)
	buf = append(buf, src[:]...)
	var rel [2]byte
	binary.BigEndian.PutUint16(rel[:], relType)
	buf = append(buf, rel[:]...)
	return append(buf, dst[:]...)
}

func ParseAssocEdgeKey(key []byte) (Scope, ID16, uint16, ID16, error) {
	if len(key) != 50+ID16Len+2+ID16Len || key[0] != VaultAuthoritative || key[49] != KindAuthAssocEdge {
		return Scope{}, ID16{}, 0, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, ID16{}, 0, ID16{}, err
	}
	var src, dst ID16
	copy(src[:], key[50:66])
	relType := binary.BigEndian.Uint16(key[66:68])
	copy(dst[:], key[68:84])
	return scope, src, relType, dst, nil
}

func AssocEdgeSrcPrefix(scope Scope, src ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthAssocEdge), src[:]...)
}

func ArchiveAssocKey(scope Scope, src ID16, relType uint16, dst ID16) []byte {
	buf := make([]byte, 0, 50+ID16Len+2+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultAuthoritative, scope, KindAuthArchiveAssoc)...)
	buf = append(buf, src[:]...)
	var rel [2]byte
	binary.BigEndian.PutUint16(rel[:], relType)
	buf = append(buf, rel[:]...)
	return append(buf, dst[:]...)
}

func ContradictionKey(scope Scope, minID, maxID ID16) []byte {
	buf := make([]byte, 0, 50+ID16Len+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultAuthoritative, scope, KindAuthContradiction)...)
	buf = append(buf, minID[:]...)
	return append(buf, maxID[:]...)
}

func LineageMemberKey(scope Scope, memberID ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthLineageMember), memberID[:]...)
}

func LineageHeadKey(scope Scope, lineageID ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthLineageHead), lineageID[:]...)
}

func SupersedeDeclKey(scope Scope, predID, succID ID16) []byte {
	buf := make([]byte, 0, 50+ID16Len+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultAuthoritative, scope, KindAuthSupersedeDecl)...)
	buf = append(buf, predID[:]...)
	return append(buf, succID[:]...)
}

func SupersedeDeclPredPrefix(scope Scope, predID ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthSupersedeDecl), predID[:]...)
}

func ParseSupersedeDeclKey(key []byte) (Scope, ID16, ID16, error) {
	if len(key) != 50+ID16Len+ID16Len || key[0] != VaultAuthoritative || key[49] != KindAuthSupersedeDecl {
		return Scope{}, ID16{}, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, ID16{}, ID16{}, err
	}
	var pred, succ ID16
	copy(pred[:], key[50:66])
	copy(succ[:], key[66:82])
	return scope, pred, succ, nil
}

func LineageConflictKey(scope Scope, lineageID ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthLineageConflict), lineageID[:]...)
}

func EntityKey(scope Scope, entity string) []byte {
	return EncodeEscapedString(vaultKindPrefix(VaultAuthoritative, scope, KindAuthEntity), entity)
}

func EntityMentionKey(scope Scope, id ID16, entity string) []byte {
	buf := append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthEntityMention), id[:]...)
	return EncodeEscapedString(buf, entity)
}

func EntityMentionEngramPrefix(scope Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthEntityMention), id[:]...)
}

func ParseEntityMentionKey(key []byte) (Scope, ID16, string, error) {
	if len(key) < 50+ID16Len+2 || key[0] != VaultAuthoritative || key[49] != KindAuthEntityMention {
		return Scope{}, ID16{}, "", ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, ID16{}, "", err
	}
	var id ID16
	copy(id[:], key[50:66])
	entity, rest, err := DecodeEscapedString(key[66:])
	if err != nil || len(rest) != 0 {
		return Scope{}, ID16{}, "", ErrInvalidKey
	}
	return scope, id, entity, nil
}

func RelationshipKey(scope Scope, id ID16, from, pred, to string) []byte {
	buf := append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthRelationship), id[:]...)
	buf = EncodeEscapedString(buf, from)
	buf = EncodeEscapedString(buf, pred)
	return EncodeEscapedString(buf, to)
}

func RelationshipEngramPrefix(scope Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthRelationship), id[:]...)
}

func CoOccurrenceKey(scope Scope, a, b string) []byte {
	if b < a {
		a, b = b, a
	}
	buf := vaultKindPrefix(VaultAuthoritative, scope, KindAuthCoOccurrence)
	buf = EncodeEscapedString(buf, a)
	return EncodeEscapedString(buf, b)
}

func ParseCoOccurrenceKey(key []byte) (Scope, string, string, error) {
	if len(key) < 50+4 || key[0] != VaultAuthoritative || key[49] != KindAuthCoOccurrence {
		return Scope{}, "", "", ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, "", "", err
	}
	a, rest, err := DecodeEscapedString(key[50:])
	if err != nil {
		return Scope{}, "", "", ErrInvalidKey
	}
	b, rest, err := DecodeEscapedString(rest)
	if err != nil || len(rest) != 0 {
		return Scope{}, "", "", ErrInvalidKey
	}
	return scope, a, b, nil
}

func SpaceSpecKey(scope Scope, spaceID Hash32) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthSpaceSpec), spaceID[:]...)
}

func VectorKey(scope Scope, spaceID Hash32, id ID16) []byte {
	buf := make([]byte, 0, 50+Hash32Len+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultAuthoritative, scope, KindAuthVector)...)
	buf = append(buf, spaceID[:]...)
	return append(buf, id[:]...)
}

func VectorSpacePrefix(scope Scope, spaceID Hash32) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, scope, KindAuthVector), spaceID[:]...)
}

func ParseVectorKey(key []byte) (Scope, Hash32, ID16, error) {
	if len(key) != 50+Hash32Len+ID16Len || key[0] != VaultAuthoritative || key[49] != KindAuthVector {
		return Scope{}, Hash32{}, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, Hash32{}, ID16{}, err
	}
	var spaceID Hash32
	var id ID16
	copy(spaceID[:], key[50:82])
	copy(id[:], key[82:98])
	return scope, spaceID, id, nil
}

func ActiveSpacePtrKey(scope Scope) []byte {
	return vaultKindPrefix(VaultAuthoritative, scope, KindAuthActiveSpacePtr)
}

func VaultStatsKey(scope Scope) []byte {
	return vaultKindPrefix(VaultDerivedIndex, scope, KindIdxVaultStats)
}

func StateIdxKey(scope Scope, state byte, id ID16) []byte {
	buf := make([]byte, 0, 50+1+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultDerivedIndex, scope, KindIdxState)...)
	buf = append(buf, state)
	return append(buf, id[:]...)
}

func StateIdxPrefix(scope Scope, state byte) []byte {
	return append(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxState), state)
}

func CreatedIdxKey(scope Scope, createdAtNs int64, id ID16) []byte {
	buf := make([]byte, 0, 50+8+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultDerivedIndex, scope, KindIdxCreated)...)
	ts := EncodeSignedTime(createdAtNs)
	buf = append(buf, ts[:]...)
	return append(buf, id[:]...)
}

func TagExactIdxKey(scope Scope, tag string, id ID16) []byte {
	buf := EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxTagExact), tag)
	return append(buf, id[:]...)
}

func TagExactIdxPrefix(scope Scope, tag string) []byte {
	return EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxTagExact), tag)
}

func RawTagRangeIdxKey(scope Scope, tagKey, tagVal string, id ID16) []byte {
	buf := EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxRawTagRange), tagKey)
	buf = EncodeEscapedString(buf, tagVal)
	return append(buf, id[:]...)
}

func RawTagRangeKeyPrefix(scope Scope, tagKey string) []byte {
	return EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxRawTagRange), tagKey)
}

func CreatorIdxKey(scope Scope, creator string, id ID16) []byte {
	buf := EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxCreator), creator)
	return append(buf, id[:]...)
}

func LastAccessIdxKey(scope Scope, lastAccessNs int64, id ID16) []byte {
	buf := make([]byte, 0, 50+8+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultDerivedIndex, scope, KindIdxLastAccess)...)
	ts := EncodeInvertedSignedTime(lastAccessNs)
	buf = append(buf, ts[:]...)
	return append(buf, id[:]...)
}

func DenseOrdinalKey(scope Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxDenseOrdinal), id[:]...)
}

func RetiredBitmapPageKey(scope Scope, page uint64) []byte {
	buf := make([]byte, 58)
	copy(buf[:50], vaultKindPrefix(VaultDerivedIndex, scope, KindIdxRetiredBitmapPage))
	binary.BigEndian.PutUint64(buf[50:58], page)
	return buf
}

func ParseRetiredBitmapPageKey(key []byte) (Scope, uint64, error) {
	if len(key) != 58 || key[0] != VaultDerivedIndex || key[49] != KindIdxRetiredBitmapPage {
		return Scope{}, 0, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, 0, err
	}
	return scope, binary.BigEndian.Uint64(key[50:58]), nil
}

func AssocFwdSortedKey(scope Scope, src ID16, weight float32, relType uint16, dst ID16) []byte {
	buf := make([]byte, 0, 50+ID16Len+4+2+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultDerivedIndex, scope, KindIdxAssocFwdSorted)...)
	buf = append(buf, src[:]...)
	var meta [6]byte
	binary.BigEndian.PutUint32(meta[0:4], WeightComplement(weight))
	binary.BigEndian.PutUint16(meta[4:6], relType)
	buf = append(buf, meta[:]...)
	return append(buf, dst[:]...)
}

func AssocFwdSortedPrefix(scope Scope, src ID16) []byte {
	return append(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxAssocFwdSorted), src[:]...)
}

func ParseAssocFwdSortedKey(key []byte) (Scope, ID16, uint32, uint16, ID16, error) {
	return parseAssocSortedKey(key, KindIdxAssocFwdSorted)
}

func AssocRevSortedKey(scope Scope, dst ID16, weight float32, relType uint16, src ID16) []byte {
	buf := make([]byte, 0, 50+ID16Len+4+2+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultDerivedIndex, scope, KindIdxAssocRevSorted)...)
	buf = append(buf, dst[:]...)
	var meta [6]byte
	binary.BigEndian.PutUint32(meta[0:4], WeightComplement(weight))
	binary.BigEndian.PutUint16(meta[4:6], relType)
	buf = append(buf, meta[:]...)
	return append(buf, src[:]...)
}

func AssocRevSortedPrefix(scope Scope, dst ID16) []byte {
	return append(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxAssocRevSorted), dst[:]...)
}

func ParseAssocRevSortedKey(key []byte) (Scope, ID16, uint32, uint16, ID16, error) {
	return parseAssocSortedKey(key, KindIdxAssocRevSorted)
}

func parseAssocSortedKey(key []byte, kind byte) (Scope, ID16, uint32, uint16, ID16, error) {
	if len(key) != 50+ID16Len+4+2+ID16Len || key[0] != VaultDerivedIndex || key[49] != kind {
		return Scope{}, ID16{}, 0, 0, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, ID16{}, 0, 0, ID16{}, err
	}
	var first, second ID16
	copy(first[:], key[50:66])
	comp := binary.BigEndian.Uint32(key[66:70])
	relType := binary.BigEndian.Uint16(key[70:72])
	copy(second[:], key[72:88])
	return scope, first, comp, relType, second, nil
}

func LineagePathKey(scope Scope, lineageID ID16, order uint64, memberID ID16) []byte {
	buf := make([]byte, 0, 50+ID16Len+8+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultDerivedIndex, scope, KindIdxLineagePath)...)
	buf = append(buf, lineageID[:]...)
	var ord [8]byte
	binary.BigEndian.PutUint64(ord[:], order)
	buf = append(buf, ord[:]...)
	return append(buf, memberID[:]...)
}

func LineagePathPrefix(scope Scope, lineageID ID16) []byte {
	return append(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxLineagePath), lineageID[:]...)
}

func ParseLineagePathKey(key []byte) (Scope, ID16, uint64, ID16, error) {
	if len(key) != 50+ID16Len+8+ID16Len || key[0] != VaultDerivedIndex || key[49] != KindIdxLineagePath {
		return Scope{}, ID16{}, 0, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, ID16{}, 0, ID16{}, err
	}
	var lineageID, memberID ID16
	copy(lineageID[:], key[50:66])
	order := binary.BigEndian.Uint64(key[66:74])
	copy(memberID[:], key[74:90])
	return scope, lineageID, order, memberID, nil
}

func EntityTimelineRevKey(scope Scope, entity string, createdAtNs int64, id ID16) []byte {
	buf := EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxEntityTimelineRev), entity)
	ts := EncodeSignedTime(createdAtNs)
	buf = append(buf, ts[:]...)
	return append(buf, id[:]...)
}

func EntityTimelineRevPrefix(scope Scope, entity string) []byte {
	return EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxEntityTimelineRev), entity)
}

func ParseEntityTimelineRevKey(key []byte) (Scope, string, int64, ID16, error) {
	if len(key) < 50+2+8+ID16Len || key[0] != VaultDerivedIndex || key[49] != KindIdxEntityTimelineRev {
		return Scope{}, "", 0, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, "", 0, ID16{}, err
	}
	entity, rest, err := DecodeEscapedString(key[50:])
	if err != nil || len(rest) != 8+ID16Len {
		return Scope{}, "", 0, ID16{}, ErrInvalidKey
	}
	createdAtNs, err := DecodeSignedTime(rest[:8])
	if err != nil {
		return Scope{}, "", 0, ID16{}, err
	}
	var id ID16
	copy(id[:], rest[8:24])
	return scope, entity, createdAtNs, id, nil
}

func RelEntityRevKey(scope Scope, entity string, id ID16, relHash Hash32) []byte {
	buf := EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxRelEntityRev), entity)
	buf = append(buf, id[:]...)
	return append(buf, relHash[:]...)
}

func FTSDocLedgerKey(scope Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxFTSDocLedger), id[:]...)
}

func FTSPostingKey(scope Scope, term string, field byte, id ID16) []byte {
	buf := EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxFTSPosting), term)
	buf = append(buf, field)
	return append(buf, id[:]...)
}

func FTSPostingTermPrefix(scope Scope, term string) []byte {
	return EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxFTSPosting), term)
}

func ParseFTSPostingKey(key []byte) (Scope, string, byte, ID16, error) {
	if len(key) < 50+2+1+ID16Len || key[0] != VaultDerivedIndex || key[49] != KindIdxFTSPosting {
		return Scope{}, "", 0, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, "", 0, ID16{}, err
	}
	term, rest, err := DecodeEscapedString(key[50:])
	if err != nil || len(rest) != 1+ID16Len {
		return Scope{}, "", 0, ID16{}, ErrInvalidKey
	}
	var id ID16
	copy(id[:], rest[1:17])
	return scope, term, rest[0], id, nil
}

func FTSTrigramKey(scope Scope, trigram string, id ID16) []byte {
	buf := EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxFTSTrigram), trigram)
	return append(buf, id[:]...)
}

func FTSTermDFKey(scope Scope, term string) []byte {
	return EncodeEscapedString(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxFTSTermDF), term)
}

func FTSStatsKey(scope Scope) []byte {
	return vaultKindPrefix(VaultDerivedIndex, scope, KindIdxFTSStats)
}

func ChangedVectorDeltaKey(scope Scope, spaceID Hash32, id ID16) []byte {
	buf := make([]byte, 0, 50+Hash32Len+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultDerivedIndex, scope, KindIdxChangedVectorDelta)...)
	buf = append(buf, spaceID[:]...)
	return append(buf, id[:]...)
}

func ChangedVectorDeltaSpacePrefix(scope Scope, spaceID Hash32) []byte {
	return append(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxChangedVectorDelta), spaceID[:]...)
}

func OrderedVectorDeltaKey(scope Scope, spaceID Hash32, vecSeq uint64, id ID16) []byte {
	buf := make([]byte, 0, 50+Hash32Len+8+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultDerivedIndex, scope, KindIdxOrderedVectorDelta)...)
	buf = append(buf, spaceID[:]...)
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], vecSeq)
	buf = append(buf, seqBuf[:]...)
	return append(buf, id[:]...)
}

func OrderedVectorDeltaSpacePrefix(scope Scope, spaceID Hash32) []byte {
	return append(vaultKindPrefix(VaultDerivedIndex, scope, KindIdxOrderedVectorDelta), spaceID[:]...)
}

func ParseOrderedVectorDeltaKey(key []byte) (Scope, Hash32, uint64, ID16, error) {
	if len(key) != 50+Hash32Len+8+ID16Len || key[0] != VaultDerivedIndex || key[49] != KindIdxOrderedVectorDelta {
		return Scope{}, Hash32{}, 0, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, Hash32{}, 0, ID16{}, err
	}
	var spaceID Hash32
	var id ID16
	copy(spaceID[:], key[50:82])
	seq := binary.BigEndian.Uint64(key[82:90])
	copy(id[:], key[90:106])
	return scope, spaceID, seq, id, nil
}

func IdempotencyReceiptKey(scope Scope, opIDHash Hash32) []byte {
	return append(vaultKindPrefix(VaultPrivateState, scope, KindPrivIdempotencyReceipt), opIDHash[:]...)
}

func AdvisoryLeaseKey(scope Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultPrivateState, scope, KindPrivAdvisoryLease), id[:]...)
}

func CalibrationSnapshotKey(scope Scope, spaceID Hash32) []byte {
	return append(vaultKindPrefix(VaultPrivateState, scope, KindPrivCalibrationSnapshot), spaceID[:]...)
}

func SpaceObligationKey(scope Scope, spaceID Hash32, id ID16) []byte {
	buf := make([]byte, 0, 50+Hash32Len+ID16Len)
	buf = append(buf, vaultKindPrefix(VaultPrivateState, scope, KindPrivSpaceObligation)...)
	buf = append(buf, spaceID[:]...)
	return append(buf, id[:]...)
}

func HNSWGraphChunkKey(scope Scope, spaceID Hash32, gen uint64, chunk uint32) []byte {
	buf := make([]byte, 0, 50+Hash32Len+8+4)
	buf = append(buf, vaultKindPrefix(VaultLocalAccelerator, scope, KindAccelHNSWGraphChunk)...)
	buf = append(buf, spaceID[:]...)
	var meta [12]byte
	binary.BigEndian.PutUint64(meta[0:8], gen)
	binary.BigEndian.PutUint32(meta[8:12], chunk)
	return append(buf, meta[:]...)
}

func HNSWManifestKey(scope Scope, spaceID Hash32) []byte {
	return append(vaultKindPrefix(VaultLocalAccelerator, scope, KindAccelHNSWManifest), spaceID[:]...)
}

func parseVaultIDKey(key []byte, top, kind byte) (Scope, ID16, error) {
	if len(key) != 50+ID16Len || key[0] != top || key[49] != kind {
		return Scope{}, ID16{}, ErrInvalidKey
	}
	scope, err := DecodeScope(key[1:49])
	if err != nil {
		return Scope{}, ID16{}, err
	}
	var id ID16
	copy(id[:], key[50:66])
	return scope, id, nil
}
