package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/stretchr/testify/require"
)

func TestSTO12_BatchWriteAssociationAcceptsSameBatchEngram(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("sto31-batch")

	parent := storage.NewULID()
	seedEndpoints(t, ps, ws, parent)

	child := storage.NewULID()
	batch := ps.NewBatch()
	defer batch.Discard()
	if err := batch.WriteEngram(ctx, ws, &storage.Engram{ID: child, Concept: "child", Content: "child content"}); err != nil {
		t.Fatalf("batch WriteEngram: %v", err)
	}
	if err := batch.WriteAssociation(ctx, ws, child, parent, &storage.Association{
		TargetID: parent, RelType: storage.RelIsPartOf, Weight: 1, Confidence: 1, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("batch WriteAssociation for an engram queued in the same batch must succeed, got %v", err)
	}

	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if w, _ := ps.GetAssocWeight(ctx, ws, child, parent); w == 0 {
		t.Fatal("the atomic child->parent edge was not committed")
	}

	bad := ps.NewBatch()
	defer bad.Discard()
	missing := storage.NewULID()
	require.NoError(t, bad.WriteAssociation(ctx, ws, child, missing, &storage.Association{TargetID: missing, RelType: storage.RelRelatesTo, Weight: .3, Confidence: 1}))
	require.ErrorIs(t, bad.Commit(), storage.ErrDanglingEndpoint)
}
