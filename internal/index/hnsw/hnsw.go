package hnsw

import (
	"context"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
)

const (
	M              = 16
	M0             = 32
	EfConstruction = 200
	EfSearch       = 50
)

type ScoredID struct {
	ID    [16]byte
	Score float64
}

var ErrEntryWithoutVector = errors.New("hnsw: entry point has no vector; vector search unavailable for this vault until its graph is rebuilt")

type overlay struct {
	buckets [64]map[[16]byte][]float32
	size    int
	bytes   int64
}

func bucketFor(id [16]byte) int { return int(id[0]^id[7]^id[15]) % 64 }

func (o *overlay) get(id [16]byte) ([]float32, bool) {
	v, ok := o.buckets[bucketFor(id)][id]
	return v, ok
}

func (o *overlay) put(id [16]byte, v []float32) {
	i := bucketFor(id)
	bucket := maps.Clone(o.buckets[i])
	if bucket == nil {
		bucket = make(map[[16]byte][]float32)
	}
	old, ok := bucket[id]
	if !ok {
		o.size++
	}
	o.bytes += deltaBytes(v) - deltaBytes(old)
	bucket[id] = v
	o.buckets[i] = bucket
}

func (o *overlay) delete(id [16]byte) {
	i := bucketFor(id)
	v, ok := o.buckets[i][id]
	if !ok {
		return
	}
	bucket := maps.Clone(o.buckets[i])
	delete(bucket, id)
	o.buckets[i] = bucket
	o.size--
	o.bytes -= deltaBytes(v)
}

func deltaBytes(v []float32) int64 {
	if v == nil {
		return 0
	}
	return int64(len(v))*4 + 64
}

type Index struct {
	mu                                       sync.RWMutex
	writes                                   sync.Mutex
	db                                       *pebble.DB
	ws                                       [8]byte
	dim, count                               int
	sequence                                 uint64
	base                                     atomic.Pointer[GraphImage]
	delta                                    overlay
	pending                                  *overlay
	hold                                     *reservation
	budget                                   *MemoryBudget
	deleted                                  sync.Map
	efConstruction, efSearch                 int
	legacy, forceGraph, noRetiredBeamTrigger bool
	loadErrHook                              func() error
	loadErr                                  error
	repair                                   repairState
	hook                                     func(string)
	closed, running, persist                 bool
	diskOnly                                 bool
}

type view struct {
	graph      *GraphImage
	delta      overlay
	dim, count int
	sequence   uint64
	hold       *reservation
	disk       *Index
}

func (idx *Index) pin() view {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	idx.hold.refs.Add(1)
	v := idx.current()
	if idx.diskOnly {
		v.disk = idx
	}
	return v
}

func (idx *Index) current() view {
	return view{graph: idx.base.Load(), delta: idx.delta, dim: idx.dim, count: idx.count, sequence: idx.sequence, hold: idx.hold}
}

func (v view) release() { v.hold.release() }

func (v view) snapshot() VectorSnapshot {
	s := VectorSnapshot{Sequence: v.sequence, Vectors: make(map[[16]byte][]float32, v.count)}
	for i, id := range v.graph.ids {
		if _, ok := v.delta.get(id); !ok {
			s.Vectors[id] = v.graph.vector(uint32(i))
		}
	}
	for _, bucket := range v.delta.buckets {
		for id, vec := range bucket {
			if vec != nil {
				s.Vectors[id] = vec
			}
		}
	}
	return s
}

func New(db *pebble.DB, ws [8]byte) *Index { return NewWithParams(db, ws, 0, 0) }
func NewWithEfConstruction(db *pebble.DB, ws [8]byte, efC int) *Index {
	return NewWithParams(db, ws, efC, 0)
}
func NewWithParams(db *pebble.DB, ws [8]byte, efC, efS int) *Index {
	idx := &Index{db: db, ws: ws, efConstruction: constructionWidth(efC), efSearch: efS, legacy: legacySelectArm(), budget: &MemoryBudget{}}
	idx.base.Store(&GraphImage{})
	idx.hold = idx.budget.reserve(0)
	return idx
}

func (idx *Index) Dim() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.dim
}
func (idx *Index) Len() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.count
}
func (idx *Index) VectorBytes() int64 {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return int64(idx.count) * int64(idx.dim) * 4
}
func (idx *Index) LoadError() error { return idx.loadErr }
func (idx *Index) efS() int {
	if idx.efSearch > 0 {
		return idx.efSearch
	}
	return EfSearch
}

func (idx *Index) present(id [16]byte) bool {
	if v, ok := idx.delta.get(id); ok {
		return v != nil
	}
	_, ok := idx.base.Load().slots[id]
	return ok
}

func (idx *Index) writePresence(id [16]byte) (bool, error) {
	idx.mu.RLock()
	if !idx.diskOnly {
		present := idx.present(id)
		idx.mu.RUnlock()
		return present, nil
	}
	idx.mu.RUnlock()
	if idx.IsTombstoned(id) {
		return false, nil
	}
	_, closer, err := idx.db.Get(keys.HNSWNodeKey(idx.ws, id, 0xff))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, closer.Close()
}

func (idx *Index) Tombstone(id [16]byte) {
	idx.writes.Lock()
	defer idx.writes.Unlock()
	present, _ := idx.writePresence(id)
	idx.deleted.Store(id, struct{}{})
	idx.remove(id, present)
}

func (idx *Index) remove(id [16]byte, present bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.closed || !present {
		return
	}
	idx.count--
	if idx.diskOnly {
		idx.sequence++
		idx.deferred()
		return
	}
	g := idx.base.Load()
	if len(g.levels) == 0 && idx.pending == nil && idx.hold.refs.Load() == 1 && idx.delta.size == 0 {
		slot := g.slots[id]
		last := uint32(len(g.ids) - 1)
		copy(g.vector(slot), g.vector(last))
		g.ids[slot] = g.ids[last]
		g.slots[g.ids[slot]] = slot
		delete(g.slots, id)
		g.ids = g.ids[:last]
		g.slab = g.slab[:int(last)*g.dim]
		idx.sequence++
		g.sequence = idx.sequence
		return
	}

	idx.change(id, nil)
}

func (idx *Index) IsTombstoned(id [16]byte) bool {
	_, ok := idx.deleted.Load(id)
	return ok
}

func (idx *Index) Insert(id [16]byte, vec []float32) error {
	idx.writes.Lock()
	defer idx.writes.Unlock()
	if err := idx.validateVector(vec); err != nil {
		return err
	}
	idx.mu.RLock()
	diskOnly, present := idx.diskOnly, idx.present(id)
	idx.mu.RUnlock()
	if diskOnly {
		return ErrMemoryBudget
	}
	return idx.put(id, vec, present)
}

func (idx *Index) put(id [16]byte, vec []float32, present bool) error {
	v := make([]float32, len(vec))
	normalize(v, vec)
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.closed {
		return errors.New("hnsw: closed index")
	}
	idx.dim = len(vec)
	idx.deleted.Delete(id)
	if idx.diskOnly {
		if !present {
			idx.count++
		}
		idx.sequence++
		idx.deferred()
		return nil
	}
	for {
		pinned := idx.hold.refs.Load() > 1
		if present && idx.replaceExact(id, v) {
			return nil
		}
		if !present && idx.appendExact(id, v) {
			idx.count++
			idx.sequence++
			if idx.legacy || idx.forceGraph {
				idx.startRepair()
			}
			return nil
		}
		old, _ := idx.delta.get(id)
		extra := deltaBytes(v)
		if idx.hold.refs.Load() == 1 && idx.pending == nil {
			extra -= deltaBytes(old)
			idx.reclaim()
		}
		ok, transient := idx.hold.tryGrow(extra)
		if ok {
			break
		}
		idx.stage("growth-blocked")
		if pinned && idx.hold.refs.Load() == 1 {
			continue
		}
		if idx.pending != nil {
			done := idx.cancelRepair()
			idx.mu.Unlock()
			<-done
			idx.mu.Lock()
			continue
		}
		if !idx.persist {
			return ErrMemoryBudget
		}
		if !present {
			idx.count++
		}
		idx.sequence++
		idx.diskOnly = true
		idx.releaseImage()
		idx.deferred()
		if !idx.running && (transient || pinned) {
			idx.startRepair()
		}
		return nil
	}
	if !present {
		idx.count++
	}
	idx.change(id, v)
	return nil
}

func (idx *Index) replaceExact(id [16]byte, v []float32) bool {
	g := idx.base.Load()
	if len(g.levels) != 0 || idx.pending != nil || idx.delta.size != 0 || idx.hold.refs.Load() != 1 {
		return false
	}
	idx.sequence++
	copy(g.vector(g.slots[id]), v)
	g.sequence = idx.sequence
	return true
}

func (idx *Index) appendExact(id [16]byte, v []float32) bool {
	g := idx.base.Load()
	if len(g.levels) > 0 || idx.pending != nil || idx.delta.size != 0 || !small(idx.count+1, idx.dim) {
		return false
	}
	n := len(g.ids)
	next := &GraphImage{sequence: idx.sequence + 1, dim: idx.dim, ids: g.ids, slab: g.slab, slots: g.slots}
	if n == cap(g.ids) {
		capacity := min(max(1, n*2), 1024, (32<<20)/(idx.dim*4))
		bytes := flatBytes(capacity, idx.dim)
		hold := idx.budget.reserve(bytes)
		if hold == nil {
			return false
		}
		idx.hold.retire()
		idx.hold = hold
		next.slab = make([]float32, len(g.slab), capacity*idx.dim)
		copy(next.slab, g.slab)
		next.ids = make([][16]byte, n, capacity)
		copy(next.ids, g.ids)
		next.slots = make(map[[16]byte]uint32, capacity)
		maps.Copy(next.slots, g.slots)
	}
	if n < cap(g.ids) && idx.hold.refs.Load() > 1 {
		next.slots = maps.Clone(g.slots)
	}
	next.slots[id] = uint32(n)
	next.ids = append(next.ids, id)
	next.slab = append(next.slab, v...)
	idx.base.Store(next)
	return true
}

func (idx *Index) reclaim() {
	surplus := idx.hold.bytes - idx.base.Load().bytes() - idx.delta.bytes
	if surplus > 0 {
		idx.hold.grow(-surplus)
	}
}

func (idx *Index) change(id [16]byte, v []float32) {
	idx.sequence++
	if _, base := idx.base.Load().slots[id]; v == nil && !base {
		idx.delta.delete(id)
	} else {
		idx.delta.put(id, v)
	}
	if idx.hold.refs.Load() == 1 && idx.pending == nil {
		idx.reclaim()
	}
	if idx.pending != nil {
		idx.pending.put(id, v)
	}
	if idx.needsBuild() {
		idx.startRepair()
	}
}

func (idx *Index) exact() bool {
	return idx.count == 0 || small(idx.count, idx.dim) && !idx.forceGraph && !idx.legacy
}

func (idx *Index) needsBuild() bool {
	if idx.diskOnly {
		return false
	}
	g := idx.base.Load()
	if idx.exact() {
		return len(g.levels) > 0 || idx.delta.size >= 64 || idx.count == 0 && idx.delta.size > 0
	}
	return len(g.levels) == 0 || idx.delta.size >= rebuildThreshold(len(g.ids))
}

func rebuildThreshold(n int) int {
	return min(512, max(64, (n+19)/20))
}

func (idx *Index) Close() {
	idx.writes.Lock()
	idx.mu.Lock()
	idx.closed = true
	idx.mu.Unlock()
	idx.writes.Unlock()
	idx.stopRepair()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.releaseImage()
	idx.count = 0
	idx.diskOnly = false
}

func (idx *Index) releaseImage() {
	idx.hold.retire()
	idx.hold = idx.budget.reserve(0)
	idx.base.Store(&GraphImage{})
	idx.delta = overlay{}
}

func CosineSimilarity(a, b []float32) float32 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float32
	i := 0
	for ; i+3 < len(a); i += 4 {
		dot += a[i]*b[i] + a[i+1]*b[i+1] + a[i+2]*b[i+2] + a[i+3]*b[i+3]
		na += a[i]*a[i] + a[i+1]*a[i+1] + a[i+2]*a[i+2] + a[i+3]*a[i+3]
		nb += b[i]*b[i] + b[i+1]*b[i+1] + b[i+2]*b[i+2] + b[i+3]*b[i+3]
	}
	for ; i < len(a); i++ {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (float32(math.Sqrt(float64(na))) * float32(math.Sqrt(float64(nb))))
}
func maxConnections(layer int) int {
	if layer == 0 {
		return M0
	}
	return M
}

func (idx *Index) validateVector(vec []float32) error {
	if len(vec) == 0 || len(vec) > 65535 {
		return errors.New("hnsw: invalid vector width")
	}
	if err := types.CheckDim(idx.Dim(), len(vec)); err != nil {
		return err
	}
	return validateFinite(vec)
}

func (idx *Index) StoreVector(id [16]byte, vec []float32) error {
	if err := validateFinite(vec); err != nil {
		return err
	}
	return idx.storeVector(id, vec)
}

func (idx *Index) storeVector(id [16]byte, vec []float32) error {
	key := keys.HNSWNodeKey(idx.ws, id, 0xFF)
	return idx.db.Set(key, encodeVector(vec), pebble.NoSync)
}
func encodeVector(vec []float32) []byte {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.BigEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}
func (idx *Index) DeleteVector(id [16]byte) error {
	idx.writes.Lock()
	defer idx.writes.Unlock()
	present, err := idx.writePresence(id)
	if err != nil {
		return err
	}
	if idx.db != nil {
		if err := idx.db.Delete(keys.HNSWNodeKey(idx.ws, id, 0xff), pebble.NoSync); err != nil {
			return err
		}
	}
	idx.deleted.Delete(id)
	idx.remove(id, present)
	return nil
}

func (idx *Index) insertStored(ctx context.Context, id [16]byte, vec []float32, missingOnly bool) error {
	idx.writes.Lock()
	defer idx.writes.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	idx.mu.RLock()
	closed := idx.closed
	idx.mu.RUnlock()
	if closed {
		return errors.New("hnsw: closed index")
	}
	if err := idx.validateVector(vec); err != nil {
		return err
	}
	present, err := idx.writePresence(id)
	if err != nil {
		return err
	}
	if missingOnly && present {
		return nil
	}
	if err := idx.storeVector(id, vec); err != nil {
		return err
	}
	return idx.put(id, vec, present)
}
