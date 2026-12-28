package engine

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/scrypster/muninndb/internal/storage"
)

func (e *Engine) StartReembedVault(ctx context.Context, vaultName, modelName string) (*vaultjob.Job, error) {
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

	ws, release, err := e.vaults.Begin(vaultName)
	if err != nil {
		return nil, err
	}
	defer release()

	if !e.store.VaultNameExists(vaultName) {
		return nil, fmt.Errorf("vault %q: %w", vaultName, ErrVaultNotFound)
	}
	mu := e.getVaultMutex(vaultName)
	if !mu.TryLock() {
		return nil, fmt.Errorf("vault %q: %w", vaultName, auth.ErrVaultBusy)
	}

	job, err := e.jobManager.Create("reembed", vaultName, vaultName)
	if err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("reembed: create job: %w", err)
	}
	job.SetTotals(e.store.GetVaultCount(ctx, ws), 0)
	if !e.spawnJob(func() { e.runReembed(job, ws, mu.Unlock) }) {
		mu.Unlock()
		e.jobManager.Fail(job, fmt.Errorf("engine is shutting down"))
	}
	return job, nil
}

func (e *Engine) runReembed(job *vaultjob.Job, ws [8]byte, unlock func()) {
	defer func() {
		if r := recover(); r != nil {
			if storage.IsClosedPanic(r) {
				e.jobManager.Fail(job, fmt.Errorf("engine closed during job"))
				return
			}
			e.jobManager.Fail(job, fmt.Errorf("reembed job panicked: %v", r))
			slog.Error("reembed job panicked", "job_id", job.ID, "vault", job.Source, "panic", r)
		}
	}()

	if err := e.resetEmbeddings(e.stopCtx, job, ws, unlock); err != nil {
		e.jobManager.Fail(job, err)
		return
	}
	if notify, ok := e.onWrite.Load().(func()); ok && notify != nil {
		notify()
	}
	e.jobManager.Complete(job)
}

func (e *Engine) resetEmbeddings(ctx context.Context, job *vaultjob.Job, ws [8]byte, unlock func()) error {
	defer unlock()
	finish, err := e.beginVaultClear(ctx, job.Source, ws, clearEmbeddings)
	if err != nil {
		return err
	}
	defer finish()
	if err := ctx.Err(); err != nil {
		return err
	}
	e.resetTwinVault(ws)
	if err := e.store.ClearHNSWForVault(ws); err != nil {
		return fmt.Errorf("clear HNSW: %w", err)
	}
	cleared, err := e.store.ClearEmbedFlagsForVault(ctx, ws)
	job.CopyCurrent.Store(cleared)
	if err != nil {
		return fmt.Errorf("clear embed flags: %w", err)
	}
	if err := e.store.SetEmbedModel(ws, ""); err != nil {
		return fmt.Errorf("clear embed model: %w", err)
	}
	return nil
}
