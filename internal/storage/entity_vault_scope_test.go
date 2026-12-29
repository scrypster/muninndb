package storage

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// #683: the 0x1F entity record is vault-scoped. Two vaults that mention the
// same entity name own two independent records.

// TestDecrementEntityMentionCount_OrphanCheckIsVaultScoped: the 0x23 reverse
// index is keyed nameHash-then-ws, so an unbounded scan finds every tenant's
// links. If the orphan check used that, a vault's own record could never be
// reclaimed while any other vault still mentioned the name.
func TestDecrementEntityMentionCount_OrphanCheckIsVaultScoped(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	wsA := store.VaultPrefix("orphan-a")
	wsB := store.VaultPrefix("orphan-b")

	require.NoError(t, store.UpsertEntityRecord(ctx, wsA, EntityRecord{
		Name: "Sablewood", Type: "test", Confidence: 1,
	}, "test"))
	// Vault B keeps a live link to the same name. It must not hold vault A's
	// record open.
	require.NoError(t, store.WriteEntityEngramLink(ctx, wsB, NewULID(), "Sablewood"))

	require.NoError(t, store.DecrementEntityMentionCount(ctx, wsA, "Sablewood"))

	got, err := store.GetEntityRecord(ctx, wsA, "Sablewood")
	require.NoError(t, err)
	require.Nil(t, got, "vault A's orphaned record survived because another vault still links the name")
}
