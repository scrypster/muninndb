package releasegate

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

func vectorID(n int) (id [16]byte) {
	binary.BigEndian.PutUint64(id[8:], uint64(n+1))
	return id
}

func vectors(n, dim int) hnsw.VectorSnapshot {
	r := rand.New(rand.NewPCG(1, 42))
	data := hnsw.VectorSnapshot{Sequence: uint64(n), Vectors: make(map[[16]byte][]float32, n)}
	for i := range n {
		v := make([]float32, dim)
		for j := range v {
			v[j] = r.Float32()*2 - 1
		}
		data.Vectors[vectorID(i)] = v
	}
	return data
}

func newIndex(t testing.TB, data hnsw.VectorSnapshot) (*hnsw.Registry, *v2bridge.Store, [8]byte) {
	t.Helper()
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	reg := hnsw.NewV2Registry(store, nil)
	t.Cleanup(reg.Close)
	ws := store.VaultPrefix("graph")
	for i := range len(data.Vectors) {
		id := vectorID(i)
		_, err := store.WriteEngram(t.Context(), ws, &storage.Engram{ID: id, Concept: fmt.Sprint(i), Content: "graph", Embedding: data.Vectors[id]})
		require.NoError(t, err)
	}
	return reg, store, ws
}

func graphGeneration(t *testing.T) {
	ctx := t.Context()

	data := vectors(1024, 16)
	reg, store, ws := newIndex(t, data)
	query := slices.Clone(data.Vectors[vectorID(0)])
	nearest, _, stats, err := reg.SearchLive(ctx, ws, query, 10, nil, 0)
	require.NoError(t, err)
	require.True(t, stats.ExactScan)
	require.Equal(t, 1024, stats.Distances)
	require.Len(t, nearest, 10)
	require.Equal(t, vectorID(0), nearest[0].ID)
	negative := slices.Clone(query)
	for i := range negative {
		negative[i] = -negative[i]
	}
	extra := vectorID(1024)
	_, err = store.WriteEngram(ctx, ws, &storage.Engram{ID: extra, Concept: "extra", Content: "graph", Embedding: negative})
	require.NoError(t, err)
	require.NoError(t, reg.RebuildVault(ws))
	reg.WaitRepairs()
	status := reg.RebuildStatus(ws)
	require.NotNil(t, status)
	require.Equal(t, "complete", status.State)
	require.Equal(t, 1025, status.Done)
	pinned := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	var frozen []hnsw.ScoredID
	var frozenStats hnsw.LiveSearchStats
	var searchErr error
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		frozen, _, frozenStats, searchErr = reg.SearchLive(waitCtx, ws, query, 10, func([16]byte) bool {
			once.Do(func() {
				close(pinned)
				select {
				case <-resume:
				case <-waitCtx.Done():
				}
			})
			return false
		}, 0)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-pinned:
	case <-done:
		t.Fatalf("graph search did not consult the retirement filter: %v", searchErr)
	case <-waitCtx.Done():
		t.Fatal(waitCtx.Err())
	}
	require.NoError(t, reg.Insert(waitCtx, ws, vectorID(0), negative))
	require.NoError(t, reg.Insert(waitCtx, ws, extra, query))
	close(resume)
	<-done
	require.NoError(t, waitCtx.Err())
	require.NoError(t, searchErr)
	require.False(t, frozenStats.ExactScan)
	require.Len(t, frozen, 10)
	for i := range nearest {
		require.Equal(t, nearest[i].ID, frozen[i].ID)
	}
	merged, _, stats, err := reg.SearchLive(ctx, ws, query, 10, nil, 0)
	require.NoError(t, err)
	require.False(t, stats.ExactScan)
	require.Len(t, merged, 10)
	require.Equal(t, extra, merged[0].ID)
	for _, hit := range merged {
		require.NotEqual(t, vectorID(0), hit.ID)
	}
}
