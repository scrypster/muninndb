package storage_test

import (
	"context"
	"math"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestCoActivationCount_NewAssocStartsAtOne(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("coact-new-starts-at-one")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst,
		Weight:   0.5,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	fresh := bridgeStore(t, db, policy.NewSystemClock())
	results, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}

	got, ok := results[src]
	if !ok || len(got) != 1 {
		t.Fatalf("expected 1 association for src, got %d", len(got))
	}

	if got[0].CoActivationCount != 1 {
		t.Errorf("CoActivationCount on new association: got %d, want 1", got[0].CoActivationCount)
	}
}

func TestCoActivationCount_IncrementOnUpdate(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("coact-increment-on-update")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst,
		Weight:   0.5,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.6, 3); err != nil {
		t.Fatalf("UpdateAssocWeight (delta=3): %v", err)
	}

	fresh := bridgeStore(t, db, policy.NewSystemClock())
	results, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations after first update: %v", err)
	}
	got := results[src]
	if len(got) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got))
	}
	if got[0].CoActivationCount != 4 {
		t.Errorf("CoActivationCount after delta=3: got %d, want 4", got[0].CoActivationCount)
	}

	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.7, 10); err != nil {
		t.Fatalf("UpdateAssocWeight (delta=10): %v", err)
	}

	fresh2 := bridgeStore(t, db, policy.NewSystemClock())
	results2, err := fresh2.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations after second update: %v", err)
	}
	got2 := results2[src]
	if len(got2) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got2))
	}
	if got2[0].CoActivationCount != 14 {
		t.Errorf("CoActivationCount after delta=10: got %d, want 14", got2[0].CoActivationCount)
	}
}

func TestCoActivationCount_BatchUpdate(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("coact-batch-update")

	src1, dst1 := storage.NewULID(), storage.NewULID()
	src2, dst2 := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src1, dst1, src2, dst2)

	if err := store.WriteAssociation(ctx, ws, src1, dst1, &storage.Association{
		TargetID: dst1, Weight: 0.4,
	}); err != nil {
		t.Fatalf("WriteAssociation pair1: %v", err)
	}
	if err := store.WriteAssociation(ctx, ws, src2, dst2, &storage.Association{
		TargetID: dst2, Weight: 0.4,
	}); err != nil {
		t.Fatalf("WriteAssociation pair2: %v", err)
	}

	updates := []storage.AssocWeightUpdate{
		{WS: ws, Src: src1, Dst: dst1, Weight: 0.6, CountDelta: 5},
		{WS: ws, Src: src2, Dst: dst2, Weight: 0.5, CountDelta: 2},
	}
	if err := store.UpdateAssocWeightBatch(ctx, updates); err != nil {
		t.Fatalf("UpdateAssocWeightBatch: %v", err)
	}

	fresh := bridgeStore(t, db, policy.NewSystemClock())
	results, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src1, src2}, 10)
	if err != nil {
		t.Fatalf("GetAssociations: %v", err)
	}

	pair1 := results[src1]
	if len(pair1) != 1 {
		t.Fatalf("expected 1 association for src1, got %d", len(pair1))
	}
	if pair1[0].CoActivationCount != 6 {
		t.Errorf("pair1 CoActivationCount: got %d, want 6", pair1[0].CoActivationCount)
	}

	pair2 := results[src2]
	if len(pair2) != 1 {
		t.Fatalf("expected 1 association for src2, got %d", len(pair2))
	}
	if pair2[0].CoActivationCount != 3 {
		t.Errorf("pair2 CoActivationCount: got %d, want 3", pair2[0].CoActivationCount)
	}
}

func TestCoActivationCount_ZeroDeltaDoesNotChange(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("coact-zero-delta")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst,
		Weight:   0.5,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	fresh := bridgeStore(t, db, policy.NewSystemClock())
	results, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations after write: %v", err)
	}
	got := results[src]
	if len(got) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got))
	}
	if got[0].CoActivationCount != 1 {
		t.Errorf("CoActivationCount after write: got %d, want 1", got[0].CoActivationCount)
	}

	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.7, 0); err != nil {
		t.Fatalf("UpdateAssocWeight (delta=0): %v", err)
	}

	fresh2 := bridgeStore(t, db, policy.NewSystemClock())
	results2, err := fresh2.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations after zero-delta update: %v", err)
	}
	got2 := results2[src]
	if len(got2) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got2))
	}
	if got2[0].CoActivationCount != 1 {
		t.Errorf("CoActivationCount after delta=0: got %d, want 1 (must not change)", got2[0].CoActivationCount)
	}
}

func TestCoActivationCount_SaturatesAtMaxUint32(t *testing.T) {
	db := v2test.New(t)
	store := bridgeStore(t, db, policy.NewSystemClock())
	ctx := context.Background()
	ws := store.VaultPrefix("coact-saturate")

	src := storage.NewULID()
	dst := storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)

	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID: dst, Weight: 0.5,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.6, math.MaxUint32-1); err != nil {
		t.Fatalf("UpdateAssocWeight (delta=MaxUint32-1): %v", err)
	}

	fresh := bridgeStore(t, db, policy.NewSystemClock())
	results, err := fresh.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations after saturation update: %v", err)
	}
	got := results[src]
	if len(got) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got))
	}
	if got[0].CoActivationCount != math.MaxUint32 {
		t.Errorf("CoActivationCount after saturation: got %d, want %d", got[0].CoActivationCount, uint32(math.MaxUint32))
	}

	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.7, 1); err != nil {
		t.Fatalf("UpdateAssocWeight (delta=1, post-saturation): %v", err)
	}

	fresh2 := bridgeStore(t, db, policy.NewSystemClock())
	results2, err := fresh2.GetAssociations(ctx, ws, []storage.ULID{src}, 10)
	if err != nil {
		t.Fatalf("GetAssociations after post-saturation update: %v", err)
	}
	got2 := results2[src]
	if len(got2) != 1 {
		t.Fatalf("expected 1 association, got %d", len(got2))
	}
	if got2[0].CoActivationCount != math.MaxUint32 {
		t.Errorf("CoActivationCount post-saturation: got %d, want %d (must not overflow)", got2[0].CoActivationCount, uint32(math.MaxUint32))
	}
}
