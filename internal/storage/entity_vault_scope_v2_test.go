package storage_test

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/stretchr/testify/require"
)

func TestEntityRecord_VaultsDoNotShareARecord(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	wsA := store.VaultPrefix("scope-a")
	wsB := store.VaultPrefix("scope-b")

	require.NoError(t, store.UpsertEntityRecord(ctx, wsA, storage.EntityRecord{
		Name: "Fenwick Array", Type: "system", Confidence: 0.4,
	}, "test"))
	for range 3 {
		require.NoError(t, store.UpsertEntityRecord(ctx, wsB, storage.EntityRecord{
			Name: "Fenwick Array", Type: "concept", Confidence: 0.9,
		}, "test"))
	}

	recA, err := store.GetEntityRecord(ctx, wsA, "Fenwick Array")
	require.NoError(t, err)
	require.NotNil(t, recA)
	require.EqualValues(t, 1, recA.MentionCount, "vault A absorbed vault B's upserts")
	require.Equal(t, "system", recA.Type, "vault B overwrote vault A's type")
	require.InDelta(t, 0.4, recA.Confidence, 0.0001, "vault B's confidence leaked into vault A")

	recB, err := store.GetEntityRecord(ctx, wsB, "Fenwick Array")
	require.NoError(t, err)
	require.NotNil(t, recB)
	require.EqualValues(t, 3, recB.MentionCount)
	require.Equal(t, "concept", recB.Type)
}

func TestEntityRecord_UnknownInAVaultThatNeverSawIt(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	wsA := store.VaultPrefix("oracle-a")
	wsB := store.VaultPrefix("oracle-b")

	require.NoError(t, store.UpsertEntityRecord(ctx, wsB, storage.EntityRecord{
		Name: "Rookmoor Ledger", Type: "system", Confidence: 1,
	}, "test"))

	got, err := store.GetEntityRecord(ctx, wsA, "Rookmoor Ledger")
	require.NoError(t, err)
	require.Nil(t, got, "a vault answered an existence question about another vault's entity")
}
