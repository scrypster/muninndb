package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func newDecayStore(t testing.TB) (*v2bridge.Store, *policy.ManualClock) {
	t.Helper()
	clock := policy.NewManualClock(time.Unix(1, 0).UnixNano())
	db := v2test.Open(t, v2.Options{Clock: clock, FS: vfs.NewMem()})
	return bridgeStore(t, db, clock), clock
}

func newV2Store(t testing.TB) *v2bridge.Store {
	t.Helper()
	return bridgeStore(t, v2test.New(t), policy.NewSystemClock())
}

func bridgeStore(t testing.TB, db *v2.Store, clock policy.Clock) *v2bridge.Store {
	t.Helper()
	store := v2bridge.New(db, clock)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func writeRMWFixture(t *testing.T, ps *v2bridge.Store, ws [8]byte, concept string) storage.ULID {
	t.Helper()
	id, err := ps.WriteEngram(context.Background(), ws, &storage.Engram{
		Concept:    concept,
		Content:    concept + " — logged by the trail crew after the spring walk",
		Confidence: 0.6,
		Relevance:  0.5,
		Stability:  30,
		Tags:       []string{"trail"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func seedEndpoints(t testing.TB, ps *v2bridge.Store, ws [8]byte, ids ...storage.ULID) {
	t.Helper()
	ctx := context.Background()
	for _, id := range ids {
		if _, err := ps.GetEngram(t.Context(), ws, id); err == nil {
			continue
		} else if !errors.Is(err, storage.ErrNotFound) {
			t.Fatal(err)
		}
		if _, err := ps.WriteEngram(ctx, ws, &storage.Engram{
			ID:      id,
			Concept: "fixture endpoint",
			Content: "fixture endpoint content",
		}); err != nil {
			t.Fatalf("seedEndpoints %s: %v", id.String(), err)
		}
	}
}

func writeTestEngram(t *testing.T, store *v2bridge.Store, ws [8]byte, concept, content string) storage.ULID {
	t.Helper()
	eng := &storage.Engram{
		Concept: concept,
		Content: content,
	}
	id, err := store.WriteEngram(context.Background(), ws, eng)
	if err != nil {
		t.Fatalf("WriteEngram(%q): %v", concept, err)
	}
	return id
}

func seedEdge(t *testing.T, store *v2bridge.Store, ws [8]byte, src, dst storage.ULID, rel storage.RelType, weight float32) {
	t.Helper()
	ctx := context.Background()
	seedEndpoints(t, store, ws, src, dst)
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID:      dst,
		Weight:        weight,
		RelType:       rel,
		Confidence:    0.9,
		CreatedAt:     time.Now().Add(-72 * time.Hour),
		LastActivated: int32(time.Now().Add(-24 * time.Hour).Unix()),
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}
}

func TestResolveForkRejectsMovedOrExpiredKeptHead(t *testing.T) {
	clock := policy.NewManualClock(time.Unix(1900000001, 0).UnixNano())
	db := v2test.Open(t, v2.Options{Clock: clock, Path: t.TempDir()})
	ps := bridgeStore(t, db, clock)
	ctx := t.Context()
	ws := ps.VaultPrefix("default")
	var ids []storage.ULID
	for _, name := range []string{"root", "keep", "rival", "head"} {
		id, err := ps.WriteEngram(ctx, ws, &storage.Engram{Concept: name, Content: name})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	root, keep, rival, head := ids[0], ids[1], ids[2], ids[3]
	v2test.SeedConflict(t, db, "default", root, [2][16]byte{root, keep}, [2][16]byte{root, rival}, [2][16]byte{keep, head})
	req := storage.ForkResolution{Root: root, Keep: keep, Rivals: []storage.ULID{rival}, Retire: true}

	if err := ps.ResolveFork(ctx, ws, req); !errors.Is(err, storage.ErrForkChanged) {
		t.Fatalf("moved head: %v", err)
	}
	req.KeepDescendants = []storage.ULID{head}

	if _, err := ps.StampValidUntil(ctx, ws, head, time.Unix(1900000000, 0), false); err != nil {
		t.Fatal(err)
	}
	if err := ps.ResolveFork(ctx, ws, req); !errors.Is(err, storage.ErrForkChanged) {
		t.Fatalf("expired head: %v", err)
	}
	if got, err := ps.GetEngramUncached(ctx, ws, rival); err != nil || got.State != storage.StateActive {
		t.Fatalf("rival after refusal: %+v, %v", got, err)
	}
}
