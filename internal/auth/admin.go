package auth

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"golang.org/x/crypto/bcrypt"
)

var ErrAdminNotFound = errors.New("admin user not found")

type Store struct {
	db     *pebble.DB
	v2     *v2Store
	vaults VaultAccess
	// cluster carries the replication + single-writer seams. Both zero on a
	// standalone server; see cluster.go.
	cluster clusterHooks

	revokedMu       sync.Mutex
	revokedSessions map[[16]byte]int64
	nowFn           func() time.Time

	revokeHookMu sync.RWMutex
	revokeHooks  map[any]func(principalKey, reason string)
}

func NewStore(db *pebble.DB) *Store {
	s := &Store{
		db:              db,
		vaults:          VaultAccess{users: make(map[string]vaultUsers)},
		revokedSessions: make(map[[16]byte]int64),
		revokeHooks:     make(map[any]func(principalKey, reason string)),
	}
	if db != nil {
		s.loadRevokedSessions()
	}
	return s
}

func (s *Store) loadRevokedSessions() {
	if s == nil || s.db == nil {
		return
	}
	nowUnix := s.storeNow().Unix()
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: adminSessionRevocationPrefix,
		UpperBound: adminSessionRevocationUpper,
	})
	if err != nil {
		return
	}
	defer iter.Close()

	var expired [][]byte
	loaded := make(map[[16]byte]int64)
	for iter.First(); iter.Valid(); iter.Next() {
		k := iter.Key()
		v := iter.Value()
		if len(k) != 18 || len(v) != 8 {
			continue
		}
		exp := int64(binary.BigEndian.Uint64(v))
		if nowUnix >= exp {
			expired = append(expired, bytes.Clone(k))
			continue
		}
		var hash [16]byte
		copy(hash[:], k[2:18])
		loaded[hash] = exp
	}
	if err := iter.Error(); err != nil {
		return
	}

	s.revokedMu.Lock()
	if s.revokedSessions == nil {
		s.revokedSessions = make(map[[16]byte]int64, len(loaded))
	}
	for h, exp := range loaded {
		s.revokedSessions[h] = exp
	}
	s.revokedMu.Unlock()

	if len(expired) > 0 {
		batch := s.db.NewBatch()
		for _, k := range expired {
			_ = batch.Delete(k, nil)
		}
		_ = batch.Commit(pebble.NoSync)
		_ = batch.Close()
	}
}

func (s *Store) SetClock(fn func() time.Time) {
	s.revokedMu.Lock()
	s.nowFn = fn
	s.revokedMu.Unlock()
}

func (s *Store) storeNow() time.Time {
	s.revokedMu.Lock()
	fn := s.nowFn
	s.revokedMu.Unlock()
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
	nowUnix := now.Unix()
	expUnix := claims.ExpiresAt.Unix()

	if s.v2 != nil {
		if err := s.refuseNonLeaderWrite(); err != nil {
			return principal, false, err
		}
		if err := s.v2.revokeSession(hash, now, expUnix); err != nil {
			return principal, false, err
		}
		s.notifyPrincipalRevoked(principal, "logout")
		return principal, true, nil
	}
	var expired [][16]byte
	s.revokedMu.Lock()
	for h, exp := range s.revokedSessions {
		if nowUnix >= exp {
			expired = append(expired, h)
		}
	}
	s.revokedMu.Unlock()

	if s.db != nil {
		batch := s.db.NewBatch()
		for _, eh := range expired {
			if err := batch.Delete(adminSessionRevocationKey(eh[:]), nil); err != nil {
				_ = batch.Close()
				return principal, false, fmt.Errorf("delete expired admin session revocation: %w", err)
			}
		}
		var expBuf [8]byte
		binary.BigEndian.PutUint64(expBuf[:], uint64(expUnix))
		if err := batch.Set(adminSessionRevocationKey(hash[:]), expBuf[:], nil); err != nil {
			_ = batch.Close()
			return principal, false, fmt.Errorf("stage admin session revocation: %w", err)
		}
		commitErr := s.commit(batch)
		closeErr := batch.Close()
		if err := errors.Join(commitErr, closeErr); err != nil {
			return principal, false, fmt.Errorf("persist admin session revocation: %w", err)
		}
	}

	s.revokedMu.Lock()
	if s.revokedSessions == nil {
		s.revokedSessions = make(map[[16]byte]int64)
	}
	for _, eh := range expired {
		delete(s.revokedSessions, eh)
	}
	s.revokedSessions[hash] = expUnix
	s.revokedMu.Unlock()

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
	if s.v2 != nil {
		return s.v2.sessionState(hash, nowUnix)
	}

	s.revokedMu.Lock()
	if exp, ok := s.revokedSessions[hash]; ok {
		if nowUnix < exp {
			s.revokedMu.Unlock()
			return adminSessionLoggedOut
		}
		delete(s.revokedSessions, hash)
		if s.db == nil {
			s.revokedMu.Unlock()
			return adminSessionActive
		}
	}
	s.revokedMu.Unlock()

	if s.db == nil {
		return adminSessionActive
	}
	val, closer, err := s.db.Get(adminSessionRevocationKey(hash[:]))
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return adminSessionActive
		}
		return adminSessionRevocationUnavailable
	}
	if len(val) != 8 {
		_ = closer.Close()
		return adminSessionRevocationUnavailable
	}
	exp := int64(binary.BigEndian.Uint64(val))
	if err := closer.Close(); err != nil {
		return adminSessionRevocationUnavailable
	}

	if nowUnix >= exp {
		_ = s.db.Delete(adminSessionRevocationKey(hash[:]), pebble.NoSync)
		return adminSessionActive
	}

	s.revokedMu.Lock()
	if s.revokedSessions == nil {
		s.revokedSessions = make(map[[16]byte]int64)
	}
	s.revokedSessions[hash] = exp
	s.revokedMu.Unlock()
	return adminSessionLoggedOut
}

func (s *Store) RevokedAdminSessionCount() int {
	if s == nil {
		return 0
	}
	nowUnix := s.storeNow().Unix()
	if s.v2 != nil {
		count, _ := s.v2.revocations(nowUnix)
		return count
	}
	if s.db != nil {
		iter, err := s.db.NewIter(&pebble.IterOptions{
			LowerBound: adminSessionRevocationPrefix,
			UpperBound: adminSessionRevocationUpper,
		})
		if err == nil {
			defer iter.Close()
			var expired [][]byte
			active := make(map[[16]byte]int64)
			malformed := 0
			for iter.First(); iter.Valid(); iter.Next() {
				k := iter.Key()
				v := iter.Value()
				if len(k) != 18 || len(v) != 8 {
					malformed++
					continue
				}
				exp := int64(binary.BigEndian.Uint64(v))
				if nowUnix >= exp {
					expired = append(expired, bytes.Clone(k))
					continue
				}
				var hash [16]byte
				copy(hash[:], k[2:18])
				active[hash] = exp
			}
			if iter.Error() == nil {
				if len(expired) > 0 {
					batch := s.db.NewBatch()
					for _, k := range expired {
						_ = batch.Delete(k, nil)
					}
					_ = batch.Commit(pebble.NoSync)
					_ = batch.Close()
				}
				s.revokedMu.Lock()
				s.revokedSessions = active
				count := len(s.revokedSessions) + malformed
				s.revokedMu.Unlock()
				return count
			}
		}
	}

	s.revokedMu.Lock()
	defer s.revokedMu.Unlock()
	for h, exp := range s.revokedSessions {
		if nowUnix >= exp {
			delete(s.revokedSessions, h)
		}
	}
	return len(s.revokedSessions)
}

func validAdminName(name string) bool {
	return name != "" && name[0] != 0
}

func (s *Store) CreateAdmin(username, password string) error {
	if s.v2 != nil {
		if err := s.refuseNonLeaderWrite(); err != nil {
			return err
		}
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
	if s.v2 != nil {
		return s.v2.submitGlobal(storage.PreparePutAdminUser(row))
	}
	data, err := json.Marshal(adminFromRow(row))
	if err != nil {
		return err
	}
	return s.set(adminUserKey(row.Username), data)
}

func (s *Store) readAdmin(name string) (codec.AdminUser, error) {
	if !validAdminName(name) {
		return codec.AdminUser{}, ErrAdminNotFound
	}
	if s.v2 != nil {
		row, found, err := s.v2.admin(name)
		if err != nil {
			return codec.AdminUser{}, err
		}
		if !found {
			return codec.AdminUser{}, ErrAdminNotFound
		}
		return row, nil
	}
	data, closer, err := s.db.Get(adminUserKey(name))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.AdminUser{}, ErrAdminNotFound
	}
	if err != nil {
		return codec.AdminUser{}, err
	}
	defer closer.Close()
	var row codec.AdminUser
	if err := json.Unmarshal(data, &row); err != nil {
		return codec.AdminUser{}, err
	}
	if row.Username != name {
		return codec.AdminUser{}, codec.ErrMalformedPayload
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
	if s.v2 != nil {
		return s.v2.submitGlobal(storage.PrepareDeleteAdminUser(name))
	}
	return s.del(adminUserKey(name))
}

func (s *Store) ListAdmins() ([]AdminUser, error) {
	if s.v2 != nil {
		return s.v2.listAdmins()
	}
	iter, err := s.db.NewIter(&pebble.IterOptions{LowerBound: []byte{prefixAdminUser}, UpperBound: []byte{prefixAdminUser + 1}})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var admins []AdminUser
	for iter.First(); iter.Valid(); iter.Next() {
		if !validAdminName(string(iter.Key()[1:])) {
			continue
		}
		var user AdminUser
		if err := json.Unmarshal(iter.Value(), &user); err != nil {
			return nil, err
		}
		admins = append(admins, user)
	}
	return admins, iter.Error()
}

func (s *Store) AdminExists() bool {
	admins, _ := s.ListAdmins()
	return len(admins) > 0
}
