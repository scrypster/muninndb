package hnsw

import (
	"context"
	"errors"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/types"
)

func newDimTestRegistry(t *testing.T) (*Registry, *pebble.DB) {
	t.Helper()
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	if err != nil {
		t.Fatalf("pebble.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return NewRegistry(db), db
}

func drainRegistry(reg *Registry, wss ...[8]byte) {
	for _, ws := range wss {
		if idx := reg.get(ws); idx != nil {
			idx.waitRepair()
			idx.Close()
		}
	}
}

func dimTestVec(dim int) []float32 {
	vec := make([]float32, dim)
	for i := range vec {
		vec[i] = float32(i%7) + 0.5
	}
	return vec
}

// TestRegistryInsertRefusesOnLoadFailure pins that a vault whose graph failed
// to load refuses writes (its real dimension is unknown — failing open with
// Dim()==0 could recreate the #582 split) while reads keep the pre-existing
// degraded-empty behavior.
func TestRegistryInsertRefusesOnLoadFailure(t *testing.T) {
	reg, _ := newDimTestRegistry(t)
	ctx := context.Background()
	reg.loadErrHook = func() error { return errors.New("simulated pebble read error") }
	ws := [8]byte{1}

	if err := reg.Insert(ctx, ws, [16]byte{1}, dimTestVec(384)); err == nil {
		t.Fatal("expected Insert to refuse a vault whose graph failed to load")
	}
	// Reads stay degraded-not-erroring (#499 contract).
	if _, err := reg.Search(ctx, ws, dimTestVec(384), 5); err != nil {
		t.Fatalf("Search on a load-failed vault should degrade, got error: %v", err)
	}

	// Once the load succeeds again, inserts proceed.
	reg.loadErrHook = nil
	if err := reg.Insert(ctx, ws, [16]byte{1}, dimTestVec(384)); err != nil {
		t.Fatalf("Insert after load recovery: %v", err)
	}
	drainRegistry(reg, ws)
}

// TestRegistryConcurrentFirstInsertEstablishesOneDim pins that dimension
// check and first-insert establishment are atomic: of two concurrent first
// inserts with different dimensions, exactly one wins.
func TestRegistryConcurrentFirstInsertEstablishesOneDim(t *testing.T) {
	reg, _ := newDimTestRegistry(t)
	ctx := context.Background()
	ws := [8]byte{1}

	errs := make(chan error, 2)
	go func() { errs <- reg.Insert(ctx, ws, [16]byte{1}, dimTestVec(384)) }()
	go func() { errs <- reg.Insert(ctx, ws, [16]byte{2}, dimTestVec(768)) }()

	var refused, accepted int
	var dimErr *types.DimMismatchError
	for i := 0; i < 2; i++ {
		if err := <-errs; err == nil {
			accepted++
		} else if errors.As(err, &dimErr) {
			refused++
		} else {
			t.Fatalf("unexpected error type: %v", err)
		}
	}
	if accepted != 1 || refused != 1 {
		t.Fatalf("expected exactly one accepted and one refused insert, got accepted=%d refused=%d", accepted, refused)
	}
	if n := reg.VaultVectors(ws); n != 1 {
		t.Fatalf("vault holds %d vectors, want 1", n)
	}
	drainRegistry(reg, ws)
}
