package storage

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func TestEntityStageFailureAndRetry(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	ws := store.VaultPrefix("project")
	id, err := store.WriteEngram(ctx, ws, &Engram{Concept: "app uses database"})
	if err != nil {
		t.Fatal(err)
	}
	stage := EntityStage{Source: "plugin:enrich", Records: []EntityRecord{{Name: "app"}, {Name: "database"}}}
	a, b := keys.EntityNameHash("app"), keys.EntityNameHash("database")
	if bytes.Compare(a[:], b[:]) > 0 {
		a, b = b, a
	}
	pair := keys.CoOccurrenceKey(ws, a, b)
	if err := store.db.Set(pair, []byte{0xc1}, pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyEntityStage(ctx, ws, id, stage); err == nil {
		t.Fatal("accepted an unreadable pair")
	}
	for _, key := range [][]byte{keys.DigestFlagsKey(id), keys.EnrichmentStageRevKey(ws, id), keys.EntityKey(ws, a), keys.EntityEngramLinkKey(ws, id, b), keys.EntityReverseIndexKey(a, ws, id)} {
		if value, err := Get(store.db, key); err != nil || value != nil {
			t.Fatalf("partial write at %x: %x, err=%v", key, value, err)
		}
	}

	if err := store.db.Delete(pair, pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	commitErr := errors.New("lost commit acknowledgement")
	commitResultForTest.Store(store, func(err error) error { return errors.Join(err, commitErr) })
	err = store.ApplyEntityStage(ctx, ws, id, stage)
	commitResultForTest.Delete(store)
	if !errors.Is(err, commitErr) {
		t.Fatalf("lost commit acknowledgement: %v", err)
	}
	if err := store.ApplyEntityStage(ctx, ws, id, stage); err != nil {
		t.Fatal(err)
	}
	checkEntityStageCounts(t, store, ws, 1)
}

func TestEntityStagePreservesExistingLinks(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	for _, vault := range []string{"missing-pair", "existing-pair"} {
		ws := store.VaultPrefix(vault)
		id, err := store.WriteEngram(ctx, ws, &Engram{Concept: "app uses database"})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"App", "database"} {
			if err := store.UpsertEntityRecord(ctx, ws, EntityRecord{Name: name, Type: "custom"}, "inline"); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteEntityEngramLink(ctx, ws, id, name); err != nil {
				t.Fatal(err)
			}
		}
		if vault == "existing-pair" {
			if err := store.IncrementEntityCoOccurrence(ctx, ws, "App", "database"); err != nil {
				t.Fatal(err)
			}
		}
		stage := EntityStage{Source: "replay:enrich", Records: []EntityRecord{{Name: "app", Type: "tool"}, {Name: "database"}}}
		if err := store.ApplyEntityStage(ctx, ws, id, stage); err != nil {
			t.Fatal(err)
		}
		checkEntityStageCounts(t, store, ws, 1)
		app, err := store.GetEntityRecord(ctx, ws, "app")
		if err != nil || app == nil || app.Name != "App" || app.Type != "custom" || app.Source != "inline" {
			t.Fatalf("%s: entity=%+v, err=%v", vault, app, err)
		}
	}
}

func TestEntityStageConcurrentReplay(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	ws := store.VaultPrefix("primary")
	other := store.VaultPrefix("secondary")
	stage := EntityStage{Source: "replay:enrich", Records: []EntityRecord{{Name: "app", Confidence: 0.9}, {Name: "database"}, {Name: " APP ", Confidence: 0.4}}}
	sink := &replSink{}
	var wg sync.WaitGroup
	var ids []ULID
	for range 32 {
		id, err := store.WriteEngram(ctx, ws, &Engram{Concept: "service"})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetDigestFlag(ctx, ws, id, 0x102); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	id, err := store.WriteEngram(ctx, other, &Engram{Concept: "service"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyEntityStage(ctx, other, id, stage); err != nil {
		t.Fatal(err)
	}
	store.repLogAppend = sink.append
	for _, id := range ids {
		for range 4 {
			wg.Go(func() {
				if err := store.ApplyEntityStage(ctx, ws, id, stage); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	if sink.len() != len(ids) {
		t.Fatalf("replicated %d batches for %d engrams", sink.len(), len(ids))
	}
	checkEntityStageCounts(t, store, ws, len(ids))
	checkEntityStageCounts(t, store, other, 1)
	follower := newFreshStore(t, sink.applyToFollower(t))
	checkEntityStageCounts(t, follower, ws, len(ids))
	for _, id := range ids {
		leaderFlags, err := store.GetDigestFlags(ctx, ws, id)
		if err != nil || leaderFlags != 0x102|DigestEntitiesFlag {
			t.Fatalf("leader flags=%#x, want %#x, err=%v", leaderFlags, 0x102|DigestEntitiesFlag, err)
		}
		flags, err := follower.GetDigestFlags(ctx, ws, id)
		if err != nil || flags != legacyDigestEnrichFailed|DigestEntitiesFlag {
			t.Fatalf("replicated flags=%#x, want %#x, err=%v", flags, legacyDigestEnrichFailed|DigestEntitiesFlag, err)
		}
		var names []string
		if err := follower.ScanEngramEntities(ctx, ws, id, func(name string) error { names = append(names, name); return nil }); err != nil || len(names) != 2 {
			t.Fatalf("replicated links=%v, err=%v", names, err)
		}
	}
	app, err := follower.GetEntityRecord(ctx, ws, "app")
	if err != nil || app == nil || app.Confidence != 0.9 || app.Source != stage.Source {
		t.Fatalf("replicated entity=%+v, err=%v", app, err)
	}
}

func checkEntityStageCounts(t *testing.T, s *PebbleStore, ws [8]byte, want int) {
	t.Helper()
	for _, name := range []string{"app", "database"} {
		record, err := s.GetEntityRecord(t.Context(), ws, name)
		if err != nil || record == nil || int(record.MentionCount) != want {
			t.Fatalf("%q=%+v, want %d mentions, err=%v", name, record, want, err)
		}
		links := 0
		if err := s.ScanEntityEngrams(t.Context(), name, func(v [8]byte, _ ULID) error {
			if ws == v {
				links++
			}
			return nil
		}); err != nil || links != want {
			t.Fatalf("%q reverse links=%d, want %d, err=%v", name, links, want, err)
		}
	}
	var counts []int
	if err := s.ScanEntityClusters(t.Context(), ws, 1, func(_, _ string, n int) error { counts = append(counts, n); return nil }); err != nil || len(counts) != 1 || counts[0] != want {
		t.Fatalf("co-occurrence counts=%v, want [%d], err=%v", counts, want, err)
	}
}
