package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

// TestScanEngrams_ErrorPropagation verifies that ScanEngrams stops iterating and
// returns the error returned by fn, without calling fn for subsequent engrams.
func TestScanEngrams_ErrorPropagation(t *testing.T) {
	dir, err := os.MkdirTemp("", "muninndb-scan-err-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	db, err := OpenPebble(dir, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	store := NewPebbleStore(db, PebbleStoreConfig{CacheSize: 100})
	defer store.Close()
	ws := store.VaultPrefix("scan-test")
	ctx := context.Background()

	// Write 5 engrams.
	for i := 0; i < 5; i++ {
		eng := &Engram{
			Concept: "concept",
			Content: "content",
		}
		if _, err := store.WriteEngram(ctx, ws, eng); err != nil {
			t.Fatalf("WriteEngram[%d]: %v", i, err)
		}
	}

	sentinel := errors.New("stop here")
	var callCount int

	fn := func(_ *Engram) error {
		callCount++
		if callCount == 3 {
			return sentinel
		}
		return nil
	}

	scanErr := store.ScanEngrams(ctx, ws, fn)

	if !errors.Is(scanErr, sentinel) {
		t.Errorf("ScanEngrams returned %v, want sentinel error %v", scanErr, sentinel)
	}

	if callCount != 3 {
		t.Errorf("fn called %d times, want exactly 3 (engrams 4 and 5 must not be visited)", callCount)
	}
}

func TestEngramScanSkipsMalformedRowsAndReadsLegacyData(t *testing.T) {
	store := openTestStore(t)
	ws := store.VaultPrefix("history")
	id := ULID{15: 1}
	created := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	vector := make([]float32, 384)
	vector[0] = 1
	raw, err := erf.Encode(&erf.Engram{
		ID: id, CreatedAt: created, Tags: []string{"history"},
		Embedding: vector, EmbedDim: uint8(Embed384),
		Associations: []erf.Association{{TargetID: [16]byte{15: 3}, Weight: .5, CreatedAt: created}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.db.Set(keys.EngramKey(ws, id), raw, nil); err != nil {
		t.Fatal(err)
	}
	bad := slices.Clone(raw)
	bad[erf.OffsetID+15] = 2
	tags := binary.BigEndian.Uint32(bad[erf.OffsetTagsOff:])
	bad[tags+1] = 0xdb
	binary.BigEndian.PutUint32(bad[tags+2:], 1<<30)
	trailer := len(bad) - erf.TrailerSize
	binary.BigEndian.PutUint32(bad[trailer:], erf.ComputeCRC32(bad[:trailer]))
	if err := store.db.Set(keys.EngramKey(ws, ULID{15: 2}), bad, nil); err != nil {
		t.Fatal(err)
	}
	mismatched := ULID{15: 3}
	if err := store.db.Set(keys.EngramKey(ws, mismatched), raw, nil); err != nil {
		t.Fatal(err)
	}

	scan, err := store.NewEngramScan(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer scan.Close()
	var ids []ULID
	if err := scan.ForEach(func(row EngramFields) { ids = append(ids, row.ID) }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []ULID{id}) {
		t.Fatalf("scan returned %v, want only %s", ids, id)
	}
	if _, err := scan.Read(mismatched); err == nil {
		t.Error("scan read a record stored under another ID")
	}
	if err := store.db.Delete(keys.EngramKey(ws, id), nil); err != nil {
		t.Fatal(err)
	}
	got, err := scan.Read(id)
	if err != nil || !slices.Equal(got.Embedding, vector) || len(got.Associations) != 1 || got.Associations[0].TargetID != (ULID{15: 3}) {
		t.Fatalf("expected original record and inline data from the scan snapshot, got %+v, err=%v", got, err)
	}
}

func TestMismatchedRecordCannotRedirectAnEdit(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	ws := store.VaultPrefix("notes")
	first := ULID{15: 1}
	second := writeTestEngram(t, store, ws, "second", "unchanged")
	raw, err := Get(store.db, keys.EngramKey(ws, second))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.db.Set(keys.EngramKey(ws, first), raw, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Set(keys.MetaKey(ws, first), erf.MetaKeySlice(raw), nil); err != nil {
		t.Fatal(err)
	}
	var ids []ULID
	if err := store.ScanEngrams(ctx, ws, func(row *Engram) error {
		ids = append(ids, row.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []ULID{second}) {
		t.Errorf("scan returned %v, want only %s", ids, second)
	}
	page, err := store.EngramsByCreatedSince(ctx, ws, time.Unix(0, 0), 1, 1)
	if err != nil || len(page) != 0 {
		t.Errorf("page after the only readable record returned %d rows, err = %v", len(page), err)
	}
	work, err := store.PendingEngrams(ctx, 0, 100)
	if err != nil || work.Total != 1 {
		t.Errorf("pending records = %d, err = %v, want one", work.Total, err)
	}
	if _, err := store.GetMetadata(ctx, ws, []ULID{first}); err == nil {
		t.Error("metadata read accepted another ID")
	}
	if err := store.TouchAccess(ctx, ws, first); err == nil {
		t.Error("access update accepted another ID")
	}
	if err := store.UpdateTags(ctx, ws, first, []string{"edited"}); err == nil {
		t.Error("retagging a mismatched record succeeded")
	}
	kept, err := store.GetEngramUncached(ctx, ws, second)
	if err != nil || len(kept.Tags) != 0 {
		t.Fatalf("retagging changed the second record, got %+v, err = %v", kept, err)
	}
}

func TestEngramScanReportsEmbeddingFailures(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	ws := store.VaultPrefix("observations")
	for i := byte(1); i <= 2; i++ {
		_, err := store.WriteEngram(ctx, ws, &Engram{
			ID: ULID{15: i}, CreatedAt: time.Unix(1710000000, 0),
			Concept: "observation", Embedding: make([]float32, 384), EmbedDim: Embed384,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	store.iterFault = func(key []byte, it scanIterator) scanIterator {
		if key[0] == prefix.Embedding {
			return &truncatingIter{scanIterator: it, remaining: 1}
		}
		return nil
	}
	defer func() { store.iterFault = nil }()
	scan, err := store.NewEngramScan(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer scan.Close()
	if _, err := scan.Read(ULID{15: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Read(ULID{15: 2}); !errors.Is(err, errInjectedScan) {
		t.Fatalf("page read lost embedding error: %v", err)
	}
	var delivered int
	err = store.ScanEngrams(ctx, ws, func(*Engram) error {
		delivered++
		return nil
	})
	if !errors.Is(err, errInjectedScan) || delivered != 1 {
		t.Fatalf("full scan delivered %d records with error %v, want 1 and read error", delivered, err)
	}
}
