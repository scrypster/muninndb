package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *v2Store) putKey(key APIKey, hash [32]byte) error {
	cmd, err := storage.PreparePutAPIKey(codec.APIKey{
		ID: key.ID, Vault: key.Vault, Label: key.Label, Mode: key.Mode, Prefix: "mk_",
		CreatedAt: key.CreatedAt, ExpiresAt: key.ExpiresAt, StorageHash: key.StorageHash, KeyHash: hash,
	})
	if err != nil {
		return err
	}
	g, err := s.ensureVault(key.Vault)
	if err != nil {
		return err
	}
	return s.submit(g, cmd)
}

func capabilityRow(c Capability, hash [32]byte) codec.Capability {
	return codec.Capability{
		ID: c.ID, Vault: c.Vault, Label: c.Label, Mode: c.Mode, Origin: c.Origin, Prefix: "cap_",
		CreatedAt: c.CreatedAt, ExpiresAt: c.ExpiresAt, StorageHash: c.StorageHash, KeyHash: hash,
	}
}
func (s *v2Store) putCapability(c Capability, hash [32]byte) error {
	cmd, err := storage.PreparePutCapability(capabilityRow(c, hash))
	if err != nil {
		return err
	}
	g, err := s.ensureVault(c.Vault)
	if err != nil {
		return err
	}
	return s.submit(g, cmd)
}

func keyFromRow(row codec.APIKey) APIKey {
	return APIKey{ID: row.ID, Vault: row.Vault, Label: row.Label, Mode: row.Mode, CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt, StorageHash: row.StorageHash}
}

func capabilityFromRow(row codec.Capability) Capability {
	return Capability{ID: row.ID, Vault: row.Vault, Label: row.Label, Mode: row.Mode, Origin: row.Origin, CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt, StorageHash: row.StorageHash}
}

func lookupCredential[T codec.APIKey | codec.Capability](hash [32]byte, lookup func([32]byte) (T, bool, error)) (T, error) {
	var zero T
	row, found, err := lookup(hash)
	if err != nil {
		return zero, err
	}
	if !found {
		row, found, err = lookup(sha256.Sum256(hash[:16]))
		if err != nil {
			return zero, err
		}
		if !found || codec.APIKey(row).Prefix != "" {
			return zero, ErrKeyNoLongerValid
		}
	}
	c := codec.APIKey(row)
	if c.RevokedAt != nil || !bytes.Equal(c.StorageHash, hash[:16]) {
		return zero, ErrKeyNoLongerValid
	}
	return row, nil
}

func (s *v2Store) keyByHash(hash [32]byte) (APIKey, error) {
	v, err := s.view()
	if err != nil {
		return APIKey{}, err
	}
	defer v.Close()
	row, err := lookupCredential(hash, v.GetAPIKeyByHash)
	if err != nil {
		return APIKey{}, err
	}
	return registeredKey(v, row)
}

func registeredKey(v storage.View, row codec.APIKey) (APIKey, error) {
	reg, ok, err := v.GetVaultRegistration(row.Vault)
	if err != nil {
		return APIKey{}, err
	}
	if !ok || reg.ReservedBy != [16]byte{} {
		return APIKey{}, ErrKeyNoLongerValid
	}
	return keyFromRow(row), nil
}

func (s *v2Store) capabilityByHash(hash [32]byte) (Capability, error) {
	v, err := s.view()
	if err != nil {
		return Capability{}, err
	}
	defer v.Close()
	row, err := lookupCredential(hash, v.GetCapabilityByHash)
	return capabilityFromRow(row), err
}

func (s *v2Store) currentKey(key *APIKey) (APIKey, error) {
	if !IsValidVaultName(key.Vault) {
		return APIKey{}, ErrKeyNoLongerValid
	}
	g, err := s.grant(key.Vault)
	if err != nil {
		return APIKey{}, err
	}
	v, err := s.backend.Pin(context.Background(), g)
	if err != nil {
		return APIKey{}, err
	}
	defer v.Close()
	row, found, err := v.GetAPIKey(key.ID)
	if err != nil || !found || row.RevokedAt != nil || !bytes.Equal(row.StorageHash, key.StorageHash) {
		return APIKey{}, ErrKeyNoLongerValid
	}
	return registeredKey(v, row)
}

func (s *v2Store) listKeys(name string) ([]APIKey, error) {
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	rows, err := v.ListAPIKeys(name)
	if errors.Is(err, storage.ErrVaultNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []APIKey
	for _, row := range rows {
		if row.RevokedAt == nil {
			keys = append(keys, keyFromRow(row))
		}
	}
	return keys, nil
}

func (s *v2Store) listCapabilities(name string) ([]Capability, error) {
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	rows, err := v.ListCapabilities(name)
	if errors.Is(err, storage.ErrVaultNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var caps []Capability
	for _, row := range rows {
		if row.RevokedAt == nil {
			caps = append(caps, capabilityFromRow(row))
		}
	}
	return caps, nil
}

func hasV2Credentials(v storage.View, name string) (bool, error) {
	keys, err := v.ListAPIKeys(name)
	if errors.Is(err, storage.ErrVaultNotFound) {
		return false, nil
	}
	if err != nil || len(keys) > 0 {
		return len(keys) > 0, err
	}
	caps, err := v.ListCapabilities(name)
	return len(caps) > 0, err
}

func (s *v2Store) revoke(name, id string, capability bool) ([]byte, error) {
	missing := ErrKeyNotFound
	if capability {
		missing = ErrCapabilityNotFound
	}
	if !IsValidVaultName(name) {
		return nil, missing
	}
	g, err := s.grant(name)
	if errors.Is(err, storage.ErrVaultNotFound) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	v, err := s.backend.Pin(context.Background(), g)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	var row codec.APIKey
	var found bool
	if capability {
		var c codec.Capability
		c, found, err = v.GetCapability(id)
		row = codec.APIKey(c)
	} else {
		row, found, err = v.GetAPIKey(id)
	}
	if err != nil {
		return nil, err
	}
	if !found || row.Vault != name {
		return nil, missing
	}
	var cmd storage.Prepared
	if capability {
		cmd, err = storage.PrepareDeleteCapability(id)
	} else {
		cmd, err = storage.PrepareDeleteAPIKey(id)
	}
	if err != nil {
		return nil, err
	}
	return row.StorageHash, s.submit(g, cmd)
}
