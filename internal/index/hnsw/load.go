package hnsw

import (
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
)

func (idx *Index) LoadFromPebble() error {
	repair, err := idx.load()
	if err != nil {
		return err
	}
	if repair {
		if err := idx.startRepair(); err != nil {
			return err
		}
		idx.waitRepair()
		if s := idx.RebuildStatus(); s.State == "failed" {
			return errors.New(s.Error)
		}
	}
	return nil
}

func (idx *Index) load() (repair bool, err error) {
	if idx.loadErrHook != nil {
		return false, idx.loadErrHook()
	}
	idx.persist = true
	snap := idx.db.NewSnapshot()
	defer snap.Close()
	lo := append([]byte{7}, idx.ws[:]...)
	it, err := snap.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: keys.PrefixUpperBound(lo)})
	if err != nil {
		return false, err
	}
	defer it.Close()
	obsolete := idx.db.NewBatch()
	defer obsolete.Close()
	n, d := 0, 0
	for it.First(); it.Valid(); it.Next() {
		key := it.Key()
		if len(key) != 26 {
			continue
		}
		if key[25] != 0xff {
			if err := obsolete.Delete(key, nil); err != nil {
				return false, err
			}
			if obsolete.Count() >= 1024 {
				if err := obsolete.Commit(pebble.NoSync); err != nil {
					return false, err
				}
				obsolete.Reset()
			}
			continue
		}
		raw, err := it.ValueAndErr()
		if err != nil {
			return false, err
		}
		if len(raw) == 0 || len(raw)%4 != 0 || len(raw)/4 > 65535 {
			return false, errors.New("hnsw: malformed stored vector")
		}
		if err := types.CheckDim(d, len(raw)/4); err != nil {
			return false, fmt.Errorf("hnsw: inconsistent stored vector dimensions: %w", err)
		}
		d = len(raw) / 4
		n++
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	if obsolete.Count() > 0 {
		if err := obsolete.Commit(pebble.NoSync); err != nil {
			return false, err
		}
	}
	idx.dim = d
	idx.count = n
	idx.sequence = uint64(n)
	hold, transient := idx.budget.tryReserve(flatBytes(n, d))
	if hold == nil {
		idx.diskOnly = true
		idx.deferred()
		return transient, nil
	}
	src := &GraphImage{dim: d, ids: make([][16]byte, 0, n), slots: make(map[[16]byte]uint32, n), slab: make([]float32, n*d)}
	for it.First(); it.Valid(); it.Next() {
		key := it.Key()
		if len(key) != 26 || key[25] != 0xff {
			continue
		}
		id := [16]byte(key[9:])
		slot := uint32(len(src.ids))
		src.ids = append(src.ids, id)
		src.slots[id] = slot
		raw, err := it.ValueAndErr()
		if err != nil {
			hold.release()
			return false, err
		}
		decodeInto(src.vector(slot), raw)
	}
	if err := it.Error(); err != nil {
		hold.release()
		return false, err
	}
	v := view{graph: src, hold: hold, sequence: idx.sequence}
	if idx.restoreGraph(snap, &v) > 0 {
		v.release()
		idx.diskOnly = true
		idx.deferred()
		return true, nil
	}
	idx.install(v)
	return idx.needsBuild(), nil
}

func (idx *Index) install(v view) {
	idx.hold.retire()
	idx.hold = v.hold
	idx.sequence = v.sequence
	idx.delta = v.delta
	idx.base.Store(v.graph)
}

func (idx *Index) restoreGraph(snap *pebble.Snapshot, v *view) (waitBytes int64) {
	src := v.graph
	n, d := len(src.ids), src.dim
	if n == 0 || small(n, d) && !idx.forceGraph && !idx.legacy {
		return 0
	}
	m := idx.manifest(snap)
	if m.Count == 0 || uint64(m.Count) > uint64(n) {
		return 0
	}
	v.sequence = max(v.sequence, m.Sequence+1)
	edgeCount := int(m.Count) * (M0 + 1)
	p := Params{Space: idx.ws}
	for _, id := range src.ids {
		edgeCount += int(levelFor(p, id)) * (M + 1)
	}
	size := loadGraphBytes(int(m.Count), n, d, edgeCount)
	staging, transient := idx.budget.tryReserveBuild(size)
	if staging == nil {
		if transient {
			return v.hold.bytes + size
		}
		return 0
	}
	defer idx.budget.finishBuild()
	idx.stage("restore")
	g, delta, err := idx.readGraph(snap, src, m, edgeCount)
	if err != nil || !staging.grow(g.bytes()+delta.bytes-staging.bytes) {
		staging.release()
		return 0
	}
	v.hold.release()
	v.hold = staging
	v.delta = delta
	v.graph = g
	return 0
}

func (idx *Index) scanDisk(ctx context.Context, reader pebble.Reader, dim int, offer func([16]byte, []float32)) error {
	lo := append([]byte{7}, idx.ws[:]...)
	it, err := reader.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: keys.PrefixUpperBound(lo)})
	if err != nil {
		return err
	}
	defer it.Close()
	v := make([]float32, dim)
	for it.First(); it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := it.Key()
		if len(key) != 26 || key[25] != 0xff {
			continue
		}
		id := [16]byte(key[9:])
		if idx.IsTombstoned(id) {
			continue
		}
		raw, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		if len(raw) != 4*dim {
			return errors.New("hnsw: inconsistent stored vector width")
		}
		decodeInto(v, raw)
		offer(id, v)
	}
	return it.Error()
}

func (idx *Index) reload(ctx context.Context) (retryDisk bool, waitBytes int64) {
	idx.mu.Lock()
	n, d, seq := idx.count, idx.dim, idx.sequence
	size := flatBytes(n, d)
	hold, transient := idx.budget.tryReserve(size)
	if hold == nil {
		idx.deferred()
		idx.mu.Unlock()
		return transient, size
	}
	idx.mu.Unlock()
	snap := idx.db.NewSnapshot()
	defer snap.Close()
	g := &GraphImage{sequence: seq, dim: d, ids: make([][16]byte, 0, n), slots: make(map[[16]byte]uint32, n), slab: make([]float32, n*d)}
	overflow := false
	err := idx.scanDisk(ctx, snap, d, func(id [16]byte, v []float32) {
		if len(g.ids) == n {
			overflow = true
			return
		}
		slot := uint32(len(g.ids))
		g.slots[id] = slot
		g.ids = append(g.ids, id)
		copy(g.vector(slot), v)
	})
	v := view{graph: g, hold: hold, sequence: seq}
	if err == nil && !overflow && len(g.ids) == n {
		waitBytes = idx.restoreGraph(snap, &v)
	}
	idx.writes.Lock()
	defer idx.writes.Unlock()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && seq != idx.sequence {
		v.release()
		return true, 0
	}
	if err == nil && (overflow || len(g.ids) != n) {
		err = errors.New("hnsw: vectors changed during reload")
	}
	if err != nil {
		v.release()
		idx.setRepairStatus(func(s *RebuildStatus) {
			s.State = "failed"
			if errors.Is(err, context.Canceled) {
				s.State = "cancelled"
			}
			s.Error = err.Error()
		})
		return false, 0
	}
	if waitBytes > 0 {
		v.release()
		idx.deferred()
		return true, waitBytes
	}
	idx.install(v)
	idx.diskOnly = false
	idx.setRepairStatus(func(s *RebuildStatus) {
		*s = RebuildStatus{State: "done", Kind: "full", Vectors: n, Done: n, Total: n}
	})
	return true, 0
}
