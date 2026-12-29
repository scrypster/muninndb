package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"

	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func (rp *RetroactiveProcessor) embedBatch(ctx context.Context, embedder EmbedPlugin, batch []pendingEngram) batchProgress {
	guards := make(map[[8]byte]*retroactiveVaultGuard)
	live := make([]pendingEngram, 0, len(batch))
	texts := make([]string, 0, len(batch))
	for _, item := range batch {
		ws := item.ref.WS
		guard, seen := guards[ws]
		if !seen {
			guard, _ = rp.lockCurrentVault(ws)
			guards[ws] = guard
			if guard != nil {
				defer guard.release()
			}
		}
		if guard != nil {
			live = append(live, item)
			texts = append(texts, item.eng.Concept+" "+item.eng.Content)
		}
	}
	progress := batchProgress{}
	if len(live) != len(batch) {
		progress.state = passInvalidated
	}
	if len(live) == 0 {
		return progress
	}
	if err := rp.embedTexts(ctx, embedder, live, texts, &progress); err != nil {
		if ctx.Err() != nil {
			progress.state = passInvalidated
			return progress
		}
		if provider.IsStateError(err) {
			var se *provider.StateError
			if errors.As(err, &se) && se.State == provider.StatePausedOperatorAction {
				progress.failed = len(live) - progress.completed
				progress.state = passPaused
				return progress
			}
		}
		if rp.manager != nil && rp.manager.State() == provider.StatePausedOperatorAction {
			progress.failed = len(live) - progress.completed
			progress.state = passPaused
			return progress
		}
		slog.Warn("retroactive processor: embedding batch left pending", "provider", embedder.Name(), "count", len(live), "error", err)
		progress.failed = len(live) - progress.completed
		progress.state = passFailed
	}
	return progress
}

func (rp *RetroactiveProcessor) embedTexts(ctx context.Context, embedder EmbedPlugin, items []pendingEngram, texts []string, progress *batchProgress) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var epoch provider.AdmissionEpoch
	if rp.manager != nil {
		epoch = rp.manager.AdmissionEpoch()
	}

	vectors, err := embedder.Embed(ctx, texts)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if provider.IsStateError(err) {
			return err
		}
		if rp.manager != nil {
			if outcome, alreadyObserved := provider.ObservedBy(err, rp.manager); alreadyObserved {
				if outcome.Disposition == provider.DispositionOperatorAction ||
					outcome.Disposition == provider.DispositionRateLimited ||
					outcome.Disposition == provider.DispositionTransient {
					rp.clearPending400()
				}
				return err
			}
		}
		providerErr, ok := errors.AsType[*ProviderError](err)
		if !ok {
			if rp.manager != nil {
				outcome := rp.manager.ObserveItemError(ctx, epoch, "", err)
				if outcome.Disposition == provider.DispositionOperatorAction {
					rp.clearPending400()
				}
			}
			return err
		}
		if !providerErr.IsPermanentContent() {
			if rp.manager != nil {
				rp.manager.ObserveItemError(ctx, epoch, "", providerErr)
			}
			rp.clearPending400()
			return err
		}
		if len(items) > 1 {
			middle := len(items) / 2
			if err := rp.embedTexts(ctx, embedder, items[:middle], texts[:middle], progress); err != nil {
				return err
			}
			return rp.embedTexts(ctx, embedder, items[middle:], texts[middle:], progress)
		}

		item := items[0]
		id := item.ref.ID
		inputHash := storage.EnrichmentInputHash(item.eng)
		if rp.manager != nil {
			itemKey := rp.recordPending400(item.ref, DigestEmbed, inputHash, item.eng.UpdatedAt, epoch)
			outcome := rp.manager.ObserveItemError(ctx, epoch, itemKey, providerErr)
			switch outcome.Disposition {
			case provider.DispositionOperatorAction:
				rp.clearPending400()
				return &provider.StateError{
					Name:       embedder.Name(),
					State:      provider.StatePausedOperatorAction,
					StatusCode: outcome.Classification.StatusCode,
					Reason:     outcome.Classification.Reason,
				}
			case provider.DispositionRateLimited, provider.DispositionTransient:
				rp.clearPending400()
				return err
			case provider.DispositionDefer400:
				slog.Warn("retroactive processor: embedding 400 deferred pending confirmation", "engram_id", id.String(), "error", err)
				progress.failed++
				return nil
			case provider.DispositionPermanentContent:
				slog.Warn("retroactive processor: embedding input rejected", "engram_id", id.String(), "error", err)
				progress.latched += rp.latchConfirmedItems(ctx, outcome.ConfirmedItems, DigestEmbedFailed)
				progress.failed++
				return nil
			}
		}

		slog.Warn("retroactive processor: embedding input rejected", "engram_id", id.String(), "error", err)
		if fs, ok := rp.store.(StageFailureStore); ok {
			flagErr := fs.MarkDigestStageFailed(ctx, item.ref, DigestEmbed, inputHash, item.eng.UpdatedAt)
			if flagErr == nil {
				progress.latched++
			} else if !errors.Is(flagErr, storage.ErrNotFound) && !errors.Is(flagErr, ErrEnrichmentSupersededDeleted) && !errors.Is(flagErr, mbp.ErrNotLeader) {
				slog.Warn("retroactive processor: cannot record rejected input", "engram_id", id.String(), "error", flagErr)
			}
		} else if flagErr := rp.store.SetDigestFlag(ctx, item.ref, DigestEmbedFailed); flagErr != nil {
			slog.Warn("retroactive processor: cannot record rejected input", "engram_id", id.String(), "error", flagErr)
		} else {
			progress.latched++
		}
		progress.failed++
		return nil
	}

	if rp.manager != nil {
		if confirmed := rp.manager.RecordSuccess(epoch); len(confirmed) > 0 {
			progress.latched += rp.latchConfirmedItems(ctx, confirmed, DigestEmbedFailed)
		}
	}

	dim := embedder.Dimension()
	if dim <= 0 || len(vectors)%len(items) != 0 || len(vectors)/len(items) != dim {
		return fmt.Errorf("invalid embedding batch: %d values for %d inputs of dimension %d", len(vectors), len(items), dim)
	}
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		vec := vectors[i*dim : (i+1)*dim]
		if err := rp.storeEmbedding(ctx, item, vec); err != nil {
			if errors.Is(err, storage.ErrNotFound) || errors.Is(err, ErrEnrichmentSupersededDeleted) {
				slog.Debug("retroactive processor: embedding skipped (superseded_deleted)", "engram_id", item.ref.ID.String())
				continue
			}
			if errors.Is(err, mbp.ErrNotLeader) {
				progress.state = passInvalidated
				return nil
			}
			slog.Warn("retroactive processor: embedding left pending", "engram_id", item.ref.ID.String(), "error", err)
			progress.failed++
			continue
		}
		progress.completed++
	}
	return nil
}

func (rp *RetroactiveProcessor) storeEmbedding(ctx context.Context, item pendingEngram, vec []float32) error {
	nonzero := false
	for _, v := range vec {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return errors.New("embedding contains non-finite values")
		}
		nonzero = nonzero || v != 0
	}
	if !nonzero {
		return errors.New("embedding contains only zeros")
	}
	inputHash := storage.EnrichmentInputHash(item.eng)
	if aes, ok := rp.store.(AtomicEmbeddingStore); ok {
		applied, err := aes.ApplyEmbeddingAtomic(ctx, item.ref, vec, rp.flagBit, inputHash)
		if err != nil {
			if applied && errors.Is(err, ErrEmbeddingIndexDeferred) {
				slog.Warn("retroactive processor: embedding committed durably; HNSW index will reload from storage",
					"engram_id", item.ref.ID.String(), "error", err)
			} else {
				return err
			}
		}
		if !applied {
			return nil
		}
		if rp.onEmbed != nil {
			rp.onEmbed(item.ref.WS, item.eng, append([]float32(nil), vec...))
		}
		if rp.onEmbedded != nil {
			rp.onEmbedded(item.ref.WS, item.eng, append([]float32(nil), vec...))
		}
		return nil
	}
	if err := rp.store.UpdateEmbedding(ctx, item.ref, vec); err != nil {
		return fmt.Errorf("store vector: %w", err)
	}
	if err := rp.store.HNSWInsert(ctx, item.ref, vec); err != nil {
		return fmt.Errorf("index vector: %w", err)
	}
	if rp.onEmbed != nil {
		rp.onEmbed(item.ref.WS, item.eng, append([]float32(nil), vec...))
	}
	if rp.onEmbedded != nil {
		rp.onEmbedded(item.ref.WS, item.eng, append([]float32(nil), vec...))
	}
	if err := rp.store.AutoLinkByEmbedding(ctx, item.ref, vec); err != nil {
		slog.Warn("retroactive processor: linking failed", "engram_id", item.ref.ID.String(), "error", err)
	}
	if fs, ok := rp.store.(StageFailureStore); ok {
		return fs.SetDigestFlagIfLive(ctx, item.ref, rp.flagBit, inputHash)
	}
	return rp.store.SetDigestFlag(ctx, item.ref, rp.flagBit)
}
