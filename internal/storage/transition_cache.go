package storage

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"time"
)

const (
	transitionFlushInterval = 30 * time.Second
	transitionEvictAge      = 5 * time.Minute
)

type sourceTransitions struct {
	targets  map[[16]byte]uint32
	loaded   bool
	changes  uint64
	lastUsed time.Time
}

type TransitionRecorder struct {
	cache    *TransitionCache
	sources  map[[16]byte]*sourceTransitions
	lastUsed time.Time
}

type TransitionCache struct {
	mu      sync.Mutex
	vaults  map[[8]byte]*TransitionRecorder
	persist sync.RWMutex
	store   TransitionStore
	now     func() time.Time
	stop    sync.Once
	stopCh  chan struct{}
	doneCh  chan struct{}
}

func NewTransitionCache(store TransitionStore, now func() time.Time) *TransitionCache {
	tc := &TransitionCache{
		vaults: make(map[[8]byte]*TransitionRecorder),
		store:  store,
		now:    now,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	go tc.flushLoop()
	return tc
}

func (tc *TransitionCache) vaultLocked(ws [8]byte) *TransitionRecorder {
	vault := tc.vaults[ws]
	if vault == nil {
		vault = &TransitionRecorder{cache: tc, sources: make(map[[16]byte]*sourceTransitions)}
		tc.vaults[ws] = vault
	}
	vault.lastUsed = tc.now()
	return vault
}

func (tc *TransitionCache) Recorder(ws [8]byte) *TransitionRecorder {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.vaultLocked(ws)
}

func (v *TransitionRecorder) sourceLocked(src [16]byte) *sourceTransitions {
	entry := v.sources[src]
	if entry == nil {
		entry = &sourceTransitions{targets: make(map[[16]byte]uint32)}
		v.sources[src] = entry
	}
	entry.lastUsed = v.lastUsed
	return entry
}

func (tc *TransitionCache) Incr(ws [8]byte, src, dst [16]byte) {
	tc.IncrBy(ws, src, dst, 1)
}

func (tc *TransitionCache) IncrBy(ws [8]byte, src, dst [16]byte, n uint32) {
	tc.Recorder(ws).IncrBy(src, dst, n)
}

func (v *TransitionRecorder) IncrBy(src, dst [16]byte, n uint32) {
	v.cache.mu.Lock()
	defer v.cache.mu.Unlock()
	v.lastUsed = v.cache.now()
	entry := v.sourceLocked(src)
	entry.targets[dst] += n
	entry.changes++
}

func (tc *TransitionCache) loadSource(ctx context.Context, ws [8]byte, src [16]byte) (*sourceTransitions, error) {
	tc.mu.Lock()
	entry := tc.vaultLocked(ws).sourceLocked(src)
	loaded := entry.loaded
	tc.mu.Unlock()
	if loaded {
		return entry, nil
	}

	rows, err := tc.store.GetTopTransitions(ctx, ws, src, math.MaxInt32)
	if err != nil {
		return nil, err
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if !entry.loaded {
		for _, target := range rows {
			entry.targets[target.ID] += target.Count
		}
		entry.loaded = true
	}
	return entry, nil
}

func (tc *TransitionCache) GetTopTransitions(ctx context.Context, ws [8]byte, src [16]byte, topK int) ([]TransitionTarget, error) {
	if topK <= 0 {
		return nil, nil
	}
	entry, err := tc.loadSource(ctx, ws, src)
	if err != nil {
		return nil, err
	}
	tc.mu.Lock()
	if vault := tc.vaults[ws]; vault == nil || vault.sources[src] != entry {
		tc.mu.Unlock()
		return nil, nil
	}
	targets := make([]TransitionTarget, 0, len(entry.targets))
	for dst, count := range entry.targets {
		if count != 0 {
			targets = append(targets, TransitionTarget{ID: dst, Count: count})
		}
	}
	tc.mu.Unlock()
	return rankTransitions(targets, topK), nil
}

func (tc *TransitionCache) flushLoop() {
	defer close(tc.doneCh)
	ticker := time.NewTicker(transitionFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-tc.stopCh:
			tc.flushAndEvict()
			return
		case <-ticker.C:
			tc.flushAndEvict()
		}
	}
}

func (tc *TransitionCache) flushAndEvict() {
	defer func() {
		if r := recover(); r != nil && !IsClosedPanic(r) {
			slog.Error("transition cache: flush panicked", "panic", r)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tc.Flush(ctx); err != nil {
		slog.Warn("transition cache flush failed, skipping eviction", "error", err)
		return
	}
	tc.evictCold(tc.now().Add(-transitionEvictAge))
}

func (tc *TransitionCache) Flush(ctx context.Context) error {
	tc.persist.Lock()
	defer tc.persist.Unlock()

	type pendingSource struct {
		ws      [8]byte
		src     [16]byte
		entry   *sourceTransitions
		changes uint64
	}
	var pending []pendingSource
	tc.mu.Lock()
	for ws, vault := range tc.vaults {
		for src, entry := range vault.sources {
			if entry.changes != 0 {
				pending = append(pending, pendingSource{ws: ws, src: src})
			}
		}
	}
	tc.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}

	sets := make([]TransitionSet, 0, len(pending))
	for i, source := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, err := tc.loadSource(ctx, source.ws, source.src)
		if err != nil {
			return err
		}
		tc.mu.Lock()
		for dst, count := range entry.targets {
			sets = append(sets, TransitionSet{WS: source.ws, Src: source.src, Dst: dst, Count: count})
		}
		pending[i].entry = entry
		pending[i].changes = entry.changes
		tc.mu.Unlock()
	}
	if err := tc.store.SetTransitionBatch(ctx, sets); err != nil {
		return err
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	for _, source := range pending {
		entry := source.entry
		if entry.changes == source.changes {
			entry.changes = 0
		}
	}
	return nil
}

func (tc *TransitionCache) FlushGuard() sync.Locker {
	return tc.persist.RLocker()
}

func (tc *TransitionCache) invalidate(ws [8]byte, scoped bool) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if scoped {
		delete(tc.vaults, ws)
	} else {
		clear(tc.vaults)
	}
}

func (tc *TransitionCache) evictCold(cutoff time.Time) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	for ws, vault := range tc.vaults {
		for src, entry := range vault.sources {
			if entry.changes == 0 && entry.lastUsed.Before(cutoff) {
				delete(vault.sources, src)
			}
		}
		if len(vault.sources) == 0 && vault.lastUsed.Before(cutoff) {
			delete(tc.vaults, ws)
		}
	}
}

func (tc *TransitionCache) Close() {
	tc.stop.Do(func() { close(tc.stopCh) })
	<-tc.doneCh
}

func (tc *TransitionCache) InvalidateVault(ws [8]byte) {
	tc.invalidate(ws, true)
}
