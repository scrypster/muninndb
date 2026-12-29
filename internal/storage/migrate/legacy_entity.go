package migrate

import (
	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

type legacyEntityRecord struct {
	Name         string  `msgpack:"name"`
	Type         string  `msgpack:"type"`
	Confidence   float32 `msgpack:"confidence"`
	Source       string  `msgpack:"source"`
	UpdatedAt    int64   `msgpack:"updated_at"`
	FirstSeen    int64   `msgpack:"first_seen"`
	MentionCount int32   `msgpack:"mention_count"`
	State        string  `msgpack:"state"`
	MergedInto   string  `msgpack:"merged_into"`
}

func IsLegacyEntityRecord(key, val []byte) bool {
	if len(key) != 9 || key[0] != prefix.Entity {
		return false
	}
	var rec legacyEntityRecord
	if err := msgpack.Unmarshal(val, &rec); err != nil {
		return false
	}
	if rec.Name == "" {
		return false
	}
	var addr [8]byte
	copy(addr[:], key[1:9])
	return keys.EntityNameHash(rec.Name) == addr
}
