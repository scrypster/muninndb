package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/engine/circuit"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/types"
)

var errLLMFailed = errors.New("enrich: llm call failed")

const (
	pollInterval    = 3 * time.Second
	maxBatchSize    = 1000
	maxBackoff      = 5 * time.Minute
	maxIdleInterval = 3 * time.Minute
)

type RetroactiveProcessor struct {
	store       PluginStore
	plugin      Plugin
	flagBit     uint16
	manager     *provider.Manager
	ownsManager bool
	stats       RetroactiveStats
	statsMu     sync.RWMutex
	cancelFn    context.CancelFunc
	wg          sync.WaitGroup
	pending     []storage.PendingRange
	generations map[[8]byte]uint64
	unresolved  int64
	notifyCh    chan struct{}

	pending400Mu       sync.Mutex
	pending400         map[string]pending400Entry
	pending400Epoch    provider.AdmissionEpoch
	hasPending400Epoch bool

	replicaMu  sync.RWMutex
	isFollower func() bool

	idleMu     sync.Mutex
	passActive bool
	stopped    bool
	idleCh     chan struct{}
	notifySeq  atomic.Uint64
	doneSeq    atomic.Uint64

	vaultGuards sync.Map

	onEmbed    func(ws [8]byte, eng *Engram, vec []float32)
	onEmbedded func(ws [8]byte, eng *Engram, vec []float32)

	passStartNs atomic.Int64
}

type pending400Entry struct {
	ref         EngramRef
	stageMask   uint16
	contentHash [32]byte
	updatedAt   time.Time
}

func (rp *RetroactiveProcessor) SetReplicaProbe(fn func() bool) {
	rp.replicaMu.Lock()
	rp.isFollower = fn
	rp.replicaMu.Unlock()
}

func (rp *RetroactiveProcessor) followerActive() bool {
	rp.replicaMu.RLock()
	fn := rp.isFollower
	rp.replicaMu.RUnlock()
	return fn != nil && fn()
}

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

func (rp *RetroactiveProcessor) SetOnEmbed(fn func(ws [8]byte, eng *Engram, vec []float32)) {
	rp.onEmbed = fn
}

func (rp *RetroactiveProcessor) SetOnEmbedded(fn func(ws [8]byte, eng *Engram, vec []float32)) {
	rp.onEmbedded = fn
}

func NewRetroactiveProcessor(store PluginStore, p Plugin, flagBit uint16) *RetroactiveProcessor {
	var mgr *provider.Manager
	ownsManager := false
	if sp, ok := p.(SupervisedPlugin); ok {
		mgr = sp.ProviderManager()
	}
	if mgr == nil {
		ownsManager = true
		purpose := "enrich"
		if flagBit == DigestEmbed {
			purpose = "embed"
		}
		name := ""
		if p != nil {
			name = p.Name()
		}
		mgr = provider.NewManager(provider.ManagerConfig{
			Name:         name,
			Backend:      provider.BackendID{Purpose: purpose},
			InitialState: provider.StateHealthy,
			Probe: func(ctx context.Context) error {
				return probePluginCanaryShape(ctx, p, "")
			},
			CanaryWithShape: func(ctx context.Context, shape string) error {
				return probePluginCanaryShape(ctx, p, shape)
			},
		})
	}
	return &RetroactiveProcessor{
		store:       store,
		plugin:      p,
		flagBit:     flagBit,
		manager:     mgr,
		ownsManager: ownsManager,
		notifyCh:    make(chan struct{}, 1),
		pending400:  make(map[string]pending400Entry),
		idleCh:      make(chan struct{}),
	}
}

func probePluginCanaryShape(ctx context.Context, p Plugin, shape string) error {
	if p == nil {
		return nil
	}
	if emb, ok := p.(EmbedPlugin); ok {
		_, err := emb.Embed(ctx, []string{"ok"})
		return err
	}
	if enr, ok := p.(EnrichPlugin); ok {
		stageName, _ := ParseStageCanaryShape(shape)
		stages := EnrichmentStage(stageName)
		if stages == 0 {
			stages = AllEnrichmentStages
		}
		_, err := enr.Enrich(ctx, &Engram{Concept: "ok", Content: "ok"}, stages)
		if errors.Is(err, ErrNothingToEnrich) {
			return nil
		}
		return err
	}
	return nil
}

func (rp *RetroactiveProcessor) ProviderManager() *provider.Manager {
	return rp.manager
}

func (rp *RetroactiveProcessor) RetryProvider(ctx context.Context) error {
	if rp.manager == nil {
		return nil
	}
	err := rp.manager.Retry(ctx)
	if err == nil {
		rp.Notify()
	}
	return err
}

func (rp *RetroactiveProcessor) Notify() {
	rp.notifySeq.Add(1)
	select {
	case rp.notifyCh <- struct{}{}:
	default:
	}
}

func (rp *RetroactiveProcessor) WaitIdle(ctx context.Context) error {
	target := rp.notifySeq.Load()
	for {
		rp.idleMu.Lock()
		done := !rp.passActive && (rp.stopped || rp.followerActive() || rp.doneSeq.Load() >= target || (rp.manager != nil && rp.manager.State() != provider.StateHealthy))
		waitCh := rp.idleCh
		rp.idleMu.Unlock()
		if done {
			if rp.manager != nil {
				return rp.manager.WaitIdle(ctx)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCh:
		}
	}
}

func (rp *RetroactiveProcessor) setPassActive(active bool, seq uint64) {
	rp.idleMu.Lock()
	rp.passActive = active
	if !active && seq > rp.doneSeq.Load() {
		rp.doneSeq.Store(seq)
	}
	if !active {
		close(rp.idleCh)
		rp.idleCh = make(chan struct{})
	}
	rp.idleMu.Unlock()
}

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

func (rp *RetroactiveProcessor) lockCurrentVault(ws [8]byte) (*retroactiveVaultGuard, bool) {
	guard := rp.vaultGuard(ws)
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.clearing || guard.generation.Load() != rp.generations[ws] {
		return nil, false
	}
	guard.readers++
	return guard, true
}

func (rp *RetroactiveProcessor) Start(ctx context.Context) {
	ctx, rp.cancelFn = context.WithCancel(ctx)
	if rp.manager != nil {
		rp.manager.Start(ctx)
	}
	rp.wg.Add(1)
	go rp.run(ctx)
}

func (rp *RetroactiveProcessor) Stop() {
	if rp.cancelFn != nil {
		rp.cancelFn()
	}
	if rp.manager != nil {
		rp.manager.Stop()
	}
	rp.wg.Wait()
	rp.idleMu.Lock()
	rp.stopped = true
	rp.passActive = false
	close(rp.idleCh)
	rp.idleCh = make(chan struct{})
	rp.idleMu.Unlock()

	rp.statsMu.Lock()
	rp.stats.Status = "stopped"
	rp.statsMu.Unlock()
}

func (rp *RetroactiveProcessor) Stats() RetroactiveStats {
	rp.statsMu.RLock()
	defer rp.statsMu.RUnlock()
	return rp.stats
}

func (p *RetroactiveProcessor) Plugin() Plugin {
	return p.plugin
}

func (rp *RetroactiveProcessor) Mode() string {
	if rp.flagBit == DigestEmbed {
		return "embed"
	}
	return "enrich"
}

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
	defer func() {
		rp.idleMu.Lock()
		rp.stopped = true
		rp.passActive = false
		close(rp.idleCh)
		rp.idleCh = make(chan struct{})
		rp.idleMu.Unlock()
		rp.statsMu.Lock()
		rp.stats.Status = "stopped"
		rp.statsMu.Unlock()
	}()

	idle, retry := pollInterval, pollInterval
	for ctx.Err() == nil {
		if rp.followerActive() {
			rp.statsMu.Lock()
			rp.stats.Status = "follower"
			rp.statsMu.Unlock()
			rp.setPassActive(false, rp.notifySeq.Load())
			rp.wait(ctx, 0, pollInterval)
			continue
		}
		if rp.manager != nil && rp.manager.State() != provider.StateHealthy {
			rp.statsMu.Lock()
			rp.stats.Status = rp.manager.State().String()
			rp.statsMu.Unlock()
			rp.setPassActive(false, rp.notifySeq.Load())
			if err := rp.manager.WaitUntilReady(ctx); err != nil {
				return
			}
			idle = pollInterval
			retry = pollInterval
			continue
		}

		seq := rp.notifySeq.Load()
		select {
		case <-rp.notifyCh:
		default:
		}
		rp.setPassActive(true, seq)
		before := rp.Stats().Processed
		state := rp.processBatch(ctx)
		for state == passComplete && len(rp.pending) > 0 && ctx.Err() == nil {
			if rp.manager != nil && rp.manager.State() != provider.StateHealthy {
				break
			}
			state = rp.processBatch(ctx)
		}
		rp.setPassActive(false, seq)

		if rp.manager != nil && rp.manager.State() != provider.StateHealthy {
			continue
		}

		if state == passPaused {
			continue
		}
		if state == passFailed {
			if retry > pollInterval {
				slog.Warn("retroactive processor: backing off", "plugin", rp.plugin.Name(), "backoff", retry)
			}
			rp.wait(ctx, retry, retry)
			retry = min(2*retry, maxBackoff)
			idle = pollInterval
			continue
		}

		retry = pollInterval
		var cooldown time.Duration
		if state == passComplete && rp.unresolved > 0 {
			cooldown = pollInterval
		}
		delay := pollInterval
		if state == passIdle || state == passComplete && rp.Stats().Processed == before {
			delay = idle
			idle = min(2*idle, maxIdleInterval)
		} else {
			idle = pollInterval
		}
		rp.wait(ctx, cooldown, delay)
	}
}

func (rp *RetroactiveProcessor) wait(ctx context.Context, cooldown, interval time.Duration) {
	if cooldown > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(cooldown):
		}
	}
	if interval > cooldown {
		select {
		case <-ctx.Done():
		case <-rp.notifyCh:
		case <-time.After(interval - cooldown):
		}
	}
}

type pendingEngram struct {
	ref EngramRef
	eng *Engram
}

type passState uint8

const (
	passComplete passState = iota
	passIdle
	passInvalidated
	passFailed
	passPaused
)

type batchProgress struct {
	completed int
	failed    int
	latched   int
	state     passState
}

func (rp *RetroactiveProcessor) plan(ctx context.Context) (int64, error) {
	work, err := rp.store.PendingEngrams(ctx, rp.flagBit|rp.skipFlags(), maxBatchSize)
	if err != nil {
		return 0, err
	}
	rp.pending = work.Ranges
	rp.unresolved = 0
	if work.Total > 0 {
		rp.generations = rp.snapshotVaultGenerations()
	}
	rp.statsMu.Lock()
	rp.stats.Total = rp.stats.Processed + work.Total
	rp.statsMu.Unlock()
	return work.Total, nil
}

func (rp *RetroactiveProcessor) recordPending400(ref EngramRef, stageMask uint16, contentHash [32]byte, updatedAt time.Time, epoch provider.AdmissionEpoch) string {
	key := EnrichmentItemKey(ref, stageMask)
	rp.pending400Mu.Lock()
	if rp.hasPending400Epoch && rp.pending400Epoch != epoch {
		clear(rp.pending400)
	}
	rp.pending400Epoch = epoch
	rp.hasPending400Epoch = true
	rp.pending400[key] = pending400Entry{
		ref:         ref,
		stageMask:   stageMask,
		contentHash: contentHash,
		updatedAt:   updatedAt,
	}
	rp.pending400Mu.Unlock()
	return key
}

func (rp *RetroactiveProcessor) pending400FlushEpoch() (provider.AdmissionEpoch, bool) {
	rp.pending400Mu.Lock()
	defer rp.pending400Mu.Unlock()
	if len(rp.pending400) == 0 || !rp.hasPending400Epoch {
		return provider.AdmissionEpoch{}, false
	}
	return rp.pending400Epoch, true
}

func (rp *RetroactiveProcessor) latchConfirmedItems(ctx context.Context, items []string, failFlag uint16) int {
	latched := 0
	stageStore, hasStageStore := rp.store.(StageFailureStore)
	for _, key := range items {
		rp.pending400Mu.Lock()
		entry, ok := rp.pending400[key]
		delete(rp.pending400, key)
		if len(rp.pending400) == 0 {
			rp.pending400Epoch = provider.AdmissionEpoch{}
			rp.hasPending400Epoch = false
		}
		rp.pending400Mu.Unlock()
		if ok && hasStageStore {
			mask := entry.stageMask
			if mask == 0 {
				mask = failFlag
			}
			flagErr := stageStore.MarkDigestStageFailed(ctx, entry.ref, mask, entry.contentHash, entry.updatedAt)
			if flagErr != nil {
				if errors.Is(flagErr, storage.ErrNotFound) ||
					errors.Is(flagErr, ErrEnrichmentSupersededDeleted) ||
					errors.Is(flagErr, ErrEnrichmentConflict) ||
					errors.Is(flagErr, mbp.ErrNotLeader) {
					continue
				}
				slog.Warn("retroactive processor: cannot record rejected input", "engram_id", entry.ref.ID.String(), "error", flagErr)
				continue
			}
			latched++
			continue
		}
		if !ok {
			continue
		}
		id := entry.ref.ID
		if flagErr := rp.store.SetDigestFlag(ctx, entry.ref, failFlag); flagErr != nil {
			if errors.Is(flagErr, storage.ErrNotFound) || errors.Is(flagErr, ErrEnrichmentSupersededDeleted) || errors.Is(flagErr, mbp.ErrNotLeader) {
				continue
			}
			slog.Warn("retroactive processor: cannot record rejected input", "engram_id", id.String(), "error", flagErr)
			continue
		}
		latched++
	}
	return latched
}

func (rp *RetroactiveProcessor) clearPending400() {
	rp.pending400Mu.Lock()
	clear(rp.pending400)
	rp.pending400Epoch = provider.AdmissionEpoch{}
	rp.hasPending400Epoch = false
	rp.pending400Mu.Unlock()
}

func (rp *RetroactiveProcessor) processBatch(ctx context.Context) passState {
	if rp.followerActive() {
		rp.pending = nil
		rp.generations = nil
		rp.statsMu.Lock()
		rp.stats.RatePerSec = 0
		rp.stats.ETASeconds = 0
		rp.stats.Status = "follower"
		rp.statsMu.Unlock()
		return passIdle
	}
	rp.statsMu.Lock()
	rp.stats.RatePerSec = 0
	rp.stats.ETASeconds = 0
	rp.stats.Status = "idle"
	rp.statsMu.Unlock()

	if rp.manager != nil {
		st := rp.manager.State()
		if st == provider.StatePausedOperatorAction {
			rp.statsMu.Lock()
			rp.stats.Status = st.String()
			rp.statsMu.Unlock()
			return passPaused
		}
		if st != provider.StateHealthy {
			rp.statsMu.Lock()
			rp.stats.Status = st.String()
			rp.statsMu.Unlock()
			return passFailed
		}
	}

	if len(rp.pending) == 0 {
		total, err := rp.plan(ctx)
		if ctx.Err() != nil {
			return passInvalidated
		}
		if err != nil {
			slog.Error("retroactive processor: count failed", "plugin", rp.plugin.Name(), "error", err)
			return passFailed
		}
		if total == 0 {
			return passIdle
		}
	}

	start := time.Now()
	if rp.onEmbedded != nil {
		rp.passStartNs.Store(start.UnixNano())
		defer rp.passStartNs.Store(0)
	}
	var processed, mismatches int
	rp.statsMu.Lock()
	rp.stats.Status = "running"
	rp.statsMu.Unlock()
	record := func(progress batchProgress) passState {
		processed += progress.completed
		rp.unresolved += int64(progress.failed - progress.latched)
		rp.recordProgress(progress, processed, time.Since(start))
		return progress.state
	}
	embedder, _ := rp.plugin.(EmbedPlugin)
	var batch []pendingEngram
	if embedder != nil {
		size := min(maxBatchSize, max(1, embedder.MaxBatchSize()))
		batch = make([]pendingEngram, 0, size)
	}
	flush := func() passState {
		progress := rp.embedBatch(ctx, embedder, batch)
		batch = batch[:0]
		return record(progress)
	}
	state := rp.scanPending(ctx, func(item pendingEngram) passState {
		if embedder == nil {
			return record(rp.enrichOne(ctx, item))
		}
		if err := rp.store.CheckEmbedDim(ctx, item.ref, embedder.Dimension()); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return passComplete
			}
			if _, mismatch := errors.AsType[*types.DimMismatchError](err); mismatch {
				mismatches++
				rp.unresolved++
				return passComplete
			}
			slog.Warn("retroactive processor: cannot check embedding dimension", "engram_id", item.ref.ID.String(), "error", err)
			return record(batchProgress{failed: 1, state: passFailed})
		}
		batch = append(batch, item)
		if len(batch) == cap(batch) {
			return flush()
		}
		return passComplete
	})
	if state == passComplete && len(batch) > 0 && ctx.Err() == nil {
		state = flush()
	}
	if state == passComplete && ctx.Err() == nil && rp.manager != nil {
		if flushEpoch, hasPending := rp.pending400FlushEpoch(); hasPending {
			outcome := rp.manager.FlushPending400(ctx, flushEpoch)
			if len(outcome.ConfirmedItems) > 0 {
				if latched := rp.latchConfirmedItems(ctx, outcome.ConfirmedItems, rp.skipFlags()); latched > 0 {
					record(batchProgress{latched: latched})
				}
			}
			switch outcome.Disposition {
			case provider.DispositionOperatorAction:
				rp.clearPending400()
				state = passPaused
			case provider.DispositionRateLimited, provider.DispositionTransient:
				rp.clearPending400()
				state = passFailed
			}
		}
	}
	if ctx.Err() != nil {
		state = passInvalidated
	}
	if state != passComplete || len(rp.pending) == 0 {
		rp.pending = nil
		rp.generations = nil
	}
	if mismatches > 0 {
		slog.Warn("retroactive processor: vault embedding dimension mismatch, run muninn vault reembed", "plugin", rp.plugin.Name(), "skipped", mismatches)
	}
	rp.statsMu.Lock()
	if state == passPaused {
		rp.stats.Status = provider.StatePausedOperatorAction.String()
	} else {
		rp.stats.Status = "idle"
	}
	if state == passComplete && len(rp.pending) == 0 {
		rp.stats.Total = rp.stats.Processed + rp.unresolved
	}
	rp.statsMu.Unlock()
	if processed > 0 {
		slog.Info("retroactive processor: complete", "plugin", rp.plugin.Name(), "pass_processed", processed, "total_processed", rp.Stats().Processed)
	}
	return state
}

func (rp *RetroactiveProcessor) scanPending(ctx context.Context, visit func(pendingEngram) passState) passState {
	left := maxBatchSize
	for left > 0 && len(rp.pending) > 0 {
		iter := rp.store.ScanPending(ctx, rp.pending[0])
		if iter == nil {
			slog.Error("retroactive processor: failed to create iterator", "plugin", rp.plugin.Name())
			return passFailed
		}
		rp.pending = rp.pending[1:]
		state := passComplete
		for left > 0 && iter.Next() {
			if ctx.Err() != nil {
				break
			}
			left--
			eng := iter.Engram()
			if eng == nil {
				continue
			}
			ref := EngramRef{WS: iter.CurrentWS(), ID: eng.ID}
			state = visit(pendingEngram{ref: ref, eng: eng})
			if state != passComplete {
				break
			}
		}
		if left == 0 && state == passComplete {
			rp.pending = append(rp.pending, iter.SplitRemainder()...)
		}
		err := iter.Close()
		if ctx.Err() != nil {
			return passInvalidated
		}
		if err != nil {
			slog.Error("retroactive processor: scan failed", "plugin", rp.plugin.Name(), "error", err)
			return passFailed
		}
		if state != passComplete {
			return state
		}
	}
	return passComplete
}

func (rp *RetroactiveProcessor) recordProgress(progress batchProgress, processed int, elapsed time.Duration) {
	rp.statsMu.Lock()
	defer rp.statsMu.Unlock()
	rp.stats.Errors += int64(progress.failed)
	rp.stats.Processed += int64(progress.completed)
	rp.stats.Total = max(rp.stats.Processed, rp.stats.Total-int64(progress.latched))
	if processed > 0 && elapsed > 0 {
		rp.stats.RatePerSec = float64(processed) / elapsed.Seconds()
		rp.stats.ETASeconds = int64(float64(rp.stats.Total-rp.stats.Processed) / rp.stats.RatePerSec)
	}
}

type enrichOutcome struct {
	updatedAt        time.Time
	completed        bool
	alreadyFlagged   bool
	madeProviderCall bool
	skipped          bool
	notLeader        bool
	latched          int
	http400          []*StageError
	err              error
}

func flattenErrors(err error) []error {
	if err == nil {
		return nil
	}
	type multiUnwrap interface {
		Unwrap() []error
	}
	for cur := err; cur != nil; {
		if m, ok := cur.(multiUnwrap); ok {
			var out []error
			for _, sub := range m.Unwrap() {
				out = append(out, flattenErrors(sub)...)
			}
			return out
		}
		if u, ok := cur.(interface{ Unwrap() error }); ok {
			cur = u.Unwrap()
			continue
		}
		break
	}
	return []error{err}
}

func enrichSystemicPriority(err error) int {
	if err == nil {
		return -1
	}
	if errors.Is(err, circuit.ErrOpen) {
		return 2
	}
	cls := provider.ClassifyError(err)
	switch cls.Class {
	case provider.ErrorClassOperatorAction:
		return 4
	case provider.ErrorClassRateLimited:
		return 3
	case provider.ErrorClassTransient:
		return 2
	default:
		return 1
	}
}

func (rp *RetroactiveProcessor) enrichOne(ctx context.Context, item pendingEngram) batchProgress {
	guard, current := rp.lockCurrentVault(item.ref.WS)
	if !current {
		return batchProgress{state: passInvalidated}
	}
	defer guard.release()

	var epoch provider.AdmissionEpoch
	if rp.manager != nil {
		epoch = rp.manager.AdmissionEpoch()
	}

	out := rp.processEnrichEngramOutcome(ctx, item.ref, item.eng)
	if out.notLeader {
		return batchProgress{state: passInvalidated}
	}
	if out.skipped {
		slog.Debug("retroactive processor: enrichment skipped",
			"plugin", rp.plugin.Name(), "engram_id", item.ref.ID.String())
		return batchProgress{state: passComplete}
	}
	if out.completed || errors.Is(out.err, ErrNothingToEnrich) {
		var latched int
		if rp.manager != nil && out.err == nil && out.madeProviderCall {
			if confirmed := rp.manager.RecordSuccess(epoch); len(confirmed) > 0 {
				latched = rp.latchConfirmedItems(ctx, confirmed, DigestEnrichFailed)
			}
		}
		if out.alreadyFlagged {
			return batchProgress{completed: 1, latched: latched}
		}
		var flagErr error
		if fs, ok := rp.store.(StageFailureStore); ok {
			flagErr = fs.SetDigestFlagIfLive(ctx, item.ref, rp.flagBit, storage.EnrichmentInputHash(item.eng))
		} else {
			flagErr = rp.store.SetDigestFlag(ctx, item.ref, rp.flagBit)
		}
		if flagErr != nil {
			if errors.Is(flagErr, storage.ErrNotFound) || errors.Is(flagErr, ErrEnrichmentSupersededDeleted) {
				return batchProgress{latched: latched, state: passComplete}
			}
			if errors.Is(flagErr, mbp.ErrNotLeader) {
				return batchProgress{latched: latched, state: passInvalidated}
			}
			out.err = flagErr
		} else {
			return batchProgress{completed: 1, latched: latched}
		}
	}

	if len(out.http400) > 0 && out.err == nil {
		latched := out.latched
		inputHash := storage.EnrichmentInputHash(item.eng)
		if rp.manager != nil {
			for _, se := range out.http400 {
				stageMask := uint16(se.Stage)
				if stageMask == 0 {
					stageMask = uint16(AllEnrichmentStages)
				}
				rp.recordPending400(item.ref, stageMask, inputHash, out.updatedAt, epoch)
			}
			obs := ObserveEnrichmentHTTP400(ctx, rp.manager, epoch, item.ref, out.http400, AllEnrichmentStages)
			if len(obs.ConfirmedItems) > 0 {
				latched += rp.latchConfirmedItems(ctx, obs.ConfirmedItems, DigestEnrichFailed)
			}
			switch obs.Disposition {
			case provider.DispositionOperatorAction:
				rp.clearPending400()
				return batchProgress{failed: 1, latched: latched, state: passPaused}
			case provider.DispositionRateLimited, provider.DispositionTransient:
				rp.clearPending400()
				slog.Warn("retroactive processor: enrichment deferred due to provider error",
					"plugin", rp.plugin.Name(), "engram_id", item.ref.ID.String(), "error", obs.Err)
				return batchProgress{failed: 1, latched: latched, state: passFailed}
			case provider.DispositionDefer400:
				slog.Warn("retroactive processor: enrichment 400 deferred pending confirmation",
					"plugin", rp.plugin.Name(), "engram_id", item.ref.ID.String(), "error", out.http400[0])
			case provider.DispositionPermanentContent:
				slog.Warn("retroactive processor: enrichment stage failed permanently for item",
					"plugin", rp.plugin.Name(), "engram_id", item.ref.ID.String(), "error", out.http400[0])
			}
			return batchProgress{failed: 1, latched: latched, state: passComplete}
		}
		for _, se := range out.http400 {
			stageMask := uint16(se.Stage)
			if stageMask == 0 {
				stageMask = uint16(AllEnrichmentStages)
			}
			if fs, ok := rp.store.(StageFailureStore); ok {
				if err := fs.MarkDigestStageFailed(ctx, item.ref, stageMask, inputHash, out.updatedAt); err == nil {
					latched++
				}
			} else if err := rp.store.SetDigestFlag(ctx, item.ref, DigestEnrichFailed); err == nil {
				latched++
			}
		}
		return batchProgress{failed: 1, latched: latched, state: passComplete}
	}

	if out.err == nil && out.latched > 0 {
		return batchProgress{failed: 1, latched: out.latched, state: passComplete}
	}

	err := out.err
	if errors.Is(err, mbp.ErrNotLeader) {
		return batchProgress{state: passInvalidated}
	}
	if provider.IsStateError(err) {
		var se *provider.StateError
		if errors.As(err, &se) && se.State == provider.StatePausedOperatorAction {
			return batchProgress{failed: 1, latched: out.latched, state: passPaused}
		}
		return batchProgress{failed: 1, latched: out.latched, state: passFailed}
	}

	if rp.manager != nil {
		if outcome, alreadyObserved := provider.ObservedBy(err, rp.manager); alreadyObserved {
			switch outcome.Disposition {
			case provider.DispositionOperatorAction:
				rp.clearPending400()
				return batchProgress{failed: 1, latched: out.latched, state: passPaused}
			case provider.DispositionRateLimited, provider.DispositionTransient:
				rp.clearPending400()
				slog.Warn("retroactive processor: enrichment deferred due to provider error",
					"plugin", rp.plugin.Name(), "engram_id", item.ref.ID.String(), "error", err)
				return batchProgress{failed: 1, latched: out.latched, state: passFailed}
			}
		} else if topErr, cls, ok := provider.SelectHighestPriorityProviderError(err); ok {
			if cls.Class == provider.ErrorClassOperatorAction ||
				cls.Class == provider.ErrorClassRateLimited ||
				(cls.Class == provider.ErrorClassTransient && ctx.Err() == nil) {
				outcome := rp.manager.ObserveItemErrorForShape(ctx, epoch, "", "", topErr)
				switch outcome.Disposition {
				case provider.DispositionOperatorAction:
					rp.clearPending400()
					return batchProgress{failed: 1, latched: out.latched, state: passPaused}
				case provider.DispositionRateLimited, provider.DispositionTransient:
					rp.clearPending400()
					slog.Warn("retroactive processor: enrichment deferred due to provider error",
						"plugin", rp.plugin.Name(), "engram_id", item.ref.ID.String(), "error", err)
					return batchProgress{failed: 1, latched: out.latched, state: passFailed}
				}
			}
		}
	}

	slog.Warn("retroactive processor: enrichment failed", "plugin", rp.plugin.Name(), "engram_id", item.ref.ID.String(), "error", err)
	progress := batchProgress{failed: 1, latched: out.latched}
	if errors.Is(err, errLLMFailed) {
		var flagErr error
		if fs, ok := rp.store.(StageFailureStore); ok {
			flagErr = fs.MarkDigestStageFailed(ctx, item.ref, uint16(AllEnrichmentStages), storage.EnrichmentInputHash(item.eng), item.eng.UpdatedAt)
		} else {
			flagErr = rp.store.SetDigestFlag(ctx, item.ref, DigestEnrichFailed)
		}
		if flagErr != nil {
			if !errors.Is(flagErr, storage.ErrNotFound) && !errors.Is(flagErr, ErrEnrichmentSupersededDeleted) && !errors.Is(flagErr, mbp.ErrNotLeader) {
				slog.Warn("retroactive processor: cannot record failed enrichment", "engram_id", item.ref.ID.String(), "error", flagErr)
			}
		} else {
			progress.latched++
		}
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, circuit.ErrOpen) || IsProviderError(err) || provider.IsProviderOrTransportError(err) {
		progress.state = passFailed
	}
	return progress
}

func (rp *RetroactiveProcessor) processEnrichEngram(ctx context.Context, ref EngramRef, eng *Engram) error {
	out := rp.processEnrichEngramOutcome(ctx, ref, eng)
	if out.notLeader {
		return mbp.ErrNotLeader
	}
	if out.skipped {
		return ErrEnrichmentSupersededDeleted
	}
	if out.err != nil {
		return out.err
	}
	if len(out.http400) > 0 {
		return out.http400[0]
	}
	return nil
}

func (rp *RetroactiveProcessor) processEnrichEngramOutcome(ctx context.Context, ref EngramRef, eng *Engram) enrichOutcome {
	enrich, ok := rp.plugin.(EnrichPlugin)
	if !ok {
		return enrichOutcome{completed: true}
	}

	if !eng.ValidUntil.IsZero() && !eng.ValidUntil.After(time.Now()) {
		return enrichOutcome{skipped: true}
	}

	stages, err := PendingEnrichmentStages(ctx, rp.store, ref, eng)
	if err != nil {
		return enrichOutcome{err: err}
	}
	atomicStore, isAtomic := rp.store.(AtomicEnrichmentStore)
	stageStore, isStageStore := rp.store.(StageFailureStore)
	inputHash := storage.EnrichmentInputHash(eng)

	if stages == 0 {
		if isAtomic {
			opts := AtomicEnrichmentOptions{
				RequireLive:       true,
				ExpectedInputHash: inputHash,
				ExtraDigestFlags:  rp.flagBit,
			}
			writeErr := persistEnrichmentResult(ctx, rp.store, ref, 0, &EnrichmentResult{}, false, opts)
			if errors.Is(writeErr, ErrEnrichmentSupersededDeleted) {
				return enrichOutcome{skipped: true}
			}
			if errors.Is(writeErr, mbp.ErrNotLeader) {
				return enrichOutcome{notLeader: true}
			}
			if writeErr != nil {
				return enrichOutcome{err: writeErr}
			}
			return enrichOutcome{completed: true, alreadyFlagged: true}
		}
		return enrichOutcome{err: ErrNothingToEnrich}
	}

	var priorFailed uint16
	if isStageStore {
		priorFailed, err = stageStore.FailedStagesForEngram(ctx, ref.WS, eng)
		if err != nil {
			return enrichOutcome{err: err}
		}
		stages &^= EnrichmentStages(priorFailed)
		if priorFailed&uint16(DigestEntities) != 0 {
			if flags, fErr := rp.store.GetDigestFlags(ctx, ref); fErr == nil && flags&uint16(DigestEntities) == 0 {
				stages &^= DigestRelationships
			}
		}
		if stages == 0 {
			return enrichOutcome{skipped: true}
		}
	}

	enrichCtx, relReady, scanErr := EnrichContextWithCommittedEntities(ctx, rp.store, ref, stages)
	if scanErr != nil {
		return enrichOutcome{err: scanErr}
	}
	if !relReady {
		stages &^= DigestRelationships
		if stages == 0 {
			return enrichOutcome{skipped: true}
		}
	}
	result, enrichErr := enrich.Enrich(enrichCtx, eng, stages)

	split := SplitEnrichmentErrors(enrichErr, stages)
	systemicErr := split.SystemicErr
	http400 := split.HTTP400
	permFailedMask := uint16(split.PermStageMask)

	updatedAt := eng.UpdatedAt
	if result != nil || (isStageStore && permFailedMask != 0) {
		toPersist := result
		if toPersist == nil {
			toPersist = &EnrichmentResult{}
		}
		opts := AtomicEnrichmentOptions{
			RequireLive:       true,
			ExpectedInputHash: inputHash,
		}
		if isStageStore && permFailedMask != 0 {
			opts.FailedStageFlags = permFailedMask
		}
		if enrichErr == nil && priorFailed == 0 {
			opts.ExtraDigestFlags = rp.flagBit
		}
		var writeErr error
		if isAtomic {
			var outcome AtomicEnrichmentOutcome
			outcome, writeErr = atomicStore.ApplyEnrichmentAtomicWithOutcome(ctx, ref, stages&toPersist.CompletedStages(), toPersist, opts)
			updatedAt = outcome.UpdatedAt
		} else {
			writeErr = persistEnrichmentResult(ctx, rp.store, ref, stages, toPersist, false, opts)
		}
		if writeErr != nil {
			if errors.Is(writeErr, ErrEnrichmentSupersededDeleted) {
				return enrichOutcome{skipped: true}
			}
			if errors.Is(writeErr, mbp.ErrNotLeader) {
				return enrichOutcome{notLeader: true}
			}
			return enrichOutcome{err: errors.Join(writeErr, enrichErr)}
		}
	}

	if enrichErr == nil {
		if result == nil {
			return enrichOutcome{err: errLLMFailed}
		}
		return enrichOutcome{completed: true, alreadyFlagged: isAtomic, madeProviderCall: true}
	}

	latched := 0
	if isStageStore && permFailedMask != 0 {
		latched = 1
	}
	if systemicErr != nil {
		return enrichOutcome{latched: latched, err: systemicErr}
	}
	if len(http400) > 0 {
		return enrichOutcome{latched: latched, http400: http400, updatedAt: updatedAt}
	}
	if isStageStore && permFailedMask != 0 {
		return enrichOutcome{latched: latched}
	}
	if errors.Is(enrichErr, ErrNothingToEnrich) {
		return enrichOutcome{err: ErrNothingToEnrich}
	}
	return enrichOutcome{err: fmt.Errorf("%w: %w", errLLMFailed, enrichErr)}
}
