package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
)

func (rp *RetroactiveProcessor) embedBatch(ctx context.Context, generations map[[8]byte]uint64, embedder EmbedPlugin, batch []pendingEngram) batchProgress {
	guards := make(map[[8]byte]*retroactiveVaultGuard)
	live := batch[:0]
	for _, item := range batch {
		ws := item.ref.WS
		guard, seen := guards[ws]
		if !seen {
			guard, _ = rp.lockCurrentVault(ws, generations)
			guards[ws] = guard
			if guard != nil {
				defer guard.release()
			}
		}
		if guard != nil {
			live = append(live, item)
		}
	}
	progress := batchProgress{}
	if len(live) > 0 {
		texts := make([]string, len(live))
		for i, item := range live {
			texts[i] = item.eng.Concept + " " + item.eng.Content
		}
		rp.embedTexts(ctx, embedder, live, texts, &progress)
	}
	progress.stop = progress.stop || len(live) != len(batch)
	return progress
}

func (rp *RetroactiveProcessor) embedTexts(ctx context.Context, embedder EmbedPlugin, items []pendingEngram, texts []string, progress *batchProgress) {
	if ctx.Err() != nil {
		progress.stop = true
		return
	}
	vectors, err := embedder.Embed(ctx, texts)
	if err != nil {
		providerErr, ok := errors.AsType[*ProviderError](err)
		if !ok || !providerErr.IsPermanentContent() || providerErr.StatusCode == http.StatusNotFound {
			slog.Warn("retroactive processor: embedding batch left pending", "provider", embedder.Name(), "count", len(items), "error", err)
			progress.failed += len(items)
			progress.stop = true
			return
		}
		if len(items) == 1 {
			id := items[0].ref.ID
			slog.Warn("retroactive processor: embedding input rejected", "engram_id", id.String(), "error", err)
			if flagErr := rp.store.SetDigestFlag(ctx, id, DigestEmbedFailed); flagErr != nil {
				slog.Warn("retroactive processor: cannot record rejected input", "engram_id", id.String(), "error", flagErr)
			}
			progress.failed++
			return
		}
		middle := len(items) / 2
		rp.embedTexts(ctx, embedder, items[:middle], texts[:middle], progress)
		if !progress.stop {
			rp.embedTexts(ctx, embedder, items[middle:], texts[middle:], progress)
		}
		return
	}
	dim := embedder.Dimension()
	if dim <= 0 || len(vectors)%len(items) != 0 || len(vectors)/len(items) != dim {
		slog.Warn("retroactive processor: invalid embedding batch shape", "dimension", dim, "inputs", len(items), "values", len(vectors))
		progress.failed += len(items)
		progress.stop = true
		return
	}
	for i, item := range items {
		vec := vectors[i*dim : (i+1)*dim]
		if err := rp.storeEmbedding(ctx, item, vec); err != nil {
			slog.Warn("retroactive processor: embedding left pending", "engram_id", item.ref.ID.String(), "error", err)
			progress.failed++
			continue
		}
		progress.completed++
	}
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
	return rp.store.SetDigestFlag(ctx, item.ref.ID, rp.flagBit)
}
