package storage_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
)

func seedDecayEdge(t *testing.T, store *v2bridge.Store, ws [8]byte, weight float32, lastActivated time.Time) (storage.ULID, storage.ULID) {
	t.Helper()
	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)
	var la int32
	if !lastActivated.IsZero() {
		la = int32(lastActivated.Unix())
	}
	if err := store.WriteAssociation(context.Background(), ws, src, dst, &storage.Association{
		TargetID:      dst,
		Weight:        weight,
		RelType:       storage.RelSupports,
		Confidence:    1.0,
		LastActivated: la,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}
	return src, dst
}

func TestDecayAssoc_CadenceIndependent(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	run := func(name string, steps int) float32 {
		store, clock := newDecayStore(t)
		ws := store.VaultPrefix("decay-cadence-" + name)
		src, dst := seedDecayEdge(t, store, ws, 0.8, t0)

		stride := time.Hour / time.Duration(steps)
		for i := 1; i <= steps; i++ {
			clock.SetWall(t0.Add(time.Duration(i) * stride).UnixNano())
			if _, err := store.DecayAssocWeights(ctx, ws, time.Hour, 0.05, 0.0); err != nil {
				t.Fatalf("%s: DecayAssocWeights pass %d: %v", name, i, err)
			}
		}
		w, err := store.GetAssocWeight(ctx, ws, src, dst)
		if err != nil {
			t.Fatalf("%s: GetAssocWeight: %v", name, err)
		}
		return w
	}

	wA := run("fine", 60)  // 60 x 1-minute passes
	wB := run("coarse", 1) // 1 x 60-minute pass

	t.Logf("arm A (60 x 1min) = %v; arm B (1 x 60min) = %v", wA, wB)
	if math.Abs(float64(wA)-float64(wB)) > 1e-6 {
		t.Errorf("decay is cadence-dependent: 60 one-minute passes gave %v, one sixty-minute pass gave %v (delta %v, want < 1e-6)",
			wA, wB, math.Abs(float64(wA)-float64(wB)))
	}
}

func TestDecayAssoc_NeverRaisesWeight(t *testing.T) {
	ctx := context.Background()
	store, clock := newDecayStore(t)
	ws := store.VaultPrefix("decay-never-raises")
	t0 := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

	src, dst := seedDecayEdge(t, store, ws, 0.9, t0)
	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.2, 0); err != nil {
		t.Fatalf("UpdateAssocWeight: %v", err)
	}

	clock.SetWall(t0.Add(time.Minute).UnixNano())
	if _, err := store.DecayAssocWeights(ctx, ws, 30*24*time.Hour, 0.05, 0.0); err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}

	w, err := store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if math.Abs(float64(w)-0.2) > 1e-6 {
		t.Errorf("decay raised a sub-peak weight: got %v, want 0.2 (peak 0.9, ceiling ~0.9)", w)
	}
}

func TestDecayAssoc_SubFloorStaleEdge_NotRaisedToFloor(t *testing.T) {
	ctx := context.Background()
	store, clock := newDecayStore(t)
	ws := store.VaultPrefix("decay-subfloor-stale")

	src, dst := seedDecayEdge(t, store, ws, 0.9, time.Now())
	if err := store.UpdateAssocWeight(ctx, ws, src, dst, 0.02, 0); err != nil {
		t.Fatalf("UpdateAssocWeight: %v", err)
	}

	clock.SetWall(time.Now().Add(300 * 24 * time.Hour).UnixNano())
	if _, err := store.DecayAssocWeights(ctx, ws, 30*24*time.Hour, 0.05, 0.0); err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}

	w, err := store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if float64(w) > 0.02+1e-6 {
		t.Errorf("decay RAISED a sub-floor weight: got %v, want 0.02 unchanged (dynamic floor 0.045 must not resurrect)", w)
	}
	if float64(w) < 0.02-1e-6 {
		t.Errorf("sub-floor weight changed: got %v, want 0.02 unchanged", w)
	}
}

func TestDecayAssoc_LegacyZeroLastActivated_Adopted(t *testing.T) {
	ctx := context.Background()
	store, clock := newDecayStore(t)
	ws := store.VaultPrefix("decay-legacy-adopt")
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	src, dst := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, src, dst)
	if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
		TargetID:   dst,
		Weight:     0.7,
		RelType:    storage.RelSupports,
		Confidence: 1.0,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	clock.SetWall(now.UnixNano())
	if _, err := store.DecayAssocWeights(ctx, ws, 30*24*time.Hour, 0.05, 0.0); err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}

	w, err := store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if math.Abs(float64(w)-0.7) > 1e-6 {
		t.Fatalf("legacy zero-lastActivated edge was decayed: got %v, want 0.7 (floor would be 0.035)", w)
	}

	edges, err := store.GetAssociations(ctx, ws, []storage.ULID{src}, 0)
	if err != nil || len(edges[src]) != 1 || edges[src][0].TargetID != dst {
		t.Fatalf("GetAssociations: %v %v", edges, err)
	}
	edge := edges[src][0]
	if edge.LastActivated != int32(now.Unix()) {
		t.Errorf("adopted edge was not stamped: lastActivated = %d, want %d", edge.LastActivated, now.Unix())
	}
}

func TestDecayAssoc_HalfLifeMatchesTable(t *testing.T) {
	ctx := context.Background()
	const halfLife = 30 * 24 * time.Hour
	t0 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		elapsedDays float64
		wantRatio   float64
	}{
		{1, 0.9772},
		{7, 0.8511},
		{30, 0.5000},
		{90, 0.1250},
		{129.7, 0.0500}, // the dynamic floor: peak * 0.05
		{365, 0.0500},   // clamped at the floor, never below
	}

	for _, tc := range cases {
		store, clock := newDecayStore(t)
		ws := store.VaultPrefix("decay-table")
		src, dst := seedDecayEdge(t, store, ws, 0.8, t0)

		clock.SetWall(t0.Add(time.Duration(tc.elapsedDays * float64(24*time.Hour))).UnixNano())
		if _, err := store.DecayAssocWeights(ctx, ws, halfLife, 0.05, 0.0); err != nil {
			t.Fatalf("%.1fd: DecayAssocWeights: %v", tc.elapsedDays, err)
		}
		w, err := store.GetAssocWeight(ctx, ws, src, dst)
		if err != nil {
			t.Fatalf("%.1fd: GetAssocWeight: %v", tc.elapsedDays, err)
		}
		gotRatio := float64(w) / 0.8
		if math.Abs(gotRatio-tc.wantRatio) > 1e-3 {
			t.Errorf("%.1f days elapsed: weight/peak = %.4f, want %.4f", tc.elapsedDays, gotRatio, tc.wantRatio)
		}
	}
}

func TestDecayAssoc_EpsilonSkipLagIsBounded(t *testing.T) {
	const assocDecayWriteEpsilon = 0.001
	ctx := context.Background()
	t0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	const halfLife = 30 * 24 * time.Hour

	run := func(name string, stride, horizon time.Duration) float32 {
		store, clock := newDecayStore(t)
		ws := store.VaultPrefix("decay-epsilon-" + name)
		src, dst := seedDecayEdge(t, store, ws, 0.8, t0)
		for at := stride; at <= horizon; at += stride {
			clock.SetWall(t0.Add(at).UnixNano())
			if _, err := store.DecayAssocWeights(ctx, ws, halfLife, 0.05, 0.0); err != nil {
				t.Fatalf("%s: DecayAssocWeights at %v: %v", name, at, err)
			}
		}
		w, err := store.GetAssocWeight(ctx, ws, src, dst)
		if err != nil {
			t.Fatalf("%s: GetAssocWeight: %v", name, err)
		}
		return w
	}

	for _, horizon := range []time.Duration{24 * time.Hour, 30 * 24 * time.Hour} {
		days := horizon.Hours() / 24
		stepped := run(fmt.Sprintf("stepped-%.0fd", days), 65*time.Second, horizon)
		single := run(fmt.Sprintf("single-%.0fd", days), horizon, horizon)
		gap := float64(stepped) - float64(single)
		passes := int(horizon / (65 * time.Second))

		t.Logf("%.0f days: %d stepped passes = %v; one pass = %v; gap = %.3g",
			days, passes, stepped, single, gap)

		if gap < -1e-6 {
			t.Errorf("%.0fd: stepped arm decayed BELOW the single-pass ceiling by %.3g — decay is compounding", days, -gap)
		}

		if gap > assocDecayWriteEpsilon {
			t.Errorf("%.0fd: epsilon skip forgave decay: gap %.3g after %d passes exceeds epsilon %g — error is accumulating, not lagging",
				days, gap, passes, assocDecayWriteEpsilon)
		}

		want := 0.8 * math.Exp2(-days/30.0)
		if math.Abs(float64(single)-want) > 1e-4 {
			t.Errorf("%.0fd: single-pass decay wrong: got %v, want %v", days, single, want)
		}
	}
}

func TestDecayAssoc_FutureLastActivated_NeverBoosts(t *testing.T) {
	ctx := context.Background()
	store, clock := newDecayStore(t)
	ws := store.VaultPrefix("decay-future-stamp")
	t0 := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	src, dst := seedDecayEdge(t, store, ws, 0.6, t0.Add(365*24*time.Hour))

	clock.SetWall(t0.UnixNano())
	if _, err := store.DecayAssocWeights(ctx, ws, 30*24*time.Hour, 0.05, 0.0); err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}
	w, err := store.GetAssocWeight(ctx, ws, src, dst)
	if err != nil {
		t.Fatalf("GetAssocWeight: %v", err)
	}
	if math.Abs(float64(w)-0.6) > 1e-6 {
		t.Errorf("future-stamped edge changed: got %v, want 0.6 unchanged", w)
	}
}
