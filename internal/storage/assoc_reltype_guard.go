package storage

import (
	"errors"
	"fmt"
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
