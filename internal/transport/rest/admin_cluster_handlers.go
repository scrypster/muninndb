package rest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/replication"
	"github.com/scrypster/muninndb/internal/stream"
)

// ── Types ─────────────────────────────────────────────────────────────────────

type enableClusterRequest struct {
	NodeID        string                 `json:"node_id"`
	Members       []config.ClusterMember `json:"members"`
	Seeds         []string               `json:"seeds"`
	TLS           config.TLSConfig       `json:"tls"`
	Role          string                 `json:"role"`
	BindAddr      string                 `json:"bind_addr"`
	ClusterSecret string                 `json:"cluster_secret"`
	Secret        string                 `json:"secret"` // alias for cluster_secret
	CortexAddr    string                 `json:"cortex_addr"`
}

type clusterTokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	TTLSecs   int       `json:"ttl_seconds"`
}

type clusterSettingsRequest struct {
	HeartbeatMS   *int  `json:"heartbeat_ms"`
	SDOWNBeats    *int  `json:"sdown_beats"`
	CCSIntervalS  *int  `json:"ccs_interval_seconds"`
	ReconcileHeal *bool `json:"reconcile_on_heal"`
}

type testNodeRequest struct {
	Addr string `json:"addr"`
}

type testNodeResponse struct {
	Reachable bool   `json:"reachable"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ── Handlers ──────────────────────────────────────────────────────────────────

func (s *Server) handleAdminClusterOverview(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendJSON(w, http.StatusOK, clusterDisabledResponse{Enabled: false})
		return
	}
	var lifetime int
	if manager := s.joinTokenManager(); manager != nil {
		lifetime = int(manager.TTL().Seconds())
	}
	s.sendJSON(w, http.StatusOK, map[string]any{
		"enabled":                true,
		"info":                   s.clusterInfo(),
		"health":                 s.clusterHealth(),
		"consistency":            s.clusterConsistency(),
		"tls_configured":         s.coordinator.TLSManager() != nil,
		"secret_configured":      s.coordinator.ClusterSecret() != "",
		"join_token_ttl_seconds": lifetime,
	})
}

func (s *Server) handleAdminClusterToken(w http.ResponseWriter, r *http.Request) {
	tm := s.joinTokenManager()
	if tm == nil {
		s.sendError(r, w, http.StatusServiceUnavailable, ErrShardUnavailable, "cluster not enabled")
		return
	}
	tok, err := tm.Generate()
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, fmt.Sprintf("generate token: %v", err))
		return
	}
	s.sendJSON(w, http.StatusOK, clusterTokenResponse{
		Token:     tok,
		ExpiresAt: time.Now().Add(tm.TTL()),
		TTLSecs:   int(tm.TTL().Seconds()),
	})
}

func (s *Server) handleAdminClusterRegenerateToken(w http.ResponseWriter, r *http.Request) {
	s.handleAdminClusterToken(w, r)
}

func (s *Server) handleAdminClusterEnable(w http.ResponseWriter, r *http.Request) {
	// Idempotent: if cluster is already running, return success.
	if s.coordinator != nil {
		s.sendJSON(w, http.StatusOK, map[string]any{"enabled": true, "role": s.coordinator.Role()})
		return
	}
	var req enableClusterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "invalid JSON")
		return
	}
	if req.Role == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "role is required")
		return
	}
	validRoles := map[string]bool{"primary": true, "replica": true, "sentinel": true, "observer": true}
	if !validRoles[req.Role] {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "role must be one of: primary, replica, sentinel, observer")
		return
	}
	if req.BindAddr == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "bind_addr is required")
		return
	}
	if req.Role != "primary" && req.CortexAddr == "" && len(req.Seeds) == 0 && len(req.Members) == 0 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "cortex_addr is required for non-primary roles")
		return
	}
	// Accept "secret" as a convenience alias for "cluster_secret".
	if req.ClusterSecret == "" {
		req.ClusterSecret = req.Secret
	}

	// Start from defaults so fields like LeaseTTL and HeartbeatMS are never
	// persisted as zero (which would cause a crash on the next restart).
	cfg := config.ClusterDefaults()
	cfg.Enabled = true
	cfg.Role = req.Role
	cfg.BindAddr = req.BindAddr
	cfg.AdvertiseAddr = req.BindAddr
	cfg.ClusterSecret = req.ClusterSecret
	cfg.NodeID = req.NodeID
	cfg.Members = req.Members
	cfg.TLS = req.TLS
	cfg.Seeds = req.Seeds
	if req.CortexAddr != "" {
		cfg.Seeds = append([]string{req.CortexAddr}, cfg.Seeds...)
	}
	if len(cfg.Members) == 0 && len(cfg.Seeds) == 0 {
		if cfg.NodeID == "" {
			cfg.NodeID = "nid-" + rand.Text()
		}
		if cfg.ClusterSecret == "" {
			var secret [32]byte
			rand.Read(secret[:])
			cfg.ClusterSecret = hex.EncodeToString(secret[:])
		}
	}
	if _, err := cfg.Protocol3Members(); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, err.Error())
		return
	}
	if err := s.enableClusterRuntime(r.Context(), cfg); err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, fmt.Sprintf("enable cluster: %v", err))
		return
	}
	s.EmitAudit(r, "cluster.enable", "system", "cluster", "ok", nil)
	// 202, not 200: the configuration is accepted, clustering is not yet
	// running. See enableClusterRuntime for why a coordinator is never built in
	// a running process (#628) — reporting "enabled" here would be the exact
	// silently-wrong answer the change removes.
	slog.Warn("cluster: configuration saved; clustering starts on the next restart of this node",
		"role", req.Role, "bind_addr", req.BindAddr)
	s.sendJSON(w, http.StatusAccepted, map[string]any{
		"enabled":          false,
		"configured":       true,
		"restart_required": true,
		"role":             req.Role,
		"message":          "cluster configuration saved. Restart muninn on this node to start clustering — a coordinator started without a restart cannot replicate this node's writes.",
	})
}

func (s *Server) handleAdminClusterDisable(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	if _, ok := s.coordinator.(dynamicMembership); !ok {
		s.sendError(r, w, http.StatusConflict, ErrInvalidClusterRequest, fixedMembershipMessage)
		return
	}
	s.DisableCluster()
	if err := s.persistClusterDisabled(); err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, fmt.Sprintf("persist config: %v", err))
		return
	}
	s.EmitAudit(r, "cluster.disable", "system", "cluster", "ok", nil)
	s.sendJSON(w, http.StatusOK, map[string]any{"enabled": false})
}

func (s *Server) handleAdminClusterAddNode(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendError(r, w, http.StatusServiceUnavailable, ErrShardUnavailable, "cluster not enabled")
		return
	}
	var req struct {
		Addr  string `json:"addr"`
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "invalid JSON")
		return
	}
	if req.Addr == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "addr is required")
		return
	}
	members, ok := s.coordinator.(dynamicMembership)
	if !ok {
		s.sendError(r, w, http.StatusConflict, ErrInvalidClusterRequest, fixedMembershipMessage)
		return
	}
	tm := s.joinTokenManager()
	if tm != nil {
		if err := tm.Validate(req.Token); err != nil {
			s.sendError(r, w, http.StatusUnauthorized, ErrAuthFailed, fmt.Sprintf("token: %v", err))
			return
		}
	}
	members.ConnManager().AddPeer("pending-"+req.Addr, req.Addr)
	s.EmitAudit(r, "cluster.node_add", "system", req.Addr, "ok", nil)
	s.sendJSON(w, http.StatusAccepted, map[string]any{
		"addr":    req.Addr,
		"message": "peer registered; node should now connect and complete join handshake",
	})
}

func (s *Server) handleAdminClusterRemoveNode(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendError(r, w, http.StatusServiceUnavailable, ErrShardUnavailable, "cluster not enabled")
		return
	}
	nodeID := r.PathValue("id")
	if nodeID == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "node id is required in path")
		return
	}
	members, ok := s.coordinator.(dynamicMembership)
	if !ok {
		s.sendError(r, w, http.StatusConflict, ErrInvalidClusterRequest, fixedMembershipMessage)
		return
	}
	if r.URL.Query().Get("drain") == "true" {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if members.ReplicaLag(nodeID) == 0 {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if err := members.RemoveNode(nodeID); err != nil {
		if errors.Is(err, replication.ErrSelfRemoval) {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "cannot remove self from cluster")
			return
		}
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, fmt.Sprintf("remove node: %v", err))
		return
	}
	s.EmitAudit(r, "cluster.node_remove", "system", nodeID, "ok", nil)
	s.sendJSON(w, http.StatusOK, map[string]any{"removed": nodeID})
}

func (s *Server) handleAdminClusterFailover(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendError(r, w, http.StatusServiceUnavailable, ErrShardUnavailable, "cluster not enabled")
		return
	}
	if !s.coordinator.IsLeader() {
		s.sendError(r, w, http.StatusConflict, ErrVaultForbidden, "this node is not the current Cortex")
		return
	}
	var req struct {
		TargetNodeID string `json:"target_node_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "invalid JSON")
		return
	}
	if req.TargetNodeID == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "target_node_id is required")
		return
	}
	if err := s.coordinator.GracefulFailover(r.Context(), req.TargetNodeID); err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, fmt.Sprintf("failover: %v", err))
		return
	}
	s.EmitAudit(r, "cluster.failover", "system", "cluster", "ok", nil)
	s.sendJSON(w, http.StatusOK, map[string]any{"initiated": true, "target": req.TargetNodeID})
}

func (s *Server) handleAdminClusterRotateTLS(w http.ResponseWriter, r *http.Request) {
	if s.coordinator == nil {
		s.sendError(r, w, http.StatusServiceUnavailable, ErrShardUnavailable, "cluster not enabled")
		return
	}
	tls := s.coordinator.TLSManager()
	if tls == nil {
		s.sendError(r, w, http.StatusServiceUnavailable, ErrShardUnavailable, "TLS not configured")
		return
	}
	nodes := s.coordinator.KnownNodes()
	nodeID := ""
	if len(nodes) > 0 {
		nodeID = nodes[0].NodeID
	}
	if err := tls.RotateCert(nodeID); err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, fmt.Sprintf("rotate: %v", err))
		return
	}
	s.EmitAudit(r, "cluster.tls_rotate", "system", "cluster", "ok", nil)
	s.sendJSON(w, http.StatusOK, map[string]any{"rotated": true})
}

func (s *Server) handleAdminClusterGetSettings(w http.ResponseWriter, r *http.Request) {
	if s.dataDir == "" {
		s.sendJSON(w, http.StatusOK, config.ClusterDefaults())
		return
	}
	cfg, err := config.LoadClusterConfig(s.dataDir)
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, fmt.Sprintf("load config: %v", err))
		return
	}
	s.sendJSON(w, http.StatusOK, map[string]any{
		"heartbeat_ms":         cfg.HeartbeatMS,
		"sdown_beats":          cfg.SDOWNBeats,
		"ccs_interval_seconds": cfg.CCSIntervalS,
		"reconcile_on_heal":    cfg.ReconcileHeal,
	})
}

func (s *Server) handleAdminClusterSettings(w http.ResponseWriter, r *http.Request) {
	var req clusterSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "invalid JSON")
		return
	}
	if req.HeartbeatMS != nil && *req.HeartbeatMS <= 0 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "heartbeat_ms must be > 0")
		return
	}
	if req.SDOWNBeats != nil && *req.SDOWNBeats < 1 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "sdown_beats must be >= 1")
		return
	}
	if req.CCSIntervalS != nil && *req.CCSIntervalS < 5 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "ccs_interval_seconds must be >= 5")
		return
	}
	if members, ok := s.coordinator.(dynamicMembership); ok {
		if req.HeartbeatMS != nil {
			members.MSP().SetHeartbeatInterval(time.Duration(*req.HeartbeatMS) * time.Millisecond)
		}
		if req.SDOWNBeats != nil {
			members.MSP().SetMissedThreshold(*req.SDOWNBeats)
		}
		if req.CCSIntervalS != nil && members.CCSProbe() != nil {
			members.CCSProbe().SetInterval(time.Duration(*req.CCSIntervalS) * time.Second)
		}
		if req.ReconcileHeal != nil {
			members.SetReconcileOnHeal(*req.ReconcileHeal)
		}
	} else if s.coordinator != nil {
		s.sendError(r, w, http.StatusConflict, ErrInvalidClusterRequest, "protocol 3 does not support live settings changes")
		return
	}
	if err := s.applyAndPersistSettings(req); err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, fmt.Sprintf("persist settings: %v", err))
		return
	}
	s.sendJSON(w, http.StatusOK, map[string]any{"saved": true})
}

func (s *Server) handleAdminClusterTestNode(w http.ResponseWriter, r *http.Request) {
	var req testNodeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "invalid JSON")
		return
	}
	if req.Addr == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidClusterRequest, "addr is required")
		return
	}
	start := time.Now()
	reachable, testErr := replication.TestNodeReachability(r.Context(), req.Addr)
	resp := testNodeResponse{Reachable: reachable, LatencyMS: time.Since(start).Milliseconds()}
	if testErr != nil {
		resp.Error = testErr.Error()
	}
	s.sendJSON(w, http.StatusOK, resp)
}

type clusterEventErrorPayload struct {
	Error  string `json:"error"`
	Reason string `json:"reason"`
}

func classifyClusterEventsAuthErr(err error) error {
	switch {
	case errors.Is(err, auth.ErrSessionLoggedOut):
		return stream.AuthRevokedWithReason("logout", err)
	case errors.Is(err, auth.ErrSessionExpired):
		return stream.AuthRevokedWithReason("session_expired", err)
	default:
		return err
	}
}

func isClusterEventsAuthReason(reason string) bool {
	switch reason {
	case "logout", "session_expired", "session_invalid", "auth_revoked", "api_key_revoked", "capability_revoked", "vault_retired":
		return true
	default:
		return false
	}
}

func clusterEventsAuthErrorPayload(handle *stream.Handle, err error) clusterEventErrorPayload {
	var revTyped *stream.AuthRevokedError
	reason := handle.CloseReason()
	if reason == "" {
		if errors.As(err, &revTyped) && revTyped.Reason != "" {
			reason = revTyped.Reason
		} else if errors.As(context.Cause(handle.Context()), &revTyped) && revTyped.Reason != "" {
			reason = revTyped.Reason
		}
	}

	switch {
	case reason == "logout" || errors.Is(err, auth.ErrSessionLoggedOut):
		return clusterEventErrorPayload{
			Error:  "admin session logged out",
			Reason: "logout",
		}
	case reason == "session_expired" || errors.Is(err, auth.ErrSessionExpired):
		return clusterEventErrorPayload{
			Error:  auth.ErrSessionExpired.Error(),
			Reason: "session_expired",
		}
	case errors.Is(err, auth.ErrSessionInvalid):
		return clusterEventErrorPayload{
			Error:  auth.ErrSessionInvalid.Error(),
			Reason: "session_invalid",
		}
	default:
		if reason == "" || reason == "closed" {
			reason = "auth_revoked"
		}
		return clusterEventErrorPayload{
			Error:  "admin session revoked",
			Reason: reason,
		}
	}
}

func (s *Server) handleAdminClusterEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.sendError(r, w, http.StatusInternalServerError, ErrInternal, "streaming not supported")
		return
	}

	principalKey := auth.PrincipalKeyFromContext(r.Context())
	var authCheck func() error
	if s.authStore != nil {
		if auth.AdminSessionFromContext(r.Context()) {
			reqCtx := r.Context()
			authCheck = func() error {
				return classifyClusterEventsAuthErr(s.authStore.StreamStillAuthorized(reqCtx, ""))
			}
		} else if len(s.sessionSecret) > 0 {
			if cookie, err := r.Cookie("muninn_session"); err == nil && cookie.Value != "" {
				if principalKey == "" {
					principalKey = auth.AdminSessionPrincipal(cookie.Value)
				}
				tok := cookie.Value
				authCheck = func() error {
					return classifyClusterEventsAuthErr(s.authStore.ValidateAdminSession(tok, s.sessionSecret))
				}
			}
		}
	}

	handle, regErr := s.streams.Register(r.Context(), stream.StreamMeta{
		Kind:         stream.KindRESTClusterEvents,
		PrincipalKey: principalKey,
		AuthCheck:    authCheck,
	})
	if regErr != nil {
		if errors.Is(regErr, stream.ErrAuthRevoked) {
			s.sendError(r, w, http.StatusUnauthorized, ErrAuthFailed, regErr.Error())
			return
		}
		s.sendError(r, w, http.StatusServiceUnavailable, ErrShardUnavailable, "server shutting down")
		return
	}
	defer handle.Close()

	if err := handle.CheckAuth(); err != nil {
		s.sendError(r, w, http.StatusUnauthorized, ErrAuthFailed, err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	if s.coordinator == nil {
		fmt.Fprintf(w, "event: error\ndata: {\"error\":\"cluster not enabled\"}\n\n")
		flusher.Flush()
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	ch, unsub := s.coordinator.Subscribe()
	defer unsub()

	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	keepalive := sseKeepaliveInterval
	if s.sseKeepalive > 0 {
		keepalive = s.sseKeepalive
	}
	ping := time.NewTicker(keepalive)
	defer ping.Stop()

	ctx := handle.Context()
	emitTerminal := func(err error) {
		if r.Context().Err() != nil {
			return
		}
		closeErr := handle.CloseErr()
		reason := handle.CloseReason()
		if errors.Is(err, stream.ErrAuthRevoked) ||
			errors.Is(closeErr, stream.ErrAuthRevoked) ||
			errors.Is(context.Cause(ctx), stream.ErrAuthRevoked) ||
			isClusterEventsAuthReason(reason) {
			authErr := err
			if !errors.Is(authErr, stream.ErrAuthRevoked) && errors.Is(closeErr, stream.ErrAuthRevoked) {
				authErr = closeErr
			}
			payload, _ := json.Marshal(clusterEventsAuthErrorPayload(handle, authErr))
			_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", payload)
			flusher.Flush()
			return
		}
		if reason != "" && reason != "closed" {
			_, _ = fmt.Fprintf(w, "event: shutdown\ndata: {\"reason\":%q}\n\n", reason)
			flusher.Flush()
		}
	}

	var lastSeq uint64
	for {
		select {
		case <-ctx.Done():
			emitTerminal(context.Cause(ctx))
			return
		case <-ping.C:
			if err := handle.CheckAuth(); err != nil {
				emitTerminal(err)
				return
			}
			_, _ = fmt.Fprintf(w, "event: ping\ndata: {}\n\n")
			flusher.Flush()
		case <-ch:
			if err := handle.CheckAuth(); err != nil {
				emitTerminal(err)
				return
			}
			entries, err := s.coordinator.ReadSince(lastSeq, 50)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if err := handle.CheckAuth(); err != nil {
					emitTerminal(err)
					return
				}
				data, _ := json.Marshal(map[string]any{
					"seq": e.Seq, "op": e.Op.String(), "key": string(e.Key),
				})
				_, _ = fmt.Fprintf(w, "event: entry\ndata: %s\n\n", data)
				flusher.Flush()
				lastSeq = e.Seq
			}
		}
	}
}

// joinTokenManager returns the coordinator's token manager, or nil.
func (s *Server) joinTokenManager() *replication.JoinTokenManager {
	if s.coordinator == nil {
		return nil
	}
	return s.coordinator.JoinTokenManager()
}
