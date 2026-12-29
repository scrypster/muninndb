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

// ErrKeyNotFound is returned by RevokeAPIKey when the key does not exist.
var ErrKeyNotFound = errors.New("api key not found")

// GenerateAPIKey creates a new API key for the given vault.
// Returns the raw token (shown once) and the key metadata.
// expiresAt is optional; pass nil for a key that never expires.
func (s *Store) GenerateAPIKey(vault, label, mode string, expiresAt *time.Time) (token string, key APIKey, err error) {
	if err = s.refuseNonLeaderWrite(); err != nil {
		return
	}
	if mode != ModeFull && mode != ModeObserve && mode != ModeWrite && mode != ModeAppend {
		err = fmt.Errorf("mode must be %q, %q, %q, or %q", ModeFull, ModeObserve, ModeWrite, ModeAppend)
		return
	}

	release, err := s.BeginVaultUse(vault)
	if err != nil {
		return
	}
	defer release()

	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		err = fmt.Errorf("generate random bytes: %w", err)
		return
	}
	token = "mk_" + base64.RawURLEncoding.EncodeToString(raw)

	h := sha256.Sum256(raw)
	storageHash := h[:16]
	keyID := h[:8]

	key = APIKey{
		ID:          base64.RawURLEncoding.EncodeToString(keyID),
		Vault:       vault,
		Label:       label,
		Mode:        mode,
		CreatedAt:   s.storeNow(),
		StorageHash: storageHash,
		ExpiresAt:   expiresAt,
	}

	if s.v2 != nil {
		err = s.v2.putKey(key, h)
		return
	}
	data, marshalErr := json.Marshal(key)
	if marshalErr != nil {
		err = fmt.Errorf("marshal key: %w", marshalErr)
		return
	}

	batch := s.db.NewBatch()
	if setErr := batch.Set(apiKeyStorageKey(storageHash), data, nil); setErr != nil {
		batch.Close()
		err = setErr
		return
	}
	if setErr := batch.Set(apiKeyVaultIdxKey(vault, keyID), storageHash, nil); setErr != nil {
		batch.Close()
		err = setErr
		return
	}
	err = s.commit(batch)
	batch.Close()
	return
}

// ValidateAPIKey parses the token and returns the associated key metadata.
func (s *Store) ValidateAPIKey(token string) (APIKey, error) {
	const pfx = "mk_"
	if len(token) <= len(pfx) || token[:len(pfx)] != pfx {
		return APIKey{}, fmt.Errorf("invalid token format")
	}
	raw, err := base64.RawURLEncoding.DecodeString(token[len(pfx):])
	if err != nil || len(raw) != 32 {
		return APIKey{}, fmt.Errorf("invalid token encoding")
	}
	h := sha256.Sum256(raw)
	key, err := s.keyByHash(h)
	if err != nil {
		return APIKey{}, fmt.Errorf("invalid key")
	}
	if key.ExpiresAt != nil && s.storeNow().After(*key.ExpiresAt) {
		return APIKey{}, fmt.Errorf("api key has expired")
	}
	if _, err := s.vaults.resolve(key.Vault); err != nil {
		return APIKey{}, ErrKeyNoLongerValid
	}
	return key, nil
}

func (s *Store) keyByHash(h [32]byte) (APIKey, error) {
	if s.v2 != nil {
		return s.v2.keyByHash(h)
	}
	data, closer, err := s.db.Get(apiKeyStorageKey(h[:16]))
	if err != nil {
		return APIKey{}, fmt.Errorf("invalid key")
	}
	defer closer.Close()

	var key APIKey
	if err := json.Unmarshal(data, &key); err != nil {
		return APIKey{}, fmt.Errorf("corrupt key record: %w", err)
	}
	return key, nil
}

// ErrKeyNoLongerValid is returned by APIKeyStillValid for a key that validated
// once and would not validate now.
var ErrKeyNoLongerValid = errors.New("api key is no longer valid")

// APIKeyStillValid reports whether a key that ValidateAPIKey accepted earlier
// would still be accepted now. It is what a long-lived session asks before it
// acts on the key again: a session that authenticated once and never asked
// again would keep its access for as long as it stayed open, whatever happened
// to the key (SEC-23).
//
// It returns ErrKeyNoLongerValid when the key's record is gone (it was
// revoked), when it has expired, or when the record is no longer the one the
// session was opened with — a different vault or mode under the same secret,
// which nothing does today and which must not go unnoticed if something ever
// does.
//
// It reads the key's record from the store every time, on purpose. The store
// is the only thing every path that changes a key goes through: on a cluster
// follower a revocation arrives as a replicated batch applied straight to
// storage, and never passes through this Store's methods, so a validity cache
// invalidated by RevokeAPIKey would stay valid there. The read is one point
// lookup; BenchmarkAPIKeyStillValid measures it.
func (s *Store) APIKeyStillValid(key *APIKey) error {
	if key == nil || len(key.StorageHash) == 0 {
		return ErrKeyNoLongerValid
	}
	current, err := s.currentKey(key)
	if err != nil {
		return ErrKeyNoLongerValid
	}
	if current.ID != key.ID || current.Vault != key.Vault || current.Mode != key.Mode {
		return ErrKeyNoLongerValid
	}
	if _, err := s.vaults.resolve(current.Vault); err != nil {
		return ErrKeyNoLongerValid
	}
	if current.ExpiresAt != nil && s.storeNow().After(*current.ExpiresAt) {
		return ErrKeyNoLongerValid
	}
	return nil
}

func (s *Store) currentKey(key *APIKey) (APIKey, error) {
	if s.v2 != nil {
		return s.v2.currentKey(key)
	}
	data, closer, err := s.db.Get(apiKeyStorageKey(key.StorageHash))
	if err != nil {
		return APIKey{}, ErrKeyNoLongerValid
	}
	defer closer.Close()

	var current APIKey
	if err := json.Unmarshal(data, &current); err != nil {
		return APIKey{}, ErrKeyNoLongerValid
	}
	return current, nil
}

// ListAPIKeys returns all API key metadata for a vault (tokens not included).
func (s *Store) ListAPIKeys(vault string) ([]APIKey, error) {
	if s.v2 != nil {
		return s.v2.listKeys(vault)
	}
	prefix := apiKeyVaultIdxPrefix(vault)
	upper := make([]byte, len(prefix))
	copy(upper, prefix)
	upper[len(upper)-1]++

	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: upper,
	})
	if err != nil {
		return nil, fmt.Errorf("new iter: %w", err)
	}
	defer iter.Close()

	var keys []APIKey
	for iter.First(); iter.Valid(); iter.Next() {
		storageHash := make([]byte, 16)
		copy(storageHash, iter.Value())

		data, closer, err := s.db.Get(apiKeyStorageKey(storageHash))
		if err != nil {
			continue
		}
		var key APIKey
		if jsonErr := json.Unmarshal(data, &key); jsonErr == nil {
			keys = append(keys, key)
		}
		closer.Close()
	}
	return keys, iter.Error()
}

// RevokeAPIKey removes the key with the given display ID from the given vault.
// Returns ErrKeyNotFound if the key does not exist or the ID is invalid.
func (s *Store) RevokeAPIKey(vault, keyID string) error {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	idBytes, err := base64.RawURLEncoding.DecodeString(keyID)
	if err != nil || len(idBytes) != 8 {
		return ErrKeyNotFound
	}

	if s.v2 != nil {
		hash, err := s.v2.revoke(vault, keyID, false)
		if err != nil {
			return err
		}
		s.notifyPrincipalRevoked(APIKeyPrincipal(hash), "api_key_revoked")
		return nil
	}
	idxKey := apiKeyVaultIdxKey(vault, idBytes)
	storageHash, closer, err := s.db.Get(idxKey)
	if err != nil {
		return ErrKeyNotFound
	}
	hash := make([]byte, 16)
	copy(hash, storageHash)
	closer.Close()

	batch := s.db.NewBatch()
	defer batch.Close()
	if err := batch.Delete(apiKeyStorageKey(hash), nil); err != nil {
		return err
	}
	if err := batch.Delete(idxKey, nil); err != nil {
		return err
	}
	if err := s.commit(batch); err != nil {
		return err
	}
	s.notifyPrincipalRevoked(APIKeyPrincipal(hash), "api_key_revoked")
	return nil
}
