package storage

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage/keys"
)

func TestListDeletedPreservesOriginalTimeOnRetry(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	ws := store.VaultPrefix("retries")
	deletedAt := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	id, err := store.WriteEngram(ctx, ws, &Engram{
		CreatedAt: deletedAt.Add(-time.Hour), UpdatedAt: deletedAt, State: StateSoftDeleted,
		Concept: "retry", Content: "already deleted",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SoftDelete(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListDeleted(ctx, ws, 1)
	if err != nil || len(rows) != 1 || !rows[0].DeletedAt.Equal(deletedAt) {
		t.Fatalf("retry moved deletion from %s to %v, err=%v", deletedAt, rows, err)
	}
}

func TestListDeletedMixedIndexVersions(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	ws := store.VaultPrefix("mixed")
	deletedAt := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	write := func(ws [8]byte, created, deleted time.Time) ULID {
		t.Helper()
		id, err := store.WriteEngram(ctx, ws, &Engram{
			CreatedAt: created, UpdatedAt: deleted, State: StateSoftDeleted,
			Concept: "past", Content: "historical record",
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	legacy := write(ws, deletedAt.Add(-time.Hour), deletedAt)
	if err := store.db.Set(keys.StateIndexKey(ws, uint8(StateSoftDeleted), legacy), nil, nil); err != nil {
		t.Fatal(err)
	}
	newer := write(ws, deletedAt.Add(-2*time.Hour), deletedAt.Add(time.Minute))
	tied := write(ws, deletedAt.Add(-3*time.Hour), deletedAt)
	write(store.VaultPrefix("other"), deletedAt, deletedAt.Add(time.Hour))
	pinned, snap := store.NewSnapshotContext(ctx)
	defer snap.Close()
	if _, err := store.DeleteEngram(ctx, ws, newer); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListDeleted(pinned, ws, 3)
	if err != nil || len(rows) != 3 || rows[0].ID != newer || rows[1].ID != legacy || !rows[1].DeletedAt.Equal(deletedAt) || rows[2].ID != tied {
		t.Fatalf("expected pinned results ordered by deletion time and ID, got %v, err=%v", rows, err)
	}
}
