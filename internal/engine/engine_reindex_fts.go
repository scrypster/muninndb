package engine

import (
	"context"
	"fmt"
)

func (e *Engine) ReindexFTSVault(ctx context.Context, vaultName string) (int64, error) {
	if err := e.refuseWrite(ctx); err != nil {
		return 0, err
	}
	if !e.beginVaultOp() {
		return 0, fmt.Errorf("engine is shutting down")
	}
	defer e.endVaultOp()

	opCtx, stop := e.vaultOpContext(ctx)
	defer stop()

	ws, release, err := e.vaults.BeginReset(vaultName)
	if err != nil {
		return 0, fmt.Errorf("reindex-fts: %w", err)
	}
	defer release()

	mu := e.getVaultMutex(vaultName)
	mu.Lock()
	defer mu.Unlock()
	if e.jobManager != nil && e.jobManager.HasActiveJobUsing(vaultName, nil) {
		return 0, ErrVaultJobActive
	}
	if err := e.ensureVaultRegistered(vaultName, ws); err != nil {
		return 0, fmt.Errorf("reindex-fts: %w", err)
	}

	defer e.invalidateKeywordCoverage(ws)
	return e.store.RebuildFTS(opCtx, ws)
}
