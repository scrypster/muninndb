package provider

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
)

type PersistedState struct {
	State               State     `json:"state"`
	StatusCode          int       `json:"status_code,omitempty"`
	Reason              string    `json:"reason,omitempty"`
	RetryNotBefore      time.Time `json:"retry_not_before,omitempty"`
	RateLimitUntil      time.Time `json:"rate_limit_until,omitempty"`
	ProviderRetryUntil  time.Time `json:"provider_retry_until,omitempty"`
	ProviderRetryStatus int       `json:"provider_retry_status,omitempty"`
	ProviderRetryReason string    `json:"provider_retry_reason,omitempty"`
	Generation          uint64    `json:"generation,omitempty"`
	UpdatedAt           time.Time `json:"updated_at,omitempty"`
}

type StateStore interface {
	Load(backend BackendID) (PersistedState, bool, error)
	Save(backend BackendID, state PersistedState) error
	Delete(backend BackendID) error
}

func backendHash(backend BackendID) [sha256.Size]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(backend.Endpoint))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(backend.CredentialRef))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(backend.Model))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(backend.Purpose))
	return [sha256.Size]byte(h.Sum(nil))
}

func BackendStorageKey(backend BackendID) []byte {
	digest := backendHash(backend)
	key := make([]byte, 1+sha256.Size)
	key[0] = prefix.ProviderHealth
	copy(key[1:], digest[:])
	return key
}

type PebbleStateStore struct {
	db *pebble.DB
}

func NewPebbleStateStore(db *pebble.DB) *PebbleStateStore {
	if db == nil {
		return nil
	}
	return &PebbleStateStore{db: db}
}

func (s *PebbleStateStore) Load(backend BackendID) (PersistedState, bool, error) {
	if s == nil || s.db == nil {
		return PersistedState{}, false, nil
	}
	raw, closer, err := s.db.Get(BackendStorageKey(backend))
	if errors.Is(err, pebble.ErrNotFound) {
		return PersistedState{}, false, nil
	}
	if err != nil {
		return PersistedState{}, false, err
	}
	cp := append([]byte(nil), raw...)
	if err := closer.Close(); err != nil {
		return PersistedState{}, false, err
	}
	var st PersistedState
	if err := json.Unmarshal(cp, &st); err != nil {
		return PersistedState{}, false, err
	}
	return st, true, nil
}

func (s *PebbleStateStore) Save(backend BackendID, state PersistedState) error {
	if s == nil || s.db == nil {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.db.Set(BackendStorageKey(backend), data, pebble.Sync)
}

func (s *PebbleStateStore) Delete(backend BackendID) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Delete(BackendStorageKey(backend), pebble.Sync)
}

type MemoryStateStore struct {
	mu   sync.RWMutex
	data map[string]PersistedState
}

func NewMemoryStateStore() *MemoryStateStore {
	return &MemoryStateStore{data: make(map[string]PersistedState)}
}

func (s *MemoryStateStore) Load(backend BackendID) (PersistedState, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.data[string(BackendStorageKey(backend))]
	return st, ok, nil
}

func (s *MemoryStateStore) Save(backend BackendID, state PersistedState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[string(BackendStorageKey(backend))] = state
	return nil
}

func (s *MemoryStateStore) Delete(backend BackendID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, string(BackendStorageKey(backend)))
	return nil
}
