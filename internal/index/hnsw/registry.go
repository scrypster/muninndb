package hnsw

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/types"
)

// Registry is a multi-vault HNSW index registry.
// It lazily creates and caches one *Index per vault workspace prefix.
// It implements both activation.HNSWIndex and trigger.HNSWIndex (both have the
// same Search signature: Search(ctx, ws [8]byte, vec []float32, topK int) ([]ScoredID, error)).
type Registry struct {
	v2             *vectorRegistry
	mu             sync.RWMutex
	indexes        map[[8]byte]*Index
	loading        map[[8]byte]chan struct{}
	db             *pebble.DB
	efConstruction int // 0 → use package default (200)
	efSearch       int // 0 → use package default (50)

	// Memory thresholds (bytes). Zero means no limit / no warning.
	warnThresholdBytes atomic.Int64
	budget             *MemoryBudget
	lastWarnNano       atomic.Int64
	loadErrHook        func() error
	closed             bool
	forceGraph         bool
	clearing           map[[8]byte]int

	// repairHook is a test-only seam called at a repair's named stages, with
	// the vault being repaired. Always nil in production.
	repairHook func(ws [8]byte, stage string)
}

// warnThrottleInterval is the minimum gap between repeated memory-warning log lines.
const warnThrottleInterval = 60 * time.Second

// NewRegistry creates a new Registry backed by the provided Pebble database.
func NewRegistry(db *pebble.DB) *Registry { return NewRegistryWithParams(db, 0, 0) }

func NewRegistryWithEfConstruction(db *pebble.DB, efConstruction int) *Registry {
	return NewRegistryWithParams(db, efConstruction, 0)
}

func NewRegistryWithParams(db *pebble.DB, efConstruction, efSearch int) *Registry {
	return NewRegistryWithBudget(db, efConstruction, efSearch, &MemoryBudget{})
}

func NewRegistryWithBudget(db *pebble.DB, efConstruction, efSearch int, budget *MemoryBudget) *Registry {
	if budget == nil {
		budget = &MemoryBudget{}
	}
	return &Registry{indexes: make(map[[8]byte]*Index), db: db, efConstruction: efConstruction, efSearch: efSearch, budget: budget}
}

// SetWarnThresholdBytes configures the soft warning threshold.
// When total in-memory vector bytes exceed this value, a throttled slog.Warn
// is emitted (at most once per 60 s). Zero disables the threshold.
func (r *Registry) SetWarnThresholdBytes(n int64) {
	r.warnThresholdBytes.Store(n)
}

func (r *Registry) SetMaxBytes(n int64)  { r.budget.maxBytes.Store(n) }
func (r *Registry) ResidentBytes() int64 { return r.budget.ResidentBytes() }

func (r *Registry) getOrCreate(ws [8]byte) *Index {
	for {
		if idx := r.get(ws); idx != nil {
			return idx
		}
		r.mu.Lock()
		if idx := r.indexes[ws]; idx != nil {
			r.mu.Unlock()
			return idx
		}
		if wait := r.loading[ws]; wait != nil {
			r.mu.Unlock()
			<-wait
			continue
		}
		idx := NewWithParams(r.db, ws, r.efConstruction, r.efSearch)
		if r.clearing[ws] > 0 || r.closed {
			idx.closed = true
			r.mu.Unlock()
			return idx
		}
		if r.loading == nil {
			r.loading = make(map[[8]byte]chan struct{})
		}
		done := make(chan struct{})
		r.loading[ws] = done
		idx.loadErrHook = r.loadErrHook
		idx.forceGraph = r.forceGraph
		idx.budget = r.budget
		idx.hold = idx.budget.reserve(0)
		if h := r.repairHook; h != nil {
			idx.hook = func(stage string) { h(ws, stage) }
		}
		r.mu.Unlock()

		repair, err := idx.load()
		idx.loadErr = err
		r.mu.Lock()
		if idx.loadErr != nil {
			slog.Error("hnsw: failed to load graph; retrying on next access", "error", idx.loadErr)
		} else if r.closed || r.clearing[ws] > 0 {
			idx.Close()
		} else {
			r.indexes[ws] = idx
			if repair {
				idx.startRepair()
			}
		}
		delete(r.loading, ws)
		close(done)
		r.mu.Unlock()
		return idx
	}
}

var ErrRebuildInProgress = errors.New("hnsw: a rebuild of this vault's vector graph is already in progress")

func (r *Registry) RebuildVault(ws [8]byte) error {
	if r.v2 != nil {
		return r.withGraph(context.Background(), ws, true, nil)
	}
	idx := r.getOrCreate(ws)
	if err := idx.LoadError(); err != nil {
		return err
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.startRepair()
}

// WaitRepairs blocks until every loaded vault's background graph repair has
// finished (or been cancelled). Test and measurement seam; production never
// needs to wait — searches are served throughout.
func (r *Registry) WaitRepairs() {
	for _, idx := range r.snapshotIndexes() {
		idx.waitRepair()
	}
}

func (r *Registry) Close() {
	r.mu.Lock()
	r.closed = true
	if r.v2 != nil {
		vaults := r.v2.vaults
		r.v2.vaults = nil
		r.mu.Unlock()
		for _, v := range vaults {
			v.close()
		}
		return
	}
	var pending []chan struct{}
	for _, done := range r.loading {
		pending = append(pending, done)
	}
	r.mu.Unlock()
	for _, done := range pending {
		<-done
	}
	for _, idx := range r.snapshotIndexes() {
		idx.Close()
	}
}

// RebuildStatus returns the vault's graph-repair status when its index is
// loaded and a repair has been needed since; nil otherwise. Never loads.
func (r *Registry) RebuildStatus(ws [8]byte) *RebuildStatus {
	if r.v2 != nil {
		return r.statusV2(ws)
	}
	if idx := r.get(ws); idx != nil {
		return idx.RebuildStatus()
	}
	return nil
}

func (r *Registry) snapshotIndexes() []*Index {
	r.mu.RLock()
	defer r.mu.RUnlock()
	idxs := make([]*Index, 0, len(r.indexes))
	for _, idx := range r.indexes {
		idxs = append(idxs, idx)
	}
	return idxs
}

// Search implements activation.HNSWIndex and trigger.HNSWIndex.
// It delegates to the per-vault Index.
// A query vector whose dimension differs from the vault's established
// dimension returns a *types.DimMismatchError instead of silently scoring 0 against
// every node (issue #582); callers already degrade to FTS on search errors.
func (r *Registry) Search(ctx context.Context, ws [8]byte, vec []float32, topK int) ([]ScoredID, error) {
	if r.v2 != nil {
		hits, _, _, err := r.searchV2(ctx, ws, vec, topK, false, nil, 0)
		return hits, err
	}
	idx := r.getOrCreate(ws)
	if err := types.CheckDim(idx.Dim(), len(vec)); err != nil {
		return nil, err
	}
	return idx.Search(ctx, vec, topK)
}

// SearchLive is Search with retired nodes routed through but never counted as
// results; see Index.SearchLive. Same dimension guard as Search.
func (r *Registry) SearchLive(ctx context.Context, ws [8]byte, vec []float32, topK int, retired func([16]byte) bool, shadowBudget int) (live, shadows []ScoredID, stats LiveSearchStats, err error) {
	if r.v2 != nil {
		return r.searchV2(ctx, ws, vec, topK, true, retired, shadowBudget)
	}
	idx := r.getOrCreate(ws)
	if err := types.CheckDim(idx.Dim(), len(vec)); err != nil {
		return nil, nil, stats, err
	}
	return idx.SearchLive(ctx, vec, topK, retired, shadowBudget)
}

// TotalVectors returns the total number of indexed vectors across all vaults.
func (r *Registry) TotalVectors() int {
	if r.v2 != nil {
		n, _ := r.totalV2()
		return n
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	total := 0
	for _, idx := range r.indexes {
		total += idx.Len()
	}
	return total
}

// VaultVectors returns the number of indexed vectors for a single vault.
// Uses getOrCreate to ensure the index is loaded from Pebble if it hasn't
// been accessed since startup.
func (r *Registry) VaultVectors(ws [8]byte) int {
	if r.v2 != nil {
		n, _ := r.sizeV2(ws)
		return n
	}
	return r.getOrCreate(ws).Len()
}

// VaultEmbedDim returns the vector dimension for the given vault's HNSW index.
// Returns 0 if the vault has no indexed vectors yet (dimension not yet established).
func (r *Registry) VaultEmbedDim(ws [8]byte) int {
	if r.v2 != nil {
		_, dim := r.sizeV2(ws)
		return dim
	}
	return r.getOrCreate(ws).Dim()
}

// CachedVaultDim returns the vault's vector dimension when its index is
// already in memory, and 0 otherwise — unlike VaultEmbedDim it never triggers
// a graph load, so callers that only need a cheap dimension peek (e.g. the
// write-side dimension guard) don't pull a whole vault into memory just to
// refuse a vector.
func (r *Registry) CachedVaultDim(ws [8]byte) int {
	if r.v2 != nil {
		_, dim := r.cachedV2(ws)
		return dim
	}
	if idx := r.get(ws); idx != nil {
		return idx.Dim()
	}
	return 0
}

// TotalVectorBytes returns the total in-memory vector size across all vaults.
func (r *Registry) TotalVectorBytes() int64 {
	if r.v2 != nil {
		_, size := r.totalV2()
		return size
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var total int64
	for _, idx := range r.indexes {
		total += idx.VectorBytes()
	}
	return total
}

// VaultVectorBytes returns the in-memory vector size for a single vault.
func (r *Registry) VaultVectorBytes(ws [8]byte) int64 {
	if r.v2 != nil {
		n, dim := r.sizeV2(ws)
		return int64(n) * int64(dim) * 4
	}
	return r.getOrCreate(ws).VectorBytes()
}

func (r *Registry) BeginClear(ws [8]byte) {
	r.mu.Lock()
	if r.clearing == nil {
		r.clearing = map[[8]byte]int{}
	}
	r.clearing[ws]++
	if r.v2 != nil {
		v := r.v2.vaults[ws]
		delete(r.v2.vaults, ws)
		r.mu.Unlock()
		if v != nil {
			v.close()
		}
		return
	}
	wait := r.loading[ws]
	idx := r.indexes[ws]
	delete(r.indexes, ws)
	r.mu.Unlock()
	if wait != nil {
		<-wait
	}
	if idx != nil {
		idx.Close()
	}
}

// EndClear ends a BeginClear after the keys are gone; the next access loads
// the vault afresh.
func (r *Registry) EndClear(ws [8]byte) {
	r.mu.Lock()
	if r.clearing[ws] > 0 {
		r.clearing[ws]--
		if r.clearing[ws] == 0 {
			delete(r.clearing, ws)
		}
	}
	idx := r.indexes[ws]
	delete(r.indexes, ws)
	r.mu.Unlock()
	if idx != nil {
		idx.Close()
	}
}

func (r *Registry) ResetVault(ws [8]byte) {
	r.BeginClear(ws)
	r.EndClear(ws)
}

func (r *Registry) WaitPersisted() { r.WaitRepairs() }

// get returns the per-vault Index if it exists, or nil if it has not been created yet.
// Unlike getOrCreate, this does not lazily create a new index.
func (r *Registry) get(ws [8]byte) *Index {
	r.mu.RLock()
	idx := r.indexes[ws]
	r.mu.RUnlock()
	return idx
}

// TombstoneNode marks a node as deleted in the per-vault Index so it is skipped
// in future Search results. If the vault index has not been loaded yet this is a
// no-op — the node will never appear in results anyway.
func (r *Registry) TombstoneNode(ws [8]byte, id [16]byte) {
	if r.v2 != nil {
		r.ResetVault(ws)
		return
	}
	if idx := r.get(ws); idx != nil {
		idx.Tombstone(id)
	}
}

// IsTombstoned reports whether the node is tombstoned in the vault's index.
// Returns false when the vault index has not been loaded — the node cannot
// appear in results from an index that does not exist, so "not tombstoned" and
// "not present" are the same answer to a caller asking about search visibility.
func (r *Registry) IsTombstoned(ws [8]byte, id [16]byte) bool {
	if r.v2 != nil {
		v, err := r.v2.backend.Pin(context.Background(), ws)
		if err != nil {
			return false
		}
		defer v.Close()
		retired, err := v.Memories().IsRetired(id)
		if err != nil || retired {
			return retired
		}
		deleted, err := v.Memories().IsHardDeleted(id)
		return err == nil && deleted
	}
	if idx := r.get(ws); idx != nil {
		return idx.IsTombstoned(id)
	}
	return false
}

func (r *Registry) InsertMissing(ctx context.Context, ws [8]byte, id [16]byte, vec []float32) error {
	return r.insert(ctx, ws, id, vec, true)
}

func (r *Registry) Insert(ctx context.Context, ws [8]byte, id [16]byte, vec []float32) error {
	return r.insert(ctx, ws, id, vec, false)
}

func (r *Registry) insert(ctx context.Context, ws [8]byte, id [16]byte, vec []float32, missingOnly bool) error {
	if r.v2 != nil {
		return r.insertV2(ctx, ws, id, vec, missingOnly)
	}
	idx := r.getOrCreate(ws)
	if err := idx.LoadError(); err != nil {
		return fmt.Errorf("hnsw: refusing insert, vault graph failed to load: %w", err)
	}
	if err := idx.insertStored(ctx, id, vec, missingOnly); err != nil {
		return err
	}
	if warn := r.warnThresholdBytes.Load(); warn > 0 && r.ResidentBytes() >= warn {
		now := time.Now().UnixNano()
		last := r.lastWarnNano.Load()
		if time.Duration(now-last) >= warnThrottleInterval && r.lastWarnNano.CompareAndSwap(last, now) {
			slog.Warn("hnsw: resident memory exceeds warning threshold", "bytes", r.ResidentBytes(), "threshold", warn)
		}
	}
	return nil
}
