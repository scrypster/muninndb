package migrate

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/prefix"
)

func legacyEntryKey(seq uint64) []byte {
	k := make([]byte, 9)
	k[0] = prefix.Idempotency
	binary.BigEndian.PutUint64(k[1:], seq)
	return k
}

func legacyEntryValue(t *testing.T, seq uint64) []byte {
	t.Helper()
	v, err := msgpack.Marshal(&legacyLogEntry{
		Seq:         seq,
		Op:          3,
		Value:       bytes.Repeat([]byte("x"), 64),
		TimestampNS: 1,
	})
	if err != nil {
		t.Fatalf("marshal entry: %v", err)
	}
	return v
}

func receiptValue(t *testing.T, id string) []byte {
	t.Helper()
	v, err := json.Marshal(legacyReceipt{EngramID: id, CreatedAt: 1})
	if err != nil {
		t.Fatalf("marshal receipt: %v", err)
	}
	return v
}

func TestIsLegacyReplicationLogEntry_RefusesEverythingItCannotProve(t *testing.T) {
	entryVal := legacyEntryValue(t, 42)
	cases := []struct {
		name string
		key  []byte
		val  []byte
		want bool
	}{
		{"real legacy entry", legacyEntryKey(42), entryVal, true},
		{"entry value under the WRONG sequence", legacyEntryKey(43), entryVal, false},
		{"idempotency receipt", legacyEntryKey(42), receiptValue(t, "engram-01"), false},
		{"receipt with empty engram id", legacyEntryKey(42), receiptValue(t, ""), false},
		{"seq zero", legacyEntryKey(0), legacyEntryValue(t, 0), false},
		{"legacy seq counter (0xFF*8)", legacyEntryKey(^uint64(0)), []byte{0, 0, 0, 0, 0, 0, 0, 9}, false},
		{"legacy last_applied (10 bytes)", append([]byte{prefix.Idempotency, 2}, "last_app"...), []byte("x"), false},
		{"wrong prefix byte", append([]byte{prefix.Embedding}, legacyEntryKey(42)[1:]...), entryVal, false},
		{"garbage value", legacyEntryKey(42), []byte{0xC1, 0xC1, 0xC1}, false},
		{"empty value", legacyEntryKey(42), nil, false},
	}
	for _, tc := range cases {
		if got := IsLegacyReplicationLogEntry(tc.key, tc.val); got != tc.want {
			t.Errorf("%s: IsLegacyReplicationLogEntry = %v; want %v", tc.name, got, tc.want)
		}
	}
}
