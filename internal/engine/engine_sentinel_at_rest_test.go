package engine

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
)

// TestCreatedAtFloor_IsAboveERFZeroTimeSentinel pins a coupling that spans two
// packages and is invisible from either side alone.
//
// erf.decodeTimestamp maps erf.ZeroTimeSentinelNanos back to the zero time so
// IsZero() works on records written before #810. That mapping is ALIASED, not
// collision-free: the sentinel is a legal value inside UnixNano's defined range,
// so the instant 1754-08-30T22:43:41.128654848Z encodes to exactly those bits
// and is destroyed on read (see TestDecodeTimestamp_SentinelInstantAliases).
//
// The ONLY thing keeping that unreachable is this floor. Lowering it — the
// obvious change for a historical, genealogy or journal-import vault — makes the
// collision live and silently loses the stored instant with NO error. If you are
// here because this test failed, that is what you are about to ship.
func TestCreatedAtFloor_IsAboveERFZeroTimeSentinel(t *testing.T) {
	sentinelInstant := time.Unix(0, erf.ZeroTimeSentinelNanos)

	if !createdAtFloor.After(sentinelInstant) {
		t.Fatalf("createdAtFloor (%s) must be strictly after the ERF zero-time sentinel instant (%s): "+
			"a caller-supplied timestamp at or below it aliases the sentinel and is destroyed on read",
			createdAtFloor.UTC().Format(time.RFC3339Nano), sentinelInstant.UTC().Format(time.RFC3339Nano))
	}

	// The behavioural half: the validator must actually refuse that instant.
	if err := validateCreatedAt(sentinelInstant); err == nil {
		t.Fatalf("validateCreatedAt(%s) = nil; the ERF zero-time sentinel instant reached the encoder",
			sentinelInstant.UTC().Format(time.RFC3339Nano))
	}

	// And the floor must stay in step with the shared unset-timestamp year, which
	// every read-side guard tests against.
	if createdAtFloor.Year() != storage.MinPlausibleTimestampYear {
		t.Errorf("createdAtFloor.Year() = %d, want storage.MinPlausibleTimestampYear (%d): the write floor "+
			"and the read-side unset test must agree, or one of them is wrong about what data can exist",
			createdAtFloor.Year(), storage.MinPlausibleTimestampYear)
	}
}
