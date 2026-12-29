package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"
)

// ErrCapabilityNotFound is returned by RevokeCapability when the cap is absent.
var ErrCapabilityNotFound = errors.New("capability not found")

// errCapabilityNoExpiry enforces that workflow capabilities always carry a TTL
// (part of the RedTeam mitigation: bounded credential lifetime).
var errCapabilityNoExpiry = errors.New("capability requires an ExpiresAt (nil forbidden)")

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
	var h [32]byte
	token, cap, h, err = newCapability(vault, label, mode, origin, s.storeNow(), expiresAt)
	if err == nil {
		err = s.v2.putCapability(cap, h)
	}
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
	return s.v2.capabilityByHash(h)
}

func (s *Store) ListCapabilities(vault string) ([]Capability, error) {
	return s.v2.listCapabilities(vault)
}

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
	hash, err := s.v2.revoke(vault, capID, true)
	if err != nil {
		return err
	}
	s.notifyPrincipalRevoked(CapabilityPrincipal(hash), "capability_revoked")
	return nil
}
