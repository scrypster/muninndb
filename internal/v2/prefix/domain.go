package prefix

import (
	"encoding/binary"
	"strings"

	"github.com/dchest/siphash"
	"golang.org/x/text/unicode/norm"
)

func EntityNameHash(name string) [8]byte {
	name = strings.ToLower(strings.TrimSpace(norm.NFKC.String(name)))
	var h [8]byte
	binary.BigEndian.PutUint64(h[:], siphash.Hash(0x736f6d6570736575, 0x646f72616e646f6d, []byte(name)))
	return h
}

func GlobalAdminUserKey(dataset ID16, user string) []byte {
	return EncodeEscapedString(DatasetGlobalKindRange(KindGlobalAdminUser, dataset).Lower, user)
}

func CredentialIndexPrefix(dataset, vault ID16, kind byte) []byte {
	return append(DatasetGlobalKindRange(kind, dataset).Lower, vault[:]...)
}

func GlobalAPIKeyVaultIdxKey(dataset, vault ID16, id string) []byte {
	return EncodeEscapedString(CredentialIndexPrefix(dataset, vault, KindGlobalAPIKeyVaultIdx), id)
}

func GlobalCapabilityVaultIdxKey(dataset, vault ID16, id string) []byte {
	return EncodeEscapedString(CredentialIndexPrefix(dataset, vault, KindGlobalCapabilityVaultIdx), id)
}

func ParseGlobalAdminUserKey(key []byte) (ID16, string, error) {
	if ValidateReplicatedKey(key) != nil || key[0] != DatasetGlobal || key[1] != KindGlobalAdminUser {
		return ID16{}, "", ErrInvalidKey
	}
	name, _, err := DecodeEscapedString(key[18:])
	return ID16(key[2:]), name, err
}

func ParseGlobalVaultConfigKey(key []byte) (ID16, ID16, error) {
	if len(key) != 34 || key[0] != DatasetGlobal || key[1] != KindGlobalVaultConfig {
		return ID16{}, ID16{}, ErrInvalidKey
	}
	return ID16(key[2:]), ID16(key[18:]), nil
}

func ParseCredentialKey(key []byte) (ID16, Hash32, error) {
	if len(key) != 50 || key[0] != DatasetGlobal || (key[1] != KindGlobalAPIKey && key[1] != KindGlobalCapability) {
		return ID16{}, Hash32{}, ErrInvalidKey
	}
	return ID16(key[2:]), Hash32(key[18:]), nil
}

func ParseCredentialIndexKey(key []byte) (ID16, ID16, string, error) {
	if ValidateReplicatedKey(key) != nil || key[0] != DatasetGlobal || (key[1] != KindGlobalAPIKeyVaultIdx && key[1] != KindGlobalCapabilityVaultIdx) {
		return ID16{}, ID16{}, "", ErrInvalidKey
	}
	id, _, err := DecodeEscapedString(key[34:])
	return ID16(key[2:]), ID16(key[18:]), id, err
}

func ParseProviderHealthKey(key []byte) (Hash32, error) {
	if len(key) != 33 || key[0] != ProviderHealth {
		return Hash32{}, ErrInvalidKey
	}
	return Hash32(key[1:]), nil
}

func PASTransitionKey(s Scope, src, dst ID16) []byte {
	return append(append(vaultKindPrefix(VaultAuthoritative, s, KindAuthPASTransition), src[:]...), dst[:]...)
}

func OrdinalPrefix(s Scope, parent ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, s, KindAuthOrdinal), parent[:]...)
}

func OrdinalKey(s Scope, parent, child ID16) []byte {
	return append(OrdinalPrefix(s, parent), child[:]...)
}

func ParsePairKey(key []byte) (Scope, ID16, ID16, error) {
	if len(key) != 82 || key[0] != VaultAuthoritative {
		return Scope{}, ID16{}, ID16{}, ErrInvalidKey
	}
	switch key[49] {
	case KindAuthContradiction, KindAuthPASTransition, KindAuthOrdinal:
		s, err := DecodeScope(key[1:])
		return s, ID16(key[50:]), ID16(key[66:]), err
	default:
		return Scope{}, ID16{}, ID16{}, ErrInvalidKey
	}
}

func EpisodeKey(s Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, s, KindAuthEpisode), id[:]...)
}

func ParseEpisodeKey(key []byte) (Scope, ID16, error) {
	return parseVaultIDKey(key, VaultAuthoritative, KindAuthEpisode)
}

func EpisodeFramePrefix(s Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultAuthoritative, s, KindAuthEpisodeFrame), id[:]...)
}

func EpisodeFrameKey(s Scope, id ID16, position uint64) []byte {
	return binary.BigEndian.AppendUint64(EpisodeFramePrefix(s, id), position)
}

func ParseEpisodeFrameKey(key []byte) (Scope, ID16, uint64, error) {
	if len(key) != 74 {
		return Scope{}, ID16{}, 0, ErrInvalidKey
	}
	s, id, err := parseVaultIDKey(key[:66], VaultAuthoritative, KindAuthEpisodeFrame)
	return s, id, binary.BigEndian.Uint64(key[66:]), err
}

func CoherenceKey(s Scope) []byte { return vaultKindPrefix(VaultAuthoritative, s, KindAuthCoherence) }
func VaultWeightsKey(s Scope) []byte {
	return vaultKindPrefix(VaultAuthoritative, s, KindAuthVaultWeights)
}

func DreamStateKey(s Scope) []byte { return vaultKindPrefix(VaultPrivateState, s, KindPrivDreamState) }
func RecallEventKey(s Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultPrivateState, s, KindPrivRecallEvent), id[:]...)
}

func RecallReadOnlyHeaderKey(s Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultPrivateState, s, KindPrivRecallReadOnlyHeader), id[:]...)
}

func ParseRecallEventKey(key []byte) (Scope, ID16, error) {
	return parseVaultIDKey(key, VaultPrivateState, KindPrivRecallEvent)
}

func ParseRecallReadOnlyHeaderKey(key []byte) (Scope, ID16, error) {
	return parseVaultIDKey(key, VaultPrivateState, KindPrivRecallReadOnlyHeader)
}

func RecallLabelKey(s Scope, event, id ID16, cred [8]byte) []byte {
	k := append(vaultKindPrefix(VaultPrivateState, s, KindPrivRecallLabel), event[:]...)
	return append(append(k, id[:]...), cred[:]...)
}

func RecallDayMarkerKey(s Scope, day, id ID16, cred [8]byte) []byte {
	k := append(vaultKindPrefix(VaultPrivateState, s, KindPrivRecallDayMarker), day[:]...)
	return append(append(k, id[:]...), cred[:]...)
}

func ParseRecallChildKey(key []byte) (Scope, ID16, ID16, [8]byte, error) {
	if len(key) != 90 || key[0] != VaultPrivateState || (key[49] != KindPrivRecallLabel && key[49] != KindPrivRecallDayMarker) {
		return Scope{}, ID16{}, ID16{}, [8]byte{}, ErrInvalidKey
	}
	s, err := DecodeScope(key[1:])
	return s, ID16(key[50:]), ID16(key[66:]), [8]byte(key[82:]), err
}

func ProspectiveIntentKey(s Scope, cue string, id ID16) []byte {
	return append(EncodeEscapedString(vaultKindPrefix(VaultPrivateState, s, KindPrivProspectiveIntent), cue), id[:]...)
}

func ParseProspectiveIntentKey(key []byte) (Scope, string, ID16, error) {
	if len(key) < 50 || key[0] != VaultPrivateState || key[49] != KindPrivProspectiveIntent {
		return Scope{}, "", ID16{}, ErrInvalidKey
	}
	cue, rest, err := DecodeEscapedString(key[50:])
	if err != nil || cue == "" || len(rest) != 16 {
		return Scope{}, "", ID16{}, ErrInvalidKey
	}
	s, err := DecodeScope(key[1:])
	return s, cue, ID16(rest), err
}

func HNSWChunkPrefix(s Scope, space Hash32) []byte {
	return append(vaultKindPrefix(VaultLocalAccelerator, s, KindAccelHNSWGraphChunk), space[:]...)
}

func ParseHNSWGraphChunkKey(key []byte) (Scope, Hash32, uint64, uint32, error) {
	if len(key) != 94 || key[0] != VaultLocalAccelerator || key[49] != KindAccelHNSWGraphChunk {
		return Scope{}, Hash32{}, 0, 0, ErrInvalidKey
	}
	s, err := DecodeScope(key[1:])
	return s, Hash32(key[50:]), binary.BigEndian.Uint64(key[82:]), binary.BigEndian.Uint32(key[90:]), err
}

func ParseHNSWManifestKey(key []byte) (Scope, Hash32, error) {
	if len(key) != 82 || key[0] != VaultLocalAccelerator || key[49] != KindAccelHNSWManifest {
		return Scope{}, Hash32{}, ErrInvalidKey
	}
	s, err := DecodeScope(key[1:])
	return s, Hash32(key[50:]), err
}

func BulkStagingJobKey(ds, vault, job ID16) []byte {
	return append(append(DatasetGlobalKindRange(KindGlobalBulkStagingJob, ds).Lower, vault[:]...), job[:]...)
}

func PendingEffectBundleKey(s Scope, id ID16) []byte {
	return append(vaultKindPrefix(VaultPrivateState, s, KindPrivPendingEffectBundle), id[:]...)
}

func ParseVaultSingletonKey(key []byte) (Scope, error) {
	if len(key) != VaultKindPrefixLen {
		return Scope{}, ErrInvalidKey
	}
	if key[0] == VaultAuthoritative && (key[49] == KindAuthCoherence || key[49] == KindAuthVaultWeights) ||
		key[0] == VaultPrivateState && key[49] == KindPrivDreamState {
		return DecodeScope(key[1:])
	}
	return Scope{}, ErrInvalidKey
}

func ParseBulkStagingJobKey(key []byte) (ID16, ID16, ID16, error) {
	if len(key) != 50 || key[0] != DatasetGlobal || key[1] != KindGlobalBulkStagingJob {
		return ID16{}, ID16{}, ID16{}, ErrInvalidKey
	}
	return ID16(key[2:]), ID16(key[18:]), ID16(key[34:]), nil
}

func ParsePendingEffectBundleKey(key []byte) (Scope, ID16, error) {
	return parseVaultIDKey(key, VaultPrivateState, KindPrivPendingEffectBundle)
}

func GlobalLegacyTruncatedVerifierKey(dataset ID16, kind byte, hash Hash32) []byte {
	lo := append(DatasetGlobalKindRange(KindGlobalLegacyTruncatedVerifier, dataset).Lower, kind)
	return append(lo, hash[:]...)
}

func LocalAcceleratorRange(scope Scope) KeyRange {
	lo := vaultScopePrefix(VaultLocalAccelerator, scope)
	return KeyRange{Lower: lo, Upper: PrefixUpperBound(lo)}
}
