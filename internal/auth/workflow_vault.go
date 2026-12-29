package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type WorkflowVaultRegistry interface {
	CreateVaultIfAbsent(name string, batch *pebble.Batch) (bool, error)
	DeleteVaultIfEmpty(name string, batch *pebble.Batch, beginClear func() (func(), error)) (bool, error)
}

var ErrWorkflowVaultExists = errors.New("workflow vault already exists")

func (s *Store) CreateWorkflowVault(registry WorkflowVaultRegistry, name, label string, now, expiry time.Time) (string, Capability, error) {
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
	if s.v2 != nil {
		return s.v2.createWorkflow(record, label, now)
	}
	data, err := json.Marshal(record)
	if err != nil {
		return "", Capability{}, err
	}
	batch := s.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(vaultConfigKey(name), data, nil); err != nil {
		return "", Capability{}, err
	}
	token, cap, err := mintCapability(batch, name, label, ModeFull, "workflow_vault", now, &expiry)
	if err != nil {
		return "", Capability{}, err
	}
	created, err := registry.CreateVaultIfAbsent(name, batch)
	if err != nil {
		return "", Capability{}, err
	}
	if !created {
		return "", Capability{}, ErrWorkflowVaultExists
	}
	return token, cap, nil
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
	if s.v2 != nil {
		v, err := s.v2.view()
		if err != nil {
			return false, err
		}
		defer v.Close()
		return hasV2Credentials(v, name)
	}
	for _, prefix := range [][]byte{apiKeyVaultIdxPrefix(name), capabilityVaultIdxPrefix(name)} {
		present, err := s.hasCredential(prefix)
		if err != nil {
			return false, err
		}
		if present {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) hasCredential(prefix []byte) (bool, error) {
	iter, err := s.db.NewIter(nil)
	if err != nil {
		return false, err
	}
	found := iter.SeekGE(prefix) && bytes.HasPrefix(iter.Key(), prefix)
	return found, iter.Close()
}

func (r VaultRecord) WorkflowExpired(now time.Time) bool {
	return !r.Public && IsWorkflowVaultName(r.Name) && r.WorkflowExpiresAt != nil && !r.WorkflowExpiresAt.IsZero() && now.After(*r.WorkflowExpiresAt)
}

func (s *Store) ReclaimWorkflowVault(registry WorkflowVaultRegistry, name string, now time.Time, beginClear func() (func(), error)) (bool, error) {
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
	if s.v2 != nil {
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
	if keyed, err := s.hasCredential(apiKeyVaultIdxPrefix(name)); err != nil || keyed {
		return false, err
	}

	batch := s.db.NewBatch()
	defer batch.Close()
	principals, err := s.QueueVaultRetirementCollect(batch, name, "")
	if err != nil {
		return false, err
	}
	reclaimed, err := registry.DeleteVaultIfEmpty(name, batch, beginClear)
	if err == nil && reclaimed {
		s.NotifyPrincipalsRevoked(principals, "vault_retired")
	}
	return reclaimed, err
}

func (s *Store) QueueVaultRetirement(batch *pebble.Batch, name, newName string) error {
	_, err := s.QueueVaultRetirementCollect(batch, name, newName)
	return err
}

func (s *Store) QueueVaultRetirementCollect(batch *pebble.Batch, name, newName string) ([]string, error) {
	if s == nil {
		return nil, nil
	}
	if err := s.refuseNonLeaderWrite(); err != nil {
		return nil, err
	}
	if s.v2 != nil {
		return s.v2.retire(name, newName, nil)
	}
	if newName != "" {
		record, found, err := s.lookupVaultRecord(name)
		if err != nil {
			return nil, err
		}
		if found {
			if err := queueVaultConfig(batch, newName, record.VaultConfig); err != nil {
				return nil, err
			}
		}
	}
	if err := batch.Delete(vaultConfigKey(name), nil); err != nil {
		return nil, err
	}
	prefix := capabilityVaultIdxPrefix(name)
	iter, err := s.db.NewIter(nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var revokedPrincipals []string
	for valid := iter.SeekGE(prefix); valid && bytes.HasPrefix(iter.Key(), prefix); valid = iter.Next() {
		hash := iter.Value()
		if len(hash) != 16 || !bytes.Equal(iter.Key(), capabilityVaultIdxKey(name, hash[:8])) {
			return nil, fmt.Errorf("invalid capability index for %q", name)
		}
		key := capabilityStorageKey(hash)
		data, closer, err := s.db.Get(key)
		if err != nil {
			return nil, err
		}
		var cap Capability
		err = json.Unmarshal(data, &cap)
		closer.Close()
		if err != nil || cap.Vault != name || !bytes.Equal(cap.StorageHash, hash) {
			return nil, fmt.Errorf("invalid capability record for %q", name)
		}
		if err := batch.Delete(key, nil); err != nil {
			return nil, err
		}
		if err := batch.Delete(iter.Key(), nil); err != nil {
			return nil, err
		}
		revokedPrincipals = append(revokedPrincipals, CapabilityPrincipal(cap.StorageHash))
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	return revokedPrincipals, nil
}
