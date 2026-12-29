package hnsw

import (
	"math"
	"slices"
)

type builder struct {
	g          *GraphImage
	legacy     bool
	ef         int
	cache      []float32
	group      []uint32
	prev, next []uint32
}

func (b *builder) score(i, j uint32) float32 {
	if len(b.cache) == 0 || i == j {
		return dot(b.g.vector(i), b.g.vector(j))
	}
	if i < j {
		i, j = j, i
	}
	pos := i*(i-1)/2 + j
	if b.cache[pos] == 0 {
		b.cache[pos] = dot(b.g.vector(i), b.g.vector(j))
	}
	return b.cache[pos]
}

func vecHash(v []float32) uint64 {
	h := uint64(14695981039346656037)
	for _, x := range v {
		h = (h ^ uint64(math.Float32bits(x))) * 1099511628211
	}
	return h
}

func (b *builder) initGroups() {
	n := len(b.g.ids)
	b.group = make([]uint32, n)
	b.prev = make([]uint32, n)
	b.next = make([]uint32, n)
	groups := make(map[uint64][]uint32, n)
	for i := range b.g.ids {
		slot := uint32(i)
		v := b.g.vector(slot)
		h := vecHash(v)
		head := slot
		for _, j := range groups[h] {
			if slices.Equal(b.g.vector(j), v) {
				head = j
				break
			}
		}
		if head == slot {
			groups[h] = append(groups[h], slot)
		}
		b.group[i] = head
	}
}

func (b *builder) insert(i uint32) {
	g := b.g
	h := b.group[i]
	b.prev[i], b.next[i] = b.prev[h], h
	if h == i {
		b.prev[i] = i
	}
	b.next[b.prev[i]] = i
	b.prev[h] = i
	if i == 0 {
		return
	}
	ep := g.entry
	top, level := int(g.levels[ep]), int(g.levels[i])
	score := func(j uint32) float32 { return b.score(i, j) }
	for l := top; l > level; l-- {
		ep = g.descend(ep, l, score)
	}
	for l := min(level, top); l >= 0; l-- {
		w := acquireWalk(len(g.ids))
		w.search(g, ep, l, b.ef, score, nil)
		found := w.best.sorted()
		ep = found[0].slot
		b.selectNeighbors(i, l, found, i)
		w.release()
		for _, nb := range g.neighbors(i, l) {
			old := g.neighbors(nb, l)
			if len(old) < maxConnections(l) && (b.legacy || l != 0 || b.group[nb] != h) {
				g.set(nb, l, append(old, i))
				continue
			}
			var back [M0 + 1]hit
			for k, v := range old {
				back[k] = hit{slot: v, score: b.score(nb, v), id: g.ids[v]}
			}
			back[len(old)] = hit{slot: i, score: b.score(nb, i), id: g.ids[i]}
			candidates := back[:len(old)+1]
			slices.SortFunc(candidates, compareHits)
			b.selectNeighbors(nb, l, candidates, i)
		}
	}
	if level > top {
		g.entry = i
	}
}

func (b *builder) selectNeighbors(base uint32, l int, found []hit, protect uint32) {
	var buf [M0]uint32
	out := buf[:0:maxConnections(l)]
	ring := !b.legacy && l == 0
	if ring && b.prev[base] != base {
		out = append(out, b.prev[base])
		if b.next[base] != b.prev[base] {
			out = append(out, b.next[base])
		}
	}
	peers := len(out)
	if protect != base && (!ring || b.group[protect] != b.group[base]) {
		out = append(out, protect)
	}
	rejected := found[:0]
	for _, c := range found {
		if len(out) == cap(out) {
			break
		}
		if c.slot == protect || (ring && b.group[c.slot] == b.group[base]) {
			continue
		}
		diverse := true
		if !b.legacy {
			for _, j := range out[peers:] {
				if b.group[j] == b.group[c.slot] || b.score(c.slot, j) > c.score {
					diverse = false
					break
				}
			}
		}
		if diverse {
			out = append(out, c.slot)
		} else {
			rejected = append(rejected, c)
		}
	}
	for _, c := range rejected {
		if len(out) == cap(out) {
			break
		}
		out = append(out, c.slot)
	}
	b.g.set(base, l, out)
}

func (g *GraphImage) reverseEdges() [][]uint32 {
	reverse := make([][]uint32, len(g.ids))
	for i := range g.ids {
		for _, j := range g.neighbors(uint32(i), 0) {
			reverse[j] = append(reverse[j], uint32(i))
		}
	}
	return reverse
}

func (g *GraphImage) flood(q []uint32, seen []bool, start uint32, reverse [][]uint32) []uint32 {
	head := len(q)
	seen[start] = true
	q = append(q, start)
	for ; head < len(q); head++ {
		i := q[head]
		adj := g.neighbors(i, 0)
		if reverse != nil {
			adj = reverse[i]
		}
		for _, j := range adj {
			if !seen[j] {
				seen[j] = true
				q = append(q, j)
			}
		}
	}
	return q
}

func (g *GraphImage) disconnected() (int, int) {
	n := len(g.ids)
	seen := make([]bool, n)
	q := g.flood(nil, seen, g.entry, nil)
	out := n - len(q)
	clear(seen)
	q = g.flood(q[:0], seen, g.entry, g.reverseEdges())
	return out, n - len(q)
}

func (g *GraphImage) bridge(from, to uint32) {
	adj := g.neighbors(from, 0)
	if len(adj) == M0 {
		adj = adj[:M0-1]
	}
	g.set(from, 0, append(adj, to))
	g.escapes++
}

func (b *builder) ensureNavigable() {
	g := b.g
	seen := make([]bool, len(g.ids))
	order := g.flood(nil, seen, g.entry, nil)
	for i := range g.ids {
		if !seen[i] {
			g.bridge(order[len(order)-1], uint32(i))
			order = g.flood(order, seen, uint32(i), nil)
		}
	}
	clear(seen)
	reverse := g.reverseEdges()
	back := g.flood(nil, seen, g.entry, reverse)
	for i := len(order) - 1; i >= 0; i-- {
		if node := order[i]; !seen[node] {
			g.bridge(node, g.entry)
			back = g.flood(back, seen, node, reverse)
		}
	}
}
