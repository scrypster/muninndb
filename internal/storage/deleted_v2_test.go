package storage_test

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestListDeletedPreservesOriginalTimeOnRetry(t *testing.T) {
	store := newV2Store(t)
	ctx := t.Context()
	ws := store.VaultPrefix("retries")
	deletedAt := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{
		CreatedAt: deletedAt.Add(-time.Hour), UpdatedAt: deletedAt, State: storage.StateSoftDeleted,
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
