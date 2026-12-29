package v2bridge

import (
	"context"
	"slices"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) CountEmbeddedInVault(ctx context.Context, ws [8]byte, flag uint16) (int64, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return 0, emptyVaultError(err)
	}
	defer v.Close()
	var n int64
	err = v.Memories().ScanDigests(nil, func(_ *codec.HeaderV2, stages []v2.DigestStage) error {
		if stageDigest(stages).flags&flag != 0 {
			n++
		}
		return ctx.Err()
	})
	return n, err
}

func (s *Store) CountWithFlag(ctx context.Context, flag uint16) (int64, error) {
	names, err := s.list(ctx)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, name := range names {
		count, err := s.CountEmbeddedInVault(ctx, s.VaultPrefix(name), flag)
		if err != nil {
			return 0, err
		}
		n += count
	}
	return n, nil
}

func (s *Store) pending(ctx context.Context, ws [8]byte, k id, exclude uint16) (*storage.Engram, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	e, err := readEngram(v, k)
	if err != nil || e == nil {
		return nil, err
	}
	d, err := readDigest(v, k)
	if err != nil || !s.isPending(e, d, exclude) {
		return nil, err
	}
	return e, nil
}

func (s *Store) isPending(e *storage.Engram, d digest, exclude uint16) bool {
	if e.State == storage.StateSoftDeleted || e.State == storage.StateArchived || exclude&storage.DigestEnrichFlag != 0 && !storage.EnrichmentTargetLive(e, s.now()) {
		return false
	}
	if d.flags&exclude&^enrichFailedFlag != 0 || d.failed&exclude&embedFlag != 0 {
		return false
	}
	if exclude&storage.DigestEnrichFlag != 0 && d.failed != 0 {
		remaining := storage.MissingEnrichmentStagesForScan(e, d.flags)
		if d.failed&entityFlag != 0 {
			d.failed |= relationFlag
		}
		if remaining&^d.failed == 0 {
			return false
		}
	}
	return true
}

func (s *Store) PendingEngrams(ctx context.Context, exclude uint16, limit int) (storage.PendingWork, error) {
	var work storage.PendingWork
	if limit < 1 {
		return work, v2.ErrInvalidRequest
	}
	names, err := s.list(ctx)
	if err != nil {
		return work, err
	}
	for _, name := range names {
		ws := s.VaultPrefix(name)
		keys, err := s.pendingIDs(ctx, ws, exclude)
		if err != nil {
			return work, err
		}
		for _, key := range keys {
			n := len(work.Ranges)
			if n == 0 || work.Ranges[n-1].Workspace != ws || len(work.Ranges[n-1].IDs) == limit {
				work.Ranges = append(work.Ranges, storage.PendingRange{Workspace: ws, Exclude: exclude})
			}
			r := &work.Ranges[len(work.Ranges)-1]
			r.IDs = append(r.IDs, key)
			work.Total++
		}
	}
	return work, nil
}

func (s *Store) pendingIDs(ctx context.Context, ws [8]byte, exclude uint16) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	pending := make(map[id]bool)
	err = v.Memories().ScanDigests(nil, func(h *codec.HeaderV2, stages []v2.DigestStage) error {
		if s.isPending(record(h, ""), stageDigest(stages), exclude) {
			pending[h.ID] = true
		}
		return ctx.Err()
	})
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	keys, err := ids(v.ListByCreatedDesc(0, [16]byte{}))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(keys, func(k id) bool { return !pending[k] }), nil
}

type pendingIterator struct {
	ctx     context.Context
	store   *Store
	span    storage.PendingRange
	current *storage.Engram
	err     error
}

func (s *Store) OpenPending(ctx context.Context, r storage.PendingRange) storage.PendingIterator {
	return &pendingIterator{ctx: ctx, store: s, span: r}
}

func (it *pendingIterator) Next() bool {
	for len(it.span.IDs) > 0 && it.err == nil {
		key := it.span.IDs[0]
		it.span.IDs = it.span.IDs[1:]
		it.current, it.err = it.store.pending(it.ctx, it.span.Workspace, key, it.span.Exclude)
		if it.current != nil {
			return true
		}
	}
	return false
}

func (it *pendingIterator) CurrentWS() [8]byte      { return it.span.Workspace }
func (it *pendingIterator) Engram() *storage.Engram { return it.current }
func (it *pendingIterator) Close() error            { return it.err }
func (it *pendingIterator) SplitRemainder() []storage.PendingRange {
	var out []storage.PendingRange
	for chunk := range slices.Chunk(it.span.IDs, max(1, (len(it.span.IDs)+1)/2)) {
		part := it.span
		part.IDs = chunk
		out = append(out, part)
	}
	return out
}
