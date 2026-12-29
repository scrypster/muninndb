package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

// Inline supersedes (COG-38).
//
// A write may carry edges to existing memories: `associations` (REST, gRPC,
// MBP, the embedded library) and `relationships` (what muninn_remember sends).
// When such an edge says `supersedes`, the write is making the declaration
// Link(relation=supersedes) makes — "this memory replaces that one" — and it
// must mean the same thing. Before this file it did not: the write path stored
// the edge and nothing else, so the old memory stayed live and ranked as
// current, a second declaration forked it, and an append-mode credential could
// do both.
//
// Everything here routes the declaration through the mechanism Link and evolve
// already use, rather than a parallel one:
//
//   - the per-target evolveLock and the fork guard (refuseSupersededEvolveTarget),
//     the same pair Link and evolve take, so a target gains at most one successor
//     however the declarations race;
//   - Link's endpoint rule (the target exists and is neither soft-deleted nor
//     archived);
//   - the guarded edge writer (StoreBatch.WriteAssociation — STO-12 liveness and
//     the STO-15 relation-type collision check, repeated under the pair's lock at
//     commit);
//   - Link's retirement, a ValidUntil stamp that leaves the state active and
//     never moves an earlier stamp (StoreBatch.StampValidUntil, the batch form of
//     the primitive Link calls);
//   - refuseAppend, because retiring a memory modifies existing state (SEC-15).
//
// What is NOT Link's: the new engram, its supersedes edge(s) and the stamp(s)
// are ONE StoreBatch commit — the machinery evolve uses — so no crash or error
// can leave the edge without the stamp, or the stamp without the edge. (Link
// itself writes the edge and then stamps, best-effort.)
//
// SCOPE OF THIS INCREMENT: a write that CREATES a memory — Engine.Write on new
// content, and each such item of WriteBatch. A write that RESOLVES TO A MEMORY
// THAT ALREADY EXISTS is deliberately left exactly as it was, apart from the
// append gate, which applies to every write that declares a supersession:
//
//   - content-hash dedup hit: the existing id is returned with
//     `duplicate_content` and the declaration is not applied (as before);
//   - upsert_mode: a create still writes the supersedes edge inline with the
//     engram — no guard, no stamp — and a hit on an existing key still ignores
//     every inline edge (as before).
//
// Those paths need an answer to "is this declaration already in effect through
// this memory's own history?", which a create never has to ask; routing them
// through the guard without it would refuse a re-synced document on its own
// earlier success. They are the next increment.

// declaresInlineSupersedes reports whether a write request carries a supersedes
// declaration in either inline edge field. It is the cheap, request-only test
// the credential gate runs before anything else: no id is parsed and no vault
// setting is read, so a write that declares nothing pays one loop over fields
// that are almost always empty.
func declaresInlineSupersedes(req *mbp.WriteRequest) bool {
	for i := range req.Associations {
		if storage.RelType(req.Associations[i].RelType) == storage.RelSupersedes {
			return true
		}
	}
	for i := range req.Relationships {
		if strings.ToLower(strings.TrimSpace(req.Relationships[i].Relation)) == storage.RelSupersedes.Name() {
			return true
		}
	}
	return false
}

// refuseInlineSupersedesForAppend is the SEC-15 half of COG-38. A write is an
// additive operation and an append credential may make one — but a write that
// declares a supersession retires the memory it names, and that is a
// modification of existing state, refused for append exactly as Link is. It is
// applied to EVERY write that carries the declaration, whichever path the write
// then takes, so no path is a way around it.
func (e *Engine) refuseInlineSupersedesForAppend(ctx context.Context) error {
	if err := e.refuseAppend(ctx); err != nil {
		return fmt.Errorf("write refused, nothing was stored: it declares an inline supersedes, which retires the memory it names: %w", err)
	}
	return nil
}

// inlineSupersedesError is a write refused because a supersedes declaration it
// carries cannot be honoured. The cause stays matchable (errors.Is /
// errors.As through Unwrap) so every transport can classify it, and the text
// says the two things a caller needs: nothing was stored, and why.
type inlineSupersedesError struct {
	target storage.ULID
	cause  error
}

func (e *inlineSupersedesError) Error() string {
	return fmt.Sprintf("write refused, nothing was stored: it declares that it supersedes %s, and that cannot be honoured: %v", e.target.String(), e.cause)
}

func (e *inlineSupersedesError) Unwrap() error { return e.cause }

func inlineSupersedesRefused(target storage.ULID, cause error) error {
	return &inlineSupersedesError{target: target, cause: cause}
}

// sameAssocKeyWeight reports whether two weights occupy the same position in an
// association key. The key stores keys.WeightComplement(weight), which
// saturates: every weight >= 1 is one position, every weight <= 0 another. So
// 1 and 2 are different floats and the SAME key, and comparing the floats
// would let two edges that share a key through as if they did not.
func sameAssocKeyWeight(a, b float32) bool {
	return keys.WeightComplement(a) == keys.WeightComplement(b)
}

func splitInlineSupersedes(edges []storage.Association) (ordinary, declared []storage.Association, err error) {
	weights := make(map[storage.ULID]float32, len(edges))
	declared = make([]storage.Association, 0, len(edges))
	for _, edge := range edges {
		if edge.RelType != storage.RelSupersedes {
			ordinary = append(ordinary, edge)
			continue
		}
		if weight, exists := weights[edge.TargetID]; exists {
			if !sameAssocKeyWeight(weight, edge.Weight) {
				return nil, nil, fmt.Errorf("%w: write refused, nothing was stored: it declares that it supersedes %s more than once, at weights %v and %v",
					ErrInvalidRequest, edge.TargetID, weight, edge.Weight)
			}
			continue
		}
		weights[edge.TargetID] = edge.Weight
		declared = append(declared, edge)
	}
	for _, edge := range ordinary {
		if weight, ok := weights[edge.TargetID]; ok && sameAssocKeyWeight(weight, edge.Weight) {
			return nil, nil, engramWriteError(&storage.AssocRelTypeCollisionError{Existing: edge.RelType, ExistingWeight: edge.Weight, New: storage.RelSupersedes, Weight: weight, Dst: edge.TargetID})
		}
	}
	return ordinary, declared, nil
}

// lockSupersedeTargets takes the evolveLock of every declared target and returns
// the function that releases them. Several targets may share a stripe and a
// stripe mutex is not reentrant, so the stripes are de-duplicated; they are
// taken in ascending order so two writes that each declare several targets
// cannot deadlock each other. Evolve and Link hold exactly one stripe and wait
// for no other while they do, so they cannot take part in a cycle either. (There
// are 256 stripes, so a write naming hundreds of targets holds most of them for
// its commit — about 220 for 500 targets — and every evolve and supersedes link
// on those stripes waits for it.)
func (e *Engine) lockSupersedeTargets(ws [8]byte, targets []storage.ULID) (unlock func()) {
	var seen [len(e.evolveLocks)]bool
	stripes := make([]uint32, 0, min(len(targets), len(seen)))
	for _, id := range targets {
		s := evolveStripe(ws, id)
		if !seen[s] {
			seen[s] = true
			stripes = append(stripes, s)
		}
	}
	slices.Sort(stripes)
	for _, s := range stripes {
		e.evolveLocks[s].Lock()
	}
	return func() {
		for i := len(stripes) - 1; i >= 0; i-- {
			e.evolveLocks[stripes[i]].Unlock()
		}
	}
}

// checkSupersedeTarget is what a declared supersession must establish about its
// target, under the target's evolveLock, before anything is written. It is
// Link's own sequence for relation=supersedes, in Link's order: the fork guard
// first — so a target that already has a successor is refused with the error
// that names its visible current version, even when the target is soft-deleted
// (an evolved predecessor is) — then the endpoint rule.
//
// source, when non-zero, is the declaring memory when it already exists:
// re-declaring the supersession it already holds is not a fork.
func (e *Engine) checkSupersedeTarget(ctx context.Context, vault string, ws [8]byte, target, source storage.ULID) error {
	if err := e.refuseSupersededEvolveTarget(ctx, vault, ws, target, source); err != nil {
		return err
	}
	eng, err := e.store.GetEngram(ctx, ws, target)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("check supersedes target %s: %w", target.String(), err)
	}
	if err != nil || eng == nil {
		// The class every other bad inline edge target is in (STO-12): the
		// caller named a memory this vault does not hold. 400, not 500.
		return fmt.Errorf("%w: supersedes target %s does not exist in this vault", ErrInvalidID, target.String())
	}
	return linkEndpointStateErr(eng.State)
}

// linkEndpointStateErr is the lifecycle rule for the endpoint of a declared
// link, shared by Link and the inline supersedes path: a soft-deleted or
// archived memory cannot be linked.
func linkEndpointStateErr(state storage.LifecycleState) error {
	switch state {
	case storage.StateSoftDeleted:
		return ErrEngramSoftDeleted
	case storage.StateArchived:
		return ErrEngramArchived
	}
	return nil
}

// commitNewEngramSuperseding writes a NEW engram that declares, inline, that it
// supersedes every target in declared — in ONE atomic batch: the engram (with
// its other inline edges), one guarded supersedes edge per target, and one
// ValidUntil stamp per target.
//
// Order, and what a failure at each step leaves behind:
//
//  1. Lock every target's evolveLock. Nothing is written.
//  2. Check every target (fork guard, endpoint rule). A refusal returns here:
//     nothing is written, for any target.
//  3. Queue the engram, the edges and the stamps into one StoreBatch. A queue-
//     time refusal (a dangling target among the write's OTHER inline edges,
//     STO-12) discards the batch: nothing is written.
//  4. Commit. The stamps are applied to the targets' committed records under
//     their stripe locks and the collision check is repeated under the pairs'
//     guard locks; if either fails the batch is not committed. Otherwise Pebble
//     applies the whole batch atomically: after a crash it is entirely present
//     or entirely absent.
//
// So this write never leaves a supersedes edge without its stamp, or a stamp
// without its edge. The stamp is Link's: it closes an OPEN validity window at
// the moment of the write and never moves a window that is already closed —
// so a target whose valid_until was already set, including one set in the
// future, keeps it (and, in the future case, stays current until then).
func (e *Engine) commitNewEngramSuperseding(ctx context.Context, vault string, ws [8]byte, eng *storage.Engram, declared []storage.Association) error {
	targets := make([]storage.ULID, len(declared))
	for i := range declared {
		targets[i] = declared[i].TargetID
	}
	unlock := e.lockSupersedeTargets(ws, targets)
	defer unlock()

	for i := range declared {
		if err := e.checkSupersedeTarget(ctx, vault, ws, declared[i].TargetID, storage.ULID{}); err != nil {
			return inlineSupersedesRefused(declared[i].TargetID, err)
		}
	}

	batch := e.store.NewBatch()
	defer batch.Discard()
	if err := batch.WriteEngram(ctx, ws, eng); err != nil {
		return err
	}
	// One instant for every target: the moment this memory replaced them.
	// Link stamps time.Now() too, and never moves an earlier stamp.
	now := time.Now()
	for i := range declared {
		edge := declared[i]
		if err := batch.WriteAssociation(ctx, ws, eng.ID, edge.TargetID, &edge); err != nil {
			return inlineSupersedesRefused(edge.TargetID, err)
		}
		if err := batch.StampValidUntil(ctx, ws, edge.TargetID, now, true); err != nil {
			return inlineSupersedesRefused(edge.TargetID, err)
		}
	}
	return e.commitAndIndex(ws, batch.Commit, eng)
}
