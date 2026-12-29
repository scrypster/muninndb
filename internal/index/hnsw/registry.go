package hnsw

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

type Registry struct {
	v2                       *vectorRegistry
	mu                       sync.RWMutex
	efConstruction, efSearch int
	warnThresholdBytes       atomic.Int64
	budget                   *MemoryBudget
	closed, forceGraph       bool
	clearing                 map[[8]byte]int
}

// SetWarnThresholdBytes configures the soft warning threshold.
// When total in-memory vector bytes exceed this value, a throttled slog.Warn
// is emitted (at most once per 60 s). Zero disables the threshold.
func (r *Registry) SetWarnThresholdBytes(n int64) {
	r.warnThresholdBytes.Store(n)
}

func (r *Registry) SetMaxBytes(n int64)  { r.budget.maxBytes.Store(n) }
func (r *Registry) ResidentBytes() int64 { return r.budget.ResidentBytes() }

var ErrRebuildInProgress = errors.New("hnsw: a rebuild of this vault's vector graph is already in progress")

func (r *Registry) RebuildVault(ws [8]byte) error {
	return r.withGraph(context.Background(), ws, true, nil)
}

func (r *Registry) Close() {
	r.mu.Lock()
	r.closed = true
	vaults := r.v2.vaults
	r.v2.vaults = nil
	r.mu.Unlock()
	for _, v := range vaults {
		v.close()
	}
}

func (r *Registry) RebuildStatus(ws [8]byte) *RebuildStatus {
	return r.statusV2(ws)
}

func (r *Registry) Search(ctx context.Context, ws [8]byte, vec []float32, topK int) ([]ScoredID, error) {
	hits, _, _, err := r.searchV2(ctx, ws, vec, topK, false, nil, 0)
	return hits, err
}

func (r *Registry) SearchLive(ctx context.Context, ws [8]byte, vec []float32, topK int, retired func([16]byte) bool, shadowBudget int) (live, shadows []ScoredID, stats LiveSearchStats, err error) {
	return r.searchV2(ctx, ws, vec, topK, true, retired, shadowBudget)
}

func (r *Registry) TotalVectors() int {
	n, _ := r.totalV2()
	return n
}

func (r *Registry) VaultVectors(ws [8]byte) int {
	n, _ := r.sizeV2(ws)
	return n
}

func (r *Registry) VaultEmbedDim(ws [8]byte) int {
	_, dim := r.sizeV2(ws)
	return dim
}

func (r *Registry) CachedVaultDim(ws [8]byte) int {
	_, dim := r.cachedV2(ws)
	return dim
}

func (r *Registry) TotalVectorBytes() int64 {
	_, size := r.totalV2()
	return size
}

func (r *Registry) VaultVectorBytes(ws [8]byte) int64 {
	n, dim := r.sizeV2(ws)
	return int64(n) * int64(dim) * 4
}

func (r *Registry) BeginClear(ws [8]byte) {
	r.mu.Lock()
	if r.clearing == nil {
		r.clearing = map[[8]byte]int{}
	}
	r.clearing[ws]++
	v := r.v2.vaults[ws]
	delete(r.v2.vaults, ws)
	r.mu.Unlock()
	if v != nil {
		v.close()
	}
}

func (r *Registry) EndClear(ws [8]byte) {
	r.mu.Lock()
	if r.clearing[ws] > 0 {
		r.clearing[ws]--
		if r.clearing[ws] == 0 {
			delete(r.clearing, ws)
		}
	}
	r.mu.Unlock()
}

func (r *Registry) ResetVault(ws [8]byte) {
	r.BeginClear(ws)
	r.EndClear(ws)
}

func (r *Registry) TombstoneNode(ws [8]byte, id [16]byte) {
	r.ResetVault(ws)
}

func (r *Registry) IsTombstoned(ws [8]byte, id [16]byte) bool {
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

func (r *Registry) InsertMissing(ctx context.Context, ws [8]byte, id [16]byte, vec []float32) error {
	return r.insertV2(ctx, ws, id, vec, true)
}

func (r *Registry) Insert(ctx context.Context, ws [8]byte, id [16]byte, vec []float32) error {
	return r.insertV2(ctx, ws, id, vec, false)
}
