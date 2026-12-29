package storage_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func vaultEndingIn0xFF(t *testing.T) string {
	t.Helper()
	for i := 0; i < 100_000; i++ {
		name := fmt.Sprintf("ff-vault-%d", i)
		ws := keys.VaultPrefix(name)
		if ws[7] == 0xFF {
			return name
		}
	}
	t.Fatal("no vault name with a 0xFF-terminated prefix in 100k candidates")
	return ""
}

func TestFlagContradiction_RecordsDetectionTime(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-detected-at")

	a, b := storage.NewULID(), storage.NewULID()
	before := time.Now().Add(-time.Second)
	if _, err := store.FlagContradiction(ctx, ws, a, b); err != nil {
		t.Fatalf("flag: %v", err)
	}
	after := time.Now().Add(time.Second)

	recs, err := store.GetContradictionRecords(ctx, ws)
	if err != nil {
		t.Fatalf("records: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if recs[0].DetectedAt.IsZero() {
		t.Fatalf("DetectedAt is the zero time")
	}
	if recs[0].DetectedAt.Before(before) || recs[0].DetectedAt.After(after) {
		t.Errorf("DetectedAt = %v, want within [%v,%v]", recs[0].DetectedAt, before, after)
	}
}

func TestFlagContradiction_ReFlagKeepsFirstDetectionTime(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-first-flag")

	a, b := storage.NewULID(), storage.NewULID()
	newly, err := store.FlagContradiction(ctx, ws, a, b)
	if err != nil {
		t.Fatalf("flag: %v", err)
	}
	if !newly {
		t.Fatalf("first flag should report newlyFlagged=true")
	}
	recs, _ := store.GetContradictionRecords(ctx, ws)
	first := recs[0].DetectedAt

	time.Sleep(5 * time.Millisecond)
	newly, err = store.FlagContradiction(ctx, ws, b, a)
	if err != nil {
		t.Fatalf("reflag: %v", err)
	}
	if newly {
		t.Fatalf("second flag reported newlyFlagged=true — the confidence-penalty idempotency guard depends on false")
	}
	recs, _ = store.GetContradictionRecords(ctx, ws)
	if !recs[0].DetectedAt.Equal(first) {
		t.Errorf("DetectedAt moved on re-flag: %v -> %v", first, recs[0].DetectedAt)
	}
}

func TestDeclaredContradictions_FindsUnflaggedLinks(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-declared")

	a, b, c := storage.NewULID(), storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, a, b, c)
	created := time.Now().Truncate(time.Millisecond)

	if err := store.WriteAssociation(ctx, ws, a, b, &storage.Association{
		TargetID: b, RelType: storage.RelContradicts, Weight: 0.9, Confidence: 1, CreatedAt: created,
	}); err != nil {
		t.Fatalf("write contradicts: %v", err)
	}
	if err := store.WriteAssociation(ctx, ws, a, c, &storage.Association{
		TargetID: c, RelType: storage.RelSupports, Weight: 0.9, Confidence: 1, CreatedAt: created,
	}); err != nil {
		t.Fatalf("write supports: %v", err)
	}

	res, err := store.DeclaredContradictions(ctx, ws, 0)
	if err != nil {
		t.Fatalf("declared: %v", err)
	}
	if !res.Complete {
		t.Errorf("Complete = false on a 2-edge vault")
	}
	if len(res.Records) != 1 {
		t.Fatalf("declared = %d, want 1 (only the contradicts edge)", len(res.Records))
	}
	wantA, wantB := a, b
	if storage.CompareULIDs(wantA, wantB) > 0 {
		wantA, wantB = wantB, wantA
	}
	if res.Records[0].A != wantA || res.Records[0].B != wantB {
		t.Errorf("pair = (%s,%s), want (%s,%s)", res.Records[0].A, res.Records[0].B, wantA, wantB)
	}
	if !res.Records[0].DeclaredAt.Equal(created) {
		t.Errorf("DeclaredAt = %v, want %v", res.Records[0].DeclaredAt, created)
	}
}

func TestDeclaredContradictions_DedupesBothDirections(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-declared-dupe")

	a, b := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, a, b)
	early := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	late := time.Now().Truncate(time.Millisecond)
	if err := store.WriteAssociation(ctx, ws, a, b, &storage.Association{
		TargetID: b, RelType: storage.RelContradicts, Weight: 0.9, Confidence: 1, CreatedAt: late,
	}); err != nil {
		t.Fatalf("write ab: %v", err)
	}
	if err := store.WriteAssociation(ctx, ws, b, a, &storage.Association{
		TargetID: a, RelType: storage.RelContradicts, Weight: 0.9, Confidence: 1, CreatedAt: early,
	}); err != nil {
		t.Fatalf("write ba: %v", err)
	}

	res, err := store.DeclaredContradictions(ctx, ws, 0)
	if err != nil {
		t.Fatalf("declared: %v", err)
	}
	if len(res.Records) != 1 {
		t.Fatalf("declared = %d, want 1", len(res.Records))
	}
	if !res.Records[0].DeclaredAt.Equal(early) {
		t.Errorf("DeclaredAt = %v, want the EARLIER declaration %v", res.Records[0].DeclaredAt, early)
	}
}

func TestDeclaredContradictions_ScanCapIsReported(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-declared-cap")

	src := storage.NewULID()
	seedEndpoints(t, store, ws, src)
	for i := 0; i < 5; i++ {
		dst := storage.NewULID()
		seedEndpoints(t, store, ws, dst)
		if err := store.WriteAssociation(ctx, ws, src, dst, &storage.Association{
			TargetID: dst, RelType: storage.RelSupports, Weight: float32(i+1) / 10, Confidence: 1, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	res, err := store.DeclaredContradictions(ctx, ws, 2)
	if err != nil {
		t.Fatalf("declared: %v", err)
	}
	if res.Complete {
		t.Errorf("Complete = true despite a maxScan of 2 over 5 edges")
	}
	if res.Scanned != 2 {
		t.Errorf("Scanned = %d, want 2", res.Scanned)
	}
}

func TestContradictionScans_VaultPrefixEndingIn0xFF(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	name := vaultEndingIn0xFF(t)
	ws := store.VaultPrefix(name)
	if ws[7] != 0xFF {
		t.Fatalf("precondition: ws = %x does not end in 0xFF", ws)
	}

	a, b := storage.NewULID(), storage.NewULID()
	seedEndpoints(t, store, ws, a, b)
	if _, err := store.FlagContradiction(ctx, ws, a, b); err != nil {
		t.Fatalf("flag: %v", err)
	}
	if err := store.WriteAssociation(ctx, ws, a, b, &storage.Association{
		TargetID: b, RelType: storage.RelContradicts, Weight: 0.5, Confidence: 1, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("write assoc: %v", err)
	}

	has, err := store.HasContradictionMarkers(ctx, ws)
	if err != nil {
		t.Fatalf("HasContradictionMarkers: %v", err)
	}
	if !has {
		t.Error("HasContradictionMarkers = false on a vault with a marker written — the recall-side honesty gate is permanently off for this vault")
	}

	recs, err := store.GetContradictionRecords(ctx, ws)
	if err != nil {
		t.Fatalf("GetContradictionRecords: %v", err)
	}
	if len(recs) != 1 {
		t.Errorf("GetContradictionRecords = %d records, want 1", len(recs))
	}

	decl, err := store.DeclaredContradictions(ctx, ws, 0)
	if err != nil {
		t.Fatalf("DeclaredContradictions: %v", err)
	}
	if len(decl.Records) != 1 {
		t.Errorf("DeclaredContradictions = %d records, want 1", len(decl.Records))
	}
}
