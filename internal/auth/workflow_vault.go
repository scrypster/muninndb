package auth

import (
	"errors"
	"time"

	"github.com/scrypster/muninndb/internal/v2/storage"
)

var ErrWorkflowVaultExists = errors.New("workflow vault already exists")

func (s *Store) CreateWorkflowVault(name, label string, now, expiry time.Time) (string, Capability, error) {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return "", Capability{}, err
	}
	if !IsWorkflowVaultName(name) || !expiry.After(now) {
		return "", Capability{}, errors.New("invalid workflow vault name or expiry")
	}

	release := s.vaults.TryReserve(name)
	if release == nil {
		return "", Capability{}, ErrWorkflowVaultExists
	}
	defer release()
	inUse, err := s.VaultNameInUse(name)
	if err != nil {
		return "", Capability{}, err
	}
	if inUse {
		return "", Capability{}, ErrWorkflowVaultExists
	}

	multiUser := true
	record := VaultRecord{
		VaultConfig:       VaultConfig{Name: name, Plasticity: &PlasticityConfig{Preset: "working", MultiUser: &multiUser}},
		WorkflowExpiresAt: &expiry,
	}
	return s.v2.createWorkflow(record, label, now)
}

func (s *Store) HasVaultConfig(name string) (bool, error) {
	if s == nil {
		return false, nil
	}
	_, found, err := s.lookupVaultRecord(name)
	return found, err
}

func (s *Store) VaultNameInUse(name string) (bool, error) {
	configured, err := s.HasVaultConfig(name)
	if configured || err != nil {
		return configured, err
	}
	return s.HasVaultCredentials(name)
}

func (s *Store) HasVaultCredentials(name string) (bool, error) {
	if s == nil {
		return false, nil
	}
	v, err := s.v2.view()
	if err != nil {
		return false, err
	}
	defer v.Close()
	return hasV2Credentials(v, name)
}

func (r VaultRecord) WorkflowExpired(now time.Time) bool {
	return !r.Public && IsWorkflowVaultName(r.Name) && r.WorkflowExpiresAt != nil && !r.WorkflowExpiresAt.IsZero() && now.After(*r.WorkflowExpiresAt)
}

func (s *Store) ReclaimWorkflowVault(name string, now time.Time, beginClear func() (func(), error)) (bool, error) {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return false, err
	}
	release := s.vaults.TryReserve(name)
	if release == nil {
		return false, nil
	}
	defer release()
	record, err := s.GetVaultRecord(name)
	if err != nil {
		return false, err
	}
	if record.Name != name || !record.WorkflowExpired(now) {
		return false, nil
	}
	eligible, err := s.v2.canReclaim(name)
	if err != nil || !eligible {
		return false, err
	}
	if beginClear != nil {
		finish, err := beginClear()
		if err != nil {
			return false, err
		}
		defer finish()
	}
	principals, err := s.v2.retire(name, "", &now)
	if errors.Is(err, storage.ErrConflict) || errors.Is(err, storage.ErrVaultNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.NotifyPrincipalsRevoked(principals, "vault_retired")
	return true, nil
}
