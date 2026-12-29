package storage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage/keys"
)

// TestGetContradictionRecords_LegacyValue proves a marker written before the
// value carried a timestamp (bare 16-byte partner ULID) still yields the pair,
// with an UNKNOWN detection time rather than a fabricated one.
func TestGetContradictionRecords_LegacyValue(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ws := store.VaultPrefix("contra-legacy")

	a, b := NewULID(), NewULID()
	if CompareULIDs(a, b) > 0 {
		a, b = b, a
	}
	if err := store.db.Set(keys.ContradictionKey(ws, 0, 0, [16]byte(a)), b[:], nil); err != nil {
		t.Fatalf("legacy set: %v", err)
	}
	if err := store.db.Set(keys.ContradictionKey(ws, 0, 0, [16]byte(b)), a[:], nil); err != nil {
		t.Fatalf("legacy set rev: %v", err)
	}

	recs, err := store.GetContradictionRecords(ctx, ws)
	if err != nil {
		t.Fatalf("records: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if !recs[0].DetectedAt.IsZero() {
		t.Errorf("legacy marker must report an unknown detection time, got %v", recs[0].DetectedAt)
	}
	// The legacy pair must still be visible through the old accessor.
	pairs, err := store.GetContradictions(ctx, ws)
	if err != nil {
		t.Fatalf("pairs: %v", err)
	}
	if len(pairs) != 1 {
		t.Fatalf("GetContradictions = %d, want 1", len(pairs))
	}
}

// BenchmarkDeclaredContradictions measures the forward-association scan that
// finds declared-but-undetected pairs. Association values carry the relation
// type, so this is O(edges) with no way to prefix-filter; the benchmark exists
// so the cost of muninn_contradictions is measured rather than assumed.
func BenchmarkDeclaredContradictions(b *testing.B) {
	dir := b.TempDir()
	db, err := OpenPebble(dir, DefaultOptions())
	if err != nil {
		b.Fatal(err)
	}
	store := NewPebbleStore(db, PebbleStoreConfig{CacheSize: 100})
	b.Cleanup(func() { store.Close() })

	ctx := context.Background()
	ws := store.VaultPrefix("bench-declared")
	const edges = 100_000
	for i := 0; i < edges; i++ {
		src, dst := NewULID(), NewULID()
		rel := RelSupports
		if i%1000 == 0 {
			rel = RelContradicts
		}
		if err := store.WriteAssociation(ctx, ws, src, dst, &Association{
			TargetID: dst, RelType: rel, Weight: 0.5, Confidence: 1, CreatedAt: time.Now(),
		}); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := store.DeclaredContradictions(ctx, ws, 0)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Records) == 0 {
			b.Fatal("expected declared pairs")
		}
	}
}

// vaultEndingIn0xFF derives, deterministically, a vault name whose 8-byte
// SipHash prefix ends in 0xFF. Roughly one vault name in 256 does.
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
