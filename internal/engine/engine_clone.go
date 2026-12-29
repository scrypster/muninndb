package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/types"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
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
		unlock, err := e.lockVaultForJob(target)
		if err != nil {
			return nil, err
		}
		defer unlock()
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
	created, err := e.store.CreateEmptyVault(target)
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
	return e.startVaultCopy(ctx, "clone", sourceVault, newName, false)
}

func (e *Engine) StartMerge(ctx context.Context, sourceVault, targetVault string, deleteSource bool) (*vaultjob.Job, error) {
	return e.startVaultCopy(ctx, "merge", sourceVault, targetVault, deleteSource)
}

func (e *Engine) startVaultCopy(ctx context.Context, operation, source, target string, deleteSource bool) (*vaultjob.Job, error) {
	if err := e.refuseWrite(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !e.beginVaultOp() {
		return nil, fmt.Errorf("engine is shutting down")
	}
	defer e.endVaultOp()
	if operation == "merge" && source == target {
		return nil, fmt.Errorf("source and target vault must be different")
	}
	job, err := e.createVaultJob(ctx, operation, source, target)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", operation, err)
	}
	wsSource := e.store.ResolveVaultPrefix(source)
	wsTarget := e.store.ResolveVaultPrefix(target)
	sourceCount := e.store.GetVaultCount(ctx, wsSource)
	job.SetTotals(sourceCount, sourceCount+e.store.GetVaultCount(ctx, wsTarget))
	if !e.spawnJob(func() { e.runVaultCopy(e.stopCtx, job, wsSource, wsTarget, deleteSource) }) {
		e.jobManager.Fail(job, fmt.Errorf("engine is shutting down"))
	}
	return job, nil
}

func (e *Engine) runVaultCopy(ctx context.Context, job *vaultjob.Job, source, target [8]byte, deleteSource bool) {
	defer func() {
		if r := recover(); r != nil {
			if storage.IsClosedPanic(r) {
				e.jobManager.Fail(job, fmt.Errorf("engine closed during job"))
				return
			}
			e.jobManager.Fail(job, fmt.Errorf("vault job panicked: %v", r))
			slog.Error("vault copy panicked", "job_id", job.ID, "source_vault", job.Source, "target_vault", job.Target, "panic", r)
		}
	}()
	if err := e.copyVault(ctx, job, source, target, deleteSource); err != nil {
		if errors.Is(err, v2.ErrStoreClosed) {
			err = errors.New("engine closed during job")
		}
		e.jobManager.Fail(job, err)
		return
	}
	e.jobManager.Complete(job)
	if e.semantic != nil {
		e.semantic.wake(job.Target)
	}
}

func (e *Engine) copyVault(ctx context.Context, job *vaultjob.Job, source, target [8]byte, deleteSource bool) error {
	if deleteSource {
		release, err := e.reserveVaultDeletion(ctx, job.Source, job)
		if err != nil {
			return err
		}
		defer release()
	}
	if err := e.refuseNonLeaderWrite(); err != nil {
		return err
	}
	copyData := e.store.CloneVaultData
	if job.Operation == "merge" {
		copyData = e.store.MergeVaultData
		if e.hnswRegistry != nil {
			width, err := e.store.VaultEmbedDimOnDisk(source)
			if err != nil {
				return err
			}
			if width > 0 {
				if err := types.CheckDim(e.hnswRegistry.VaultEmbedDim(target), width); err != nil {
					return err
				}
			}
		}
	}
	copied, err := copyData(ctx, source, target, job.CopyCurrent.Store)
	if err != nil {
		return fmt.Errorf("%s phase: %w", job.Operation, err)
	}
	if err := e.reindexVault(ctx, target, job, copied); err != nil {
		return fmt.Errorf("index phase: %w", err)
	}
	if deleteSource {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.refuseNonLeaderWrite(); err != nil {
			return err
		}
		if err := e.clearVault(ctx, job.Source, true); err != nil {
			return fmt.Errorf("post-merge source cleanup: %w", err)
		}
	}
	return nil
}

func (e *Engine) reindexVault(ctx context.Context, ws [8]byte, job *vaultjob.Job, copied int64) error {
	job.CopyCurrent.Store(copied)
	job.SetTotals(copied, e.store.GetVaultCount(ctx, ws))
	job.SetPhase(vaultjob.PhaseIndexing)
	defer e.invalidateKeywordCoverage(ws)
	if e.fts != nil {
		defer e.fts.InvalidateVault(ws)
	}
	ctx, snapshot, err := e.store.ReadSnapshot(ctx, ws)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	if e.ftsWorker != nil {
		wait, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := e.ftsWorker.FlushVault(wait, ws); err != nil {
			return err
		}
	}
	var indexed int64
	var ftsBatch []fts.BatchEntry
	ftsBatchBytes := 0
	flushFTS := func() error {
		if len(ftsBatch) == 0 {
			return nil
		}
		if err := e.fts.IndexBatch(ws, ftsBatch, true); err != nil {
			return fmt.Errorf("index text batch: %w", err)
		}
		clear(ftsBatch)
		ftsBatch = ftsBatch[:0]
		ftsBatchBytes = 0
		return nil
	}
	err = e.store.ScanEngrams(ctx, ws, func(eng *storage.Engram) error {
		if e.fts != nil && (eng.State != storage.StateSoftDeleted || activation.CarriesSupersessionSignature(eng)) {
			doc := fts.Document{Concept: eng.Concept, CreatedBy: eng.CreatedBy, Content: eng.Content, Tags: eng.Tags}
			found, err := e.fts.HasPostings(ws, eng.ID, doc)
			if err != nil {
				return fmt.Errorf("check postings for %s: %w", eng.ID, err)
			}
			if !found {
				docBytes := doc.TextBytes()
				if len(ftsBatch) > 0 && (len(ftsBatch) >= fts.MaxBatchDocs || ftsBatchBytes+docBytes > fts.MaxBatchBytes) {
					if err := flushFTS(); err != nil {
						return err
					}
				}
				ftsBatch = append(ftsBatch, fts.BatchEntry{ID: eng.ID, Doc: doc})
				ftsBatchBytes += docBytes
			}
		}
		if e.hnswRegistry != nil && len(eng.Embedding) > 0 {
			if err := e.hnswRegistry.InsertMissing(ctx, ws, eng.ID, eng.Embedding); err != nil {
				return fmt.Errorf("index vector for %s: %w", eng.ID, err)
			}
		}

		indexed++
		job.IndexCurrent.Store(indexed)
		return nil
	})
	if err == nil {
		err = flushFTS()
	}
	if err == nil {
		job.SetTotals(copied, indexed)
	}
	return err
}

// GetVaultJob returns the job with the given ID, or (nil, false) if not found.
func (e *Engine) GetVaultJob(jobID string) (*vaultjob.Job, bool) {
	return e.jobManager.Get(jobID)
}
