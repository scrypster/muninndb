package ui

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/scrypster/muninndb/internal/audit"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/logging"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/transport/rest"
)

type logRing interface {
	Snapshot() []logging.LogEntry
	Clear()
	LatestSeq() uint64
	WaitCh() <-chan struct{}
	ReadAfter(afterSeq uint64, max int) ([]logging.LogEntry, uint64, uint64)
}

type Server struct {
	engine        rest.EngineAPI
	webFS         fs.FS
	tmplFS        fs.FS
	staticFS      fs.FS
	hub           *sseHub
	mux           *http.ServeMux
	server        *http.Server
	authStore     *auth.Store
	sessionSecret []byte
	ring          logRing
	tlsConfig     *tls.Config
	corsOrigins   []string
	ln            net.Listener
	auditLog      *audit.Logger
	streams       *stream.Registry
	sseHeartbeat  time.Duration
}

func (s *Server) SetStreamRegistry(reg *stream.Registry) {
	if reg != nil {
		s.streams = reg
		if s.authStore != nil {
			s.authStore.RegisterRevocationHook(s, func(principalKey, reason string) {
				reg.CancelByPrincipal(principalKey, reason)
			})
		}
	}
}

// SetAuditLogger wires an audit logger into the UI server.
func (s *Server) SetAuditLogger(l *audit.Logger) {
	s.auditLog = l
}

// sseHub manages connected SSE clients.
type sseHub struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

func newHub() *sseHub {
	return &sseHub{clients: make(map[chan []byte]struct{})}
}

func (h *sseHub) subscribe() chan []byte {
	ch := make(chan []byte, 16)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *sseHub) unsubscribe(ch chan []byte) {
	h.mu.Lock()
	delete(h.clients, ch)
	h.mu.Unlock()
	close(ch)
}

func (h *sseHub) broadcast(data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- data:
		default:
			// drop if client buffer full
		}
	}
}

// NewServer creates a new UI server using the provided embedded FS, engine, and API handler.
// apiHandler is mounted at /api/ so the SPA can make same-origin API calls.
// authStore and sessionSecret are used to handle admin login/logout via cookie sessions.
// tlsConfig, if non-nil, enables TLS on the listener.
// corsOrigins is the list of allowed CORS origins for the SSE endpoint.
func NewServer(webFS fs.FS, engine rest.EngineAPI, apiHandler http.Handler, authStore *auth.Store, sessionSecret []byte, ring *logging.RingBuffer, tlsConfig *tls.Config, corsOrigins []string) (*Server, error) {
	staticFS, err := fs.Sub(webFS, "static")
	if err != nil {
		return nil, err
	}
	tmplFS, err := fs.Sub(webFS, "templates")
	if err != nil {
		return nil, err
	}

	s := &Server{
		engine:        engine,
		webFS:         webFS,
		tmplFS:        tmplFS,
		staticFS:      staticFS,
		hub:           newHub(),
		authStore:     authStore,
		sessionSecret: sessionSecret,
		tlsConfig:     tlsConfig,
		corsOrigins:   corsOrigins,
		streams:       stream.NewRegistry(stream.DefaultConfig()),
	}
	if ring != nil {
		s.ring = ring
	}
	if s.authStore != nil {
		reg := s.streams
		s.authStore.RegisterRevocationHook(s, func(principalKey, reason string) {
			reg.CancelByPrincipal(principalKey, reason)
		})
	}

	mux := http.NewServeMux()
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	mux.HandleFunc("POST /api/auth/login", s.handleAdminLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleAdminLogout)
	authCheckHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})
	if s.authStore != nil && len(s.sessionSecret) > 0 {
		mux.HandleFunc("GET /api/auth/check", s.authStore.AdminAPIMiddleware(s.sessionSecret, authCheckHandler))
		mux.HandleFunc("GET /logs", s.authStore.AdminAPIMiddleware(s.sessionSecret, s.handleLogs))
		mux.HandleFunc("DELETE /logs", s.authStore.AdminAPIMiddleware(s.sessionSecret, s.handleClearLogs))
		mux.HandleFunc("/events", s.authStore.AdminAPIMiddleware(s.sessionSecret, s.handleSSE))
	} else {
		mux.HandleFunc("GET /api/auth/check", authCheckHandler)
		mux.HandleFunc("GET /logs", s.handleLogs)
		mux.HandleFunc("DELETE /logs", s.handleClearLogs)
		mux.HandleFunc("/events", s.handleSSE)
	}
	mux.Handle("/api/", apiHandler)
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/static/logo.jpg", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/", s.handleSPA)

	s.mux = mux
	s.server = &http.Server{
		Handler:      mux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 0, // SSE needs long-lived connections
		IdleTimeout:  60 * time.Second,
	}

	return s, nil
}

// ServeHTTP implements http.Handler, exposing the mux for testing.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) Start(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.StartListener(ctx, ln)
}

func (s *Server) StartListener(ctx context.Context, ln net.Listener) error {
	s.ln = ln
	s.server.Addr = ln.Addr().String()
	serveLn := ln
	if s.tlsConfig != nil {
		serveLn = tls.NewListener(ln, s.tlsConfig)
		slog.Info("ui: TLS enabled", "addr", serveLn.Addr().String())
	}

	go func() {
		if err := s.server.Serve(serveLn); err != nil && err != http.ErrServerClosed {
			slog.Error("ui server error", "err", err)
		}
	}()

	go s.broadcaster(ctx)

	return nil
}

func (s *Server) Addr() string {
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	return s.server.Addr
}

func (s *Server) Stop(ctx context.Context) error {
	if s.streams != nil {
		s.streams.CancelByKind(stream.KindUIEvents, "shutdown")
	}
	return s.server.Shutdown(ctx)
}

func (s *Server) Close() error {
	if s.streams != nil {
		s.streams.CancelByKind(stream.KindUIEvents, "shutdown")
	}
	return s.server.Close()
}

// Broadcast sends data to all connected SSE clients. Used for log tail wiring.
func (s *Server) Broadcast(data []byte) {
	s.hub.broadcast(data)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.ring == nil {
		json.NewEncoder(w).Encode([]struct{}{})
		return
	}
	entries := s.ring.Snapshot()
	type logResponse struct {
		Seq   uint64            `json:"seq"`
		Level string            `json:"level"`
		Time  string            `json:"time"`
		Msg   string            `json:"msg"`
		Attrs map[string]string `json:"attrs"`
	}
	out := make([]logResponse, len(entries))
	for i, e := range entries {
		out[i] = logResponse{
			Seq:   e.Seq,
			Level: e.Level,
			Time:  e.Time.Format(time.RFC3339Nano),
			Msg:   e.Msg,
			Attrs: e.Attrs,
		}
	}
	json.NewEncoder(w).Encode(out)
}

// handleClearLogs empties the in-memory ring buffer so the Logs page starts fresh.
func (s *Server) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	if s.ring != nil {
		s.ring.Clear()
	}
	w.WriteHeader(http.StatusNoContent)
}

// setCORSIfAllowed sets Access-Control-Allow-Origin + Vary: Origin if the
// request origin is in s.corsOrigins. Also handles OPTIONS preflight with 204.
// Returns true if the request was a preflight (caller should return early).
func (s *Server) setCORSIfAllowed(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	matched := false
	if origin != "" && len(s.corsOrigins) > 0 {
		for _, allowed := range s.corsOrigins {
			if origin == allowed {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				matched = true
				break
			}
		}
		// Vary must be set unconditionally when this endpoint is CORS-aware
		// so caches don't serve one origin's response to another origin.
		w.Header().Set("Vary", "Origin")
	}
	if r.Method == http.MethodOptions {
		if matched {
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	if s.setCORSIfAllowed(w, r) {
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	var principalKey string
	var authCheck func() error
	if cookie, err := r.Cookie("muninn_session"); err == nil && cookie.Value != "" {
		principalKey = auth.AdminSessionPrincipal(cookie.Value)
		if s.authStore != nil && len(s.sessionSecret) > 0 {
			tok := cookie.Value
			authCheck = func() error {
				err := s.authStore.ValidateAdminSession(tok, s.sessionSecret)
				if errors.Is(err, auth.ErrSessionLoggedOut) {
					return stream.AuthRevokedWithReason("logout", err)
				}
				return err
			}
		}
	}

	handle, err := s.streams.Register(r.Context(), stream.StreamMeta{
		Kind:         stream.KindUIEvents,
		PrincipalKey: principalKey,
		AuthCheck:    authCheck,
	})
	if err != nil {
		if errors.Is(err, stream.ErrAuthRevoked) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	defer handle.Close()

	if err := handle.CheckAuth(); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)

	var logCursor uint64
	if s.ring != nil {
		logCursor = s.ring.LatestSeq()
		if rawAfter := r.URL.Query().Get("after_seq"); rawAfter != "" {
			if parsed, pErr := strconv.ParseUint(rawAfter, 10, 64); pErr == nil {
				logCursor = parsed
			}
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	emitStopReason := func(err error) {
		reason := handle.CloseReason()
		if reason == "" {
			var revTyped *stream.AuthRevokedError
			if errors.As(err, &revTyped) && revTyped.Reason != "" {
				reason = revTyped.Reason
			} else if errors.As(context.Cause(handle.Context()), &revTyped) && revTyped.Reason != "" {
				reason = revTyped.Reason
			} else if errors.Is(err, stream.ErrAuthRevoked) || errors.Is(context.Cause(handle.Context()), stream.ErrAuthRevoked) {
				reason = "auth_revoked"
			} else {
				reason = "closed"
			}
		}
		_, _ = fmt.Fprintf(w, "event: shutdown\ndata: {\"reason\":%q}\n\n", reason)
		flusher.Flush()
	}

	drainRing := func() bool {
		if s.ring == nil {
			return true
		}
		for {
			select {
			case <-handle.Context().Done():
				emitStopReason(context.Cause(handle.Context()))
				return false
			default:
			}
			entries, dropped, nextSeq := s.ring.ReadAfter(logCursor, 64)
			if dropped == 0 && len(entries) == 0 {
				if nextSeq > logCursor {
					logCursor = nextSeq
				}
				return true
			}
			if dropped > 0 {
				if err := handle.CheckAuth(); err != nil {
					emitStopReason(err)
					return false
				}
				_, _ = fmt.Fprintf(w, "event: gap\ndata: {\"event\":\"gap\",\"dropped\":%d}\n\n", dropped)
				flusher.Flush()
			}
			for _, e := range entries {
				if err := handle.CheckAuth(); err != nil {
					emitStopReason(err)
					return false
				}
				payload, mErr := json.Marshal(map[string]any{
					"type":  "log_entry",
					"seq":   e.Seq,
					"level": e.Level,
					"time":  e.Time.Format(time.RFC3339),
					"msg":   e.Msg,
					"attrs": e.Attrs,
				})
				if mErr != nil {
					continue
				}
				_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
				flusher.Flush()
				if e.Seq > logCursor {
					logCursor = e.Seq
				}
			}
			if nextSeq > logCursor {
				logCursor = nextSeq
			}
			if len(entries) < 64 {
				return true
			}
		}
	}

	if !drainRing() {
		return
	}

	heartbeat := 20 * time.Second
	if s.sseHeartbeat > 0 {
		heartbeat = s.sseHeartbeat
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-handle.Context().Done():
			emitStopReason(context.Cause(handle.Context()))
			return
		default:
		}

		var ringWait <-chan struct{}
		if s.ring != nil {
			ringWait = s.ring.WaitCh()
			if s.ring.LatestSeq() > logCursor {
				if !drainRing() {
					return
				}
				continue
			}
		}

		select {
		case <-ringWait:
			if !drainRing() {
				return
			}
		case data, open := <-ch:
			if !open {
				return
			}
			if err := handle.CheckAuth(); err != nil {
				emitStopReason(err)
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		case <-ticker.C:
			if err := handle.CheckAuth(); err != nil {
				emitStopReason(err)
				return
			}
			_, _ = fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		case <-handle.Context().Done():
			emitStopReason(context.Cause(handle.Context()))
			return
		}
	}
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if s.authStore == nil {
		http.Error(w, "authentication not configured", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if err := s.authStore.ValidateAdmin(req.Username, req.Password); err != nil {
		if s.auditLog != nil {
			s.auditLog.Log(audit.AuditEvent{
				Timestamp: time.Now().UTC(),
				EventID:   ulid.Make().String(),
				ActorType: "admin",
				ActorID:   req.Username,
				Action:    "auth.login_failed",
				Result:    "denied",
				ClientIP:  r.RemoteAddr,
			})
		}
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}
	token, err := auth.NewSessionToken(req.Username, s.sessionSecret)
	if err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "muninn_session",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   s.tlsConfig != nil,
		MaxAge:   86400,
	})
	if s.auditLog != nil {
		s.auditLog.Log(audit.AuditEvent{
			Timestamp: time.Now().UTC(),
			EventID:   ulid.Make().String(),
			ActorType: "admin",
			ActorID:   req.Username,
			Action:    "auth.login",
			Result:    "ok",
			ClientIP:  r.RemoteAddr,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie("muninn_session"); err == nil && cookie.Value != "" {
		if s.authStore != nil && len(s.sessionSecret) > 0 {
			principalKey, ok, revErr := s.authStore.RevokeAdminSession(cookie.Value, s.sessionSecret)
			if revErr != nil {
				if principalKey != "" && s.streams != nil {
					s.streams.CancelByPrincipal(principalKey, "logout")
				}
				if s.auditLog != nil {
					s.auditLog.Log(audit.AuditEvent{
						Timestamp: time.Now().UTC(),
						EventID:   ulid.Make().String(),
						ActorType: "admin",
						ActorID:   "admin",
						Action:    "auth.logout",
						Result:    "error",
						ClientIP:  r.RemoteAddr,
					})
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to persist logout"})
				return
			}
			if ok && s.streams != nil {
				s.streams.CancelByPrincipal(principalKey, "logout")
			}
		} else if len(s.sessionSecret) > 0 {
			if _, err := auth.ParseSessionToken(cookie.Value, s.sessionSecret); err == nil && s.streams != nil {
				s.streams.CancelByPrincipal(auth.AdminSessionPrincipal(cookie.Value), "logout")
			}
		}
	}
	if s.auditLog != nil {
		s.auditLog.Log(audit.AuditEvent{
			Timestamp: time.Now().UTC(),
			EventID:   ulid.Make().String(),
			ActorType: "admin",
			ActorID:   "admin",
			Action:    "auth.logout",
			Result:    "ok",
			ClientIP:  r.RemoteAddr,
		})
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "muninn_session",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   s.tlsConfig != nil,
		MaxAge:   -1,
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	f, err := s.tmplFS.Open("index.html")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.Copy(w, f)
}

type statsMsg struct {
	Type string      `json:"type"`
	Data interface{} `json:"data"`
}

// broadcaster polls engine.Stat every 5s and pushes stats_update + workers_update
// to all SSE clients. It also does count-diff to detect new engrams and push memory_added.
func (s *Server) broadcaster(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	var prevCount int64

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.broadcastStats(ctx, &prevCount)
		}
	}
}

func (s *Server) broadcastStats(ctx context.Context, prevCount *int64) {
	// Server-wide on purpose: this feeds the console's live dashboard over
	// /events, which is behind the admin session.
	resp, err := s.engine.Stat(ctx, &rest.StatRequest{ServerWide: true})
	if err != nil {
		return
	}

	msg := statsMsg{
		Type: "stats_update",
		Data: map[string]interface{}{
			"engramCount":  resp.EngramCount,
			"vaultCount":   resp.VaultCount,
			"indexSize":    resp.IndexSize,
			"storageBytes": resp.StorageBytes,
		},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.hub.broadcast(data)

	// Push worker stats on every tick so the dashboard card stays live.
	ws := s.engine.WorkerStats()
	workerData, err := json.Marshal(statsMsg{Type: "workers_update", Data: ws})
	if err == nil {
		s.hub.broadcast(workerData)
	}

	// Count-diff: push memory_added if new engrams appeared.
	if *prevCount > 0 && resp.EngramCount > *prevCount {
		s.broadcastNewestEngram(ctx)
	}
	*prevCount = resp.EngramCount
}

func (s *Server) broadcastNewestEngram(ctx context.Context) {
	// Search all vaults so users who only use non-default vaults see live-feed events.
	vaults, err := s.engine.ListVaults(ctx)
	if err != nil || len(vaults) == 0 {
		return
	}

	var newestID, newestConcept, newestVault string
	var newestCreatedAt int64
	for _, vault := range vaults {
		resp, listErr := s.engine.ListEngrams(ctx, &rest.ListEngramsRequest{
			Vault:  vault,
			Limit:  1,
			Offset: 0,
			Sort:   "created",
		})
		if listErr != nil || len(resp.Engrams) == 0 {
			continue
		}
		e := resp.Engrams[0]
		if e.CreatedAt > newestCreatedAt {
			newestCreatedAt = e.CreatedAt
			newestID = e.ID
			newestConcept = e.Concept
			newestVault = e.Vault
		}
	}
	if newestID == "" {
		return
	}

	msg := statsMsg{
		Type: "memory_added",
		Data: map[string]interface{}{
			"id":        newestID,
			"concept":   newestConcept,
			"vault":     newestVault,
			"createdAt": newestCreatedAt,
		},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.hub.broadcast(data)
}
