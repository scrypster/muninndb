package storage

import (
	"context"
	"time"

	"github.com/scrypster/muninndb/internal/provenance"
)

// AssocWeightUpdate represents a single association weight update for batching.
type AssocWeightUpdate struct {
	WS         [8]byte
	Src        ULID
	Dst        ULID
	Weight     float32
	CountDelta uint32 // Hebbian co-activation increment to add to CoActivationCount
	// LastActivatedAt is the Unix-seconds stamp to record as this edge's
	// lastActivated. ZERO = time.Now(), which is the pre-#779 behaviour and
	// therefore what every production caller gets unless it says otherwise.
	//
	// It exists because the co-activation event ALREADY carries its own time
	// (cognitive.CoActivationEvent.At) and that time was being dropped: an
	// event that sat in the Hebbian worker's channel for seconds was stamped
	// late, and — decisively — an OFFLINE REPLAY of historical co-activations
	// would stamp 90 days of learning as "just now", erasing every interleaved
	// decay pass and fabricating a "no forgetting ever" graph that never
	// existed. Association decay is a pure function of now - lastActivated
	// (COG-27), so this field is what makes replayed forgetting possible.
	LastActivatedAt int32
}

// OrdinalEntry is a (childID, ordinal) pair returned by ListChildOrdinals.
type OrdinalEntry struct {
	ChildID ULID
	Ordinal int32
}

// StoreBatch is a write-only handle for atomic multi-write operations.
// Callers must call Commit or Discard exactly once.
type StoreBatch interface {
	// WriteEngram queues an engram write into the batch. Its provenance entry
	// records Operation "create" — use WriteEngramOp when the batch is not
	// creating a brand-new engram (e.g. Evolve's successor).
	WriteEngram(ctx context.Context, wsPrefix [8]byte, eng *Engram) error
	// WriteEngramOp queues an engram write into the batch exactly like
	// WriteEngram, except the provenance entry records operation as the
	// originating verb (e.g. "evolve") instead of the hardcoded "create".
	WriteEngramOp(ctx context.Context, wsPrefix [8]byte, eng *Engram, operation string) error
	// WriteEngramOpDetails is WriteEngramOp with an optional operation-specific
	// details payload (predecessor, reason, effective_at) attached to the
	// provenance entry. nil details behaves exactly like WriteEngramOp.
	WriteEngramOpDetails(ctx context.Context, wsPrefix [8]byte, eng *Engram, operation string, details *provenance.Details) error
	// WriteAssociation queues association forward (0x03), reverse (0x04) keys into the batch.
	WriteAssociation(ctx context.Context, wsPrefix [8]byte, src, dst ULID, assoc *Association) error
	// WriteOrdinal queues the ordinal key for (parentID, childID) into the batch.
	WriteOrdinal(ctx context.Context, wsPrefix [8]byte, parentID, childID ULID, ordinal int32) error
	// UpdateEngramState queues a state update for an existing engram into the batch.
	// Reads the current engram from the underlying store, sets its state, and queues
	// updated 0x01 and 0x02 key writes.
	UpdateEngramState(ctx context.Context, ws [8]byte, id ULID, newState LifecycleState) error
	// SupersedeEngram queues a soft-delete PLUS a ValidUntil stamp for an
	// existing engram in one re-encode (the evolve write path, COG-19:
	// invalidation is a stamp, never a delete. The soft-delete hides the
	// predecessor from the present; the stamp records when it stopped being
	// true). An already-closed ValidUntil is preserved (evolving an
	// already-expired fact must not destroy the earlier window end).
	SupersedeEngram(ctx context.Context, ws [8]byte, id ULID, validUntil time.Time) error
	// StampValidUntil queues a ValidUntil stamp — and ONLY that — for an
	// existing engram: the batch form of PebbleStore.StampValidUntil, which is
	// how a supersedes link retires its target (state stays active, UpdatedAt
	// is not moved). With onlyIfOpen an already-closed window is left as it is.
	// It lets a writer commit an engram, its supersedes edge and the target's
	// retirement as one atomic batch — the inline-supersedes write path
	// (COG-38).
	StampValidUntil(ctx context.Context, ws [8]byte, id ULID, until time.Time, onlyIfOpen bool) error
	// WriteEntityEngramLink queues the 0x20 forward and 0x23 reverse entity-link
	// keys into the batch. Like PebbleStore.WriteEntityEngramLink, it does not
	// touch the 0x1F entity record — callers that need the record created must
	// use UpsertEntityRecord separately, and callers carrying links to an
	// existing record must fund the mention-count ledger post-commit via
	// IncrementEntityMentionCount (one increment per link created, matching
	// DeleteEngram's one decrement per link destroyed).
	WriteEntityEngramLink(ctx context.Context, ws [8]byte, engramID ULID, entityName string) error
	// WriteRelationshipRecord queues the 0x21 relationship record and both 0x26
	// relationship-entity index keys into the batch. Same encoding as
	// PebbleStore.UpsertRelationshipRecord.
	WriteRelationshipRecord(ctx context.Context, ws [8]byte, engramID ULID, record RelationshipRecord) error
	// RepointUpsertKey queues a 0x2E upsert-key forward-index re-point into the
	// batch — the durable upsert pointer (keyed by sha256(idempotent_id)) is
	// moved to the given engram ID. Used by Engine.evolveAtInternal so a
	// content-change evolve re-points the upsert key IN THE SAME atomic batch
	// as the successor write + predecessor supersede (#556: the re-point must
	// be crash-atomic with the evolve, never a separate commit).
	RepointUpsertKey(ws [8]byte, keyHash [32]byte, id ULID)
	// Commit atomically commits all queued writes.
	Commit() error
	// Discard releases the batch without writing anything.
	// Safe to call after Commit (idempotent).
	Discard()
}

// EngineStore is the storage interface for the MuninnDB engine.
// Implemented by the Pebble-backed store. All operations are vault-scoped
// via the vault prefix in the key construction.
type EngineStore interface {
	// NewBatch returns a StoreBatch for atomic multi-engram writes.
	// The caller must call Commit or Discard exactly once on the returned batch.
	NewBatch() StoreBatch
	// WriteEngram atomically writes the full engram record (0x01 key) and
	// the metadata-only copy (0x02 key) in a single Pebble batch.
	// Also writes association forward/reverse keys (0x03/0x04) and secondary
	// index entries (0x0B/0x0C/0x0D) in the same batch.
	// Returns the assigned ULID.
	WriteEngram(ctx context.Context, wsPrefix [8]byte, eng *Engram) (ULID, error)

	// GetEngram reads a full engram record by ID from the 0x01 key prefix.
	GetEngram(ctx context.Context, wsPrefix [8]byte, id ULID) (*Engram, error)

	// GetEngrams batch-reads full engram records.
	GetEngrams(ctx context.Context, wsPrefix [8]byte, ids []ULID) ([]*Engram, error)

	// GetMetadata reads only the 100-byte fixed metadata from the 0x02 key prefix.
	GetMetadata(ctx context.Context, wsPrefix [8]byte, ids []ULID) ([]*EngramMeta, error)

	// UpdateMetadata writes only the metadata fields that changed (state, confidence,
	// relevance_bucket, access count, timestamps). Updates both 0x01 and 0x02 keys.
	UpdateMetadata(ctx context.Context, wsPrefix [8]byte, id ULID, meta *EngramMeta) error

	// TouchAccess bumps AccessCount (+1) and LastAccess (=now) under the
	// per-engram stripe lock, leaving every other field (State, Confidence,
	// Relevance, Stability) untouched. The single reinforcement primitive
	// (#682) — see PebbleStore.TouchAccess for the locking rationale.
	TouchAccess(ctx context.Context, wsPrefix [8]byte, id ULID) error

	// UpdateRelevance updates the relevance and stability of an engram.
	// Moves the relevance bucket key (0x10) from the old bucket to the new bucket,
	// and updates the metadata (0x01 and 0x02 keys) with the new values.
	UpdateRelevance(ctx context.Context, wsPrefix [8]byte, id ULID, relevance, stability float32) error

	// DeleteEngram performs a hard delete: removes 0x01, 0x02, and all association keys.
	DeleteEngram(ctx context.Context, wsPrefix [8]byte, id ULID) (*Engram, error)

	// SoftDelete sets state to StateSoftDeleted and FlagSoftDeleted in the record.
	SoftDelete(ctx context.Context, wsPrefix [8]byte, id ULID) error

	// WriteAssociation writes forward (0x03) and reverse (0x04) association keys.
	WriteAssociation(ctx context.Context, wsPrefix [8]byte, src, dst ULID, assoc *Association) error

	// GetAssociations returns forward associations for a set of source IDs,
	// weight-sorted descending, up to maxPerNode per source.
	GetAssociations(ctx context.Context, wsPrefix [8]byte, ids []ULID, maxPerNode int) (map[ULID][]Association, error)

	// GetReverseAssociations returns all associations that TARGET the given id,
	// by scanning the 0x04 reverse index. The returned Association.TargetID
	// is the SOURCE engram (the engram that points TO id). Results are capped
	// at maxPerNode entries.
	GetReverseAssociations(ctx context.Context, wsPrefix [8]byte, id ULID, maxPerNode int) ([]Association, error)

	// RecentActive returns up to topK engram IDs with the highest relevance
	// in the vault. Uses the 0x10 relevance bucket index for O(k) scanning.
	RecentActive(ctx context.Context, wsPrefix [8]byte, topK int) ([]ULID, error)

	// GetAssocWeight reads the weight of a forward association (0x03 key) for pair (a,b).
	// Returns 0.0 if no association exists.
	GetAssocWeight(ctx context.Context, wsPrefix [8]byte, a, b ULID) (float32, error)

	// UpdateAssocWeight writes/updates the 0x03 and 0x04 association keys for pair (a,b).
	// countDelta is added to the existing CoActivationCount (saturating at MaxUint32).
	UpdateAssocWeight(ctx context.Context, wsPrefix [8]byte, a, b ULID, weight float32, countDelta uint32) error

	// DecayAssocWeights applies the peak-anchored, elapsed-time decay ceiling
	// (COG-27) to every association under wsPrefix, clamping entries that fall
	// below minWeight to their dynamic floor. Returns count deleted.
	// halfLife is the wall-clock half-life of an unused edge; it must be > 0.
	// archiveThreshold > 0 enables moving strong floor-hit edges to the 0x25 archive namespace.
	DecayAssocWeights(ctx context.Context, wsPrefix [8]byte, halfLife time.Duration, minWeight float32, archiveThreshold float64) (int, error)

	// UpdateAssocWeightBatch updates multiple association weights in a single
	// Pebble batch. What it writes is atomic; what it applies may be a SUBSET.
	// A pair whose existing metadata cannot be read is skipped rather than
	// overwritten with fabricated defaults, and reported through an error that
	// also exposes SkippedUpdates() []int (indices into updates). Callers that
	// act on an update landing must consult it. An update whose move would land
	// on a key another relation holds is skipped too (STO-15), and listed again
	// by CollisionSkips() []int: that edge keeps its weight, which is not a fault.
	UpdateAssocWeightBatch(ctx context.Context, updates []AssocWeightUpdate) error

	// GetConfidence reads the confidence value from 0x02 metadata for an engram.
	GetConfidence(ctx context.Context, wsPrefix [8]byte, id ULID) (float32, error)

	// UpdateConfidence updates the confidence in 0x02 metadata (and 0x01 full engram).
	UpdateConfidence(ctx context.Context, wsPrefix [8]byte, id ULID, confidence float32) error

	// GetConceptAssociations returns up to maxN neighbor IDs for spreading activation.
	GetConceptAssociations(ctx context.Context, wsPrefix [8]byte, id ULID, maxN int) ([]ULID, error)

	// GetChildrenByParent returns IDs of all engrams that have an is_part_of
	// association pointing to parentID. Scans the 0x04 reverse index.
	GetChildrenByParent(ctx context.Context, wsPrefix [8]byte, parentID ULID) ([]ULID, error)

	// FlagContradiction writes the 0x0A contradiction key for pair (a,b).
	FlagContradiction(ctx context.Context, wsPrefix [8]byte, a, b ULID) (newlyFlagged bool, err error)

	// GetContradictions returns all contradiction pairs in the vault by scanning the 0x0A prefix.
	GetContradictions(ctx context.Context, wsPrefix [8]byte) ([][2]ULID, error)

	// ResolveContradiction deletes the contradiction marker(s) for the pair (a,b).
	// Both directions are removed (the pair is stored bidirectionally).
	ResolveContradiction(ctx context.Context, wsPrefix [8]byte, a, b ULID) error

	// ListByState returns up to limit engram IDs whose lifecycle state matches,
	// using the 0x0B state secondary index.
	ListByState(ctx context.Context, wsPrefix [8]byte, state LifecycleState, limit int) ([]ULID, error)

	// ListByStateFrom is the cursor-based variant of ListByState.
	// afterID is the exclusive starting cursor — pass a zero ULID to start from the beginning.
	// Returns at most limit IDs strictly after afterID in index order.
	ListByStateFrom(ctx context.Context, wsPrefix [8]byte, state LifecycleState, afterID ULID, limit int) ([]ULID, error)

	// VaultPrefix computes the 8-byte SipHash prefix for a vault name.
	VaultPrefix(vault string) [8]byte

	// DiskSize returns the total on-disk size of all database files in bytes.
	DiskSize() int64

	// WriteVaultName persists the human-readable vault name so ListVaultNames
	// can return it. Safe to call on every write (idempotent, cheap).
	WriteVaultName(wsPrefix [8]byte, name string) error

	// ResolveVaultPrefix returns the actual workspace prefix for a vault name,
	// using the stored forward index if available, otherwise computing SipHash.
	ResolveVaultPrefix(name string) [8]byte

	// ListVaultNames returns all vault names that have been persisted.
	ListVaultNames() ([]string, error)

	// EngramsByCreatedSince returns engrams created at or after since, ordered
	// by creation time (ascending), with offset/limit for pagination.
	EngramsByCreatedSince(ctx context.Context, wsPrefix [8]byte, since time.Time, offset, limit int) ([]*Engram, error)

	// CountEngramsByDay returns the number of engrams created on each day
	// between since and until (inclusive). The returned map keys are dates in
	// "YYYY-MM-DD" format (UTC). Scans only 0x01 key headers without
	// deserializing values, so it is efficient for large ranges.
	CountEngramsByDay(ctx context.Context, wsPrefix [8]byte, since, until time.Time) (map[string]int64, error)

	// WriteOrdinal atomically writes the ordinal for childID within parentID.
	// Overwrites any existing value.
	WriteOrdinal(ctx context.Context, wsPrefix [8]byte, parentID, childID ULID, ordinal int32) error

	// ReadOrdinal reads the ordinal for (parentID, childID).
	// Returns found=false if the key does not exist.
	ReadOrdinal(ctx context.Context, wsPrefix [8]byte, parentID, childID ULID) (ordinal int32, found bool, err error)

	// DeleteOrdinal removes the ordinal key for (parentID, childID). No-op if absent.
	DeleteOrdinal(ctx context.Context, wsPrefix [8]byte, parentID, childID ULID) error

	// DeleteEngramOrdinal removes the ordinal key for (parentID, childID).
	// Called by the engram delete hook to clean up tree membership when a child
	// engram is deleted. No-op if the key does not exist.
	DeleteEngramOrdinal(ctx context.Context, wsPrefix [8]byte, parentID, childID ULID) error

	// ListChildOrdinals returns all (childID, ordinal) pairs for parentID,
	// sorted by ordinal ascending.
	ListChildOrdinals(ctx context.Context, wsPrefix [8]byte, parentID ULID) ([]OrdinalEntry, error)

	// UpsertEntityRecord stores or updates a vault's entity record (0x1F|ws|nameHash).
	UpsertEntityRecord(ctx context.Context, ws [8]byte, record EntityRecord, source string) error

	// GetEntityRecord reads a vault's entity record by canonical name. Returns
	// nil, nil if THIS vault has no such record — another vault holding one is
	// not visible here (#683).
	GetEntityRecord(ctx context.Context, ws [8]byte, name string) (*EntityRecord, error)

	// WriteEntityEngramLink writes a vault-scoped engram→entity link.
	WriteEntityEngramLink(ctx context.Context, ws [8]byte, engramID ULID, entityName string) error

	// RelinkEntityEngramLink atomically moves a vault-scoped engram link from fromEntity
	// to toEntity in a single Pebble batch, writing the new 0x20/0x23 keys for toEntity
	// and deleting the stale 0x20/0x23 keys for fromEntity. Eliminates the crash window
	// that exists when WriteEntityEngramLink and DeleteEntityEngramLink are called separately.
	RelinkEntityEngramLink(ctx context.Context, ws [8]byte, engramID ULID, fromEntity, toEntity string) error

	// ScanEntityEngrams scans the 0x23 reverse index for all vault-scoped (ws, engramID)
	// pairs that mention the given entity name. Calls fn for each pair until fn returns
	// a non-nil error or the index is exhausted.
	ScanEntityEngrams(ctx context.Context, entityName string, fn func(ws [8]byte, engramID ULID) error) error

	// ScanEngramEntities scans the 0x20 forward index for all entities mentioned
	// by the given engram in vault ws. Calls fn for each entity name.
	ScanEngramEntities(ctx context.Context, ws [8]byte, engramID ULID, fn func(entityName string) error) error

	// ScanVaultEntityNames scans the 0x20 forward index for all distinct entity names
	// in a vault. fn is called exactly once per unique name.
	ScanVaultEntityNames(ctx context.Context, ws [8]byte, fn func(name string) error) error

	// UpsertRelationshipRecord writes a vault-scoped relationship record.
	UpsertRelationshipRecord(ctx context.Context, ws [8]byte, engramID ULID, record RelationshipRecord) error

	// ScanEngramRelationships scans the 0x21 prefix for all entity relationship records
	// sourced from a specific engram. More efficient than ScanRelationships for single-engram
	// lookups because it uses the per-engram prefix (0x21|ws|engramID) rather than a full vault scan.
	ScanEngramRelationships(ctx context.Context, ws [8]byte, engramID ULID, fn func(record RelationshipRecord) error) error

	// ScanRelationships scans all vault-scoped relationship records at the 0x21 prefix.
	// Calls fn for each RelationshipRecord until fn returns a non-nil error or the scan is exhausted.
	// Use ScanEntityRelationships for per-entity queries — this method does a full vault scan.
	ScanRelationships(ctx context.Context, ws [8]byte, fn func(record RelationshipRecord) error) error

	// ScanEntityRelationships returns all relationship records where entityName appears
	// as fromEntity or toEntity, using the 0x26 relationship entity index.
	// O(engrams-referencing-entity) instead of O(all vault relationships).
	ScanEntityRelationships(ctx context.Context, ws [8]byte, entityName string, fn func(record RelationshipRecord) error) error

	// DeleteEntityEngramLink deletes the 0x20 forward key and 0x23 reverse key for a
	// specific (engram, entity) pair atomically. Used by MergeEntity to clean up stale links.
	DeleteEntityEngramLink(ctx context.Context, ws [8]byte, engramID ULID, entityName string) error

	// RelinkRelationshipEntity updates all 0x21 relationship records in vault ws where
	// oldName appears as fromEntity or toEntity, replacing it with newName and updating
	// both the 0x21 key (which encodes the entity hash) and the 0x26 index accordingly.
	// Called by MergeEntity after relinking engram-entity links.
	RelinkRelationshipEntity(ctx context.Context, ws [8]byte, oldName, newName string) error

	// IncrementEntityCoOccurrence increments the co-occurrence count for two entity names
	// within a vault. Uses the 0x24 index. Pair is stored in canonical (hashA <= hashB) order.
	IncrementEntityCoOccurrence(ctx context.Context, ws [8]byte, nameA, nameB string) error

	// ScanEntityClusters scans the 0x24 co-occurrence index for the given vault and calls
	// fn for each pair with count >= minCount.
	ScanEntityClusters(ctx context.Context, ws [8]byte, minCount int, fn func(nameA, nameB string, count int) error) error

	// WriteLastAccessEntry writes/updates the 0x22 LastAccess index entry.
	// prevMillis is the old LastAccess unix-millis (0 if first write).
	// newMillis is the new LastAccess unix-millis.
	WriteLastAccessEntry(ctx context.Context, ws [8]byte, id ULID, prevMillis, newMillis int64) error

	// ScanLastAccessDesc scans the 0x22 index in descending LastAccess order
	// (ascending byte scan due to inverted millis encoding).
	ScanLastAccessDesc(ctx context.Context, ws [8]byte, fn func(id ULID, lastAccessMillis int64) error) error

	// DeleteLastAccessEntry removes the 0x22 index entry for a deleted engram.
	DeleteLastAccessEntry(ctx context.Context, ws [8]byte, id ULID, lastAccessMillis int64) error

	// CheckIdempotency looks up an op_id receipt. Returns nil, nil if not found.
	CheckIdempotency(ctx context.Context, opID string) (*IdempotencyReceipt, error)

	// WriteIdempotency stores an idempotency receipt (op_id → engramID).
	WriteIdempotency(ctx context.Context, opID, engramID string) error

	// Close flushes all pending writes and closes the Pebble database.
	Close() error
}
