package cognitive

import (
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

func TestTransitionWorker(t *testing.T) {
	ctx := t.Context()
	db := v2test.New(t)
	store := v2bridge.New(db, policy.NewSystemClock())
	defer store.Close()
	cache := store.TransitionCache()
	tw := NewTransitionWorker(ctx)
	defer tw.Stop()
	ws := store.VaultPrefix("first")
	other := store.VaultPrefix("second")
	a, b, c := storage.ULID{1}, storage.ULID{2}, storage.ULID{3}
	event := TransitionEvent{Recorder: cache.Recorder(ws), Previous: []storage.ULID{a, b}, Current: []storage.ULID{b, c}}
	for range 50 {
		require.True(t, tw.Submit(event))
	}
	event.Recorder = cache.Recorder(other)
	require.True(t, tw.Submit(event))
	tw.Stop()
	require.NoError(t, cache.Flush(ctx))
	for vault, n := range map[[8]byte]uint32{ws: 50, other: 1} {
		fromA, err := store.GetTopTransitions(ctx, vault, a, 3)
		require.NoError(t, err)
		require.ElementsMatch(t, []storage.TransitionTarget{{ID: b, Count: n}, {ID: c, Count: n}}, fromA)
		fromB, err := store.GetTopTransitions(ctx, vault, b, 3)
		require.NoError(t, err)
		require.Equal(t, []storage.TransitionTarget{{ID: c, Count: n}}, fromB)
	}
}
