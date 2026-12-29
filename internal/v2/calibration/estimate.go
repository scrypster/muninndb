package calibration

import (
	"bytes"
	"cmp"
	"container/heap"
	"crypto/sha256"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
)

const (
	minHeads   = 64
	maxHeads   = 512
	bootstraps = 200
)

var ErrInconclusive = errors.New("insufficient evidence for a semantic floor")

type Stats struct {
	Pairs          int
	Mean, Sigma, B float64
	Heads, Domains int
	CIWidth        float64
}

type moments struct {
	n        int
	mean, m2 float64
}

func (a *moments) add(x float64) {
	a.n++
	delta := x - a.mean
	a.mean += delta / float64(a.n)
	a.m2 += delta * (x - a.mean)
}

func (a *moments) merge(b moments) {
	if b.n == 0 {
		return
	}
	delta := b.mean - a.mean
	n := a.n + b.n
	a.m2 += b.m2 + delta*delta*float64(a.n)*float64(b.n)/float64(n)
	a.mean += delta * float64(b.n) / float64(n)
	a.n = n
}

func (a moments) stats() Stats {
	sigma := math.Sqrt(a.m2 / float64(a.n))
	return Stats{Pairs: a.n, Mean: a.mean, Sigma: sigma, B: a.mean + 1.3*sigma}
}

func norm(v []float32, dim int) float64 {
	if len(v) != dim {
		return 0
	}
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if !(sum > 0) || math.IsInf(sum, 0) {
		return 0
	}
	return math.Sqrt(sum)
}

type vector struct {
	values []float32
	length float64
}

func (v vector) cosine(w vector) float64 {
	var dot float64
	for i, x := range v.values {
		dot += float64(x) * float64(w.values[i])
	}
	return max(-1, min(1, dot/(v.length*w.length)))
}

func (c *Corpus) prior(queries, passages []vector) (Stats, error) {
	var pop moments
	for i, q := range queries {
		for j, p := range passages {
			if c.domains[i] != c.domains[j] {
				pop.add(q.cosine(p))
			}
		}
	}
	s := pop.stats()
	s.Domains = 20
	if s.Pairs != 24320 || !(s.Sigma > 0 && s.B >= 0 && s.B < 1) {
		return s, ErrInconclusive
	}
	return s, nil
}

type Head struct {
	ID, Domain, Text    string
	SpaceID             [32]byte
	Active              bool
	InputRev, VectorRev uint64
	Vector              []float32
}

type sampleHead struct {
	id, domain, text string
	key              [32]byte
	v                vector
}

type sample []sampleHead

func (s sample) Len() int           { return len(s) }
func (s sample) Less(i, j int) bool { return bytes.Compare(s[i].key[:], s[j].key[:]) > 0 }
func (s sample) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }
func (s *sample) Push(x any)        { *s = append(*s, x.(sampleHead)) }
func (s *sample) Pop() any {
	last := len(*s) - 1
	h := (*s)[last]
	*s = (*s)[:last]
	return h
}

func (s *sample) consider(h Head, profile Profile, seen map[string]bool) {
	if !h.Active || h.ID == "" || seen[h.ID] || h.InputRev != h.VectorRev || h.SpaceID != profile.SpaceID {
		return
	}
	key := sha256.Sum256([]byte(h.ID))
	if len(*s) == maxHeads && bytes.Compare(key[:], (*s)[0].key[:]) >= 0 {
		return
	}
	length := norm(h.Vector, profile.Dim)
	if length == 0 {
		return
	}
	if len(*s) == maxHeads {
		delete(seen, heap.Pop(s).(sampleHead).id)
	}
	seen[h.ID] = true
	heap.Push(s, sampleHead{h.ID, strings.ToLower(h.Domain), h.Text, key, vector{slices.Clone(h.Vector), length}})
}

func (c *Corpus) vault(queries []vector, heads sample) (Stats, error) {
	slices.SortFunc(heads, func(a, b sampleHead) int { return cmp.Compare(a.id, b.id) })
	var blocks [][]moments
	domains := make(map[string]int)
	var pop moments
	used := 0
	for _, h := range heads {
		words := make(map[string]bool)
		for _, term := range terms(h.text) {
			words[term] = true
		}
		before := pop.n
		for i, q := range queries {
			domain := c.domains[i]
			if h.domain == domain || slices.ContainsFunc(c.distinctive[i], func(term string) bool { return words[term] }) {
				continue
			}
			row, ok := domains[domain]
			if !ok {
				row = len(blocks)
				domains[domain] = row
				blocks = append(blocks, make([]moments, len(heads)))
			}
			score := q.cosine(h.v)
			blocks[row][used].add(score)
			pop.add(score)
		}
		if pop.n > before {
			used++
		}
	}
	s := pop.stats()
	s.Heads = used
	s.Domains = len(blocks)
	if s.Heads < minHeads || s.Domains < 12 || !(s.Sigma > 0 && s.B >= 0 && s.B < 1) {
		return s, ErrInconclusive
	}
	for i := range blocks {
		blocks[i] = blocks[i][:used]
	}
	s.CIWidth = intervalWidth(blocks)
	if !(s.CIWidth <= 0.06) {
		return s, ErrInconclusive
	}
	return s, nil
}

func intervalWidth(blocks [][]moments) float64 {
	rng := rand.New(rand.NewPCG(1, estimatorVersion))
	draws := make([]float64, bootstraps)
	cols := make([]int, len(blocks[0]))
	for k := range draws {
		for j := range cols {
			cols[j] = rng.IntN(len(cols))
		}
		var draw moments
		for range blocks {
			row := blocks[rng.IntN(len(blocks))]
			for _, j := range cols {
				draw.merge(row[j])
			}
		}
		if draw.n == 0 {
			return math.Inf(1)
		}
		draws[k] = draw.stats().B
	}
	slices.Sort(draws)
	return draws[bootstraps-1-bootstraps/40] - draws[bootstraps/40]
}
