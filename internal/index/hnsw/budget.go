package hnsw

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

var ErrMemoryBudget = errors.New("hnsw: resident memory budget exceeded")

func NewMemoryBudget(maxBytes int64) *MemoryBudget {
	budget := &MemoryBudget{}
	budget.maxBytes.Store(maxBytes)
	return budget
}

func (b *MemoryBudget) ResidentBytes() int64 { return b.resident.Load() }

func (r *reservation) pin() bool {
	for {
		refs := r.refs.Load()
		if refs == 0 {
			return false
		}
		if r.refs.CompareAndSwap(refs, refs+1) {
			return true
		}
	}
}

type MemoryBudget struct {
	maxBytes  atomic.Int64
	resident  atomic.Int64
	mu        sync.Mutex
	freed     atomic.Uint64
	transient int
	released  chan struct{}
}

func (b *MemoryBudget) tryReserveBuild(n int64) (*reservation, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.reserve(n)
	if r == nil {
		return nil, b.transient > 0
	}
	b.transient++
	return r, false
}

func (b *MemoryBudget) finishBuild() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.transient--
	b.notifyRelease()
}

func (b *MemoryBudget) notifyRelease() {
	b.freed.Add(1)
	if b.released != nil {
		close(b.released)
		b.released = nil
	}
}

func (b *MemoryBudget) waitFor(ctx context.Context, need int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.transient > 0 && ctx.Err() == nil {
		limit := b.maxBytes.Load()
		if limit <= 0 || need <= limit-b.resident.Load() {
			return
		}
		if b.released == nil {
			b.released = make(chan struct{})
		}
		released := b.released
		b.mu.Unlock()
		select {
		case <-released:
		case <-ctx.Done():
		}
		b.mu.Lock()
	}
}

type reservation struct {
	budget  *MemoryBudget
	bytes   int64
	refs    atomic.Int64
	retired bool
}

func (b *MemoryBudget) reserve(n int64) *reservation {
	r := &reservation{budget: b}
	if !r.grow(n) {
		return nil
	}
	r.refs.Store(1)
	return r
}

func (r *reservation) grow(n int64) bool {
	b := r.budget
	if n < 0 {
		b.mu.Lock()
		defer b.mu.Unlock()
		r.bytes += n
		b.resident.Add(n)
		b.notifyRelease()
		return true
	}
	for {
		used, limit := b.resident.Load(), b.maxBytes.Load()
		if n > 0 && limit > 0 && n > limit-used {
			return false
		}
		if b.resident.CompareAndSwap(used, used+n) {
			r.bytes += n
			return true
		}
	}
}

func (r *reservation) tryGrow(n int64) (ok, transient bool) {
	b := r.budget
	epoch := b.freed.Load()
	if r.grow(n) {
		return true, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if epoch != b.freed.Load() && r.grow(n) {
		return true, false
	}
	return false, b.transient > 0
}

func (b *MemoryBudget) tryReserve(n int64) (*reservation, bool) {
	r := &reservation{budget: b}
	if ok, transient := r.tryGrow(n); !ok {
		return nil, transient
	}
	r.refs.Store(1)
	return r, false
}

func (r *reservation) retire() {
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.refs.Add(-1) == 0 {
		r.free()
	} else if r.bytes > 0 {
		r.retired = true
		b.transient++
	}
}

func (r *reservation) release() {
	if r.refs.Add(-1) == 0 {
		r.budget.mu.Lock()
		defer r.budget.mu.Unlock()
		r.free()
	}
}

func (r *reservation) free() {
	if r.retired {
		r.budget.transient--
	}
	if r.bytes > 0 {
		r.budget.resident.Add(-r.bytes)
		r.budget.notifyRelease()
	}
}

func flatBytes(n, d int) int64 { return int64(n) * (int64(d)*4 + 80) }

func (g *GraphImage) bytes() int64 {
	return flatBytes(cap(g.ids), g.dim) + int64(cap(g.edges))*4 + int64(cap(g.levels)) + int64(cap(g.offsets))*8
}

const maxCachedPairsN = 4096

func stagingBytes(n, d int) int64 {
	size := flatBytes(n, d) + int64(n)*2048
	if n <= maxCachedPairsN {
		size += int64(n*(n-1)) * 2
	}
	return size
}
