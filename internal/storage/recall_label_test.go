package storage_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
)

// Label pipeline (slice 2a) storage tests. Every vault name and query string
// here is invented for the test.

var testLC = [8]byte{0xa4, 0x07, 1, 2, 3, 4, 5, 6}

func writeTestEvent(t *testing.T, store *v2bridge.Store, ws [8]byte, id storage.ULID, entries ...storage.ULID) {
	t.Helper()
	ev := &storage.RecallEvent{
		Context:    []string{"trail drainage culvert spacing"},
		SurfacedAt: time.Now().UnixNano(),
		Version:    storage.RecallEventVersionLabels,
	}
	for _, e := range entries {
		ev.Entries = append(ev.Entries, storage.RecallSurfacedEntry{ID: e.String(), Score: 0.5, Source: 1})
	}
	require.NoError(t, store.WriteRecallEvent(context.Background(), ws, id, ev))
}

func upsertTestLabel(t *testing.T, store *v2bridge.Store, ws [8]byte, ev, mem storage.ULID, lc [8]byte, header *storage.RecallROHeader) (storage.RecallLabel, bool) {
	t.Helper()
	l, first, err := store.UpsertRecallLabel(context.Background(), ws, ev, mem, lc,
		storage.RecallLabel{Polarity: 1, LastAt: time.Now().UnixMilli(), Membership: storage.LabelMembershipVerified, Channel: storage.LabelChannelDirect}, header)
	require.NoError(t, err)
	return l, first
}

func TestRecallLabel_KeyShapes(t *testing.T) {
	ws := [8]byte{0x9f, 0x1c, 1, 2, 3, 4, 5, 6}
	ev := storage.ULID{14: 0x12, 15: 0xff}
	next := storage.ULID{14: 0x13}
	mem := storage.ULID{0: 0x42, 15: 0x23}
	parent := keys.RecallEventKey(ws, ev)
	header := keys.RecallROHeaderKey(ws, ev)
	label := keys.RecallLabelKey(ws, ev, mem, testLC)
	require.Len(t, parent, 25)
	require.Len(t, header, 26)
	require.Len(t, label, 50)
	require.Equal(t, prefix.RecallEvent, header[0])
	require.Equal(t, parent, header[:25], "header is a child of its parent")
	require.Equal(t, parent, label[:25], "label is a child of its parent")
	require.Equal(t, byte('H'), header[25])
	require.Equal(t, byte('L'), label[25])
	require.Equal(t, mem[:], label[26:42])
	require.Equal(t, testLC[:], label[42:50])
	require.Equal(t, -1, bytes.Compare(parent, header))
	require.Equal(t, -1, bytes.Compare(header, label), "'H' sorts before every 'L' row")
	// A child never sorts past the NEXT event's parent.
	require.Equal(t, -1, bytes.Compare(label, keys.RecallEventKey(ws, next)))
}

type recallSurfacedEntryV0 struct {
	ID    string  `msgpack:"id"`
	Score float32 `msgpack:"score"`
}
type recallEventV0 struct {
	Context    []string                `msgpack:"context,omitempty"`
	Threshold  float32                 `msgpack:"threshold,omitempty"`
	SurfacedAt int64                   `msgpack:"surfaced_at"`
	Entries    []recallSurfacedEntryV0 `msgpack:"entries"`
}

func TestRecallEvent_OldDecoderIgnoresNewFields(t *testing.T) {
	newEv := storage.RecallEvent{
		Context: []string{"beehive winter feeding"}, Threshold: 0.1, SurfacedAt: 1234,
		Version: storage.RecallEventVersionLabels, RecallCred: []byte{1, 2, 3, 4, 5, 6, 7, 8}, RecallSess: []byte{8, 7, 6, 5, 4, 3, 2, 1},
		Entries: []storage.RecallSurfacedEntry{
			{ID: "01JC000000000000000000000A", Score: 0.7, Source: 0x2D, Abs: 0.4, CM: 0.5, Prior: 1.2},
			{ID: "01JC000000000000000000000B", Score: 0.3, Source: 0, Abs: 0.1, CM: 0.2, Prior: 0.9},
		},
	}
	raw, err := msgpack.Marshal(&newEv)
	require.NoError(t, err)

	var old recallEventV0
	require.NoError(t, msgpack.Unmarshal(raw, &old), "an old binary must decode a new event without error")
	require.Equal(t, newEv.Context, old.Context)
	require.Equal(t, newEv.Threshold, old.Threshold)
	require.Equal(t, newEv.SurfacedAt, old.SurfacedAt)
	require.Len(t, old.Entries, 2)
	require.Equal(t, newEv.Entries[0].ID, old.Entries[0].ID)
	require.Equal(t, newEv.Entries[1].Score, old.Entries[1].Score)

	// Reverse direction.
	oldRaw, err := msgpack.Marshal(&recallEventV0{SurfacedAt: 5, Entries: []recallSurfacedEntryV0{{ID: "x", Score: 0.5}}})
	require.NoError(t, err)
	var back storage.RecallEvent
	require.NoError(t, msgpack.Unmarshal(oldRaw, &back))
	require.Equal(t, uint8(0), back.Version)
	require.Equal(t, storage.RecallSourceUnknown, back.EntrySource(0), "a pre-2a event's source is unknown, not 'injected'")
	require.Equal(t, uint8(0x2D), newEv.EntrySource(0))
}

func TestRecallLabel_UpsertIdempotent(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("label-idem")
	ev, mem := storage.NewULID(), storage.NewULID()

	first, isFirst, err := store.UpsertRecallLabel(ctx, ws, ev, mem, testLC,
		storage.RecallLabel{Polarity: 1, LastAt: 100, Rank: 3, SetSize: 7, Source: 1, Membership: storage.LabelMembershipVerified}, &storage.RecallROHeader{Unverified: 1, At: 99})
	require.NoError(t, err)
	require.True(t, isFirst)
	require.Equal(t, uint32(1), first.Count)
	require.Equal(t, int64(100), first.FirstAt)

	for i := 0; i < 9; i++ {
		_, isFirst, err = store.UpsertRecallLabel(ctx, ws, ev, mem, testLC,
			storage.RecallLabel{Polarity: 1, LastAt: int64(200 + i), Rank: 9}, &storage.RecallROHeader{Unverified: 1, At: 1})
		require.NoError(t, err)
		require.False(t, isFirst)
	}
	last, _, err := store.UpsertRecallLabel(ctx, ws, ev, mem, testLC, storage.RecallLabel{Polarity: 0, LastAt: 999}, nil)
	require.NoError(t, err)
	require.Equal(t, uint32(11), last.Count)
	require.Equal(t, uint8(0), last.Polarity, "last write wins")
	require.Equal(t, int64(100), last.FirstAt)
	require.Equal(t, int64(999), last.LastAt)
	require.Equal(t, uint16(3), last.Rank, "first post's rank kept")

	h, ok, err := store.GetRecallReadOnlyHeader(ctx, ws, ev)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, int64(99), h.At, "header written once, by the first post")

	// A second credential is a distinct label.
	other := [8]byte{9, 9, 9, 9, 9, 9, 9, 9}
	_, isFirst, err = store.UpsertRecallLabel(ctx, ws, ev, mem, other, storage.RecallLabel{Polarity: 1, LastAt: 5}, nil)
	require.NoError(t, err)
	require.True(t, isFirst)
}

func TestLabels_ConcurrentUpserts(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.ResolveVaultPrefix("label-concurrent")
	ev, mem := storage.NewULID(), storage.NewULID()
	writeTestEvent(t, store, ws, ev, mem)

	const workers, per = 16, 25
	var wg sync.WaitGroup
	var mu sync.Mutex
	firsts := 0
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				_, first, err := store.UpsertRecallLabel(ctx, ws, ev, mem, testLC,
					storage.RecallLabel{Polarity: uint8(w % 2), LastAt: int64(w*per + i)}, &storage.RecallROHeader{Unverified: 1})
				if err != nil {
					t.Error(err)
					return
				}
				if first {
					mu.Lock()
					firsts++
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()
	require.Equal(t, 1, firsts)
	l, ok, err := store.GetRecallLabel(ctx, ws, ev, mem, testLC)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, uint32(workers*per), l.Count)
}

func TestLabels_NotClonedOrMerged(t *testing.T) {
	s := newV2Store(t)
	ctx := t.Context()
	source := s.VaultPrefix("source")
	mem := writeRMWFixture(t, s, source, "source")
	ev := storage.NewULID()
	writeTestEvent(t, s, source, ev, mem)
	upsertTestLabel(t, s, source, ev, mem, testLC, &storage.RecallROHeader{Unverified: 1})
	check := func(ws [8]byte, want bool) {
		t.Helper()
		require.Equal(t, want, s.RecallEventExists(ws, ev))
		_, ok, err := s.GetRecallLabel(ctx, ws, ev, mem, testLC)
		require.NoError(t, err)
		require.Equal(t, want, ok)
		_, ok, err = s.GetRecallReadOnlyHeader(ctx, ws, ev)
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}
	check(source, true)
	cloned := s.VaultPrefix("cloned")
	_, err := s.CloneVaultData(ctx, source, cloned, nil)
	require.NoError(t, err)
	check(cloned, false)
	merged := s.VaultPrefix("merged")
	_, err = s.MergeVaultData(ctx, source, merged, nil)
	require.NoError(t, err)
	check(merged, false)
	var buf bytes.Buffer
	_, err = s.ExportVaultData(ctx, source, "source", storage.ExportOpts{}, &buf)
	require.NoError(t, err)
	imported := s.VaultPrefix("imported")
	_, err = s.ImportVaultData(ctx, imported, "imported", storage.ImportOpts{}, &buf)
	require.NoError(t, err)
	check(imported, false)
	check(source, true)
	_, err = s.ClearVault(ctx, source)
	require.NoError(t, err)
	check(source, false)
}
