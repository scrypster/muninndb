package auth

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"golang.org/x/crypto/bcrypt"
)

var ErrAdminNotFound = errors.New("admin user not found")

type Store struct {
	v2           *v2Store
	vaults       VaultAccess
	writeGate    func() error
	clockMu      sync.Mutex
	nowFn        func() time.Time
	revokeHookMu sync.RWMutex
	revokeHooks  map[any]func(principalKey, reason string)
}

func (s *Store) SetClock(fn func() time.Time) {
	s.clockMu.Lock()
	s.nowFn = fn
	s.clockMu.Unlock()
}

func (s *Store) storeNow() time.Time {
	s.clockMu.Lock()
	fn := s.nowFn
	s.clockMu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (s *Store) RegisterRevocationHook(owner any, fn func(principalKey, reason string)) {
	if s == nil || owner == nil {
		return
	}
	s.revokeHookMu.Lock()
	if s.revokeHooks == nil {
		s.revokeHooks = make(map[any]func(principalKey, reason string))
	}
	if fn == nil {
		delete(s.revokeHooks, owner)
	} else {
		s.revokeHooks[owner] = fn
	}
	s.revokeHookMu.Unlock()
}

func (s *Store) notifyPrincipalRevoked(principalKey, reason string) {
	if s == nil || principalKey == "" {
		return
	}
	s.revokeHookMu.RLock()
	if len(s.revokeHooks) == 0 {
		s.revokeHookMu.RUnlock()
		return
	}
	hooks := make([]func(string, string), 0, len(s.revokeHooks))
	for _, fn := range s.revokeHooks {
		hooks = append(hooks, fn)
	}
	s.revokeHookMu.RUnlock()
	for _, fn := range hooks {
		fn(principalKey, reason)
	}
}

func (s *Store) NotifyPrincipalsRevoked(principals []string, reason string) {
	for _, principal := range principals {
		s.notifyPrincipalRevoked(principal, reason)
	}
}

type adminRevocationState uint8

const (
	adminSessionActive adminRevocationState = iota
	adminSessionLoggedOut
	adminSessionRevocationUnavailable
)

func (s *Store) ValidateAdminSession(token string, secret []byte) error {
	now := s.storeNow()
	if _, err := ParseSessionTokenAt(token, secret, now); err != nil {
		return err
	}
	switch s.checkAdminSessionRevocation(token) {
	case adminSessionLoggedOut:
		return ErrSessionLoggedOut
	case adminSessionRevocationUnavailable:
		return ErrSessionRevoked
	default:
		return nil
	}
}

func (s *Store) RevokeAdminSession(token string, secret []byte) (string, bool, error) {
	if s == nil || token == "" {
		return "", false, nil
	}
	now := s.storeNow()
	claims, err := ParseSessionTokenAt(token, secret, now)
	if err != nil {
		return "", false, nil
	}
	hash := adminSessionTokenHash(token)
	principal := AdminSessionPrincipal(token)

	expUnix := claims.ExpiresAt.Unix()

	if err := s.refuseNonLeaderWrite(); err != nil {
		return principal, false, err
	}
	if err := s.v2.revokeSession(hash, now, expUnix); err != nil {
		return principal, false, err
	}
	s.notifyPrincipalRevoked(principal, "logout")
	return principal, true, nil
}

func (s *Store) IsAdminSessionRevoked(token string) bool {
	return s.checkAdminSessionRevocation(token) != adminSessionActive
}

func (s *Store) checkAdminSessionRevocation(token string) adminRevocationState {
	if s == nil || token == "" {
		return adminSessionActive
	}
	hash := adminSessionTokenHash(token)
	nowUnix := s.storeNow().Unix()
	return s.v2.sessionState(hash, nowUnix)
}

func (s *Store) RevokedAdminSessionCount() int {
	if s == nil {
		return 0
	}
	nowUnix := s.storeNow().Unix()
	count, _ := s.v2.revocations(nowUnix)
	return count
}

func validAdminName(name string) bool {
	return name != "" && name[0] != 0
}

func (s *Store) CreateAdmin(username, password string) error {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	if !validAdminName(username) {
		return fmt.Errorf("invalid admin username")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	return s.putAdmin(codec.AdminUser{Username: username, PassHash: hash, CreatedAt: s.storeNow()})
}

func adminFromRow(row codec.AdminUser) AdminUser {
	return AdminUser{Username: row.Username, PassHash: row.PassHash, CreatedAt: row.CreatedAt}
}

func (s *Store) putAdmin(row codec.AdminUser) error {
	return s.v2.submitGlobal(storage.PreparePutAdminUser(row))
}

func (s *Store) readAdmin(name string) (codec.AdminUser, error) {
	if !validAdminName(name) {
		return codec.AdminUser{}, ErrAdminNotFound
	}
	row, found, err := s.v2.admin(name)
	if err != nil {
		return codec.AdminUser{}, err
	}
	if !found {
		return codec.AdminUser{}, ErrAdminNotFound
	}
	return row, nil
}

func (s *Store) GetAdmin(name string) (AdminUser, error) {
	row, err := s.readAdmin(name)
	return adminFromRow(row), err
}

var errInvalidCredentials = errors.New("invalid credentials")

func (s *Store) ValidateAdmin(username, password string) error {
	user, err := s.GetAdmin(username)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			_, _ = bcrypt.GenerateFromPassword(nil, bcrypt.DefaultCost)
		}
		return errInvalidCredentials
	}
	if bcrypt.CompareHashAndPassword(user.PassHash, []byte(password)) != nil {
		return errInvalidCredentials
	}
	return nil
}

func (s *Store) ChangeAdminPassword(username, newPassword string) error {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	row, err := s.readAdmin(username)
	if err != nil {
		return fmt.Errorf("read admin user %q: %w", username, err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	row.PassHash = hash
	return s.putAdmin(row)
}

func (s *Store) DeleteAdmin(name string) error {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	if _, err := s.readAdmin(name); err != nil {
		return err
	}
	return s.v2.submitGlobal(storage.PrepareDeleteAdminUser(name))
}

func (s *Store) ListAdmins() ([]AdminUser, error) {
	return s.v2.listAdmins()
}

func (s *Store) AdminExists() bool {
	admins, _ := s.ListAdmins()
	return len(admins) > 0
}
