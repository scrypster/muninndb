package types

import (
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oklog/ulid/v2"
)

func TestNewULIDWithTime_SameMillisecond(t *testing.T) {
	const count = 100_000
	at := time.Unix(1_700_000_000, 123_999_999)
	seen := make(map[ULID]int, count)
	for i := range count {
		id := NewULIDWithTime(at)
		if got := ulid.ULID(id).Time(); got != uint64(at.UnixMilli()) {
			t.Fatalf("ULID %s has timestamp %d, want %d", id, got, at.UnixMilli())
		}
		if prev, ok := seen[id]; ok {
			t.Fatalf("duplicate ULID at indices %d and %d: %s", prev, i, id)
		}
		seen[id] = i
	}
}

func TestCompareULIDs_AcrossMilliseconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		current := NewULID()
		if got := ulid.ULID(current).Time(); got != uint64(now.UnixMilli()) {
			t.Fatalf("current ULID has timestamp %d, want %d", got, now.UnixMilli())
		}
		before := NewULIDWithTime(now.Add(-time.Millisecond))
		after := NewULIDWithTime(now.Add(time.Millisecond))
		if CompareULIDs(before, current) != -1 || CompareULIDs(current, after) != -1 || CompareULIDs(after, before) != 1 {
			t.Fatalf("expected %s < %s < %s", before, current, after)
		}
	})
}

func TestULIDEncoding(t *testing.T) {
	const text = "01HGYY2BAE5P82007Z5W90KXPM"
	const stored = "[1,140,61,225,45,78,45,144,32,0,255,47,18,9,246,212]"
	var id ULID
	if err := json.Unmarshal([]byte(stored), &id); err != nil {
		t.Fatal(err)
	}
	if got := id.String(); got != text {
		t.Fatalf("stored ULID formatted as %q, want %q", got, text)
	}
	parsed, err := ParseULID(text)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != stored {
		t.Fatalf("ULID encoded as %s, want %s", data, stored)
	}
}

func TestParseULID_InvalidInputs(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  error
	}{
		{"", ulid.ErrDataSize},
		{"not-a-ulid", ulid.ErrDataSize},
		{"000000000000000000000000000", ulid.ErrDataSize},
		{"80000000000000000000000000", ulid.ErrOverflow},
	} {
		id, err := ParseULID(tc.input)
		if id != (ULID{}) || !errors.Is(err, tc.want) {
			t.Errorf("ParseULID(%q) = (%s, %v), want zero ID and %v", tc.input, id, err, tc.want)
		}
	}
}

func BenchmarkNewULID(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		NewULID()
	}
}
