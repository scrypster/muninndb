package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
)

// ErrCapabilityNotFound is returned by RevokeCapability when the cap is absent.
var ErrCapabilityNotFound = errors.New("capability not found")

// errCapabilityNoExpiry enforces that workflow capabilities always carry a TTL
// (part of the RedTeam mitigation: bounded credential lifetime).
var errCapabilityNoExpiry = errors.New("capability requires an ExpiresAt (nil forbidden)")

// GenerateCapability creates a new cap_ token for the given vault.
// ttl is required (pass a non-nil ExpiresAt); returns the raw token (shown once) and metadata.
func (s *Store) GenerateCapability(vault, label, mode, origin string, expiresAt *time.Time) (token string, cap Capability, err error) {
	if err = s.refuseNonLeaderWrite(); err != nil {
		return
	}
	if mode != ModeFull && mode != ModeObserve && mode != ModeWrite && mode != ModeAppend {
		err = fmt.Errorf("mode must be %q, %q, %q, or %q", ModeFull, ModeObserve, ModeWrite, ModeAppend)
		return
	}
	if expiresAt == nil {
		err = errCapabilityNoExpiry
		return
	}

	release, err := s.BeginVaultUse(vault)
	if err != nil {
		return
	}
	defer release()
	if s.v2 != nil {
		var h [32]byte
		token, cap, h, err = newCapability(vault, label, mode, origin, s.storeNow(), expiresAt)
		if err == nil {
			err = s.v2.putCapability(cap, h)
		}
		return
	}
	batch := s.db.NewBatch()
	defer batch.Close()
	token, cap, err = mintCapability(batch, vault, label, mode, origin, s.storeNow(), expiresAt)
	if err == nil {
		err = s.commit(batch)
	}
	return
}

func mintCapability(batch *pebble.Batch, vault, label, mode, origin string, createdAt time.Time, expiresAt *time.Time) (token string, cap Capability, err error) {
	var h [32]byte
	token, cap, h, err = newCapability(vault, label, mode, origin, createdAt, expiresAt)
	if err != nil {
		return
	}
	storageHash, capID := h[:16], h[:8]
	data, marshalErr := json.Marshal(cap)
	if marshalErr != nil {
		err = fmt.Errorf("marshal capability: %w", marshalErr)
		return
	}

	if err = batch.Set(capabilityStorageKey(storageHash), data, nil); err != nil {
		return
	}
	err = batch.Set(capabilityVaultIdxKey(vault, capID), storageHash, nil)
	return
}

func newCapability(vault, label, mode, origin string, createdAt time.Time, expiresAt *time.Time) (token string, cap Capability, h [32]byte, err error) {
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		err = fmt.Errorf("generate random bytes: %w", err)
		return
	}
	token = "cap_" + base64.RawURLEncoding.EncodeToString(raw)

	h = sha256.Sum256(raw)
	storageHash := h[:16]
	capID := h[:8]

	cap = Capability{
		ID:          base64.RawURLEncoding.EncodeToString(capID),
		Vault:       vault,
		Label:       label,
		Mode:        mode,
		Origin:      origin,
		CreatedAt:   createdAt,
		StorageHash: storageHash,
		ExpiresAt:   expiresAt,
	}

	return
}

// ValidateCapability parses the cap_ token and returns its metadata.
func (s *Store) ValidateCapability(token string) (Capability, error) {
	const pfx = "cap_"
	if len(token) <= len(pfx) || token[:len(pfx)] != pfx {
		return Capability{}, fmt.Errorf("invalid token format")
	}
	raw, err := base64.RawURLEncoding.DecodeString(token[len(pfx):])
	if err != nil || len(raw) != 32 {
		return Capability{}, fmt.Errorf("invalid token encoding")
	}
	h := sha256.Sum256(raw)
	cap, err := s.capabilityByHash(h)
	if err != nil {
		return Capability{}, fmt.Errorf("invalid capability")
	}
	if cap.ExpiresAt == nil || s.storeNow().After(*cap.ExpiresAt) {
		return Capability{}, fmt.Errorf("capability has expired")
	}
	if _, err := s.vaults.resolve(cap.Vault); err != nil {
		return Capability{}, ErrCapabilityNotFound
	}
	return cap, nil
}

func (s *Store) capabilityByHash(h [32]byte) (Capability, error) {
	if s.v2 != nil {
		return s.v2.capabilityByHash(h)
	}
	data, closer, err := s.db.Get(capabilityStorageKey(h[:16]))
	if err != nil {
		return Capability{}, fmt.Errorf("invalid capability")
	}
	defer closer.Close()

	var cap Capability
	if err := json.Unmarshal(data, &cap); err != nil {
		return Capability{}, fmt.Errorf("corrupt capability record: %w", err)
	}
	return cap, nil
}

// ListCapabilities returns all capability metadata for a vault (tokens not included).
func (s *Store) ListCapabilities(vault string) ([]Capability, error) {
	if s.v2 != nil {
		return s.v2.listCapabilities(vault)
	}
	prefix := capabilityVaultIdxPrefix(vault)
	upper := make([]byte, len(prefix))
	copy(upper, prefix)
	upper[len(upper)-1]++

	iter, err := s.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
	if err != nil {
		return nil, fmt.Errorf("new iter: %w", err)
	}
	defer iter.Close()

	var caps []Capability
	for iter.First(); iter.Valid(); iter.Next() {
		storageHash := make([]byte, 16)
		copy(storageHash, iter.Value())
		data, closer, err := s.db.Get(capabilityStorageKey(storageHash))
		if err != nil {
			continue
		}
		var cap Capability
		if jsonErr := json.Unmarshal(data, &cap); jsonErr == nil {
			caps = append(caps, cap)
		}
		closer.Close()
	}
	return caps, iter.Error()
}

// RevokeCapability removes the capability with the given display ID from the vault.
func (s *Store) RevokeCapability(vault, capID string) error {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	idBytes, err := base64.RawURLEncoding.DecodeString(capID)
	if err != nil || len(idBytes) != 8 {
		return ErrCapabilityNotFound
	}
	release, err := s.vaults.admit(vault, vaultShared)
	if err != nil {
		return err
	}
	defer release()
	if s.v2 != nil {
		hash, err := s.v2.revoke(vault, capID, true)
		if err != nil {
			return err
		}
		s.notifyPrincipalRevoked(CapabilityPrincipal(hash), "capability_revoked")
		return nil
	}
	idxKey := capabilityVaultIdxKey(vault, idBytes)
	storageHash, closer, err := s.db.Get(idxKey)
	if err != nil {
		return ErrCapabilityNotFound
	}
	hash := make([]byte, 16)
	copy(hash, storageHash)
	closer.Close()

	batch := s.db.NewBatch()
	defer batch.Close()
	if err := batch.Delete(capabilityStorageKey(hash), nil); err != nil {
		return err
	}
	if err := batch.Delete(idxKey, nil); err != nil {
		return err
	}
	if err := s.commit(batch); err != nil {
		return err
	}
	s.notifyPrincipalRevoked(CapabilityPrincipal(hash), "capability_revoked")
	return nil
}
