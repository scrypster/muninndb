package ui

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/scrypster/muninndb/internal/audit"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/logging"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/transport/rest"
)

type stubUIEngine struct {
	rest.EngineAPI
}

func (stubUIEngine) Stat(_ context.Context, _ *rest.StatRequest) (*rest.StatResponse, error) {
	return &rest.StatResponse{}, nil
}

func testStaticFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html":      {Data: []byte("<html></html>")},
		"static/app.js":   {Data: []byte("")},
		"static/logo.jpg": {Data: []byte("")},
	}
}

func TestUIEvents_TerminatesOnAdminSessionExpiry(t *testing.T) {
	opts := storage.DefaultOptions()
	opts.FS = vfs.NewMem()
	db, err := storage.OpenPebble("ui-expiry-test", opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	authStore := auth.NewStore(db)
	if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var mu sync.Mutex
	authStore.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})

	secret := []byte("ui-expiry-session-secret-32byte!")
	token, err := auth.NewSessionTokenWithTTL("admin", secret, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, logging.NewRingBuffer(16, nil), nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.sseHeartbeat = 15 * time.Millisecond
	reg := stream.NewRegistry(stream.DefaultConfig())
	srv.SetStreamRegistry(reg)

	ts := httptest.NewServer(srv)
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/events", nil)
	req.AddCookie(&http.Cookie{Name: "muninn_session", Value: token})
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events = %d, want 200", resp.StatusCode)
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
		if !strings.Contains(body, `"auth_revoked"`) {
			t.Fatalf("expected auth_revoked shutdown event on expiry, got %q", body)
		}
	case <-time.After(time.Second):
		t.Fatal("/events stream did not close after 24h admin session expiry")
	}

	replayReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/auth/check", nil)
	replayReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: token})
	replayResp, err := ts.Client().Do(replayReq)
	if err != nil {
		t.Fatal(err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired cookie on /api/auth/check = %d, want 401", replayResp.StatusCode)
	}
}

func TestUILogout_BoundedAgainstForgedCookiesAndRevokesCheckEndpoint(t *testing.T) {
	opts := storage.DefaultOptions()
	opts.FS = vfs.NewMem()
	db, err := storage.OpenPebble("ui-forged-logout-test", opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	authStore := auth.NewStore(db)
	if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
		t.Fatal(err)
	}
	secret := []byte("ui-forged-session-secret-32byte!")
	srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, logging.NewRingBuffer(16, nil), nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	for i := range 1000 {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: fmt.Sprintf("forged-%d.bad", i)})
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
	}
	if got := authStore.RevokedAdminSessionCount(); got != 0 {
		t.Fatalf("RevokedAdminSessionCount after 1000 forged logouts = %d, want 0", got)
	}

	tok, err := auth.NewSessionToken("admin", secret)
	if err != nil {
		t.Fatal(err)
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/api/auth/check", nil)
	checkReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
	checkW := httptest.NewRecorder()
	srv.ServeHTTP(checkW, checkReq)
	if checkW.Code != http.StatusOK {
		t.Fatalf("valid cookie /api/auth/check = %d, want 200", checkW.Code)
	}

	logoutReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	logoutReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
	logoutW := httptest.NewRecorder()
	srv.ServeHTTP(logoutW, logoutReq)
	if authStore.RevokedAdminSessionCount() != 1 {
		t.Fatalf("RevokedAdminSessionCount after real logout = %d, want 1", authStore.RevokedAdminSessionCount())
	}

	replayW := httptest.NewRecorder()
	srv.ServeHTTP(replayW, checkReq)
	if replayW.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out cookie /api/auth/check = %d, want 401", replayW.Code)
	}
}

type countingLogRing struct {
	*logging.RingBuffer
	readAfterCalls atomic.Int64
	waitChCalls    atomic.Int64
	firstWait      sync.Once
	waited         chan struct{}
}

func (c *countingLogRing) WaitCh() <-chan struct{} {
	c.waitChCalls.Add(1)
	c.firstWait.Do(func() { close(c.waited) })
	return c.RingBuffer.WaitCh()
}

func (c *countingLogRing) ReadAfter(afterSeq uint64, max int) ([]logging.LogEntry, uint64, uint64) {
	c.readAfterCalls.Add(1)
	return c.RingBuffer.ReadAfter(afterSeq, max)
}

func TestUIEvents_RingClearDoesNotSpinOrIgnoreShutdown(t *testing.T) {
	rawRing := logging.NewRingBuffer(16, nil)
	for i := range 10 {
		rawRing.Add(logging.LogEntry{Level: "INFO", Time: time.Now().UTC(), Msg: fmt.Sprintf("pre-clear-%d", i+1)})
	}
	rawRing.Clear()

	cr := &countingLogRing{
		RingBuffer: rawRing,
		waited:     make(chan struct{}),
	}

	srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.ring = cr
	reg := stream.NewRegistry(stream.DefaultConfig())
	srv.SetStreamRegistry(reg)

	ts := httptest.NewServer(srv)
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/events?after_seq=9", nil)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer resp.Body.Close()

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

	select {
	case <-cr.waited:
	case <-time.After(time.Second):
		t.Fatal("/events reader never blocked on ring WaitCh when starting with seq 10 cleared and after_seq=9")
	}
	time.Sleep(60 * time.Millisecond)

	if reads := cr.readAfterCalls.Load(); reads != 1 {
		t.Fatalf("ReadAfter called %d times while idle after cleared seq 10 (after_seq=9), want 1 (handler spun instead of waiting)", reads)
	}
	if waits := cr.waitChCalls.Load(); waits != 1 {
		t.Fatalf("WaitCh called %d times while idle, want 1", waits)
	}

	rawRing.Add(logging.LogEntry{Level: "INFO", Time: time.Now().UTC(), Msg: "post-clear-seq-11"})
	deadline := time.Now().Add(time.Second)
	for cr.readAfterCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	start := time.Now()
	reg.SealAndCancel("shutdown")
	select {
	case body := <-done:
		if time.Since(start) > 500*time.Millisecond {
			t.Fatalf("handler took %v to exit after Ring.Clear + shutdown", time.Since(start))
		}
		if !strings.Contains(body, "post-clear-seq-11") {
			t.Fatalf("expected post-clear log entry seq 11, got %q", body)
		}
		if !strings.Contains(body, `"shutdown"`) {
			t.Fatalf("expected shutdown frame after Ring.Clear, got %q", body)
		}
	case <-time.After(time.Second):
		t.Fatal("/events handler spun or hung after Ring.Clear")
	}
}

type blockingUIWriter struct {
	mu         sync.Mutex
	header     http.Header
	status     int
	buf        bytes.Buffer
	triggerSub string
	triggered  bool
	onTrigger  chan struct{}
	release    chan struct{}
}

func newBlockingUIWriter(triggerSub string) *blockingUIWriter {
	return &blockingUIWriter{
		header:     make(http.Header),
		triggerSub: triggerSub,
		onTrigger:  make(chan struct{}),
		release:    make(chan struct{}),
	}
}

func (w *blockingUIWriter) Header() http.Header { return w.header }

func (w *blockingUIWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = code
	}
	w.mu.Unlock()
}

func (w *blockingUIWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	return n, err
}

func (w *blockingUIWriter) Flush() {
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

func (w *blockingUIWriter) BodyString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestUIEvents_MidBatchRevocationStopsBeforeNextFrame(t *testing.T) {
	t.Run("revoke after first log entry stops before entry 2", func(t *testing.T) {
		opts := storage.DefaultOptions()
		opts.FS = vfs.NewMem()
		db, err := storage.OpenPebble("ui-midbatch-log", opts)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		authStore := auth.NewStore(db)
		if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
			t.Fatal(err)
		}
		secret := []byte("ui-midbatch-session-secret-32by!")
		tok, err := auth.NewSessionToken("admin", secret)
		if err != nil {
			t.Fatal(err)
		}

		ring := logging.NewRingBuffer(16, nil)
		for i := 1; i <= 5; i++ {
			ring.Add(logging.LogEntry{Level: "INFO", Time: time.Now().UTC(), Msg: fmt.Sprintf("secret-log-%d", i)})
		}

		srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, ring, nil, nil)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		reg := stream.NewRegistry(stream.DefaultConfig())
		srv.SetStreamRegistry(reg)

		bw := newBlockingUIWriter("secret-log-1")
		req := httptest.NewRequest(http.MethodGet, "/events?after_seq=0", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.ServeHTTP(bw, req)
		}()

		select {
		case <-bw.onTrigger:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first log entry")
		}

		if _, ok, err := authStore.RevokeAdminSession(tok, secret); !ok || err != nil {
			t.Fatalf("RevokeAdminSession returned ok=%v err=%v", ok, err)
		}
		close(bw.release)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("UI /events handler did not stop after mid-batch revocation")
		}

		body := bw.BodyString()
		if !strings.Contains(body, "secret-log-1") {
			t.Fatalf("expected frame 1 to be delivered, got %q", body)
		}
		if strings.Contains(body, "secret-log-2") {
			t.Fatalf("frame 2 was delivered after mid-batch session revocation: %q", body)
		}
		if !strings.Contains(body, `"logout"`) {
			t.Fatalf("expected logout shutdown event, got %q", body)
		}
	})

	t.Run("expiry after first log entry stops before entry 2 with auth_revoked", func(t *testing.T) {
		opts := storage.DefaultOptions()
		opts.FS = vfs.NewMem()
		db, err := storage.OpenPebble("ui-midbatch-expiry", opts)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		authStore := auth.NewStore(db)
		if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		var clockMu sync.Mutex
		authStore.SetClock(func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		})
		secret := []byte("ui-midbatch-expiry-secret-32byt!")
		tok, err := auth.NewSessionTokenWithTTL("admin", secret, time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		ring := logging.NewRingBuffer(16, nil)
		for i := 1; i <= 5; i++ {
			ring.Add(logging.LogEntry{Level: "INFO", Time: time.Now().UTC(), Msg: fmt.Sprintf("expiry-log-%d", i)})
		}

		srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, ring, nil, nil)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		reg := stream.NewRegistry(stream.DefaultConfig())
		srv.SetStreamRegistry(reg)

		bw := newBlockingUIWriter("expiry-log-1")
		req := httptest.NewRequest(http.MethodGet, "/events?after_seq=0", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.ServeHTTP(bw, req)
		}()

		select {
		case <-bw.onTrigger:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first log entry")
		}

		clockMu.Lock()
		now = now.Add(2 * time.Hour)
		clockMu.Unlock()
		close(bw.release)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("UI /events handler did not stop after mid-batch session expiry")
		}

		body := bw.BodyString()
		if !strings.Contains(body, "expiry-log-1") {
			t.Fatalf("expected frame 1 to be delivered, got %q", body)
		}
		if strings.Contains(body, "expiry-log-2") {
			t.Fatalf("frame 2 was delivered after mid-batch session expiry: %q", body)
		}
		if !strings.Contains(body, `"auth_revoked"`) {
			t.Fatalf("expected auth_revoked shutdown event on expiry, got %q", body)
		}
	})

	t.Run("revoke after gap frame stops before first log entry", func(t *testing.T) {
		opts := storage.DefaultOptions()
		opts.FS = vfs.NewMem()
		db, err := storage.OpenPebble("ui-midbatch-gap", opts)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		authStore := auth.NewStore(db)
		if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
			t.Fatal(err)
		}
		secret := []byte("ui-midbatch-gap-secret-32-bytes!")
		tok, err := auth.NewSessionToken("admin", secret)
		if err != nil {
			t.Fatal(err)
		}

		ring := logging.NewRingBuffer(3, nil)
		for i := 1; i <= 6; i++ {
			ring.Add(logging.LogEntry{Level: "INFO", Time: time.Now().UTC(), Msg: fmt.Sprintf("gap-log-%d", i)})
		}

		srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, ring, nil, nil)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		reg := stream.NewRegistry(stream.DefaultConfig())
		srv.SetStreamRegistry(reg)

		bw := newBlockingUIWriter("event: gap")
		req := httptest.NewRequest(http.MethodGet, "/events?after_seq=0", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.ServeHTTP(bw, req)
		}()

		select {
		case <-bw.onTrigger:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for gap frame")
		}

		if _, ok, err := authStore.RevokeAdminSession(tok, secret); !ok || err != nil {
			t.Fatalf("RevokeAdminSession returned ok=%v err=%v", ok, err)
		}
		close(bw.release)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("UI /events handler did not stop after gap-frame revocation")
		}

		body := bw.BodyString()
		if !strings.Contains(body, "event: gap") {
			t.Fatalf("expected gap frame, got %q", body)
		}
		if strings.Contains(body, "gap-log-") {
			t.Fatalf("log entry delivered after revocation during gap frame: %q", body)
		}
		if !strings.Contains(body, `"logout"`) {
			t.Fatalf("expected logout shutdown event after gap frame, got %q", body)
		}
	})
}

func TestUILogout_PersistenceFailureReturns500AndDoesNotAuditOKOrClearCookie(t *testing.T) {
	mem := vfs.NewMem()
	seedDB, err := pebble.Open("", &pebble.Options{FS: mem})
	if err != nil {
		t.Fatalf("open seed pebble: %v", err)
	}
	seedAuth := auth.NewStore(seedDB)
	if err := seedAuth.CreateAdmin("admin", "secret-pass-123"); err != nil {
		t.Fatal(err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seed pebble: %v", err)
	}
	db, err := pebble.Open("", &pebble.Options{FS: mem, ReadOnly: true})
	if err != nil {
		t.Fatalf("open readonly pebble: %v", err)
	}
	defer db.Close()

	authStore := auth.NewStore(db)
	secret := []byte("ui-logout-fail-secret-32-bytes!!")
	tok, err := auth.NewSessionToken("admin", secret)
	if err != nil {
		t.Fatal(err)
	}

	var auditMu sync.Mutex
	var events []audit.AuditEvent
	auditLog := audit.New(audit.Config{}, audit.SinkFunc(func(e audit.AuditEvent) error {
		auditMu.Lock()
		events = append(events, e)
		auditMu.Unlock()
		return nil
	}))

	srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, logging.NewRingBuffer(16, nil), nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.SetAuditLogger(auditLog)
	reg := stream.NewRegistry(stream.DefaultConfig())
	srv.SetStreamRegistry(reg)

	ts := httptest.NewServer(srv)
	defer ts.Close()

	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/events", nil)
	sseReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer sseResp.Body.Close()

	streamDone := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		var out strings.Builder
		for sc.Scan() {
			out.WriteString(sc.Text())
			out.WriteByte('\n')
		}
		streamDone <- out.String()
	}()

	logoutReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/logout", nil)
	logoutReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
	logoutResp, err := ts.Client().Do(logoutReq)
	if err != nil {
		t.Fatalf("POST /api/auth/logout: %v", err)
	}
	var bodyBuf bytes.Buffer
	_, _ = bodyBuf.ReadFrom(logoutResp.Body)
	logoutResp.Body.Close()

	if logoutResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("logout status on persistence failure = %d, want 500 (body=%q)", logoutResp.StatusCode, bodyBuf.String())
	}
	if !strings.Contains(bodyBuf.String(), "failed to persist logout") {
		t.Fatalf("unexpected error body: %q", bodyBuf.String())
	}
	for _, c := range logoutResp.Cookies() {
		if c.Name == "muninn_session" {
			t.Fatalf("logout cleared session cookie despite persistence failure: %+v", c)
		}
	}

	select {
	case sseBody := <-streamDone:
		if !strings.Contains(sseBody, `"logout"`) {
			t.Fatalf("expected live /events stream to cancel with logout on failed durable logout, got %q", sseBody)
		}
	case <-time.After(time.Second):
		t.Fatal("live /events stream did not close when logout persistence failed")
	}

	_ = auditLog.Close()
	auditMu.Lock()
	defer auditMu.Unlock()
	for _, e := range events {
		if e.Action == "auth.logout" && e.Result == "ok" {
			t.Fatalf("logout persistence failure audited Result=ok: %+v", e)
		}
	}
}

func TestUIEvents_LogoutReasonDeterministicBetweenCommitAndNotify(t *testing.T) {
	t.Run("ring frame check between commit and notify emits logout", func(t *testing.T) {
		opts := storage.DefaultOptions()
		opts.FS = vfs.NewMem()
		db, err := storage.OpenPebble("ui-logout-window-ring", opts)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		authStore := auth.NewStore(db)
		if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
			t.Fatal(err)
		}
		secret := []byte("ui-logout-window-ring-secret-32!")
		tok, err := auth.NewSessionToken("admin", secret)
		if err != nil {
			t.Fatal(err)
		}

		ring := logging.NewRingBuffer(16, nil)
		srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, ring, nil, nil)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		reg := stream.NewRegistry(stream.DefaultConfig())
		srv.SetStreamRegistry(reg)

		committed := make(chan struct{})
		releaseReplicator := make(chan struct{})
		var hooked sync.Once
		authStore.SetReplicator(func(_ uint8, _, _ []byte) error {
			hooked.Do(func() { close(committed) })
			<-releaseReplicator
			return nil
		})

		ts := httptest.NewServer(srv)
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/events?after_seq=0", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /events: %v", err)
		}
		defer resp.Body.Close()

		streamDone := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var out strings.Builder
			for sc.Scan() {
				out.WriteString(sc.Text())
				out.WriteByte('\n')
			}
			streamDone <- out.String()
		}()

		revokeDone := make(chan error, 1)
		go func() {
			_, ok, revErr := authStore.RevokeAdminSession(tok, secret)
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
			t.Fatal("RevokeAdminSession did not reach replicator callback after commit")
		}

		ring.Add(logging.LogEntry{Level: "INFO", Time: time.Now().UTC(), Msg: "post-commit-secret"})

		select {
		case body := <-streamDone:
			if strings.Contains(body, "post-commit-secret") {
				close(releaseReplicator)
				t.Fatalf("post-commit log entry was delivered after logout commit: %q", body)
			}
			if !strings.Contains(body, `"reason":"logout"`) {
				close(releaseReplicator)
				t.Fatalf("expected deterministic logout reason between commit and notify, got %q", body)
			}
			if strings.Contains(body, `"auth_revoked"`) {
				close(releaseReplicator)
				t.Fatalf("logout emitted auth_revoked instead of logout: %q", body)
			}
		case <-time.After(2 * time.Second):
			close(releaseReplicator)
			t.Fatal("/events stream did not close on ring check between commit and notify")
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

	t.Run("heartbeat check between commit and notify emits logout", func(t *testing.T) {
		opts := storage.DefaultOptions()
		opts.FS = vfs.NewMem()
		db, err := storage.OpenPebble("ui-logout-window-hb", opts)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		authStore := auth.NewStore(db)
		if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
			t.Fatal(err)
		}
		secret := []byte("ui-logout-window-hb-secret-32by!")
		tok, err := auth.NewSessionToken("admin", secret)
		if err != nil {
			t.Fatal(err)
		}

		srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, logging.NewRingBuffer(16, nil), nil, nil)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		srv.sseHeartbeat = 10 * time.Millisecond
		reg := stream.NewRegistry(stream.DefaultConfig())
		srv.SetStreamRegistry(reg)

		committed := make(chan struct{})
		releaseReplicator := make(chan struct{})
		var hooked sync.Once
		authStore.SetReplicator(func(_ uint8, _, _ []byte) error {
			hooked.Do(func() { close(committed) })
			<-releaseReplicator
			return nil
		})

		ts := httptest.NewServer(srv)
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/events", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /events: %v", err)
		}
		defer resp.Body.Close()

		streamDone := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var out strings.Builder
			for sc.Scan() {
				out.WriteString(sc.Text())
				out.WriteByte('\n')
			}
			streamDone <- out.String()
		}()

		revokeDone := make(chan error, 1)
		go func() {
			_, ok, revErr := authStore.RevokeAdminSession(tok, secret)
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
			t.Fatal("RevokeAdminSession did not reach replicator callback")
		}

		select {
		case body := <-streamDone:
			if !strings.Contains(body, `"reason":"logout"`) {
				close(releaseReplicator)
				t.Fatalf("expected deterministic logout reason on heartbeat between commit and notify, got %q", body)
			}
			if strings.Contains(body, `"auth_revoked"`) {
				close(releaseReplicator)
				t.Fatalf("heartbeat emitted auth_revoked instead of logout: %q", body)
			}
		case <-time.After(2 * time.Second):
			close(releaseReplicator)
			t.Fatal("/events stream did not close on heartbeat between commit and notify")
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

	t.Run("storage read error during revalidation emits auth_revoked not logout", func(t *testing.T) {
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
		if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
			t.Fatal(err)
		}
		secret := []byte("ui-storage-err-session-secret32!")
		tok, err := auth.NewSessionTokenWithTTL("admin", secret, 2*time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		ring := logging.NewRingBuffer(16, nil)
		srv, err := NewServer(testStaticFS(), stubUIEngine{}, http.NotFoundHandler(), authStore, secret, ring, nil, nil)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		srv.sseHeartbeat = 10 * time.Millisecond
		reg := stream.NewRegistry(stream.DefaultConfig())
		srv.SetStreamRegistry(reg)

		ts := httptest.NewServer(srv)
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/events?after_seq=0", nil)
		req.AddCookie(&http.Cookie{Name: "muninn_session", Value: tok})
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /events: %v", err)
		}
		defer resp.Body.Close()

		streamDone := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var out strings.Builder
			for sc.Scan() {
				out.WriteString(sc.Text())
				out.WriteByte('\n')
			}
			streamDone <- out.String()
		}()

		failReads.Store(true)
		ring.Add(logging.LogEntry{Level: "INFO", Time: time.Now().UTC(), Msg: "during-io-error"})

		select {
		case body := <-streamDone:
			failReads.Store(false)
			if strings.Contains(body, "during-io-error") {
				t.Fatalf("frame delivered despite storage error during revalidation: %q", body)
			}
			if !strings.Contains(body, `"reason":"auth_revoked"`) {
				t.Fatalf("expected auth_revoked on storage error, got %q", body)
			}
			if strings.Contains(body, `"logout"`) {
				t.Fatalf("storage error misreported as logout: %q", body)
			}
		case <-time.After(2 * time.Second):
			failReads.Store(false)
			t.Fatal("/events stream did not close on storage read error")
		}
	})
}
