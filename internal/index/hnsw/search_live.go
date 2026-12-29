package hnsw

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/scrypster/muninndb/internal/rankorder"
	"github.com/scrypster/muninndb/internal/types"
)

type LiveSearchStats struct {
	RetiredSeen     int
	RetiredExpanded int
	RetiredBudget   int
	ExactScan       bool
	Distances       int
}

type hit struct {
	id               [16]byte
	score            float32
	slot             uint32
	changed, retired bool
}

func compareHits(a, b hit) int {
	if d := cmp.Compare(b.score, a.score); d != 0 {
		return d
	}
	if a.id == b.id {
		return 0
	}
	if rankorder.Before(a.id, b.id) {
		return -1
	}
	return 1
}

type beam struct {
	items   []hit
	nearest bool
}

func (h *beam) first(a, b hit) bool {
	if h.nearest {
		return compareHits(a, b) < 0
	}
	return compareHits(a, b) > 0
}

func (h *beam) push(v hit) {
	i := len(h.items)
	h.items = append(h.items, v)
	for i > 0 {
		p := (i - 1) / 2
		if !h.first(v, h.items[p]) {
			break
		}
		h.items[i] = h.items[p]
		i = p
	}
	h.items[i] = v
}

func (h *beam) replace(v hit) {
	i := 0
	for 2*i+1 < len(h.items) {
		child := 2*i + 1
		if child+1 < len(h.items) && h.first(h.items[child+1], h.items[child]) {
			child++
		}
		if !h.first(h.items[child], v) {
			break
		}
		h.items[i] = h.items[child]
		i = child
	}
	h.items[i] = v
}

func (h *beam) pop() hit {
	v := h.items[0]
	n := len(h.items) - 1
	tail := h.items[n]
	h.items = h.items[:n]
	if n > 0 {
		h.replace(tail)
	}
	return v
}

func (h *beam) offer(v hit, k int) {
	if len(h.items) < k {
		h.push(v)
	} else if k > 0 && compareHits(v, h.items[0]) < 0 {
		h.replace(v)
	}
}

func (h *beam) sorted() []hit {
	slices.SortFunc(h.items, compareHits)
	return h.items
}

func (h *beam) results(k int) []ScoredID {
	if len(h.items) == 0 {
		return nil
	}
	out := make([]ScoredID, min(k, len(h.items)))
	for i, v := range h.sorted()[:len(out)] {
		out[i] = ScoredID{ID: v.id, Score: float64(v.score)}
	}
	return out
}

type walk struct {
	seen                    []uint64
	frontier, best, shadows beam
}

var walks = sync.Pool{New: func() any { return &walk{frontier: beam{nearest: true}} }}

func acquireWalk(n int) *walk {
	w := walks.Get().(*walk)
	size := (n + 63) / 64
	w.seen = slices.Grow(w.seen[:0], size)[:size]
	clear(w.seen)
	return w
}

func (w *walk) release() {
	w.frontier.items = w.frontier.items[:0]
	w.best.items = w.best.items[:0]
	w.shadows.items = w.shadows.items[:0]
	walks.Put(w)
}

func (w *walk) visited(i uint32) bool {
	bit := uint64(1) << (i % 64)
	word := &w.seen[i/64]
	if *word&bit != 0 {
		return true
	}
	*word |= bit
	return false
}

func (g *GraphImage) descend(ep uint32, l int, score func(uint32) float32) uint32 {
	best := score(ep)
	for {
		start := ep
		for _, j := range g.neighbors(start, l) {
			if s := score(j); s > best {
				best = s
				ep = j
			}
		}
		if ep == start {
			return ep
		}
	}
}

type filter struct {
	ctx           context.Context
	delta         overlay
	retired       func([16]byte) bool
	shadowBudget  int
	stats         LiveSearchStats
	noBeamTrigger bool
}

func (f *filter) skip(w *walk, v hit) bool {
	if f.retired == nil || !f.retired(v.id) {
		return false
	}
	f.stats.RetiredSeen++
	w.shadows.offer(v, f.shadowBudget)
	return true
}

func (w *walk) search(g *GraphImage, ep uint32, l, ef int, score func(uint32) float32, f *filter) {
	visit := func(i uint32) {
		if w.visited(i) {
			return
		}
		v := hit{slot: i, id: g.ids[i], score: score(i)}
		if f != nil {
			_, v.changed = f.delta.get(v.id)
			v.retired = !v.changed && f.skip(w, v)
		}
		if len(w.best.items) < ef || compareHits(v, w.best.items[0]) <= 0 {
			w.frontier.push(v)
			if !v.changed && !v.retired {
				w.best.offer(v, ef)
			}
		}
	}
	visit(ep)
	spent := false
	for len(w.frontier.items) > 0 {
		v := w.frontier.pop()
		if len(w.best.items) >= ef && compareHits(v, w.best.items[0]) > 0 {
			break
		}
		if v.retired {
			if f.stats.RetiredExpanded >= f.stats.RetiredBudget {
				spent = true
				continue
			}
			f.stats.RetiredExpanded++
		}
		for _, nb := range g.neighbors(v.slot, l) {
			visit(nb)
		}
	}
	if f != nil && (spent || len(w.best.items) < ef || (!f.noBeamTrigger && f.stats.RetiredExpanded >= ef)) {
		for i, id := range g.ids {
			if i%256 == 0 && f.ctx.Err() != nil {
				return
			}
			if w.visited(uint32(i)) {
				continue
			}
			f.stats.ExactScan = true
			if _, changed := f.delta.get(id); changed {
				continue
			}
			v := hit{id: id, score: score(uint32(i))}
			if !f.skip(w, v) {
				w.best.offer(v, ef)
			}
		}
	}
}

func (idx *Index) Search(ctx context.Context, query []float32, k int) ([]ScoredID, error) {
	hits, _, _, err := idx.SearchLive(ctx, query, k, nil, 0)
	return hits, err
}

func (g *GraphImage) SearchLive(ctx context.Context, query []float32, k, ef int, retired func([16]byte) bool, shadowBudget int) ([]ScoredID, []ScoredID, LiveSearchStats, error) {
	if g.closed.Load() || g.owned != nil && !g.owned.pin() {
		return nil, nil, LiveSearchStats{}, errors.New("hnsw: closed graph image")
	}
	if g.owned != nil {
		defer g.owned.release()
	}
	if ef <= 0 {
		ef = EfSearch
	}
	v := view{graph: g, dim: g.dim, count: len(g.ids)}
	return v.search(ctx, query, k, ef, retired, shadowBudget, false, false)
}

func (idx *Index) SearchLive(ctx context.Context, query []float32, k int, retired func([16]byte) bool, shadowBudget int) (live, shadows []ScoredID, stats LiveSearchStats, err error) {
	view := idx.pin()
	defer view.release()
	exact := small(view.count, view.dim) && !idx.forceGraph && !idx.legacy
	return view.search(ctx, query, k, idx.efS(), retired, shadowBudget, exact, idx.noRetiredBeamTrigger)
}

func (view view) search(ctx context.Context, query []float32, k, ef int, retired func([16]byte) bool, shadowBudget int, exact, noBeamTrigger bool) (live, shadows []ScoredID, stats LiveSearchStats, err error) {
	if err := validateFinite(query); err != nil {
		return nil, nil, stats, err
	}
	if (view.count == 0 && view.disk == nil) || k <= 0 {
		return nil, nil, stats, nil
	}
	if err := types.CheckDim(view.dim, len(query)); err != nil {
		return nil, nil, stats, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, stats, err
	}
	q := make([]float32, len(query))
	normalize(q, query)
	ef = max(k, ef)
	f := filter{ctx: ctx, delta: view.delta, retired: retired, shadowBudget: shadowBudget, noBeamTrigger: noBeamTrigger}
	f.stats.RetiredBudget = max(ef, view.count/M0)
	g := view.graph
	w := acquireWalk(len(g.ids))
	defer w.release()
	offer := func(id [16]byte, v []float32) {
		f.stats.Distances++
		h := hit{id: id, score: dot(q, v)}
		if !f.skip(w, h) {
			w.best.offer(h, k)
		}
	}
	if view.disk != nil {
		f.stats.ExactScan = true
		if err := view.disk.scanDisk(ctx, view.disk.db, view.dim, offer); err != nil {
			return nil, nil, f.stats, err
		}
		return w.best.results(k), w.shadows.results(shadowBudget), f.stats, nil
	}
	if len(g.levels) == 0 || exact {
		f.stats.ExactScan = true
		for i, id := range g.ids {
			if i%256 == 0 && ctx.Err() != nil {
				return nil, nil, f.stats, ctx.Err()
			}
			if _, changed := view.delta.get(id); !changed {
				offer(id, g.vector(uint32(i)))
			}
		}
	} else {
		if int(g.entry) >= len(g.ids) {
			return nil, nil, stats, ErrEntryWithoutVector
		}
		score := func(i uint32) float32 {
			f.stats.Distances++
			return dot(q, g.vector(i))
		}
		ep := g.entry
		for l := int(g.levels[ep]); l > 0; l-- {
			ep = g.descend(ep, l, score)
		}
		w.search(g, ep, 0, ef, score, &f)
	}
	for _, bucket := range view.delta.buckets {
		if ctx.Err() != nil {
			return nil, nil, f.stats, ctx.Err()
		}
		for id, v := range bucket {
			if v != nil {
				offer(id, v)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, f.stats, err
	}
	return w.best.results(k), w.shadows.results(shadowBudget), f.stats, nil
}
