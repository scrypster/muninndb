package runtime_test

import (
	"testing"

	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClusterLocalGraphRebuild(t *testing.T) {
	ctx := t.Context()
	n, _, clock := cluster(t)
	a, b := n.nodes["a"], n.nodes["b"]
	require.NoError(t, a.Replication.Promote(ctx, 1))
	leader, follower := v2bridge.New(a, clock), v2bridge.New(b, clock)
	ws := leader.VaultPrefix("graph")
	follower.VaultPrefix("graph")
	space, err := leader.RegisterSpace(ctx, ws, codec.SpaceSpec{Provider: "local", Model: "primary", Dim: 2})
	require.NoError(t, err)
	require.NoError(t, leader.SetActiveSpacePtr(ctx, ws, codec.ActiveSpacePtr{Epoch: 1, HasServing: true, ServingSpaceID: space.SpaceID}, 0))
	_, err = leader.WriteEngram(ctx, ws, &storage.Engram{Concept: "first", Content: "first vector", Embedding: []float32{1, 0}, CallerVector: true})
	require.NoError(t, err)
	require.NoError(t, b.Replication.CatchUp(ctx, "a"))
	before, _ := a.Replication.Status()
	health, err := v2.PrepareSetProviderHealth(codec.ProviderHealth{BackendID: [32]byte{1}, Generation: 1, StatusCode: 429})
	require.NoError(t, err)
	_, err = b.Submit(ctx, grant(t, b, ""), health)
	require.NoError(t, err)
	_, err = follower.WriteEngram(ctx, ws, &storage.Engram{Concept: "denied", Content: "follower"})
	require.ErrorIs(t, err, storage.ErrNotLeader)
	for _, s := range []*v2bridge.Store{follower, leader} {
		idx := hnsw.NewV2Registry(s, hnsw.NewMemoryBudget(1<<20))
		assert.NoError(t, idx.RebuildVault(ws))
		idx.Close()
		v, err := s.Pin(ctx, ws)
		require.NoError(t, err)
		_, ok, err := v.LoadHNSWManifest(space.SpaceID)
		require.NoError(t, v.Close())
		assert.NoError(t, err)
		assert.True(t, ok)
	}
	batch, err := v2.PrepareBatch(health)
	require.NoError(t, err)
	require.False(t, v2.IsNodeLocal(batch))
	_, err = a.Submit(ctx, grant(t, a, ""), batch)
	assert.ErrorIs(t, err, v2.ErrInvalidRequest)
	after, _ := a.Replication.Status()
	require.Equal(t, before.Head.Seq, after.Head.Seq)
	_, err = leader.WriteEngram(ctx, ws, &storage.Engram{Concept: "second", Content: "still writable"})
	require.NoError(t, err)
}
