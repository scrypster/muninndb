package prefix

import "errors"

const (
	NodeRoot              byte = 0x46
	MigrationLedger       byte = 0x47
	DatasetGlobal         byte = 0x48
	Replication           byte = 0x49
	ProviderHealth        byte = 0x4A
	StagingScratch        byte = 0x4B
	VaultAuthoritative    byte = 0x50
	VaultDerivedIndex     byte = 0x51
	VaultPrivateState     byte = 0x52
	VaultLocalAccelerator byte = 0x53
)

const (
	KindMigrationRow     byte = 0x01
	KindImportProvenance byte = 0x02
)

const (
	KindGlobalVaultByName             byte = 0x01
	KindGlobalVaultNameByID           byte = 0x02
	KindGlobalAdminUser               byte = 0x03
	KindGlobalAPIKey                  byte = 0x04
	KindGlobalCapability              byte = 0x05
	KindGlobalAPIKeyVaultIdx          byte = 0x06
	KindGlobalCapabilityVaultIdx      byte = 0x07
	KindGlobalVaultConfig             byte = 0x08
	KindGlobalLegacyTruncatedVerifier byte = 0x09
	KindGlobalLegacyOpReceiptLocator  byte = 0x0A
	KindGlobalSealedLegacyArchive     byte = 0x0B
	KindGlobalBulkStagingJob          byte = 0x0C
)

const (
	KindReplEntry            byte = 0x01
	KindReplChainProof       byte = 0x02
	KindReplMeta             byte = 0x03
	KindReplHalt             byte = 0x04
	KindReplSnapshotProgress byte = 0x05
)

const (
	KindAuthHeaderV2        byte = 0x01
	KindAuthBodyV2          byte = 0x02
	KindAuthHardDeleteFence byte = 0x03
	KindAuthContentOwner    byte = 0x04
	KindAuthUpsertOwner     byte = 0x05
	KindAuthDigestState     byte = 0x06
	KindAuthProvenance      byte = 0x07
	KindAuthAssocEdge       byte = 0x08
	KindAuthArchiveAssoc    byte = 0x09
	KindAuthContradiction   byte = 0x0A
	KindAuthPASTransition   byte = 0x0B
	KindAuthOrdinal         byte = 0x0C
	KindAuthLineageMember   byte = 0x0D
	KindAuthLineageHead     byte = 0x0E
	KindAuthSupersedeDecl   byte = 0x0F
	KindAuthLineageConflict byte = 0x10
	KindAuthEntity          byte = 0x11
	KindAuthEntityMention   byte = 0x12
	KindAuthRelationship    byte = 0x13
	KindAuthCoOccurrence    byte = 0x14
	KindAuthEpisode         byte = 0x15
	KindAuthEpisodeFrame    byte = 0x16
	KindAuthCoherence       byte = 0x17
	KindAuthVaultWeights    byte = 0x18
	KindAuthSpaceSpec       byte = 0x19
	KindAuthVector          byte = 0x1A
	KindAuthActiveSpacePtr  byte = 0x1B
)

const (
	KindIdxVaultStats         byte = 0x01
	KindIdxState              byte = 0x02
	KindIdxCreated            byte = 0x03
	KindIdxTagExact           byte = 0x04
	KindIdxRawTagRange        byte = 0x05
	KindIdxCreator            byte = 0x06
	KindIdxRelevanceBucket    byte = 0x07
	KindIdxLastAccess         byte = 0x08
	KindIdxDenseOrdinal       byte = 0x09
	KindIdxRetiredBitmapPage  byte = 0x0A
	KindIdxAssocFwdSorted     byte = 0x0B
	KindIdxAssocRevSorted     byte = 0x0C
	KindIdxLineagePath        byte = 0x0D
	KindIdxEntityTimelineRev  byte = 0x0E
	KindIdxRelEntityRev       byte = 0x0F
	KindIdxFTSDocLedger       byte = 0x10
	KindIdxFTSPosting         byte = 0x11
	KindIdxFTSTrigram         byte = 0x12
	KindIdxFTSTermDF          byte = 0x13
	KindIdxFTSStats           byte = 0x14
	KindIdxChangedVectorDelta byte = 0x15
	KindIdxOrderedVectorDelta byte = 0x16
)

const (
	KindPrivIdempotencyReceipt    byte = 0x01
	KindPrivAdvisoryLease         byte = 0x02
	KindPrivDreamState            byte = 0x03
	KindPrivRecallEvent           byte = 0x04
	KindPrivRecallReadOnlyHeader  byte = 0x05
	KindPrivRecallLabel           byte = 0x06
	KindPrivRecallDayMarker       byte = 0x07
	KindPrivProspectiveIntent     byte = 0x08
	KindPrivCalibrationSnapshot   byte = 0x09
	KindPrivSpaceObligation       byte = 0x0A
	KindPrivWorkJob               byte = 0x0B
	KindPrivWorkDueIdx            byte = 0x0C
	KindPrivSpaceTransitionCursor byte = 0x0D
	KindPrivPendingEffectBundle   byte = 0x0E
)

const (
	KindAccelHNSWGraphChunk byte = 0x01
	KindAccelHNSWManifest   byte = 0x02
)

type LifecycleClass string

const (
	ClassLocal         LifecycleClass = "L"
	ClassGlobal        LifecycleClass = "G"
	ClassAuthoritative LifecycleClass = "A"
	ClassDerivedIndex  LifecycleClass = "I"
	ClassPrivateState  LifecycleClass = "W"
)

type ClearPolicy string

const (
	ClearNever           ClearPolicy = "never"
	ClearVaultDeleteOnly ClearPolicy = "vault_delete_only"
	ClearPrePublish      ClearPolicy = "pre_publish"
	ClearVaultRange      ClearPolicy = "vault_range"
)

type ExportPolicy string

const (
	ExportNever           ExportPolicy = "never"
	ExportAdminOnly       ExportPolicy = "admin_only"
	ExportLinearScan      ExportPolicy = "linear_scan"
	ExportRebuildOnImport ExportPolicy = "rebuild_on_import"
	ExportExclude         ExportPolicy = "exclude"
)

type SnapshotPolicy string

const (
	SnapshotExclude  SnapshotPolicy = "exclude"
	SnapshotInclude  SnapshotPolicy = "include"
	SnapshotMetaOnly SnapshotPolicy = "meta_only"
)

type TopLevelEntry struct {
	Byte           byte
	Name           string
	Owner          string
	Class          LifecycleClass
	ClearPolicy    ClearPolicy
	ExportPolicy   ExportPolicy
	SnapshotPolicy SnapshotPolicy
	VaultScoped    bool
	HasSubKinds    bool
}

type SubKindEntry struct {
	TopLevel       byte
	Kind           byte
	Name           string
	Owner          string
	Class          LifecycleClass
	ClearPolicy    ClearPolicy
	ExportPolicy   ExportPolicy
	SnapshotPolicy SnapshotPolicy
}

var (
	ErrInvalidTopLevel = errors.New("invalid v2 top-level prefix")
	ErrInvalidKey      = errors.New("invalid v2 key")
	ErrMalformedEscape = errors.New("malformed escaped string")
)

var topLevelRegistry = []TopLevelEntry{
	{NodeRoot, "NodeRoot", "storage", ClassLocal, ClearNever, ExportNever, SnapshotExclude, false, false},
	{MigrationLedger, "MigrationLedger", "upgrade", ClassLocal, ClearNever, ExportNever, SnapshotExclude, false, true},
	{DatasetGlobal, "DatasetGlobal", "global", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude, false, true},
	{Replication, "Replication", "replication", ClassLocal, ClearNever, ExportNever, SnapshotMetaOnly, false, true},
	{ProviderHealth, "ProviderHealth", "provider", ClassLocal, ClearNever, ExportNever, SnapshotExclude, false, false},
	{StagingScratch, "StagingScratch", "upgrade", ClassLocal, ClearPrePublish, ExportNever, SnapshotExclude, false, false},
	{VaultAuthoritative, "VaultAuthoritative", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude, true, true},
	{VaultDerivedIndex, "VaultDerivedIndex", "index", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude, true, true},
	{VaultPrivateState, "VaultPrivateState", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude, true, true},
	{VaultLocalAccelerator, "VaultLocalAccelerator", "index", ClassLocal, ClearVaultRange, ExportExclude, SnapshotExclude, true, true},
}

var subKindRegistry = []SubKindEntry{
	{MigrationLedger, KindMigrationRow, "MigrationRow", "upgrade", ClassLocal, ClearNever, ExportNever, SnapshotExclude},
	{MigrationLedger, KindImportProvenance, "ImportProvenance", "upgrade", ClassLocal, ClearNever, ExportNever, SnapshotExclude},

	{DatasetGlobal, KindGlobalVaultByName, "VaultByName", "global", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalVaultNameByID, "VaultNameByID", "global", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalAdminUser, "AdminUser", "auth", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalAPIKey, "APIKey", "auth", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalCapability, "Capability", "auth", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalAPIKeyVaultIdx, "APIKeyVaultIdx", "auth", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalCapabilityVaultIdx, "CapabilityVaultIdx", "auth", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalVaultConfig, "VaultConfig", "auth", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalLegacyTruncatedVerifier, "LegacyTruncatedVerifier", "auth", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalLegacyOpReceiptLocator, "LegacyOpReceiptLocator", "upgrade", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalSealedLegacyArchive, "SealedLegacyArchive", "upgrade", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},
	{DatasetGlobal, KindGlobalBulkStagingJob, "BulkStagingJob", "storage", ClassGlobal, ClearVaultDeleteOnly, ExportAdminOnly, SnapshotInclude},

	{Replication, KindReplEntry, "ReplicationEntry", "replication", ClassLocal, ClearNever, ExportNever, SnapshotExclude},
	{Replication, KindReplChainProof, "ReplicationChainProof", "replication", ClassLocal, ClearNever, ExportNever, SnapshotExclude},
	{Replication, KindReplMeta, "ReplicationMeta", "replication", ClassLocal, ClearNever, ExportNever, SnapshotInclude},
	{Replication, KindReplHalt, "ReplicationHalt", "replication", ClassLocal, ClearNever, ExportNever, SnapshotExclude},
	{Replication, KindReplSnapshotProgress, "SnapshotProgress", "replication", ClassLocal, ClearNever, ExportNever, SnapshotExclude},

	{VaultAuthoritative, KindAuthHeaderV2, "HeaderV2", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthBodyV2, "BodyV2", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthHardDeleteFence, "HardDeleteFence", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthContentOwner, "ContentOwner", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthUpsertOwner, "UpsertOwner", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthDigestState, "DigestState", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthProvenance, "Provenance", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthAssocEdge, "AssocEdge", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthArchiveAssoc, "ArchiveAssoc", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthContradiction, "Contradiction", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthPASTransition, "PASTransition", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthOrdinal, "Ordinal", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthLineageMember, "LineageMember", "lineage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthLineageHead, "LineageHead", "lineage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthSupersedeDecl, "SupersedeDecl", "lineage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthLineageConflict, "LineageConflict", "lineage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthEntity, "Entity", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthEntityMention, "EntityMention", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthRelationship, "Relationship", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthCoOccurrence, "CoOccurrence", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthEpisode, "Episode", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthEpisodeFrame, "EpisodeFrame", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthCoherence, "Coherence", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthVaultWeights, "VaultWeights", "storage", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthSpaceSpec, "SpaceSpec", "index", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthVector, "Vector", "index", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},
	{VaultAuthoritative, KindAuthActiveSpacePtr, "ActiveSpacePtr", "index", ClassAuthoritative, ClearVaultRange, ExportLinearScan, SnapshotInclude},

	{VaultDerivedIndex, KindIdxVaultStats, "VaultStats", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxState, "StateIdx", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxCreated, "CreatedIdx", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxTagExact, "TagExactIdx", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxRawTagRange, "RawTagRangeIdx", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxCreator, "CreatorIdx", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxRelevanceBucket, "RelevanceBucket", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxLastAccess, "LastAccessIdx", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxDenseOrdinal, "DenseOrdinal", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxRetiredBitmapPage, "RetiredBitmapPage", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxAssocFwdSorted, "AssocFwdSorted", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxAssocRevSorted, "AssocRevSorted", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxLineagePath, "LineagePath", "lineage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxEntityTimelineRev, "EntityTimelineRev", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxRelEntityRev, "RelEntityRev", "storage", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxFTSDocLedger, "FTSDocLedger", "index", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxFTSPosting, "FTSPosting", "index", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxFTSTrigram, "FTSTrigram", "index", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxFTSTermDF, "FTSTermDF", "index", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxFTSStats, "FTSStats", "index", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxChangedVectorDelta, "ChangedVectorDelta", "index", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},
	{VaultDerivedIndex, KindIdxOrderedVectorDelta, "OrderedVectorDelta", "index", ClassDerivedIndex, ClearVaultRange, ExportRebuildOnImport, SnapshotInclude},

	{VaultPrivateState, KindPrivIdempotencyReceipt, "IdempotencyReceipt", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivAdvisoryLease, "AdvisoryLease", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivDreamState, "DreamState", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivRecallEvent, "RecallEvent", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivRecallReadOnlyHeader, "RecallReadOnlyHeader", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivRecallLabel, "RecallLabel", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivRecallDayMarker, "RecallDayMarker", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivProspectiveIntent, "ProspectiveIntent", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivCalibrationSnapshot, "CalibrationSnapshot", "calibration", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivSpaceObligation, "SpaceObligation", "index", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivWorkJob, "WorkJob", "work", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivWorkDueIdx, "WorkDueIdx", "work", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivSpaceTransitionCursor, "SpaceTransitionCursor", "index", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},
	{VaultPrivateState, KindPrivPendingEffectBundle, "PendingEffectBundle", "storage", ClassPrivateState, ClearVaultRange, ExportExclude, SnapshotInclude},

	{VaultLocalAccelerator, KindAccelHNSWGraphChunk, "HNSWGraphChunk", "index", ClassLocal, ClearVaultRange, ExportExclude, SnapshotExclude},
	{VaultLocalAccelerator, KindAccelHNSWManifest, "HNSWManifest", "index", ClassLocal, ClearVaultRange, ExportExclude, SnapshotExclude},
}

func TopLevelAll() []TopLevelEntry {
	out := make([]TopLevelEntry, len(topLevelRegistry))
	copy(out, topLevelRegistry)
	return out
}

func SubKindsAll() []SubKindEntry {
	out := make([]SubKindEntry, len(subKindRegistry))
	copy(out, subKindRegistry)
	return out
}

func SubKindsFor(top byte) []SubKindEntry {
	var out []SubKindEntry
	for _, entry := range subKindRegistry {
		if entry.TopLevel == top {
			out = append(out, entry)
		}
	}
	return out
}

func IsLegacyReservedTopLevel(b byte) bool {
	return b <= 0x45 || b == 0xFF
}

func IsValidTopLevel(b byte) bool {
	if IsLegacyReservedTopLevel(b) {
		return false
	}
	_, ok := LookupTopLevel(b)
	return ok
}

func LookupTopLevel(b byte) (TopLevelEntry, bool) {
	for _, entry := range topLevelRegistry {
		if entry.Byte == b {
			return entry, true
		}
	}
	return TopLevelEntry{}, false
}

func LookupSubKind(top, kind byte) (SubKindEntry, bool) {
	for _, entry := range subKindRegistry {
		if entry.TopLevel == top && entry.Kind == kind {
			return entry, true
		}
	}
	return SubKindEntry{}, false
}

func SnapshotIncludesKey(key []byte) bool {
	if len(key) == 0 || !IsValidTopLevel(key[0]) {
		return false
	}
	switch key[0] {
	case DatasetGlobal, VaultAuthoritative, VaultDerivedIndex, VaultPrivateState:
		return true
	case Replication:
		return len(key) >= 2 && key[1] == KindReplMeta
	default:
		return false
	}
}

func ReplicatedKey(key []byte) bool {
	if len(key) == 0 {
		return false
	}
	switch key[0] {
	case DatasetGlobal, VaultAuthoritative, VaultDerivedIndex, VaultPrivateState:
		return true
	default:
		return false
	}
}

func ValidateKeyPrefix(key []byte) error {
	if len(key) == 0 {
		return ErrInvalidKey
	}
	if !IsValidTopLevel(key[0]) {
		return ErrInvalidTopLevel
	}
	return nil
}
