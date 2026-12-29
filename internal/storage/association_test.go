package storage

import (
	"context"
	"encoding/binary"
	"math"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage/keys"
)

// ---------------------------------------------------------------------------
// associationsForOne tests
// ---------------------------------------------------------------------------

// TestAssociationsForOne_CacheMiss verifies that associationsForOne reads from
// Pebble (cache miss path) and returns the written edge.
func TestAssociationsForOne_CacheMiss(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	ws := store.VaultPrefix("assoc-for-one-miss")

	idA := NewULID()
	idB := NewULID()
	seedEndpoints(t, store, ws, idA, idB)

	// Write an engram and an association A → B.
	_, err := store.WriteEngram(ctx, ws, &Engram{Concept: "A", Content: "a"})
	if err != nil {
		t.Fatalf("WriteEngram A: %v", err)
	}
	if err := store.WriteAssociation(ctx, ws, idA, idB, &Association{
		TargetID: idB,
		Weight:   0.75,
		RelType:  RelSupports,
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// Use a fresh store so the assoc cache is cold.
	fresh := newFreshStore(t, store.db)

	assocs, err := fresh.associationsForOne(ws, idA, 50)
	if err != nil {
		t.Fatalf("associationsForOne: %v", err)
	}
	if len(assocs) != 1 {
		t.Fatalf("expected 1 association, got %d", len(assocs))
	}
	got := assocs[0]
	if got.TargetID != idB {
		t.Errorf("TargetID: got %v, want %v", got.TargetID, idB)
	}
	if got.Weight < 0.74 || got.Weight > 0.76 {
		t.Errorf("Weight: got %v, want ~0.75", got.Weight)
	}
}

// TestAssociationsForOne_NoEdges verifies that associationsForOne returns an
// empty (non-nil) slice for an engram with no outbound edges.
func TestAssociationsForOne_NoEdges(t *testing.T) {
	store := newTestStore(t)

	ws := store.VaultPrefix("assoc-for-one-empty")
	idA := NewULID()

	assocs, err := store.associationsForOne(ws, idA, 50)
	if err != nil {
		t.Fatalf("associationsForOne: %v", err)
	}
	if len(assocs) != 0 {
		t.Errorf("expected 0 associations, got %d", len(assocs))
	}
}

// ---------------------------------------------------------------------------
// GetContradictions tests
// ---------------------------------------------------------------------------

func TestEncodeArchiveValue_RoundTrip(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	relType := RelSupports
	confidence := float32(0.85)
	createdAt := now.Add(-24 * time.Hour)
	lastActivated := int32(now.Unix())
	peakWeight := float32(0.92)
	coActivationCount := uint32(42)
	restoredAt := int32(now.Unix())

	val := encodeArchiveValue(relType, confidence, createdAt, lastActivated, peakWeight, coActivationCount, restoredAt)
	if len(val) != 30 {
		t.Fatalf("expected 30 bytes, got %d", len(val))
	}

	gotRelType, gotConf, gotCreated, gotLastAct, gotPeak, gotCoAct, gotRestored := decodeAssocValue(val[:])
	if gotRelType != relType {
		t.Errorf("relType: got %v, want %v", gotRelType, relType)
	}
	if gotConf < 0.84 || gotConf > 0.86 {
		t.Errorf("confidence: got %v, want ~0.85", gotConf)
	}
	if gotCreated.Unix() != createdAt.Unix() {
		t.Errorf("createdAt: got %v, want %v", gotCreated, createdAt)
	}
	if gotLastAct != lastActivated {
		t.Errorf("lastActivated: got %v, want %v", gotLastAct, lastActivated)
	}
	if gotPeak < 0.91 || gotPeak > 0.93 {
		t.Errorf("peakWeight: got %v, want ~0.92", gotPeak)
	}
	if gotCoAct != coActivationCount {
		t.Errorf("coActivationCount: got %v, want %v", gotCoAct, coActivationCount)
	}
	if gotRestored != restoredAt {
		t.Errorf("restoredAt: got %v, want %v", gotRestored, restoredAt)
	}
}

func TestDecodeAssocValue_26Bytes_RestoredAtZero(t *testing.T) {
	val := encodeAssocValue(RelSupports, 0.9, time.Now(), 100, 0.8, 5)
	_, _, _, _, _, _, restoredAt := decodeAssocValue(val[:])
	if restoredAt != 0 {
		t.Errorf("restoredAt from 26-byte value: got %v, want 0", restoredAt)
	}
}

// newTestStore creates a PebbleStore backed by a temp dir.
// store.Close() drains background goroutines, closes the DB, and removes the dir.
//
// Do NOT use openTestPebble here: PebbleStore.Close() already calls
// db.Close() internally. A second db.Close() from openTestPebble's cleanup
// would cause pebble to panic with "pebble: closed".
func newTestStore(t *testing.T) *PebbleStore {
	t.Helper()
	return openTestStore(t)
}

// TestRestoredAt_ClearedAfterReestablishment verifies that restoredAt is cleared
// when an edge accumulates 3+ co-activations post-restore.
func TestRestoredAt_ClearedAfterReestablishment(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("restored-clear")

	src := NewULID()
	dst := NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write a restored edge (simulate via archive value written to live keys).
	now := int32(time.Now().Unix())
	restoreWeight := float32(0.25)
	val := encodeArchiveValue(RelSupports, 0.9, time.Now().Add(-72*time.Hour), now, 1.0, 5, now)
	fwdKey := keys.AssocFwdKey(ws, [16]byte(src), restoreWeight, [16]byte(dst))
	store.db.Set(fwdKey, val[:], nil)
	revKey := keys.AssocRevKey(ws, [16]byte(dst), restoreWeight, [16]byte(src))
	store.db.Set(revKey, val[:], nil)
	var wiBuf [4]byte
	binary.BigEndian.PutUint32(wiBuf[:], math.Float32bits(restoreWeight))
	store.db.Set(keys.AssocWeightIndexKey(ws, [16]byte(src), [16]byte(dst)), wiBuf[:], nil)

	// Update weight 3 times (3 co-activations post-restore).
	for i := 0; i < 3; i++ {
		if err := store.UpdateAssocWeight(ctx, ws, src, dst, restoreWeight+float32(i)*0.01, 1); err != nil {
			t.Fatalf("UpdateAssocWeight[%d]: %v", i, err)
		}
	}

	// Read back and verify restoredAt is cleared.
	edge, found, err := store.getAssocValueFull(ws, src, dst)
	if err != nil || !found {
		t.Fatalf("getAssocValueFull: found=%t, err=%v", found, err)
	}
	if edge.RestoredAt != 0 {
		t.Errorf("restoredAt should be cleared after 3 co-activations, got %v", edge.RestoredAt)
	}
}

// TestDecayAssocWeights_ArchivesStrongEdge verifies that an edge whose
// consolidation score exceeds archiveThreshold is moved to the 0x25 archive
// namespace instead of being clamped to the dynamic floor.
func TestDecayAssocWeights_ArchivesStrongEdge(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("decay-archive")

	src := NewULID()
	dst := NewULID()
	seedEndpoints(t, store, ws, src, dst)

	// Write edge: weight=0.8, will get peakWeight=0.8, coActivationCount=1 seeded.
	// consolidation score = peakWeight(0.8) * coActivationCount(1) / max(daysSince,1)
	// Set lastActivated to 2 days ago so daysSince=2: score = 0.8*1/2 = 0.4 > 0.05 => archive.
	if err := store.WriteAssociation(ctx, ws, src, dst, &Association{
		TargetID:      dst,
		Weight:        0.8,
		RelType:       RelSupports,
		LastActivated: int32(time.Now().Add(-48 * time.Hour).Unix()),
	}); err != nil {
		t.Fatalf("WriteAssociation: %v", err)
	}

	// H=1 day, dt=2 days → ceiling = 0.8*0.25 = 0.2 < minWeight 0.3, so the
	// edge hits the floor branch; archiveThreshold=0.05.
	_, err := store.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.3, 0.05)
	if err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}

	// Edge should be gone from live weight index.
	w, _ := store.GetAssocWeight(ctx, ws, src, dst)
	if w > 0 {
		t.Errorf("live weight should be 0 after archive, got %v", w)
	}

	// Edge should exist in archive (0x25).
	archiveKey := keys.ArchiveAssocKey(ws, [16]byte(src), [16]byte(dst))
	val, closer, err := store.db.Get(archiveKey)
	if err != nil {
		t.Fatalf("archived edge not found in 0x25 namespace: %v", err)
	}
	defer closer.Close()
	if len(val) != 30 {
		t.Fatalf("archive value should be 30 bytes, got %d", len(val))
	}
}
