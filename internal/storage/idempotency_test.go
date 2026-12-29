package storage_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPurgeExpiredIdempotency(t *testing.T) {
	s, clock := newDecayStore(t)
	id := writeRMWFixture(t, s, s.VaultPrefix("receipts"), "receipt")
	stale := []string{"stale-1", "stale-2", "stale-3"}
	fresh := []string{"fresh-1", "fresh-2"}
	for _, op := range stale {
		require.NoError(t, s.WriteIdempotency(t.Context(), op, id.String()))
	}
	clock.Advance(2 * time.Hour)
	for _, op := range fresh {
		require.NoError(t, s.WriteIdempotency(t.Context(), op, id.String()))
	}
	deleted, err := s.PurgeExpiredIdempotency(t.Context(), time.Hour)
	require.NoError(t, err)
	require.Equal(t, 3, deleted)
	for _, op := range stale {
		receipt, err := s.CheckIdempotency(t.Context(), op)
		require.NoError(t, err)
		require.Nil(t, receipt)
	}
	for _, op := range fresh {
		receipt, err := s.CheckIdempotency(t.Context(), op)
		require.NoError(t, err)
		require.NotNil(t, receipt)
		require.Equal(t, id.String(), receipt.EngramID)
	}
}
