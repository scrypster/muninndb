package storage

import (
	"context"
	"io"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/provenance"
	"github.com/scrypster/muninndb/internal/scoring"
)

func (ps *PebbleStore) VaultOwner(ws [8]byte) (string, error) {
	guard, err := ps.VaultRepairGuard(ws)
	return guard.Owner, err
}

type EngineOperations interface {
	VaultOwner([8]byte) (string, error)
	ResetEmbeddings(context.Context, [8]byte) (int64, error)
	ApplyEmbeddingAtomic(ctx context.Context, ws [8]byte, id ULID, vec []float32, flag uint16, expectedInputHash [32]byte, autoLinks []EmbeddingAutoLink) (bool, error)
	ApplyEnrichmentAtomicLocked(ctx context.Context, ws [8]byte, id ULID, bundle EnrichmentBundle) (EnrichmentApplyOutcome, error)
	ApplyEnrichmentAtomicWithOutcome(ctx context.Context, ws [8]byte, id ULID, bundle EnrichmentBundle) (EnrichmentApplyOutcome, error)
	ApplyEntityStage(ctx context.Context, ws [8]byte, id ULID, stage EntityStage) error
	ApplyEntityStageLocked(ctx context.Context, ws [8]byte, id ULID, stage EntityStage) error
	ArchiveBloomMayContain(id [16]byte) bool
	ArmIntention(ctx context.Context, ws [8]byte, intentionID ULID, cues []string, oneShot bool) error
	CheckEmbeddingDim(ws [8]byte, cached, size int) error
	Checkpoint(destDir string) error
	ClearVault(ctx context.Context, ws [8]byte) (int64, error)
	CloneVaultData(ctx context.Context, source, target [8]byte, onCopy func(int64)) (int64, error)
	CompareAndSet(ctx context.Context, wsPrefix [8]byte, id ULID, cond CASCondition, mut CASMutation) (CASOutcome, error)
	ContradictsWriteGen(ws [8]byte) uint64
	CountEmbeddedInVault(ctx context.Context, wsPrefix [8]byte, flag uint16) (int64, error)
	CountRecallEventsSince(ctx context.Context, wsPrefix [8]byte, since time.Time) (int, error)
	CountWithFlag(ctx context.Context, flag uint16) (int64, error)
	DeclaredContradictions(ctx context.Context, wsPrefix [8]byte, maxScan int) (DeclaredContradictionScan, error)
	DeleteVaultNameOnly(ctx context.Context, name string, ws [8]byte) error
	EngramIDsByCreatedRange(ctx context.Context, wsPrefix [8]byte, since, until time.Time, limit int) ([]ULID, error)
	EngramIDsByCreatedRangeNewestFirst(ctx context.Context, wsPrefix [8]byte, since, until time.Time, limit int) ([]ULID, error)
	EngramLastAccessNs(wsPrefix [8]byte, id ULID) int64
	ExportVaultData(
		ctx context.Context,
		ws [8]byte,
		vaultName string,
		opts ExportOpts,
		w io.Writer,
	) (*ExportResult, error)
	FailedStagesForEngram(ctx context.Context, ws [8]byte, eng *Engram) (uint16, error)
	FindDuplicates(context.Context, [8]byte, []string, time.Time) (map[string]*Engram, error)
	FindDuplicate(ctx context.Context, ws [8]byte, hash [32]byte, content string, now time.Time) (*Engram, error)
	ForkKeepDescendants(ctx context.Context, ws [8]byte, root, keep ULID) ([]ULID, error)
	GCArchivedEdges(ctx context.Context, wsPrefix [8]byte) (int, error)
	GetAssociationsFiltered(ctx context.Context, ws [8]byte, ids []ULID, limit int, allowed map[RelType]struct{}) (map[ULID][]Association, error)
	GetContradictionRecords(ctx context.Context, wsPrefix [8]byte) ([]ContradictionRecord, error)
	GetDigestFlags(ctx context.Context, ws [8]byte, id ULID) (uint16, error)
	GetDigestState(ctx context.Context, ws [8]byte, id ULID) (uint16, DigestStageRevs, error)
	GetEmbedModel(ws [8]byte) (string, error)
	GetEmbedding(ctx context.Context, wsPrefix [8]byte, id ULID) ([]float32, error)
	GetEmbeddings(ctx context.Context, wsPrefix [8]byte, ids []ULID) ([][]float32, error)
	GetEngramUncached(ctx context.Context, wsPrefix [8]byte, id ULID) (*Engram, error)
	GetLease(ctx context.Context, wsPrefix [8]byte, id ULID) (Lease, error)
	GetLeases(ctx context.Context, wsPrefix [8]byte, ids []ULID) ([]Lease, error)
	GetRankingNeighbors(ctx context.Context, wsPrefix [8]byte, ids []ULID, maxPerNode int) (map[ULID][]Association, error)
	GetRecallEvent(ctx context.Context, wsPrefix [8]byte, eventID ULID, purpose RecallEventPurpose) (*RecallEvent, error)
	GetUpsertKey(ctx context.Context, wsPrefix [8]byte, keyHash [32]byte) (ULID, error)
	GetVaultCount(ctx context.Context, wsPrefix [8]byte) int64
	HasContradictionMarkers(ctx context.Context, wsPrefix [8]byte) (bool, error)
	ImportVaultData(
		ctx context.Context,
		ws [8]byte,
		vaultName string,
		opts ImportOpts,
		r io.Reader,
	) (*ExportResult, error)
	InSupersessionChain(ctx context.Context, ws [8]byte, id ULID) (bool, error)
	IncrementEntityMentionCount(ctx context.Context, ws [8]byte, name string) error
	InferAssociation(ctx context.Context, ws [8]byte, src, dst ULID, weight float32, dryRun bool) (bool, error)
	InitializeVaults(knownNames func() ([]string, error)) error
	IsIntentionArmedOnCue(ctx context.Context, ws [8]byte, cueName string, intentionID ULID) (bool, error)
	LineageReadVersion(ctx context.Context) (uint64, bool)
	ListByCreatorInRange(ctx context.Context, wsPrefix [8]byte, creator string, since, until time.Time, limit int) ([]ULID, error)
	ListByStateInRange(ctx context.Context, wsPrefix [8]byte, state LifecycleState, since, until time.Time, limit int) ([]ULID, error)
	ListByTagInRange(ctx context.Context, wsPrefix [8]byte, tag string, since, until time.Time, limit int) ([]ULID, error)
	ListByTagsAllInRange(ctx context.Context, wsPrefix [8]byte, tags []string, since, until time.Time, limit int) ([]ULID, error)
	ListDeleted(ctx context.Context, ws [8]byte, limit int) ([]DeletedEngram, error)
	LiveEngramsCreatedSinceNewestFirst(ctx context.Context, wsPrefix [8]byte, since time.Time, before *ULID, offset, limit int) (page []*Engram, total int, err error)
	LockDuplicateCluster(cluster DuplicateCluster) func()
	LockEngram(id ULID) func()
	LowestRelevanceIDs(ctx context.Context, wsPrefix [8]byte, topK int) ([]ULID, error)
	MarkDigestStageFailed(ctx context.Context, ws [8]byte, id ULID, stageMask uint16, expectedInputHash [32]byte, expectedUpdatedAt time.Time) error
	MarkIntentionFired(ctx context.Context, ws [8]byte, intentionID ULID, cues []string, oneShot bool) error
	MergeDuplicatesLocked(ctx context.Context, ws [8]byte, cluster DuplicateCluster) (DuplicateMerge, error)
	MergeVaultData(ctx context.Context, source, target [8]byte, onCopy func(int64)) (int64, error)
	PendingEngrams(ctx context.Context, exclude uint16, limit int) (PendingWork, error)
	PurgeExpiredIdempotency(ctx context.Context, maxAge time.Duration) (int, error)
	ReadCoherence(vaultPrefix [8]byte) ([7]int64, bool, error)
	RecallEventEntries(ctx context.Context, wsPrefix [8]byte, ids []ULID, purpose RecallEventPurpose) (map[ULID]*RecallEvent, error)
	RecallEventExists(wsPrefix [8]byte, eventID ULID) bool
	RelinkProspectiveIntent(ctx context.Context, ws [8]byte, oldName, newName string) error
	RepairSpaceEmbedding(ctx context.Context, ws [8]byte, id ULID, vec []float32, hash [32]byte, searchable func(*Engram) bool) (bool, error)
	RequireEngram(ws [8]byte, id ULID) error
	ResolveFork(ctx context.Context, ws [8]byte, req ForkResolution) error
	ResolveVault(name string) ([8]byte, bool, error)
	RestoreArchivedEdges(ctx context.Context, ws [8]byte, srcID [16]byte, maxN int) ([][16]byte, error)
	RestoreArchivedEdgesTransitive(context.Context, [8]byte, ULID, int, int) ([]ULID, error)
	RestoreLocked(ctx context.Context, ws [8]byte, id ULID) (*Engram, error)
	RetiredIDs(ctx context.Context, ws [8]byte) (RetiredView, error)
	ScanArmedForEntity(ctx context.Context, ws [8]byte, entityName string) ([]ArmedIntention, error)
	ScanEngramRecords(ctx context.Context, ws [8]byte, fn func(*Engram) error) error
	ScanEngramRelationshipsStrict(ctx context.Context, ws [8]byte, engramID ULID, fn func(record RelationshipRecord) error) error
	ScanEngrams(ctx context.Context, ws [8]byte, fn func(*Engram) error) error
	ScanEngramsByState(ctx context.Context, ws [8]byte, state LifecycleState, fn func(id ULID) error) error
	ScanRawTagRange(ctx context.Context, wsPrefix [8]byte, tagKey string, lower, upper []byte, limit int) ([]ULID, error)
	ScanRecallDayMarkers(ctx context.Context, wsPrefix [8]byte, fromDay, toDay int64, fn func(engramID ULID, lc [8]byte, m *RecallDayMarker) error) error
	ScanRecallEvents(ctx context.Context, wsPrefix [8]byte, purpose RecallEventPurpose, fn func(eventID ULID, ev *RecallEvent) error) error
	SetDigestFlag(ctx context.Context, ws [8]byte, id ULID, flag uint16) error
	SetDigestFlagIfLive(ctx context.Context, ws [8]byte, id ULID, flag uint16, expectedInputHash [32]byte) error
	SetDigestFlagLocked(ctx context.Context, ws [8]byte, id ULID, flag uint16) error
	SoftDeleteLocked(ctx context.Context, ws [8]byte, id ULID) (*Engram, error)
	StampValidUntil(ctx context.Context, wsPrefix [8]byte, id ULID, until time.Time, onlyIfOpen bool) (bool, error)
	SupersedersOf(ctx context.Context, wsPrefix [8]byte, id ULID) ([]ULID, error)
	TotalEngramCount(ctx context.Context) (int64, error)
	TransitionCache() *TransitionCache
	UpdateConfidenceWithContradiction(ctx context.Context, wsPrefix [8]byte, id ULID, delta float32, other ULID, hasContra bool) (prior, newConf float32, err error)
	UpdateDigest(ctx context.Context, ws [8]byte, id ULID, summary string, keyPoints []string, memoryType string, typeLabel string) error
	UpdateDigestLocked(ctx context.Context, ws [8]byte, id ULID, summary string, keyPoints []string, memoryType string, typeLabel string) error
	UpdateEmbedding(ctx context.Context, ws [8]byte, id ULID, vec []float32) error
	UpdateExistingEmbedding(ctx context.Context, ws [8]byte, id ULID, vec []float32) error
	UpdateTagsLocked(ctx context.Context, wsPrefix [8]byte, id ULID, tags []string) (*TagChange, error)
	UpdateTrust(ctx context.Context, wsPrefix [8]byte, id ULID, trust TrustLevel) error
	UpsertRecallDayMarker(ctx context.Context, wsPrefix [8]byte, unixDay int64, engramID ULID, lc [8]byte, nowMs int64, wantBump bool, post DayMarkerPost) (m RecallDayMarker, firstToday, granted bool, err error)
	UpsertRecallLabel(ctx context.Context, wsPrefix [8]byte, eventID, engramID ULID, lc [8]byte, fresh RecallLabel, header *RecallROHeader) (stored RecallLabel, first bool, err error)
	VaultEmbedDimOnDisk(ws [8]byte) (int, error)
	VaultIncarnation(name string) string
	VaultNameExists(name string) bool
	WriteCoherence(vaultPrefix [8]byte, data [7]int64) error
	WriteEngramBatch(ctx context.Context, items []EngramBatchItem) ([]ULID, []error)
	WriteRecallEvent(ctx context.Context, wsPrefix [8]byte, eventID ULID, ev *RecallEvent) error
	OpenScan(context.Context, [8]byte) (MemoryScan, error)
	OpenPending(context.Context, PendingRange) PendingIterator
	ReadSnapshot(context.Context, [8]byte) (context.Context, io.Closer, error)
	FeedbackStore() FeedbackStore
	HistoryStore() HistoryStore
	Metrics() *Metrics
	CreateEmptyVault(string) (bool, error)
}

type Metrics = pebble.Metrics
type FeedbackStore interface {
	RecordFeedback(context.Context, [8]byte, scoring.FeedbackSignal)
}

type HistoryStore interface {
	Get(context.Context, [8]byte, [16]byte) ([]provenance.ProvenanceEntry, error)
	Origin(context.Context, [8]byte, [16]byte) (provenance.ProvenanceEntry, bool, error)
}

type MemoryScan interface {
	ForEach(func(EngramFields)) error
	Read(ULID) (*Engram, error)
	Close()
}

type PendingIterator interface {
	Next() bool
	Engram() *Engram
	CurrentWS() [8]byte
	SplitRemainder() []PendingRange
	Close() error
}

type LegacyRepairs interface {
	ArchivedSupersedes(ctx context.Context, ws [8]byte) ([]ArchivedSupersedesEdge, error)
	DeleteAssocWeightRepairMark(ctx context.Context, ws [8]byte) error
	DeleteEvolveRepairMark(ctx context.Context, ws [8]byte) error
	GetAssocWeightRepairMark(ctx context.Context, ws [8]byte) (uint8, error)
	GetEvolveRepairMark(ctx context.Context, ws [8]byte) (uint8, error)
	GetSupersedesRestoreMark(ctx context.Context, ws [8]byte) (uint8, error)
	RepairEvolveEntityCarry(ctx context.Context, ws [8]byte, succID ULID, entityNames []string, rels []RelationshipRecord, digestFlag uint16) (bool, error)
	RepairLegacyFullWeightAssocKeys(ctx context.Context, wsPrefix [8]byte) (int, error)
	RestoreArchivedSupersedes(ctx context.Context, ws [8]byte, src, dst ULID) (outcome SupersedesRestoreOutcome, holders []ULID, err error)
	SetAssocWeightRepairMark(ctx context.Context, ws [8]byte, version uint8) error
	SetEvolveRepairMarkIfUnchanged(ctx context.Context, ws [8]byte, version uint8, expected VaultRepairGuard) (bool, error)
	SetSupersedesRestoreMark(ctx context.Context, ws [8]byte, version uint8) error
	VaultRepairGuard(ws [8]byte) (VaultRepairGuard, error)
}

func (ps *PebbleStore) OpenScan(ctx context.Context, ws [8]byte) (MemoryScan, error) {
	return ps.NewEngramScan(ctx, ws)
}

func (ps *PebbleStore) OpenPending(ctx context.Context, r PendingRange) PendingIterator {
	return ps.ScanPending(ctx, r)
}

func (ps *PebbleStore) ReadSnapshot(ctx context.Context, ws [8]byte) (context.Context, io.Closer, error) {
	ctx, snap := ps.NewSnapshotContext(ctx)
	return ctx, snap, nil
}

func (ps *PebbleStore) FeedbackStore() FeedbackStore { return ps.ScoringStore() }
func (ps *PebbleStore) HistoryStore() HistoryStore   { return ps.ProvenanceStore() }
func (ps *PebbleStore) Metrics() *Metrics            { return ps.PebbleMetrics() }
func (ps *PebbleStore) CreateEmptyVault(name string) (bool, error) {
	return ps.CreateVaultIfAbsent(name, nil)
}

func (ps *PebbleStore) ResetEmbeddings(ctx context.Context, ws [8]byte) (int64, error) {
	if err := ps.ClearHNSWForVault(ws); err != nil {
		return 0, err
	}
	n, err := ps.ClearEmbedFlagsForVault(ctx, ws)
	if err != nil {
		return n, err
	}
	return n, ps.SetEmbedModel(ws, "")
}
