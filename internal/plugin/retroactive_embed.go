package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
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
	vectors, err := embedder.Embed(ctx, texts)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		providerErr, ok := errors.AsType[*ProviderError](err)
		if !ok || !providerErr.IsPermanentContent() {
			return err
		}
		if len(items) > 1 {
			middle := len(items) / 2
			if err := rp.embedTexts(ctx, embedder, items[:middle], texts[:middle], progress); err != nil {
				return err
			}
			return rp.embedTexts(ctx, embedder, items[middle:], texts[middle:], progress)
		}
		if providerErr.StatusCode == http.StatusBadRequest && progress.completed == 0 && progress.failed == 0 {
			if err := probeEmbed(ctx, embedder); err != nil {
				return err
			}
		}
		ref := items[0].ref
		slog.Warn("retroactive processor: embedding input rejected", "engram_id", ref.ID.String(), "error", err)
		if flagErr := rp.store.SetDigestFlag(ctx, ref, DigestEmbedFailed); flagErr != nil {
			slog.Warn("retroactive processor: cannot record rejected input", "engram_id", ref.ID.String(), "error", flagErr)
		} else {
			progress.latched++
		}
		progress.failed++
		return nil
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
	return rp.store.SetDigestFlag(ctx, item.ref, rp.flagBit)
}
