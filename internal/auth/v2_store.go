package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type V2AuthBackend interface {
	DatasetID() [16]byte
	LookupVault(string) ([16]byte, [16]byte, bool)
	Pin(context.Context, policy.Grant) (storage.View, error)
	Submit(context.Context, policy.Grant, storage.Prepared) (storage.Commit, error)
}

type v2Store struct {
	backend V2AuthBackend
	clock   policy.Clock
}

func NewV2Store(backend V2AuthBackend, clock policy.Clock) *Store {
	s := &Store{vaults: VaultAccess{users: make(map[string]vaultUsers)}, revokeHooks: make(map[any]func(principalKey, reason string))}
	s.v2 = &v2Store{backend: backend, clock: clock}
	s.SetClock(func() time.Time { return time.Unix(0, clock.NowUnixNano()).UTC() })
	return s
}

func (s *v2Store) grant(name string) (policy.Grant, error) {
	spec := policy.GrantSpec{Principal: "auth", DatasetID: s.backend.DatasetID(), Mode: policy.ModeAdmin, OpClass: policy.OpAdmin}
	if name != "" {
		var ok bool
		spec.VaultID, spec.Incarnation, ok = s.backend.LookupVault(name)
		if !ok {
			return policy.Grant{}, storage.ErrVaultNotFound
		}
	}
	return policy.IssueGrant(spec)
}

func (s *v2Store) view() (storage.View, error) {
	g, err := s.grant("")
	if err != nil {
		return nil, err
	}
	return s.backend.Pin(context.Background(), g)
}

func (s *v2Store) submit(g policy.Grant, cmd storage.Prepared) error {
	_, err := s.backend.Submit(context.Background(), g, cmd)
	return err
}

func (s *v2Store) submitGlobal(cmd storage.Prepared, err error) error {
	if err != nil {
		return err
	}
	g, err := s.grant("")
	if err != nil {
		return err
	}
	return s.submit(g, cmd)
}

func (s *v2Store) ensureVault(name string) (policy.Grant, error) {
	if !IsValidVaultName(name) {
		return policy.Grant{}, storage.ErrInvalidRequest
	}
	g, err := s.grant(name)
	if !errors.Is(err, storage.ErrVaultNotFound) {
		return g, err
	}
	err = s.submitGlobal(storage.PrepareAuthVault(name, s.clock))
	if err != nil && !errors.Is(err, storage.ErrVaultExists) {
		return policy.Grant{}, err
	}
	return s.grant(name)
}

func (s *v2Store) putConfig(cfg VaultConfig, register bool) error {
	g, err := s.ensureVault(cfg.Name)
	if err != nil {
		return err
	}
	var expiry *time.Time
	if !register && !cfg.Public && IsWorkflowVaultName(cfg.Name) {
		record, _, err := s.config(cfg.Name)
		if err != nil {
			return err
		}
		expiry = record.WorkflowExpiresAt
	}
	cmd, err := storage.PreparePutVaultConfig(codec.VaultConfig{WorkflowExpiresAt: expiry,
		VaultID: g.VaultID(), Name: cfg.Name, Public: cfg.Public, Plasticity: (*codec.PlasticityConfig)(cfg.Plasticity),
	})
	if err != nil {
		return err
	}
	if register {
		batch, err := storage.PrepareBatch(storage.PrepareRegisterVault(cfg.Name), cmd)
		if err != nil {
			return err
		}
		return s.submit(g, batch)
	}
	return s.submit(g, cmd)
}

func readConfig(v storage.View, name string) (VaultRecord, bool, error) {
	row, ok, err := v.GetVaultConfig(name)
	if err != nil || !ok {
		return VaultRecord{}, false, err
	}
	if row.Name != name {
		return VaultRecord{}, false, codec.ErrMalformedPayload
	}
	return VaultRecord{WorkflowExpiresAt: row.WorkflowExpiresAt, VaultConfig: VaultConfig{Name: name, Public: row.Public, Plasticity: (*PlasticityConfig)(row.Plasticity)}}, true, nil
}

func (s *v2Store) config(name string) (VaultRecord, bool, error) {
	v, err := s.view()
	if err != nil {
		return VaultRecord{}, false, err
	}
	defer v.Close()
	return readConfig(v, name)
}

func (s *v2Store) configs() ([]VaultConfig, error) {
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	vaults, err := v.ListVaults()
	if err != nil {
		return nil, err
	}
	var out []VaultConfig
	for _, vault := range vaults {
		record, found, err := readConfig(v, vault.Name)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, record.VaultConfig)
		}
	}
	return out, nil
}

func (s *v2Store) knownVaultNames() ([]string, error) {
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	vaults, err := v.ListVaults()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, vault := range vaults {
		_, found, err := readConfig(v, vault.Name)
		if err != nil {
			return nil, err
		}
		if !found {
			found, err = hasV2Credentials(v, vault.Name)
			if err != nil {
				return nil, err
			}
		}
		if found {
			names = append(names, vault.Name)
		}
	}
	return names, nil
}

func (s *v2Store) renameConfig(from, to string) error {
	g, err := s.grant(from)
	if errors.Is(err, storage.ErrVaultNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok, err := s.config(from); err != nil || !ok {
		return err
	}
	cmd, err := storage.PrepareRenameVault(from, to)
	if err != nil {
		return err
	}
	if err := s.submit(g, cmd); err != nil {
		return fmt.Errorf("rename vault config: commit: %w", err)
	}
	return nil
}

func (s *v2Store) deleteConfig(name string) error {
	g, err := s.grant(name)
	if errors.Is(err, storage.ErrVaultNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.submit(g, storage.PrepareDeleteVaultConfig())
}

func (s *v2Store) createWorkflow(r VaultRecord, label string, now time.Time) (string, Capability, error) {
	token, cap, h, err := newCapability(r.Name, label, ModeFull, "workflow_vault", now, r.WorkflowExpiresAt)
	if err != nil {
		return "", Capability{}, err
	}
	cfg := codec.VaultConfig{Name: r.Name, Plasticity: (*codec.PlasticityConfig)(r.Plasticity), WorkflowExpiresAt: r.WorkflowExpiresAt}
	err = s.submitGlobal(storage.PrepareCreateWorkflowVault(cfg, capabilityRow(cap, h), s.clock))
	if errors.Is(err, storage.ErrVaultExists) {
		err = ErrWorkflowVaultExists
	}
	if err != nil {
		return "", Capability{}, err
	}
	return token, cap, nil
}

func (s *v2Store) retire(name, next string, reclaimAt *time.Time) ([]string, error) {
	g, err := s.grant(name)
	if err != nil {
		return nil, err
	}
	cmd, err := storage.PrepareVaultRetirement(name, next, false, reclaimAt)
	if err != nil {
		return nil, err
	}
	c, err := s.backend.Submit(context.Background(), g, cmd)
	if err != nil {
		return nil, err
	}
	var principals []string
	for _, hash := range c.Result.([]any)[0].([][]byte) {
		principals = append(principals, CapabilityPrincipal(hash))
	}
	return principals, nil
}

func (s *v2Store) canReclaim(name string) (bool, error) {
	g, err := s.grant(name)
	if errors.Is(err, storage.ErrVaultNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	view, err := s.backend.Pin(context.Background(), g)
	if err != nil {
		return false, err
	}
	defer view.Close()
	stats, err := view.Stats()
	if err != nil || stats.Total > 0 {
		return false, err
	}
	keys, err := view.ListAPIKeys(name)
	return len(keys) == 0, err
}
