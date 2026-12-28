package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/engine/circuit"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
)

// errLLMFailed is an unexported sentinel wrapping errors that originate from
// the LLM call itself (bad output, nil result, parse error). It signals a
// permanent failure for the engram — distinct from transient failures (circuit
// open, context cancelled) and storage errors (persistence after a successful
// LLM call). Only the enrich path uses this sentinel.
var errLLMFailed = errors.New("enrich: llm call failed")

// pollInterval is how often the processor checks for newly written, unembedded engrams.
const pollInterval = 3 * time.Second

// maxBatchSize caps the number of engrams processed in a single pass.
// This bounds iterator lifetime during bulk imports and keeps the hot path
// responsive; any remaining unprocessed engrams are picked up on the next tick.
const maxBatchSize = 1000

// maxBackoff is the upper bound for exponential back-off when the store
// returns persistent errors on CountWithoutFlag / ScanWithoutFlag.
const maxBackoff = 5 * time.Minute

// maxIdleInterval is the upper bound for poll back-off when CountWithoutFlag
// reports pending items but the scan produces no actual work (phantom count).
// The processor resets to pollInterval as soon as real work is done or Notify()
// is called.
const maxIdleInterval = 3 * time.Minute

// RetroactiveProcessor processes engrams asynchronously with a registered plugin.
// It scans for engrams missing a digest flag and calls the plugin to process them.
// The processor runs continuously: it does an initial pass at startup, then polls
// every pollInterval seconds. Callers can call Notify() to wake it immediately
// (e.g. after a new engram is written) without waiting for the next poll.
type RetroactiveProcessor struct {
	store    PluginStore
	plugin   Plugin
	flagBit  uint16 // DigestEmbed or DigestEnrich
	stats    RetroactiveStats
	statsMu  sync.RWMutex
	cancelFn context.CancelFunc
	wg       sync.WaitGroup
	notifyCh chan struct{} // buffered(1); non-blocking send from Notify()

	// vaultGuards establish a clear boundary. Plugin calls hold a per-vault
	// admission through persistence; ClearVault invalidates the generation,
	// closes admission, and waits for admitted calls to drain. Scope note: an
	// invalidation aborts the whole cross-vault pass (ScanWithoutFlag is
	// global), so unrelated vaults' pending work waits until the next pass —
	// their admissions are untouched, but the sweep serving them is not.
	// Sizing: the map holds one entry per vault EVER SCANNED, not ever
	// cleared — lockCurrentVault creates entries on the scan path.
	vaultGuards sync.Map // map[[8]byte]*retroactiveVaultGuard

	// onEmbed, when set, is called after an engram's embedding is computed and
	// inserted into HNSW. The engine uses it to re-evaluate push subscriptions
	// with the now-available vector (#512). Only set on the embed processor.
	onEmbed func(ws [8]byte, eng *Engram, vec []float32)

	// onEmbedded, when set, is called after an engram's embedding is stored
	// and inserted into HNSW, with the vault prefix the processor already
	// holds (a store lookup of an id's vault is a full scan). It is called
	// synchronously inside the vault's clear admission, so a vault clear
	// cannot interleave with it; it must be cheap and must not block. The
	// write-time twin check (COG-36) feeds its ring from it. Only set on the
	// embed processor.
	onEmbedded func(ws [8]byte, eng *Engram, vec []float32)

	// passStartNs is the wall-clock start (UnixNano) of the pass currently
	// processing work, or 0 when idle. The write-time twin check (COG-36)
	// reads it to tell "my write is queued behind earlier work"
	// (embedder_busy) from "the embed itself ran long" (embed_timeout).
	passStartNs atomic.Int64
}

// PassStartedAt reports when the pass now processing work began; ok=false
// when the processor is idle (or found nothing to do).
func (rp *RetroactiveProcessor) PassStartedAt() (time.Time, bool) {
	ns := rp.passStartNs.Load()
	if ns == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, ns), true
}

type retroactiveVaultGuard struct {
	mu         sync.Mutex
	generation atomic.Uint64
	readers    int
	clearing   bool
	changed    chan struct{}
}

// SetOnEmbed registers a callback invoked after each engram's embedding is
// computed and inserted into the index. Must be called before Start.
func (rp *RetroactiveProcessor) SetOnEmbed(fn func(ws [8]byte, eng *Engram, vec []float32)) {
	rp.onEmbed = fn
}

// SetOnEmbedded registers the vault-aware post-store hook (see onEmbedded).
// Must be called before Start.
func (rp *RetroactiveProcessor) SetOnEmbedded(fn func(ws [8]byte, eng *Engram, vec []float32)) {
	rp.onEmbedded = fn
}

// NewRetroactiveProcessor creates a new processor for a plugin.
func NewRetroactiveProcessor(store PluginStore, p Plugin, flagBit uint16) *RetroactiveProcessor {
	return &RetroactiveProcessor{
		store:    store,
		plugin:   p,
		flagBit:  flagBit,
		notifyCh: make(chan struct{}, 1),
	}
}

// Notify wakes the processor to run a scan immediately, without waiting for
// the next poll tick. Safe to call concurrently; drops the signal if the
// channel is already full (i.e. a scan is already pending).
func (rp *RetroactiveProcessor) Notify() {
	select {
	case rp.notifyCh <- struct{}{}:
	default:
	}
}

// BeginVaultClear invalidates scans that started before a destructive clear,
// closes per-vault admission, and waits for already-admitted plugin calls to
// finish persisting. If ctx is cancelled while waiting, the boundary is
// abandoned and no clear may proceed. The returned function releases a
// successfully established boundary and wakes the processor.
//
// The wait is bounded ONLY by the caller's context: an admitted enrich call
// can hold admission for the provider's full HTTP timeout, so a clear against
// a slow provider blocks for that long unless the caller's ctx carries its
// own deadline. Callers that must not stall should pass one.
func (rp *RetroactiveProcessor) BeginVaultClear(ctx context.Context, ws [8]byte) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	guard := rp.vaultGuard(ws)

	guard.mu.Lock()
	for guard.clearing {
		changed := guard.changed
		guard.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
		guard.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		guard.mu.Unlock()
		return nil, err
	}

	// The first increment invalidates scans that predate the clear request.
	guard.clearing = true
	guard.generation.Add(1)
	guard.signalLocked()

	for guard.readers > 0 {
		changed := guard.changed
		guard.mu.Unlock()
		select {
		case <-ctx.Done():
			guard.mu.Lock()
			guard.clearing = false
			guard.generation.Add(1)
			guard.signalLocked()
			guard.mu.Unlock()
			rp.Notify()
			return nil, ctx.Err()
		case <-changed:
		}
		guard.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		guard.clearing = false
		guard.generation.Add(1)
		guard.signalLocked()
		guard.mu.Unlock()
		rp.Notify()
		return nil, err
	}
	guard.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			guard.mu.Lock()
			// The second increment invalidates scans opened while the clear held
			// admission. Only scans starting after this release observe the final
			// generation and may admit work from the rebuilt Pebble view.
			guard.generation.Add(1)
			guard.clearing = false
			guard.signalLocked()
			guard.mu.Unlock()
		})
		rp.Notify()
	}, nil
}

func (rp *RetroactiveProcessor) vaultGuard(ws [8]byte) *retroactiveVaultGuard {
	if guard, ok := rp.vaultGuards.Load(ws); ok {
		return guard.(*retroactiveVaultGuard)
	}
	guard, _ := rp.vaultGuards.LoadOrStore(ws, &retroactiveVaultGuard{
		changed: make(chan struct{}),
	})
	return guard.(*retroactiveVaultGuard)
}

func (guard *retroactiveVaultGuard) signalLocked() {
	close(guard.changed)
	guard.changed = make(chan struct{})
}

func (guard *retroactiveVaultGuard) release() {
	guard.mu.Lock()
	guard.readers--
	if guard.readers == 0 {
		guard.signalLocked()
	}
	guard.mu.Unlock()
}

func (rp *RetroactiveProcessor) vaultGeneration(ws [8]byte) uint64 {
	guard, ok := rp.vaultGuards.Load(ws)
	if !ok {
		return 0
	}
	return guard.(*retroactiveVaultGuard).generation.Load()
}

func (rp *RetroactiveProcessor) snapshotVaultGenerations() map[[8]byte]uint64 {
	snapshot := make(map[[8]byte]uint64)
	rp.vaultGuards.Range(func(key, value any) bool {
		snapshot[key.([8]byte)] = value.(*retroactiveVaultGuard).generation.Load()
		return true
	})
	return snapshot
}

func (rp *RetroactiveProcessor) lockCurrentVault(ws [8]byte, snapshot map[[8]byte]uint64) (*retroactiveVaultGuard, bool) {
	guard := rp.vaultGuard(ws)
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.clearing || guard.generation.Load() != snapshot[ws] {
		return nil, false
	}
	guard.readers++
	return guard, true
}

// Start launches the background processing goroutine.
func (rp *RetroactiveProcessor) Start(ctx context.Context) {
	// Create a cancellable context
	ctx, rp.cancelFn = context.WithCancel(ctx)

	rp.wg.Add(1)
	go rp.run(ctx)
}

// Stop gracefully shuts down the processor.
func (rp *RetroactiveProcessor) Stop() {
	if rp.cancelFn != nil {
		rp.cancelFn()
	}
	rp.wg.Wait()
	rp.statsMu.Lock()
	rp.stats.Status = "stopped"
	rp.statsMu.Unlock()
}

// Stats returns a copy of the current processor statistics.
func (rp *RetroactiveProcessor) Stats() RetroactiveStats {
	rp.statsMu.RLock()
	defer rp.statsMu.RUnlock()
	return rp.stats
}

// Plugin returns the plugin associated with this processor.
func (p *RetroactiveProcessor) Plugin() Plugin {
	return p.plugin
}

// Mode returns "embed" when this processor handles embedding (DigestEmbed flag)
// or "enrich" when it handles enrichment (DigestEnrich flag).
func (rp *RetroactiveProcessor) Mode() string {
	if rp.flagBit == DigestEmbed {
		return "embed"
	}
	return "enrich"
}

// skipFlags returns the digest flags that should be excluded from scanning.
// Both embed and enrich processors skip permanently-failed engrams to prevent
// infinite retry loops that trip the circuit breaker and block other memories.
func (rp *RetroactiveProcessor) skipFlags() uint16 {
	if rp.flagBit == DigestEmbed {
		return DigestEmbedFailed
	}
	return DigestEnrichFailed
}

func (rp *RetroactiveProcessor) run(ctx context.Context) {
	defer rp.wg.Done()

	rp.statsMu.Lock()
	rp.stats.PluginName = rp.plugin.Name()
	rp.stats.Status = "running"
	rp.stats.StartedAt = time.Now()
	rp.statsMu.Unlock()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var consecutiveErrors int
	var consecutiveIdle int

	// Initial pass immediately on start.
	if rp.processBatch(ctx) {
		consecutiveErrors = 0
	} else {
		consecutiveErrors++
	}

	for {
		select {
		case <-ctx.Done():
			rp.statsMu.Lock()
			rp.stats.Status = "stopped"
			rp.statsMu.Unlock()
			return
		case <-rp.notifyCh:
			// Explicit wakeup (new engram written) — always run immediately.
			if rp.processBatchIdle(ctx, &consecutiveIdle) {
				consecutiveErrors = 0
			} else {
				consecutiveErrors++
				rp.backoff(ctx, consecutiveErrors)
			}
			// Reset to fast polling on explicit notify.
			if consecutiveIdle == 0 {
				ticker.Reset(pollInterval)
			}
		case <-ticker.C:
			prevProcessed := rp.Stats().Processed
			if rp.processBatch(ctx) {
				consecutiveErrors = 0
				if rp.Stats().Processed == prevProcessed {
					// Ran successfully but did no actual work — back off.
					consecutiveIdle++
					newInterval := pollInterval * time.Duration(1<<min(consecutiveIdle, 6))
					if newInterval > maxIdleInterval {
						newInterval = maxIdleInterval
					}
					ticker.Reset(newInterval)
				} else {
					// Real work done — reset to fast polling.
					if consecutiveIdle > 0 {
						consecutiveIdle = 0
						ticker.Reset(pollInterval)
					}
				}
			} else {
				consecutiveErrors++
				rp.backoff(ctx, consecutiveErrors)
			}
		}
	}
}

// processBatchIdle wraps processBatch and updates the idle counter.
// Used by the Notify path where we always want to run but still track idle state.
func (rp *RetroactiveProcessor) processBatchIdle(ctx context.Context, consecutiveIdle *int) bool {
	prev := rp.Stats().Processed
	ok := rp.processBatch(ctx)
	if ok && rp.Stats().Processed > prev {
		*consecutiveIdle = 0
	} else if ok {
		(*consecutiveIdle)++
	}
	return ok
}

// backoff sleeps for an exponentially increasing duration (capped at maxBackoff)
// when the store returns persistent errors, preventing log floods.
// Returns early if ctx is cancelled.
func (rp *RetroactiveProcessor) backoff(ctx context.Context, consecutiveErrors int) {
	if consecutiveErrors <= 1 {
		return // first error: no extra wait, let the normal ticker handle it
	}
	// 2^(n-1) * pollInterval, capped at maxBackoff
	wait := pollInterval * (1 << (consecutiveErrors - 1))
	if wait > maxBackoff {
		wait = maxBackoff
	}
	slog.Warn("retroactive processor: backing off due to store errors",
		"plugin", rp.plugin.Name(),
		"consecutive_errors", consecutiveErrors,
		"backoff", wait)
	select {
	case <-ctx.Done():
	case <-time.After(wait):
	}
}

type pendingEngram struct {
	ref EngramRef
	eng *Engram
}

type batchProgress struct {
	completed int
	failed    int
	stop      bool
}

func (rp *RetroactiveProcessor) processBatch(ctx context.Context) (success bool) {
	generations := rp.snapshotVaultGenerations()
	rp.statsMu.Lock()
	rp.stats.RatePerSec = 0
	rp.stats.ETASeconds = 0
	rp.stats.Status = "idle"
	rp.statsMu.Unlock()

	skip := rp.skipFlags()
	total, err := rp.store.CountWithoutFlag(ctx, rp.flagBit, skip)
	if ctx.Err() != nil {
		return true
	}
	if err != nil {
		slog.Error("retroactive processor: count failed", "plugin", rp.plugin.Name(), "error", err)
		return false
	}

	rp.statsMu.Lock()
	rp.stats.Total = rp.stats.Processed + total
	rp.statsMu.Unlock()
	if total == 0 {
		return true
	}
	iter := rp.store.ScanWithoutFlag(ctx, rp.flagBit, skip)
	if iter == nil {
		slog.Error("retroactive processor: failed to create iterator", "plugin", rp.plugin.Name())
		return false
	}
	start := time.Now()
	if rp.onEmbedded != nil {
		rp.passStartNs.Store(start.UnixNano())
		defer rp.passStartNs.Store(0)
	}
	var attempted, processed, mismatches int
	rp.statsMu.Lock()
	rp.stats.Status = "running"
	rp.statsMu.Unlock()
	defer func() {
		rp.statsMu.Lock()
		rp.stats.Status = "idle"
		rp.statsMu.Unlock()
		if err := iter.Close(); err != nil && ctx.Err() == nil {
			slog.Error("retroactive processor: scan failed", "plugin", rp.plugin.Name(), "error", err)
			success = false
		}
		if processed > 0 {
			slog.Info("retroactive processor: complete", "plugin", rp.plugin.Name(), "pass_processed", processed, "total_processed", rp.Stats().Processed)
		}
	}()

	embedder, _ := rp.plugin.(EmbedPlugin)
	size := 1
	if embedder != nil {
		size = min(maxBatchSize, max(1, embedder.MaxBatchSize()))
	}
	batch := make([]pendingEngram, 0, size)
	flush := func() bool {
		var progress batchProgress
		if embedder == nil {
			progress = rp.enrichOne(ctx, generations, batch[0])
		} else {
			progress = rp.embedBatch(ctx, generations, embedder, batch)
		}
		attempted += len(batch)
		batch = batch[:0]
		processed += progress.completed
		rp.recordProgress(progress, processed, total, time.Since(start))
		return progress.stop
	}

	for iter.Next() {
		if ctx.Err() != nil {
			return true
		}
		if attempted+len(batch) == maxBatchSize {
			if len(batch) > 0 && flush() {
				return true
			}
			if processed > 0 {
				rp.Notify()
			}
			break
		}
		eng := iter.Engram()
		if eng == nil {
			continue
		}
		ref := EngramRef{WS: iter.CurrentWS(), ID: eng.ID}
		if embedder != nil {
			if err := rp.store.CheckEmbedDim(ctx, ref, embedder.Dimension()); err != nil {
				if _, mismatch := errors.AsType[*hnswpkg.DimMismatchError](err); mismatch {
					mismatches++
				} else {
					slog.Warn("retroactive processor: cannot check embedding dimension", "engram_id", ref.ID.String(), "error", err)
					rp.recordProgress(batchProgress{failed: 1}, processed, total, time.Since(start))
				}
				continue
			}
		}
		batch = append(batch, pendingEngram{ref: ref, eng: eng})
		if len(batch) == size && flush() {
			break
		}
	}
	if len(batch) > 0 && ctx.Err() == nil {
		flush()
	}
	if mismatches > 0 {
		slog.Warn("retroactive processor: vault embedding dimension mismatch, run muninn vault reembed", "plugin", rp.plugin.Name(), "skipped", mismatches)
	}
	return true
}

func (rp *RetroactiveProcessor) recordProgress(progress batchProgress, processed int, total int64, elapsed time.Duration) {
	rp.statsMu.Lock()
	defer rp.statsMu.Unlock()
	rp.stats.Errors += int64(progress.failed)
	rp.stats.Processed += int64(progress.completed)
	if processed > 0 && elapsed > 0 {
		rp.stats.RatePerSec = float64(processed) / elapsed.Seconds()
		rp.stats.ETASeconds = int64(float64(max(0, total-int64(processed))) / rp.stats.RatePerSec)
	}
}

func (rp *RetroactiveProcessor) enrichOne(ctx context.Context, generations map[[8]byte]uint64, item pendingEngram) batchProgress {
	guard, current := rp.lockCurrentVault(item.ref.WS, generations)
	if !current {
		return batchProgress{stop: true}
	}
	defer guard.release()

	err := rp.processEnrichEngram(ctx, item.ref, item.eng)
	if err == nil || errors.Is(err, ErrNothingToEnrich) {
		err = rp.store.SetDigestFlag(ctx, item.ref.ID, rp.flagBit)
		if err == nil {
			return batchProgress{completed: 1}
		}
	}

	slog.Warn("retroactive processor: enrichment failed", "plugin", rp.plugin.Name(), "engram_id", item.ref.ID.String(), "error", err)
	if errors.Is(err, errLLMFailed) {
		if flagErr := rp.store.SetDigestFlag(ctx, item.ref.ID, DigestEnrichFailed); flagErr != nil {
			slog.Warn("retroactive processor: cannot record failed enrichment", "engram_id", item.ref.ID.String(), "error", flagErr)
		}
		return batchProgress{failed: 1}
	}
	stop := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, circuit.ErrOpen) || IsProviderError(err)
	return batchProgress{failed: 1, stop: stop}
}

func (rp *RetroactiveProcessor) processEnrichEngram(ctx context.Context, ref EngramRef, eng *Engram) error {
	// Check if this is an enrich plugin
	if enrich, ok := rp.plugin.(EnrichPlugin); ok {
		// Read per-stage digest flags so we don't re-run stages the caller already provided.
		// engramHasEntities previously used len(eng.KeyPoints) > 0, which incorrectly
		// conflated summarization keypoints with entity extraction. Flags are authoritative.
		flags, err := rp.store.GetDigestFlags(ctx, ref.ID)
		if err != nil {
			if errors.Is(err, pebble.ErrNotFound) {
				flags = 0
			} else {
				return fmt.Errorf("read enrichment flags: %w", err)
			}
		}
		hasSummary := eng.Summary != "" || (flags&DigestSummarized != 0)
		hasEntities := flags&DigestEntities != 0
		hasRelationships := flags&DigestRelationships != 0
		hasClassification := flags&DigestClassified != 0

		// All pipeline stages are already done for this engram — skip it entirely.
		if hasSummary && hasEntities && hasRelationships && hasClassification {
			return nil
		}

		// Call Enrich for missing fields.
		result, err := enrich.Enrich(ctx, eng)
		if err != nil {
			// Transient: circuit open, context cancelled/deadline exceeded.
			// Do not wrap — the caller must not mark the engram as permanently failed.
			if errors.Is(err, circuit.ErrOpen) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if IsRetryableProviderError(err) {
				return fmt.Errorf("transient enrichment provider failure: %w", err)
			}
			if IsPermanentContentProviderError(err) {
				// Content-caused 4xx (400/413/422/404): this engram's content is
				// too large or malformed and will fail identically forever. Wrap
				// with errLLMFailed so the caller stamps DigestEnrichFailed and
				// continues, exactly as develop did for LLM failures (#587).
				return fmt.Errorf("%w: %w", errLLMFailed, err)
			}
			if IsProviderError(err) {
				return fmt.Errorf("enrichment provider failure: %w", err)
			}
			// Permanent per-engram LLM failure (bad output or parse error).
			// Wrap with errLLMFailed so the caller can mark DigestEnrichFailed.
			return fmt.Errorf("%w: %w", errLLMFailed, err)
		}
		if result == nil {
			return errLLMFailed
		}

		// Only overwrite fields the caller didn't provide.
		// hasSummary covers both eng.Summary != "" and DigestSummarized flag;
		// KeyPoints are part of the summarization output so they're guarded by hasSummary.
		if hasSummary {
			result.Summary = eng.Summary
			if len(eng.KeyPoints) > 0 {
				result.KeyPoints = eng.KeyPoints
			}
		}

		if hasEntities {
			result.Entities = nil
		}
		if hasRelationships {
			result.Relationships = nil
		}

		return PersistEnrichmentResult(ctx, rp.store, ref, result)
	}

	return nil
}
