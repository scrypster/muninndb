package hnsw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"slices"
	"sync"

	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

type V2VectorBackend interface {
	Pin(context.Context, [8]byte) (v2.View, error)
	SubmitPinned(context.Context, v2.Stamp, v2.Prepared) (v2.Commit, error)
}

type vectorRegistry struct {
	backend V2VectorBackend
	vaults  map[[8]byte]*vectorVault
}

type vectorVault struct {
	insertMu sync.Mutex
	mu       sync.Mutex
	buildMu  sync.Mutex
	closed   bool
	current  *vectorGeneration
}

type vectorGeneration struct {
	view
	stamp    v2.Stamp
	space    [32]byte
	loaded   bool
	excluded [][16]byte
}

func (g *vectorGeneration) pin() {
	g.graph.owned.pin()
	if g.hold != nil {
		g.hold.pin()
	}
}

func (g *vectorGeneration) unpin() {
	g.graph.owned.release()
	if g.hold != nil {
		g.hold.release()
	}
}

func NewV2Registry(backend V2VectorBackend, budget *MemoryBudget) *Registry {
	if budget == nil {
		budget = &MemoryBudget{}
	}
	r := &Registry{budget: budget}
	r.v2 = &vectorRegistry{backend: backend, vaults: make(map[[8]byte]*vectorVault)}
	return r
}

func (r *Registry) vault(ws [8]byte) (*vectorVault, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.clearing[ws] > 0 {
		return nil, v2.ErrStoreClosed
	}
	vault := r.v2.vaults[ws]
	if vault == nil {
		vault = &vectorVault{}
		r.v2.vaults[ws] = vault
	}
	return vault, nil
}

func (v *vectorVault) replace(next *vectorGeneration) {
	old := v.current
	v.current = next
	if old != nil {
		if next == nil || old.graph != next.graph {
			old.graph.Close()
		}
		if old.hold != nil && (next == nil || old.hold != next.hold) {
			old.hold.retire()
		}
	}
}

func (v *vectorVault) close() {
	v.insertMu.Lock()
	defer v.insertMu.Unlock()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	v.replace(nil)
}

func (r *Registry) cachedV2(ws [8]byte) (int, int) {
	r.mu.RLock()
	vault := r.v2.vaults[ws]
	r.mu.RUnlock()
	if vault == nil {
		return 0, 0
	}
	vault.mu.Lock()
	defer vault.mu.Unlock()
	if vault.current == nil {
		return 0, 0
	}
	return vault.current.count, vault.current.dim
}

func (r *Registry) totalV2() (int, int64) {
	r.mu.RLock()
	keys := make([][8]byte, 0, len(r.v2.vaults))
	for ws := range r.v2.vaults {
		keys = append(keys, ws)
	}
	r.mu.RUnlock()
	var total int
	var size int64
	for _, ws := range keys {
		n, d := r.cachedV2(ws)
		total += n
		size += int64(n) * int64(d) * 4
	}
	return total, size
}

func (r *Registry) sizeV2(ws [8]byte) (int, int) {
	_ = r.withGraph(context.Background(), ws, false, nil)
	return r.cachedV2(ws)
}

func (r *Registry) searchV2(ctx context.Context, ws [8]byte, q []float32, k int, liveOnly bool, retired func([16]byte) bool, shadows int) (live, shadow []ScoredID, stats LiveSearchStats, err error) {
	err = r.withGraph(ctx, ws, false, func(g view, v v2.View) error {
		var readErr error
		if liveOnly {
			external := retired
			retired = func(key [16]byte) bool {
				if readErr != nil {
					return true
				}
				var hidden bool
				hidden, readErr = v.Memories().IsRetired(key)
				return hidden || external != nil && external(key)
			}
		}
		var searchErr error
		ef := r.efSearch
		if ef <= 0 {
			ef = EfSearch
		}
		live, shadow, stats, searchErr = g.search(ctx, q, k, ef, retired, shadows, false, false)
		return errors.Join(searchErr, readErr)
	})
	if err != nil {
		return nil, nil, stats, err
	}
	return
}

func (r *Registry) withGraph(ctx context.Context, ws [8]byte, rebuild bool, visit func(view, v2.View) error) error {
	vault, err := r.vault(ws)
	if err != nil {
		return err
	}
	v, err := r.v2.backend.Pin(ctx, ws)
	if err != nil && (rebuild || !errors.Is(err, v2.ErrVaultNotFound)) {
		return err
	}
	var ptr codec.ActiveSpacePtr
	if v != nil {
		defer v.Close()
		ptr, _, err = v.ActiveSpacePtr()
		if err != nil {
			return err
		}
	}
	if !ptr.HasServing {
		vault.mu.Lock()
		defer vault.mu.Unlock()
		if vault.closed {
			return v2.ErrStoreClosed
		}
		if vault.current == nil || v != nil && v.Stamp().Seq >= vault.current.stamp.Seq {
			vault.replace(nil)
		}
		return nil
	}
	gen, err := r.generation(ctx, vault, v, ptr.ServingSpaceID, rebuild)
	if err != nil {
		return err
	}
	defer gen.unpin()
	if visit != nil {
		return visit(gen.view, v)
	}
	return nil
}

func (g *vectorGeneration) compatible(space [32]byte, stamp v2.Stamp) bool {
	if g == nil || g.space != space || g.stamp.Seq > stamp.Seq {
		return false
	}
	prior := g.stamp
	prior.Seq = stamp.Seq
	prior.ContradictsRev = stamp.ContradictsRev
	return prior == stamp
}

func (g *vectorGeneration) withinThreshold(changes []v2.VectorDeltaRecord) bool {
	return g.delta.size+len(changes) < rebuildThreshold(len(g.graph.ids))
}

func (vault *vectorVault) pinCompatible(space [32]byte, stamp v2.Stamp, rebuild bool) (*vectorGeneration, error) {
	vault.mu.Lock()
	defer vault.mu.Unlock()
	if vault.closed {
		return nil, v2.ErrStoreClosed
	}
	if rebuild || !vault.current.compatible(space, stamp) {
		return nil, nil
	}
	vault.current.pin()
	return vault.current, nil
}

func (r *Registry) generation(ctx context.Context, vault *vectorVault, v v2.View, space [32]byte, rebuild bool) (*vectorGeneration, error) {
	stamp := v.Stamp()
	base, err := vault.pinCompatible(space, stamp, rebuild)
	if err != nil {
		return nil, err
	}
	sameStamp := base != nil && base.stamp == stamp
	if sameStamp {
		if base.withinThreshold(nil) || !vault.buildMu.TryLock() {
			return base, nil
		}
		defer vault.buildMu.Unlock()
	}
	if base != nil {
		defer base.unpin()
	}
	history, excluded, err := vectorVisibility(ctx, v)
	if err != nil {
		return nil, err
	}
	if !sameStamp {
		if base != nil && slices.Equal(base.excluded, excluded) {
			changes, err := v.Vectors().ScanOrderedDeltas(space, base.sequence)
			if err != nil {
				return nil, err
			}
			if base.withinThreshold(changes) || !vault.buildMu.TryLock() {
				return r.overlayGeneration(ctx, vault, v, base, changes)
			}
		} else {
			vault.buildMu.Lock()
		}
		defer vault.buildMu.Unlock()
	}
	current, err := vault.pinCompatible(space, stamp, rebuild)
	if err != nil {
		return nil, err
	}
	if current != nil {
		defer current.unpin()
		if current != base && slices.Equal(current.excluded, excluded) {
			changes, err := v.Vectors().ScanOrderedDeltas(space, current.sequence)
			if err != nil {
				return nil, err
			}
			if current.withinThreshold(changes) {
				return r.overlayGeneration(ctx, vault, v, current, changes)
			}
		}
	}
	next, err := r.buildGeneration(ctx, v, space, history, rebuild)
	if err != nil {
		return nil, err
	}
	next.excluded = excluded
	vault.mu.Lock()
	defer vault.mu.Unlock()
	if vault.closed {
		next.graph.Close()
		return nil, v2.ErrStoreClosed
	}
	next.pin()
	cached := vault.current
	if cached != nil && cached.stamp.Seq > stamp.Seq &&
		cached.graph.sequence > next.graph.sequence && cached.withinThreshold(nil) {
		next.graph.Close()
	} else {
		vault.replace(next)
	}
	return next, nil
}

func vectorVisibility(ctx context.Context, v v2.View) (history, excluded [][16]byte, err error) {
	trash, err := v.Memories().ListByState(codec.StateSoftDeleted)
	if err != nil {
		return nil, nil, err
	}
	for _, key := range trash {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		h, ok, err := v.Memories().GetHeader(key)
		if err != nil {
			return nil, nil, err
		}
		if ok && h.CarriesSupersessionSignature() {
			history = append(history, key)
		} else {
			excluded = append(excluded, key)
		}
	}
	return history, excluded, nil
}

func (r *Registry) overlayGeneration(ctx context.Context, vault *vectorVault, v v2.View, base *vectorGeneration, changes []v2.VectorDeltaRecord) (*vectorGeneration, error) {
	next := *base
	next.stamp = v.Stamp()
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := change.ID
		var values []float32
		if change.Op != codec.VectorDeltaDelete {
			var err error
			values, _, err = visibleVector(v, base.space, id)
			if err != nil {
				return nil, err
			}
			if values != nil {
				if err := types.CheckDim(base.dim, len(values)); err != nil {
					return nil, err
				}
				normalize(values, values)
			}
		}
		_, present := base.graph.slots[id]
		if old, ok := next.delta.get(id); ok {
			present = old != nil
		}
		if present && values == nil {
			next.count--
		} else if !present && values != nil {
			next.count++
		}
		next.delta.put(id, values)
		next.sequence = change.VectorSeq
	}
	vault.mu.Lock()
	defer vault.mu.Unlock()
	if vault.closed {
		return nil, v2.ErrStoreClosed
	}
	if len(changes) > 0 {
		next.hold = r.budget.reserve(next.delta.bytes)
		if next.hold == nil {
			return nil, ErrMemoryBudget
		}
	}
	next.pin()
	if vault.current == base {
		vault.replace(&next)
	} else if next.hold != nil && next.hold != base.hold {
		next.hold.retire()
	}
	return &next, nil
}

func (r *Registry) buildGeneration(ctx context.Context, v v2.View, space [32]byte, history [][16]byte, rebuild bool) (*vectorGeneration, error) {
	stamp := v.Stamp()
	spec, ok, err := v.Vectors().GetSpaceSpec(space)
	if err != nil {
		return nil, err
	}
	if !ok || spec.IsDimensionStub() {
		return nil, v2.ErrNotFound
	}
	snap, err := vectorSnapshot(ctx, v, space, history)
	if err != nil {
		return nil, err
	}
	params := Params{Space: [8]byte(stamp.VaultID[:8]), SpaceID: space, EfConstruction: r.efConstruction, Budget: r.budget, ForceGraphForTest: r.forceGraph}
	m, exists, err := v.LoadHNSWManifest(space)
	if err != nil {
		return nil, err
	}
	var g *GraphImage
	if !rebuild && exists && m.Sequence == snap.Sequence && int(m.Count) == len(snap.Vectors) && int(m.Dim) == int(spec.Dim) {
		g, err = loadV2(ctx, v, m, snap, params)
		if err != nil && !errors.Is(err, errInvalidGeneration) {
			return nil, err
		}
	}
	loaded := g != nil
	if g == nil {
		g, err = Build(ctx, snap, params)
		if err != nil {
			return nil, err
		}
	}
	if rebuild {
		if err = r.saveV2(ctx, stamp, space, g, m.Generation+1); err != nil && !errors.Is(err, v2.ErrTooLarge) {
			g.Close()
			return nil, err
		}
	}
	return &vectorGeneration{view: view{graph: g, dim: int(spec.Dim), count: len(g.ids), sequence: g.sequence}, space: space, stamp: stamp, loaded: loaded}, nil
}

func visibleVector(v v2.View, space [32]byte, key [16]byte) ([]float32, uint64, error) {
	vec, ok, err := v.Vectors().GetVector(space, key)
	if err != nil || !ok || vec.Origin == codec.VectorOriginLegacyUnattributed {
		return nil, 0, err
	}
	h, ok, err := v.Memories().GetHeader(key)
	if err != nil || !ok || h.InputRev != vec.InputRev || h.State == codec.StateSoftDeleted && !h.CarriesSupersessionSignature() {
		return nil, 0, err
	}
	return vec.ToFloat32(), vec.VectorSeq, nil
}

func vectorSnapshot(ctx context.Context, v v2.View, space [32]byte, history [][16]byte) (VectorSnapshot, error) {
	snap := VectorSnapshot{Vectors: make(map[[16]byte][]float32)}
	deltas, err := v.Vectors().ListChangedDeltas(space)
	if err != nil {
		return snap, err
	}
	for _, d := range deltas {
		snap.Sequence = max(snap.Sequence, d.VectorSeq)
	}
	ids, err := v.ListByCreatedDesc(0, [16]byte{})
	if err != nil {
		return snap, err
	}
	for _, key := range append(ids, history...) {
		if err := ctx.Err(); err != nil {
			return snap, err
		}
		values, seq, err := visibleVector(v, space, key)
		if err != nil {
			return snap, err
		}
		if values != nil {
			snap.Vectors[key] = values
			snap.Sequence = max(snap.Sequence, seq)
		}
	}
	return snap, nil
}

func (r *Registry) saveV2(ctx context.Context, stamp v2.Stamp, space [32]byte, g *GraphImage, generation uint64) error {
	var p v2.Prepared
	var err error
	if len(g.ids) == 0 {
		p, err = v2.PrepareDeleteHNSWImage(space)
	} else {
		var chunks [][]byte
		if err := g.pack(ctx, func(chunk []byte) error { chunks = append(chunks, bytes.Clone(chunk)); return nil }); err != nil {
			return err
		}
		m := codec.HNSWManifest{SpaceID: space, Version: 1, Generation: generation, Sequence: g.sequence, Count: uint32(len(g.ids)), Dim: uint32(g.dim), Entry: g.entry, Chunks: uint32(len(chunks)), Construction: uint32(constructionWidth(r.efConstruction)), Legacy: legacySelectArm()}
		p, err = v2.PrepareSaveHNSWImage(m, chunks)
	}
	if err != nil {
		return err
	}
	_, err = r.v2.backend.SubmitPinned(ctx, stamp, p)
	return err
}

func loadV2(ctx context.Context, v v2.View, m codec.HNSWManifest, snap VectorSnapshot, p Params) (*GraphImage, error) {
	n, d := len(snap.Vectors), int(m.Dim)
	if m.Version != 1 || m.SpaceID != p.SpaceID || m.Entry >= m.Count || m.Chunks > m.Count || m.Legacy != legacySelectArm() || int(m.Construction) != constructionWidth(p.EfConstruction) {
		return nil, errInvalidGeneration
	}
	g := &GraphImage{sequence: m.Sequence, dim: d, entry: m.Entry, ids: make([][16]byte, 0, n)}
	for key := range snap.Vectors {
		g.ids = append(g.ids, key)
	}
	slices.SortFunc(g.ids, func(a, b [16]byte) int { return bytes.Compare(a[:], b[:]) })
	flat := small(n, d) && !p.ForceGraphForTest && !m.Legacy
	size := flatBytes(n, d)
	if !flat {
		for _, key := range g.ids {
			size += 9 + 4*int64(M0+1+int(levelFor(p, key))*(M+1))
		}
	}
	g.owned = p.Budget.reserve(size)
	if g.owned == nil {
		return nil, ErrMemoryBudget
	}
	valid := false
	defer func() {
		if !valid {
			g.Close()
		}
	}()
	g.slots = make(map[[16]byte]uint32, n)
	g.slab = make([]float32, n*d)
	if !flat {
		g.allocateLayers(p)
	}
	hash := sha256.New()
	row := uint32(0)
	for i := uint32(0); i < m.Chunks; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunk, ok, err := v.LoadHNSWChunk(p.SpaceID, m.Generation, i)
		if err != nil {
			return nil, err
		}
		if !ok || !checked(chunk) {
			return nil, errInvalidGeneration
		}
		hash.Write(chunk)
		buf := chunk[:len(chunk)-4]
		for len(buf) > 0 {
			if len(buf) < 24 || row >= m.Count {
				return nil, errInvalidGeneration
			}
			key := [16]byte(buf)
			if g.ids[row] != key || len(snap.Vectors[key]) != d {
				return nil, errInvalidGeneration
			}
			g.slots[key] = row
			normalize(g.vector(row), snap.Vectors[key])
			if vecHash(g.vector(row)) != binary.BigEndian.Uint64(buf[16:]) {
				return nil, errInvalidGeneration
			}
			buf = buf[24:]
			if !flat {
				buf, err = g.decodeLayers(row, g.levels[row], buf)
				if err != nil {
					return nil, err
				}
			}
			row++
		}
	}
	if row != m.Count || [32]byte(hash.Sum(nil)) != m.Checksum {
		return nil, errInvalidGeneration
	}
	if err := g.validateLayers(m.Legacy); err != nil {
		return nil, err
	}
	valid = true
	return g, nil
}

func (r *Registry) insertV2(ctx context.Context, ws [8]byte, key [16]byte, values []float32, missingOnly bool) error {
	vault, err := r.vault(ws)
	if err != nil {
		return err
	}
	vault.insertMu.Lock()
	defer vault.insertMu.Unlock()
	if vault.closed {
		return v2.ErrStoreClosed
	}
	if len(values) == 0 || len(values) > 65535 {
		return codec.ErrInvalidVector
	}
	v, err := r.v2.backend.Pin(ctx, ws)
	if err != nil {
		return err
	}
	defer v.Close()
	ptr, ok, err := v.ActiveSpacePtr()
	if err != nil {
		return err
	}
	if !ok || !ptr.HasServing {
		return v2.ErrNotFound
	}
	spec, ok, err := v.Vectors().GetSpaceSpec(ptr.ServingSpaceID)
	if err != nil {
		return err
	}
	if !ok {
		return v2.ErrNotFound
	}
	if err := types.CheckDim(int(spec.Dim), len(values)); err != nil {
		return err
	}
	h, ok, err := v.Memories().GetHeader(key)
	if err != nil {
		return err
	}
	if !ok {
		return v2.ErrNotFound
	}
	existing, ok, err := v.Vectors().GetVector(ptr.ServingSpaceID, key)
	if err != nil {
		return err
	}
	if ok && existing.InputRev == h.InputRev && (missingOnly || slices.Equal(existing.ToFloat32(), values)) {
		return nil
	}
	vec := codec.Vector{Origin: codec.VectorOriginGenerated, InputRev: h.InputRev, Dim: uint16(len(values)), Codec: codec.VectorCodecRawFloat32, Float32: values}
	p, err := v2.PreparePutVector(key, ptr.ServingSpaceID, vec, v2.PriorityInteractive)
	if err != nil {
		return err
	}
	_, err = r.v2.backend.SubmitPinned(ctx, v.Stamp(), p)
	return err
}

func (r *Registry) statusV2(ws [8]byte) *RebuildStatus {
	r.mu.RLock()
	vault := r.v2.vaults[ws]
	r.mu.RUnlock()
	if vault == nil {
		return nil
	}
	vault.mu.Lock()
	defer vault.mu.Unlock()
	if vault.current == nil || vault.current.loaded {
		return nil
	}
	n := vault.current.count
	return &RebuildStatus{State: "complete", Kind: "rebuild", Vectors: n, Done: n, Total: n}
}
