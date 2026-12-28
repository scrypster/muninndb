package auth

import (
	"errors"
	"sync"

	"github.com/cockroachdb/pebble"
)

var ErrVaultBusy = errors.New("vault is in use")

const vaultReserved = -1

type VaultRegistry interface {
	ResolveVault(name string) ([8]byte, bool, error)
	CommitVaultRegistration(ws [8]byte, name string, batch *pebble.Batch) error
}

type VaultAccess struct {
	mu       sync.Mutex
	users    map[string]int
	registry VaultRegistry
}

func (s *Store) BindVaults(registry VaultRegistry) *VaultAccess {
	if s == nil {
		return &VaultAccess{registry: registry, users: make(map[string]int)}
	}
	s.vaults.registry = registry
	return &s.vaults
}

func (a *VaultAccess) resolve(name string) ([8]byte, error) {
	if a.registry == nil {
		return [8]byte{}, nil
	}
	ws, _, err := a.registry.ResolveVault(name)
	return ws, err
}

func (a *VaultAccess) admit(name string) (func(), error) {
	a.mu.Lock()
	if a.users[name] == vaultReserved {
		a.mu.Unlock()
		return nil, ErrVaultBusy
	}
	a.users[name]++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.users[name]--
		if a.users[name] == 0 {
			delete(a.users, name)
		}
		a.mu.Unlock()
	}, nil
}

func (a *VaultAccess) Begin(name string) ([8]byte, func(), error) {
	if name == "" {
		name = "default"
	}
	release, err := a.admit(name)
	if err != nil {
		return [8]byte{}, nil, err
	}
	ws, err := a.resolve(name)
	if err != nil {
		release()
		return [8]byte{}, nil, err
	}
	return ws, release, nil
}

func (a *VaultAccess) TryReserve(names ...string) func() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, name := range names {
		if a.users[name] != 0 {
			return nil
		}
	}
	for _, name := range names {
		a.users[name] = vaultReserved
	}
	return func() {
		a.mu.Lock()
		for _, name := range names {
			delete(a.users, name)
		}
		a.mu.Unlock()
	}
}

func (s *Store) BeginVaultUse(name string) (func(), error) {
	_, release, err := s.vaults.Begin(name)
	return release, err
}
