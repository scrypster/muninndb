package auth

import (
	"errors"
	"sync"

	"github.com/cockroachdb/pebble"
)

var ErrVaultBusy = errors.New("vault is in use")

const vaultReserved = -1

type vaultUse uint8

const (
	vaultShared vaultUse = iota
	vaultWrite
	vaultReset
)

type vaultUsers struct {
	total   int
	writers int
}

type VaultRegistry interface {
	ResolveVault(name string) ([8]byte, bool, error)
	CommitVaultRegistration(ws [8]byte, name string, batch *pebble.Batch) error
}

type VaultAccess struct {
	mu       sync.Mutex
	users    map[string]vaultUsers
	registry VaultRegistry
}

func (s *Store) BindVaults(registry VaultRegistry) *VaultAccess {
	if s == nil {
		return &VaultAccess{registry: registry, users: make(map[string]vaultUsers)}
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

func (a *VaultAccess) admit(name string, use vaultUse) (func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	users := a.users[name]
	if users.total == vaultReserved {
		return nil, ErrVaultBusy
	}
	switch use {
	case vaultWrite:
		if users.writers == vaultReserved {
			return nil, ErrVaultBusy
		}
		users.writers++
	case vaultReset:
		if users.writers != 0 {
			return nil, ErrVaultBusy
		}
		users.writers = vaultReserved
	}
	users.total++
	a.users[name] = users
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		users := a.users[name]
		users.total--
		if users.total == 0 {
			delete(a.users, name)
			return
		}
		switch use {
		case vaultWrite:
			users.writers--
		case vaultReset:
			users.writers = 0
		}
		a.users[name] = users
	}, nil
}

func (a *VaultAccess) Begin(name string) ([8]byte, func(), error) {
	return a.begin(name, vaultShared)
}

func (a *VaultAccess) BeginWrite(name string) ([8]byte, func(), error) {
	return a.begin(name, vaultWrite)
}

func (a *VaultAccess) BeginReset(name string) ([8]byte, func(), error) {
	return a.begin(name, vaultReset)
}

func (a *VaultAccess) begin(name string, use vaultUse) ([8]byte, func(), error) {
	if name == "" {
		name = "default"
	}
	release, err := a.admit(name, use)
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
		if a.users[name].total != 0 {
			return nil
		}
	}
	for _, name := range names {
		a.users[name] = vaultUsers{total: vaultReserved}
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
