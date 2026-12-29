package storage

import (
	"errors"
)

// EntityRecord is a named entity stored at the vault-scoped 0x1F key prefix
// (0x1F|ws|nameHash), matching the scope of the 0x20 links that back it.
type EntityRecord struct {
	Name         string  `msgpack:"name"`
	Type         string  `msgpack:"type"`
	Confidence   float32 `msgpack:"confidence"`
	Source       string  `msgpack:"source"`        // "inline", "plugin:enrich", etc.
	UpdatedAt    int64   `msgpack:"updated_at"`    // Unix nanos
	FirstSeen    int64   `msgpack:"first_seen"`    // Unix nanos, set once on first upsert
	MentionCount int32   `msgpack:"mention_count"` // incremented on every upsert
	State        string  `msgpack:"state"`         // "active", "deprecated", "merged", "resolved"
	MergedInto   string  `msgpack:"merged_into"`   // set when State == "merged"
}

// RelationshipRecord is a typed entity-to-entity relationship extracted from a specific engram.
// Stored at the vault-scoped 0x21 key prefix.
type RelationshipRecord struct {
	FromEntity string  `msgpack:"from_entity"`
	ToEntity   string  `msgpack:"to_entity"`
	RelType    string  `msgpack:"rel_type"`
	Weight     float32 `msgpack:"weight"`
	Source     string  `msgpack:"source"`
	UpdatedAt  int64   `msgpack:"updated_at"`
}

var ErrCorruptEntityRecord = errors.New("corrupt entity record")

const (
	// Keep these values aligned with plugin.DigestClassified and plugin.DigestSummarized.
	digestClassifiedFlag uint16 = 0x20
	digestSummarizedFlag uint16 = 0x40
)
