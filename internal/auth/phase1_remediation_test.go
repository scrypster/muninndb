package auth_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/prefix"
)

func newRemediationAuthStore(t *testing.T) *auth.Store {
	t.Helper()
	db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatalf("open pebble: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return auth.NewStore(db)
}

func TestSessionTokensUniqueWithinSameSecondAndIndependentRevocation(t *testing.T) {
	store := newRemediationAuthStore(t)
	secret := []byte("session-secret-32-bytes-minimum!")

	tok1, err := auth.NewSessionToken("admin", secret)
	if err != nil {
		t.Fatalf("NewSessionToken 1: %v", err)
	}
	tok2, err := auth.NewSessionToken("admin", secret)
	if err != nil {
		t.Fatalf("NewSessionToken 2: %v", err)
	}
	if tok1 == tok2 {
		t.Fatalf("two tokens minted in the same second collided: %q", tok1)
	}
	if auth.AdminSessionPrincipal(tok1) == auth.AdminSessionPrincipal(tok2) {
		t.Fatal("distinct session tokens produced identical principal keys")
	}

	principal, ok, err := store.RevokeAdminSession(tok1, secret)
	if err != nil || !ok || principal != auth.AdminSessionPrincipal(tok1) {
		t.Fatalf("RevokeAdminSession(tok1) = (%q, %v, %v), want (%q, true, nil)", principal, ok, err, auth.AdminSessionPrincipal(tok1))
	}

	if err := store.ValidateAdminSession(tok1, secret); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("ValidateAdminSession(tok1) = %v, want ErrSessionRevoked", err)
	}
	if err := store.ValidateAdminSession(tok2, secret); err != nil {
		t.Fatalf("ValidateAdminSession(tok2) after revoking tok1 = %v, want nil", err)
	}
}

func TestRevokeAdminSession_RejectsForgedTokensAndPrunesExpired(t *testing.T) {
	store := newRemediationAuthStore(t)
	secret := []byte("session-secret-32-bytes-minimum!")
	now := time.Now().UTC()
	var mu sync.Mutex
	store.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})

	for i := range 1000 {
		forged := fmt.Sprintf("forged-token-%d.deadbeef", i)
		if _, ok, err := store.RevokeAdminSession(forged, secret); ok || err != nil {
			t.Fatalf("forged cookie %q returned (ok=%v, err=%v), want (false, nil)", forged, ok, err)
		}
	}
	if got := store.RevokedAdminSessionCount(); got != 0 {
		t.Fatalf("RevokedAdminSessionCount after 1000 forged cookies = %d, want 0", got)
	}

	shortTok, err := auth.NewSessionTokenWithTTL("admin", secret, 10*time.Second)
	if err != nil {
		t.Fatalf("NewSessionTokenWithTTL: %v", err)
	}
	if _, ok, err := store.RevokeAdminSession(shortTok, secret); !ok || err != nil {
		t.Fatalf("expected valid short-lived token to be revoked, got ok=%v err=%v", ok, err)
	}
	if got := store.RevokedAdminSessionCount(); got != 1 {
		t.Fatalf("RevokedAdminSessionCount = %d, want 1", got)
	}

	mu.Lock()
	now = now.Add(15 * time.Second)
	mu.Unlock()

	if err := store.ValidateAdminSession(shortTok, secret); !errors.Is(err, auth.ErrSessionExpired) {
		t.Fatalf("ValidateAdminSession after expiry = %v, want ErrSessionExpired", err)
	}
	if got := store.RevokedAdminSessionCount(); got != 0 {
		t.Fatalf("expired revoked session was not pruned: count = %d, want 0", got)
	}
}

func TestAdminSessionExpiryAndRevocation_StreamStillAuthorized(t *testing.T) {
	store := newRemediationAuthStore(t)
	if err := store.CreateAdmin("admin", "strong-password-123"); err != nil {
		t.Fatalf("CreateAdmin: %v", err)
	}
	secret := []byte("session-secret-32-bytes-minimum!")
	now := time.Now().UTC()
	var mu sync.Mutex
	store.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})

	tok, err := auth.NewSessionTokenWithTTL("admin", secret, time.Hour)
	if err != nil {
		t.Fatalf("NewSessionTokenWithTTL: %v", err)
	}

	var capturedCtx context.Context
	h := store.AdminAPIMiddleware(secret, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedCtx = r.Context()
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/admin/test", nil)
	req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("initial admin request = %d, want 200", w.Code)
	}
	if err := store.StreamStillAuthorized(capturedCtx, ""); err != nil {
		t.Fatalf("StreamStillAuthorized while valid = %v, want nil", err)
	}

	mu.Lock()
	now = now.Add(2 * time.Hour)
	mu.Unlock()
	if err := store.StreamStillAuthorized(capturedCtx, ""); !errors.Is(err, auth.ErrSessionExpired) {
		t.Fatalf("StreamStillAuthorized after 24h expiry = %v, want ErrSessionExpired", err)
	}

	mu.Lock()
	now = now.Add(-90 * time.Minute)
	mu.Unlock()
	var hookPrincipal, hookReason string
	store.RegisterRevocationHook("test-hook", func(principalKey, reason string) {
		hookPrincipal = principalKey
		hookReason = reason
	})
	if _, ok, err := store.RevokeAdminSession(tok, secret); !ok || err != nil {
		t.Fatalf("RevokeAdminSession returned ok=%v err=%v", ok, err)
	}
	if hookPrincipal != auth.AdminSessionPrincipal(tok) || hookReason != "logout" {
		t.Fatalf("revocation hook got (%q, %q), want (%q, logout)", hookPrincipal, hookReason, auth.AdminSessionPrincipal(tok))
	}
	if err := store.StreamStillAuthorized(capturedCtx, ""); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("StreamStillAuthorized after logout = %v, want ErrSessionRevoked", err)
	}

	replayReq := httptest.NewRequest(http.MethodGet, "/api/admin/test", nil)
	replayReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
	replayW := httptest.NewRecorder()
	h.ServeHTTP(replayW, replayReq)
	if replayW.Code != http.StatusUnauthorized {
		t.Fatalf("replayed logged-out cookie returned %d, want 401", replayW.Code)
	}
}

func TestRevokeAdminSession_PersistsAcrossStoreReopenAndPrunesExpired(t *testing.T) {
	dir := t.TempDir()
	secret := []byte("restart-persistent-secret-32byt!")

	db1, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	store1 := auth.NewStore(db1)
	if err := store1.SetVaultConfig(auth.VaultConfig{Name: "locked", Public: false}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}

	tok, err := auth.NewSessionTokenWithTTL("admin", secret, 2*time.Hour)
	if err != nil {
		t.Fatalf("NewSessionTokenWithTTL: %v", err)
	}
	if _, ok, err := store1.RevokeAdminSession(tok, secret); !ok || err != nil {
		t.Fatalf("RevokeAdminSession returned ok=%v err=%v", ok, err)
	}
	if store1.AdminExists() {
		t.Fatal("revocation key must not fool AdminExists when no admin user exists")
	}
	if err := store1.CreateAdmin("admin", "strong-password-123"); err != nil {
		t.Fatalf("CreateAdmin: %v", err)
	}
	if !store1.AdminExists() {
		t.Fatal("AdminExists returned false after CreateAdmin")
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close db1: %v", err)
	}

	db2, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	defer db2.Close()
	store2 := auth.NewStore(db2)

	if !store2.AdminExists() {
		t.Fatal("AdminExists returned false after reopen")
	}
	if err := store2.ValidateAdminSession(tok, secret); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("ValidateAdminSession after reopen = %v, want ErrSessionRevoked", err)
	}

	adminHandler := store2.AdminAPIMiddleware(secret, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	adminReq := httptest.NewRequest(http.MethodGet, "/api/admin/stats", nil)
	adminReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
	adminW := httptest.NewRecorder()
	adminHandler.ServeHTTP(adminW, adminReq)
	if adminW.Code != http.StatusUnauthorized {
		t.Fatalf("AdminAPIMiddleware after reopen = %d, want 401", adminW.Code)
	}

	bypassHandler := store2.VaultAuthWithAdminBypass(secret, auth.VaultRequest, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	bypassReq := httptest.NewRequest(http.MethodGet, "/api/stats?vault=locked", nil)
	bypassReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
	bypassW := httptest.NewRecorder()
	bypassHandler.ServeHTTP(bypassW, bypassReq)
	if bypassW.Code != http.StatusUnauthorized {
		t.Fatalf("VaultAuthWithAdminBypass after reopen = %d, want 401", bypassW.Code)
	}

	store2.SetClock(func() time.Time { return time.Now().Add(3 * time.Hour) })
	if got := store2.RevokedAdminSessionCount(); got != 0 {
		t.Fatalf("expired durable revocation not pruned: count = %d, want 0", got)
	}
}

type stubWorkflowRegistry struct {
	db      *pebble.DB
	created bool
}

func (r *stubWorkflowRegistry) CreateVaultIfAbsent(_ string, batch *pebble.Batch) (bool, error) {
	if err := batch.Commit(pebble.Sync); err != nil {
		return false, err
	}
	r.created = true
	return true, nil
}

func (r *stubWorkflowRegistry) DeleteVaultIfEmpty(_ string, batch *pebble.Batch, _ func() (func(), error)) (bool, error) {
	if err := batch.Commit(pebble.Sync); err != nil {
		return false, err
	}
	return true, nil
}

func TestWorkflowVaultRetirement_NotifiesRevocationHooks(t *testing.T) {
	db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatalf("open pebble: %v", err)
	}
	defer db.Close()

	store := auth.NewStore(db)
	reg := &stubWorkflowRegistry{db: db}
	now := time.Now().UTC()
	expiry := now.Add(time.Hour)

	const vault = "wf-retire-notify"
	_, capMeta, err := store.CreateWorkflowVault(reg, vault, "wf-cap", now, expiry)
	if err != nil {
		t.Fatalf("CreateWorkflowVault: %v", err)
	}

	var gotPrincipals []string
	var gotReason string
	store.RegisterRevocationHook("wf-test", func(principalKey, reason string) {
		gotPrincipals = append(gotPrincipals, principalKey)
		gotReason = reason
	})

	reclaimed, err := store.ReclaimWorkflowVault(reg, vault, expiry.Add(time.Minute), nil)
	if err != nil {
		t.Fatalf("ReclaimWorkflowVault: %v", err)
	}
	if !reclaimed {
		t.Fatal("expected workflow vault to be reclaimed")
	}
	wantPrincipal := auth.CapabilityPrincipal(capMeta.StorageHash)
	if len(gotPrincipals) != 1 || gotPrincipals[0] != wantPrincipal {
		t.Fatalf("revocation hook notified %v, want [%q]", gotPrincipals, wantPrincipal)
	}
	if gotReason != "vault_retired" {
		t.Fatalf("revocation hook reason = %q, want vault_retired", gotReason)
	}
}

func TestRevokeAdminSession_PersistenceFailureAndFailClosedReads(t *testing.T) {
	secret := []byte("fail-closed-revocation-secret32!")

	t.Run("commit failure returns error without silent success", func(t *testing.T) {
		mem := vfs.NewMem()
		seedDB, err := pebble.Open("", &pebble.Options{FS: mem})
		if err != nil {
			t.Fatalf("open seed pebble: %v", err)
		}
		if err := seedDB.Close(); err != nil {
			t.Fatalf("close seed pebble: %v", err)
		}
		db, err := pebble.Open("", &pebble.Options{FS: mem, ReadOnly: true})
		if err != nil {
			t.Fatalf("open readonly pebble: %v", err)
		}
		defer db.Close()

		store := auth.NewStore(db)
		tok, err := auth.NewSessionTokenWithTTL("admin", secret, 2*time.Hour)
		if err != nil {
			t.Fatalf("NewSessionTokenWithTTL: %v", err)
		}

		principal, ok, revErr := store.RevokeAdminSession(tok, secret)
		if revErr == nil {
			t.Fatal("expected RevokeAdminSession to return persistence error on commit failure")
		}
		if ok {
			t.Fatal("expected ok=false when commit fails")
		}
		if principal != auth.AdminSessionPrincipal(tok) {
			t.Fatalf("principal = %q, want %q", principal, auth.AdminSessionPrincipal(tok))
		}
		if store.RevokedAdminSessionCount() != 0 {
			t.Fatalf("RevokedAdminSessionCount = %d after failed commit, want 0", store.RevokedAdminSessionCount())
		}
	})

	t.Run("malformed revocation record fails closed and is never deleted", func(t *testing.T) {
		db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatalf("open pebble: %v", err)
		}
		defer db.Close()

		tok, err := auth.NewSessionTokenWithTTL("admin", secret, 2*time.Hour)
		if err != nil {
			t.Fatalf("NewSessionTokenWithTTL: %v", err)
		}
		sum := sha256.Sum256([]byte(tok))
		revKey := make([]byte, 18)
		revKey[0] = prefix.AdminUser
		revKey[1] = 0x00
		copy(revKey[2:], sum[:16])
		if err := db.Set(revKey, []byte{0x01, 0x02, 0x03}, pebble.Sync); err != nil {
			t.Fatalf("seed malformed revocation: %v", err)
		}

		store := auth.NewStore(db)
		if !store.IsAdminSessionRevoked(tok) {
			t.Fatal("IsAdminSessionRevoked returned false for malformed revocation record, want true (fail closed)")
		}
		if err := store.ValidateAdminSession(tok, secret); !errors.Is(err, auth.ErrSessionRevoked) {
			t.Fatalf("ValidateAdminSession = %v, want ErrSessionRevoked", err)
		} else if errors.Is(err, auth.ErrSessionLoggedOut) {
			t.Fatalf("malformed revocation record must not report ErrSessionLoggedOut: %v", err)
		}
		if got := store.RevokedAdminSessionCount(); got != 1 {
			t.Fatalf("RevokedAdminSessionCount = %d, want 1", got)
		}

		val, closer, err := db.Get(revKey)
		if err != nil {
			t.Fatalf("malformed revocation key was deleted or unreadable: %v", err)
		}
		gotBytes := append([]byte(nil), val...)
		_ = closer.Close()
		if len(gotBytes) != 3 {
			t.Fatalf("malformed revocation record mutated to len %d, want 3", len(gotBytes))
		}
	})

	t.Run("storage read error fails closed on IsAdminSessionRevoked", func(t *testing.T) {
		var failReads atomic.Bool
		fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
			if failReads.Load() && op.OpKind() == errorfs.OpKindRead && strings.HasSuffix(path, ".sst") {
				return errorfs.ErrInjected
			}
			return nil
		}))
		cache := pebble.NewCache(0)
		defer cache.Unref()
		db, err := pebble.Open("", &pebble.Options{
			FS:     fs,
			Cache:  cache,
			Levels: []pebble.LevelOptions{{FilterPolicy: nil}},
		})
		if err != nil {
			t.Fatalf("open pebble: %v", err)
		}
		defer db.Close()

		loKey := make([]byte, 18)
		loKey[0] = prefix.AdminUser
		loKey[1] = 0x00
		hiKey := make([]byte, 18)
		hiKey[0] = prefix.AdminUser
		hiKey[1] = 0x00
		for i := 2; i < 18; i++ {
			hiKey[i] = 0xFF
		}
		if err := db.Set(loKey, make([]byte, 8), pebble.Sync); err != nil {
			t.Fatalf("seed loKey: %v", err)
		}
		if err := db.Set(hiKey, make([]byte, 8), pebble.Sync); err != nil {
			t.Fatalf("seed hiKey: %v", err)
		}
		if err := db.Flush(); err != nil {
			t.Fatalf("db.Flush: %v", err)
		}

		store := auth.NewStore(db)
		tok, err := auth.NewSessionTokenWithTTL("admin", secret, 2*time.Hour)
		if err != nil {
			t.Fatalf("NewSessionTokenWithTTL tok: %v", err)
		}

		failReads.Store(true)
		revoked := store.IsAdminSessionRevoked(tok)
		valErr := store.ValidateAdminSession(tok, secret)
		failReads.Store(false)

		if !revoked {
			t.Fatal("IsAdminSessionRevoked returned false under storage read error, want true (fail closed)")
		}
		if !errors.Is(valErr, auth.ErrSessionRevoked) {
			t.Fatalf("ValidateAdminSession under read error = %v, want ErrSessionRevoked", valErr)
		}
		if errors.Is(valErr, auth.ErrSessionLoggedOut) {
			t.Fatalf("storage read error must not report ErrSessionLoggedOut: %v", valErr)
		}

		if store.IsAdminSessionRevoked(tok) {
			t.Fatal("IsAdminSessionRevoked returned true on genuine miss after fault cleared")
		}
		if err := store.ValidateAdminSession(tok, secret); err != nil {
			t.Fatalf("ValidateAdminSession after fault cleared = %v, want nil", err)
		}
	})
}
