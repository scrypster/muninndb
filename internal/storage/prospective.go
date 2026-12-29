package storage

// Armed-intention index (0x2D, THE PUSH increment 1).
//
// An intention is a normal TypeGoal engram plus one 0x2D key per cue entity:
//
//	0x2D | ws(8) | EntityNameHash(cue)(8) | intentionID(16) = 33 bytes
//
// The index answers exactly one question — "which intentions are armed on
// this focal entity?" — as a single 17-byte-prefix scan. It is consulted ONLY
// inside tool handlers at the moment the agent is already processing the cue
// entity (spontaneous retrieval); nothing polls it (the #609 lesson).
//
// The value carries the full cue list so a one-shot fire can delete every
// sibling cue key, and so entity-merge can rewrite stale cue names.

// ArmedIntention is one armed intention as returned by ScanArmedForEntity.
type ArmedIntention struct {
	ID          ULID
	OneShot     bool
	CreatedAt   int64 // unix nanos
	FiredCount  uint32
	LastFiredAt int64 // unix nanos, 0 = never fired
	Cues        []string
}
