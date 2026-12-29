package storage_test

import (
	"io"
	"sync"
	"testing"

	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
)

func TestEntityStagePreservesExistingLinks(t *testing.T) {
	ctx := t.Context()
	store := newV2Store(t)
	{
		vault := "existing-pair"
		ws := store.VaultPrefix(vault)
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "app uses database"})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"App", "database"} {
			if err := store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{Name: name, Type: "custom"}, "inline"); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteEntityEngramLink(ctx, ws, id, name); err != nil {
				t.Fatal(err)
			}
		}
		stage := storage.EntityStage{Source: "replay:enrich", Records: []storage.EntityRecord{{Name: "app", Type: "tool"}, {Name: "database"}}}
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
	store := newV2Store(t)
	ws := store.VaultPrefix("primary")
	other := store.VaultPrefix("secondary")
	stage := storage.EntityStage{Source: "replay:enrich", Records: []storage.EntityRecord{{Name: "app", Confidence: 0.9}, {Name: "database"}, {Name: " APP ", Confidence: 0.4}}}

	var wg sync.WaitGroup
	var ids []storage.ULID
	for range 32 {
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "service"})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetDigestFlag(ctx, ws, id, 0x102); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	id, err := store.WriteEngram(ctx, other, &storage.Engram{Concept: "service"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyEntityStage(ctx, other, id, stage); err != nil {
		t.Fatal(err)
	}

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
	checkEntityStageCounts(t, store, ws, len(ids))
	checkEntityStageCounts(t, store, other, 1)
}
func checkEntityStageCounts(t *testing.T, s *v2bridge.Store, ws [8]byte, want int) {
	t.Helper()
	for _, name := range []string{"app", "database"} {
		record, err := s.GetEntityRecord(t.Context(), ws, name)
		if err != nil || record == nil || int(record.MentionCount) != want {
			t.Fatalf("%q=%+v, want %d mentions, err=%v", name, record, want, err)
		}
		links := 0
		if err := s.ScanEntityEngrams(t.Context(), name, func(v [8]byte, _ storage.ULID) error {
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

func TestEntityStageFailureAndRetry(t *testing.T) {
	ctx := t.Context()
	db := v2test.New(t)
	backend := &v2test.Publisher{Store: db}
	store := v2bridge.New(backend, policy.NewSystemClock())
	defer store.Close()
	ws := store.VaultPrefix("retry")
	id := writeRMWFixture(t, store, ws, "app uses database")
	stage := storage.EntityStage{Source: "plugin:enrich", Records: []storage.EntityRecord{{Name: "app"}, {Name: "database"}}}
	backend.BeforeSubmit = func() error { return io.ErrUnexpectedEOF }
	require.ErrorIs(t, store.ApplyEntityStage(ctx, ws, id, stage), io.ErrUnexpectedEOF)
	rec, err := store.GetEntityRecord(ctx, ws, "app")
	require.NoError(t, err)
	require.Nil(t, rec)
	backend.BeforeSubmit = nil
	for range 2 {
		require.NoError(t, store.ApplyEntityStage(ctx, ws, id, stage))
	}
	checkEntityStageCounts(t, store, ws, 1)
}
