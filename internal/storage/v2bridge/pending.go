package v2bridge

import (
	"context"
	"errors"
	"slices"

	"github.com/scrypster/muninndb/internal/storage"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) CountEmbeddedInVault(ctx context.Context, ws [8]byte, flag uint16) (int64, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return 0, emptyVaultError(err)
	}
	defer v.Close()
	keys, err := allIDs(v)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		d, err := readDigest(v, k)
		if err != nil {
			return 0, err
		}
		if d.flags&flag != 0 {
			n++
		}
	}
	return n, nil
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
	e, err := s.GetEngram(ctx, ws, k)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if e.State == storage.StateSoftDeleted || e.State == storage.StateArchived || exclude&storage.DigestEnrichFlag != 0 && !storage.EnrichmentTargetLive(e, s.now()) {
		return nil, nil
	}
	d, err := s.digest(ctx, ws, k)
	if err != nil {
		return nil, err
	}
	if d.flags&exclude&^enrichFailedFlag != 0 || d.failed&exclude&embedFlag != 0 {
		return nil, nil
	}
	if exclude&storage.DigestEnrichFlag != 0 && d.failed != 0 {
		remaining := storage.MissingEnrichmentStagesForScan(e, d.flags)
		if d.failed&entityFlag != 0 {
			d.failed |= relationFlag
		}
		if remaining&^d.failed == 0 {
			return nil, nil
		}
	}
	return e, nil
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
		snapshot, release, err := s.ReadSnapshot(ctx, ws)
		if err != nil {
			return work, err
		}
		err = s.ScanEngrams(snapshot, ws, func(e *storage.Engram) error {
			row, err := s.pending(snapshot, ws, e.ID, exclude)
			if err != nil || row == nil {
				return err
			}
			n := len(work.Ranges)
			if n == 0 || work.Ranges[n-1].Workspace != ws || len(work.Ranges[n-1].IDs) == limit {
				work.Ranges = append(work.Ranges, storage.PendingRange{Workspace: ws, Exclude: exclude})
			}
			r := &work.Ranges[len(work.Ranges)-1]
			r.IDs = append(r.IDs, e.ID)
			work.Total++
			return nil
		})
		release.Close()
		if err != nil {
			return work, err
		}
	}
	return work, nil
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
