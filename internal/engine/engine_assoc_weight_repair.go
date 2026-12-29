package engine

import (
	"context"
	"log/slog"
	"math/rand"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

// assocWeightRepairVersion is written to the per-vault 0x2E watermark after a
// clean full pass. Bump it if the repair logic ever changes in a way that must
// re-visit already-marked vaults.
const assocWeightRepairVersion uint8 = 1

// supersedesRestoreVersion is written to the per-vault 0x31 watermark after
// the leader's decay pass over a vault has restored the supersedes edges an
// older binary's decay archived (restoreArchivedSupersedesOnce). It is a key
// of its own rather than a value of 0x2E: two passes sharing one byte share
// one version sequence, so a later bump of assocWeightRepairVersion would have
// either skipped this restore or re-run the startup repair on every boot.
const supersedesRestoreVersion uint8 = 1

// runLegacyFullWeightAssocRepair is a one-shot startup pass that relocates
// pre-fix weight-1.0 association keys from the weight-0.0 key position the
// overflowed WeightComplement wrote them at (#756) to the true 1.0 position.
// The per-pair rule and its evidence live on
// storage.RepairLegacyFullWeightAssocKeys.
//
// A vault that completes a clean pass is watermarked (0x2E) and skipped on
// later boots, so a healed vault does not pay a full 0x03 scan forever. A
// one-shot watermark is sound here in a way it is not for most repairs: the
// fixed encoder CANNOT create new damage of this kind, so there is nothing for
// a later pass to find. The residual is the same as #681's: rolling back to a
// pre-fix binary that writes 1.0 edges would strand new ones, and recovering
// would require bumping assocWeightRepairVersion (or deleting the 0x2E marks).
//
// The startup delay is deliberately SHORT — much shorter than the #681 evolve
// repair's 60s, which mirrors runPruneWorker. This repair is racing that very
// worker: a DecayAssocWeights pass over an unrepaired vault can destroy the
// disambiguator the repair depends on, and the prune worker's first tick is at
// 60s+jitter. Post-#762 the destruction path is narrower than it was — decay's
// drop guard skips a weight-0 key outright rather than deleting or clamping it
// — but the adoption path (a pre-fix key with no lastActivated/createdAt
// anchor) still stamps the edge, rewriting its keys and setting the 0x14 index
// to 0.0 over the weight-1.0 evidence (see decayAllVaults). The gate stays. The delay is a courtesy to HNSW
// load, not the safety mechanism; the safety mechanism is runPruneWorker's
// hard gate on assocWeightRepairDone, which makes "decay ran before the repair"
// an ordering rather than a race between two startup timers.
//
// # Failure policy: a non-clean pass parks decay for the process lifetime
//
// The gate channel closes ONLY on a clean pass. If any vault's repair errored
// (or the vault list could not be read, or the pass panicked), the gate stays
// shut until the process restarts and a later pass completes cleanly.
//
// That is deliberately conservative, and it is the asymmetry that decides it:
// letting decay run over a vault that is still damaged destroys the 0x14
// evidence PERMANENTLY and UNIDENTIFIABLY — the next boot has no watermark, but
// also no pre-clamped edges left to find, so the damage becomes unrecoverable
// and uncountable. Parking decay costs one process lifetime of decay throughput
// on a background sweep whose whole job is slow forgetting. Cheap and
// reversible against permanent and silent: park.
//
// Shutdown is handled separately from completion, via assocWeightRepairExited,
// which the goroutine closes unconditionally. Stop() waits on THAT, so a parked
// gate can never hang shutdown or leak the goroutine.
//
// # Replication and upgrade order
//
// Nothing this pass writes is shipped to followers (see the storage docstring):
// every node repairs its own store, matching the #681 evolve-repair precedent.
// The repair is deterministic and idempotent, so the nodes converge. Two
// rolling-upgrade residuals follow from that, and both are operational, not
// code-fixable here:
//
//   - An old-binary node's prune worker has NO gate, so it can decay its own
//     store and destroy its own evidence before it is ever upgraded. Ordering
//     the rollout leader-first does not save it; only upgrading followers
//     PROMPTLY does. That is the operational guidance.
//   - An upgraded follower that has self-repaired can be re-damaged by an old
//     LEADER: the old leader's Hebbian write ships a delete computed by the
//     buggy encoder, which misses the repaired key position, so the follower is
//     left holding a phantom full-weight edge. The only mitigation is upgrading
//     the LEADER FIRST — that is the documented upgrade order for this change.
func (e *Engine) runLegacyFullWeightAssocRepair() {
	clean := false
	// Declared first so it runs LAST: the recover below must have run before
	// the gate decision is made, so a panic leaves clean == false.
	defer func() {
		if clean {
			close(e.assocWeightRepairDone)
		}
		close(e.assocWeightRepairExited)
	}()
	defer func() {
		if r := recover(); r != nil {
			if !storage.IsClosedPanic(r) {
				slog.Error("engine: legacy full-weight association repair panicked", "panic", r)
			}
		}
	}()
	clean = e.assocWeightRepairPass()
}

// assocWeightRepairPass performs the sweep and reports whether it completed
// CLEANLY over every vault — the sole condition for opening the decay gate.
// Shutdown mid-pass is not clean (the sweep did not finish), but it also does
// not matter: the prune worker is shutting down with it.
func (e *Engine) assocWeightRepairPass() bool {
	if e.legacyRepairs == nil {
		return true
	}
	timer := time.NewTimer(e.assocWeightRepairDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-e.stopCtx.Done():
		return false
	}

	ctx := e.stopCtx
	vaults, err := e.ListVaults(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logAssocRepairParked("could not list vaults", nil, err)
		}
		return false
	}

	var unrepaired []string
	for _, vaultName := range vaults {
		if ctx.Err() != nil {
			return false
		}
		ws := e.store.ResolveVaultPrefix(vaultName)

		mark, err := e.legacyRepairs.GetAssocWeightRepairMark(ctx, ws)
		if err != nil {
			slog.Warn("engine: legacy full-weight association repair: read watermark", "vault", vaultName, "err", err)
			unrepaired = append(unrepaired, vaultName)
			continue
		}
		if mark >= assocWeightRepairVersion {
			continue
		}

		repaired, err := e.repairAssocWeights(ctx, ws)
		clean := err == nil
		if err != nil && ctx.Err() == nil {
			slog.Warn("engine: legacy full-weight association repair failed", "vault", vaultName, "err", err)
		}
		// Log unconditionally — a zero is a signed claim that the vault was
		// swept and found whole, not silence. "repaired" counts pre-fix
		// full-weight pairs actually relocated and committed. It does NOT count
		// edges a decay pass already clamped or deleted, nor pre-0x14-era pairs
		// with no weight index at all: those are unrepairable AND
		// unidentifiable (#756 correction), so no count is claimed for them.
		// On a non-clean sweep the number is what was relocated before the
		// error, i.e. "attempted", not a completed total.
		slog.Info("engine: legacy full-weight association repair swept vault",
			"vault", vaultName, "repaired", repaired, "clean", clean)
		if !clean {
			unrepaired = append(unrepaired, vaultName)
			continue
		}
		// A watermark-write failure does NOT park decay: the vault's keys are
		// repaired, so decay over it is safe. The only cost is re-scanning it
		// on the next boot, which the pass is built to tolerate.
		if err := e.legacyRepairs.SetAssocWeightRepairMark(ctx, ws, assocWeightRepairVersion); err != nil {
			slog.Warn("engine: legacy full-weight association repair: write watermark", "vault", vaultName, "err", err)
		}
	}

	if len(unrepaired) > 0 {
		logAssocRepairParked("vaults left unrepaired", unrepaired, nil)
		return false
	}
	return true
}

// repairAssocWeights dispatches to the store unless a test has installed a
// double via repairAssocWeightsFn.
func (e *Engine) repairAssocWeights(ctx context.Context, ws [8]byte) (int, error) {
	if e.repairAssocWeightsFn != nil {
		return e.repairAssocWeightsFn(ctx, ws)
	}
	return e.legacyRepairs.RepairLegacyFullWeightAssocKeys(ctx, ws)
}

// logAssocRepairParked emits the one message an operator must not miss: the
// repair did not complete cleanly, so association decay is parked for the rest
// of this process's life to keep the damaged edges identifiable.
func logAssocRepairParked(reason string, vaults []string, err error) {
	slog.Error("engine: legacy full-weight association repair did not complete cleanly — association decay is PARKED for this process lifetime so the repairable evidence is not destroyed; restart to retry the pass",
		"reason", reason, "vaults", vaults, "err", err)
}

// assocWeightRepairComplete reports whether the one-shot full-weight repair
// pass has finished CLEANLY. runPruneWorker gates association decay on it:
// decaying an unrepaired vault permanently destroys the repair's disambiguator,
// so the ordering is enforced rather than raced. A pass that errored never
// opens this gate — see the failure policy on runLegacyFullWeightAssocRepair.
//
// A nil channel means the engine was constructed without the pass (direct
// struct construction in some tests) — report complete so decay is never
// gated off forever by a channel nobody will close.
func (e *Engine) assocWeightRepairComplete() bool {
	if e.assocWeightRepairDone == nil {
		return true
	}
	select {
	case <-e.assocWeightRepairDone:
		return true
	default:
		return false
	}
}

// defaultAssocWeightRepairDelay returns the startup delay for the repair pass:
// 5s plus jitter. Short on purpose — see runLegacyFullWeightAssocRepair.
func defaultAssocWeightRepairDelay() time.Duration {
	return 5*time.Second + time.Duration(rand.Intn(3))*time.Second
}

// restoreArchivedSupersedesOnce runs restoreArchivedSupersedes for a vault the
// startup pass has swept (0x2E at or above assocWeightRepairVersion: the legacy
// repair comes first) and whose 0x31 mark is below supersedesRestoreVersion,
// then marks it. It is called from decayAllVaults, after the leader gate,
// because what it decides depends on which successors a target has: a
// follower that decided on its own, a replication lag behind the leader, could
// restore an edge the leader leaves archived and fork a target the leader does
// not. The leader decides, and its batches reach the followers. A failure is
// logged and retried on the next decay pass; it never stops decay, which no
// longer touches supersedes edges or overwrites another relation's archive row.
func (e *Engine) restoreArchivedSupersedesOnce(ctx context.Context, vaultName string, ws [8]byte) {
	if e.legacyRepairs == nil {
		return
	}
	swept, err := e.legacyRepairs.GetAssocWeightRepairMark(ctx, ws)
	if err != nil || swept < assocWeightRepairVersion {
		return
	}
	done, err := e.legacyRepairs.GetSupersedesRestoreMark(ctx, ws)
	if err != nil || done >= supersedesRestoreVersion {
		return
	}
	if err := e.restoreArchivedSupersedes(ctx, vaultName, ws); err != nil {
		if ctx.Err() == nil {
			slog.Warn("engine: restoring archived supersedes edges failed, retried on the next decay pass", "vault", vaultName, "err", err)
		}
		return
	}
	if err := e.legacyRepairs.SetSupersedesRestoreMark(ctx, ws, supersedesRestoreVersion); err != nil {
		slog.Warn("engine: archived supersedes restore: write watermark", "vault", vaultName, "err", err)
	}
}

// restoreArchivedSupersedes restores, for one vault, the supersedes edges an
// older binary's decay archived (moved to 0x25). From then on such an edge's
// target looked free: a rival could be linked, and a recall's lazy restore
// then forked the target. Each archived supersedes edge is put back under the
// target's evolve lock (the lock every supersedes link of that target takes)
// when nothing else has taken the target since. When something has, the store
// holds two declarations for one memory, and this changes neither: the row
// stays archived, the other successor stays live and in effect, and a WARN
// names all of them. To keep the archived one instead, a person hard-deletes
// the live one and links the archived one again. A row whose key another
// relation holds stays archived too, and a WARN names it. A row whose source
// was linked to the target again since is already in effect: the row is
// dropped and nothing is written. Nothing live is deleted here.
func (e *Engine) restoreArchivedSupersedes(ctx context.Context, vaultName string, ws [8]byte) error {
	rows, err := e.legacyRepairs.ArchivedSupersedes(ctx, ws)
	if err != nil {
		return err
	}
	var restored, already, held, gone, collided int
	for _, r := range rows {
		mu := e.evolveLock(ws, r.Dst)
		mu.Lock()
		outcome, holders, err := e.legacyRepairs.RestoreArchivedSupersedes(ctx, ws, r.Src, r.Dst)
		mu.Unlock()
		if err != nil {
			return err
		}
		others := make([]string, len(holders))
		for i, h := range holders {
			others[i] = h.String()
		}
		switch outcome {
		case storage.SupersedesRestored:
			restored++
		case storage.SupersedesAlreadyLive:
			already++
			if len(holders) > 0 {
				slog.Warn("engine: a target already has more than one successor, which this restore does not resolve, nothing was deleted",
					"vault", vaultName, "target", r.Dst.String(), "successor", r.Src.String(), "other_successors", strings.Join(others, ","))
			}
		case storage.SupersedesLeftTargetHeld:
			held++
			slog.Warn("engine: an archived supersedes edge was left archived because its target has another successor now, which stays in effect, nothing was deleted",
				"vault", vaultName, "archived_successor", r.Src.String(), "target", r.Dst.String(), "other_successors", strings.Join(others, ","))
		case storage.SupersedesLeftEndpointGone:
			gone++
		case storage.SupersedesLeftCollision:
			collided++
			slog.Warn("engine: an archived supersedes edge was left archived because an edge of another relation holds the key it would be restored at",
				"vault", vaultName, "archived_successor", r.Src.String(), "target", r.Dst.String())
		}
	}
	if len(rows) > 0 {
		slog.Info("engine: archived supersedes edges examined", "vault", vaultName, "restored", restored,
			"already_live", already, "left_target_has_another_successor", held, "left_endpoint_gone", gone,
			"left_key_held_by_another_relation", collided)
	}
	return nil
}
