package storage_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
)

func newTestStoreHelper(t *testing.T) (*v2bridge.Store, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "muninndb-assoc-weight-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}

	store := newV2Store(t)
	cleanup := func() {
		store.Close()
		os.RemoveAll(dir)
	}
	return store, cleanup
}

func TestAssocWeightIndex_O1Lookup(t *testing.T) {
	store, cleanup := newTestStoreHelper(t)
	defer cleanup()

	ctx := context.Background()
	ws := store.VaultPrefix("test-vault")

	a := storage.NewULID()
	b := storage.NewULID()
	c := storage.NewULID()
	seedEndpoints(t, store, ws, a, b, c)

	// Write three associations from a
	assocAB := &storage.Association{TargetID: b, Weight: 0.8}
	assocAC := &storage.Association{TargetID: c, Weight: 0.3}
	if err := store.WriteAssociation(ctx, ws, a, b, assocAB); err != nil {
		t.Fatalf("WriteAssociation a->b: %v", err)
	}
	if err := store.WriteAssociation(ctx, ws, a, c, assocAC); err != nil {
		t.Fatalf("WriteAssociation a->c: %v", err)
	}

	// GetAssocWeight should return correct weights via O(1) index
	w, err := store.GetAssocWeight(ctx, ws, a, b)
	if err != nil {
		t.Fatalf("GetAssocWeight a->b: %v", err)
	}
	if w < 0.79 || w > 0.81 {
		t.Errorf("expected weight ~0.8, got %v", w)
	}

	w2, err := store.GetAssocWeight(ctx, ws, a, c)
	if err != nil {
		t.Fatalf("GetAssocWeight a->c: %v", err)
	}
	if w2 < 0.29 || w2 > 0.31 {
		t.Errorf("expected weight ~0.3, got %v", w2)
	}

	// Non-existent pair should return 0
	d := storage.NewULID()
	w3, err := store.GetAssocWeight(ctx, ws, a, d)
	if err != nil {
		t.Fatalf("GetAssocWeight a->d: %v", err)
	}
	if w3 != 0.0 {
		t.Errorf("expected 0 for non-existent pair, got %v", w3)
	}
}

func TestAssocWeightIndex_UpdateWeight(t *testing.T) {
	store, cleanup := newTestStoreHelper(t)
	defer cleanup()

	ctx := context.Background()
	ws := store.VaultPrefix("update-test")

	a := storage.NewULID()
	b := storage.NewULID()
	seedEndpoints(t, store, ws, a, b)

	assoc := &storage.Association{TargetID: b, Weight: 0.5}
	if err := store.WriteAssociation(ctx, ws, a, b, assoc); err != nil {
		t.Fatal(err)
	}

	// Update weight
	if err := store.UpdateAssocWeight(ctx, ws, a, b, 0.9, 0); err != nil {
		t.Fatalf("UpdateAssocWeight: %v", err)
	}

	// Index should reflect new weight
	w, err := store.GetAssocWeight(ctx, ws, a, b)
	if err != nil {
		t.Fatal(err)
	}
	if w < 0.89 || w > 0.91 {
		t.Errorf("expected weight ~0.9 after update, got %v", w)
	}
}

func TestAssocWeightIndex_DecayFloorsClampsEntry(t *testing.T) {
	store, cleanup := newTestStoreHelper(t)
	defer cleanup()

	ctx := context.Background()
	ws := store.VaultPrefix("decay-test")

	a := storage.NewULID()
	b := storage.NewULID()
	seedEndpoints(t, store, ws, a, b)

	// PeakWeight seeds to 0.05 at WriteAssociation time. lastActivated is 30
	// days back so the elapsed-time ceiling (COG-27) is far below minWeight.
	assoc := &storage.Association{TargetID: b, Weight: 0.05, LastActivated: int32(time.Now().Add(-30 * 24 * time.Hour).Unix())}
	if err := store.WriteAssociation(ctx, ws, a, b, assoc); err != nil {
		t.Fatal(err)
	}

	// H=1 day, dt=30 days → ceiling ≈ 0 < minWeight 0.1, floor = 0.05*0.05 = 0.0025.
	// Dynamic floor: edge is clamped, NOT deleted — removed count should be 0.
	removed, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.1, 0.0)
	if err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}
	if removed != 0 {
		t.Errorf("expected 0 removed (edge clamped to floor), got %d", removed)
	}

	// Index entry should reflect floor weight (0.05 * 0.05 = 0.0025), not zero.
	w, err := store.GetAssocWeight(ctx, ws, a, b)
	if err != nil {
		t.Fatal(err)
	}
	wantFloor := float32(0.05 * 0.05)
	if w < wantFloor-0.001 || w > wantFloor+0.001 {
		t.Errorf("expected floor weight ~%.4f after decay clamp, got %v", wantFloor, w)
	}
}
