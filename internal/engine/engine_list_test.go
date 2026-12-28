package engine

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestListEngramsFilteredPage(t *testing.T) {
	eng, stop := testEnv(t)
	defer stop()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("weather")
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	content := strings.Repeat("north station ", 64)
	vector := make([]float32, 384)
	vector[0] = 1
	write := func(n int, state storage.LifecycleState, confidence float32, tags ...string) {
		t.Helper()
		_, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
			ID: storage.ULID{15: byte(n)}, Concept: "reading", Content: content,
			State: state, Confidence: confidence, Tags: tags,
			CreatedAt: start.Add(time.Duration(n)), LastAccess: start.Add(time.Second - time.Duration(n)),
			Embedding: vector, EmbedDim: storage.Embed384, KeyPoints: []string{"north"},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	write(1, storage.StateActive, .5, "north", "wet")
	write(2, storage.StateActive, .5, "wet", "north")
	write(3, storage.StateActive, .5, "wet", "North")
	write(4, storage.StateArchived, .5, "north", "wet")
	write(5, storage.StateSoftDeleted, .5, "north", "wet")
	write(6, storage.StateActive, .9, "north", "wet")
	for n := 7; n <= 10; n++ {
		write(n, storage.StateActive, .5, "north", "wet")
	}
	write(11, storage.StatePaused, .75, "wet", "north")
	write(12, storage.StateActive, .5, "north", "wet")
	write(13, storage.StateActive, .5, "north", "wet")
	params := ListEngramsParams{
		Vault: "weather", Sort: "created", Limit: 1, Offset: 1,
		Tags: []string{"north", "wet"}, MinConf: .5, MaxConf: .75, Since: start.Add(2), Before: start.Add(13),
	}
	got, err := eng.ListEngrams(ctx, params)
	if err != nil || got.Total != 7 || len(got.Engrams) != 1 {
		t.Fatalf("expected a one-row page of seven matches, got %+v, err=%v", got, err)
	}
	row := got.Engrams[0]
	if row.ID != (storage.ULID{15: 11}) || row.Content != content || !slices.Equal(row.Embedding, vector) || !slices.Equal(row.KeyPoints, []string{"north"}) {
		t.Fatalf("expected the complete paused record, got %+v", row)
	}
	if stamp := eng.store.EngramLastAccessNs(ws, row.ID); stamp != 0 {
		t.Fatalf("listing stamped the access cache at %d", stamp)
	}
	params.Sort, params.Offset, params.Limit = "accessed", 6, math.MaxInt
	got, err = eng.ListEngrams(ctx, params)
	if err != nil || got.Total != 7 || len(got.Engrams) != 1 || got.Engrams[0].ID != (storage.ULID{15: 12}) {
		t.Fatalf("expected the remaining record, got %+v, err=%v", got, err)
	}
	params.State, params.Offset = "archived", -1
	got, err = eng.ListEngrams(ctx, params)
	if err != nil || got.Total != 1 || len(got.Engrams) != 1 || got.Engrams[0].ID != (storage.ULID{15: 4}) {
		t.Fatalf("expected only the archived record, got %+v, err=%v", got, err)
	}
}

func TestListEngramsTiedPages(t *testing.T) {
	eng, stop := testEnv(t)
	defer stop()
	ctx := t.Context()
	ws := eng.store.ResolveVaultPrefix("readings")
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for n := 1; n <= 40; n++ {
		_, err := eng.store.WriteEngram(ctx, ws, &storage.Engram{
			ID: storage.ULID{15: byte(n)}, Concept: "sensor", Content: "reading",
			CreatedAt: start.Add(time.Duration(n % 7)), LastAccess: start.Add(time.Second + time.Duration(n%5)),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, order := range []string{"created", "accessed"} {
		params := ListEngramsParams{Vault: "readings", Sort: order, Limit: 40}
		all, err := eng.ListEngrams(ctx, params)
		if err != nil || len(all.Engrams) != 40 {
			t.Fatalf("%s full list: got %+v, err=%v", order, all, err)
		}
		params.Offset, params.Limit = 1, 3
		page, err := eng.ListEngrams(ctx, params)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != 40 || len(page.Engrams) != params.Limit {
			t.Fatalf("%s page: got %d of %d, want 3 of 40", order, len(page.Engrams), page.Total)
		}
		for i, row := range page.Engrams {
			if want := all.Engrams[params.Offset+i].ID; row.ID != want {
				t.Fatalf("%s page row %d: got %s, want %s from full list", order, i, row.ID, want)
			}
		}
	}
}
