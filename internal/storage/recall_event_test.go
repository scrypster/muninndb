package storage

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRecallEvent_Prune verifies time-based pruning via the ULID timestamp
// embedded in the key: events older than the cutoff are deleted, newer ones
// survive.
func TestRecallEvent_Prune(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("recall-event-prune")

	now := time.Now()
	oldA := NewULIDWithTime(now.AddDate(0, 0, -10))
	oldB := NewULIDWithTime(now.AddDate(0, 0, -5))
	fresh := NewULIDWithTime(now.Add(-time.Hour))
	for _, id := range []ULID{oldA, oldB, fresh} {
		require.NoError(t, store.WriteRecallEvent(ctx, ws, id, &RecallEvent{
			SurfacedAt: now.UnixNano(),
			Entries:    []RecallSurfacedEntry{{ID: NewULID().String(), Score: 0.5}},
		}))
	}

	deleted, err := store.PruneRecallEvents(ctx, ws, now.AddDate(0, 0, -2), now.AddDate(0, 0, -2))
	require.NoError(t, err)
	require.Equal(t, 2, deleted, "both events older than the cutoff must be pruned")

	gone, err := store.GetRecallEvent(ctx, ws, oldA, RecallPurposeCalibration)
	require.NoError(t, err)
	require.Nil(t, gone)
	kept, err := store.GetRecallEvent(ctx, ws, fresh, RecallPurposeCalibration)
	require.NoError(t, err)
	require.NotNil(t, kept, "event newer than the cutoff must survive")
}
