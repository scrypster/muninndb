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
	mu       sync.Mutex
	graph    *GraphImage
	stamp    v2.Stamp
	space    [32]byte
	dim      int
	closed   bool
	loaded   bool
	excluded [][16]byte
}

func NewV2Registry(backend V2VectorBackend, budget *MemoryBudget) *Registry {
	r := NewRegistryWithBudget(nil, 0, 0, budget)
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

func (v *vectorVault) release() {
	if v.graph != nil {
		v.graph.Close()
		v.graph = nil
	}
	v.dim = 0
	v.loaded = false
	v.excluded = nil
}

func (v *vectorVault) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	v.release()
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
	if vault.graph == nil {
		return 0, vault.dim
	}
	return len(vault.graph.ids), vault.dim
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
	err = r.withGraph(ctx, ws, false, func(g *GraphImage, v v2.View) error {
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
		live, shadow, stats, searchErr = g.SearchLive(ctx, q, k, r.efSearch, retired, shadows)
		return errors.Join(searchErr, readErr)
	})
	if err != nil {
		return nil, nil, stats, err
	}
	return
}

func (r *Registry) withGraph(ctx context.Context, ws [8]byte, rebuild bool, visit func(*GraphImage, v2.View) error) error {
	vault, err := r.vault(ws)
	if err != nil {
		return err
	}
	vault.mu.Lock()
	defer vault.mu.Unlock()
	if vault.closed {
		return v2.ErrStoreClosed
	}
	v, err := r.v2.backend.Pin(ctx, ws)
	if !rebuild && errors.Is(err, v2.ErrVaultNotFound) {
		vault.release()
		return nil
	}
	if err != nil {
		return err
	}
	defer v.Close()
	ptr, ok, err := v.ActiveSpacePtr()
	if err != nil {
		return err
	}
	if !ok || !ptr.HasServing {
		vault.release()
		return nil
	}
	space := ptr.ServingSpaceID
	stamp := v.Stamp()
	if rebuild || vault.graph == nil || vault.space != space || vault.stamp != stamp {
		trash, err := v.Memories().ListByState(codec.StateSoftDeleted)
		if err != nil {
			return err
		}
		var history [][16]byte
		excluded := trash[:0]
		for _, key := range trash {
			if err := ctx.Err(); err != nil {
				return err
			}
			h, ok, err := v.Memories().GetHeader(key)
			if err != nil {
				return err
			}
			if ok && h.CarriesSupersessionSignature() {
				history = append(history, key)
			} else {
				excluded = append(excluded, key)
			}
		}
		prior := vault.stamp
		prior.Seq = stamp.Seq
		if !rebuild && vault.graph != nil && vault.space == space && prior == stamp && stamp.Seq >= vault.stamp.Seq && slices.Equal(excluded, vault.excluded) {
			changes, err := v.Vectors().ScanOrderedDeltas(space, vault.graph.sequence)
			if err != nil {
				return err
			}
			if len(changes) == 0 {
				vault.stamp = stamp
				if visit != nil {
					return visit(vault.graph, v)
				}
				return nil
			}
		}
		spec, ok, err := v.Vectors().GetSpaceSpec(space)
		if err != nil {
			return err
		}
		if !ok || spec.IsDimensionStub() {
			return v2.ErrNotFound
		}
		snap, err := vectorSnapshot(ctx, v, space, history)
		if err != nil {
			return err
		}
		params := Params{Space: [8]byte(stamp.VaultID[:8]), SpaceID: space, EfConstruction: r.efConstruction, Budget: r.budget}
		m, exists, err := v.LoadHNSWManifest(space)
		if err != nil {
			return err
		}
		vault.release()
		var g *GraphImage
		if !rebuild && exists && m.Sequence == snap.Sequence && int(m.Count) == len(snap.Vectors) && int(m.Dim) == int(spec.Dim) {
			g, err = loadV2(ctx, v, m, snap, params)
			if err != nil && !errors.Is(err, errInvalidGeneration) {
				return err
			}
			vault.loaded = g != nil
		}
		if g == nil {
			g, err = Build(ctx, snap, params)
			if err != nil {
				return err
			}
		}
		if rebuild {
			if err = r.saveV2(ctx, stamp, space, g, m.Generation+1); err != nil && !errors.Is(err, v2.ErrTooLarge) {
				g.Close()
				return err
			}
		}
		vault.graph = g
		vault.stamp = stamp
		vault.space = space
		vault.dim = int(spec.Dim)
		vault.excluded = excluded
	}
	if visit != nil {
		return visit(vault.graph, v)
	}
	return nil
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
		vec, ok, err := v.Vectors().GetVector(space, key)
		if err != nil {
			return snap, err
		}
		if !ok || vec.Origin == codec.VectorOriginLegacyUnattributed {
			continue
		}
		h, ok, err := v.Memories().GetHeader(key)
		if err != nil {
			return snap, err
		}
		if !ok || h.InputRev != vec.InputRev || h.State == codec.StateSoftDeleted && !h.CarriesSupersessionSignature() {
			continue
		}
		snap.Vectors[key] = vec.ToFloat32()
		snap.Sequence = max(snap.Sequence, vec.VectorSeq)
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
	flat := small(n, d) && !m.Legacy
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
	vault.mu.Lock()
	defer vault.mu.Unlock()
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
	if vault.graph == nil || vault.loaded {
		return nil
	}
	n := len(vault.graph.ids)
	return &RebuildStatus{State: "complete", Kind: "rebuild", Vectors: n, Done: n, Total: n}
}
