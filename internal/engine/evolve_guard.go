package engine

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/storage"
)

// ErrEvolveTargetSuperseded is returned (wrapped) when evolve targets a
// memory that already has a successor. Evolving it would mint a second, rival
// successor — a version fork that recall's head resolution refuses to choose
// between (supersessionBlockAmbiguous). A production store was measured with
// 15 such forks.
var ErrEvolveTargetSuperseded = errors.New("evolve target is already superseded")

// ErrTrustTargetSuperseded is returned (wrapped) when SetTrust targets a memory
// that already has a successor. A trust level set on a retired version does not
// reach the version recall returns: the write would succeed and change nothing
// a reader sees — and a revocation aimed at a stale id would be silently lost.
var ErrTrustTargetSuperseded = errors.New("trust target is superseded")

// evolveStripe is the evolveLocks stripe index for (vault, target id).
func evolveStripe(ws [8]byte, id storage.ULID) uint32 {
	h := fnv.New32a()
	h.Write(ws[:])
	h.Write(id[:])
	return h.Sum32() % upsertKeyStripes
}

// evolveLock returns the stripe mutex for (vault, target id).
func (e *Engine) evolveLock(ws [8]byte, id storage.ULID) *sync.Mutex {
	return &e.evolveLocks[evolveStripe(ws, id)]
}

// distinctSuperseders returns the distinct engrams holding a RelSupersedes
// edge onto id, from an UNCAPPED relation-filtered scan (store.SupersedersOf):
// a capped mixed-relation read can be starved by other incoming links and let
// a second evolve fork.
func (e *Engine) distinctSuperseders(ctx context.Context, ws [8]byte, id storage.ULID) ([]storage.ULID, error) {
	return e.store.SupersedersOf(ctx, ws, id)
}

func (e *Engine) canNameSuccessor(ctx context.Context, vault string, ws [8]byte, eng *storage.Engram) bool {
	if auth.WriteOnlyFromContext(ctx) {
		return false
	}
	gate := newVisibilityGate(&activation.ActivateRequest{ExcludeUntrusted: e.ResolveVaultPlasticity(vault).ExcludeUntrusted}, time.Now())
	return gate.Nameable(ctx, e.store, ws, eng)
}

func (e *Engine) refuseSupersededEvolveTarget(ctx context.Context, vault string, ws [8]byte, target, except storage.ULID) error {
	version, cacheable := e.store.LineageReadVersion(ctx)
	succ, err := e.distinctSuperseders(ctx, ws, target)
	if err != nil {
		return fmt.Errorf("evolve: check for an existing successor: %w", err)
	}
	if len(succ) == 0 || (len(succ) == 1 && except != (storage.ULID{}) && succ[0] == except) {
		return nil
	}
	refuse := func(detail string) error {
		return fmt.Errorf("%w: memory %s already has a successor, and giving it another (by evolve or a supersedes link) would fork its version history. %s",
			ErrEvolveTargetSuperseded, target.String(), detail)
	}
	refuseHead := func(eng *storage.Engram) error {
		if eng.State != storage.StateActive {
			return refuse("Its current version has been forgotten or is inactive.")
		}
		if !e.canNameSuccessor(ctx, vault, ws, eng) {
			return refuse("Its current version is not visible.")
		}
		return refuse(fmt.Sprintf("Its current version is %s. Read it first, then evolve %s instead.", eng.ID, eng.ID))
	}
	if cacheable {
		if head, ok := e.lineageHeads.lookup(ws, target, version); ok {
			if eng, err := e.store.GetEngram(ctx, ws, head); err == nil && eng != nil {
				return refuseHead(eng)
			}
		}
	}
	visited := map[storage.ULID]bool{target: true}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(succ) > 1 {
			return refuse("Its history is forked. Use muninn_resolve_fork to choose a branch.")
		}
		next := succ[0]
		if visited[next] {
			return refuse("Its supersession chain has a cycle.")
		}
		visited[next] = true
		eng, err := e.store.GetEngram(ctx, ws, next)
		if err != nil || eng == nil {
			return refuse("Its successor could not be read.")
		}
		succ, err = e.distinctSuperseders(ctx, ws, next)
		if err != nil {
			return refuse("Its successor chain could not be read.")
		}
		if len(succ) == 0 {
			if cacheable {
				e.lineageHeads.remember(ws, visited, next, version)
			}
			return refuseHead(eng)
		}
		if eng.State != storage.StateSoftDeleted || eng.ValidUntil.IsZero() {
			cacheable = false
		}
	}
}

// refuseSupersededTrustTarget returns nil when target has no successor (the
// ordinary case). Otherwise it walks the supersession chain as far as it
// resolves and returns an ErrTrustTargetSuperseded naming the visible current version,
// so the caller can set the level on the memory that is actually served.
//
// A successor counts unless recall's walk would treat it as retracted
// (supersederRetracted: archived, or plainly forgotten). Evolve A to B, forget
// B, restore A is the ordinary undo of an evolve: B keeps its supersedes link,
// but the supersession is voided at that hop and recall serves A, so the level
// is set on A. A successor in any other state (completed, paused, retired by a
// later evolve) still carries the chain, exactly as it does for recall.
func (e *Engine) refuseSupersededTrustTarget(ctx context.Context, vault string, ws [8]byte, target storage.ULID) error {
	succ, err := e.distinctSuperseders(ctx, ws, target)
	if err != nil {
		return fmt.Errorf("trust: check for a successor: %w", err)
	}
	if len(succ) == 0 {
		return nil
	}
	refuse := func(detail string) error {
		return fmt.Errorf("%w: memory %s has been superseded, so a trust level set on it would not reach the version recall returns. %s",
			ErrTrustTargetSuperseded, target.String(), detail)
	}
	visited := map[storage.ULID]bool{target: true}
	var current *storage.Engram
	served := func() error {
		if current == nil {
			return nil
		}
		if !e.canNameSuccessor(ctx, vault, ws, current) {
			return refuse("Its current version is not visible.")
		}
		return refuse(fmt.Sprintf("Its current version is %s. Set the trust level on %s instead.", current.ID, current.ID))
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(succ) > 1 {
			return refuse("Its version history is forked. Use muninn_resolve_fork to choose a branch.")
		}
		next := succ[0]
		if visited[next] {
			return refuse("Its supersession chain has a cycle.")
		}
		visited[next] = true
		eng, err := e.store.GetEngram(ctx, ws, next)
		if errors.Is(err, storage.ErrNotFound) {
			return served() // a dangling edge ends the chain, as it does for recall
		}
		if err != nil {
			return refuse("Its successor could not be read.")
		}
		if supersederRetracted(eng) {
			return served() // supersession voided at this hop, as recall treats it
		}
		current = eng
		succ, err = e.distinctSuperseders(ctx, ws, next)
		if err != nil {
			return refuse("Its successor chain could not be read.")
		}
		if len(succ) == 0 {
			return served()
		}
	}
}
