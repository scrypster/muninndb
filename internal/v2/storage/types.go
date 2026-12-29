package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"time"
	"unsafe"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/oklog/ulid/v2"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/work"
)

var (
	ErrNotFound                 = errors.New("storage: not found")
	ErrTargetNotLive            = errors.New("storage: enrichment target no longer live")
	ErrConflict                 = errors.New("storage: conflict")
	ErrOverloaded               = errors.New("storage: admission queue full")
	ErrTooLarge                 = errors.New("storage: command exceeds 16 MiB limit")
	ErrStoreClosed              = errors.New("storage: store is closed")
	ErrStoreFenced              = errors.New("storage: store is fenced after uncertain commit")
	ErrNotLeader                = errors.New("storage: node does not hold active leader lease")
	ErrVaultNotFound            = errors.New("storage: vault not found")
	ErrVaultExists              = errors.New("storage: vault already exists")
	ErrIncarnationMismatch      = errors.New("storage: vault incarnation mismatch")
	ErrDanglingEndpoint         = errors.New("storage: association endpoint does not exist")
	ErrRestoreRequired          = errors.New("storage: restore required to leave soft_deleted state")
	ErrInvalidRequest           = errors.New("storage: invalid request")
	ErrReplicationHalted        = errors.New("storage: replication halted")
	ErrReplicationSequence      = errors.New("storage: replication sequence mismatch")
	ErrReplicationDigest        = errors.New("storage: replication digest mismatch")
	ErrSnapshotUnauthenticated  = errors.New("storage: snapshot manifest authentication failed")
	ErrUnanchoredStandaloneData = errors.New("storage: populated standalone data requires baseline anchor or recovery grant before cluster entry")
	ErrCallerVectorProtected    = errors.New("storage: caller-supplied vector cannot be overwritten by generated vector")
	ErrInvalidTagValue          = errors.New("storage: invalid tag value")
	ErrDimensionMismatch        = errors.New("storage: vector dimension mismatch")
	ErrInstallInProgress        = errors.New("storage: snapshot installation in progress")
)

const (
	DefaultQueueMaxEnvelopes     = 1024
	DefaultQueueMaxBytes         = 64 * 1024 * 1024
	DefaultMaxSingleCommandBytes = 16 * 1024 * 1024
	DefaultGroupCommitDelay      = 250 * time.Microsecond
	DefaultGroupCommitMaxReqs    = 64
	DefaultGroupCommitMaxBytes   = 1 * 1024 * 1024
	DefaultBodyCacheCapacity     = 4096
	DefaultMaintenanceInterval   = 16
)

type Stamp struct {
	DatasetID      [16]byte
	VaultID        [16]byte
	IncarnationID  [16]byte
	Seq            uint64
	PolicyRev      uint64
	SpaceRev       uint64
	ContradictsRev uint64
}

type Commit struct {
	Seq    uint64
	Ticket work.Ticket
	Result any
}

type KV struct {
	Key   []byte
	Value []byte
}

type ScoredID struct {
	ID    [16]byte
	Score float64
}

type RoleKind uint8

const (
	RoleStandalone RoleKind = 0
	RoleUnknown    RoleKind = 1
	RoleFollower   RoleKind = 2
	RoleLeader     RoleKind = 3
)

type RoleFence struct {
	Role              RoleKind
	LeaderID          string
	Term              uint64
	HistoryID         [16]byte
	LeaseValidUntilNs int64
	LeaseCheck        func(nowMonoNs int64) bool
	ProvenHeadSeq     uint64
	ProvenHeadDigest  [32]byte
}

func (f RoleFence) LeaderActive(nowMonoNs int64) bool {
	var zeroID [16]byte
	if f.Role != RoleLeader || f.LeaderID == "" || f.Term == 0 || f.HistoryID == zeroID {
		return false
	}
	if f.LeaseValidUntilNs <= 0 || nowMonoNs >= f.LeaseValidUntilNs {
		return false
	}
	if f.LeaseCheck != nil && !f.LeaseCheck(nowMonoNs) {
		return false
	}
	return true
}

func (f RoleFence) FollowerActive(nowMonoNs int64) bool {
	var zeroID [16]byte
	if f.Role != RoleFollower || f.LeaderID == "" || f.Term == 0 || f.HistoryID == zeroID {
		return false
	}
	if f.LeaseValidUntilNs <= 0 || nowMonoNs >= f.LeaseValidUntilNs {
		return false
	}
	if f.LeaseCheck != nil && !f.LeaseCheck(nowMonoNs) {
		return false
	}
	return true
}

func (f RoleFence) FollowerAllows(peer policy.PeerGrant, nowMonoNs int64) bool {
	if !f.FollowerActive(nowMonoNs) {
		return false
	}
	if !peer.LiveAt(nowMonoNs) {
		return false
	}
	if peer.PeerID() != f.LeaderID || peer.Term() != f.Term || peer.HistoryID() != f.HistoryID {
		return false
	}
	return true
}

type ReplicationPosition struct {
	Seq    uint64
	Digest [32]byte
}

type Publisher interface {
	Pin(ctx context.Context, g policy.Grant) (View, error)
	Submit(ctx context.Context, g policy.Grant, req Prepared) (Commit, error)
}

type ReplicaSink interface {
	Apply(ctx context.Context, peer policy.PeerGrant, entry codec.ReplicationEntry) (ReplicationPosition, error)
	InstallSnapshot(ctx context.Context, peer policy.PeerGrant, snap *VerifiedSnapshot) error
	InstallRecoverySnapshot(ctx context.Context, peer policy.PeerGrant, recovery policy.RecoveryGrant, snap *VerifiedSnapshot) error
	UpdateRole(ctx context.Context, fence RoleFence) error
}

type View interface {
	ListVaults() ([]codec.VaultRegistration, error)
	GetVaultRegistration(string) (codec.VaultRegistration, bool, error)
	GetAdminUser(name string) (codec.AdminUser, bool, error)
	ListAdminUsers() ([]codec.AdminUser, error)
	GetVaultConfig(vault string) (codec.VaultConfig, bool, error)
	GetAPIKey(id string) (codec.APIKey, bool, error)
	GetCapability(id string) (codec.Capability, bool, error)
	GetAPIKeyByHash(hash [32]byte) (codec.APIKey, bool, error)
	GetCapabilityByHash(hash [32]byte) (codec.Capability, bool, error)
	ListAPIKeys(vault string) ([]codec.APIKey, error)
	ListCapabilities(vault string) ([]codec.Capability, error)
	GetProviderHealth(id [32]byte) (codec.ProviderHealth, bool, error)
	ListProviderHealth() ([]codec.ProviderHealth, error)
	LoadHNSWManifest(space [32]byte) (codec.HNSWManifest, bool, error)
	LoadHNSWChunk(space [32]byte, gen uint64, idx uint32) ([]byte, bool, error)
	ListContradictions(limit int) ([]codec.Contradiction, error)
	ListPASTransitions(limit int) ([]codec.PASTransition, error)
	ListEpisodes(limit int) ([]codec.Episode, error)
	ListRecallEvents(limit int) ([]codec.RecallEvent, error)
	ListProspectiveIntents(limit int) ([]codec.ProspectiveIntent, error)
	ListEntities(limit int) ([]codec.EntityRecord, error)
	GetEpisode(id [16]byte) (codec.Episode, bool, error)
	GetCoherence() (codec.Coherence, bool, error)
	GetVaultWeights() (codec.VaultWeights, bool, error)
	GetDreamState() (codec.DreamState, bool, error)
	GetRecallReadOnlyHeader(id [16]byte) (codec.RecallReadOnlyHeader, bool, error)
	GetRecallLabel(event, id [16]byte, cred [8]byte) (codec.RecallLabel, bool, error)
	GetRecallDayMarker(day, id [16]byte, cred [8]byte) (codec.RecallDayMarker, bool, error)
	ListEpisodeFrames(id [16]byte) ([]codec.EpisodeFrame, error)
	ListOrdinals(parent [16]byte) ([]codec.Ordinal, error)
	ListWorkJobs(dueBeforeNs int64, limit int) ([]codec.WorkJob, error)
	ListByState(state codec.LifecycleState, limit int, afterID [16]byte) ([][16]byte, error)
	ListByTag(tag string, limit int) ([][16]byte, error)
	ListByCreator(creator string, limit int) ([][16]byte, error)
	ListByRawTagRange(rawPrefix string, limit int) ([][16]byte, error)
	ListByCreatedDesc(limit int, beforeID [16]byte) ([][16]byte, error)
	RecentActive(topK int) ([][16]byte, error)
	GetAssociations(srcIDs [][16]byte, maxPerNode int) (map[[16]byte][]AssocRecord, error)
	GetReverseAssociations(dst [16]byte, maxPerNode int) ([]AssocRecord, error)
	GetEntity(nameHash [8]byte) (codec.EntityRecord, bool, error)
	EntityTimeline(hash [8]byte, limit int, afterCreatedNs int64, afterID [16]byte) ([]EntityTimelineEntry, error)
	GetEntityClusters(minCount, limit int) ([]EntityCluster, error)
	GetRelationshipsForEntity(hash [8]byte, limit int) ([]codec.RelationshipRecord, error)
	ActiveSpacePtr() (codec.ActiveSpacePtr, bool, error)
	SpaceTransitionCursor([32]byte) (SpaceTransitionCursor, bool, error)
	CalibrationSnapshot([32]byte) (calibration.Snapshot, bool, error)
	GetSpaceObligation([32]byte, [16]byte) (SpaceObligation, bool, error)
	ListSpaceObligations([32]byte) ([]SpaceObligation, error)
	Stamp() Stamp
	Memories() MemoryReader
	Lineage() LineageReader
	Relations() RelationReader
	Keywords() KeywordReader
	Vectors() VectorReader
	Entities() EntityReader
	Stats() (codec.VaultStats, error)
	ExportAuthoritative(ctx context.Context) ([]KV, error)
	Policy() policy.Resolved
	Close() error
}

type MemoryReader interface {
	ScanDigests(*[16]byte, func(*codec.HeaderV2, []DigestStage) error) error
	ScanBodies(func([16]byte, string) (bool, error)) error
	GetHeader(id [16]byte) (*codec.HeaderV2, bool, error)
	GetBody(id [16]byte) (string, bool, error)
	Get(id [16]byte) (*codec.HeaderV2, string, bool, error)
	GetLease(id [16]byte) (codec.AdvisoryLease, bool, error)
	GetDigestState(id [16]byte, stage uint8, spaceID [32]byte) (codec.DigestState, bool, error)
	ListProvenance(id [16]byte) ([]codec.ProvenanceRecord, error)
	IsRetired(id [16]byte) (bool, error)
	IsHardDeleted(id [16]byte) (bool, error)
	ListByState(state codec.LifecycleState) ([][16]byte, error)
	ListByTag(tag string) ([][16]byte, error)
	ListByRawTagRange(tagKey, minVal, maxVal string, includeMin, includeMax bool) ([][16]byte, error)
}

type LineageReader interface {
	GetMember(id [16]byte) (*codec.LineageMember, bool, error)
	GetHead(lineageID [16]byte) (*codec.LineageHead, bool, error)
	GetConflict(lineageID [16]byte) (*codec.LineageConflict, bool, error)
	ScanPath(lineageID [16]byte) ([]lineage.PathRecord, error)
	Resolve(gate *lineage.VisibilityGate, id [16]byte) (lineage.Resolution, error)
}

type AssocRecord struct {
	SourceID [16]byte
	TargetID [16]byte
	Edge     codec.AssocEdge
}

type RelationReader interface {
	GetEdge(src [16]byte, relType codec.RelType, dst [16]byte) (codec.AssocEdge, bool, error)
	GetForward(src [16]byte, limit int) ([]AssocRecord, error)
	GetReverse(dst [16]byte, limit int) ([]AssocRecord, error)
	GetRankingNeighbors(id [16]byte, limit int) ([]AssocRecord, error)
}

type KeywordReader interface {
	SearchIncludingArchived(query string, topK int) ([]ScoredID, error)
	Search(query string, topK int) ([]ScoredID, error)
	SearchLive(query string, topK int, shadowBudget int) (live, shadows []ScoredID, err error)
	Stats() (codec.FTSStats, error)
	TermDF(term string) (uint64, bool, error)
	DocLedger(id [16]byte) (codec.FTSDocLedger, bool, error)
}

type VectorDeltaRecord struct {
	ID        [16]byte
	VectorSeq uint64
	Op        codec.VectorDeltaOp
}

type VectorReader interface {
	GetSpaceSpec(spaceID [32]byte) (codec.SpaceSpec, bool, error)
	GetVector(spaceID [32]byte, id [16]byte) (codec.Vector, bool, error)
	ExactSearch(spaceID [32]byte, query []float32, topK int, shadowBudget int, filterRetired bool) (live, shadows []ScoredID, err error)
	ListChangedDeltas(spaceID [32]byte) ([]VectorDeltaRecord, error)
	ScanOrderedDeltas(spaceID [32]byte, afterVecSeq uint64) ([]VectorDeltaRecord, error)
}

type CoOccurrencePair struct {
	Partner string
	Record  codec.CoOccurrence
}

type EntityTimelineEntry struct {
	ID          [16]byte
	CreatedAtNs int64
	Header      *codec.HeaderV2
}

type EntityReader interface {
	MentionIDs(name string) ([][16]byte, error)
	GetEntity(name string) (codec.EntityRecord, bool, error)
	ListMentions(id [16]byte) ([]string, error)
	ListRelationships(id [16]byte) ([]codec.RelationshipRecord, error)
	ListCoOccurrences(entity string) ([]CoOccurrencePair, error)
	ListLiveCoOccurrences(entity string) ([]CoOccurrencePair, error)
	Timeline(entity string, limit int) ([]EntityTimelineEntry, error)
}

type GrantVerifier func(g policy.Grant, nowNs int64) error

type Options struct {
	MustExist             bool
	ReadOnly              bool
	Lock                  *pebble.Lock
	Path                  string
	FS                    vfs.FS
	InMemoryStaging       bool
	Clock                 policy.Clock
	WorkTracker           *work.Tracker
	DatasetID             [16]byte
	HistoryID             [16]byte
	InitialRole           RoleFence
	SnapshotAuth          SnapshotAuthenticator
	QueueMaxEnvelopes     int
	QueueMaxBytes         int64
	MaxSingleCommandBytes int64
	GroupCommitDelay      time.Duration
	GroupCommitMaxReqs    int
	GroupCommitMaxBytes   int64
	BodyCacheCapacity     int
	GrantVerifier         GrantVerifier
}

type PriorityClass uint8

const (
	PriorityInteractive PriorityClass = 0
	PriorityMaintenance PriorityClass = 1
)

type Prepared interface {
	isPrepared() bool
	preparedKind() commandKind
	requiredOpClass() policy.OpClass
	priority() PriorityClass
	estimatedBytes() int64
	cloneOwned() Prepared
}

type frozenViewPolicy struct {
	present          bool
	nowNs            int64
	hasAsOf          bool
	asOfNs           int64
	includeInvalid   bool
	excludeUntrusted bool
	includeLeased    bool
	callerOwner      string
}

type commandKind uint8

const (
	cmdCreateVault commandKind = iota + 1
	cmdRemember
	cmdUpdateTags
	cmdSoftDelete
	cmdRestore
	cmdHardDelete
	cmdEvolve
	cmdConsolidate
	cmdLink
	cmdResolveFork
	cmdApplyEnrichment
	cmdClaimEnrichment
	cmdPutVector
	cmdRegisterSpace
	cmdClearVault
	cmdSetLease
	cmdClearLease
	cmdSeedLegacyConflict
	cmdSpaceUpdate
	cmdSetActiveSpacePtr
	cmdSetSpaceTransitionCursor
	cmdSetSpaceObligation
	cmdSaveCalibrationSnapshot
	cmdDomain
	cmdAdmin
	cmdDatasetAdmin
	cmdProvider
	cmdHNSW
)

type InlineAssocInput struct {
	CreatedAtNs int64
	TargetID    [16]byte
	RelType     codec.RelType
	Weight      float32
	Confidence  float32
	Reason      string
}

type InlineEntityInput struct {
	referenceOnly             bool
	displayName               string
	Source, State, MergedInto string
	Explicit                  bool
	Name                      string
	EntityType                string
	Confidence                float32
}

type InlineRelationshipInput struct {
	Source     string
	From       string
	Predicate  string
	To         string
	Confidence float32
}

type RememberInput struct {
	ID             [16]byte
	OpID           string
	OpTTLNs        int64
	UpsertKey      string
	DedupByContent bool
	Concept        string
	Content        string
	CreatedBy      string
	Tags           []string
	Summary        string
	KeyPoints      []string
	TypeLabel      string
	MemoryType     codec.MemoryType
	Trust          codec.TrustLevel
	Classification uint16
	Confidence     float32
	Stability      float32
	Importance     float32
	CreatedAtNs    *int64
	ValidFromNs    *int64
	ValidUntilNs   *int64
	Entities       []InlineEntityInput
	Relationships  []InlineRelationshipInput
	Associations   []InlineAssocInput
	SpaceID        [32]byte
	Embedding      []float32
	VectorOrigin   codec.VectorOrigin
	ViewPolicy     *lineage.ViewPolicy
	NewLineageID   [16]byte
}

type PreparedRemember struct {
	editRev        uint64
	initial        *RecordMetadata
	frozen         bool
	id             [16]byte
	hasOpID        bool
	opIDHash       [32]byte
	opTTLNs        int64
	hasUpsertKey   bool
	upsertKeyHash  [32]byte
	dedupByContent bool
	contentHash    [32]byte
	concept        string
	content        string
	encodedBody    []byte
	createdBy      string
	hasTags        bool
	tags           []string
	summary        string
	keyPoints      []string
	typeLabel      string
	memoryType     codec.MemoryType
	trust          codec.TrustLevel
	classification uint16
	confidence     float32
	stability      float32
	importance     float32
	hasCreatedAt   bool
	createdAtNs    int64
	hasValidFrom   bool
	validFromNs    int64
	hasValidUntil  bool
	validUntilNs   int64
	entities       []InlineEntityInput
	relationships  []InlineRelationshipInput
	associations   []InlineAssocInput
	ftsLedger      codec.FTSDocLedger
	hasVector      bool
	spaceID        [32]byte
	vector         codec.Vector
	viewPolicy     frozenViewPolicy
	newLineageID   [16]byte
	estBytes       int64
	prio           PriorityClass
}

func (p *PreparedRemember) isPrepared() bool          { return p != nil && p.frozen }
func (p *PreparedRemember) preparedKind() commandKind { return cmdRemember }
func (p *PreparedRemember) requiredOpClass() policy.OpClass {
	if p.initial != nil || p.editRev != 0 {
		return policy.OpMutate
	}
	if p.trust == codec.TrustVerified {
		return policy.OpMutate
	}
	for _, a := range p.associations {
		if a.RelType == codec.RelSupersedes {
			return policy.OpMutate
		}
	}
	if p.hasUpsertKey {
		return policy.OpMutate
	}
	return policy.OpAppend
}
func (p *PreparedRemember) priority() PriorityClass { return p.prio }
func (p *PreparedRemember) estimatedBytes() int64   { return p.estBytes }
func (p *PreparedRemember) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.concept = strings.Clone(p.concept)
	cp.content = strings.Clone(p.content)
	cp.encodedBody = cloneBytesExact(p.encodedBody)
	cp.createdBy = strings.Clone(p.createdBy)
	cp.tags = cloneStrings(p.tags)
	cp.summary = strings.Clone(p.summary)
	cp.keyPoints = cloneStrings(p.keyPoints)
	cp.typeLabel = strings.Clone(p.typeLabel)
	cp.entities = cloneInlineEntities(p.entities)
	cp.relationships = cloneInlineRelationships(p.relationships)
	cp.associations = cloneAssocs(p.associations)
	cp.ftsLedger = cloneFTSLedger(p.ftsLedger)
	cp.vector = cloneCodecVector(p.vector)
	cp.viewPolicy = cloneFrozenViewPolicy(p.viewPolicy)
	return &cp
}

func PrepareRemember(in RememberInput, clock policy.Clock) (*PreparedRemember, error) {
	if uint64(len(in.Content)) > uint64(codec.MaxBodyRawLen) {
		return nil, codec.ErrBodyTooLarge
	}
	if in.UpsertKey != "" && in.DedupByContent {
		return nil, ErrInvalidRequest
	}
	if err := validateTags(in.Tags); err != nil {
		return nil, err
	}
	vp, err := freezeViewPolicy(in.ViewPolicy)
	if err != nil {
		return nil, err
	}
	id := in.ID
	var zeroID [16]byte
	if id == zeroID {
		ts := int64(0)
		if in.CreatedAtNs != nil {
			ts = *in.CreatedAtNs
		} else if clock != nil {
			ts = clock.NowUnixNano()
		}
		id = NewULIDAt(ts)
	}
	concept := strings.Clone(in.Concept)
	content := strings.Clone(in.Content)
	createdBy := strings.Clone(in.CreatedBy)
	summary := strings.Clone(in.Summary)
	typeLabel := strings.Clone(in.TypeLabel)
	tags := cloneStrings(in.Tags)
	keyPoints := cloneStrings(in.KeyPoints)
	entities := normalizeEntities(in.Entities)
	relationships := normalizeRelationships(in.Relationships)
	associations := cloneAssocs(in.Associations)
	for i, a := range associations {
		if math.IsNaN(float64(a.Weight)) || math.IsInf(float64(a.Weight), 0) || a.Weight < 0 {
			return nil, ErrInvalidRequest
		}
		associations[i].Weight = min(defaultFloat32(a.Weight, 1), 1)
	}

	encodedBody, err := codec.EncodeBodyV2([]byte(content), true)
	if err != nil {
		return nil, err
	}
	ledger := BuildDocLedger(FTSDocument{
		Concept:   concept,
		CreatedBy: createdBy,
		Content:   content,
		Tags:      tags,
	})

	p := &PreparedRemember{
		frozen:         true,
		id:             id,
		dedupByContent: in.DedupByContent,
		contentHash:    hashLengthDelimited(concept, content),
		concept:        concept,
		content:        content,
		encodedBody:    encodedBody,
		createdBy:      createdBy,
		hasTags:        in.Tags != nil,
		tags:           tags,
		summary:        summary,
		keyPoints:      keyPoints,
		typeLabel:      typeLabel,
		memoryType:     in.MemoryType,
		trust:          in.Trust,
		classification: in.Classification,
		confidence:     in.Confidence,
		stability:      in.Stability,
		importance:     in.Importance,
		entities:       entities,
		relationships:  relationships,
		associations:   associations,
		ftsLedger:      ledger,
		viewPolicy:     vp,
		newLineageID:   in.NewLineageID,
	}
	if in.CreatedAtNs != nil {
		p.hasCreatedAt = true
		p.createdAtNs = *in.CreatedAtNs
	}
	if in.ValidFromNs != nil {
		p.hasValidFrom = true
		p.validFromNs = *in.ValidFromNs
	}
	if in.ValidUntilNs != nil {
		p.hasValidUntil = true
		p.validUntilNs = *in.ValidUntilNs
	}
	if p.newLineageID == zeroID {
		ts := int64(0)
		if clock != nil {
			ts = clock.NowUnixNano()
		}
		p.newLineageID = NewULIDAt(ts)
	}
	if in.OpID != "" {
		p.hasOpID = true
		p.opIDHash = sha256.Sum256([]byte(in.OpID))
		p.opTTLNs = in.OpTTLNs
	}
	if in.UpsertKey != "" {
		p.hasUpsertKey = true
		p.upsertKeyHash = sha256.Sum256([]byte(in.UpsertKey))
	}
	if len(in.Embedding) > 0 {
		if len(in.Embedding) > 65535 {
			return nil, codec.ErrInvalidVector
		}
		origin := in.VectorOrigin
		if origin == 0 {
			origin = codec.VectorOriginCaller
		}
		vec := codec.Vector{
			InputRev: 1,
			Origin:   origin,
			Dim:      uint16(len(in.Embedding)),
			Codec:    codec.VectorCodecRawFloat32,
			Float32:  append([]float32(nil), in.Embedding...),
		}
		if err := vec.Validate(); err != nil {
			return nil, err
		}
		p.hasVector = true
		p.spaceID = in.SpaceID
		p.vector = vec
	}
	est := int64(unsafe.Sizeof(PreparedRemember{}))
	est = addSaturatingBytes(est, int64(cap(p.encodedBody)))
	est = addSaturatingBytes(est, int64(len(p.concept)))
	est = addSaturatingBytes(est, int64(len(p.content)))
	est = addSaturatingBytes(est, int64(len(p.createdBy)))
	est = addSaturatingBytes(est, int64(len(p.summary)))
	est = addSaturatingBytes(est, int64(len(p.typeLabel)))
	est = addSaturatingBytes(est, stringSliceBytes(p.tags))
	est = addSaturatingBytes(est, stringSliceBytes(p.keyPoints))
	est = addSaturatingBytes(est, entitySliceBytes(p.entities))
	est = addSaturatingBytes(est, relationshipSliceBytes(p.relationships))
	est = addSaturatingBytes(est, assocSliceBytes(p.associations))
	est = addSaturatingBytes(est, mulSaturatingBytes(int64(cap(p.vector.Float32)), 4))
	est = addSaturatingBytes(est, ftsLedgerBytes(p.ftsLedger))
	est = addSaturatingBytes(est, frozenViewPolicyBytes(p.viewPolicy))
	p.estBytes = est
	return p, nil
}

type PreparedCreateVault struct {
	authOnly      bool
	initial       *PreparedBatch
	frozen        bool
	name          string
	vaultID       [16]byte
	incarnationID [16]byte
	estBytes      int64
}

func (p *PreparedCreateVault) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedCreateVault) preparedKind() commandKind       { return cmdCreateVault }
func (p *PreparedCreateVault) requiredOpClass() policy.OpClass { return policy.OpAdmin }
func (p *PreparedCreateVault) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedCreateVault) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedCreateVault) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.name = strings.Clone(p.name)
	return &cp
}

func PrepareAuthVault(name string, clock policy.Clock) (*PreparedCreateVault, error) {
	cmd, err := PrepareCreateVault(name, clock)
	if err == nil {
		cmd.authOnly = true
	}
	return cmd, err
}

func PrepareCreateVault(name string, clock policy.Clock) (*PreparedCreateVault, error) {
	if !isValidVaultName(name) {
		return nil, ErrInvalidRequest
	}
	ts := int64(0)
	if clock != nil {
		ts = clock.NowUnixNano()
	}
	n := strings.Clone(name)
	return &PreparedCreateVault{
		frozen:        true,
		name:          n,
		vaultID:       NewULIDAt(ts),
		incarnationID: NewULIDAt(ts),
		estBytes:      addSaturatingBytes(int64(unsafe.Sizeof(PreparedCreateVault{})), int64(len(n))),
	}, nil
}

func PrepareCreateVaultWithBatch(name string, clock policy.Clock, initial *PreparedBatch) (*PreparedCreateVault, error) {
	if !initial.isPrepared() || initial.kind != cmdDomain || initial.class > policy.OpMutate {
		return nil, ErrInvalidRequest
	}
	create, err := PrepareCreateVault(name, clock)
	if err != nil {
		return nil, err
	}
	create.initial = initial.cloneOwned().(*PreparedBatch)
	create.estBytes = addSaturatingBytes(create.estBytes, initial.size)
	return create, nil
}

func prepareCreateVaultWithIDs(name string, vaultID, incID [16]byte) (*PreparedCreateVault, error) {
	var zeroID [16]byte
	if !isValidVaultName(name) || vaultID == zeroID || incID == zeroID {
		return nil, ErrInvalidRequest
	}
	n := strings.Clone(name)
	return &PreparedCreateVault{
		frozen:        true,
		name:          n,
		vaultID:       vaultID,
		incarnationID: incID,
		estBytes:      addSaturatingBytes(int64(unsafe.Sizeof(PreparedCreateVault{})), int64(len(n))),
	}, nil
}

type PreparedUpdateTags struct {
	frozen   bool
	id       [16]byte
	tags     []string
	estBytes int64
	prio     PriorityClass
}

func (p *PreparedUpdateTags) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedUpdateTags) preparedKind() commandKind       { return cmdUpdateTags }
func (p *PreparedUpdateTags) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedUpdateTags) priority() PriorityClass         { return p.prio }
func (p *PreparedUpdateTags) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedUpdateTags) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.tags = cloneStrings(p.tags)
	return &cp
}

func PrepareUpdateTags(id [16]byte, tags []string) (*PreparedUpdateTags, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	if err := validateTags(tags); err != nil {
		return nil, err
	}
	tagsCopy := cloneStrings(tags)
	size := addSaturatingBytes(int64(unsafe.Sizeof(PreparedUpdateTags{})), stringSliceBytes(tagsCopy))
	return &PreparedUpdateTags{
		frozen:   true,
		id:       id,
		tags:     tagsCopy,
		estBytes: size,
	}, nil
}

type PreparedSoftDelete struct {
	frozen          bool
	id              [16]byte
	hasNotTrueSince bool
	notTrueSince    int64
	estBytes        int64
}

func (p *PreparedSoftDelete) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedSoftDelete) preparedKind() commandKind       { return cmdSoftDelete }
func (p *PreparedSoftDelete) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedSoftDelete) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedSoftDelete) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedSoftDelete) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	return &cp
}

func PrepareSoftDelete(id [16]byte, notTrueSince *int64) (*PreparedSoftDelete, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	p := &PreparedSoftDelete{
		frozen:   true,
		id:       id,
		estBytes: int64(unsafe.Sizeof(PreparedSoftDelete{})),
	}
	if notTrueSince != nil {
		p.hasNotTrueSince = true
		p.notTrueSince = *notTrueSince
	}
	return p, nil
}

type PreparedRestore struct {
	frozen   bool
	id       [16]byte
	estBytes int64
}

func (p *PreparedRestore) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedRestore) preparedKind() commandKind       { return cmdRestore }
func (p *PreparedRestore) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedRestore) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedRestore) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedRestore) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	return &cp
}

func PrepareRestore(id [16]byte) (*PreparedRestore, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	return &PreparedRestore{frozen: true, id: id, estBytes: int64(unsafe.Sizeof(PreparedRestore{}))}, nil
}

type PreparedHardDelete struct {
	frozen   bool
	id       [16]byte
	prio     PriorityClass
	estBytes int64
}

func (p *PreparedHardDelete) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedHardDelete) preparedKind() commandKind       { return cmdHardDelete }
func (p *PreparedHardDelete) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedHardDelete) priority() PriorityClass         { return p.prio }
func (p *PreparedHardDelete) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedHardDelete) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	return &cp
}

func PrepareHardDelete(id [16]byte) (*PreparedHardDelete, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	return &PreparedHardDelete{frozen: true, id: id, estBytes: int64(unsafe.Sizeof(PreparedHardDelete{}))}, nil
}

type EvolveInput struct {
	TargetID        [16]byte
	SuccessorID     [16]byte
	NewConcept      string
	NewContent      string
	NewTags         []string
	ReplaceTags     bool
	NewEntities     []InlineEntityInput
	ReplaceEntities bool
	Reason          string
	ExpectedHeadID  *[16]byte
	ExpectedRev     *uint64
	ViewPolicy      *lineage.ViewPolicy
	NewLineageID    [16]byte
	CreatedAtNs     *int64
}

type PreparedEvolve struct {
	frozen          bool
	targetID        [16]byte
	successorID     [16]byte
	newConcept      string
	newContent      string
	encodedBody     []byte
	contentHash     [32]byte
	newTags         []string
	replaceTags     bool
	newEntities     []InlineEntityInput
	replaceEntities bool
	reason          string
	hasExpectedHead bool
	expectedHeadID  [16]byte
	hasExpectedRev  bool
	expectedRev     uint64
	viewPolicy      frozenViewPolicy
	newLineageID    [16]byte
	hasCreatedAt    bool
	createdAtNs     int64
	estBytes        int64
}

func (p *PreparedEvolve) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedEvolve) preparedKind() commandKind       { return cmdEvolve }
func (p *PreparedEvolve) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedEvolve) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedEvolve) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedEvolve) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.newConcept = strings.Clone(p.newConcept)
	cp.newContent = strings.Clone(p.newContent)
	cp.encodedBody = cloneBytesExact(p.encodedBody)
	cp.newTags = cloneStrings(p.newTags)
	cp.newEntities = cloneInlineEntities(p.newEntities)
	cp.reason = strings.Clone(p.reason)
	cp.viewPolicy = cloneFrozenViewPolicy(p.viewPolicy)
	return &cp
}

func PrepareEvolve(in EvolveInput, clock policy.Clock) (*PreparedEvolve, error) {
	var zeroID [16]byte
	if in.TargetID == zeroID {
		return nil, ErrInvalidRequest
	}
	if uint64(len(in.NewContent)) > uint64(codec.MaxBodyRawLen) {
		return nil, codec.ErrBodyTooLarge
	}
	if in.ReplaceTags {
		if err := validateTags(in.NewTags); err != nil {
			return nil, err
		}
	}
	ts := int64(0)
	if in.CreatedAtNs != nil {
		ts = *in.CreatedAtNs
	} else if clock != nil {
		ts = clock.NowUnixNano()
	}
	succID := in.SuccessorID
	if succID == zeroID {
		succID = NewULIDAt(ts)
	}
	newLineageID := in.NewLineageID
	if newLineageID == zeroID {
		newLineageID = NewULIDAt(ts)
	}
	newConcept := strings.Clone(in.NewConcept)
	newContent := strings.Clone(in.NewContent)
	reason := strings.Clone(in.Reason)
	encodedBody, err := codec.EncodeBodyV2([]byte(newContent), true)
	if err != nil {
		return nil, err
	}
	tags := cloneStrings(in.NewTags)
	entities := normalizeEntities(in.NewEntities)
	vp, err := freezeViewPolicy(in.ViewPolicy)
	if err != nil {
		return nil, err
	}
	est := int64(unsafe.Sizeof(PreparedEvolve{}))
	est = addSaturatingBytes(est, int64(cap(encodedBody)))
	est = addSaturatingBytes(est, int64(len(newConcept)))
	est = addSaturatingBytes(est, int64(len(newContent)))
	est = addSaturatingBytes(est, int64(len(reason)))
	est = addSaturatingBytes(est, stringSliceBytes(tags))
	est = addSaturatingBytes(est, entitySliceBytes(entities))
	est = addSaturatingBytes(est, frozenViewPolicyBytes(vp))
	p := &PreparedEvolve{
		frozen:          true,
		targetID:        in.TargetID,
		successorID:     succID,
		newConcept:      newConcept,
		newContent:      newContent,
		encodedBody:     encodedBody,
		contentHash:     hashLengthDelimited(newConcept, newContent),
		newTags:         tags,
		replaceTags:     in.ReplaceTags,
		newEntities:     entities,
		replaceEntities: in.ReplaceEntities,
		reason:          reason,
		viewPolicy:      vp,
		newLineageID:    newLineageID,
		estBytes:        est,
	}
	if in.ExpectedHeadID != nil {
		p.hasExpectedHead = true
		p.expectedHeadID = *in.ExpectedHeadID
	}
	if in.ExpectedRev != nil {
		p.hasExpectedRev = true
		p.expectedRev = *in.ExpectedRev
	}
	if in.CreatedAtNs != nil {
		p.hasCreatedAt = true
		p.createdAtNs = *in.CreatedAtNs
	}
	return p, nil
}

type ConsolidateInput struct {
	SourceIDs    [][16]byte
	MergedID     [16]byte
	Concept      string
	Content      string
	Tags         []string
	Reason       string
	ViewPolicy   *lineage.ViewPolicy
	NewLineageID [16]byte
}

type PreparedConsolidate struct {
	frozen       bool
	sourceIDs    [][16]byte
	mergedID     [16]byte
	concept      string
	content      string
	encodedBody  []byte
	contentHash  [32]byte
	tags         []string
	ftsLedger    codec.FTSDocLedger
	reason       string
	viewPolicy   frozenViewPolicy
	newLineageID [16]byte
	estBytes     int64
}

func (p *PreparedConsolidate) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedConsolidate) preparedKind() commandKind       { return cmdConsolidate }
func (p *PreparedConsolidate) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedConsolidate) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedConsolidate) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedConsolidate) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.sourceIDs = append([][16]byte(nil), p.sourceIDs...)
	cp.concept = strings.Clone(p.concept)
	cp.content = strings.Clone(p.content)
	cp.encodedBody = cloneBytesExact(p.encodedBody)
	cp.tags = cloneStrings(p.tags)
	cp.ftsLedger = cloneFTSLedger(p.ftsLedger)
	cp.reason = strings.Clone(p.reason)
	cp.viewPolicy = cloneFrozenViewPolicy(p.viewPolicy)
	return &cp
}

func PrepareConsolidate(in ConsolidateInput, clock policy.Clock) (*PreparedConsolidate, error) {
	if len(in.SourceIDs) == 0 {
		return nil, ErrInvalidRequest
	}
	if uint64(len(in.Content)) > uint64(codec.MaxBodyRawLen) {
		return nil, codec.ErrBodyTooLarge
	}
	if err := validateTags(in.Tags); err != nil {
		return nil, err
	}
	ts := int64(0)
	if clock != nil {
		ts = clock.NowUnixNano()
	}
	var zeroID [16]byte
	mergedID := in.MergedID
	if mergedID == zeroID {
		mergedID = NewULIDAt(ts)
	}
	newLineageID := in.NewLineageID
	if newLineageID == zeroID {
		newLineageID = NewULIDAt(ts)
	}
	concept := strings.Clone(in.Concept)
	content := strings.Clone(in.Content)
	reason := strings.Clone(in.Reason)
	encodedBody, err := codec.EncodeBodyV2([]byte(content), true)
	if err != nil {
		return nil, err
	}
	tags := cloneStrings(in.Tags)
	ledger := BuildDocLedger(FTSDocument{
		Concept: concept,
		Content: content,
		Tags:    tags,
	})
	srcIDs := append([][16]byte(nil), in.SourceIDs...)
	vp, err := freezeViewPolicy(in.ViewPolicy)
	if err != nil {
		return nil, err
	}
	est := int64(unsafe.Sizeof(PreparedConsolidate{}))
	est = addSaturatingBytes(est, int64(cap(encodedBody)))
	est = addSaturatingBytes(est, int64(len(concept)))
	est = addSaturatingBytes(est, int64(len(content)))
	est = addSaturatingBytes(est, int64(len(reason)))
	est = addSaturatingBytes(est, mulSaturatingBytes(int64(cap(srcIDs)), 16))
	est = addSaturatingBytes(est, stringSliceBytes(tags))
	est = addSaturatingBytes(est, ftsLedgerBytes(ledger))
	est = addSaturatingBytes(est, frozenViewPolicyBytes(vp))
	return &PreparedConsolidate{
		frozen:       true,
		sourceIDs:    srcIDs,
		mergedID:     mergedID,
		concept:      concept,
		content:      content,
		encodedBody:  encodedBody,
		contentHash:  hashLengthDelimited(concept, content),
		tags:         tags,
		ftsLedger:    ledger,
		reason:       reason,
		viewPolicy:   vp,
		newLineageID: newLineageID,
		estBytes:     est,
	}, nil
}

type LinkInput struct {
	SourceID     [16]byte
	TargetID     [16]byte
	RelType      codec.RelType
	Weight       float32
	Confidence   float32
	Reason       string
	ViewPolicy   *lineage.ViewPolicy
	NewLineageID [16]byte
}

type PreparedLink struct {
	edge          *codec.AssocEdge
	effectiveAtNs *int64
	frozen        bool
	sourceID      [16]byte
	targetID      [16]byte
	relType       codec.RelType
	weight        float32
	confidence    float32
	reason        string
	viewPolicy    frozenViewPolicy
	newLineageID  [16]byte
	estBytes      int64
}

func (p *PreparedLink) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedLink) preparedKind() commandKind       { return cmdLink }
func (p *PreparedLink) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedLink) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedLink) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedLink) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.reason = strings.Clone(p.reason)
	cp.viewPolicy = cloneFrozenViewPolicy(p.viewPolicy)
	return &cp
}

func PrepareAssociation(src, dst [16]byte, edge codec.AssocEdge, clock policy.Clock) (*PreparedLink, error) {
	if !unitScore(edge.Weight) || !unitScore(edge.Confidence) || !unitScore(edge.PeakWeight) {
		return nil, ErrInvalidRequest
	}
	p, err := PrepareLink(LinkInput{SourceID: src, TargetID: dst, RelType: edge.RelType, Weight: edge.Weight, Confidence: edge.Confidence}, clock)
	if err != nil {
		return nil, err
	}
	edge.PeakWeight = max(edge.PeakWeight, edge.Weight)
	if edge.RelType == codec.RelCoActivated || edge.TimePresenceMask&(codec.AssocTimeCreated|codec.AssocTimeLastActivated) != 0 {
		edge.CoActivationCount = max(edge.CoActivationCount, 1)
	}
	p.edge = &edge
	p.estBytes += int64(unsafe.Sizeof(edge))
	return p, nil
}

func PrepareLink(in LinkInput, clock policy.Clock) (*PreparedLink, error) {
	var zeroID [16]byte
	if in.SourceID == zeroID || in.TargetID == zeroID {
		return nil, ErrInvalidRequest
	}
	ts := int64(0)
	if clock != nil {
		ts = clock.NowUnixNano()
	}
	nlid := in.NewLineageID
	if nlid == zeroID {
		nlid = NewULIDAt(ts)
	}
	w := in.Weight
	if w <= 0 {
		w = 1.0
	}
	c := in.Confidence
	if c <= 0 {
		c = 1.0
	}
	reason := strings.Clone(in.Reason)
	vp, err := freezeViewPolicy(in.ViewPolicy)
	if err != nil {
		return nil, err
	}
	est := int64(unsafe.Sizeof(PreparedLink{}))
	est = addSaturatingBytes(est, int64(len(reason)))
	est = addSaturatingBytes(est, frozenViewPolicyBytes(vp))
	return &PreparedLink{
		frozen:       true,
		sourceID:     in.SourceID,
		targetID:     in.TargetID,
		relType:      in.RelType,
		weight:       w,
		confidence:   c,
		reason:       reason,
		viewPolicy:   vp,
		newLineageID: nlid,
		estBytes:     est,
	}, nil
}

type PreparedResolveFork struct {
	frozen   bool
	request  lineage.ResolveForkRequest
	estBytes int64
}

func (p *PreparedResolveFork) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedResolveFork) preparedKind() commandKind       { return cmdResolveFork }
func (p *PreparedResolveFork) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedResolveFork) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedResolveFork) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedResolveFork) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.request.Action = lineage.ResolveForkAction(strings.Clone(string(p.request.Action)))
	if len(p.request.WithdrawDecls) > 0 {
		cp.request.WithdrawDecls = append([]lineage.DeclKey(nil), p.request.WithdrawDecls...)
	}
	if len(p.request.RetireBranchIDs) > 0 {
		cp.request.RetireBranchIDs = append([][16]byte(nil), p.request.RetireBranchIDs...)
	}
	if len(p.request.NewLineageIDs) > 0 {
		cp.request.NewLineageIDs = append([][16]byte(nil), p.request.NewLineageIDs...)
	}
	return &cp
}

func PrepareResolveFork(req lineage.ResolveForkRequest, clock policy.Clock) (*PreparedResolveFork, error) {
	var zeroID [16]byte
	if req.LineageID == zeroID {
		return nil, ErrInvalidRequest
	}
	ts := int64(0)
	if clock != nil {
		ts = clock.NowUnixNano()
	}
	frozenReq := lineage.ResolveForkRequest{
		LineageID:    req.LineageID,
		ExpectedRev:  req.ExpectedRev,
		Action:       lineage.ResolveForkAction(strings.Clone(string(req.Action))),
		KeepBranchID: req.KeepBranchID,
		ResolvedAtNs: req.ResolvedAtNs,
	}
	if frozenReq.ResolvedAtNs == 0 {
		frozenReq.ResolvedAtNs = ts
	}
	if len(req.WithdrawDecls) > 0 {
		frozenReq.WithdrawDecls = append([]lineage.DeclKey(nil), req.WithdrawDecls...)
	}
	if len(req.RetireBranchIDs) > 0 {
		frozenReq.RetireBranchIDs = append([][16]byte(nil), req.RetireBranchIDs...)
	}
	if len(req.NewLineageIDs) == 0 {
		frozenReq.NewLineageIDs = make([][16]byte, 8)
		for i := range frozenReq.NewLineageIDs {
			frozenReq.NewLineageIDs[i] = NewULIDAt(ts + int64(i))
		}
	} else {
		frozenReq.NewLineageIDs = append([][16]byte(nil), req.NewLineageIDs...)
	}
	est := int64(unsafe.Sizeof(PreparedResolveFork{}))
	est = addSaturatingBytes(est, int64(len(frozenReq.Action)))
	est = addSaturatingBytes(est, mulSaturatingBytes(int64(cap(frozenReq.WithdrawDecls)), int64(unsafe.Sizeof(lineage.DeclKey{}))))
	est = addSaturatingBytes(est, mulSaturatingBytes(int64(cap(frozenReq.RetireBranchIDs)), 16))
	est = addSaturatingBytes(est, mulSaturatingBytes(int64(cap(frozenReq.NewLineageIDs)), 16))
	return &PreparedResolveFork{frozen: true, request: frozenReq, estBytes: est}, nil
}

type EnrichmentInput struct {
	ID                  [16]byte
	Stage               uint8
	SpaceID             [32]byte
	IsWorker            bool
	ClaimToken          string
	ExpectedTerm        uint64
	ExpectedInputRev    *uint64
	ExpectedUpdatedAtNs *int64
	ExpectedStageRev    *uint64
	ProviderGen         uint64
	Summary             *string
	KeyPoints           []string
	HasKeyPoints        bool
	Tags                []string
	HasTags             bool
	MemoryType          *codec.MemoryType
	TypeLabel           *string
	Entities            []InlineEntityInput
	Relationships       []InlineRelationshipInput
	Priority            PriorityClass
}

type PreparedApplyEnrichment struct {
	frozen                 bool
	id                     [16]byte
	stage                  uint8
	spaceID                [32]byte
	isWorker               bool
	claimToken             string
	expectedTerm           uint64
	hasExpectedInputRev    bool
	expectedInputRev       uint64
	hasExpectedUpdatedAtNs bool
	expectedUpdatedAtNs    int64
	hasExpectedStageRev    bool
	expectedStageRev       uint64
	providerGen            uint64
	hasSummary             bool
	summary                string
	keyPoints              []string
	hasKeyPoints           bool
	tags                   []string
	hasTags                bool
	hasMemoryType          bool
	memoryType             codec.MemoryType
	hasTypeLabel           bool
	typeLabel              string
	entities               []InlineEntityInput
	relationships          []InlineRelationshipInput
	prio                   PriorityClass
	estBytes               int64
}

func (p *PreparedApplyEnrichment) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedApplyEnrichment) preparedKind() commandKind       { return cmdApplyEnrichment }
func (p *PreparedApplyEnrichment) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedApplyEnrichment) priority() PriorityClass         { return p.prio }
func (p *PreparedApplyEnrichment) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedApplyEnrichment) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.claimToken = strings.Clone(p.claimToken)
	cp.summary = strings.Clone(p.summary)
	cp.keyPoints = cloneStrings(p.keyPoints)
	cp.tags = cloneStrings(p.tags)
	cp.typeLabel = strings.Clone(p.typeLabel)
	cp.entities = cloneInlineEntities(p.entities)
	cp.relationships = cloneInlineRelationships(p.relationships)
	return &cp
}

func (p *PreparedApplyEnrichment) editedFieldMask() uint16 {
	var mask uint16
	if p.hasSummary {
		mask |= codec.EnrichFieldSummary
	}
	if p.hasKeyPoints {
		mask |= codec.EnrichFieldKeyPoints
	}
	if p.hasTags {
		mask |= codec.EnrichFieldTags
	}
	if p.hasMemoryType {
		mask |= codec.EnrichFieldMemoryType
	}
	if p.hasTypeLabel {
		mask |= codec.EnrichFieldTypeLabel
	}
	if len(p.entities) > 0 {
		mask |= codec.EnrichFieldEntities
	}
	if len(p.relationships) > 0 {
		mask |= codec.EnrichFieldRelationships
	}
	return mask
}

func PrepareApplyEnrichment(in EnrichmentInput) (*PreparedApplyEnrichment, error) {
	var zeroID [16]byte
	if in.ID == zeroID {
		return nil, ErrInvalidRequest
	}
	if len(in.ClaimToken) > codec.MaxClaimTokenBytes {
		return nil, ErrTooLarge
	}
	if in.HasTags {
		if err := validateTags(in.Tags); err != nil {
			return nil, err
		}
	}
	p := &PreparedApplyEnrichment{
		frozen:        true,
		id:            in.ID,
		stage:         in.Stage,
		spaceID:       in.SpaceID,
		isWorker:      in.IsWorker,
		claimToken:    strings.Clone(in.ClaimToken),
		expectedTerm:  in.ExpectedTerm,
		providerGen:   in.ProviderGen,
		keyPoints:     cloneStrings(in.KeyPoints),
		hasKeyPoints:  in.HasKeyPoints,
		tags:          cloneStrings(in.Tags),
		hasTags:       in.HasTags,
		entities:      normalizeEntities(in.Entities),
		relationships: normalizeRelationships(in.Relationships),
		prio:          in.Priority,
	}
	if in.ExpectedInputRev != nil {
		p.hasExpectedInputRev = true
		p.expectedInputRev = *in.ExpectedInputRev
	}
	if in.ExpectedUpdatedAtNs != nil {
		p.hasExpectedUpdatedAtNs = true
		p.expectedUpdatedAtNs = *in.ExpectedUpdatedAtNs
	}
	if in.ExpectedStageRev != nil {
		p.hasExpectedStageRev = true
		p.expectedStageRev = *in.ExpectedStageRev
	}
	if in.Summary != nil {
		p.hasSummary = true
		p.summary = strings.Clone(*in.Summary)
	}
	if in.MemoryType != nil {
		p.hasMemoryType = true
		p.memoryType = *in.MemoryType
	}
	if in.TypeLabel != nil {
		p.hasTypeLabel = true
		p.typeLabel = strings.Clone(*in.TypeLabel)
	}
	est := int64(unsafe.Sizeof(PreparedApplyEnrichment{}))
	est = addSaturatingBytes(est, int64(len(p.claimToken)))
	est = addSaturatingBytes(est, int64(len(p.summary)))
	est = addSaturatingBytes(est, int64(len(p.typeLabel)))
	est = addSaturatingBytes(est, stringSliceBytes(p.keyPoints))
	est = addSaturatingBytes(est, stringSliceBytes(p.tags))
	est = addSaturatingBytes(est, entitySliceBytes(p.entities))
	est = addSaturatingBytes(est, relationshipSliceBytes(p.relationships))
	p.estBytes = est
	return p, nil
}

type ClaimEnrichmentInput struct {
	ID               [16]byte
	Stage            uint8
	SpaceID          [32]byte
	ExpectedInputRev *uint64
	ClaimToken       string
	ProviderGen      uint64
	ExpectedTerm     uint64
	DueAtNs          int64
	Priority         PriorityClass
}

type PreparedClaimEnrichment struct {
	frozen              bool
	id                  [16]byte
	stage               uint8
	spaceID             [32]byte
	hasExpectedInputRev bool
	expectedInputRev    uint64
	claimToken          string
	providerGen         uint64
	expectedTerm        uint64
	dueAtNs             int64
	prio                PriorityClass
	estBytes            int64
}

func (p *PreparedClaimEnrichment) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedClaimEnrichment) preparedKind() commandKind       { return cmdClaimEnrichment }
func (p *PreparedClaimEnrichment) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedClaimEnrichment) priority() PriorityClass         { return p.prio }
func (p *PreparedClaimEnrichment) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedClaimEnrichment) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.claimToken = strings.Clone(p.claimToken)
	return &cp
}

func PrepareClaimEnrichment(in ClaimEnrichmentInput) (*PreparedClaimEnrichment, error) {
	var zeroID [16]byte
	if in.ID == zeroID || in.ClaimToken == "" || in.ProviderGen == 0 {
		return nil, ErrInvalidRequest
	}
	if len(in.ClaimToken) > codec.MaxClaimTokenBytes {
		return nil, ErrTooLarge
	}
	token := strings.Clone(in.ClaimToken)
	p := &PreparedClaimEnrichment{
		frozen:       true,
		id:           in.ID,
		stage:        in.Stage,
		spaceID:      in.SpaceID,
		claimToken:   token,
		providerGen:  in.ProviderGen,
		expectedTerm: in.ExpectedTerm,
		dueAtNs:      in.DueAtNs,
		prio:         in.Priority,
		estBytes:     addSaturatingBytes(int64(unsafe.Sizeof(PreparedClaimEnrichment{})), int64(len(token))),
	}
	if in.ExpectedInputRev != nil {
		p.hasExpectedInputRev = true
		p.expectedInputRev = *in.ExpectedInputRev
	}
	return p, nil
}

type PreparedRegisterSpace struct {
	frozen   bool
	spaceID  [32]byte
	spec     codec.SpaceSpec
	estBytes int64
}

func (p *PreparedRegisterSpace) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedRegisterSpace) preparedKind() commandKind       { return cmdRegisterSpace }
func (p *PreparedRegisterSpace) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedRegisterSpace) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedRegisterSpace) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedRegisterSpace) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.spec = codec.SpaceSpec{
		Provider:      strings.Clone(p.spec.Provider),
		EndpointID:    strings.Clone(p.spec.EndpointID),
		Model:         strings.Clone(p.spec.Model),
		ModelRev:      strings.Clone(p.spec.ModelRev),
		Dim:           p.spec.Dim,
		Pooling:       strings.Clone(p.spec.Pooling),
		QueryPrefix:   strings.Clone(p.spec.QueryPrefix),
		PassagePrefix: strings.Clone(p.spec.PassagePrefix),
		Truncation:    strings.Clone(p.spec.Truncation),
		Normalization: strings.Clone(p.spec.Normalization),
		Quantization:  strings.Clone(p.spec.Quantization),
	}
	return &cp
}

func PrepareRegisterSpace(spec codec.SpaceSpec) (*PreparedRegisterSpace, error) {
	if spec.Dim == 0 {
		return nil, codec.ErrInvalidVector
	}
	frozenSpec := codec.SpaceSpec{
		Provider:      strings.Clone(spec.Provider),
		EndpointID:    strings.Clone(spec.EndpointID),
		Model:         strings.Clone(spec.Model),
		ModelRev:      strings.Clone(spec.ModelRev),
		Dim:           spec.Dim,
		Pooling:       strings.Clone(spec.Pooling),
		QueryPrefix:   strings.Clone(spec.QueryPrefix),
		PassagePrefix: strings.Clone(spec.PassagePrefix),
		Truncation:    strings.Clone(spec.Truncation),
		Normalization: strings.Clone(spec.Normalization),
		Quantization:  strings.Clone(spec.Quantization),
	}
	enc, err := codec.EncodeSpaceSpec(frozenSpec)
	if err != nil {
		return nil, err
	}
	return &PreparedRegisterSpace{
		frozen:   true,
		spaceID:  frozenSpec.SpaceID(),
		spec:     frozenSpec,
		estBytes: addSaturatingBytes(int64(unsafe.Sizeof(PreparedRegisterSpace{})), int64(len(enc))),
	}, nil
}

type PreparedPutVector struct {
	frozen   bool
	id       [16]byte
	spaceID  [32]byte
	vector   codec.Vector
	prio     PriorityClass
	estBytes int64
}

func (p *PreparedPutVector) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedPutVector) preparedKind() commandKind       { return cmdPutVector }
func (p *PreparedPutVector) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedPutVector) priority() PriorityClass         { return p.prio }
func (p *PreparedPutVector) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedPutVector) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.vector = cloneCodecVector(p.vector)
	return &cp
}

func PreparePutVector(id [16]byte, spaceID [32]byte, vec codec.Vector, prio PriorityClass) (*PreparedPutVector, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	if err := vec.Validate(); err != nil {
		return nil, err
	}
	frozenVec := vec
	frozenVec.Float32 = nil
	frozenVec.Int8 = nil
	if len(vec.Float32) > 0 {
		frozenVec.Float32 = append([]float32(nil), vec.Float32...)
	}
	if len(vec.Int8) > 0 {
		frozenVec.Int8 = append([]int8(nil), vec.Int8...)
	}
	vecBytes := addSaturatingBytes(mulSaturatingBytes(int64(cap(frozenVec.Float32)), 4), int64(cap(frozenVec.Int8)))
	return &PreparedPutVector{
		frozen:   true,
		id:       id,
		spaceID:  spaceID,
		vector:   frozenVec,
		prio:     prio,
		estBytes: addSaturatingBytes(int64(unsafe.Sizeof(PreparedPutVector{})), vecBytes),
	}, nil
}

type PreparedClearVault struct {
	frozen           bool
	newIncarnationID [16]byte
	estBytes         int64
}

func (p *PreparedClearVault) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedClearVault) preparedKind() commandKind       { return cmdClearVault }
func (p *PreparedClearVault) requiredOpClass() policy.OpClass { return policy.OpAdmin }
func (p *PreparedClearVault) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedClearVault) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedClearVault) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	return &cp
}

func PrepareClearVault(clock policy.Clock) *PreparedClearVault {
	ts := int64(0)
	if clock != nil {
		ts = clock.NowUnixNano()
	}
	return &PreparedClearVault{
		frozen:           true,
		newIncarnationID: NewULIDAt(ts),
		estBytes:         int64(unsafe.Sizeof(PreparedClearVault{})),
	}
}

type PreparedSetLease struct {
	frozen   bool
	id       [16]byte
	lease    codec.AdvisoryLease
	estBytes int64
}

func (p *PreparedSetLease) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedSetLease) preparedKind() commandKind       { return cmdSetLease }
func (p *PreparedSetLease) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedSetLease) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedSetLease) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedSetLease) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.lease.Owner = strings.Clone(p.lease.Owner)
	return &cp
}

func PrepareSetLease(id [16]byte, lease codec.AdvisoryLease) (*PreparedSetLease, error) {
	var zeroID [16]byte
	if id == zeroID || lease.Owner == "" || lease.TTLNs <= 0 {
		return nil, ErrInvalidRequest
	}
	if len(lease.Owner) > codec.MaxLeaseOwnerBytes {
		return nil, ErrTooLarge
	}
	frozenLease := lease
	frozenLease.Owner = strings.Clone(lease.Owner)
	return &PreparedSetLease{
		frozen:   true,
		id:       id,
		lease:    frozenLease,
		estBytes: addSaturatingBytes(int64(unsafe.Sizeof(PreparedSetLease{})), int64(len(frozenLease.Owner))),
	}, nil
}

type PreparedClearLease struct {
	frozen   bool
	id       [16]byte
	estBytes int64
}

func (p *PreparedClearLease) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedClearLease) preparedKind() commandKind       { return cmdClearLease }
func (p *PreparedClearLease) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedClearLease) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedClearLease) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedClearLease) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	return &cp
}

func PrepareClearLease(id [16]byte) (*PreparedClearLease, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	return &PreparedClearLease{frozen: true, id: id, estBytes: int64(unsafe.Sizeof(PreparedClearLease{}))}, nil
}

type PreparedSeedLegacyConflict struct {
	frozen      bool
	lineageID   [16]byte
	conflict    codec.LineageConflict
	decls       []codec.SupersedeDecl
	memberOrder [][16]byte
	estBytes    int64
}

func (p *PreparedSeedLegacyConflict) isPrepared() bool                { return p != nil && p.frozen }
func (p *PreparedSeedLegacyConflict) preparedKind() commandKind       { return cmdSeedLegacyConflict }
func (p *PreparedSeedLegacyConflict) requiredOpClass() policy.OpClass { return policy.OpAdmin }
func (p *PreparedSeedLegacyConflict) priority() PriorityClass         { return PriorityMaintenance }
func (p *PreparedSeedLegacyConflict) estimatedBytes() int64           { return p.estBytes }
func (p *PreparedSeedLegacyConflict) cloneOwned() Prepared {
	if p == nil || !p.frozen {
		return nil
	}
	cp := *p
	cp.conflict.BranchIDs = append([][16]byte(nil), p.conflict.BranchIDs...)
	cp.decls = make([]codec.SupersedeDecl, len(p.decls))
	for i, d := range p.decls {
		d.Reason = strings.Clone(d.Reason)
		cp.decls[i] = d
	}
	cp.memberOrder = append([][16]byte(nil), p.memberOrder...)
	return &cp
}

func PrepareSeedLegacyConflict(lineageID [16]byte, conflict codec.LineageConflict, decls []codec.SupersedeDecl, memberOrder [][16]byte) (*PreparedSeedLegacyConflict, error) {
	var zeroID [16]byte
	if lineageID == zeroID || len(decls) == 0 || len(memberOrder) == 0 {
		return nil, ErrInvalidRequest
	}
	frozenConflict := conflict
	frozenConflict.LineageID = lineageID
	frozenConflict.BranchIDs = append([][16]byte(nil), conflict.BranchIDs...)
	declsCopy := make([]codec.SupersedeDecl, len(decls))
	for i, d := range decls {
		d.Reason = strings.Clone(d.Reason)
		declsCopy[i] = d
	}
	membersCopy := append([][16]byte(nil), memberOrder...)
	est := int64(unsafe.Sizeof(PreparedSeedLegacyConflict{}))
	est = addSaturatingBytes(est, mulSaturatingBytes(int64(cap(frozenConflict.BranchIDs)), 16))
	est = addSaturatingBytes(est, mulSaturatingBytes(int64(cap(membersCopy)), 16))
	est = addSaturatingBytes(est, mulSaturatingBytes(int64(cap(declsCopy)), int64(unsafe.Sizeof(codec.SupersedeDecl{}))))
	for _, d := range declsCopy {
		est = addSaturatingBytes(est, int64(len(d.Reason)))
	}
	return &PreparedSeedLegacyConflict{
		frozen:      true,
		lineageID:   lineageID,
		conflict:    frozenConflict,
		decls:       declsCopy,
		memberOrder: membersCopy,
		estBytes:    est,
	}, nil
}

type CreateVaultResult struct {
	Initial       []any
	Name          string
	VaultID       [16]byte
	IncarnationID [16]byte
}

type RememberResult struct {
	ID               [16]byte
	RecordRev        uint64
	BodyRev          uint64
	Idempotent       bool
	DuplicateContent bool
	UpsertUpdated    bool
	LineageID        [16]byte
}

type UpdateTagsResult struct {
	ID        [16]byte
	RecordRev uint64
	BodyRev   uint64
}

type SoftDeleteResult struct {
	ID        [16]byte
	RecordRev uint64
}

type RestoreResult struct {
	ID        [16]byte
	RecordRev uint64
}

type HardDeleteResult struct {
	ID      [16]byte
	Deleted bool
}

type EvolveResult struct {
	PredecessorID [16]byte
	SuccessorID   [16]byte
	LineageID     [16]byte
	HeadRev       uint64
}

type ConsolidateResult struct {
	SourceIDs [][16]byte
	MergedID  [16]byte
	LineageID [16]byte
	HeadRev   uint64
}

type LinkResult struct {
	SourceID  [16]byte
	TargetID  [16]byte
	RelType   codec.RelType
	LineageID [16]byte
	NoOp      bool
}

type ResolveForkResult struct {
	LineageID [16]byte
	HeadRev   uint64
}

type ApplyEnrichmentResult struct {
	ID       [16]byte
	Applied  bool
	Outcome  string
	StageRev uint64
}

type PutVectorResult struct {
	ID        [16]byte
	SpaceID   [32]byte
	VectorSeq uint64
}

type ClaimEnrichmentResult struct {
	ID          [16]byte
	Stage       uint8
	InputRev    uint64
	ClaimToken  string
	ProviderGen uint64
	LeaderTerm  uint64
}

type RegisterSpaceResult struct {
	SpaceID [32]byte
	Dim     uint16
}

type ClearVaultResult struct {
	VaultID          [16]byte
	OldIncarnationID [16]byte
	NewIncarnationID [16]byte
}

func hashLengthDelimited(parts ...string) [32]byte {
	h := sha256.New()
	var lenBuf [4]byte
	for _, s := range parts {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func addSaturatingBytes(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func stringSliceBytes(xs []string) int64 {
	total := mulSaturatingBytes(int64(cap(xs)), int64(unsafe.Sizeof("")))
	for _, s := range xs {
		total = addSaturatingBytes(total, int64(len(s)))
	}
	return total
}

func (e InlineEntityInput) stringBytes() int {
	return len(e.Name) + len(e.EntityType) + len(e.displayName) + len(e.State) + len(e.Source) + len(e.MergedInto)
}

func entitySliceBytes(xs []InlineEntityInput) int64 {
	total := mulSaturatingBytes(int64(cap(xs)), int64(unsafe.Sizeof(InlineEntityInput{})))
	for _, e := range xs {
		total = addSaturatingBytes(total, int64(e.stringBytes()))
	}
	return total
}

func relationshipSliceBytes(xs []InlineRelationshipInput) int64 {
	total := mulSaturatingBytes(int64(cap(xs)), int64(unsafe.Sizeof(InlineRelationshipInput{})))
	for _, r := range xs {
		total = addSaturatingBytes(total, int64(len(r.From)+len(r.Predicate)+len(r.To)+len(r.Source)))
	}
	return total
}

func assocSliceBytes(xs []InlineAssocInput) int64 {
	total := mulSaturatingBytes(int64(cap(xs)), int64(unsafe.Sizeof(InlineAssocInput{})))
	for _, a := range xs {
		total = addSaturatingBytes(total, int64(len(a.Reason)))
	}
	return total
}

func ftsLedgerBytes(l codec.FTSDocLedger) int64 {
	total := mulSaturatingBytes(int64(cap(l.Terms)), int64(unsafe.Sizeof(codec.FTSTermEntry{})))
	for _, te := range l.Terms {
		total = addSaturatingBytes(total, int64(len(te.Term)))
	}
	return total
}

func frozenViewPolicyBytes(vp frozenViewPolicy) int64 {
	if !vp.present {
		return 0
	}
	return addSaturatingBytes(int64(unsafe.Sizeof(lineage.ViewPolicy{})), int64(len(vp.callerOwner)))
}

func freezeViewPolicy(vp *lineage.ViewPolicy) (frozenViewPolicy, error) {
	if vp == nil {
		return frozenViewPolicy{}, nil
	}
	if vp.MetaFilter != nil || vp.StructuredFilter != nil {
		return frozenViewPolicy{}, ErrInvalidRequest
	}
	out := frozenViewPolicy{
		present:          true,
		nowNs:            vp.NowNs,
		includeInvalid:   vp.IncludeInvalid,
		excludeUntrusted: vp.ExcludeUntrusted,
		includeLeased:    vp.IncludeLeased,
		callerOwner:      strings.Clone(vp.CallerOwner),
	}
	if vp.AsOfNs != nil {
		out.hasAsOf = true
		out.asOfNs = *vp.AsOfNs
	}
	return out, nil
}

func cloneFrozenViewPolicy(vp frozenViewPolicy) frozenViewPolicy {
	if !vp.present {
		return frozenViewPolicy{}
	}
	vp.callerOwner = strings.Clone(vp.callerOwner)
	return vp
}

func cloneInlineEntities(in []InlineEntityInput) []InlineEntityInput {
	if len(in) == 0 {
		return nil
	}
	out := make([]InlineEntityInput, len(in))
	for i, e := range in {
		e.Name = strings.Clone(e.Name)
		e.EntityType = strings.Clone(e.EntityType)
		out[i] = e
	}
	return out
}

func cloneInlineRelationships(in []InlineRelationshipInput) []InlineRelationshipInput {
	if len(in) == 0 {
		return nil
	}
	out := make([]InlineRelationshipInput, len(in))
	for i, r := range in {
		r.From = strings.Clone(r.From)
		r.Predicate = strings.Clone(r.Predicate)
		r.To = strings.Clone(r.To)
		out[i] = r
	}
	return out
}

func cloneFTSLedger(l codec.FTSDocLedger) codec.FTSDocLedger {
	if len(l.Terms) == 0 {
		return codec.FTSDocLedger{DocLen: l.DocLen}
	}
	terms := make([]codec.FTSTermEntry, len(l.Terms))
	for i, t := range l.Terms {
		t.Term = strings.Clone(t.Term)
		terms[i] = t
	}
	return codec.FTSDocLedger{DocLen: l.DocLen, Terms: terms}
}

func cloneCodecVector(v codec.Vector) codec.Vector {
	cp := v
	cp.Float32 = nil
	cp.Int8 = nil
	if len(v.Float32) > 0 {
		cp.Float32 = append([]float32(nil), v.Float32...)
	}
	if len(v.Int8) > 0 {
		cp.Int8 = append([]int8(nil), v.Int8...)
	}
	return cp
}

func cloneAssocs(in []InlineAssocInput) []InlineAssocInput {
	if len(in) == 0 {
		return nil
	}
	out := make([]InlineAssocInput, len(in))
	for i, a := range in {
		a.Reason = strings.Clone(a.Reason)
		out[i] = a
	}
	return out
}

func mulSaturatingBytes(count, size int64) int64 {
	if count <= 0 || size <= 0 {
		return 0
	}
	if count > math.MaxInt64/size {
		return math.MaxInt64
	}
	return count * size
}

func NewULIDAt(unixNano int64) [16]byte {
	t := time.Unix(0, unixNano).UTC()
	if unixNano <= 0 {
		t = time.Unix(0, 0).UTC()
	}
	return [16]byte(ulid.MustNew(ulid.Timestamp(t), rand.Reader))
}

func validateTags(tags []string) error {
	for _, tag := range tags {
		if strings.IndexByte(tag, 0x00) >= 0 {
			return ErrInvalidTagValue
		}
	}
	return nil
}

func cloneStrings(xs []string) []string {
	if xs == nil {
		return nil
	}
	out := make([]string, len(xs))
	for i, s := range xs {
		out[i] = strings.Clone(s)
	}
	return out
}

func normalizeEntityName(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func normalizeEntities(in []InlineEntityInput) []InlineEntityInput {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]int, len(in))
	out := make([]InlineEntityInput, 0, len(in))
	for _, e := range in {
		norm := strings.Clone(normalizeEntityName(e.Name))
		if norm == "" {
			continue
		}
		if idx, ok := seen[norm]; ok {
			if e.Confidence > out[idx].Confidence {
				out[idx].Confidence = e.Confidence
			}
			continue
		}
		seen[norm] = len(out)
		if norm != strings.TrimSpace(e.Name) {
			e.displayName = strings.Clone(strings.TrimSpace(e.Name))
		}
		e.Source = strings.Clone(e.Source)
		e.State = strings.Clone(e.State)
		e.MergedInto = strings.Clone(e.MergedInto)
		e.Name = norm
		e.EntityType = strings.Clone(e.EntityType)
		out = append(out, e)
	}
	return out
}

func normalizeRelationships(in []InlineRelationshipInput) []InlineRelationshipInput {
	if len(in) == 0 {
		return nil
	}
	out := make([]InlineRelationshipInput, 0, len(in))
	for _, r := range in {
		r.Source = strings.Clone(r.Source)
		r.From = strings.Clone(normalizeEntityName(r.From))
		r.To = strings.Clone(normalizeEntityName(r.To))
		r.Predicate = strings.Clone(strings.TrimSpace(r.Predicate))
		if r.From == "" || r.To == "" || r.Predicate == "" {
			continue
		}
		out = append(out, r)
	}
	return out
}

func isValidVaultName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}
