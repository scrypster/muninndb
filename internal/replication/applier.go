package replication

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/cockroachdb/pebble"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/migrate"
)

// applierSyncInterval is the number of entries applied between periodic fsyncs.
// Pebble's WAL handles crash-safety for individual writes (pebble.NoSync); this
// periodic sync bounds the amount of data that can be lost after a crash.
const applierSyncInterval = 100

// Applier applies incoming replication entries to a local Pebble database.
// Used by replicas to consume entries from the primary.
type Applier struct {
	db           *pebble.DB
	lastApplied  uint64
	appliedSince uint64 // entries since last explicit sync
	mu           sync.Mutex

	// lastSum is entrySum of the entry applied at lastApplied. hasSum is false
	// when the cursor did not get there by applying an entry under this code:
	// nothing applied yet, a cursor written by an older build, or a snapshot
	// rebase. See LastAppliedMark.
	lastSum uint32
	hasSum  bool

	halt            *HaltRecord
	snapshotPending bool
	// leading is set while this node holds the leader role (takeLead,
	// stepDown). No refusal is recorded while it is set. ledEpoch is the
	// highest epoch this process has led: a refusal from that term or an
	// earlier one is not recorded either (SetHalt), because it was answered
	// before this node led.
	leading  bool
	ledEpoch uint64

	// onCommitted / onReset let the local store keep its derived in-memory
	// state (the retired set, storage/retired.go) in step with what this
	// applier writes behind its back. onCommitted receives the repr of every
	// batch the applier commits; onReset is called when a snapshot has
	// replaced local state wholesale (ResetTo). Both nil unless wired.
	applyGuard       sync.Locker
	beginBatch       func([]byte) func()
	onCommitted      func(repr []byte)
	onAfterCommitted func(repr []byte)
	onReset          func()
}

func (a *Applier) SetBatchGuard(begin func([]byte) func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.beginBatch = begin
}

func (a *Applier) SetApplyGuard(guard sync.Locker) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applyGuard = guard
}

// SetCommitHooks installs the post-commit hooks (see the Applier fields).
// Must be called before the applier is shared across goroutines.
func (a *Applier) SetCommitHooks(onCommitted func(repr []byte), onReset func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onCommitted = onCommitted
	a.onReset = onReset
}

func (a *Applier) SetPostCommitHook(onAfterCommitted func(repr []byte)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onAfterCommitted = onAfterCommitted
}

// NewApplier creates a new Applier for a Pebble database.
// It loads lastApplied from Pebble so a restarted replica resumes from where it left off.
func NewApplier(db *pebble.DB) *Applier {
	a := &Applier{db: db}
	if _, err := snapshotState(db); err != nil {
		a.snapshotPending = true
		return a
	}
	val, closer, err := db.Get(lastAppliedKey())
	if err == nil {
		defer closer.Close()
		if len(val) != 8 && len(val) != 12 {
			a.halt = &HaltRecord{placeholder: true, Why: fmt.Sprintf("invalid last_applied length %d, expected 8 or 12 bytes", len(val))}
			return a
		}
		a.lastApplied = binary.BigEndian.Uint64(val)
		if len(val) == 12 {
			a.lastSum, a.hasSum = binary.BigEndian.Uint32(val[8:]), true
		}
	} else if !errors.Is(err, pebble.ErrNotFound) {
		a.halt = &HaltRecord{placeholder: true, Why: fmt.Sprintf("cannot read last_applied: %v", err)}
		return a
	}
	a.halt = loadHalt(db.Get)
	return a
}

// Apply applies a single replication entry to the local database.
// Thread-safe. Skips entries with seq <= lastApplied (idempotent).
//
// All WALOp types are handled:
//   - OpSet, OpDelete, OpBatch: standard data writes
//   - OpCognitive: Hebbian/Decay/Confidence state updates (applied as key-value writes)
//   - OpIndex: FTS/HNSW index updates (applied as key-value writes)
//   - OpMeta: cluster metadata (applied as key-value writes)
//
// The Op field is metadata for filtering/routing; all operations persist to Pebble
// as key-value writes with identical semantics.
func (a *Applier) Apply(entry ReplicationEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snapshotPending {
		return errIncompleteSnapshot
	}
	if a.halt != nil && a.halt.Position != positionFailedApply {
		return ErrApplierHalted
	}
	if entry.Seq <= a.lastApplied {
		return nil
	}
	sum := entrySum(entry)
	if a.halt != nil {
		failed := a.halt.Failed
		if failed.Seq != entry.Seq || failed.Sum != sum {
			return failed.err()
		}
	}
	err := a.applyEntry(entry, sum)
	if err != nil && a.lastApplied < entry.Seq {
		failed := &FailedEntry{Seq: entry.Seq, Sum: sum, Why: err.Error()}
		haltErr := a.storeHaltLocked(HaltRecord{Position: positionFailedApply, LastApplied: a.lastApplied, Failed: failed})
		return errors.Join(err, haltErr)
	}
	return err
}

func (a *Applier) applyEntry(entry ReplicationEntry, sum uint32) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("applier panic: %v", r)
		}
	}()
	batch, err := a.prepareEntry(entry)
	if err != nil {
		return fmt.Errorf("prepare replication sequence %d: %w", entry.Seq, err)
	}
	defer batch.Close()
	if err := batch.Set(lastAppliedKey(), appliedMark(entry.Seq, sum), nil); err != nil {
		return err
	}
	if a.halt != nil {
		if err := batch.Delete(replHaltKey(), nil); err != nil {
			return err
		}
	}

	if a.beginBatch != nil {
		if release := a.beginBatch(batch.Repr()); release != nil {
			defer release()
		}
	}
	var repr []byte
	func() {
		if a.applyGuard != nil {
			a.applyGuard.Lock()
			defer a.applyGuard.Unlock()
		}
		// Use NoSync per entry — Pebble's WAL provides crash-safety without an fsync
		// on every write. Syncing every entry would serialize on disk I/O, making
		// replication throughput proportional to fsync latency (~1 IOPS per entry).
		err = batch.Commit(pebble.NoSync)
		if err == nil {
			a.lastApplied, a.lastSum, a.hasSum = entry.Seq, sum, true
			a.halt = nil
			a.appliedSince++
		}
		repr = batch.Repr()
		if a.onCommitted != nil {
			a.onCommitted(repr)
		}
	}()
	if a.onAfterCommitted != nil {
		a.onAfterCommitted(repr)
	}
	if err != nil {
		return err
	}

	// Periodic batch-level sync: issue one fsync every applierSyncInterval entries.
	// This bounds the crash-recovery window to at most applierSyncInterval entries
	// without paying fsync cost on every individual entry.
	if a.appliedSince >= applierSyncInterval {
		if err := a.db.LogData(nil, pebble.Sync); err != nil {
			return err
		}
		a.appliedSince = 0
	}

	return nil
}

func (a *Applier) prepareEntry(entry ReplicationEntry) (*pebble.Batch, error) {
	if entry.Op == OpBatch {
		return a.prepareBatch(entry.Value)
	}
	kind := pebble.InternalKeyKindSet
	if entry.Op == OpDelete {
		kind = pebble.InternalKeyKindDelete
	}
	var b *pebble.Batch
	if keys.IsLegacyRelationshipKey(entry.Key) {
		b = a.db.NewIndexedBatch()
	} else {
		b = a.db.NewBatch()
	}
	if err := appendOperation(b, kind, entry.Key, entry.Value); err != nil {
		b.Close()
		return nil, err
	}
	return b, nil
}

func (a *Applier) prepareBatch(repr []byte) (*pebble.Batch, error) {
	var source pebble.Batch
	if err := source.SetRepr(repr); err != nil {
		return nil, err
	}
	reader := source.Reader()
	for {
		kind, key, _, ok, err := reader.Next()
		if err != nil {
			return nil, err
		}
		if !ok {
			b := a.db.NewBatch()
			if err := b.Apply(&source, nil); err != nil {
				b.Close()
				return nil, err
			}
			if err := storage.ExpandSpacePublication(a.db, b); err != nil {
				b.Close()
				return nil, err
			}
			return b, nil
		}
		legacy, err := legacyRelationshipOperation(kind, key)
		if err != nil {
			return nil, err
		}
		if legacy {
			break
		}
	}
	b := a.db.NewIndexedBatch()
	reader = source.Reader()
	for {
		kind, key, value, ok, err := reader.Next()
		if err != nil {
			b.Close()
			return nil, err
		}
		if !ok {
			return b, nil
		}
		if err := appendOperation(b, kind, key, value); err != nil {
			b.Close()
			return nil, err
		}
	}
}

func legacyRelationshipOperation(kind pebble.InternalKeyKind, key []byte) (bool, error) {
	if len(key) == 0 || key[0] != prefix.Relationship || kind == pebble.InternalKeyKindLogData || kind == pebble.InternalKeyKindRangeDelete {
		return false, nil
	}
	if _, _, ok := keys.RelationshipEndpoints(key); !ok {
		return false, fmt.Errorf("unknown relationship key length %d at %x", len(key), key)
	}
	return keys.IsLegacyRelationshipKey(key), nil
}

func appendOperation(b *pebble.Batch, kind pebble.InternalKeyKind, key, value []byte) error {
	legacy, err := legacyRelationshipOperation(kind, key)
	if err != nil {
		return err
	}
	if legacy {
		return migrate.ApplyLegacyRelationship(b, kind, key, value)
	}
	switch kind {
	case pebble.InternalKeyKindSet:
		return b.Set(key, value, nil)
	case pebble.InternalKeyKindDelete:
		return b.Delete(key, nil)
	case pebble.InternalKeyKindRangeDelete:
		return b.DeleteRange(key, value, nil)
	case pebble.InternalKeyKindMerge:
		return b.Merge(key, value, nil)
	case pebble.InternalKeyKindSingleDelete:
		return b.SingleDelete(key, nil)
	case pebble.InternalKeyKindLogData:
		return b.LogData(key, nil)
	default:
		return fmt.Errorf("unsupported operation %s in legacy relationship batch", kind)
	}
}

// LastApplied returns the sequence number of the most recently applied entry.
// Thread-safe.
func (a *Applier) LastApplied() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastApplied
}

// appliedMark is the stored value of the apply cursor: the sequence number,
// then the checksum of the entry applied at it. One value under one key, so
// the two cannot disagree. A build from before the checksum reads the first
// eight bytes and writes eight back, which drops the checksum rather than
// leaving a stale one beside a newer sequence number.
func appliedMark(seq uint64, sum uint32) []byte {
	buf := make([]byte, 12)
	binary.BigEndian.PutUint64(buf[0:8], seq)
	binary.BigEndian.PutUint32(buf[8:12], sum)
	return buf
}

// LastAppliedMark returns the apply cursor together with the checksum of the
// entry applied at it. ok is false when there is no such checksum (see hasSum)
// and the cursor is then all that is known. Thread-safe.
func (a *Applier) LastAppliedMark() (seq uint64, sum uint32, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastApplied, a.lastSum, a.hasSum
}

// HoldCursor calls fn with the current apply cursor while no entry can be
// applied: Apply waits until fn returns. A promotion uses it to read the cursor
// and take the leader role as one step (ClusterCoordinator.handlePromotion), so
// an entry still arriving from the previous leader is either counted in the
// value fn sees or applied only after the role has changed, never in between.
//
// fn must not call back into the Applier.
func (a *Applier) HoldCursor(fn func(lastApplied uint64)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(a.lastApplied)
}

type snapshotPosition struct {
	seq   uint64
	epoch []byte
	join  *snapshotJoin
}

func (a *Applier) ResetTo(seq uint64) error {
	return a.storeSnapshotPosition(&snapshotPosition{seq: seq})
}

func (a *Applier) storeSnapshotPosition(position *snapshotPosition) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.leading {
		return errors.New("snapshot: cannot replace the leader's store")
	}
	batch := a.db.NewBatch()
	defer batch.Close()
	var seq uint64
	var marker []byte
	if position != nil {
		seq = position.seq
		marker = binary.BigEndian.AppendUint64(nil, seq)
		if err := batch.Set(lastAppliedKey(), marker, nil); err != nil {
			return err
		}
	} else {
		if _, err := compatibleSchemaVersion(a.db); err != nil {
			return err
		}
		if err := batch.Set(schemaVersionKey(), binary.BigEndian.AppendUint64(nil, CurrentSchemaVersion), nil); err != nil {
			return err
		}
		if err := batch.Delete(lastAppliedKey(), nil); err != nil {
			return err
		}
	}
	if err := batch.Set(snapCompleteKey, marker, nil); err != nil {
		return err
	}
	if err := batch.Delete(replHaltKey(), nil); err != nil {
		return err
	}
	if a.applyGuard != nil {
		a.applyGuard.Lock()
	}
	commitErr := position.commit(batch)
	if a.applyGuard != nil {
		a.applyGuard.Unlock()
	}
	if commitErr != nil {
		return fmt.Errorf("applier: persist snapshot position %d: %w", seq, commitErr)
	}
	a.snapshotPending = position == nil
	a.lastApplied, a.lastSum, a.hasSum = seq, 0, false
	a.appliedSince = 0
	a.halt = nil
	if a.onReset != nil {
		a.onReset()
	}
	return nil
}

func (p *snapshotPosition) commit(batch *pebble.Batch) error {
	if p != nil && p.join != nil {
		return p.join.store.AdoptForSnapshot(batch, p.join.expected, p.join.leader)
	}
	if p != nil && p.epoch != nil {
		if err := batch.Set(clusterEpochKey(), p.epoch, nil); err != nil {
			return err
		}
	}
	return batch.Commit(pebble.Sync)
}

// IsLagging returns true if the replica's lastApplied is more than maxLag
// entries behind the primary's currentSeq. Used to enforce BoundedStaleness mode.
func (a *Applier) IsLagging(primarySeq uint64, maxLag uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.lastApplied >= primarySeq {
		return false
	}

	lag := primarySeq - a.lastApplied
	return lag > maxLag
}
