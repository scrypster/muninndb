package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/stretchr/testify/require"
)

func TestVaultEmbedDimOnDisk(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("embed-dim-on-disk")

	// No stored embeddings → 0.
	dim, err := store.VaultEmbedDimOnDisk(ws)
	if err != nil {
		t.Fatalf("VaultEmbedDimOnDisk (empty): %v", err)
	}
	if dim != 0 {
		t.Fatalf("empty vault dim = %d, want 0", dim)
	}

	id, err := store.WriteEngram(ctx, ws, &Engram{Concept: "c", Content: "c"})
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}
	vec := make([]float32, 384)
	for i := range vec {
		vec[i] = float32(i%7) + 0.5
	}
	if err := store.UpdateEmbedding(ctx, ws, id, vec); err != nil {
		t.Fatalf("UpdateEmbedding: %v", err)
	}

	// The quantized on-disk layout (8 param bytes + 1 byte/component) must
	// yield the original dimension.
	dim, err = store.VaultEmbedDimOnDisk(ws)
	if err != nil {
		t.Fatalf("VaultEmbedDimOnDisk: %v", err)
	}
	if dim != 384 {
		t.Fatalf("vault dim = %d, want 384", dim)
	}

	// Other vaults are unaffected.
	other, err := store.VaultEmbedDimOnDisk(store.VaultPrefix("some-other-vault"))
	if err != nil {
		t.Fatalf("VaultEmbedDimOnDisk (other): %v", err)
	}
	if other != 0 {
		t.Fatalf("other vault dim = %d, want 0", other)
	}
}

func TestFirstEmbeddingSetsDimensionPerVault(t *testing.T) {
	store := newTestStore(t)
	ctx := t.Context()
	a, b := store.VaultPrefix("red"), store.VaultPrefix("blue")
	first := &Engram{ID: NewULID(), Concept: "one", Content: "one", Embedding: []float32{1, 2}}
	id := NewULID()
	linked := func(size int, relation RelType) *Engram {
		return &Engram{
			ID: id, Concept: "two", Content: "two", Embedding: make([]float32, size),
			Associations: []Association{{TargetID: first.ID, Weight: 0.5, RelType: relation}},
		}
	}
	conflict := linked(3, RelContradicts)
	other := &Engram{Concept: "three", Content: "three", Embedding: []float32{1, 2, 3}}
	ids, errs := store.WriteEngramBatch(ctx, []EngramBatchItem{
		{a, first}, {a, conflict}, {b, other}, {a, linked(2, RelSupports)},
	})
	require.NoError(t, errs[0])
	require.ErrorAs(t, errs[1], new(*types.DimMismatchError))
	require.Zero(t, ids[1])
	require.NoError(t, errs[2])
	require.NoError(t, errs[3])
	require.Equal(t, id, ids[3])
	require.EqualValues(t, 2, store.GetVaultCount(ctx, a))
	require.EqualValues(t, 1, store.GetVaultCount(ctx, b))
	require.Error(t, store.UpdateEmbedding(ctx, a, first.ID, conflict.Embedding))
	vec, err := store.GetEmbedding(ctx, a, first.ID)
	require.NoError(t, err)
	require.Len(t, vec, 2)
}

func TestBatchRechecksDimensionAtCommit(t *testing.T) {
	store := newTestStore(t)
	ctx := t.Context()
	ws := store.VaultPrefix("ridge")
	batch := store.NewBatch()
	defer batch.Discard()
	queued := &Engram{Concept: "queued", Content: "queued", Embedding: []float32{1, 2}}
	require.NoError(t, batch.WriteEngram(ctx, ws, queued))
	_, err := store.WriteEngram(ctx, ws, &Engram{Concept: "first", Content: "first", Embedding: []float32{1, 2, 3}})
	require.NoError(t, err)
	require.ErrorAs(t, batch.Commit(), new(*types.DimMismatchError))
	require.ErrorIs(t, store.RequireEngram(ws, queued.ID), ErrNotFound)
	require.EqualValues(t, 1, store.GetVaultCount(ctx, ws))
}

func TestFailedDimensionReadKeepsVectorPending(t *testing.T) {
	open, failReads := countFaultDB(t)
	store := NewPebbleStore(open(), PebbleStoreConfig{})
	defer store.Close()
	ctx := t.Context()
	ws := store.VaultPrefix("cliff")
	first, err := store.WriteEngram(ctx, ws, &Engram{Concept: "seed", Content: "seed", Embedding: []float32{1, 2}})
	require.NoError(t, err)
	store.DrainProvenance()
	store.FlushCounters()
	require.NoError(t, store.db.Flush())
	id, err := store.WriteEngram(ctx, ws, &Engram{Concept: "next", Content: "next"})
	require.NoError(t, err)
	failReads.Store(true)
	err = store.UpdateEmbedding(ctx, ws, id, []float32{1, 2, 3})
	failReads.Store(false)
	require.ErrorIs(t, err, errorfs.ErrInjected)
	vec, err := store.GetEmbedding(ctx, ws, id)
	require.NoError(t, err)
	require.Empty(t, vec)
	require.NoError(t, store.UpdateEmbedding(ctx, ws, id, []float32{3, 4}))
	damaged := store.VaultPrefix("damaged")
	require.NoError(t, store.db.Set(keys.EmbeddingKey(damaged, first), []byte{1}, nil))
	_, err = store.VaultEmbedDimOnDisk(damaged)
	require.Error(t, err)
}

func TestConcurrentFirstEmbeddings(t *testing.T) {
	store := newTestStore(t)
	ws := store.VaultPrefix("grove")
	start := make(chan struct{})
	const writers = 32
	errs := make(chan error, writers)
	for i := range writers {
		go func() {
			<-start
			vec := make([]float32, 384*(1+i%2))
			vec[0] = 1
			_, err := store.WriteEngram(t.Context(), ws, &Engram{Concept: "tree", Content: "tree", Embedding: vec})
			errs <- err
		}()
	}
	close(start)
	var accepted int
	for range writers {
		if err := <-errs; err == nil {
			accepted++
		} else if _, ok := errors.AsType[*types.DimMismatchError](err); !ok {
			t.Errorf("unexpected write failure: %v", err)
		}
	}
	require.Equal(t, writers/2, accepted)
	dim, err := store.VaultEmbedDimOnDisk(ws)
	require.NoError(t, err)
	require.NoError(t, store.ScanEngrams(t.Context(), ws, func(eng *Engram) error {
		require.Len(t, eng.Embedding, dim)
		return nil
	}))
}

func TestEmbeddingUpdateRequiresReadableRecord(t *testing.T) {
	store := newTestStore(t)
	ctx := t.Context()
	ws := store.VaultPrefix("brook")
	id, err := store.WriteEngram(ctx, ws, &Engram{Concept: "seed", Content: "seed"})
	require.NoError(t, err)
	require.NoError(t, store.db.Set(keys.EngramKey(ws, id), []byte{1}, nil))
	require.Error(t, store.UpdateEmbedding(ctx, ws, id, []float32{1, 2}))
	vec, err := store.GetEmbedding(ctx, ws, id)
	require.NoError(t, err)
	require.Empty(t, vec)
}
