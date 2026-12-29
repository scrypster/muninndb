package hnsw

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestV2ReloadDisconnectedGraph(t *testing.T) {
	b := newVectorBackend(t)
	b.startServing()
	ws := [8]byte{1}
	query := []float32{1, 0}
	want := b.insert(1, query)
	for i := 2; i <= 60; i++ {
		b.insert(i, []float32{1, float32(i)})
	}
	budget := NewMemoryBudget(0)
	writer := NewV2Registry(b, budget)
	writer.ForceGraphForTest(t, ws, 0)
	vault, err := writer.vault(ws)
	require.NoError(t, err)
	base := vault.current
	check := func(loaded bool) {
		t.Helper()
		reader := NewV2Registry(b, budget)
		defer reader.Close()
		reader.forceGraph = true
		hits, _, _, err := reader.SearchLive(t.Context(), ws, query, 5, nil, 0)
		require.NoError(t, err)
		require.Len(t, hits, 5)
		require.Equal(t, want, hits[0].ID)
		v, err := reader.vault(ws)
		require.NoError(t, err)
		require.Equal(t, loaded, v.current.loaded)
		out, in := v.current.graph.disconnected()
		require.Zero(t, out+in)
	}
	check(true)
	g := base.graph
	g.layer(g.entry, 0)[0] = 0
	require.ErrorIs(t, g.validateLayers(false), errInvalidGeneration)
	require.NoError(t, writer.saveV2(t.Context(), base.stamp, b.space, g, 2))
	check(false)
	writer.Close()
	require.Zero(t, budget.ResidentBytes())
}
