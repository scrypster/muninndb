package provider

import (
	"context"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type V2StateStore struct {
	store *storage.Store
}

var _ StateStore = (*V2StateStore)(nil)

func NewV2StateStore(store *storage.Store, _ policy.Clock) *V2StateStore {
	return &V2StateStore{store: store}
}

func (s *V2StateStore) grant() (policy.Grant, error) {
	return policy.IssueGrant(policy.GrantSpec{Principal: "provider", DatasetID: s.store.DatasetID(), Mode: policy.ModeAdmin, OpClass: policy.OpAdmin})
}

func (s *V2StateStore) Load(backend BackendID) (PersistedState, bool, error) {
	g, err := s.grant()
	if err != nil {
		return PersistedState{}, false, err
	}
	view, err := s.store.Pin(context.Background(), g)
	if err != nil {
		return PersistedState{}, false, err
	}
	defer view.Close()
	row, found, err := view.GetProviderHealth(backendHash(backend))
	if err != nil || !found {
		return PersistedState{}, false, err
	}
	return PersistedState{
		State: State(row.State), StatusCode: row.StatusCode, Reason: row.Reason,
		RetryNotBefore: row.RetryNotBefore, RateLimitUntil: row.RateLimitUntil,
		ProviderRetryUntil: row.ProviderRetryUntil, ProviderRetryStatus: row.ProviderRetryStatus,
		ProviderRetryReason: row.ProviderRetryReason, Generation: row.Generation, UpdatedAt: row.UpdatedAt,
	}, true, nil
}

func (s *V2StateStore) Save(backend BackendID, state PersistedState) error {
	return s.submit(storage.PrepareSetProviderHealth(codec.ProviderHealth{
		BackendID: backendHash(backend), State: uint8(state.State), StatusCode: state.StatusCode, Reason: state.Reason,
		RetryNotBefore: state.RetryNotBefore, RateLimitUntil: state.RateLimitUntil,
		ProviderRetryUntil: state.ProviderRetryUntil, ProviderRetryStatus: state.ProviderRetryStatus,
		ProviderRetryReason: state.ProviderRetryReason, Generation: state.Generation, UpdatedAt: state.UpdatedAt,
	}))
}

func (s *V2StateStore) Delete(backend BackendID) error {
	return s.submit(storage.PrepareDeleteProviderHealth(backendHash(backend)))
}

func (s *V2StateStore) submit(cmd storage.Prepared, err error) error {
	if err != nil {
		return err
	}
	g, err := s.grant()
	if err != nil {
		return err
	}
	_, err = s.store.Submit(context.Background(), g, cmd)
	return err
}
