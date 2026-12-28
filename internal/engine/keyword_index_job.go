package engine

import (
	"context"

	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
)

func (e *Engine) prepareKeywordIndex(ws [8]byte, eng *storage.Engram) *fts.IndexJob {
	eng.EnsureID()
	return e.ftsWorker.Prepare(ws, eng.ID, fts.Document{
		Concept: eng.Concept, CreatedBy: eng.CreatedBy, Content: eng.Content, Tags: eng.Tags,
	})
}

func (e *Engine) commitAndIndex(ws [8]byte, commit func() error, engrams ...*storage.Engram) error {
	if e.ftsWorker == nil {
		return commit()
	}
	jobs := make([]*fts.IndexJob, len(engrams))
	committed := false
	defer func() {
		for _, job := range jobs {
			job.Finish(committed)
		}
	}()
	for i, eng := range engrams {
		jobs[i] = e.prepareKeywordIndex(ws, eng)
	}
	err := commit()
	committed = err == nil
	return err
}

func (e *Engine) commitWriteBatch(ctx context.Context, items []storage.EngramBatchItem) (ids []storage.ULID, errs []error) {
	if e.ftsWorker == nil {
		return e.store.WriteEngramBatch(ctx, items)
	}
	jobs := make([]*fts.IndexJob, len(items))
	defer func() {
		for i, job := range jobs {
			job.Finish(i < len(errs) && errs[i] == nil)
		}
	}()
	for i, item := range items {
		jobs[i] = e.prepareKeywordIndex(item.WSPrefix, item.Engram)
	}
	return e.store.WriteEngramBatch(ctx, items)
}
