package hnsw

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/dchest/siphash"
	"github.com/scrypster/muninndb/internal/types"
)

type VectorSnapshot struct {
	Sequence uint64
	Vectors  map[[16]byte][]float32
}

type Params struct {
	Space             [8]byte
	SpaceID           [32]byte
	AlgoSeed          uint64
	EfConstruction    int
	ForceGraphForTest bool
	Budget            *MemoryBudget
}

type GraphImage struct {
	sequence uint64
	dim      int
	ids      [][16]byte
	slab     []float32
	slots    map[[16]byte]uint32
	entry    uint32
	levels   []uint8
	offsets  []int
	edges    []uint32
	escapes  int
	owned    *reservation
	closed   atomic.Bool
}

func (g *GraphImage) BaseSequence() uint64 { return g.sequence }

func constructionWidth(ef int) int {
	if ef <= 0 {
		return EfConstruction
	}
	return ef
}

func small(n, dim int) bool { return n <= 1024 && int64(n)*int64(dim)*4 <= 32<<20 }

func (g *GraphImage) vector(i uint32) []float32 {
	off := int(i) * g.dim
	return g.slab[off : off+g.dim]
}

var errNonFinite = errors.New("hnsw: vector contains NaN or infinity")

func validateFinite(v []float32) error {
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return errNonFinite
		}
	}
	return nil
}

func normalize(dst, src []float32) {
	var sum float64
	for _, v := range src {
		sum += float64(v) * float64(v)
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		clear(dst)
		return
	}
	inv := 1 / math.Sqrt(sum)
	for i, v := range src {
		dst[i] = float32(float64(v) * inv)
	}
}

func levelFor(p Params, id [16]byte) uint8 {
	seed := binary.BigEndian.Uint64(p.Space[:])
	if p.SpaceID != ([32]byte{}) {
		seed = siphash.Hash(seed, p.AlgoSeed, p.SpaceID[:])
	}
	h := siphash.Hash(seed, p.AlgoSeed, id[:])
	return uint8(min(16, bits.TrailingZeros64(h)/bits.TrailingZeros(M)))
}

func (g *GraphImage) layer(i uint32, l int) []uint32 {
	off := g.offsets[i]
	if l > 0 {
		off += M0 + 1 + (l-1)*(M+1)
	}
	return g.edges[off : off+1+maxConnections(l)]
}

func (g *GraphImage) neighbors(i uint32, l int) []uint32 {
	block := g.layer(i, l)
	return block[1 : 1+block[0] : len(block)]
}

func (g *GraphImage) set(i uint32, l int, list []uint32) {
	block := g.layer(i, l)
	block[0] = uint32(len(list))
	copy(block[1:], list)
}

func (g *GraphImage) allocateLayers(p Params) {
	n := len(g.ids)
	g.levels = make([]uint8, n)
	g.offsets = make([]int, n)
	size := 0
	for i, id := range g.ids {
		g.levels[i] = levelFor(p, id)
		g.offsets[i] = size
		size += 1 + M0 + int(g.levels[i])*(M+1)
	}
	g.edges = make([]uint32, size)
}

var builderSlots = make(chan struct{}, 2)
var building sync.Map

type spaceKey struct {
	vault [8]byte
	space [32]byte
}

func acquireBuilder(ctx context.Context, key spaceKey) (func(), error) {
	done := make(chan struct{})
	for {
		wait, busy := building.LoadOrStore(key, done)
		if !busy {
			break
		}
		select {
		case <-wait.(chan struct{}):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	release := func() { building.Delete(key); close(done) }
	select {
	case builderSlots <- struct{}{}:
		return func() { <-builderSlots; release() }, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}

func Build(ctx context.Context, s VectorSnapshot, p Params) (*GraphImage, error) {
	unlock, err := acquireBuilder(ctx, spaceKey{p.Space, p.SpaceID})
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var hold *reservation
	if p.Budget != nil {
		n, d := len(s.Vectors), 0
		for _, v := range s.Vectors {
			d = len(v)
			break
		}
		size := stagingBytes(n, d)
		if small(n, d) && !p.ForceGraphForTest && !legacySelectArm() {
			size = flatBytes(n, d)
		}
		hold, _ = p.Budget.tryReserveBuild(size)
		if hold == nil {
			return nil, ErrMemoryBudget
		}
		defer p.Budget.finishBuild()
	}
	g, err := build(ctx, s, p, false, legacySelectArm(), nil)
	if hold != nil {
		if err != nil {
			hold.release()
		} else {
			if !hold.grow(g.bytes() - hold.bytes) {
				hold.release()
				return nil, ErrMemoryBudget
			}
			g.owned = hold
		}
	}
	return g, err
}

func (g *GraphImage) Close() {
	if !g.closed.Swap(true) && g.owned != nil {
		g.owned.retire()
	}
}

func build(ctx context.Context, s VectorSnapshot, p Params, normalized, legacy bool, progress *atomic.Int64) (*GraphImage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n := len(s.Vectors)
	if uint64(n) > math.MaxUint32 {
		return nil, errors.New("hnsw: too many vectors")
	}
	g := &GraphImage{sequence: s.Sequence, ids: make([][16]byte, 0, n), slots: make(map[[16]byte]uint32, n)}
	for id, v := range s.Vectors {
		if len(v) == 0 || len(v) > 65535 {
			return nil, errors.New("hnsw: invalid vector width")
		}
		if err := types.CheckDim(g.dim, len(v)); err != nil {
			return nil, err
		}
		g.dim = len(v)
		g.ids = append(g.ids, id)
	}
	slices.SortFunc(g.ids, func(a, b [16]byte) int { return bytes.Compare(a[:], b[:]) })
	g.slab = make([]float32, n*g.dim)
	for i, id := range g.ids {
		if i%256 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		g.slots[id] = uint32(i)
		v := g.vector(uint32(i))
		if normalized {
			copy(v, s.Vectors[id])
		} else {
			if err := validateFinite(s.Vectors[id]); err != nil {
				return nil, err
			}
			normalize(v, s.Vectors[id])
		}
	}
	if n == 0 || (small(n, g.dim) && !p.ForceGraphForTest && !legacy) {
		if progress != nil {
			progress.Store(int64(n))
		}
		return g, nil
	}
	g.allocateLayers(p)
	b := builder{g: g, legacy: legacy, ef: constructionWidth(p.EfConstruction)}
	b.initGroups()
	if n <= maxCachedPairsN {
		b.cache = make([]float32, n*(n-1)/2)
	}
	for i := range g.ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.insert(uint32(i))
		if progress != nil {
			progress.Add(1)
		}
	}
	if !legacy {
		b.ensureNavigable()
	}
	return g, nil
}
