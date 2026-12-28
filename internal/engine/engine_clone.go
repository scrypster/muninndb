package engine

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
)

func (e *Engine) createVaultJob(ctx context.Context, operation, source, target string) (*vaultjob.Job, error) {
	if operation != "import" {
		_, release, err := e.vaults.Begin(source)
		if err != nil {
			return nil, err
		}
		defer release()
		if !e.store.VaultNameExists(source) {
			return nil, fmt.Errorf("source vault %q: %w", source, ErrVaultNotFound)
		}
	}
	if operation == "merge" {
		_, release, err := e.vaults.Begin(target)
		if err != nil {
			return nil, err
		}
		defer release()
		if !e.store.VaultNameExists(target) {
			return nil, fmt.Errorf("target vault %q: %w", target, ErrVaultNotFound)
		}
		return e.jobManager.Create(operation, source, target)
	}
	release := e.vaults.TryReserve(target)
	if release == nil {
		return nil, ErrVaultNameCollision
	}
	defer release()
	keyed, err := e.authStore.HasVaultCredentials(target)
	if err != nil {
		return nil, err
	}
	if keyed {
		return nil, ErrVaultNameCollision
	}
	created, err := e.store.CreateVaultIfAbsent(target, nil)
	if err != nil {
		return nil, err
	}
	if !created {
		return nil, fmt.Errorf("target vault %q: %w", target, ErrVaultNameCollision)
	}
	job, err := e.jobManager.Create(operation, source, target)
	if err != nil {
		if cleanupErr := e.store.DeleteVaultNameOnly(ctx, target, e.store.VaultPrefix(target)); cleanupErr != nil {
			slog.Error("vault job: failed to remove reserved name", "vault", target, "err", cleanupErr)
		}
	}
	return job, err
}

// StartClone starts an async job to clone sourceVault to a new vault named newName.
// Returns the job immediately (202 pattern). The clone runs in a background goroutine.
// Returns an error if sourceVault does not exist or newName already exists.
func (e *Engine) StartClone(ctx context.Context, sourceVault, newName string) (*vaultjob.Job, error) {
	if err := e.refuseWrite(ctx); err != nil {
		return nil, err
	}
	if !e.beginVaultOp() {
		return nil, fmt.Errorf("engine is shutting down")
	}
	defer e.endVaultOp()

	job, err := e.createVaultJob(ctx, "clone", sourceVault, newName)
	if err != nil {
		return nil, fmt.Errorf("start clone: %w", err)
	}
	wsTarget := e.store.VaultPrefix(newName)
	// ResolveVaultPrefix to handle renamed source vaults (ws ≠ siphash(currentName)).
	wsSource := e.store.ResolveVaultPrefix(sourceVault)

	// Count engrams in source to set CopyTotal/IndexTotal for progress tracking.
	sourceCount := e.store.GetVaultCount(ctx, wsSource)
	job.CopyTotal = sourceCount
	job.IndexTotal = sourceCount

	if !e.spawnJob(func() { e.runClone(job, wsSource, wsTarget, newName) }) {
		e.jobManager.Fail(job, fmt.Errorf("engine is shutting down"))
		// Do NOT call DeleteVaultNameOnly here: the engine is shutting down and
		// Pebble may already be closed, which would panic. The orphaned vault name
		// entry is harmless — it does not survive a restart because vault names are
		// re-scanned from storage on Open, and an incomplete clone target with no
		// engrams will simply appear as an empty vault.
		return job, nil // job is already failed; return it so the caller can report the job_id
	}
	return job, nil
}

func (e *Engine) runClone(job *vaultjob.Job, wsSource, wsTarget [8]byte, newName string) {
	// I1: Use engine lifecycle context so the goroutine exits when Stop() is called.
	ctx := e.stopCtx

	// Panic recovery: if goroutine panics, ensure running counter is decremented.
	defer func() {
		if r := recover(); r != nil {
			// Swallow closed-DB panics — can occur if the 30s Stop() timeout
			// expires and Pebble is closed before this goroutine exits.
			if storage.IsClosedPanic(r) {
				e.jobManager.Fail(job, fmt.Errorf("engine closed during job"))
				return
			}
			e.jobManager.Fail(job, fmt.Errorf("vault job panicked: %v", r))
			slog.Error("clone job panicked", "job_id", job.ID, "source_vault", wsSource, "target_vault", newName, "panic", r)
		}
	}()

	// Phase 1: Copy data via storage layer.
	// I8: SetClearing(wsTarget) removed — reindexVault writes are idempotent
	// last-write-wins KV ops; duplicate FTS posting list entries are harmless.
	copied, err := e.store.CloneVaultData(ctx, wsSource, wsTarget, func(n int64) {
		job.CopyCurrent.Store(n)
	})
	if err != nil {
		e.jobManager.Fail(job, fmt.Errorf("copy phase: %w", err))
		return
	}
	job.CopyCurrent.Store(copied)

	// Phase 2: Re-index FTS and HNSW for target vault.
	job.SetPhase(vaultjob.PhaseIndexing)
	if err := e.reindexVault(ctx, wsTarget, job); err != nil {
		e.jobManager.Fail(job, fmt.Errorf("index phase: %w", err))
		return
	}

	// Update global engram count.
	e.engramCount.Add(copied)

	e.jobManager.Complete(job)
}

// reindexVault scans all engrams in a vault and rebuilds FTS, HNSW, and the
// 0x22 LastAccess index. job may be nil (no progress tracking).
//
// The 0x22 rebuild closes #811: prefix.LastAccess is not in clone.go's
// vaultScopedSwapPrefixes, so neither CloneVaultData nor MergeVaultData
// carries it, and where_left_off was permanently blind in a cloned or merged
// vault for every engram that predates the operation. This is the correct
// place to rebuild it — reindexVault already scans every engram in the
// target vault to rebuild FTS/HNSW, and by the time it runs each engram's
// LastAccess is the REWRITTEN value (clone resets AccessCount but carries
// LastAccess forward as of #810/#835; merge preserves it as-is), never the
// pre-#810 1754 sentinel that would otherwise sort first in the index. Safe
// to run unconditionally, including on a target vault's pre-existing engrams
// (merge scans those too): WriteLastAccessEntry with prevMillis=0 only Sets
// the current key, and an engram whose 0x22 entry already matches its current
// LastAccess re-Sets the identical key — a no-op, not a duplicate.
func (e *Engine) reindexVault(ctx context.Context, ws [8]byte, job *vaultjob.Job) error {
	var indexed int64

	err := e.store.ScanEngrams(ctx, ws, func(eng *storage.Engram) error {
		// Submit FTS re-index job to the async worker.
		// The worker checks clearingVaults internally — since we set clearing=true
		// before copying and clear it after indexing, we bypass the clearing guard
		// by calling the underlying fts.Index directly here.
		if e.fts != nil {
			if err := e.fts.IndexEngram(ws, [16]byte(eng.ID), eng.Concept, eng.CreatedBy, eng.Content, eng.Tags); err != nil {
				slog.Warn("reindex: FTS index failed for engram", "id", eng.ID, "err", err)
			}
		}

		// HNSW re-index (only if engram has an embedding).
		if e.hnswRegistry != nil && len(eng.Embedding) > 0 {
			if err := e.hnswRegistry.Insert(ctx, ws, [16]byte(eng.ID), eng.Embedding); err != nil {
				slog.Warn("reindex: HNSW insert failed for engram", "id", eng.ID, "err", err)
			}
		}

		// 0x22 LastAccess index rebuild (#811).
		if !eng.LastAccess.IsZero() {
			if err := e.store.WriteLastAccessEntry(ctx, ws, eng.ID, 0, eng.LastAccess.UnixMilli()); err != nil {
				slog.Warn("reindex: LastAccess index rebuild failed for engram", "id", eng.ID, "err", err)
			}
		}

		indexed++
		if job != nil {
			job.IndexCurrent.Store(indexed)
		}
		return nil
	})
	return err
}

// StartMerge starts an async job to merge sourceVault into targetVault.
// If deleteSource is true, the source vault is deleted after the merge completes.
// Returns an error if source and target are the same, or if either vault does not exist.
func (e *Engine) StartMerge(ctx context.Context, sourceVault, targetVault string, deleteSource bool) (*vaultjob.Job, error) {
	if err := e.refuseWrite(ctx); err != nil {
		return nil, err
	}
	if !e.beginVaultOp() {
		return nil, fmt.Errorf("engine is shutting down")
	}
	defer e.endVaultOp()

	if sourceVault == targetVault {
		return nil, fmt.Errorf("source and target vault must be different")
	}

	job, err := e.createVaultJob(ctx, "merge", sourceVault, targetVault)
	if err != nil {
		return nil, fmt.Errorf("start merge: %w", err)
	}

	// Both source and target are existing vaults — use ResolveVaultPrefix so
	// renamed vaults (ws ≠ siphash(currentName)) merge correctly.
	wsSource := e.store.ResolveVaultPrefix(sourceVault)
	wsTarget := e.store.ResolveVaultPrefix(targetVault)

	sourceCount := e.store.GetVaultCount(ctx, wsSource)
	job.CopyTotal = sourceCount
	job.IndexTotal = sourceCount

	if !e.spawnJob(func() { e.runMerge(job, wsSource, wsTarget, sourceVault, targetVault, deleteSource) }) {
		e.jobManager.Fail(job, fmt.Errorf("engine is shutting down"))
		return job, nil // job is already failed; return it so the caller can report the job_id
	}
	return job, nil
}

func (e *Engine) runMerge(job *vaultjob.Job, wsSource, wsTarget [8]byte, sourceVault, targetVault string, deleteSource bool) {
	// I1: Use engine lifecycle context so the goroutine exits when Stop() is called.
	ctx := e.stopCtx

	// Panic recovery: if goroutine panics, ensure running counter is decremented.
	defer func() {
		if r := recover(); r != nil {
			// Swallow closed-DB panics — can occur if the 30s Stop() timeout
			// expires and Pebble is closed before this goroutine exits.
			if storage.IsClosedPanic(r) {
				e.jobManager.Fail(job, fmt.Errorf("engine closed during job"))
				return
			}
			e.jobManager.Fail(job, fmt.Errorf("vault job panicked: %v", r))
			slog.Error("merge job panicked", "job_id", job.ID, "source_vault", sourceVault, "target_vault", targetVault, "panic", r)
		}
	}()

	// Phase 1: Merge data via storage layer.
	// I8: SetClearing(wsTarget) removed — reindexVault writes are idempotent
	// last-write-wins KV ops; duplicate FTS posting list entries are harmless.
	merged, err := e.store.MergeVaultData(ctx, wsSource, wsTarget, func(n int64) {
		job.CopyCurrent.Store(n)
	})
	if err != nil {
		e.jobManager.Fail(job, fmt.Errorf("merge phase: %w", err))
		return
	}
	job.CopyCurrent.Store(merged)

	// Phase 2: Re-index FTS and HNSW for target vault.
	job.SetPhase(vaultjob.PhaseIndexing)
	if err := e.reindexVault(ctx, wsTarget, job); err != nil {
		e.jobManager.Fail(job, fmt.Errorf("index phase: %w", err))
		return
	}

	// Update global engram count with newly merged engrams.
	// Known limitation: if concurrent writes arrived at the source vault during
	// the merge window, DeleteVault (below) will subtract a higher vault count than
	// we add here, transiently depressing engramCount. ClearVault's floor guard
	// prevents going negative. The imprecision resolves on the next write or Stat call.
	e.engramCount.Add(merged)

	// Optionally delete the source vault after merge.
	if deleteSource {
		deleteCtx := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			deleteCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		if err := e.deleteVault(deleteCtx, sourceVault, job); err != nil {
			e.jobManager.Fail(job, fmt.Errorf("post-merge source cleanup: %w", err))
			slog.Warn("post-merge source vault deletion failed; source vault still exists",
				"vault", sourceVault, "err", err)
			return
		}
	}

	e.jobManager.Complete(job)
}

// GetVaultJob returns the job with the given ID, or (nil, false) if not found.
func (e *Engine) GetVaultJob(jobID string) (*vaultjob.Job, bool) {
	return e.jobManager.Get(jobID)
}

// ftsIndexEngram is a helper that calls fts.Index.IndexEngram directly,
// bypassing the async worker. Used during re-index to avoid the clearing guard.
func ftsIndexEngram(idx interface {
	IndexEngram(ws [8]byte, id [16]byte, concept, createdBy, content string, tags []string) error
}, ws [8]byte, eng *storage.Engram) {
	_ = idx.IndexEngram(ws, [16]byte(eng.ID), eng.Concept, eng.CreatedBy, eng.Content, eng.Tags)
}

// ensure fts import is used (IndexJob is referenced only via worker.Submit in engine.go)
var _ = fts.IndexJob{}
