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
	"golang.org/x/crypto/bcrypt"
)

var ErrAdminNotFound = errors.New("admin user not found")

// Store provides auth persistence on top of the shared Pebble database.
type Store struct {
	db     *pebble.DB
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

// CreateAdmin hashes the password and persists the admin user.
func (s *Store) CreateAdmin(username, password string) error {
	if username == "" || username[0] == 0x00 {
		return fmt.Errorf("invalid admin username")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	user := AdminUser{
		Username:  username,
		PassHash:  hash,
		CreatedAt: time.Now(),
	}
	data, err := json.Marshal(user)
	if err != nil {
		return fmt.Errorf("marshal admin: %w", err)
	}
	// Deliberately ungated: CreateAdmin is part of node-local bootstrap, which
	// runs before any cluster role exists (see Store.SetWriteGate). It is
	// replicated so a failover does not lose the admin record.
	return s.set(adminUserKey(username), data)
}

// ValidateAdmin returns nil if username/password are correct.
func (s *Store) ValidateAdmin(username, password string) error {
	data, closer, err := s.db.Get(adminUserKey(username))
	if err != nil {
		return fmt.Errorf("user not found")
	}
	defer closer.Close()

	var user AdminUser
	if err := json.Unmarshal(data, &user); err != nil {
		return fmt.Errorf("corrupt admin record: %w", err)
	}
	if err := bcrypt.CompareHashAndPassword(user.PassHash, []byte(password)); err != nil {
		return fmt.Errorf("invalid password")
	}
	return nil
}

// ChangeAdminPassword updates the password for an existing admin user.
func (s *Store) ChangeAdminPassword(username, newPassword string) error {
	// Cluster single-writer gate (#596). Bootstrap's MUNINN_ADMIN_PASSWORD seed
	// also calls this, but it runs before SetWriteGate is wired, so seeding a
	// node's own admin record at startup is unaffected.
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	key := adminUserKey(username)
	val, closer, err := s.db.Get(key)
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return fmt.Errorf("%w: %s", ErrAdminNotFound, username)
		}
		return fmt.Errorf("read admin user: %w", err)
	}
	var u AdminUser
	if jsonErr := json.Unmarshal(val, &u); jsonErr != nil {
		closer.Close()
		return jsonErr
	}
	closer.Close()
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	u.PassHash = hash
	encoded, err := json.Marshal(u)
	if err != nil {
		return err
	}
	return s.set(key, encoded)
}

// AdminExists returns true if at least one admin user has been created.
func (s *Store) AdminExists() bool {
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{prefixAdminUser},
		UpperBound: []byte{prefixAdminUser + 1},
	})
	if err != nil {
		return false
	}
	defer iter.Close()
	for iter.First(); iter.Valid(); iter.Next() {
		if !bytes.HasPrefix(iter.Key(), adminSessionRevocationPrefix) {
			return true
		}
	}
	return false
}
