package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// encodeAssocValue serializes association metadata into the 26-byte value
// stored under 0x03/0x04 Pebble keys.
// Layout: relType(2) | confidence(4) | createdAt(8) | lastActivated(4) | peakWeight(4) | coActivationCount(4) = 26 bytes
// Old readers that only consume 18 or 22 bytes continue to work; new fields are at the tail.
func encodeAssocValue(relType RelType, confidence float32, createdAt time.Time, lastActivated int32, peakWeight float32, coActivationCount uint32) [26]byte {
	var val [26]byte
	binary.BigEndian.PutUint16(val[0:2], uint16(relType))
	binary.BigEndian.PutUint32(val[2:6], math.Float32bits(confidence))
	var nanos int64
	if !createdAt.IsZero() {
		nanos = createdAt.UnixNano()
	}
	binary.BigEndian.PutUint64(val[6:14], uint64(nanos))
	binary.BigEndian.PutUint32(val[14:18], uint32(lastActivated))
	binary.BigEndian.PutUint32(val[18:22], math.Float32bits(peakWeight))
	binary.BigEndian.PutUint32(val[22:26], coActivationCount)
	return val
}

// decodeAssocValue decodes an 18-byte (legacy), 22-byte, 26-byte, or 30-byte association value.
// Returns peakWeight=0 for legacy 18-byte values, coActivationCount=0 for pre-26-byte values.
// Returns restoredAt=0 for pre-30-byte values (never restored).
// All-zero 18-byte values treated as pre-fix legacy: confidence=1.0, rest zero.
func decodeAssocValue(val []byte) (relType RelType, confidence float32, createdAt time.Time, lastActivated int32, peakWeight float32, coActivationCount uint32, restoredAt int32) {
	if len(val) < 18 {
		return 0, 1.0, time.Time{}, 0, 0, 0, 0
	}
	// All-zero 18-byte values are pre-fix legacy (old encoder wrote blank values).
	// 22-byte and 26-byte values are from newer encoders and always carry real metadata.
	if len(val) == 18 {
		allZero := true
		for _, b := range val {
			if b != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			return 0, 1.0, time.Time{}, 0, 0, 0, 0
		}
	}
	relType = RelType(binary.BigEndian.Uint16(val[0:2]))
	confidence = math.Float32frombits(binary.BigEndian.Uint32(val[2:6]))
	nanos := int64(binary.BigEndian.Uint64(val[6:14]))
	if nanos != 0 {
		createdAt = time.Unix(0, nanos)
	}
	lastActivated = int32(binary.BigEndian.Uint32(val[14:18]))
	if len(val) >= 22 {
		peakWeight = math.Float32frombits(binary.BigEndian.Uint32(val[18:22]))
	}
	if len(val) >= 26 {
		coActivationCount = binary.BigEndian.Uint32(val[22:26])
	}
	if len(val) >= 30 {
		restoredAt = int32(binary.BigEndian.Uint32(val[26:30]))
	}
	return
}

// AssocBatchSkipError reports that UpdateAssocWeightBatch committed every
// update whose existing metadata it could read, and SKIPPED the ones it could
// not, the ones with a dead endpoint, and the ones whose move would land on a
// key another relation holds (STO-15, see CollisionSkips). It is returned
// alongside a successful commit — the batch that landed is
// durable — so a caller must treat it as "partially applied", not "failed".
//
// Skipped holds indices into the updates slice passed to the call, ascending.
// The Hebbian worker uses them to suppress the OnWeightUpdate callbacks for
// transitions that were never persisted; the in-tree adapters build their
// storage.AssocWeightUpdate slice positionally, so the indices carry across.
type AssocBatchSkipError struct {
	Skipped []int
	Errs    []error
	Applied int
}

// SkippedUpdates returns the indices of the updates that were not applied.
// Declared as a method so callers in packages that must not import storage can
// reach it through a one-method interface.
func (e *AssocBatchSkipError) SkippedUpdates() []int { return e.Skipped }

func (e *AssocBatchSkipError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "update assoc weight batch: %d of %d update(s) skipped, %d applied",
		len(e.Skipped), len(e.Skipped)+e.Applied, e.Applied)
	// Skipped and Errs are appended in lockstep by UpdateAssocWeightBatch, so
	// they are the same length. The guard is for a hand-constructed value (a
	// test double, a future caller): formatting an error must never panic.
	for i, err := range e.Errs {
		if i > 0 {
			b.WriteString(";")
		}
		if i < len(e.Skipped) {
			fmt.Fprintf(&b, " [%d] %v", e.Skipped[i], err)
		} else {
			fmt.Fprintf(&b, " [?] %v", err)
		}
	}
	return b.String()
}

// Unwrap exposes the per-pair causes so errors.Is reaches the underlying
// Pebble failure.
func (e *AssocBatchSkipError) Unwrap() []error { return e.Errs }

// CollisionSkips returns the indices of the updates skipped because the key
// the edge would move to holds another relation (ErrAssocRelTypeCollision,
// STO-15). Such an edge keeps the weight it has: the skip is the guard doing
// its job, not a fault, and a caller that counts faults leaves these out.
// Declared as a method for the same reason as SkippedUpdates.
func (e *AssocBatchSkipError) CollisionSkips() []int {
	var out []int
	for i, err := range e.Errs {
		if i < len(e.Skipped) && errors.Is(err, ErrAssocRelTypeCollision) {
			out = append(out, e.Skipped[i])
		}
	}
	return out
}

// ContradictionRecord is one deduplicated contradiction between engrams A and
// B, in canonical (A < B) order.
//
// DetectedAt is when the detector flagged the pair; it is the zero time for
// legacy markers written before the timestamp existed, and callers must render
// that as "unknown" rather than as an instant.
//
// DeclaredAt is when an explicit "contradicts" association between the two was
// written. It is zero when the pair was found by the detector without an
// explicit link.
type ContradictionRecord struct {
	A          ULID
	B          ULID
	DetectedAt time.Time
	DeclaredAt time.Time
}

// DeclaredContradictionScan is the result of looking for explicit "contradicts"
// associations. Complete reports whether the whole association keyspace was
// examined: when it is false the caller MUST NOT claim there are no pending
// contradictions, only that none were found in what it scanned.
type DeclaredContradictionScan struct {
	Records  []ContradictionRecord
	Scanned  int
	Complete bool
}

// DefaultDeclaredContradictionScanCap bounds the forward-association scan that
// finds declared-but-undetected contradictions. Association values carry the
// relation type, so there is no prefix that isolates "contradicts" edges — the
// scan is O(edges) and has to be capped. The cap is generous because the scan
// is value-decode-only (no point lookups, no engram reads) and this surface is
// a deliberate, low-frequency call, not part of recall.
const DefaultDeclaredContradictionScanCap = 500_000
