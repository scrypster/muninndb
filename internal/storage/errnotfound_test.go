package storage_test

import (
	"context"
	"errors"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
)

// TestErrNotFound_Sentinel pins the contract that "not found" storage errors
// wrap the ErrNotFound sentinel, so callers can use errors.Is instead of
// fragile strings.Contains(err.Error(), "not found") matching.
func TestErrNotFound_Sentinel(t *testing.T) {
	store := newV2Store(t)
	ctx := context.Background()
	ws := store.VaultPrefix("default")

	missing := storage.NewULID()

	if _, err := store.GetEngram(ctx, ws, missing); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("GetEngram(missing): err = %v, want errors.Is(..., ErrNotFound)", err)
	}
	if err := store.UpdateTrust(ctx, ws, missing, storage.TrustVerified); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("UpdateTrust(missing): err = %v, want errors.Is(..., ErrNotFound)", err)
	}
}
