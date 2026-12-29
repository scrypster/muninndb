package codec

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type AdminUser struct {
	Username  string `json:"username"`
	PassHash  []byte `json:"pass_hash"`
	Salt      []byte
	Role      string
	CreatedAt time.Time `json:"created_at"`
}

type APIKey struct {
	ID          string `json:"id"`
	Vault       string `json:"vault"`
	Label       string `json:"label"`
	Mode        string `json:"mode"`
	Origin      string `json:"origin"`
	StorageHash []byte `json:"storage_hash"`
	KeyHash     [32]byte
	Prefix      string
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at"`
	RevokedAt   *time.Time
}

type Capability APIKey

type CredentialIndex struct {
	ID      string
	VaultID [16]byte
	KeyHash [32]byte
}

type VaultConfig struct {
	WorkflowExpiresAt *time.Time `json:"workflow_expires_at,omitempty"`
	VaultID           [16]byte
	Name              string            `json:"name"`
	Public            bool              `json:"public"`
	Plasticity        *PlasticityConfig `json:"plasticity"`
}

type PlasticityConfig struct {
	Version              int      `json:"version,omitempty"`
	Preset               string   `json:"preset,omitempty"`
	HebbianEnabled       *bool    `json:"hebbian_enabled,omitempty"`
	TemporalEnabled      *bool    `json:"temporal_enabled,omitempty"`
	AutoLinkNeighbors    *bool    `json:"auto_link_neighbors,omitempty"`
	HopDepth             *int     `json:"hop_depth,omitempty"`
	SemanticWeight       *float32 `json:"semantic_weight,omitempty"`
	FTSWeight            *float32 `json:"fts_weight,omitempty"`
	RelevanceFloor       *float32 `json:"relevance_floor,omitempty"`
	TemporalHalflife     *float32 `json:"temporal_halflife,omitempty"`
	TraversalProfile     *string  `json:"traversal_profile,omitempty"`
	ACTRDecay            *float64 `json:"actr_decay,omitempty"`
	ACTRHebScale         *float64 `json:"actr_heb_scale,omitempty"`
	ExperimentalCGDN     *bool    `json:"experimental_cgdn,omitempty"`
	PredictiveActivation *bool    `json:"predictive_activation,omitempty"`
	PASMaxInjections     *int     `json:"pas_max_injections,omitempty"`
	MaxEngrams           *int     `json:"max_engrams,omitempty"`
	RetentionDays        *float32 `json:"retention_days,omitempty"`
	AssocDecayFactor     *float32 `json:"assoc_decay_factor,omitempty"`
	AssocHalfLifeDays    *float32 `json:"assoc_half_life_days,omitempty"`
	AssocMinWeight       *float32 `json:"assoc_min_weight,omitempty"`
	ArchiveThreshold     *float64 `json:"archive_threshold,omitempty"`
	BehaviorMode         *string  `json:"behavior_mode,omitempty"`
	BehaviorInstructions *string  `json:"behavior_instructions,omitempty"`
	InlineEnrichment     *string  `json:"inline_enrichment,omitempty"`
	EnrichmentEnabled    *bool    `json:"enrichment_enabled,omitempty"`
	RecallMode           *string  `json:"recall_mode,omitempty"`
	ScoringFusion        *string  `json:"scoring_fusion,omitempty"`
	LTPThreshold         *int     `json:"ltp_threshold,omitempty"`
	LTPWeightFloor       *float32 `json:"ltp_weight_floor,omitempty"`
	ExcludeUntrusted     *bool    `json:"exclude_untrusted,omitempty"`
	MultiUser            *bool    `json:"multi_user,omitempty"`
	ReinforceOnRead      *bool    `json:"reinforce_on_read,omitempty"`
	ContradictionDebt    *bool    `json:"contradiction_debt,omitempty"`
	SemanticFloor        *float64 `json:"semantic_floor,omitempty"`
	ExcludeTags          []string `json:"exclude_tags,omitempty"`
	WriteTwinThreshold   *float64 `json:"write_twin_threshold,omitempty"`
	WriteTwinInline      *bool    `json:"write_twin_inline,omitempty"`
}

type ProviderHealth struct {
	BackendID           [32]byte
	State               uint8     `json:"state"`
	StatusCode          int       `json:"status_code,omitempty"`
	Reason              string    `json:"reason,omitempty"`
	RetryNotBefore      time.Time `json:"retry_not_before,omitempty"`
	RateLimitUntil      time.Time `json:"rate_limit_until,omitempty"`
	ProviderRetryUntil  time.Time `json:"provider_retry_until,omitempty"`
	ProviderRetryStatus int       `json:"provider_retry_status,omitempty"`
	ProviderRetryReason string    `json:"provider_retry_reason,omitempty"`
	Generation          uint64    `json:"generation,omitempty"`
	UpdatedAt           time.Time `json:"updated_at,omitempty"`
}

type Contradiction struct {
	A, B         [16]byte
	DetectedAtNs int64
	ConceptHash  uint32
	RelType      RelType
}

type PASTransition struct {
	Src, Dst [16]byte
	Count    uint32
}

type Ordinal struct {
	ParentID, ChildID [16]byte
	Ordinal           int32
}

type Coherence struct{ Counters [7]int64 }
type VaultWeights struct {
	Weights      [6]float64
	LearningRate float64
	UpdateCount  int64
	UpdatedAt    time.Time
}

type DreamState struct {
	LastDreamAtNs, EngramsAtDream int64
}

type Episode struct {
	ID         [16]byte   `json:"id"`
	Title      string     `json:"title"`
	CreatedAt  time.Time  `json:"created_at"`
	ClosedAt   *time.Time `json:"closed_at"`
	FrameCount int        `json:"frame_count"`
}

type EpisodeFrame struct {
	EpisodeID [16]byte  `json:"episode_id"`
	Position  uint64    `json:"position"`
	EngramID  [16]byte  `json:"engram_id"`
	AddedAt   time.Time `json:"added_at"`
	Note      string    `json:"note"`
}

type RecallSurfacedEntry struct {
	ID     string  `msgpack:"id"`
	Score  float32 `msgpack:"score"`
	Source uint8   `msgpack:"s,omitempty"`
	Abs    float32 `msgpack:"a,omitempty"`
	CM     float32 `msgpack:"c,omitempty"`
	Prior  float32 `msgpack:"b,omitempty"`
}

type RecallEvent struct {
	ID         [16]byte
	Context    []string              `msgpack:"context,omitempty"`
	Threshold  float32               `msgpack:"threshold,omitempty"`
	SurfacedAt int64                 `msgpack:"surfaced_at"`
	Entries    []RecallSurfacedEntry `msgpack:"entries"`
	Version    uint8                 `msgpack:"v,omitempty"`
	RecallCred []byte                `msgpack:"rc,omitempty"`
	RecallSess []byte                `msgpack:"rs,omitempty"`
}

type RecallReadOnlyHeader struct {
	EventID    [16]byte
	Unverified uint8  `msgpack:"u"`
	RecallCred []byte `msgpack:"rc"`
	RecallSess []byte `msgpack:"rs"`
	At         int64  `msgpack:"at"`
}

type RecallLabel struct {
	EventID, EngramID [16]byte
	CredHash          [8]byte
	Polarity          uint8  `msgpack:"p"`
	Count             uint32 `msgpack:"n"`
	FirstAt           int64  `msgpack:"t0"`
	LastAt            int64  `msgpack:"t1"`
	Membership        uint8  `msgpack:"m"`
	Rank              uint16 `msgpack:"r"`
	SetSize           uint16 `msgpack:"k"`
	Source            uint8  `msgpack:"s"`
	RecallCred        []byte `msgpack:"rc"`
	RecallSess        []byte `msgpack:"rs"`
	LabelSess         []byte `msgpack:"ls"`
	Self              uint8  `msgpack:"self"`
	Superseded        uint8  `msgpack:"sup"`
	Channel           uint8  `msgpack:"ch"`
}

type RecallDayMarker struct {
	DayID, EngramID [16]byte
	CredHash        [8]byte
	Posts           uint32 `msgpack:"n"`
	FirstAt         int64  `msgpack:"f"`
	BumpedAt        int64  `msgpack:"b"`
	Verified        uint32 `msgpack:"v,omitempty"`
	Token           uint32 `msgpack:"t,omitempty"`
	Legacy          uint32 `msgpack:"l,omitempty"`
	Positive        uint32 `msgpack:"p,omitempty"`
	Negative        uint32 `msgpack:"g,omitempty"`
}

type ProspectiveIntent struct {
	ID          [16]byte
	Cue         string
	OneShot     bool     `msgpack:"o"`
	CreatedAt   int64    `msgpack:"c"`
	FiredCount  uint32   `msgpack:"f"`
	LastFiredAt int64    `msgpack:"l"`
	Cues        []string `msgpack:"q"`
}

type HNSWManifest struct {
	SpaceID                                 [32]byte
	Version                                 uint32
	Generation, Sequence                    uint64
	Count, Dim, Entry, Chunks, Construction uint32
	Legacy                                  bool
	Checksum                                [32]byte
}

type BulkStagingJob struct {
	VaultID, JobID [16]byte
	Cursor         []byte
}

type PendingEffectBundle struct {
	ID      [16]byte
	Effects []byte
}

func validCredential(c APIKey) bool {
	if c.ID == "" || c.Vault == "" || c.KeyHash == [32]byte{} {
		return false
	}
	switch c.Mode {
	case "observe", "write", "full", "append":
		return true
	}
	return false
}

func encodeRecord(kind byte, key []byte, v any, valid bool) ([]byte, error) {
	if !valid {
		return nil, ErrMalformedPayload
	}
	if len(key)+EnvelopeOverheadBytes > MaxSingleRowBytes {
		return nil, ErrPayloadTooLarge
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, ErrMalformedPayload
	}
	if len(key)+len(payload)+EnvelopeOverheadBytes > MaxSingleRowBytes {
		return nil, ErrPayloadTooLarge
	}
	return EncodeEnvelope(kind, CurrentVersion, payload)
}

func decodeRecord[T any](raw []byte, kind byte, encode func(T) ([]byte, error)) (T, error) {
	var v T
	if len(raw) > MaxSingleRowBytes {
		return v, ErrPayloadTooLarge
	}
	data, err := DecodeEnvelope(raw, kind, CurrentVersion)
	if err != nil {
		return v, err
	}
	if err = json.Unmarshal(data, &v); err != nil {
		return v, ErrMalformedPayload
	}
	canonical, err := encode(v)
	if err != nil {
		return v, err
	}
	if !bytes.Equal(raw, canonical) {
		return v, ErrMalformedPayload
	}
	return v, nil
}

const MaxHNSWChunkBytes = MaxSingleRowBytes - 94 - EnvelopeOverheadBytes

func EncodeHNSWGraphChunk(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, ErrMalformedPayload
	}
	if len(data) > MaxHNSWChunkBytes {
		return nil, ErrPayloadTooLarge
	}
	return EncodeEnvelope(KindHNSWGraphChunk, CurrentVersion, data)
}

func DecodeHNSWGraphChunk(raw []byte) ([]byte, error) {
	if len(raw) > MaxHNSWChunkBytes+EnvelopeOverheadBytes {
		return nil, ErrPayloadTooLarge
	}
	data, err := DecodeEnvelope(raw, KindHNSWGraphChunk, CurrentVersion)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, ErrMalformedPayload
	}
	return bytes.Clone(data), nil
}

const (
	KindHNSWGraphChunk byte = 0x30 + iota
	KindAdminUser
	KindAPIKey
	KindCapability
	KindAPIKeyVaultIdx
	KindCapabilityVaultIdx
	KindBulkStagingJob
	KindProviderHealth
	KindContradiction
	KindPASTransition
	KindOrdinal
	KindEpisode
	KindEpisodeFrame
	KindCoherence
	KindVaultWeights
	KindDreamState
	KindRecallEvent
	KindRecallReadOnlyHeader
	KindRecallLabel
	KindRecallDayMarker
	KindProspectiveIntent
	KindPendingEffectBundle
	KindHNSWManifest
)

func EncodeAdminUser(v AdminUser) ([]byte, error) {
	return encodeRecord(KindAdminUser, prefix.GlobalAdminUserKey(prefix.ID16{}, v.Username), v, v.Username != "" && len(v.PassHash) > 0)
}

func DecodeAdminUser(raw []byte) (AdminUser, error) {
	return decodeRecord(raw, KindAdminUser, EncodeAdminUser)
}

func EncodeAPIKey(v APIKey) ([]byte, error) {
	return encodeRecord(KindAPIKey, prefix.GlobalAPIKeyKey(prefix.ID16{}, v.KeyHash), v, validCredential(v) && (v.Prefix == "" || v.Prefix == "mk_"))
}

func DecodeAPIKey(raw []byte) (APIKey, error) { return decodeRecord(raw, KindAPIKey, EncodeAPIKey) }

func EncodeCapability(v Capability) ([]byte, error) {
	return encodeRecord(KindCapability, prefix.GlobalCapabilityKey(prefix.ID16{}, v.KeyHash), v, validCredential(APIKey(v)) && v.ExpiresAt != nil && !v.ExpiresAt.IsZero() && (v.Prefix == "" || v.Prefix == "cap_"))
}

func DecodeCapability(raw []byte) (Capability, error) {
	return decodeRecord(raw, KindCapability, EncodeCapability)
}

func EncodeAPIKeyVaultIdx(v CredentialIndex) ([]byte, error) {
	return encodeRecord(KindAPIKeyVaultIdx, prefix.GlobalAPIKeyVaultIdxKey(prefix.ID16{}, v.VaultID, v.ID), v, v.ID != "" && v.VaultID != [16]byte{} && v.KeyHash != [32]byte{})
}

func DecodeAPIKeyVaultIdx(raw []byte) (CredentialIndex, error) {
	return decodeRecord(raw, KindAPIKeyVaultIdx, EncodeAPIKeyVaultIdx)
}

func EncodeCapabilityVaultIdx(v CredentialIndex) ([]byte, error) {
	return encodeRecord(KindCapabilityVaultIdx, prefix.GlobalCapabilityVaultIdxKey(prefix.ID16{}, v.VaultID, v.ID), v, v.ID != "" && v.VaultID != [16]byte{} && v.KeyHash != [32]byte{})
}

func DecodeCapabilityVaultIdx(raw []byte) (CredentialIndex, error) {
	return decodeRecord(raw, KindCapabilityVaultIdx, EncodeCapabilityVaultIdx)
}

func EncodeVaultConfig(v VaultConfig) ([]byte, error) {
	return encodeRecord(KindVaultConfig, prefix.GlobalVaultConfigKey(prefix.ID16{}, v.VaultID), v, v.VaultID != [16]byte{} && v.Name != "")
}

func DecodeVaultConfig(raw []byte) (VaultConfig, error) {
	return decodeRecord(raw, KindVaultConfig, EncodeVaultConfig)
}

func EncodeBulkStagingJob(v BulkStagingJob) ([]byte, error) {
	return encodeRecord(KindBulkStagingJob, prefix.BulkStagingJobKey(prefix.ID16{}, v.VaultID, v.JobID), v, v.VaultID != [16]byte{} && v.JobID != [16]byte{})
}

func DecodeBulkStagingJob(raw []byte) (BulkStagingJob, error) {
	return decodeRecord(raw, KindBulkStagingJob, EncodeBulkStagingJob)
}

func EncodeProviderHealth(v ProviderHealth) ([]byte, error) {
	return encodeRecord(KindProviderHealth, prefix.ProviderHealthKey(v.BackendID), v, v.BackendID != [32]byte{} && v.State <= 4)
}

func DecodeProviderHealth(raw []byte) (ProviderHealth, error) {
	return decodeRecord(raw, KindProviderHealth, EncodeProviderHealth)
}

func EncodeContradiction(v Contradiction) ([]byte, error) {
	return encodeRecord(KindContradiction, prefix.ContradictionKey(prefix.Scope{}, v.A, v.B), v, v.A != [16]byte{} && bytes.Compare(v.A[:], v.B[:]) < 0)
}

func DecodeContradiction(raw []byte) (Contradiction, error) {
	return decodeRecord(raw, KindContradiction, EncodeContradiction)
}

func EncodePASTransition(v PASTransition) ([]byte, error) {
	return encodeRecord(KindPASTransition, prefix.PASTransitionKey(prefix.Scope{}, v.Src, v.Dst), v, v.Src != [16]byte{} && v.Dst != [16]byte{})
}

func DecodePASTransition(raw []byte) (PASTransition, error) {
	return decodeRecord(raw, KindPASTransition, EncodePASTransition)
}

func EncodeOrdinal(v Ordinal) ([]byte, error) {
	return encodeRecord(KindOrdinal, prefix.OrdinalKey(prefix.Scope{}, v.ParentID, v.ChildID), v, v.ParentID != [16]byte{} && v.ChildID != [16]byte{} && v.ParentID != v.ChildID && v.Ordinal >= 0)
}

func DecodeOrdinal(raw []byte) (Ordinal, error) { return decodeRecord(raw, KindOrdinal, EncodeOrdinal) }

func EncodeEpisode(v Episode) ([]byte, error) {
	return encodeRecord(KindEpisode, prefix.EpisodeKey(prefix.Scope{}, v.ID), v, v.ID != [16]byte{} && v.FrameCount >= 0)
}

func DecodeEpisode(raw []byte) (Episode, error) { return decodeRecord(raw, KindEpisode, EncodeEpisode) }

func EncodeEpisodeFrame(v EpisodeFrame) ([]byte, error) {
	return encodeRecord(KindEpisodeFrame, prefix.EpisodeFrameKey(prefix.Scope{}, v.EpisodeID, v.Position), v, v.EpisodeID != [16]byte{} && v.EngramID != [16]byte{})
}

func DecodeEpisodeFrame(raw []byte) (EpisodeFrame, error) {
	return decodeRecord(raw, KindEpisodeFrame, EncodeEpisodeFrame)
}

func EncodeCoherence(v Coherence) ([]byte, error) {
	return encodeRecord(KindCoherence, prefix.CoherenceKey(prefix.Scope{}), v, true)
}

func DecodeCoherence(raw []byte) (Coherence, error) {
	return decodeRecord(raw, KindCoherence, EncodeCoherence)
}

func EncodeVaultWeights(v VaultWeights) ([]byte, error) {
	return encodeRecord(KindVaultWeights, prefix.VaultWeightsKey(prefix.Scope{}), v, true)
}

func DecodeVaultWeights(raw []byte) (VaultWeights, error) {
	return decodeRecord(raw, KindVaultWeights, EncodeVaultWeights)
}

func EncodeDreamState(v DreamState) ([]byte, error) {
	return encodeRecord(KindDreamState, prefix.DreamStateKey(prefix.Scope{}), v, true)
}

func DecodeDreamState(raw []byte) (DreamState, error) {
	return decodeRecord(raw, KindDreamState, EncodeDreamState)
}

func EncodeRecallEvent(v RecallEvent) ([]byte, error) {
	return encodeRecord(KindRecallEvent, prefix.RecallEventKey(prefix.Scope{}, v.ID), v, v.ID != [16]byte{})
}

func DecodeRecallEvent(raw []byte) (RecallEvent, error) {
	return decodeRecord(raw, KindRecallEvent, EncodeRecallEvent)
}

func EncodeRecallReadOnlyHeader(v RecallReadOnlyHeader) ([]byte, error) {
	return encodeRecord(KindRecallReadOnlyHeader, prefix.RecallReadOnlyHeaderKey(prefix.Scope{}, v.EventID), v, v.EventID != [16]byte{})
}

func DecodeRecallReadOnlyHeader(raw []byte) (RecallReadOnlyHeader, error) {
	return decodeRecord(raw, KindRecallReadOnlyHeader, EncodeRecallReadOnlyHeader)
}

func EncodeRecallLabel(v RecallLabel) ([]byte, error) {
	return encodeRecord(KindRecallLabel, prefix.RecallLabelKey(prefix.Scope{}, v.EventID, v.EngramID, v.CredHash), v, v.EventID != [16]byte{} && v.EngramID != [16]byte{} && v.Polarity <= 1)
}

func DecodeRecallLabel(raw []byte) (RecallLabel, error) {
	return decodeRecord(raw, KindRecallLabel, EncodeRecallLabel)
}

func EncodeRecallDayMarker(v RecallDayMarker) ([]byte, error) {
	return encodeRecord(KindRecallDayMarker, prefix.RecallDayMarkerKey(prefix.Scope{}, v.DayID, v.EngramID, v.CredHash), v, v.EngramID != [16]byte{})
}

func DecodeRecallDayMarker(raw []byte) (RecallDayMarker, error) {
	return decodeRecord(raw, KindRecallDayMarker, EncodeRecallDayMarker)
}

func EncodeProspectiveIntent(v ProspectiveIntent) ([]byte, error) {
	return encodeRecord(KindProspectiveIntent, prefix.ProspectiveIntentKey(prefix.Scope{}, v.Cue, v.ID), v, v.ID != [16]byte{} && v.Cue != "")
}

func DecodeProspectiveIntent(raw []byte) (ProspectiveIntent, error) {
	return decodeRecord(raw, KindProspectiveIntent, EncodeProspectiveIntent)
}

func EncodePendingEffectBundle(v PendingEffectBundle) ([]byte, error) {
	return encodeRecord(KindPendingEffectBundle, prefix.PendingEffectBundleKey(prefix.Scope{}, v.ID), v, v.ID != [16]byte{})
}

func DecodePendingEffectBundle(raw []byte) (PendingEffectBundle, error) {
	return decodeRecord(raw, KindPendingEffectBundle, EncodePendingEffectBundle)
}

func EncodeHNSWManifest(v HNSWManifest) ([]byte, error) {
	return encodeRecord(KindHNSWManifest, prefix.HNSWManifestKey(prefix.Scope{}, v.SpaceID), v, v.SpaceID != [32]byte{} && v.Generation > 0 && v.Chunks > 0 && v.Dim > 0 && v.Entry < v.Count)
}

func DecodeHNSWManifest(raw []byte) (HNSWManifest, error) {
	return decodeRecord(raw, KindHNSWManifest, EncodeHNSWManifest)
}

func validateDomain(key, value []byte) error {
	var s prefix.Scope
	if key[0] == prefix.DatasetGlobal {
		s.DatasetID = prefix.ID16(key[2:])
	} else if key[0] != prefix.ProviderHealth {
		s, _ = prefix.DecodeScope(key[1:])
	}
	match := func(expected []byte, err error) error {
		if err != nil {
			return err
		}
		if !bytes.Equal(key, expected) {
			return ErrMalformedPayload
		}
		return nil
	}
	switch key[0] {
	case prefix.DatasetGlobal:
		switch key[1] {
		case prefix.KindGlobalAdminUser:
			v, err := DecodeDomainRow(key, value, DecodeAdminUser)
			return match(prefix.GlobalAdminUserKey(s.DatasetID, v.Username), err)
		case prefix.KindGlobalAPIKey:
			v, err := DecodeDomainRow(key, value, DecodeAPIKey)
			return match(prefix.GlobalAPIKeyKey(s.DatasetID, v.KeyHash), err)
		case prefix.KindGlobalCapability:
			v, err := DecodeDomainRow(key, value, DecodeCapability)
			return match(prefix.GlobalCapabilityKey(s.DatasetID, v.KeyHash), err)
		case prefix.KindGlobalAPIKeyVaultIdx:
			v, err := DecodeDomainRow(key, value, DecodeAPIKeyVaultIdx)
			return match(prefix.GlobalAPIKeyVaultIdxKey(s.DatasetID, v.VaultID, v.ID), err)
		case prefix.KindGlobalCapabilityVaultIdx:
			v, err := DecodeDomainRow(key, value, DecodeCapabilityVaultIdx)
			return match(prefix.GlobalCapabilityVaultIdxKey(s.DatasetID, v.VaultID, v.ID), err)
		case prefix.KindGlobalVaultConfig:
			v, err := DecodeDomainRow(key, value, DecodeVaultConfig)
			return match(prefix.GlobalVaultConfigKey(s.DatasetID, v.VaultID), err)
		case prefix.KindGlobalBulkStagingJob:
			v, err := DecodeBulkStagingJob(value)
			return match(prefix.BulkStagingJobKey(s.DatasetID, v.VaultID, v.JobID), err)
		}
	case prefix.VaultAuthoritative:
		switch key[49] {
		case prefix.KindAuthContradiction:
			v, err := DecodeDomainRow(key, value, DecodeContradiction)
			return match(prefix.ContradictionKey(s, v.A, v.B), err)
		case prefix.KindAuthPASTransition:
			v, err := DecodeDomainRow(key, value, DecodePASTransition)
			return match(prefix.PASTransitionKey(s, v.Src, v.Dst), err)
		case prefix.KindAuthOrdinal:
			v, err := DecodeDomainRow(key, value, DecodeOrdinal)
			return match(prefix.OrdinalKey(s, v.ParentID, v.ChildID), err)
		case prefix.KindAuthEpisode:
			v, err := DecodeDomainRow(key, value, DecodeEpisode)
			return match(prefix.EpisodeKey(s, v.ID), err)
		case prefix.KindAuthEpisodeFrame:
			v, err := DecodeDomainRow(key, value, DecodeEpisodeFrame)
			return match(prefix.EpisodeFrameKey(s, v.EpisodeID, v.Position), err)
		case prefix.KindAuthCoherence:
			_, err := DecodeDomainRow(key, value, DecodeCoherence)
			return match(prefix.CoherenceKey(s), err)
		case prefix.KindAuthVaultWeights:
			_, err := DecodeDomainRow(key, value, DecodeVaultWeights)
			return match(prefix.VaultWeightsKey(s), err)
		}
	case prefix.VaultPrivateState:
		switch key[49] {
		case prefix.KindPrivDreamState:
			_, err := DecodeDomainRow(key, value, DecodeDreamState)
			return match(prefix.DreamStateKey(s), err)
		case prefix.KindPrivRecallEvent:
			v, err := DecodeDomainRow(key, value, DecodeRecallEvent)
			return match(prefix.RecallEventKey(s, v.ID), err)
		case prefix.KindPrivRecallReadOnlyHeader:
			v, err := DecodeDomainRow(key, value, DecodeRecallReadOnlyHeader)
			return match(prefix.RecallReadOnlyHeaderKey(s, v.EventID), err)
		case prefix.KindPrivRecallLabel:
			v, err := DecodeDomainRow(key, value, DecodeRecallLabel)
			return match(prefix.RecallLabelKey(s, v.EventID, v.EngramID, v.CredHash), err)
		case prefix.KindPrivRecallDayMarker:
			v, err := DecodeDomainRow(key, value, DecodeRecallDayMarker)
			return match(prefix.RecallDayMarkerKey(s, v.DayID, v.EngramID, v.CredHash), err)
		case prefix.KindPrivProspectiveIntent:
			v, err := DecodeDomainRow(key, value, DecodeProspectiveIntent)
			return match(prefix.ProspectiveIntentKey(s, v.Cue, v.ID), err)
		case prefix.KindPrivPendingEffectBundle:
			v, err := DecodePendingEffectBundle(value)
			return match(prefix.PendingEffectBundleKey(s, v.ID), err)
		}
	case prefix.VaultLocalAccelerator:
		switch key[49] {
		case prefix.KindAccelHNSWManifest:
			v, err := DecodeHNSWManifest(value)
			return match(prefix.HNSWManifestKey(s, v.SpaceID), err)
		}
	case prefix.ProviderHealth:
		v, err := DecodeDomainRow(key, value, DecodeProviderHealth)
		return match(prefix.ProviderHealthKey(v.BackendID), err)
	}
	return ErrPrefixKindMismatch
}
