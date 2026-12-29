package storage

// Label pipeline storage (slice 2a). A label is one agent's statement that a
// memory a recall returned was (or was not) useful. It is stored as a CHILD
// row of the 0x29 recall event it refers to — no new prefix byte — so it
// inherits 0x29's deliberate lifecycle: cleared with the vault, never
// exported, never cloned or merged. See keys.RecallLabelKey for the layout.
//
// Nothing in ranking reads labels in this slice. They are recorded with
// enough context (rank, set size, source, who recalled, who labelled) that a
// later slice can correct for position and exposure bias: a field not
// recorded now cannot be recovered later.

// Label membership (RecallLabel.Membership).
const (
	// LabelMembershipVerified: the memory was checked against the served
	// entries of the persisted recall event.
	LabelMembershipVerified uint8 = 1
	// LabelMembershipToken: a read-only (ro2., or legacy ro1.) query id — no
	// event exists; membership and rank were verified against the keyed row
	// tags the id carries (auth.QueryIDKey.ReadOnlyRank/ReadOnlyAssociated).
	// Source flags stay unknown for a matched row; an ro2 associated-block
	// item records RecallSourceAssociated|RecallSourceEntityBoost (every
	// associated item came through the entity boost).
	LabelMembershipToken uint8 = 2
)

// Label self-labelling (RecallLabel.Self).
const (
	LabelSelfUnknown uint8 = 0 // writer or recall session unknown
	LabelSelfSame    uint8 = 1 // the memory was written in the recall's session
	LabelSelfOther   uint8 = 2 // it was not
)

// Label channel (RecallLabel.Channel).
const (
	LabelChannelDirect  uint8 = 1
	LabelChannelHandoff uint8 = 2
)

// RecallLabel is the value of a label child row. Short msgpack keys: the row
// is ~95 bytes, ~145 with its key.
//
// Repeats of the same (event, memory, labelling credential) never create a
// new row: Polarity is last-write-wins, Count and LastAt advance, and every
// other field keeps the value recorded by the FIRST post.
type RecallLabel struct {
	Polarity   uint8  `msgpack:"p"`    // 1 useful, 0 not useful — last write wins
	Count      uint32 `msgpack:"n"`    // posts of this (E, id, lc), repeats included
	FirstAt    int64  `msgpack:"t0"`   // unix ms
	LastAt     int64  `msgpack:"t1"`   // unix ms
	Membership uint8  `msgpack:"m"`    // LabelMembership*
	Rank       uint16 `msgpack:"r"`    // 1-based served rank among matched rows; 0 unknown, or an associated-block item (Associated())
	SetSize    uint16 `msgpack:"k"`    // matched rows served in `memories` (associated items never counted); 0 unknown
	Source     uint8  `msgpack:"s"`    // the entry's RecallSource* flags; 0xFF unknown
	RecallCred []byte `msgpack:"rc"`   // recall credential hash (8 B) or empty
	RecallSess []byte `msgpack:"rs"`   // recall session hash (8 B) or empty
	LabelSess  []byte `msgpack:"ls"`   // labelling session hash (8 B) or empty
	Self       uint8  `msgpack:"self"` // LabelSelf*
	Superseded uint8  `msgpack:"sup"`  // 1 if superseded/expired/soft-deleted when labelled
	Channel    uint8  `msgpack:"ch"`   // LabelChannel*
}

// Associated reports a label on an item of the response's COG-35
// `associated` block (not a matched row). False when the source is unknown.
func (l RecallLabel) Associated() bool {
	return l.Source != RecallSourceUnknown && l.Source&RecallSourceAssociated != 0
}

// RecallROHeader is the value of the read-only header child row: the
// stand-in for the parent event a read-only recall never writes. It is
// written by muninn_feedback, in the same batch as the first label for that
// id — never by the recall.
type RecallROHeader struct {
	Unverified uint8  `msgpack:"u"`  // always 1: no event — membership came from the id's row tags, source flags unknown
	RecallCred []byte `msgpack:"rc"` // authenticated inside the read-only (ro2./ro1.) id
	RecallSess []byte `msgpack:"rs"`
	At         int64  `msgpack:"at"` // unix ms, from the id's ULID time
}

// RecallLabelRow is one label as returned by ScanRecallLabels.
type RecallLabelRow struct {
	EventID   ULID
	EngramID  ULID
	LabelCred [8]byte
	Label     RecallLabel
}

// RecallDayMarker is the value of a day-marker child row: one per (memory,
// labelling credential, UTC day) that saw feedback. It is the durable answer
// to "has this credential already earned this memory's access bump today?"
// and the per-day use record a later slice counts (read-only recalls are
// cheap, so one credential can produce many distinct (query, memory) labels
// for one memory in a day; it produces ONE marker).
type RecallDayMarker struct {
	Posts    uint32 `msgpack:"n"` // feedback posts that day (labels and legacy), repeats included
	FirstAt  int64  `msgpack:"f"` // unix ms of the day's first post
	BumpedAt int64  `msgpack:"b"` // unix ms the day's access bump was granted; 0 = not granted
	// Per-kind post counts, so muninn_status reads the trailing window's
	// markers instead of every label row ever stored.
	Verified uint32 `msgpack:"v,omitempty"` // labels verified against the event
	Token    uint32 `msgpack:"t,omitempty"` // labels verified against a read-only id's tags
	Legacy   uint32 `msgpack:"l,omitempty"` // legacy engram_id posts (no label)
	Positive uint32 `msgpack:"p,omitempty"`
	Negative uint32 `msgpack:"g,omitempty"`
}

// DayMarkerPost describes one post for UpsertRecallDayMarker's counts.
type DayMarkerPost struct {
	Membership uint8 // LabelMembership*, or 0 for a legacy post
	Positive   bool
}
