package fts

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const (
	workerBufSize    = 32768
	workerBatchSize  = 64
	workerBatchBytes = 64 << 10
)

type IndexJob struct {
	worker *Worker
	key    documentKey
	doc    Document
}

type indexer interface {
	indexDocuments(jobs []*IndexJob) error
}

type documentKey struct {
	ws [8]byte
	id [16]byte
}

type jobCount struct {
	n    int
	idle chan struct{}
}

type pendingJobs[K comparable] map[K]jobCount

func (p pendingJobs[K]) add(key K) {
	jobs := p[key]
	jobs.n++
	p[key] = jobs
}

func (p pendingJobs[K]) finish(key K) {
	jobs := p[key]
	jobs.n--
	if jobs.n > 0 {
		p[key] = jobs
		return
	}
	delete(p, key)
	if jobs.idle != nil {
		close(jobs.idle)
	}
}

func (p pendingJobs[K]) watch(key K) <-chan struct{} {
	jobs, found := p[key]
	if found && jobs.idle == nil {
		jobs.idle = make(chan struct{})
		p[key] = jobs
	}
	return jobs.idle
}

type indexWrites struct {
	mu        sync.Mutex
	documents pendingJobs[documentKey]
	vaults    pendingJobs[[8]byte]
	idle      chan struct{}
}

func (p *indexWrites) waitForDocument(ws [8]byte, id [16]byte) {
	p.mu.Lock()
	idle := p.documents.watch(documentKey{ws, id})
	p.mu.Unlock()
	if idle != nil {
		<-idle
	}
}

type Worker struct {
	idx       indexer
	writes    *indexWrites
	input     chan *IndexJob
	wg        sync.WaitGroup
	preparing sync.WaitGroup
	stop      sync.Once
	stopped   bool
	dropped   atomic.Int64
}

func NewWorker(idx *Index) *Worker {
	return newWorkerWithIndex(idx, &idx.writes)
}

func newWorkerWithIndex(idx indexer, writes *indexWrites) *Worker {
	writes.mu.Lock()
	if writes.documents == nil {
		writes.documents = make(pendingJobs[documentKey])
		writes.vaults = make(pendingJobs[[8]byte])
	}
	writes.mu.Unlock()
	w := &Worker{idx: idx, writes: writes, input: make(chan *IndexJob, workerBufSize)}
	for range 2 {
		w.wg.Go(w.run)
	}
	return w
}

func (w *Worker) Prepare(ws [8]byte, id [16]byte, doc Document) *IndexJob {
	p := w.writes
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.stopped {
		return nil
	}
	key := documentKey{ws, id}
	p.documents.add(key)
	p.vaults.add(ws)
	w.preparing.Add(1)
	return &IndexJob{worker: w, key: key, doc: doc}
}

func (j *IndexJob) Finish(committed bool) bool {
	if j == nil {
		return false
	}
	w := j.worker
	defer w.preparing.Done()
	if !committed {
		w.writes.finish(j.key)
		return false
	}
	select {
	case w.input <- j:
		return true
	default:
		w.writes.finish(j.key)
		n := w.dropped.Add(1)
		if n&(n-1) == 0 {
			slog.Warn("fts: worker queue full, index jobs dropped", "total_dropped", n)
		}
		return false
	}
}

func (p *indexWrites) finish(key documentKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.documents.finish(key)
	p.vaults.finish(key.ws)
	if len(p.documents) == 0 && p.idle != nil {
		close(p.idle)
		p.idle = nil
	}
}

func (w *Worker) run() {
	jobs := make([]*IndexJob, 0, workerBatchSize)
	for first := range w.input {
		jobs = append(jobs[:0], first)
		for len(jobs) < cap(jobs) {
			job := w.takeReady()
			if job == nil {
				break
			}
			jobs = append(jobs, job)
		}
		for pending := jobs; len(pending) > 0; {
			n := batchSize(pending)
			w.index(pending[:n])
			pending = pending[n:]
		}
		clear(jobs)
	}
}

func (w *Worker) takeReady() *IndexJob {
	select {
	case job := <-w.input:
		return job
	default:
		return nil
	}
}

func batchSize(jobs []*IndexJob) int {
	ws := jobs[0].key.ws
	size := jobs[0].doc.textBytes()
	for i := 1; i < len(jobs); i++ {
		if jobs[i].key.ws != ws {
			return i
		}
		size += jobs[i].doc.textBytes()
		if size > workerBatchBytes {
			return i
		}
	}
	return len(jobs)
}

func (doc Document) textBytes() int {
	size := len(doc.Concept) + len(doc.CreatedBy) + len(doc.Content)
	for _, tag := range doc.Tags {
		size += len(tag)
	}
	return size
}

func (w *Worker) index(jobs []*IndexJob) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("fts: indexing failed", "first_id", jobs[0].key.id, "count", len(jobs), "panic", r)
		}
		for _, job := range jobs {
			w.writes.finish(job.key)
		}
	}()
	if err := w.idx.indexDocuments(jobs); err != nil {
		slog.Warn("fts: indexing failed", "first_id", jobs[0].key.id, "count", len(jobs), "err", err)
	}
}

func (w *Worker) Stop() {
	w.stop.Do(func() {
		w.writes.mu.Lock()
		w.stopped = true
		w.writes.mu.Unlock()
		w.preparing.Wait()
		close(w.input)
		w.wg.Wait()
	})
}

func (w *Worker) Dropped() int64 {
	return w.dropped.Load()
}

func (w *Worker) FlushVault(ctx context.Context, ws [8]byte) error {
	p := w.writes
	p.mu.Lock()
	idle := p.vaults.watch(ws)
	p.mu.Unlock()
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

func (w *Worker) Flush(timeout time.Duration) error {
	p := w.writes
	p.mu.Lock()
	if len(p.documents) == 0 {
		p.mu.Unlock()
		return nil
	}
	if p.idle == nil {
		p.idle = make(chan struct{})
	}
	idle := p.idle
	p.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("fts: flush timed out after %s", timeout)
	}
}
