package rest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/index/fts"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/replication"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

type realRESTEnv struct {
	authBackend *v2test.Publisher
	srv         *Server
	eng         *engine.Engine
	db          *v2.Store
	pstore      *v2bridge.Store
	authStore   *auth.Store
	reg         *stream.Registry
	secret      []byte
}

func newRealRESTEnv(t *testing.T, publicDefault bool) *realRESTEnv {
	t.Helper()
	dir := t.TempDir()
	db := v2test.Open(t, v2.Options{Path: dir + "/pebble"})
	pstore := v2bridge.New(db, policy.NewSystemClock())
	t.Cleanup(func() { _ = pstore.Close() })
	authBackend := &v2test.Publisher{Store: db}
	authStore := auth.NewV2Store(authBackend, policy.NewSystemClock())
	if err := authStore.CreateAdmin("admin", "admin-password-123"); err != nil {
		t.Fatalf("CreateAdmin: %v", err)
	}
	if err := authStore.SetVaultConfig(auth.VaultConfig{Name: "default", Public: publicDefault}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}
	ftsIdx := fts.NewV2Index(pstore)
	hnswReg := hnswpkg.NewV2Registry(pstore, nil)
	embedder := activation.NewNoopEmbedder()
	triggers := trigger.New(pstore, trigger.NewFTSAdapter(ftsIdx), nil, embedder)
	trigCtx, trigCancel := context.WithCancel(context.Background())
	go triggers.Start(trigCtx)
	t.Cleanup(trigCancel)
	eng := engine.NewEngine(engine.EngineConfig{
		Store:            pstore,
		AuthStore:        authStore,
		FTSIndex:         ftsIdx,
		ActivationEngine: activation.New(pstore, activation.NewFTSAdapter(ftsIdx), activation.NewHNSWAdapter(hnswReg), embedder),
		TriggerSystem:    triggers,
		Embedder:         embedder,
		HNSWRegistry:     hnswReg,
	})
	t.Cleanup(eng.Stop)

	secret := []byte("rest-remediation-secret-32-byte!")
	reg := stream.NewRegistry(stream.DefaultConfig())
	srv := NewServer("127.0.0.1:0", NewEngineWrapper(eng, hnswReg), authStore, secret, nil, EmbedInfo{}, EnrichInfo{}, nil, dir, nil)
	t.Cleanup(func() { _ = srv.Close() })
	srv.SetStreamRegistry(reg)
	return &realRESTEnv{authBackend: authBackend,
		srv: srv,
		eng: eng,

		db: db, pstore: pstore,
		authStore: authStore,
		reg:       reg,
		secret:    secret,
	}
}

type flushHookResponseWriter struct {
	http.ResponseWriter
	onFlush func()
}

func (f *flushHookResponseWriter) Flush() {
	if fl, ok := f.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
	if f.onFlush != nil {
		f.onFlush()
	}
}

func (f *flushHookResponseWriter) Unwrap() http.ResponseWriter {
	return f.ResponseWriter
}

func extractSSEErrorData(t *testing.T, body string) (string, map[string]string) {
	t.Helper()
	lines := strings.Split(body, "\n")
	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "event: error" {
			for j := i + 1; j < len(lines) && strings.TrimSpace(lines[j]) != ""; j++ {
				if raw, ok := strings.CutPrefix(lines[j], "data: "); ok {
					var parsed map[string]string
					if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
						t.Fatalf("unmarshal SSE error data %q: %v", raw, err)
					}
					return raw, parsed
				}
			}
		}
	}
	t.Fatalf("no event: error frame found in SSE body %q", body)
	return "", nil
}

func TestRESTAdminClusterEvents_RevokedOnLogoutAndExpiry(t *testing.T) {
	const wantLogoutWire = `{"error":"admin session logged out","reason":"logout"}`

	t.Run("logout immediately drops open cluster events stream and blocks replay", func(t *testing.T) {
		env := newRealRESTEnv(t, false)
		env.srv.SetCoordinator(newTestCoordinator(t))
		tok, err := auth.NewSessionToken("admin", env.secret)
		if err != nil {
			t.Fatalf("NewSessionToken: %v", err)
		}

		ts := httptest.NewServer(env.srv.Handler())
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/admin/cluster/events", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /api/admin/cluster/events: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/admin/cluster/events = %d, want 200", resp.StatusCode)
		}

		done := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var out strings.Builder
			for sc.Scan() {
				out.WriteString(sc.Text())
				out.WriteByte('\n')
			}
			done <- out.String()
		}()

		start := time.Now()
		if _, ok, err := env.authStore.RevokeAdminSession(tok, env.secret); !ok || err != nil {
			t.Fatalf("RevokeAdminSession returned ok=%v err=%v", ok, err)
		}
		select {
		case body := <-done:
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("cluster events revocation took %v, want <500ms", time.Since(start))
			}
			raw, parsed := extractSSEErrorData(t, body)
			if raw != wantLogoutWire {
				t.Fatalf("hook-schedule logout SSE payload = %s, want %s", raw, wantLogoutWire)
			}
			if parsed["reason"] != "logout" || strings.Count(raw, "logout") != 1 {
				t.Fatalf("unexpected logout payload: %s", raw)
			}
		case <-time.After(time.Second):
			t.Fatal("/api/admin/cluster/events did not close on logout")
		}

		replayReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/admin/cluster/events", nil)
		replayReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
		replayResp, err := ts.Client().Do(replayReq)
		if err != nil {
			t.Fatalf("replay GET: %v", err)
		}
		replayResp.Body.Close()
		if replayResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("replayed logged-out cookie on /api/admin/cluster/events = %d, want 401", replayResp.StatusCode)
		}
	})

	t.Run("logout between commit and notify matches hook payload on keepalive and entry check", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			keepalive time.Duration
			triggerCh bool
		}{
			{name: "keepalive wins before notify", keepalive: 10 * time.Millisecond},
			{name: "replication notify wins before notify", keepalive: time.Minute, triggerCh: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := newRealRESTEnv(t, false)
				coord := newTestCoordinator(t)
				env.srv.SetCoordinator(coord)
				env.srv.sseKeepalive = tc.keepalive

				tok, err := auth.NewSessionToken("admin", env.secret)
				if err != nil {
					t.Fatalf("NewSessionToken: %v", err)
				}

				committed := make(chan struct{})
				releaseReplicator := make(chan struct{})
				var once sync.Once
				env.authBackend.AfterCommit = func() {
					once.Do(func() { close(committed) })
					<-releaseReplicator
				}

				ts := httptest.NewServer(env.srv.Handler())
				defer ts.Close()

				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/admin/cluster/events", nil)
				req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatalf("GET /api/admin/cluster/events: %v", err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, want 200", resp.StatusCode)
				}

				done := make(chan string, 1)
				go func() {
					sc := bufio.NewScanner(resp.Body)
					var out strings.Builder
					for sc.Scan() {
						out.WriteString(sc.Text())
						out.WriteByte('\n')
					}
					done <- out.String()
				}()

				revokeDone := make(chan error, 1)
				go func() {
					_, ok, revErr := env.authStore.RevokeAdminSession(tok, env.secret)
					if revErr != nil {
						revokeDone <- revErr
						return
					}
					if !ok {
						revokeDone <- fmt.Errorf("RevokeAdminSession returned ok=false")
						return
					}
					revokeDone <- nil
				}()

				select {
				case <-committed:
				case <-time.After(2 * time.Second):
					close(releaseReplicator)
					t.Fatal("RevokeAdminSession did not reach replicator hook after commit")
				}

				if tc.triggerCh {
					if _, err := coord.RepLog().Append(replication.OpSet, []byte("post-logout-entry"), []byte("v")); err != nil {
						close(releaseReplicator)
						t.Fatalf("RepLog.Append: %v", err)
					}
				}

				select {
				case body := <-done:
					if strings.Contains(body, "post-logout-entry") {
						close(releaseReplicator)
						t.Fatalf("post-commit entry leaked after logout: %q", body)
					}
					raw, parsed := extractSSEErrorData(t, body)
					if raw != wantLogoutWire {
						close(releaseReplicator)
						t.Fatalf("CheckAuth-schedule logout SSE payload = %s, want exact match %s", raw, wantLogoutWire)
					}
					if parsed["reason"] != "logout" || strings.Count(raw, "logout") != 1 {
						close(releaseReplicator)
						t.Fatalf("unexpected logout payload: %s", raw)
					}
				case <-time.After(2 * time.Second):
					close(releaseReplicator)
					t.Fatal("/api/admin/cluster/events did not close between commit and notify")
				}

				close(releaseReplicator)
				select {
				case err := <-revokeDone:
					if err != nil {
						t.Fatalf("RevokeAdminSession: %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("RevokeAdminSession did not finish after releasing replicator")
				}
			})
		}
	})

	t.Run("logout during CancelByPrincipal unlock-to-cancel window never emits shutdown", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			keepalive time.Duration
			mode      string
		}{
			{name: "notification check", keepalive: time.Minute, mode: "notify"},
			{name: "keepalive check", keepalive: 10 * time.Millisecond, mode: "keepalive"},
			{name: "mid-batch entry 2 check after entry 1", keepalive: time.Minute, mode: "mid_batch"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := newRealRESTEnv(t, false)
				coord := newTestCoordinator(t)
				env.srv.SetCoordinator(coord)
				env.srv.sseKeepalive = tc.keepalive

				tok, err := auth.NewSessionToken("admin", env.secret)
				if err != nil {
					t.Fatalf("NewSessionToken: %v", err)
				}
				wantPrincipal := auth.AdminSessionPrincipal(tok)

				paused := make(chan struct{})
				release := make(chan struct{})
				var pauseOnce sync.Once
				restoreHook := stream.SetCancelByPrincipalBeforeCancelHookForTesting(func(principalKey, reason string) {
					if principalKey == wantPrincipal && reason == "logout" {
						pauseOnce.Do(func() { close(paused) })
						<-release
					}
				})
				var releaseOnce sync.Once
				releaseCancel := func() { releaseOnce.Do(func() { close(release) }) }
				defer func() {
					releaseCancel()
					restoreHook()
				}()

				revokeDone := make(chan error, 1)
				startRevoke := func() {
					go func() {
						_, ok, revErr := env.authStore.RevokeAdminSession(tok, env.secret)
						if revErr != nil {
							revokeDone <- revErr
							return
						}
						if !ok {
							revokeDone <- fmt.Errorf("RevokeAdminSession returned ok=false")
							return
						}
						revokeDone <- nil
					}()
				}

				var handler http.Handler = env.srv.Handler()
				if tc.mode == "mid_batch" || tc.mode == "keepalive" {
					base := handler
					var flushCount atomic.Int32
					handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						fw := &flushHookResponseWriter{
							ResponseWriter: w,
							onFlush: func() {
								if flushCount.Add(1) == 2 {
									startRevoke()
									select {
									case <-paused:
									case <-time.After(5 * time.Second):
									}
								}
							},
						}
						base.ServeHTTP(fw, r)
					})
				}

				ts := httptest.NewServer(handler)
				defer ts.Close()

				if tc.mode == "mid_batch" {
					if _, err := coord.RepLog().Append(replication.OpSet, []byte("mid-batch-entry-1"), []byte("v1")); err != nil {
						t.Fatalf("RepLog.Append 1: %v", err)
					}
				}

				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/admin/cluster/events", nil)
				req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatalf("GET /api/admin/cluster/events: %v", err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, want 200", resp.StatusCode)
				}

				done := make(chan string, 1)
				go func() {
					sc := bufio.NewScanner(resp.Body)
					var out strings.Builder
					for sc.Scan() {
						out.WriteString(sc.Text())
						out.WriteByte('\n')
					}
					done <- out.String()
				}()

				switch tc.mode {
				case "notify":
					startRevoke()
					select {
					case <-paused:
					case <-time.After(5 * time.Second):
						t.Fatal("CancelByPrincipal did not pause before context cancellation")
					}
					if _, err := coord.RepLog().Append(replication.OpSet, []byte("unlock-window-entry"), []byte("v")); err != nil {
						t.Fatalf("RepLog.Append: %v", err)
					}
				case "keepalive":
					select {
					case <-paused:
					case <-time.After(5 * time.Second):
						t.Fatal("CancelByPrincipal did not pause before context cancellation")
					}
				case "mid_batch":
					if _, err := coord.RepLog().Append(replication.OpSet, []byte("mid-batch-entry-2"), []byte("v2")); err != nil {
						t.Fatalf("RepLog.Append 2: %v", err)
					}
				}

				select {
				case body := <-done:
					if strings.Contains(body, "event: shutdown") {
						t.Fatalf("logout during unlock-to-cancel window emitted shutdown frame: %q", body)
					}
					if tc.mode == "notify" && strings.Contains(body, "unlock-window-entry") {
						t.Fatalf("post-logout entry leaked: %q", body)
					}
					if tc.mode == "mid_batch" {
						if !strings.Contains(body, "mid-batch-entry-1") {
							t.Fatalf("expected entry 1 before logout, got %q", body)
						}
						if strings.Contains(body, "mid-batch-entry-2") {
							t.Fatalf("entry 2 leaked after logout: %q", body)
						}
					}
					raw, parsed := extractSSEErrorData(t, body)
					if raw != wantLogoutWire {
						t.Fatalf("unlock-to-cancel logout SSE payload = %s, want %s", raw, wantLogoutWire)
					}
					if parsed["reason"] != "logout" {
						t.Fatalf("unexpected logout payload: %s", raw)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("/api/admin/cluster/events did not close during CancelByPrincipal unlock-to-cancel window")
				}

				releaseCancel()
				select {
				case err := <-revokeDone:
					if err != nil {
						t.Fatalf("RevokeAdminSession: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("RevokeAdminSession did not finish after releasing cancel hook")
				}
			})
		}
	})

	t.Run("24h session expiry drops live cluster events stream", func(t *testing.T) {
		env := newRealRESTEnv(t, false)
		env.srv.SetCoordinator(newTestCoordinator(t))
		env.srv.sseKeepalive = 15 * time.Millisecond

		now := time.Now().UTC()
		var mu sync.Mutex
		env.authStore.SetClock(func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		})
		tok, err := auth.NewSessionTokenWithTTL("admin", env.secret, 24*time.Hour)
		if err != nil {
			t.Fatalf("NewSessionTokenWithTTL: %v", err)
		}

		ts := httptest.NewServer(env.srv.Handler())
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/admin/cluster/events", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /api/admin/cluster/events: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		done := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var out strings.Builder
			for sc.Scan() {
				out.WriteString(sc.Text())
				out.WriteByte('\n')
			}
			done <- out.String()
		}()

		mu.Lock()
		now = now.Add(25 * time.Hour)
		mu.Unlock()

		select {
		case body := <-done:
			raw, parsed := extractSSEErrorData(t, body)
			if parsed["reason"] != "session_expired" {
				t.Fatalf("expiry SSE payload = %s, want reason=session_expired", raw)
			}
			if parsed["error"] != auth.ErrSessionExpired.Error() {
				t.Fatalf("expiry SSE error = %q, want %q", parsed["error"], auth.ErrSessionExpired.Error())
			}
		case <-time.After(time.Second):
			t.Fatal("/api/admin/cluster/events did not close on 24h expiry")
		}
	})

	t.Run("storage read failure emits auth_revoked distinct from logout and expiry", func(t *testing.T) {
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

		authStore := auth.NewStore(db)
		if err := authStore.CreateAdmin("admin", "admin-password-123"); err != nil {
			t.Fatalf("CreateAdmin: %v", err)
		}
		secret := []byte("rest-storage-err-secret-32-byte!")
		tok, err := auth.NewSessionTokenWithTTL("admin", secret, 2*time.Hour)
		if err != nil {
			t.Fatalf("NewSessionTokenWithTTL: %v", err)
		}

		reg := stream.NewRegistry(stream.DefaultConfig())
		srv := NewServer("127.0.0.1:0", nil, authStore, secret, nil, EmbedInfo{}, EnrichInfo{}, nil, t.TempDir(), nil)
		defer srv.Close()
		srv.SetStreamRegistry(reg)
		srv.SetCoordinator(newTestCoordinator(t))
		srv.sseKeepalive = 10 * time.Millisecond

		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/admin/cluster/events", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /api/admin/cluster/events: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		done := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var out strings.Builder
			for sc.Scan() {
				out.WriteString(sc.Text())
				out.WriteByte('\n')
			}
			done <- out.String()
		}()

		failReads.Store(true)
		select {
		case body := <-done:
			failReads.Store(false)
			raw, parsed := extractSSEErrorData(t, body)
			if parsed["reason"] != "auth_revoked" {
				t.Fatalf("storage error SSE payload = %s, want reason=auth_revoked", raw)
			}
			if parsed["error"] != "admin session revoked" {
				t.Fatalf("storage error SSE error = %q, want admin session revoked", parsed["error"])
			}
			if strings.Contains(raw, "logout") {
				t.Fatalf("storage error misreported as logout: %s", raw)
			}
		case <-time.After(2 * time.Second):
			failReads.Store(false)
			t.Fatal("/api/admin/cluster/events did not close on storage read failure")
		}
	})
}

func TestRESTSubscribe_ImmediateRevocationOfAPIKeyAndAdminLogout(t *testing.T) {
	t.Run("API key revocation cancels idle /api/subscribe immediately", func(t *testing.T) {
		env := newRealRESTEnv(t, false)
		token, key, err := env.authStore.GenerateAPIKey("default", "sub-key", auth.ModeFull, nil)
		if err != nil {
			t.Fatalf("GenerateAPIKey: %v", err)
		}

		ts := httptest.NewServer(env.srv.Handler())
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/subscribe?vault=default", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /api/subscribe: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/subscribe = %d, want 200", resp.StatusCode)
		}

		done := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var out strings.Builder
			for sc.Scan() {
				out.WriteString(sc.Text())
				out.WriteByte('\n')
			}
			done <- out.String()
		}()

		deadline := time.Now().Add(time.Second)
		for env.reg.ActiveCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}

		start := time.Now()
		if err := env.authStore.RevokeAPIKey("default", key.ID); err != nil {
			t.Fatalf("RevokeAPIKey: %v", err)
		}
		select {
		case body := <-done:
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("revocation took %v, want <500ms", time.Since(start))
			}
			if !strings.Contains(body, "event: error") {
				t.Fatalf("expected error event on revoked /api/subscribe, got %q", body)
			}
		case <-time.After(time.Second):
			t.Fatal("idle /api/subscribe did not drop promptly upon RevokeAPIKey")
		}
	})

	t.Run("admin logout cancels idle /api/subscribe immediately", func(t *testing.T) {
		env := newRealRESTEnv(t, false)
		tok, err := auth.NewSessionToken("admin", env.secret)
		if err != nil {
			t.Fatalf("NewSessionToken: %v", err)
		}

		ts := httptest.NewServer(env.srv.Handler())
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/subscribe?vault=default", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /api/subscribe: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/subscribe = %d, want 200", resp.StatusCode)
		}

		done := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var out strings.Builder
			for sc.Scan() {
				out.WriteString(sc.Text())
				out.WriteByte('\n')
			}
			done <- out.String()
		}()

		deadline := time.Now().Add(time.Second)
		for env.reg.ActiveCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}

		start := time.Now()
		if _, ok, err := env.authStore.RevokeAdminSession(tok, env.secret); !ok || err != nil {
			t.Fatalf("RevokeAdminSession returned ok=%v err=%v", ok, err)
		}
		select {
		case body := <-done:
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("admin logout revocation took %v, want <500ms", time.Since(start))
			}
			if !strings.Contains(body, "event: error") {
				t.Fatalf("expected error event on admin-logout /api/subscribe, got %q", body)
			}
		case <-time.After(time.Second):
			t.Fatal("idle /api/subscribe did not drop promptly on admin logout")
		}
	})
}

func TestRESTShutdown_AwaitsInFlightHandlerAndFailsOnDeadline(t *testing.T) {
	t.Run("waits for active handler to complete", func(t *testing.T) {
		srv := newTestServer(t, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		srv.mux.HandleFunc("GET /test-slow", func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
		})

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		addr := ln.Addr().String()
		serveCtx, serveCancel := context.WithCancel(context.Background())
		defer serveCancel()
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.ServeListener(serveCtx, ln) }()

		reqDone := make(chan int, 1)
		go func() {
			resp, err := http.Get("http://" + addr + "/test-slow")
			if err != nil {
				reqDone <- -1
				return
			}
			resp.Body.Close()
			reqDone <- resp.StatusCode
		}()

		<-started
		shutDone := make(chan error, 1)
		go func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			shutDone <- srv.Shutdown(shutCtx)
		}()

		select {
		case err := <-shutDone:
			t.Fatalf("Shutdown returned early (%v) while handler was still running", err)
		case <-time.After(80 * time.Millisecond):
		}

		close(release)
		if err := <-shutDone; err != nil {
			t.Fatalf("Shutdown after handler finished returned error: %v", err)
		}
		if code := <-reqDone; code != http.StatusOK {
			t.Fatalf("in-flight request code = %d, want 200", code)
		}
		<-serveDone
	})

	t.Run("returns deadline error when handler outlives budget", func(t *testing.T) {
		srv := newTestServer(t, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		srv.mux.HandleFunc("GET /test-stuck", func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		})

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		addr := ln.Addr().String()
		serveCtx, serveCancel := context.WithCancel(context.Background())
		defer serveCancel()
		go func() { _ = srv.ServeListener(serveCtx, ln) }()

		go func() {
			resp, err := http.Get("http://" + addr + "/test-stuck")
			if err == nil {
				resp.Body.Close()
			}
		}()

		<-started
		shutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err = srv.Shutdown(shutCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown err = %v, want context.DeadlineExceeded", err)
		}
		_ = srv.Close()
	})
}

func TestRESTSession_DefaultParamsTwoPageCursor(t *testing.T) {
	env := newRealRESTEnv(t, true)
	ctx := context.Background()
	for i := range 3 {
		if _, err := env.eng.Write(ctx, &mbp.WriteRequest{
			Vault:   "default",
			Concept: fmt.Sprintf("session-item-%d", i),
			Content: fmt.Sprintf("Body text for session page test %d.", i),
		}); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	seen := make(map[string]bool)
	cursor := ""
	for page := range 5 {
		path := "/api/session?limit=1"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("page %d GET %s = HTTP %d (%q), want 200", page, path, w.Code, w.Body.String())
		}
		var resp GetSessionResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal page %d: %v", page, err)
		}
		for _, entry := range resp.Entries {
			if seen[entry.ID] {
				t.Fatalf("duplicate entry %s on page %d", entry.ID, page)
			}
			seen[entry.ID] = true
		}
		if resp.NextCursor == "" {
			break
		}
		cursor = resp.NextCursor
	}
	if len(seen) != 3 {
		t.Fatalf("default-param REST session cursor walk visited %d entries, want 3", len(seen))
	}
}

func TestRESTCursors_InvalidatedOnVaultClearAndRecreate(t *testing.T) {
	env := newRealRESTEnv(t, true)
	ctx := context.Background()
	for i := range 2 {
		if _, err := env.eng.Write(ctx, &mbp.WriteRequest{
			Vault:    "default",
			Concept:  fmt.Sprintf("incarnation-mem-%d", i),
			Content:  fmt.Sprintf("Incarnation test content %d for VaultAlpha.", i),
			Entities: []mbp.InlineEntity{{Name: "VaultAlpha", Type: "service"}},
		}); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	wSess := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(wSess, httptest.NewRequest(http.MethodGet, "/api/session?limit=1", nil))
	if wSess.Code != http.StatusOK {
		t.Fatalf("session page 1 = %d", wSess.Code)
	}
	var sessResp GetSessionResponse
	_ = json.Unmarshal(wSess.Body.Bytes(), &sessResp)
	if sessResp.NextCursor == "" {
		t.Fatal("expected non-empty session cursor on page 1")
	}

	wTL := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(wTL, httptest.NewRequest(http.MethodGet, "/api/entities/VaultAlpha/timeline?limit=1", nil))
	if wTL.Code != http.StatusOK {
		t.Fatalf("timeline page 1 = %d", wTL.Code)
	}
	var tlResp map[string]any
	_ = json.Unmarshal(wTL.Body.Bytes(), &tlResp)
	tlCursor, _ := tlResp["next_cursor"].(string)
	if tlCursor == "" {
		t.Fatalf("expected non-empty timeline cursor, got %+v", tlResp)
	}

	if err := env.eng.ClearVault(ctx, "default"); err != nil {
		t.Fatalf("ClearVault: %v", err)
	}
	if _, err := env.eng.Write(ctx, &mbp.WriteRequest{
		Vault:    "default",
		Concept:  "new-incarnation",
		Content:  "Fresh memory after vault clear mentioning VaultAlpha.",
		Entities: []mbp.InlineEntity{{Name: "VaultAlpha", Type: "service"}},
	}); err != nil {
		t.Fatalf("Write after clear: %v", err)
	}

	wSessReplay := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(wSessReplay, httptest.NewRequest(http.MethodGet, "/api/session?limit=1&cursor="+url.QueryEscape(sessResp.NextCursor), nil))
	if wSessReplay.Code != http.StatusBadRequest {
		t.Fatalf("stale session cursor after ClearVault = HTTP %d (%q), want 400", wSessReplay.Code, wSessReplay.Body.String())
	}

	wTLReplay := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(wTLReplay, httptest.NewRequest(http.MethodGet, "/api/entities/VaultAlpha/timeline?limit=1&cursor="+url.QueryEscape(tlCursor), nil))
	if wTLReplay.Code != http.StatusBadRequest {
		t.Fatalf("stale timeline cursor after ClearVault = HTTP %d (%q), want 400", wTLReplay.Code, wTLReplay.Body.String())
	}
}

func TestRESTEntityTimeline_UpperBoundPreventsEndlessPagination(t *testing.T) {
	env := newRealRESTEnv(t, true)
	ctx := context.Background()
	writeEnt := func(concept string) string {
		r, err := env.eng.Write(ctx, &mbp.WriteRequest{
			Vault:    "default",
			Concept:  concept,
			Content:  "Timeline entry body for " + concept,
			Entities: []mbp.InlineEntity{{Name: "BoundedEntity", Type: "service"}},
		})
		if err != nil {
			t.Fatalf("Write %s: %v", concept, err)
		}
		time.Sleep(5 * time.Millisecond)
		return r.ID
	}
	idA := writeEnt("row-A")
	idB := writeEnt("row-B")

	w1 := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/api/entities/BoundedEntity/timeline?limit=1", nil))
	if w1.Code != http.StatusOK {
		t.Fatalf("page 1 = %d (%q)", w1.Code, w1.Body.String())
	}
	var p1 map[string]any
	_ = json.Unmarshal(w1.Body.Bytes(), &p1)
	cursor1, _ := p1["next_cursor"].(string)
	if cursor1 == "" {
		t.Fatalf("page 1 missing next_cursor: %+v", p1)
	}

	idC := writeEnt("row-C-appended-after-page-1")

	w2 := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/api/entities/BoundedEntity/timeline?limit=1&cursor="+url.QueryEscape(cursor1), nil))
	if w2.Code != http.StatusOK {
		t.Fatalf("page 2 = %d (%q)", w2.Code, w2.Body.String())
	}
	var p2 map[string]any
	_ = json.Unmarshal(w2.Body.Bytes(), &p2)
	entries2, _ := p2["entries"].([]any)
	if len(entries2) != 1 {
		t.Fatalf("page 2 len(entries) = %d, want 1 (%+v)", len(entries2), p2)
	}
	row2, _ := entries2[0].(map[string]any)
	if gotID := row2["engram_id"]; gotID != idB {
		t.Fatalf("page 2 entry = %v, want %s (A=%s, C=%s)", gotID, idB, idA, idC)
	}
	if nc, _ := p2["next_cursor"].(string); nc != "" {
		t.Fatalf("page 2 should terminate at page1 highKey, got next_cursor=%q", nc)
	}
	if trunc, _ := p2["truncated"].(bool); trunc {
		t.Fatalf("page 2 should report truncated=false, got %+v", p2)
	}
}

func TestRESTWireBytes_IncludesTrailingNewlineAndCapsUnknownEntity(t *testing.T) {
	env := newRealRESTEnv(t, true)
	ctx := context.Background()
	for i := range 25 {
		if _, err := env.eng.Write(ctx, &mbp.WriteRequest{
			Vault:    "default",
			Concept:  fmt.Sprintf("wire-cap-%02d-%s", i, strings.Repeat("x", 120)),
			Content:  fmt.Sprintf("Wire cap content %d %s", i, strings.Repeat("y", 150)),
			Entities: []mbp.InlineEntity{{Name: "WireEntity", Type: "service"}},
		}); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}

	wSess := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(wSess, httptest.NewRequest(http.MethodGet, "/api/session?max_bytes=2048", nil))
	if wSess.Code != http.StatusOK {
		t.Fatalf("GET /api/session?max_bytes=2048 = %d (%q)", wSess.Code, wSess.Body.String())
	}
	if got := len(wSess.Body.Bytes()); got > 2048 {
		t.Fatalf("REST session body = %d bytes (including newline), exceeds max_bytes=2048", got)
	}

	wTL := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(wTL, httptest.NewRequest(http.MethodGet, "/api/entities/WireEntity/timeline?max_bytes=2048", nil))
	if wTL.Code != http.StatusOK {
		t.Fatalf("GET timeline?max_bytes=2048 = %d (%q)", wTL.Code, wTL.Body.String())
	}
	if got := len(wTL.Body.Bytes()); got > 2048 {
		t.Fatalf("REST timeline body = %d bytes (including newline), exceeds max_bytes=2048", got)
	}

	hugeUnknown := strings.Repeat("z", 5000)
	wHuge := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(wHuge, httptest.NewRequest(http.MethodGet, "/api/entities/"+hugeUnknown+"/timeline?max_bytes=2048", nil))
	if wHuge.Code != http.StatusOK {
		t.Fatalf("huge unknown entity = %d (%q)", wHuge.Code, wHuge.Body.String())
	}
	if got := len(wHuge.Body.Bytes()); got > 2048 {
		t.Fatalf("huge unknown entity REST body = %d bytes, exceeds max_bytes=2048", got)
	}
}

func TestRESTEntityTimeline_ObserveModeDoesNotMutateLastAccessed(t *testing.T) {
	env := newRealRESTEnv(t, false)
	ctx := context.Background()
	wResp, err := env.eng.Write(ctx, &mbp.WriteRequest{
		Vault:    "default",
		Concept:  "observe-timeline-target",
		Content:  "Memory mentioning ObserveEntity for COG-11 check.",
		Entities: []mbp.InlineEntity{{Name: "ObserveEntity", Type: "service"}},
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	id, err := storage.ParseULID(wResp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	ws := env.pstore.ResolveVaultPrefix("default")
	if ns := env.pstore.EngramLastAccessNs(ws, id); ns != 0 {
		t.Fatalf("expected initial EngramLastAccessNs == 0, got %d", ns)
	}

	obsToken, _, err := env.authStore.GenerateAPIKey("default", "obs-reader", auth.ModeObserve, nil)
	if err != nil {
		t.Fatalf("GenerateAPIKey observe: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/entities/ObserveEntity/timeline", nil)
	req.Header.Set("Authorization", "Bearer "+obsToken)
	w := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("observe timeline = %d (%q), want 200", w.Code, w.Body.String())
	}
	if ns := env.pstore.EngramLastAccessNs(ws, id); ns != 0 {
		t.Fatalf("observe-mode REST timeline stamped L1 EngramLastAccessNs=%d, want 0 (COG-11 violation)", ns)
	}
}

func TestRESTTraverse_FiltersByRelations(t *testing.T) {
	env := newRealRESTEnv(t, true)
	ctx := context.Background()
	writeNode := func(name string) string {
		r, err := env.eng.Write(ctx, &mbp.WriteRequest{
			Vault:   "default",
			Concept: name,
			Content: "Content for node " + name,
		})
		if err != nil {
			t.Fatalf("Write %s: %v", name, err)
		}
		return r.ID
	}
	idA := writeNode("node-A")
	idB := writeNode("node-B")
	idC := writeNode("node-C")

	if _, err := env.eng.Link(ctx, &mbp.LinkRequest{
		Vault: "default", SourceID: idA, TargetID: idB, RelType: uint16(storage.RelSupports), Weight: 0.9,
	}); err != nil {
		t.Fatalf("Link supports: %v", err)
	}
	if _, err := env.eng.Link(ctx, &mbp.LinkRequest{
		Vault: "default", SourceID: idA, TargetID: idC, RelType: uint16(storage.RelContradicts), Weight: 0.9,
	}); err != nil {
		t.Fatalf("Link contradicts: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"start_id":  idA,
		"max_hops":  2,
		"relations": []string{"supports"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/traverse", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/traverse = %d (%q), want 200", w.Code, w.Body.String())
	}
	var resp TraverseResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal traverse: %v", err)
	}
	var sawB, sawC bool
	for _, n := range resp.Nodes {
		if n.ID == idB {
			sawB = true
		}
		if n.ID == idC {
			sawC = true
		}
	}
	if !sawB || sawC {
		t.Fatalf("supports-only REST traverse nodes: sawB=%v sawC=%v (nodes=%+v, edges=%+v)", sawB, sawC, resp.Nodes, resp.Edges)
	}
	for _, e := range resp.Edges {
		if e.RelType == "contradicts" || e.ToID == idC {
			t.Fatalf("contradicts edge leaked into supports-only traverse: %+v", e)
		}
	}
}

func TestRESTTypedErrors_BadBefore400AndCortex421Header(t *testing.T) {
	t.Run("invalid before returns 400", func(t *testing.T) {
		env := newRealRESTEnv(t, true)
		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/session?before=not-a-ulid", nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("GET /api/session?before=not-a-ulid = %d (%q), want 400", w.Code, w.Body.String())
		}
	})

	t.Run("withCortexWrite and admin password change demotion emit X-Muninn-Cortex on 421", func(t *testing.T) {
		store := newTestAuthStore(t)
		if err := store.CreateAdmin("admin", "old-password-123"); err != nil {
			t.Fatalf("CreateAdmin: %v", err)
		}
		notCortexErr := &mbp.NotLeaderError{
			LeaderID:   "cortex-1",
			LeaderAddr: "10.0.0.10:8475",
		}
		var outerGateCalls atomic.Int32
		var storeGateCalls atomic.Int32
		store.SetWriteGate(func() error {
			storeGateCalls.Add(1)
			return notCortexErr
		})

		srv := newTestServer(t, store)
		srv.SetWriteGate(func() error { return notCortexErr })

		writeBody := `{"concept":"x","content":"y"}`
		reqWrite := httptest.NewRequest(http.MethodPost, "/api/engrams", strings.NewReader(writeBody))
		reqWrite.Header.Set("Content-Type", "application/json")
		wWrite := httptest.NewRecorder()
		srv.withCortexWrite(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})(wWrite, reqWrite)
		if wWrite.Code != http.StatusMisdirectedRequest {
			t.Fatalf("withCortexWrite = %d, want 421", wWrite.Code)
		}
		if got := wWrite.Header().Get("X-Muninn-Cortex"); got != "10.0.0.10:8475" {
			t.Fatalf("withCortexWrite X-Muninn-Cortex = %q, want 10.0.0.10:8475", got)
		}

		srv.SetWriteGate(func() error {
			outerGateCalls.Add(1)
			return nil
		})
		pwBody, _ := json.Marshal(map[string]string{
			"username":     "admin",
			"new_password": "new-strong-password-456",
		})
		reqPW := httptest.NewRequest(http.MethodPut, "/api/admin/password", bytes.NewReader(pwBody))
		reqPW.Header.Set("Content-Type", "application/json")
		wPW := httptest.NewRecorder()
		srv.mux.ServeHTTP(wPW, reqPW)
		if outerGateCalls.Load() != 1 || storeGateCalls.Load() != 1 {
			t.Fatalf("expected outer gate to pass (1) and store demotion gate to fire (1); got outer=%d store=%d",
				outerGateCalls.Load(), storeGateCalls.Load())
		}
		if wPW.Code != http.StatusMisdirectedRequest {
			t.Fatalf("PUT /api/admin/password on store-level demotion = %d (%q), want 421", wPW.Code, wPW.Body.String())
		}
		if got := wPW.Header().Get("X-Muninn-Cortex"); got != "10.0.0.10:8475" {
			t.Fatalf("PUT /api/admin/password X-Muninn-Cortex = %q, want 10.0.0.10:8475", got)
		}
	})
}

type blockingFlushWriter struct {
	mu         sync.Mutex
	header     http.Header
	status     int
	buf        bytes.Buffer
	triggerSub string
	triggered  bool
	onTrigger  chan struct{}
	release    chan struct{}
}

func newBlockingFlushWriter(triggerSub string) *blockingFlushWriter {
	return &blockingFlushWriter{
		header:     make(http.Header),
		triggerSub: triggerSub,
		onTrigger:  make(chan struct{}),
		release:    make(chan struct{}),
	}
}

func (w *blockingFlushWriter) Header() http.Header { return w.header }

func (w *blockingFlushWriter) WriteHeader(statusCode int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = statusCode
	}
	w.mu.Unlock()
}

func (w *blockingFlushWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	return n, err
}

func (w *blockingFlushWriter) Flush() {
	w.mu.Lock()
	shouldBlock := !w.triggered && w.triggerSub != "" && strings.Contains(w.buf.String(), w.triggerSub)
	if shouldBlock {
		w.triggered = true
	}
	w.mu.Unlock()
	if shouldBlock {
		close(w.onTrigger)
		<-w.release
	}
}

func (w *blockingFlushWriter) BodyString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestRESTAdminClusterEvents_MidBatchRevocationStopsBeforeFrame2(t *testing.T) {
	env := newRealRESTEnv(t, false)
	coord := newTestCoordinator(t)
	env.srv.SetCoordinator(coord)

	tok, err := auth.NewSessionToken("admin", env.secret)
	if err != nil {
		t.Fatalf("NewSessionToken: %v", err)
	}

	bw := newBlockingFlushWriter("event: entry")
	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/cluster/events", nil).WithContext(reqCtx)
	req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})

	done := make(chan struct{})
	go func() {
		defer close(done)
		env.srv.Handler().ServeHTTP(bw, req)
	}()

	deadline := time.Now().Add(time.Second)
	for env.reg.ActiveCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if env.reg.ActiveCount() == 0 {
		t.Fatal("cluster events stream never registered")
	}

	for i := 1; i <= 5; i++ {
		if _, err := coord.RepLog().Append(replication.OpSet, []byte(fmt.Sprintf("rep-key-%d", i)), []byte("v")); err != nil {
			t.Fatalf("RepLog.Append(%d): %v", i, err)
		}
	}

	select {
	case <-bw.onTrigger:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first cluster event frame")
	}

	if _, ok, err := env.authStore.RevokeAdminSession(tok, env.secret); !ok || err != nil {
		t.Fatalf("RevokeAdminSession returned ok=%v err=%v", ok, err)
	}
	close(bw.release)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cluster events handler did not exit after mid-batch revocation")
	}

	body := bw.BodyString()
	if got := strings.Count(body, "event: entry"); got != 1 {
		t.Fatalf("expected exactly 1 entry delivered before mid-batch revocation stopped loop, got %d in %q", got, body)
	}
	if strings.Contains(body, "rep-key-2") {
		t.Fatalf("frame 2 was delivered after admin session revocation: %q", body)
	}
	raw, parsed := extractSSEErrorData(t, body)
	const wantLogoutWire = `{"error":"admin session logged out","reason":"logout"}`
	if raw != wantLogoutWire || parsed["reason"] != "logout" {
		t.Fatalf("mid-batch logout SSE payload = %s, want %s", raw, wantLogoutWire)
	}
}

type restClearRaceEngine struct {
	*RESTEngineWrapper
	onSession  func()
	onTimeline func()
}

func (e *restClearRaceEngine) GetSession(ctx context.Context, req *GetSessionRequest) (*GetSessionResponse, error) {
	if e.onSession != nil {
		fn := e.onSession
		e.onSession = nil
		fn()
	}
	return e.RESTEngineWrapper.GetSession(ctx, req)
}

func (e *restClearRaceEngine) GetEntityTimelinePage(ctx context.Context, vault, entityName string, afterCreatedAt time.Time, afterID string, maxCreatedAt time.Time, maxID string, limit int) (*engine.EntityTimeline, error) {
	if e.onTimeline != nil {
		fn := e.onTimeline
		e.onTimeline = nil
		fn()
	}
	return e.RESTEngineWrapper.GetEntityTimelinePage(ctx, vault, entityName, afterCreatedAt, afterID, maxCreatedAt, maxID, limit)
}

func TestREST_IncarnationRecheckRejectsConcurrentClearDuringPageRead(t *testing.T) {
	t.Run("session cursor rejects clear+repopulate between verify and read", func(t *testing.T) {
		env := newRealRESTEnv(t, true)
		ctx := context.Background()
		for i := range 3 {
			if _, err := env.eng.Write(ctx, &mbp.WriteRequest{
				Vault:   "default",
				Concept: fmt.Sprintf("orig-session-%d", i),
				Content: fmt.Sprintf("original session row body %d", i),
			}); err != nil {
				t.Fatalf("Write %d: %v", i, err)
			}
			time.Sleep(2 * time.Millisecond)
		}

		w1 := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/api/session?limit=1", nil))
		if w1.Code != http.StatusOK {
			t.Fatalf("page 1 = %d (%q)", w1.Code, w1.Body.String())
		}
		var page1 GetSessionResponse
		if err := json.Unmarshal(w1.Body.Bytes(), &page1); err != nil {
			t.Fatalf("decode page1: %v", err)
		}
		if page1.NextCursor == "" {
			t.Fatal("expected non-empty next_cursor on page 1")
		}

		wrapped := &restClearRaceEngine{
			RESTEngineWrapper: env.srv.engine.(*RESTEngineWrapper),
			onSession: func() {
				if err := env.eng.ClearVault(ctx, "default"); err != nil {
					t.Errorf("ClearVault: %v", err)
				}
				if _, err := env.eng.Write(ctx, &mbp.WriteRequest{
					Vault:   "default",
					Concept: "replacement-row-must-not-leak",
					Content: "replacement body",
				}); err != nil {
					t.Errorf("Write replacement: %v", err)
				}
			},
		}
		env.srv.engine = wrapped

		w2 := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/api/session?limit=1&cursor="+url.QueryEscape(page1.NextCursor), nil))
		if w2.Code != http.StatusBadRequest {
			t.Fatalf("page 2 after concurrent clear+repopulate = %d (%q), want 400", w2.Code, w2.Body.String())
		}
		if strings.Contains(w2.Body.String(), "replacement-row-must-not-leak") {
			t.Fatalf("replacement row leaked across vault clear: %q", w2.Body.String())
		}
	})

	t.Run("entity timeline cursor rejects clear+repopulate between verify and read", func(t *testing.T) {
		env := newRealRESTEnv(t, true)
		ctx := context.Background()
		for i := range 3 {
			if _, err := env.eng.Write(ctx, &mbp.WriteRequest{
				Vault:   "default",
				Concept: fmt.Sprintf("orig-tl-%d", i),
				Content: fmt.Sprintf("entity timeline row body %d", i),
				Entities: []mbp.InlineEntity{
					{Name: "RaceEntity", Type: "service"},
				},
			}); err != nil {
				t.Fatalf("Write %d: %v", i, err)
			}
			time.Sleep(2 * time.Millisecond)
		}

		w1 := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/api/entities/RaceEntity/timeline?limit=1", nil))
		if w1.Code != http.StatusOK {
			t.Fatalf("timeline page 1 = %d (%q)", w1.Code, w1.Body.String())
		}
		var page1 engine.EntityTimeline
		if err := json.Unmarshal(w1.Body.Bytes(), &page1); err != nil {
			t.Fatalf("decode timeline page1: %v", err)
		}
		if page1.NextCursor == "" {
			t.Fatal("expected non-empty next_cursor on timeline page 1")
		}

		wrapped := &restClearRaceEngine{
			RESTEngineWrapper: env.srv.engine.(*RESTEngineWrapper),
			onTimeline: func() {
				if err := env.eng.ClearVault(ctx, "default"); err != nil {
					t.Errorf("ClearVault: %v", err)
				}
				if _, err := env.eng.Write(ctx, &mbp.WriteRequest{
					Vault:   "default",
					Concept: "replacement-tl-must-not-leak",
					Content: "replacement body",
					Entities: []mbp.InlineEntity{
						{Name: "RaceEntity", Type: "service"},
					},
				}); err != nil {
					t.Errorf("Write replacement: %v", err)
				}
			},
		}
		env.srv.engine = wrapped

		w2 := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/api/entities/RaceEntity/timeline?limit=1&cursor="+url.QueryEscape(page1.NextCursor), nil))
		if w2.Code != http.StatusBadRequest {
			t.Fatalf("timeline page 2 after concurrent clear+repopulate = %d (%q), want 400", w2.Code, w2.Body.String())
		}
		if strings.Contains(w2.Body.String(), "replacement-tl-must-not-leak") {
			t.Fatalf("replacement timeline row leaked across vault clear: %q", w2.Body.String())
		}
	})
}

func TestREST_MixedCaseRelationAliasesCanonicalized(t *testing.T) {
	env := newRealRESTEnv(t, true)
	ctx := context.Background()
	ws := env.pstore.ResolveVaultPrefix("default")

	assertStamped := func(t *testing.T, idStr string, label string) {
		t.Helper()
		id, err := storage.ParseULID(idStr)
		if err != nil {
			t.Fatalf("%s: ParseULID: %v", label, err)
		}
		eng, err := env.pstore.GetEngram(ctx, ws, id)
		if err != nil {
			t.Fatalf("%s: GetEngram: %v", label, err)
		}
		if eng.ValidUntil.IsZero() {
			t.Fatalf("%s: mixed-case supersedes did not stamp ValidUntil on %s", label, idStr)
		}
	}

	for _, tc := range []struct {
		name     string
		relation string
		relType  string
	}{
		{"upper relation lower rel_type", "SUPERSEDES", "supersedes"},
		{"lower relation upper rel_type", "supersedes", "SUPERSEDES"},
	} {
		t.Run("write "+tc.name, func(t *testing.T) {
			base, err := env.eng.Write(ctx, &mbp.WriteRequest{Vault: "default", Concept: "rest-w-base-" + tc.name, Content: "write base " + tc.name})
			if err != nil {
				t.Fatalf("Write base: %v", err)
			}
			body, _ := json.Marshal(map[string]any{
				"concept": "rest-w-new-" + tc.name,
				"content": "write replacement " + tc.name,
				"relationships": []map[string]any{
					{"target_id": base.ID, "relation": tc.relation, "rel_type": tc.relType, "weight": 0.9},
				},
			})
			req := httptest.NewRequest(http.MethodPost, "/api/engrams", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			env.srv.mux.ServeHTTP(w, req)
			if w.Code != http.StatusCreated {
				t.Fatalf("POST /api/engrams = %d (%q)", w.Code, w.Body.String())
			}
			assertStamped(t, base.ID, "write "+tc.name)
		})

		t.Run("batch "+tc.name, func(t *testing.T) {
			base, err := env.eng.Write(ctx, &mbp.WriteRequest{Vault: "default", Concept: "rest-b-base-" + tc.name, Content: "batch base " + tc.name})
			if err != nil {
				t.Fatalf("Write base: %v", err)
			}
			body, _ := json.Marshal(map[string]any{
				"engrams": []map[string]any{
					{
						"concept": "rest-b-new-" + tc.name,
						"content": "batch replacement " + tc.name,
						"relationships": []map[string]any{
							{"target_id": base.ID, "relation": tc.relation, "rel_type": tc.relType, "weight": 0.9},
						},
					},
				},
			})
			req := httptest.NewRequest(http.MethodPost, "/api/engrams/batch", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			env.srv.mux.ServeHTTP(w, req)
			if w.Code != http.StatusCreated {
				t.Fatalf("POST /api/engrams/batch = %d (%q)", w.Code, w.Body.String())
			}
			assertStamped(t, base.ID, "batch "+tc.name)
		})

		t.Run("link "+tc.name, func(t *testing.T) {
			base, err := env.eng.Write(ctx, &mbp.WriteRequest{Vault: "default", Concept: "rest-l-base-" + tc.name, Content: "link base " + tc.name})
			if err != nil {
				t.Fatalf("Write base: %v", err)
			}
			succ, err := env.eng.Write(ctx, &mbp.WriteRequest{Vault: "default", Concept: "rest-l-succ-" + tc.name, Content: "link succ " + tc.name})
			if err != nil {
				t.Fatalf("Write succ: %v", err)
			}
			body, _ := json.Marshal(map[string]any{
				"source_id": succ.ID,
				"target_id": base.ID,
				"relation":  tc.relation,
				"rel_type":  tc.relType,
				"weight":    0.9,
			})
			req := httptest.NewRequest(http.MethodPost, "/api/link", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			env.srv.mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("POST /api/link = %d (%q)", w.Code, w.Body.String())
			}
			assertStamped(t, base.ID, "link "+tc.name)
		})
	}
}

func legacyRelationshipEnv(t *testing.T, publicDefault bool) (*engine.Engine, *storage.PebbleStore, *pebble.DB, *Server) {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.OpenPebble(dir+"/pebble", storage.DefaultOptions())
	if err != nil {
		t.Fatalf("open pebble: %v", err)
	}
	pstore := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 256})
	t.Cleanup(func() { _ = pstore.Close() })
	authStore := auth.NewStore(db)
	if err := authStore.CreateAdmin("admin", "admin-password-123"); err != nil {
		t.Fatalf("CreateAdmin: %v", err)
	}
	if err := authStore.SetVaultConfig(auth.VaultConfig{Name: "default", Public: publicDefault}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}
	ftsIdx := fts.New(db)
	hnswReg := hnswpkg.NewRegistry(db)
	embedder := activation.NewNoopEmbedder()
	triggers := trigger.New(pstore, trigger.NewFTSAdapter(ftsIdx), nil, embedder)
	trigCtx, trigCancel := context.WithCancel(context.Background())
	go triggers.Start(trigCtx)
	t.Cleanup(trigCancel)
	eng := engine.NewEngine(engine.EngineConfig{
		Store:            pstore,
		AuthStore:        authStore,
		FTSIndex:         ftsIdx,
		ActivationEngine: activation.New(pstore, activation.NewFTSAdapter(ftsIdx), activation.NewHNSWAdapter(hnswReg), embedder),
		TriggerSystem:    triggers,
		Embedder:         embedder,
		HNSWRegistry:     hnswReg,
	})
	t.Cleanup(eng.Stop)

	secret := []byte("rest-remediation-secret-32-byte!")
	reg := stream.NewRegistry(stream.DefaultConfig())
	srv := NewServer("127.0.0.1:0", NewEngineWrapper(eng, hnswReg), authStore, secret, nil, EmbedInfo{}, EnrichInfo{}, nil, dir, nil)
	t.Cleanup(func() { _ = srv.Close() })
	srv.SetStreamRegistry(reg)
	return eng, pstore, db, srv
}

func TestRESTRead_MalformedRelationshipRowReturnsRemainingValidRows(t *testing.T) {
	eng, pstore, db, srv := legacyRelationshipEnv(t, true)
	ctx := context.Background()

	wResp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "default",
		Concept: "rest-malformed-rel",
		Content: "Ada built Engine, wrote Notes, and designed Loom",
		Entities: []mbp.InlineEntity{
			{Name: "Ada", Type: "person"},
			{Name: "Engine", Type: "concept"},
			{Name: "Notes", Type: "concept"},
			{Name: "Loom", Type: "concept"},
		},
		EntityRelationships: []mbp.InlineEntityRelationship{
			{FromEntity: "Ada", ToEntity: "Engine", RelType: "built", Weight: 0.9},
			{FromEntity: "Ada", ToEntity: "Notes", RelType: "wrote", Weight: 0.8},
			{FromEntity: "Ada", ToEntity: "Loom", RelType: "designed", Weight: 0.7},
		},
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	id, err := storage.ParseULID(wResp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	ws := pstore.ResolveVaultPrefix("default")

	iter, err := storage.PrefixIterator(db, keys.RelationshipEngramPrefix(ws, [16]byte(id)))
	if err != nil {
		t.Fatalf("PrefixIterator: %v", err)
	}
	var substantiveKeys [][]byte
	for valid := iter.First(); valid; valid = iter.Next() {
		if !bytes.Contains(iter.Value(), []byte("co_occurs_with")) {
			substantiveKeys = append(substantiveKeys, bytes.Clone(iter.Key()))
		}
	}
	if err := iter.Close(); err != nil {
		t.Fatalf("iter.Close: %v", err)
	}
	if len(substantiveKeys) != 3 {
		t.Fatalf("got %d substantive relationship keys, want 3", len(substantiveKeys))
	}
	if err := db.Set(substantiveKeys[0], []byte{0xff, 0x00, 0xfe}, pebble.NoSync); err != nil {
		t.Fatalf("corrupt first relationship key: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/engrams/"+wResp.ID+"?read_only=true", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/engrams/%s = %d (%q), want 200", wResp.ID, w.Code, w.Body.String())
	}
	var got ReadResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal ReadResponse: %v", err)
	}
	if len(got.EntityRelationships) != 2 {
		t.Fatalf("GET /api/engrams/%s returned %d entity_relationships (%+v), want 2 valid rows",
			wResp.ID, len(got.EntityRelationships), got.EntityRelationships)
	}
}
