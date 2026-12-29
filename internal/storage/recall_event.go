package storage

import (
	"fmt"
	"log/slog"
)

// RecallEventPurpose declares why a reader is accessing recall events.
// Recall events are calibration instrument data, not a memory surface:
// nothing may recall FROM them, and every read path is purpose-gated
// against a closed allowlist by construction — an unknown purpose is
// refused loudly, not logged quietly. Widening the allowlist requires
// editing validRecallPurposes, so any change to who may read this data is
// a reviewable diff rather than a remembered promise (issue #573).
type RecallEventPurpose string

// RecallPurposeCalibration marks reads by scoring-calibration tooling —
// fitting weights against recorded ground truth.
const RecallPurposeCalibration RecallEventPurpose = "calibration"

// RecallPurposeTrial marks reads by the offline cognition trial: the
// build-tagged harness that puts the cognitive layer (Hebbian co-activation,
// PAS predictive activation, the ACT-R base-level prior) on trial against
// real recorded queries, and the replay driver that rebuilds the association
// graph from recorded co-activation sets. It is a SEPARATE purpose from
// calibration on purpose — the gate exists so that reads of instrument data
// are deliberate and named, and reusing "calibration" for a different
// analysis would make the audit log lie about who read what.
const RecallPurposeTrial RecallEventPurpose = "cognition-trial"

// RecallPurposeLabel marks reads by muninn_feedback's label pipeline: the
// membership check that a labelled memory was among the entries an event
// served, and the rank / set size / source flags copied onto the label
// (Engine.RecordFeedbackLabelsDetailed, via RecallEventEntries), plus the
// label-row reads (GetRecallLabel, GetRecallROHeader, GetRecallDayMarker,
// ScanRecallLabels) that the next slice and the tests use. No event content
// leaves the engine through it: feedback reports at most a per-id outcome.
const RecallPurposeLabel RecallEventPurpose = "label"

// validRecallPurposes is the closed allowlist for recall-event reads.
var validRecallPurposes = map[RecallEventPurpose]struct{}{
	RecallPurposeCalibration: {},
	RecallPurposeTrial:       {},
	RecallPurposeLabel:       {},
}

// checkRecallPurpose refuses reads whose purpose is not in the allowlist.
func checkRecallPurpose(action string, purpose RecallEventPurpose) error {
	if _, ok := validRecallPurposes[purpose]; !ok {
		slog.Error("storage: recall-event read refused — purpose not in allowlist",
			"action", action, "purpose", string(purpose))
		return fmt.Errorf("%s: recall events are purpose-gated instrument data; purpose %q is not in the allowlist", action, purpose)
	}
	return nil
}

// RecallSurfacedEntry is one engram surfaced by a recall, with the final
// score the caller saw (post entity-boost, post truncation).
//
// Source, Abs, CM and Prior were added by the label pipeline (slice 2a). They
// are additive omitempty msgpack fields: an event written before them decodes
// with zeros, and an older binary decoding a new event ignores them (msgpack
// skips unknown map keys; pinned by TestRecallEvent_OldDecoderIgnoresNewFields).
// Because Source 0 is a legal value (admission "injected", no boosts), a
// reader must consult RecallEvent.Version before trusting it — see
// RecallEvent.EntrySource.
type RecallSurfacedEntry struct {
	ID    string  `msgpack:"id"`
	Score float32 `msgpack:"score"`
	// Source is the row's source flags (RecallSource* bits).
	Source uint8 `msgpack:"s,omitempty"`
	// Abs is the row's AbsoluteScore (the gate's evidence).
	Abs float32 `msgpack:"a,omitempty"`
	// CM is the row's ContentMatch.
	CM float32 `msgpack:"c,omitempty"`
	// Prior is the prior multiplier Raw/ContentMatch (0 when CM is 0).
	Prior float32 `msgpack:"b,omitempty"`
}

// Recall-entry source flags (RecallSurfacedEntry.Source).
const (
	// RecallSourceAdmissionMask selects bits 0-1: how the row entered the
	// candidate set (activation.Admission: 0 injected, 1 scored, 2 tag filter).
	RecallSourceAdmissionMask uint8 = 0x03
	// RecallSourceVersionHead: the row is a version head substituted for a
	// superseded member (SubstitutedFor != 0).
	RecallSourceVersionHead uint8 = 1 << 2
	// RecallSourceEntityBoost: entity boost > 0.
	RecallSourceEntityBoost uint8 = 1 << 3
	// RecallSourcePAS: PAS transition boost > 0.
	RecallSourcePAS uint8 = 1 << 4
	// RecallSourceHebbian: Hebbian boost > 0.
	RecallSourceHebbian uint8 = 1 << 5
	// RecallSourceAssociated: the entry was served in the response's
	// `associated` block (an association-only memory, COG-35), not as a
	// matched row. Stored after every matched entry; it is not a matched row:
	// a label on it has rank 0 and it is not counted in a label's set size.
	// Test it with EntryAssociated / RecallLabel.Associated, never with a
	// bare mask: RecallSourceUnknown (0xFF) has this bit set too.
	RecallSourceAssociated uint8 = 1 << 6
	// RecallSourceUnknown is recorded on a label when the source flags are
	// not known: a read-only query id's matched row (no event), a legacy ro1
	// id, or an event written before the flags existed.
	RecallSourceUnknown uint8 = 0xFF
)

// RecallEventVersionLabels is the RecallEvent.Version from which per-entry
// Source/Abs/CM/Prior and the event's RecallCred/RecallSess are recorded.
const RecallEventVersionLabels uint8 = 1

// RecallEvent is the persisted record of what one recall surfaced (issue
// #573).
//
// HONESTY CORRECTION. This comment used to claim that, together with the
// decision->evidence edges written by Decide(), the record "makes scoring
// ground truth regenerable by rule: positives = surfaced AND cited; negatives
// = surfaced minus cited, per event." That rule is ASPIRATIONAL and is NOT
// implementable from what is on disk. Four independent reasons, each verified
// against the code rather than assumed:
//
//  1. There is no join key. Activate returns query_id = eventID.String(), but
//     Decide()'s evidence_ids are MEMORY ids and no surface accepts a
//     query_id at all — the citation side never records which recall surfaced
//     the cited memory.
//  2. Neither side carries an identity. RecallEvent stores no session or agent
//     ID, and the SessionID that exists is an MBP HELLO-handshake connection ID
//     never threaded into recall, read, feedback or decide.
//  3. The residue is context-free. A citation survives only as an
//     AccessCount/LastAccess bump or a RelSupports edge from a decision
//     engram; neither carries the query. A time-window + ID-membership
//     heuristic is ambiguous by construction as soon as two recalls in a vault
//     surface overlapping sets close together, which is the normal case.
//  4. The citation side is itself damaged. Decide()'s evidence links are
//     written at weight 1.0 — exactly the class #757 wrote at the weight-0.0
//     key position — and #759's repair explicitly cannot recover or even
//     identify the ones a decay pass already touched.
//
// What the record IS good for, and what it is used for: the ranked ID list is
// bit-for-bit the co-activation set the Hebbian worker was given (same slice,
// same order, lossless to float32), and Context is real caller query text. So
// it is a training signal and a query set — not a labeled relevance set. Any
// ground truth has to be labeled separately.
//
// Reads are purpose-gated; see RecallEventPurpose.
type RecallEvent struct {
	// Context is the query context the caller passed to the recall.
	Context []string `msgpack:"context,omitempty"`
	// Threshold is the effective score threshold the recall ran with.
	Threshold float32 `msgpack:"threshold,omitempty"`
	// SurfacedAt is the event wall-clock time in Unix nanoseconds.
	SurfacedAt int64 `msgpack:"surfaced_at"`
	// Entries are the surfaced engrams in returned order.
	Entries []RecallSurfacedEntry `msgpack:"entries"`
	// Version is 0 for events written before the label pipeline and
	// RecallEventVersionLabels for events that carry the fields below and the
	// per-entry source flags.
	Version uint8 `msgpack:"v,omitempty"`
	// RecallCred and RecallSess are the 8-byte recall credential and session
	// hashes (auth.QueryIDKey.CredHash / SessionHash), never the raw values.
	// Empty when unknown (no key wired, or a transport that carries no
	// session — D4).
	RecallCred []byte `msgpack:"rc,omitempty"`
	RecallSess []byte `msgpack:"rs,omitempty"`
}

// EntryAssociated reports whether entry i was served in the response's
// `associated` block rather than as a matched row. Only an event that carries
// source flags can say so; an older event predates the block.
func (ev *RecallEvent) EntryAssociated(i int) bool {
	s := ev.EntrySource(i)
	return s != RecallSourceUnknown && s&RecallSourceAssociated != 0
}

// MatchedCount is the number of entries served as matched rows (in
// `memories`) — a label's set size. Associated-block entries are excluded.
func (ev *RecallEvent) MatchedCount() int {
	if ev == nil {
		return 0
	}
	n := 0
	for i := range ev.Entries {
		if !ev.EntryAssociated(i) {
			n++
		}
	}
	return n
}

// EntrySource returns entry i's source flags, or RecallSourceUnknown when the
// event predates the flags.
func (ev *RecallEvent) EntrySource(i int) uint8 {
	if ev == nil || ev.Version < RecallEventVersionLabels || i < 0 || i >= len(ev.Entries) {
		return RecallSourceUnknown
	}
	return ev.Entries[i].Source
}

func AuthorizeRecallRead(action string, purpose RecallEventPurpose) error {
	if err := checkRecallPurpose(action, purpose); err != nil {
		return err
	}
	slog.Info("storage: recall event read", "action", action, "purpose", string(purpose))
	return nil
}
