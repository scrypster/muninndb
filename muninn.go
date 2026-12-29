// Package muninn provides an embeddable API for MuninnDB.
//
// Open a database with [Open], write memories with [DB.Remember], recall them
// with [DB.Recall], read by ID with [DB.Read], and remove them with [DB.Forget].
// Call [DB.Close] when done to flush and release the exclusive Pebble lock.
//
// Example:
//
//	db, err := muninn.Open("./data")
//	if err != nil { ... }
//	defer db.Close()
//
//	id, err := db.Remember(ctx, "default", "Go tips", "Prefer table-driven tests.")
package muninn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/scrypster/muninndb/internal/cognitive"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/fts"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
)

// Options configures an embedded DB instance.
type Options struct {
	// Embedder enables semantic (vector) recall in addition to full-text search.
	// When nil, only full-text search is used.
	Embedder Embedder
}

// Embedder converts a single piece of text to a dense vector.
// Implement this interface to plug in any embedding model.
type Embedder interface {
	// Embed returns the embedding vector for the given text.
	Embed(ctx context.Context, text string) ([]float32, error)
	// Dims returns the dimensionality of the output vectors.
	Dims() int
}

// DB is an open MuninnDB instance. Use [Open] to create one.
// DB is safe for concurrent use from multiple goroutines.
type DB struct {
	eng      *engine.Engine
	embedder Embedder
	store    *v2bridge.Store
	session  *upgrade.Session
	hebbW    *cognitive.HebbianWorker
	transW   *cognitive.TransitionWorker
	cancel   context.CancelFunc
	workers  sync.WaitGroup // tracks contradW and confidW goroutines
}

// Open opens (or creates) a MuninnDB database at dataDir.
// Only one process may hold the lock at a time; a second Open on the same
// directory returns an error that wraps the underlying Pebble lock error.
//
// Optional functional options may be supplied to configure the instance:
//
//	db, err := muninn.Open("./data", func(o *muninn.Options) {
//	    o.Embedder = myEmbedder
//	})
func Open(dataDir string, opts ...func(*Options)) (*DB, error) {
	var o Options
	for _, fn := range opts {
		fn(&o)
	}

	if o.Embedder != nil {
		if _, err := spaces.VectorBytes(o.Embedder.Dims(), 1); err != nil {
			return nil, fmt.Errorf("muninndb: invalid embedding dimensions: %w", err)
		}
	}
	session, err := upgrade.EnsureV2(dataDir, upgrade.Options{Target: upgrade.NewTarget()})
	if err != nil {
		if isLockError(err) {
			return nil, fmt.Errorf("muninndb: %q is held by another process (daemon running?): %w", dataDir, err)
		}
		return nil, fmt.Errorf("muninndb: upgrade %q: %w", dataDir, err)
	}
	clock := policy.NewSystemClock()
	optsV2, err := session.StorageOptions(clock)
	if err != nil {
		return nil, errors.Join(err, session.Close())
	}
	budget := hnswpkg.NewMemoryBudget(0)
	rt, err := runtime.Open(context.Background(), runtime.Config{Storage: optsV2, GraphBudget: budget})
	if err != nil {
		return nil, errors.Join(err, session.Close())
	}
	store := v2bridge.New(rt, clock)
	ftsIndex := fts.NewV2Index(store)
	hnswReg := hnswpkg.NewV2Registry(store, budget)
	var actEmbedder activation.Embedder
	if o.Embedder != nil {
		actEmbedder = &embedderAdapter{pub: o.Embedder}
	} else {
		actEmbedder = activation.NewNoopEmbedder()
	}

	actEngine := activation.New(store, activation.NewFTSAdapter(ftsIndex), activation.NewHNSWAdapter(hnswReg), actEmbedder)

	ctx, cancel := context.WithCancel(context.Background())

	hebbW := cognitive.NewHebbianWorker(cognitive.NewHebbianStoreAdapter(store))
	contradW := cognitive.NewContradictWorker(cognitive.NewContradictStoreAdapter(store))
	confidW := cognitive.NewConfidenceWorker(cognitive.NewConfidenceStoreAdapter(store))
	transW := cognitive.NewTransitionWorker(ctx)
	actEngine.SetTransitionStore(store.TransitionCache())

	eng := engine.NewEngine(engine.EngineConfig{
		Store:            store,
		FTSIndex:         ftsIndex,
		ActivationEngine: actEngine,
		HebbianWorker:    hebbW,
		ContradictWorker: contradW.Worker,
		ConfidenceWorker: confidW.Worker,
		Embedder:         actEmbedder,
		HNSWRegistry:     hnswReg,
	})
	eng.SetTransitionWorker(transW)

	db := &DB{
		eng:      eng,
		store:    store,
		session:  session,
		embedder: o.Embedder,
		hebbW:    hebbW,
		transW:   transW,
		cancel:   cancel,
	}

	db.workers.Add(2)
	go func() { defer db.workers.Done(); contradW.Worker.Run(ctx) }() //nolint:errcheck
	go func() { defer db.workers.Done(); confidW.Worker.Run(ctx) }()  //nolint:errcheck

	return db, nil
}

// Close flushes all pending writes and releases the exclusive database lock.
// After Close returns, the DB must not be used.
func (db *DB) Close() error {
	db.cancel()       // signals contradW and confidW goroutines to stop
	db.workers.Wait() // wait for contradW and confidW to flush and exit
	db.eng.Stop()     // coherence flush, novelty/FTS drain, job drain
	db.hebbW.Stop()   // AFTER eng.Stop — flushes buffered Hebbian writes
	db.transW.Stop()
	return errors.Join(db.store.Close(), db.session.Close())
}

// isLockError reports whether err indicates that the Pebble database is already
// held by another process.
func isLockError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "lock") || strings.Contains(msg, "LOCK") ||
		strings.Contains(msg, "already in use") ||
		strings.Contains(msg, "resource temporarily unavailable") // Linux EAGAIN
}

// embedderAdapter adapts the public muninn.Embedder to activation.Embedder.
type embedderAdapter struct {
	pub Embedder
}

func (a *embedderAdapter) Embed(ctx context.Context, texts []string) ([]float32, error) {
	dims := a.pub.Dims()
	out := make([]float32, 0, len(texts)*dims)
	for _, t := range texts {
		vec, err := a.pub.Embed(ctx, t)
		if err != nil {
			return nil, err
		}
		out = append(out, vec...)
	}
	return out, nil
}

func (a *embedderAdapter) Tokenize(text string) []string {
	return strings.Fields(text)
}
