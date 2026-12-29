package engine

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/metrics"
	"github.com/scrypster/muninndb/internal/storage"
)

// ReindexFTSVault clears all FTS posting lists for the named vault and rebuilds
// them using the current (Porter2-stemmed) tokenizer. Sets the FTS schema version
// marker (0x1B key) to 1 upon successful completion so dual-path fallback can be
// skipped for this vault in future queries.
//
// Returns the number of engrams re-indexed, or an error.
//
// NOTE: This method does NOT rebuild HNSW embeddings — it is FTS-only.
// The vault must exist in the registered name list or ErrVaultNotFound is returned.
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

	if e.ftsWorker != nil {
		if err := e.ftsWorker.FlushVault(opCtx, ws); err != nil {
			return 0, fmt.Errorf("reindex-fts: wait for keyword index: %w", err)
		}
	}

	defer e.invalidateKeywordCoverage(ws)
	if e.fts != nil {
		defer e.fts.InvalidateVault(ws)
	}

	if native, ok := e.store.(interface {
		RebuildFTS(context.Context, [8]byte) (int64, error)
	}); ok {
		return native.RebuildFTS(opCtx, ws)
	}
	legacy, ok := e.store.(interface {
		ClearFTSKeys([8]byte) error
		SetFTSVersionMarker([8]byte, byte) error
	})
	if !ok {
		return 0, fmt.Errorf("reindex-fts: missing index writer")
	}
	if err := legacy.ClearFTSKeys(ws); err != nil {
		return 0, fmt.Errorf("reindex-fts: clear keys: %w", err)
	}

	var indexed int64
	batch := make([]fts.BatchEntry, 0, fts.MaxBatchDocs)
	batchBytes := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := e.fts.IndexBatch(ws, batch, false); err != nil {
			slog.Warn("reindex-fts: IndexBatch failed", "vault", vaultName, "count", len(batch), "err", err)
			metrics.FTSIndexFailures.WithLabelValues(vaultName).Add(float64(len(batch)))
			return err
		}
		indexed += int64(len(batch))
		clear(batch)
		batch = batch[:0]
		batchBytes = 0
		return nil
	}

	scanErr := e.store.ScanEngramRecords(opCtx, ws, func(eng *storage.Engram) error {
		if e.fts == nil {
			indexed++
			return nil
		}
		doc := fts.Document{Concept: eng.Concept, CreatedBy: eng.CreatedBy, Content: eng.Content, Tags: eng.Tags}
		docBytes := doc.TextBytes()
		if len(batch) > 0 && (len(batch) >= fts.MaxBatchDocs || batchBytes+docBytes > fts.MaxBatchBytes) {
			if err := flush(); err != nil {
				return err
			}
		}
		batch = append(batch, fts.BatchEntry{
			ID:        [16]byte(eng.ID),
			Doc:       doc,
			CountOnly: eng.State == storage.StateSoftDeleted && !activation.CarriesSupersessionSignature(eng),
		})
		batchBytes += docBytes
		return nil
	})
	if scanErr != nil {
		return indexed, fmt.Errorf("reindex-fts: scan engrams: %w", scanErr)
	}
	if err := flush(); err != nil {
		return indexed, fmt.Errorf("reindex-fts: index batch: %w", err)
	}

	if err := legacy.SetFTSVersionMarker(ws, 0x01); err != nil {
		return indexed, fmt.Errorf("reindex-fts: set version marker: %w", err)
	}

	slog.Info("reindex-fts: complete", "vault", vaultName, "engrams", indexed)
	return indexed, nil
}
