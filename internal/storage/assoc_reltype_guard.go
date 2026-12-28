package storage

import (
	"bytes"
	"errors"
	"fmt"
	"maps"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

// ErrAssocRelTypeCollision reports that an association write would silently
// replace an existing edge of a DIFFERENT RelType at the same (src, weight,
// dst) — #771.
//
// The forward/reverse association keys are `prefix|ws|src|weightComplement|dst`
// (see keys.AssocFwdKey/AssocRevKey): RelType lives only in the VALUE, never in
// the key. Two edges between the same pair at the same weight therefore land on
// the identical key, and the second write overwrites the first value outright —
// with no error, no warning, ok:true. `link(contradicts, w=1.0)` followed by
// `link(supersedes, w=1.0)` between the same pair erases the contradiction
// declaration instead of resolving it, and the same collision applies to ANY
// two distinct RelTypes at a shared weight (e.g. supports silently replacing
// depends_on).
//
// See STO-15 in docs/internals/invariants.md.
var ErrAssocRelTypeCollision = errors.New("association write would replace a different rel_type at the same weight")

// AssocRelTypeCollisionError is the ErrAssocRelTypeCollision a guarded write
// returns, with the two relations it names, so a caller that answers a person
// (engine.Link) can name them instead of printing their numbers. errors.Is
// against ErrAssocRelTypeCollision holds through it.
type AssocRelTypeCollisionError struct {
	Existing, New          RelType
	ExistingWeight, Weight float32
	Src, Dst               ULID
}

func (e *AssocRelTypeCollisionError) Error() string {
	return fmt.Sprintf("%v: %s (weight %v) and %s (weight %v) from %s to %s use the same key. Give them different weights between 0 and 1",
		ErrAssocRelTypeCollision, e.New.Label(), e.Weight, e.Existing.Label(), e.ExistingWeight, e.Src, e.Dst)
}

func (e *AssocRelTypeCollisionError) Unwrap() error { return ErrAssocRelTypeCollision }

// checkRelTypeCollision refuses a forward-association write when a value
// already exists at the exact (ws, src, weight, dst) key and decodes a
// DIFFERENT RelType than newRelType. A missing key, a decode failure (treated
// as "nothing usable to compare against" — refusing on it would block
// legitimate writes over old or corrupt rows more aggressively than the
// silent-replacement bug it exists to catch), or an existing edge of the SAME
// RelType (an idempotent re-write, e.g. bumping confidence) is not a collision.
//
// This is the "honest first increment" named in #771: refuse loudly rather
// than replace silently. It does not give multi-RelType coexistence at a
// shared weight — that needs RelType in the key, an on-disk format change
// requiring a migration (see internal/storage/migrate/), which this increment
// deliberately defers. A caller that legitimately wants to replace an edge of
// a different RelType must pick a different weight (or delete the existing
// edge first) — there is currently no explicit "replace" affordance on the
// wire (mbp.LinkRequest carries no such flag); adding one is future work, not
// implied by this guard.
func checkRelTypeCollision(db *pebble.DB, wsPrefix [8]byte, src [16]byte, weight float32, dst [16]byte, newRelType RelType) error {
	existing, err := Get(db, keys.AssocFwdKey(wsPrefix, src, weight, dst))
	if err != nil {
		// A read fault here is not this guard's concern — the endpoint-liveness
		// guard (STO-12) and the underlying write's own error handling already
		// cover Pebble read failures on this path. Treat as "nothing to compare".
		return nil
	}
	if existing == nil {
		return nil
	}
	relType, _, _, _, _, _, _ := decodeAssocValue(existing)
	if relType == newRelType {
		return nil
	}
	return &AssocRelTypeCollisionError{
		Existing: relType, ExistingWeight: keys.WeightFromComplement(keys.WeightComplement(weight)),
		New: newRelType, Weight: weight, Src: ULID(src), Dst: ULID(dst),
	}
}

type associationSlot struct {
	ws       [8]byte
	src, dst ULID
	weight   [4]byte
}

type associationClaim struct {
	relation RelType
	weight   float32
}

type pendingAssociations map[associationSlot]associationClaim

func (p pendingAssociations) check(slot associationSlot, next associationClaim) error {
	if prev, ok := p[slot]; ok && prev.relation != next.relation {
		return &AssocRelTypeCollisionError{
			Existing: prev.relation, ExistingWeight: prev.weight, New: next.relation, Weight: next.weight,
			Src: slot.src, Dst: slot.dst,
		}
	}
	return nil
}

func (ps *PebbleStore) checkInlineAssociations(ws [8]byte, eng *Engram, prior pendingAssociations, edges *pebble.Iterator) error {
	if len(eng.Associations) == 0 {
		return nil
	}
	checkStored := true
	if edges != nil && len(eng.Associations) > 1 {
		source := keys.AssocFwdPrefixForID(ws, eng.ID)
		found := edges.SeekGE(source)
		checkStored = edges.Error() != nil || (found && bytes.HasPrefix(edges.Key(), source))
	}
	local := make(pendingAssociations, len(eng.Associations))
	for i := range eng.Associations {
		edge := &eng.Associations[i]
		slot := associationSlot{ws, eng.ID, edge.TargetID, keys.WeightComplement(edge.Weight)}
		next := associationClaim{edge.RelType, edge.Weight}
		if err := local.check(slot, next); err != nil {
			return err
		}
		if err := prior.check(slot, next); err != nil {
			return err
		}
		if checkStored {
			if err := checkRelTypeCollision(ps.db, ws, eng.ID, edge.Weight, edge.TargetID, edge.RelType); err != nil {
				return err
			}
		}
		local[slot] = next
	}
	if prior != nil {
		maps.Copy(prior, local)
	}
	return nil
}
