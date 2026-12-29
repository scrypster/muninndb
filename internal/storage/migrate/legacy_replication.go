package migrate

import (
	"encoding/binary"
	"encoding/json"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/prefix"
)

type legacyLogEntry struct {
	Seq         uint64
	Op          uint8
	Key         []byte
	Value       []byte
	TimestampNS int64
}

type legacyReceipt struct {
	EngramID  string `json:"engram_id"`
	CreatedAt int64  `json:"created_at"`
}

func IsLegacyReplicationLogEntry(key, val []byte) bool {
	if len(key) != 9 || key[0] != prefix.Idempotency {
		return false
	}
	seq := binary.BigEndian.Uint64(key[1:9])
	if seq == 0 {
		return false // Append starts at 1
	}
	var r legacyReceipt
	if err := json.Unmarshal(val, &r); err == nil && r.EngramID != "" {
		return false // an idempotency receipt — never ours to delete
	}
	var e legacyLogEntry
	if err := msgpack.Unmarshal(val, &e); err != nil {
		return false
	}
	return e.Seq == seq
}
