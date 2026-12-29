package v2test

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func New(t testing.TB) *storage.Store {
	t.Helper()
	return Open(t, storage.Options{FS: vfs.NewMem()})
}

func Open(t testing.TB, opts storage.Options) *storage.Store {
	t.Helper()
	if opts.Clock == nil {
		opts.Clock = policy.NewSystemClock()
	}
	opts.GroupCommitDelay = -1
	db, err := storage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

type Publisher struct {
	*storage.Store
	BeforePin    func() error
	BeforeSubmit func() error
	AfterCommit  func()
}

type beforeBatchKey struct{}

func BeforeBatch(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, beforeBatchKey{}, fn)
}

func (p Publisher) Submit(ctx context.Context, g policy.Grant, cmd storage.Prepared) (storage.Commit, error) {
	if _, ok := cmd.(*storage.PreparedBatch); ok {
		if fn, ok := ctx.Value(beforeBatchKey{}).(func()); ok {
			fn()
		}
	}
	if p.BeforeSubmit != nil {
		if err := p.BeforeSubmit(); err != nil {
			return storage.Commit{}, err
		}
	}
	commit, err := p.Store.Submit(ctx, g, cmd)
	if err == nil && p.AfterCommit != nil {
		p.AfterCommit()
	}
	return commit, err
}

func (p Publisher) Pin(ctx context.Context, g policy.Grant) (storage.View, error) {
	if p.BeforePin != nil {
		if err := p.BeforePin(); err != nil {
			return nil, err
		}
	}
	return p.Store.Pin(ctx, g)
}
