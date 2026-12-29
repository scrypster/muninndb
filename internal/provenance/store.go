package provenance

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync/atomic"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

// globalProvenanceSeq is a process-wide monotonic counter used as a tiebreaker
// suffix in ProvenanceSuffixKey. This ensures uniqueness even when two goroutines
// call Append for the same engram within the same nanosecond (which is common on
// Darwin where time.Now() has only microsecond resolution).
var globalProvenanceSeq atomic.Uint32

// Store is the Pebble-backed provenance log.
type Store struct {
	db *pebble.DB
}

// NewStore creates a new provenance Store backed by a Pebble database.
func NewStore(db *pebble.DB) *Store {
	return &Store{
		db: db,
	}
}

// Append adds a new provenance entry under a unique per-entry key.
// The key encodes: prefix | engram_id | timestamp_ns | global_seq.
// No read is required — this is a single O(1) Pebble Set, safe for concurrent
// goroutines appending to the same or different engram IDs simultaneously.
func (s *Store) Append(ctx context.Context, ws [8]byte, id [16]byte, entry ProvenanceEntry) error {
	return appendEntry(s.db, ws, id, entry, pebble.Sync)
}

func AppendToBatch(batch *pebble.Batch, ws [8]byte, id [16]byte, entry ProvenanceEntry) error {
	return appendEntry(batch, ws, id, entry, nil)
}

func appendEntry(writer pebble.Writer, ws [8]byte, id [16]byte, entry ProvenanceEntry, opts *pebble.WriteOptions) error {
	ts := uint64(entry.Timestamp.UnixNano())
	seq := globalProvenanceSeq.Add(1)
	key := keys.ProvenanceSuffixKey(ws, id, ts, seq)

	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return writer.Set(key, data, opts)
}

// originOperations are the operations that bring an engram into being: a
// first write, and the new version an evolve writes under a new id. The list is
// closed on purpose. An operation it does not name is never taken for an
// engram's origin, so a kind of update added later cannot be mistaken for one;
// the cost of forgetting to add a new creating operation here is an origin
// reported as unknown, not a wrong one. (The feedback label reader in the
// engine keeps the same two names.)
var originOperations = map[string]struct{}{
	"create": {},
	"evolve": {},
}

// IsOriginOperation reports whether op records the write that brought an
// engram into being, as opposed to anything done to it afterwards.
func IsOriginOperation(op string) bool {
	_, ok := originOperations[op]
	return ok
}

// Origin returns the entry that brought the engram into being: the earliest
// entry whose operation is a creating one (IsOriginOperation). ok is false when
// there is no such entry (no provenance at all, or only later changes, as for a
// record older than its audit trail); nothing is then known about where the
// engram came from.
//
// Entries are keyed by timestamp and the creating entry is stamped with the
// engram's CreatedAt, so it is normally the first key and the scan stops
// there: one read, however often the engram has been touched since. A corrupt
// entry is skipped, as in Get.
func (s *Store) Origin(ctx context.Context, ws [8]byte, id [16]byte) (ProvenanceEntry, bool, error) {
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: keys.ProvenanceKey(ws, id),
		UpperBound: keys.ProvenanceKeyUpperBound(ws, id),
	})
	if err != nil {
		return ProvenanceEntry{}, false, err
	}
	defer iter.Close()

	for iter.First(); iter.Valid(); iter.Next() {
		if err := ctx.Err(); err != nil {
			return ProvenanceEntry{}, false, err
		}
		var e ProvenanceEntry
		if err := json.Unmarshal(iter.Value(), &e); err != nil {
			slog.Warn("provenance: skipping corrupt entry", "err", err)
			continue
		}
		if IsOriginOperation(e.Operation) {
			return e, true, nil
		}
	}
	if err := iter.Error(); err != nil {
		return ProvenanceEntry{}, false, err
	}
	return ProvenanceEntry{}, false, nil
}

// Get returns all provenance entries for an engram via a prefix-range scan,
// in chronological order (guaranteed by BigEndian timestamp in the key).
// Returns an empty slice (not error) if no entries exist.
func (s *Store) Get(ctx context.Context, ws [8]byte, id [16]byte) ([]ProvenanceEntry, error) {
	lower := keys.ProvenanceKey(ws, id)
	upper := keys.ProvenanceKeyUpperBound(ws, id)

	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper, // nil means unbounded; handled by ProvenanceKeyUpperBound
	})
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	entries := make([]ProvenanceEntry, 0)
	for iter.First(); iter.Valid(); iter.Next() {
		var e ProvenanceEntry
		if err := json.Unmarshal(iter.Value(), &e); err != nil {
			slog.Warn("provenance: skipping corrupt entry", "err", err)
			continue
		}
		entries = append(entries, e)
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	return entries, nil
}
