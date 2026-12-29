package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/stretchr/testify/require"
)

func TestRecallEvent_WriteGetRoundtrip(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("recall-event-roundtrip")

	id := storage.NewULID()
	ev := &storage.RecallEvent{
		Context:    []string{"primary relational database"},
		Threshold:  0.1,
		SurfacedAt: time.Now().UnixNano(),
		Entries: []storage.RecallSurfacedEntry{
			{ID: storage.NewULID().String(), Score: 0.81},
			{ID: storage.NewULID().String(), Score: 0.44},
		},
	}
	require.NoError(t, store.WriteRecallEvent(ctx, ws, id, ev))

	got, err := store.GetRecallEvent(ctx, ws, id, storage.RecallPurposeCalibration)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, ev.Context, got.Context)
	require.Equal(t, ev.Threshold, got.Threshold)
	require.Equal(t, ev.SurfacedAt, got.SurfacedAt)
	require.Equal(t, ev.Entries, got.Entries)

	absent, err := store.GetRecallEvent(ctx, ws, storage.NewULID(), storage.RecallPurposeCalibration)
	require.NoError(t, err)
	require.Nil(t, absent)
}

func TestRecallEvent_ScanOrder(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("recall-event-order")
	otherWS := store.ResolveVaultPrefix("recall-event-other")

	base := time.Now().Add(-time.Hour)
	var ids []storage.ULID
	for i := 0; i < 3; i++ {
		id := storage.NewULIDWithTime(base.Add(time.Duration(i) * time.Minute))
		ids = append(ids, id)
		require.NoError(t, store.WriteRecallEvent(ctx, ws, id, &storage.RecallEvent{
			SurfacedAt: base.Add(time.Duration(i) * time.Minute).UnixNano(),
			Entries:    []storage.RecallSurfacedEntry{{ID: storage.NewULID().String(), Score: 0.5}},
		}))
	}

	require.NoError(t, store.WriteRecallEvent(ctx, otherWS, storage.NewULID(), &storage.RecallEvent{
		SurfacedAt: time.Now().UnixNano(),
		Entries:    []storage.RecallSurfacedEntry{{ID: storage.NewULID().String(), Score: 0.5}},
	}))

	var seen []storage.ULID
	require.NoError(t, store.ScanRecallEvents(ctx, ws, storage.RecallPurposeCalibration, func(id storage.ULID, ev *storage.RecallEvent) error {
		seen = append(seen, id)
		return nil
	}))
	require.Equal(t, ids, seen, "scan must return this vault's events in event-time order")
}

func TestRecallEvent_PurposeGate(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("recall-event-fence")

	id := storage.NewULID()
	require.NoError(t, store.WriteRecallEvent(ctx, ws, id, &storage.RecallEvent{
		SurfacedAt: time.Now().UnixNano(),
		Entries:    []storage.RecallSurfacedEntry{{ID: storage.NewULID().String(), Score: 0.5}},
	}))

	_, err := store.GetRecallEvent(ctx, ws, id, "")
	require.Error(t, err, "read with empty purpose must be refused")
	require.Contains(t, err.Error(), "purpose-gated")

	_, err = store.GetRecallEvent(ctx, ws, id, "narrative")
	require.Error(t, err, "read with non-allowlisted purpose must be refused")

	err = store.ScanRecallEvents(ctx, ws, "recall", func(storage.ULID, *storage.RecallEvent) error { return nil })
	require.Error(t, err, "scan with non-allowlisted purpose must be refused")

	got, err := store.GetRecallEvent(ctx, ws, id, storage.RecallPurposeCalibration)
	require.NoError(t, err)
	require.NotNil(t, got)
}

func TestRecallEvent_ClearVaultRemovesEvents(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("recall-event-cleared")
	otherWS := store.ResolveVaultPrefix("recall-event-survivor")

	for i := 0; i < 3; i++ {
		require.NoError(t, store.WriteRecallEvent(ctx, ws, storage.NewULID(), &storage.RecallEvent{
			Context:    []string{"private query text"},
			SurfacedAt: time.Now().UnixNano(),
			Entries:    []storage.RecallSurfacedEntry{{ID: storage.NewULID().String(), Score: 0.5}},
		}))
	}
	require.NoError(t, store.WriteRecallEvent(ctx, otherWS, storage.NewULID(), &storage.RecallEvent{
		Context:    []string{"unrelated vault query"},
		SurfacedAt: time.Now().UnixNano(),
		Entries:    []storage.RecallSurfacedEntry{{ID: storage.NewULID().String(), Score: 0.5}},
	}))

	_, err := store.ClearVault(ctx, ws)
	require.NoError(t, err)

	cleared := 0
	require.NoError(t, store.ScanRecallEvents(ctx, ws, storage.RecallPurposeCalibration,
		func(storage.ULID, *storage.RecallEvent) error { cleared++; return nil }))
	require.Zero(t, cleared, "cleared vault must retain no recall events (raw query text)")

	survived := 0
	require.NoError(t, store.ScanRecallEvents(ctx, otherWS, storage.RecallPurposeCalibration,
		func(storage.ULID, *storage.RecallEvent) error { survived++; return nil }))
	require.Equal(t, 1, survived, "sibling vault's events must survive the clear")
}

func TestRecallEventEntries_BatchAndGate(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("label-entries")
	e1, e2, missing := storage.NewULID(), storage.NewULID(), storage.NewULID()
	writeEvent := func(key storage.ULID, entries ...storage.ULID) {
		ev := &storage.RecallEvent{Context: []string{"trail drainage culvert spacing"}, SurfacedAt: time.Now().UnixNano(), Version: storage.RecallEventVersionLabels}
		for _, e := range entries {
			ev.Entries = append(ev.Entries, storage.RecallSurfacedEntry{ID: e.String(), Score: 0.5, Source: 1})
		}
		require.NoError(t, store.WriteRecallEvent(ctx, ws, key, ev))
	}
	writeEvent(e1, storage.NewULID())
	writeEvent(e2, storage.NewULID(), storage.NewULID())
	_, _, err := store.UpsertRecallLabel(ctx, ws, e1, storage.NewULID(), [8]byte{0xa4, 0x07, 1, 2, 3, 4, 5, 6}, storage.RecallLabel{Polarity: 1, LastAt: time.Now().UnixMilli(), Membership: storage.LabelMembershipVerified, Channel: storage.LabelChannelDirect}, nil)
	require.NoError(t, err)

	got, err := store.RecallEventEntries(ctx, ws, []storage.ULID{e1, e2, missing, e1}, storage.RecallPurposeLabel)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Len(t, got[e2].Entries, 2)
	_, err = store.RecallEventEntries(ctx, ws, []storage.ULID{e1}, "ranking")
	require.Error(t, err)

	got, err = store.RecallEventEntries(ctx, store.ResolveVaultPrefix("label-entries-other"), []storage.ULID{e1}, storage.RecallPurposeLabel)
	require.NoError(t, err)
	require.Empty(t, got)
}
