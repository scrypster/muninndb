package runtime

import (
	"cmp"
	"context"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/rankorder"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type imageKey struct {
	scope prefix.Scope
	space [32]byte
}

type generation struct {
	graph    *hnsw.GraphImage
	refs     atomic.Int64
	seq      uint64
	revision map[[16]byte]uint64
}

type HNSWBridge struct {
	runtime       *Runtime
	budget        *hnsw.MemoryBudget
	mu            sync.Mutex
	images        map[imageKey]*generation
	invalidations uint64
}

func (g *generation) release() {
	if g.refs.Add(-1) == 0 {
		g.graph.Close()
	}
}

func (b *HNSWBridge) invalidate(scope *prefix.Scope) {
	var removed []*generation
	b.mu.Lock()
	b.invalidations++
	for key, gen := range b.images {
		if scope == nil || key.scope == *scope {
			removed = append(removed, gen)
			delete(b.images, key)
		}
	}
	b.mu.Unlock()
	for _, gen := range removed {
		gen.release()
	}
}

func memoryIDs(ctx context.Context, v storage.View, includeTrash bool) ([][16]byte, error) {
	var ids [][16]byte
	for state := codec.StatePlanning; state <= codec.StateArchived; state++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := v.Memories().ListByState(state)
		if err != nil {
			return nil, err
		}
		ids = append(ids, batch...)
	}
	retired, err := v.Memories().ListByState(codec.StateSoftDeleted)
	if err != nil {
		return nil, err
	}
	if includeTrash {
		return append(ids, retired...), nil
	}
	for _, id := range retired {
		h, ok, err := v.Memories().GetHeader(id)
		if err != nil {
			return nil, err
		}
		if ok && h.CarriesSupersessionSignature() {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func currentVector(v storage.View, space [32]byte, id [16]byte, includeTrash bool) (codec.Vector, bool, error) {
	vec, ok, err := v.Vectors().GetVector(space, id)
	if err != nil || !ok || vec.Origin == codec.VectorOriginLegacyUnattributed {
		return codec.Vector{}, false, err
	}
	h, ok, err := v.Memories().GetHeader(id)
	return vec, ok && (includeTrash || h.State != codec.StateSoftDeleted || h.CarriesSupersessionSignature()) && vec.InputRev == h.InputRev, err
}

func (b *HNSWBridge) Rebuild(ctx context.Context, g policy.Grant, space [32]byte) error {
	r := b.runtime
	ticket, err := r.admit()
	if err != nil {
		return err
	}
	defer r.tracker.Complete(ticket)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.background, cancel)()
	b.mu.Lock()
	version := b.invalidations
	b.mu.Unlock()
	v, err := r.store.Pin(ctx, g)
	if err != nil {
		return err
	}
	defer v.Close()
	if _, found, err := v.Vectors().GetSpaceSpec(space); err != nil {
		return err
	} else if !found {
		return storage.ErrNotFound
	}
	deltas, err := v.Vectors().ListChangedDeltas(space)
	if err != nil {
		return err
	}
	snap := hnsw.VectorSnapshot{Vectors: make(map[[16]byte][]float32)}
	for _, d := range deltas {
		snap.Sequence = max(snap.Sequence, d.VectorSeq)
	}
	ids, err := memoryIDs(ctx, v, true)
	if err != nil {
		return err
	}
	next := &generation{seq: v.Stamp().Seq, revision: make(map[[16]byte]uint64)}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		vec, ok, err := currentVector(v, space, id, true)
		if err != nil {
			return err
		}
		if ok {
			snap.Vectors[id] = vec.ToFloat32()
			next.revision[id] = vec.InputRev
			snap.Sequence = max(snap.Sequence, vec.VectorSeq)
		}
	}
	key := imageKey{scopeOf(g), space}
	next.graph, err = hnsw.Build(ctx, snap, hnsw.Params{Space: [8]byte(key.scope.VaultID[:8]), SpaceID: space, Budget: b.budget})
	if err != nil {
		return err
	}
	next.refs.Store(1)
	b.mu.Lock()
	if b.invalidations != version {
		b.mu.Unlock()
		next.release()
		return storage.ErrConflict
	}
	old := b.images[key]
	if old == nil || old.seq <= next.seq {
		b.images[key] = next
	} else {
		old = next
	}
	b.mu.Unlock()
	if old != nil {
		old.release()
	}
	return nil
}

type SearchResult struct {
	Live, Shadows []storage.ScoredID
	Stats         hnsw.LiveSearchStats
	Overlay       int
}

func (b *HNSWBridge) Search(ctx context.Context, g policy.Grant, space [32]byte, q []float32, k, shadows int) (SearchResult, error) {
	var result SearchResult
	t, err := b.runtime.admit()
	if err != nil {
		return result, err
	}
	defer b.runtime.tracker.Complete(t)
	if k <= 0 || shadows < 0 {
		return result, storage.ErrInvalidRequest
	}
	v, err := b.runtime.store.Pin(ctx, g)
	if err != nil {
		return result, err
	}
	defer v.Close()
	spec, found, err := v.Vectors().GetSpaceSpec(space)
	if err != nil {
		return result, err
	}
	if !found || spec.IsDimensionStub() {
		return result, storage.ErrNotFound
	}
	if err := spaces.ValidateVector(int(spec.Dim), q); err != nil {
		return result, err
	}
	b.mu.Lock()
	gen := b.images[imageKey{scopeOf(g), space}]
	if gen != nil {
		gen.refs.Add(1)
		defer gen.release()
	}
	b.mu.Unlock()
	changed := make(map[[16]byte]bool)
	if gen == nil || gen.seq > v.Stamp().Seq {
		ids, err := memoryIDs(ctx, v, false)
		if err != nil {
			return result, err
		}
		for _, id := range ids {
			changed[id] = true
		}
		result.Stats.ExactScan = true
	} else {
		deltas, err := v.Vectors().ScanOrderedDeltas(space, gen.graph.BaseSequence())
		if err != nil {
			return result, err
		}
		for _, d := range deltas {
			changed[d.ID] = true
		}
		var readErr error
		omitted := make(map[[16]byte]bool)
		retired := func(id [16]byte) bool {
			if changed[id] || omitted[id] || readErr != nil {
				return true
			}
			var h *codec.HeaderV2
			var ok bool
			h, ok, readErr = v.Memories().GetHeader(id)
			if readErr != nil || !ok || h.InputRev != gen.revision[id] || h.State == codec.StateSoftDeleted && !h.CarriesSupersessionSignature() {
				omitted[id] = true
				return true
			}
			var retired bool
			retired, readErr = v.Memories().IsRetired(id)
			return retired
		}
		budget := shadows
		for {
			live, shadow, stats, err := gen.graph.SearchLive(ctx, q, k, 0, retired, budget)
			if readErr != nil {
				return result, readErr
			}
			if err != nil {
				return result, err
			}
			kept := slices.DeleteFunc(shadow, func(hit hnsw.ScoredID) bool {
				return changed[hit.ID] || omitted[hit.ID]
			})
			if budget == shadows && len(kept) < shadows && stats.RetiredSeen > budget {
				budget = min(stats.RetiredSeen, shadows+len(changed)+len(omitted))
				continue
			}
			result.Stats = stats
			for _, hit := range live {
				result.Live = append(result.Live, storage.ScoredID(hit))
			}
			for _, hit := range kept {
				result.Shadows = append(result.Shadows, storage.ScoredID(hit))
			}
			break
		}
		result.Overlay = len(changed)
	}
	for id := range changed {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		vec, ok, err := currentVector(v, space, id, false)
		if err != nil {
			return result, err
		}
		if !ok {
			continue
		}
		retired, err := v.Memories().IsRetired(id)
		if err != nil {
			return result, err
		}
		values := vec.ToFloat32()
		if len(values) != len(q) {
			return result, storage.ErrDimensionMismatch
		}
		var dot, qq, vv float64
		for i, x := range q {
			a, c := float64(x), float64(values[i])
			dot += a * c
			qq += a * a
			vv += c * c
		}
		if vv == 0 {
			continue
		}
		hit := storage.ScoredID{ID: id, Score: dot / math.Sqrt(qq*vv)}
		result.Stats.Distances++
		if retired {
			result.Shadows = append(result.Shadows, hit)
		} else {
			result.Live = append(result.Live, hit)
		}
	}
	result.Live = best(result.Live, k)
	result.Shadows = best(result.Shadows, shadows)
	return result, nil
}

func best(hits []storage.ScoredID, k int) []storage.ScoredID {
	slices.SortFunc(hits, func(a, b storage.ScoredID) int {
		if d := cmp.Compare(b.Score, a.Score); d != 0 {
			return d
		}
		if a.ID == b.ID {
			return 0
		}
		if rankorder.Before(a.ID, b.ID) {
			return -1
		}
		return 1
	})
	return hits[:min(k, len(hits))]
}
