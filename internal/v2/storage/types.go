package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/oklog/ulid/v2"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/work"
)

var (
	ErrNotFound              = errors.New("storage: not found")
	ErrConflict              = errors.New("storage: conflict")
	ErrOverloaded            = errors.New("storage: admission queue full")
	ErrTooLarge              = errors.New("storage: command exceeds 16 MiB limit")
	ErrStoreClosed           = errors.New("storage: store is closed")
	ErrStoreFenced           = errors.New("storage: store is fenced after uncertain commit")
	ErrNotLeader             = errors.New("storage: node does not hold active leader lease")
	ErrVaultNotFound         = errors.New("storage: vault not found")
	ErrVaultExists           = errors.New("storage: vault already exists")
	ErrIncarnationMismatch   = errors.New("storage: vault incarnation mismatch")
	ErrDanglingEndpoint      = errors.New("storage: association endpoint does not exist")
	ErrRestoreRequired       = errors.New("storage: restore required to leave soft_deleted state")
	ErrInvalidRequest        = errors.New("storage: invalid request")
	ErrReplicationHalted     = errors.New("storage: replication halted")
	ErrReplicationSequence   = errors.New("storage: replication sequence mismatch")
	ErrReplicationDigest     = errors.New("storage: replication digest mismatch")
	ErrCallerVectorProtected = errors.New("storage: caller-supplied vector cannot be overwritten by generated vector")
	ErrInvalidTagValue       = errors.New("storage: invalid tag value")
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
	DatasetID     [16]byte
	VaultID       [16]byte
	IncarnationID [16]byte
	Seq           uint64
	PolicyRev     uint64
	SpaceRev      uint64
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
	Term              uint64
	HistoryID         [16]byte
	LeaseValidUntilNs int64
	LeaseCheck        func(nowMonoNs int64) bool
}

func (f RoleFence) LeaderActive(nowMonoNs int64) bool {
	if f.Role != RoleLeader || f.Term == 0 {
		return false
	}
	if f.LeaseCheck != nil {
		return f.LeaseCheck(nowMonoNs)
	}
	return f.LeaseValidUntilNs == 0 || nowMonoNs < f.LeaseValidUntilNs
}

type ReplicationPosition struct {
	Seq    uint64
	Digest [32]byte
}

type VerifiedSnapshot struct {
	Position ReplicationPosition
	Entries  []KV
}

type Publisher interface {
	Pin(ctx context.Context, g policy.Grant) (View, error)
	Submit(ctx context.Context, g policy.Grant, req Prepared) (Commit, error)
}

type ReplicaSink interface {
	Apply(ctx context.Context, peer policy.PeerGrant, entry codec.ReplicationEntry) (ReplicationPosition, error)
	InstallSnapshot(ctx context.Context, peer policy.PeerGrant, snap VerifiedSnapshot) error
	UpdateRole(ctx context.Context, fence RoleFence) error
}

type View interface {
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
	GetHeader(id [16]byte) (*codec.HeaderV2, bool, error)
	GetBody(id [16]byte) (string, bool, error)
	Get(id [16]byte) (*codec.HeaderV2, string, bool, error)
	GetLease(id [16]byte) (codec.AdvisoryLease, bool, error)
	GetDigestState(id [16]byte, stage uint8, spaceID [32]byte) (codec.DigestState, bool, error)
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
	GetEntity(name string) (codec.EntityRecord, bool, error)
	ListMentions(id [16]byte) ([]string, error)
	ListRelationships(id [16]byte) ([]codec.RelationshipRecord, error)
	ListCoOccurrences(entity string) ([]CoOccurrencePair, error)
	ListLiveCoOccurrences(entity string) ([]CoOccurrencePair, error)
	Timeline(entity string, limit int) ([]EntityTimelineEntry, error)
}

type GrantVerifier func(g policy.Grant, nowNs int64) error

type Options struct {
	Path                  string
	FS                    vfs.FS
	Clock                 policy.Clock
	WorkTracker           *work.Tracker
	DatasetID             [16]byte
	HistoryID             [16]byte
	InitialRole           RoleFence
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
	preparedKind() commandKind
	requiredOpClass() policy.OpClass
	priority() PriorityClass
	estimatedBytes() int64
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
	cmdPutVector
	cmdClearVault
	cmdSetLease
	cmdClearLease
	cmdSeedLegacyConflict
)

type InlineAssocInput struct {
	TargetID   [16]byte
	RelType    codec.RelType
	Weight     float32
	Confidence float32
	Reason     string
}

type InlineEntityInput struct {
	Name       string
	EntityType string
	Confidence float32
}

type InlineRelationshipInput struct {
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
	ID             [16]byte
	HasOpID        bool
	OpIDHash       [32]byte
	OpTTLNs        int64
	HasUpsertKey   bool
	UpsertKeyHash  [32]byte
	DedupByContent bool
	ContentHash    [32]byte
	Concept        string
	Content        string
	EncodedBody    []byte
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
	FTSLedger      codec.FTSDocLedger
	HasVector      bool
	SpaceID        [32]byte
	Vector         codec.Vector
	ViewPolicy     *lineage.ViewPolicy
	NewLineageID   [16]byte
	estBytes       int64
	prio           PriorityClass
}

func (p *PreparedRemember) preparedKind() commandKind { return cmdRemember }
func (p *PreparedRemember) requiredOpClass() policy.OpClass {
	for _, a := range p.Associations {
		if a.RelType == codec.RelSupersedes {
			return policy.OpMutate
		}
	}
	if p.HasUpsertKey {
		return policy.OpMutate
	}
	return policy.OpAppend
}
func (p *PreparedRemember) priority() PriorityClass { return p.prio }
func (p *PreparedRemember) estimatedBytes() int64   { return p.estBytes }

func PrepareRemember(in RememberInput, clock policy.Clock) (*PreparedRemember, error) {
	if uint64(len(in.Content)) > uint64(codec.MaxBodyRawLen) {
		return nil, codec.ErrBodyTooLarge
	}
	if err := validateTags(in.Tags); err != nil {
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
	encodedBody, err := codec.EncodeBodyV2([]byte(in.Content), true)
	if err != nil {
		return nil, err
	}
	ledger := BuildDocLedger(FTSDocument{
		Concept:   in.Concept,
		CreatedBy: in.CreatedBy,
		Content:   in.Content,
		Tags:      in.Tags,
	})

	p := &PreparedRemember{
		ID:             id,
		DedupByContent: in.DedupByContent,
		ContentHash:    sha256.Sum256([]byte(in.Concept + "\x00" + in.Content)),
		Concept:        in.Concept,
		Content:        in.Content,
		EncodedBody:    encodedBody,
		CreatedBy:      in.CreatedBy,
		Tags:           cloneStrings(in.Tags),
		Summary:        in.Summary,
		KeyPoints:      cloneStrings(in.KeyPoints),
		TypeLabel:      in.TypeLabel,
		MemoryType:     in.MemoryType,
		Trust:          in.Trust,
		Classification: in.Classification,
		Confidence:     in.Confidence,
		Stability:      in.Stability,
		Importance:     in.Importance,
		CreatedAtNs:    in.CreatedAtNs,
		ValidFromNs:    in.ValidFromNs,
		ValidUntilNs:   in.ValidUntilNs,
		Entities:       normalizeEntities(in.Entities),
		Relationships:  normalizeRelationships(in.Relationships),
		Associations:   append([]InlineAssocInput(nil), in.Associations...),
		FTSLedger:      ledger,
		ViewPolicy:     in.ViewPolicy,
		NewLineageID:   in.NewLineageID,
	}
	if p.NewLineageID == zeroID {
		ts := int64(0)
		if clock != nil {
			ts = clock.NowUnixNano()
		}
		p.NewLineageID = NewULIDAt(ts)
	}
	if p.Confidence == 0 {
		p.Confidence = 1.0
	}
	if p.Trust == codec.TrustUnset {
		p.Trust = codec.TrustInferred
	}
	if in.OpID != "" {
		p.HasOpID = true
		p.OpIDHash = sha256.Sum256([]byte(in.OpID))
		p.OpTTLNs = in.OpTTLNs
	}
	if in.UpsertKey != "" {
		p.HasUpsertKey = true
		p.UpsertKeyHash = sha256.Sum256([]byte(in.UpsertKey))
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
		p.HasVector = true
		p.SpaceID = in.SpaceID
		p.Vector = vec
	}
	p.estBytes = int64(256 + len(encodedBody) + len(in.Concept) + len(in.Summary) + len(in.Embedding)*4 + len(ledger.Terms)*48)
	return p, nil
}

type PreparedCreateVault struct {
	Name          string
	VaultID       [16]byte
	IncarnationID [16]byte
	estBytes      int64
}

func (p *PreparedCreateVault) preparedKind() commandKind       { return cmdCreateVault }
func (p *PreparedCreateVault) requiredOpClass() policy.OpClass { return policy.OpAdmin }
func (p *PreparedCreateVault) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedCreateVault) estimatedBytes() int64           { return p.estBytes }

func PrepareCreateVault(name string, clock policy.Clock) (*PreparedCreateVault, error) {
	if !isValidVaultName(name) {
		return nil, ErrInvalidRequest
	}
	ts := int64(0)
	if clock != nil {
		ts = clock.NowUnixNano()
	}
	return &PreparedCreateVault{
		Name:          name,
		VaultID:       NewULIDAt(ts),
		IncarnationID: NewULIDAt(ts),
		estBytes:      int64(128 + len(name)),
	}, nil
}

type PreparedUpdateTags struct {
	ID       [16]byte
	Tags     []string
	estBytes int64
	prio     PriorityClass
}

func (p *PreparedUpdateTags) preparedKind() commandKind       { return cmdUpdateTags }
func (p *PreparedUpdateTags) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedUpdateTags) priority() PriorityClass         { return p.prio }
func (p *PreparedUpdateTags) estimatedBytes() int64           { return p.estBytes }

func PrepareUpdateTags(id [16]byte, tags []string) (*PreparedUpdateTags, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	if err := validateTags(tags); err != nil {
		return nil, err
	}
	size := int64(128)
	for _, t := range tags {
		size += int64(len(t) + 8)
	}
	return &PreparedUpdateTags{
		ID:       id,
		Tags:     cloneStrings(tags),
		estBytes: size,
	}, nil
}

type PreparedSoftDelete struct {
	ID           [16]byte
	NotTrueSince *int64
	estBytes     int64
}

func (p *PreparedSoftDelete) preparedKind() commandKind       { return cmdSoftDelete }
func (p *PreparedSoftDelete) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedSoftDelete) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedSoftDelete) estimatedBytes() int64           { return p.estBytes }

func PrepareSoftDelete(id [16]byte, notTrueSince *int64) (*PreparedSoftDelete, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	return &PreparedSoftDelete{ID: id, NotTrueSince: notTrueSince, estBytes: 128}, nil
}

type PreparedRestore struct {
	ID       [16]byte
	estBytes int64
}

func (p *PreparedRestore) preparedKind() commandKind       { return cmdRestore }
func (p *PreparedRestore) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedRestore) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedRestore) estimatedBytes() int64           { return p.estBytes }

func PrepareRestore(id [16]byte) (*PreparedRestore, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	return &PreparedRestore{ID: id, estBytes: 128}, nil
}

type PreparedHardDelete struct {
	ID       [16]byte
	prio     PriorityClass
	estBytes int64
}

func (p *PreparedHardDelete) preparedKind() commandKind       { return cmdHardDelete }
func (p *PreparedHardDelete) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedHardDelete) priority() PriorityClass         { return p.prio }
func (p *PreparedHardDelete) estimatedBytes() int64           { return p.estBytes }

func PrepareHardDelete(id [16]byte) (*PreparedHardDelete, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	return &PreparedHardDelete{ID: id, estBytes: 128}, nil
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
	TargetID        [16]byte
	SuccessorID     [16]byte
	NewConcept      string
	NewContent      string
	EncodedBody     []byte
	ContentHash     [32]byte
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
	estBytes        int64
}

func (p *PreparedEvolve) preparedKind() commandKind       { return cmdEvolve }
func (p *PreparedEvolve) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedEvolve) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedEvolve) estimatedBytes() int64           { return p.estBytes }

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
	encodedBody, err := codec.EncodeBodyV2([]byte(in.NewContent), true)
	if err != nil {
		return nil, err
	}
	return &PreparedEvolve{
		TargetID:        in.TargetID,
		SuccessorID:     succID,
		NewConcept:      in.NewConcept,
		NewContent:      in.NewContent,
		EncodedBody:     encodedBody,
		ContentHash:     sha256.Sum256([]byte(in.NewConcept + "\x00" + in.NewContent)),
		NewTags:         cloneStrings(in.NewTags),
		ReplaceTags:     in.ReplaceTags,
		NewEntities:     normalizeEntities(in.NewEntities),
		ReplaceEntities: in.ReplaceEntities,
		Reason:          in.Reason,
		ExpectedHeadID:  in.ExpectedHeadID,
		ExpectedRev:     in.ExpectedRev,
		ViewPolicy:      in.ViewPolicy,
		NewLineageID:    newLineageID,
		CreatedAtNs:     in.CreatedAtNs,
		estBytes:        int64(256 + len(encodedBody) + len(in.NewConcept)),
	}, nil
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
	SourceIDs    [][16]byte
	MergedID     [16]byte
	Concept      string
	Content      string
	EncodedBody  []byte
	ContentHash  [32]byte
	Tags         []string
	FTSLedger    codec.FTSDocLedger
	Reason       string
	ViewPolicy   *lineage.ViewPolicy
	NewLineageID [16]byte
	estBytes     int64
}

func (p *PreparedConsolidate) preparedKind() commandKind       { return cmdConsolidate }
func (p *PreparedConsolidate) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedConsolidate) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedConsolidate) estimatedBytes() int64           { return p.estBytes }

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
	encodedBody, err := codec.EncodeBodyV2([]byte(in.Content), true)
	if err != nil {
		return nil, err
	}
	ledger := BuildDocLedger(FTSDocument{
		Concept: in.Concept,
		Content: in.Content,
		Tags:    in.Tags,
	})
	return &PreparedConsolidate{
		SourceIDs:    append([][16]byte(nil), in.SourceIDs...),
		MergedID:     mergedID,
		Concept:      in.Concept,
		Content:      in.Content,
		EncodedBody:  encodedBody,
		ContentHash:  sha256.Sum256([]byte(in.Concept + "\x00" + in.Content)),
		Tags:         cloneStrings(in.Tags),
		FTSLedger:    ledger,
		Reason:       in.Reason,
		ViewPolicy:   in.ViewPolicy,
		NewLineageID: newLineageID,
		estBytes:     int64(256 + len(encodedBody) + len(in.SourceIDs)*32),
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
	SourceID     [16]byte
	TargetID     [16]byte
	RelType      codec.RelType
	Weight       float32
	Confidence   float32
	Reason       string
	ViewPolicy   *lineage.ViewPolicy
	NewLineageID [16]byte
	estBytes     int64
}

func (p *PreparedLink) preparedKind() commandKind       { return cmdLink }
func (p *PreparedLink) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedLink) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedLink) estimatedBytes() int64           { return p.estBytes }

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
	return &PreparedLink{
		SourceID:     in.SourceID,
		TargetID:     in.TargetID,
		RelType:      in.RelType,
		Weight:       w,
		Confidence:   c,
		Reason:       in.Reason,
		ViewPolicy:   in.ViewPolicy,
		NewLineageID: nlid,
		estBytes:     192,
	}, nil
}

type PreparedResolveFork struct {
	Request  lineage.ResolveForkRequest
	estBytes int64
}

func (p *PreparedResolveFork) preparedKind() commandKind       { return cmdResolveFork }
func (p *PreparedResolveFork) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedResolveFork) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedResolveFork) estimatedBytes() int64           { return p.estBytes }

func PrepareResolveFork(req lineage.ResolveForkRequest, clock policy.Clock) (*PreparedResolveFork, error) {
	var zeroID [16]byte
	if req.LineageID == zeroID {
		return nil, ErrInvalidRequest
	}
	ts := int64(0)
	if clock != nil {
		ts = clock.NowUnixNano()
	}
	if req.ResolvedAtNs == 0 {
		req.ResolvedAtNs = ts
	}
	if len(req.NewLineageIDs) == 0 {
		req.NewLineageIDs = make([][16]byte, 8)
		for i := range req.NewLineageIDs {
			req.NewLineageIDs[i] = NewULIDAt(ts + int64(i))
		}
	}
	return &PreparedResolveFork{Request: req, estBytes: 256}, nil
}

type EnrichmentInput struct {
	ID                  [16]byte
	Stage               uint8
	SpaceID             [32]byte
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
	EnrichmentInput
	estBytes int64
}

func (p *PreparedApplyEnrichment) preparedKind() commandKind       { return cmdApplyEnrichment }
func (p *PreparedApplyEnrichment) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedApplyEnrichment) priority() PriorityClass         { return p.Priority }
func (p *PreparedApplyEnrichment) estimatedBytes() int64           { return p.estBytes }

func PrepareApplyEnrichment(in EnrichmentInput) (*PreparedApplyEnrichment, error) {
	var zeroID [16]byte
	if in.ID == zeroID {
		return nil, ErrInvalidRequest
	}
	if in.HasTags {
		if err := validateTags(in.Tags); err != nil {
			return nil, err
		}
	}
	in.Entities = normalizeEntities(in.Entities)
	in.Relationships = normalizeRelationships(in.Relationships)
	in.Tags = cloneStrings(in.Tags)
	in.KeyPoints = cloneStrings(in.KeyPoints)
	est := int64(256 + len(in.Entities)*64 + len(in.Relationships)*96)
	if in.Summary != nil {
		est += int64(len(*in.Summary))
	}
	return &PreparedApplyEnrichment{EnrichmentInput: in, estBytes: est}, nil
}

type PreparedPutVector struct {
	ID       [16]byte
	SpaceID  [32]byte
	Vector   codec.Vector
	Priority PriorityClass
	estBytes int64
}

func (p *PreparedPutVector) preparedKind() commandKind       { return cmdPutVector }
func (p *PreparedPutVector) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedPutVector) priority() PriorityClass         { return p.Priority }
func (p *PreparedPutVector) estimatedBytes() int64           { return p.estBytes }

func PreparePutVector(id [16]byte, spaceID [32]byte, vec codec.Vector, prio PriorityClass) (*PreparedPutVector, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	if err := vec.Validate(); err != nil {
		return nil, err
	}
	est := int64(128 + int(vec.Dim)*4)
	return &PreparedPutVector{
		ID:       id,
		SpaceID:  spaceID,
		Vector:   vec,
		Priority: prio,
		estBytes: est,
	}, nil
}

type PreparedClearVault struct {
	NewIncarnationID [16]byte
	estBytes         int64
}

func (p *PreparedClearVault) preparedKind() commandKind       { return cmdClearVault }
func (p *PreparedClearVault) requiredOpClass() policy.OpClass { return policy.OpAdmin }
func (p *PreparedClearVault) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedClearVault) estimatedBytes() int64           { return p.estBytes }

func PrepareClearVault(clock policy.Clock) *PreparedClearVault {
	ts := int64(0)
	if clock != nil {
		ts = clock.NowUnixNano()
	}
	return &PreparedClearVault{
		NewIncarnationID: NewULIDAt(ts),
		estBytes:         128,
	}
}

type PreparedSetLease struct {
	ID       [16]byte
	Lease    codec.AdvisoryLease
	estBytes int64
}

func (p *PreparedSetLease) preparedKind() commandKind       { return cmdSetLease }
func (p *PreparedSetLease) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedSetLease) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedSetLease) estimatedBytes() int64           { return p.estBytes }

func PrepareSetLease(id [16]byte, lease codec.AdvisoryLease) (*PreparedSetLease, error) {
	var zeroID [16]byte
	if id == zeroID || lease.Owner == "" || lease.TTLNs <= 0 {
		return nil, ErrInvalidRequest
	}
	return &PreparedSetLease{ID: id, Lease: lease, estBytes: int64(128 + len(lease.Owner))}, nil
}

type PreparedClearLease struct {
	ID       [16]byte
	estBytes int64
}

func (p *PreparedClearLease) preparedKind() commandKind       { return cmdClearLease }
func (p *PreparedClearLease) requiredOpClass() policy.OpClass { return policy.OpMutate }
func (p *PreparedClearLease) priority() PriorityClass         { return PriorityInteractive }
func (p *PreparedClearLease) estimatedBytes() int64           { return p.estBytes }

func PrepareClearLease(id [16]byte) (*PreparedClearLease, error) {
	var zeroID [16]byte
	if id == zeroID {
		return nil, ErrInvalidRequest
	}
	return &PreparedClearLease{ID: id, estBytes: 64}, nil
}

type PreparedSeedLegacyConflict struct {
	LineageID   [16]byte
	Conflict    codec.LineageConflict
	Decls       []codec.SupersedeDecl
	MemberOrder [][16]byte
	estBytes    int64
}

func (p *PreparedSeedLegacyConflict) preparedKind() commandKind       { return cmdSeedLegacyConflict }
func (p *PreparedSeedLegacyConflict) requiredOpClass() policy.OpClass { return policy.OpAdmin }
func (p *PreparedSeedLegacyConflict) priority() PriorityClass         { return PriorityMaintenance }
func (p *PreparedSeedLegacyConflict) estimatedBytes() int64           { return p.estBytes }

func PrepareSeedLegacyConflict(lineageID [16]byte, conflict codec.LineageConflict, decls []codec.SupersedeDecl, memberOrder [][16]byte) (*PreparedSeedLegacyConflict, error) {
	var zeroID [16]byte
	if lineageID == zeroID || len(decls) == 0 || len(memberOrder) == 0 {
		return nil, ErrInvalidRequest
	}
	conflict.LineageID = lineageID
	return &PreparedSeedLegacyConflict{
		LineageID:   lineageID,
		Conflict:    conflict,
		Decls:       append([]codec.SupersedeDecl(nil), decls...),
		MemberOrder: append([][16]byte(nil), memberOrder...),
		estBytes:    int64(256 + len(decls)*80 + len(memberOrder)*32),
	}, nil
}

type CreateVaultResult struct {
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

type ClearVaultResult struct {
	VaultID          [16]byte
	OldIncarnationID [16]byte
	NewIncarnationID [16]byte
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
	copy(out, xs)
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
		norm := normalizeEntityName(e.Name)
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
		e.Name = norm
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
		r.From = normalizeEntityName(r.From)
		r.To = normalizeEntityName(r.To)
		r.Predicate = strings.TrimSpace(r.Predicate)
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
