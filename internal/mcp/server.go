package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/scrypster/muninndb/internal/app"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/metrics"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/stream"
)

// MCPServer serves the MCP JSON-RPC 2.0 protocol on a single HTTP mux.
type MCPServer struct {
	engine EngineInterface
	// storageWritable reports whether the data directory accepts writes — the
	// same cached probe REST /api/health reports as db_writable. nil = not
	// wired (muninn_status then reports storage "unknown").
	storageWritable  func() bool
	token            string              // required Bearer token (mdb_ static token); empty = no auth
	authKeys         apiKeyValidator     // optional: enables mk_ vault API key auth; nil = disabled
	capKeys          capabilityValidator // optional: enables cap_ capability auth (RFC #597); nil = disabled
	authStore        *auth.Store
	agentVaultCreate bool // opt-in: MUNINN_AGENT_VAULT_CREATE (default off, secure-by-default)
	srv              *http.Server
	// writeGate is the cluster single-writer gate (#596); nil = standalone.
	writeGate func() error
	tlsConfig *tls.Config // nil = plain TCP

	sseSessionsMu      sync.RWMutex
	sseSessions        map[string]*sseSession
	streamableSessions map[string]*sseSession
	revokedSessionIDs  map[string]time.Time

	streams         *stream.Registry
	cursors         *app.CursorCodec
	sseWriteTimeout time.Duration
	bootNonce       string

	prospective bool
	noticeMu    sync.Mutex
	noticeSeen  map[string]map[string]struct{}
}

type sseMessage struct {
	data   []byte
	permit *stream.Permit
}

type sseSession struct {
	ch     chan sseMessage
	token  string
	handle *stream.Handle
}

func (sess *sseSession) drainPermits() {
	for {
		select {
		case msg, ok := <-sess.ch:
			if !ok {
				return
			}
			msg.permit.Release()
		default:
			return
		}
	}
}

func (s *MCPServer) SetStreamRegistry(reg *stream.Registry) {
	if reg != nil {
		s.streams = reg
		if s.authStore != nil {
			s.authStore.RegisterRevocationHook(s, func(principalKey, reason string) {
				reg.CancelByPrincipal(principalKey, reason)
			})
		}
	}
}

func (s *MCPServer) SetCursorSecret(secret []byte) {
	s.cursors = app.NewCursorCodec(secret, 0, nil)
}

func (s *MCPServer) SetBootNonce(nonce string) {
	s.bootNonce = nonce
}

func (s *MCPServer) effectiveSSEWriteTimeout() time.Duration {
	if s.sseWriteTimeout > 0 {
		return s.sseWriteTimeout
	}
	return 5 * time.Second
}

// New creates an MCPServer. addr is the listen address (e.g., ":8750").
// token is the required static Bearer token (mdb_ style); pass "" to disable auth.
// keyAuth, if non-nil, enables mk_ vault API key authentication with automatic vault pinning.
// capAuth, if non-nil, enables cap_ capability token authentication (RFC #597).
// tlsConfig, if non-nil, enables TLS on the listener.
func New(addr string, eng EngineInterface, token string, keyAuth apiKeyValidator, capAuth capabilityValidator, tlsConfig *tls.Config) *MCPServer {
	// muninn_create_workflow_vault opt-in: default off (secure-by-default).
	agentVaultCreate := os.Getenv("MUNINN_AGENT_VAULT_CREATE") == "1"
	s := &MCPServer{
		engine:             eng,
		token:              token,
		authKeys:           keyAuth,
		capKeys:            capAuth,
		agentVaultCreate:   agentVaultCreate,
		sseSessions:        make(map[string]*sseSession),
		streamableSessions: make(map[string]*sseSession),
		revokedSessionIDs:  make(map[string]time.Time),
		streams:            stream.NewRegistry(stream.DefaultConfig()),
		cursors:            app.NewCursorCodec(nil, 0, nil),
		prospective:        os.Getenv("MUNINN_PROSPECTIVE") == "1",
		noticeSeen:         make(map[string]map[string]struct{}),
		tlsConfig:          tlsConfig,
	}
	if as, ok := capAuth.(*auth.Store); ok {
		s.authStore = as
	} else if as, ok := keyAuth.(*auth.Store); ok {
		s.authStore = as
	}
	if s.authStore != nil {
		reg := s.streams
		s.authStore.RegisterRevocationHook(s, func(principalKey, reason string) {
			reg.CancelByPrincipal(principalKey, reason)
		})
	}
	mux := http.NewServeMux()
	post := s.withMiddleware(s.handleStreamablePost)
	message := s.withMiddleware(s.handleSSEMessage)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		slog.Info("mcp: request", "method", r.Method, "path", r.URL.Path, "auth", r.Header.Get("Authorization") != "")
		switch r.Method {
		case http.MethodPost:
			post(w, r)
		case http.MethodGet:
			s.handleSSE(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/mcp/message", func(w http.ResponseWriter, r *http.Request) {
		slog.Info("mcp: SSE message", "method", r.Method, "path", r.URL.Path, "auth", r.Header.Get("Authorization") != "")
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		message(w, r)
	})
	mux.HandleFunc("/mcp/tools", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.withMiddleware(s.handleListTools)(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/mcp/health", s.handleHealth)
	s.srv = &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	return s
}

func (s *MCPServer) Serve() error {
	ln, err := net.Listen("tcp", s.srv.Addr)
	if err != nil {
		return err
	}
	return s.ServeListener(ln)
}

func (s *MCPServer) ServeListener(ln net.Listener) error {
	if s.tlsConfig != nil {
		ln = tls.NewListener(ln, s.tlsConfig)
		slog.Info("mcp: TLS enabled", "addr", ln.Addr().String())
	}
	return s.srv.Serve(ln)
}

func (s *MCPServer) Shutdown(ctx context.Context) error {
	if s.streams != nil {
		s.streams.CancelByKind(stream.KindMCPSSE, "shutdown")
	}
	return s.srv.Shutdown(ctx)
}

func (s *MCPServer) Close() error {
	if s.streams != nil {
		s.streams.CancelByKind(stream.KindMCPSSE, "shutdown")
	}
	return s.srv.Close()
}

// withMiddleware wraps a handler with: body size limit → auth check.
func (s *MCPServer) withMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Enforce 1MB body limit before any processing.
		if r.ContentLength > 1<<20 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			w.Write([]byte(`{"jsonrpc":"2.0","error":{"code":-32700,"message":"request body too large"}}`))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

		a := authFromRequest(r, s.token, s.authKeys, s.capKeys)
		if !a.Authorized {
			unauthorized(w)
			return
		}
		next(w, r.WithContext(contextWithAuth(r.Context(), a)))
	}
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	sendError(w, nil, -32001, "unauthorized")
}

func (s *MCPServer) handleRPC(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	var req JSONRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, nil, -32700, "parse error")
		return
	}
	if req.JSONRPC != "2.0" {
		sendError(w, req.ID, -32600, "invalid request: jsonrpc must be '2.0'")
		return
	}

	a := authFromContext(r.Context())
	switch {
	case req.Method == "initialize":
		s.handleInitialize(w, &req)
	case strings.HasPrefix(req.Method, "notifications/"):
		// MCP Streamable HTTP spec: notifications are fire-and-forget; respond
		// with 202 Accepted and no body.  200 OK breaks strict clients (e.g. Codex).
		w.WriteHeader(http.StatusAccepted)
	case req.Method == "ping":
		sendResult(w, req.ID, map[string]any{})
	case req.Method == "tools/list":
		sendResult(w, req.ID, map[string]any{"tools": exposedToolDefinitions(r)})
	case req.Method == "tools/call":
		s.dispatchToolCall(ctx, w, &req, a)
	case req.Method == "":
		sendError(w, req.ID, -32601, "method not found: method is required")
	default:
		sendError(w, req.ID, -32601, "method not found: "+req.Method)
	}
}

// SetWriteGate installs the cluster single-writer gate (#596). cmd/muninn wires
// it to the ClusterCoordinator when cluster mode is enabled.
func (s *MCPServer) SetWriteGate(g func() error) { s.writeGate = g }

func (s *MCPServer) dispatchToolCall(ctx context.Context, w http.ResponseWriter, req *JSONRPCRequest, a AuthContext) {
	if req.Params == nil {
		sendError(w, req.ID, -32602, "invalid params: params required")
		return
	}

	args := req.Params.Arguments
	if args == nil {
		args = make(map[string]any)
	}

	// Resolve vault — pinned to key's vault when authenticated via mk_ API key.
	vault, errMsg := resolveVault(a.Vault, args)
	if errMsg != "" {
		sendError(w, req.ID, -32602, "invalid params: "+errMsg)
		return
	}

	// Mode enforcement for mk_ vault keys and cap_ capability tokens (RFC #597).
	// Fail-closed: unknown tools (not in either classification list) are blocked
	// for both observe and write modes. Only full-mode credentials bypass this
	// check. The body switches on a.Mode, which is populated for both credential
	// types, so only the guard condition needed to include capabilities.
	if a.IsAPIKey || a.IsCapability {
		toolName := req.Params.Name
		if spec, ok := app.DefaultCatalog().LookupMCP(toolName); ok && spec.FullOnly {
			if err := app.DefaultCatalog().Authorize(spec, a.Mode, false); err != nil {
				sendMappedError(w, req.ID, err)
				return
			}
		}
		switch a.Mode {
		case auth.ModeObserve:
			if !isReadOnlyTool(toolName) {
				sendError(w, req.ID, -32001, "forbidden: observe-mode key cannot call this tool")
				return
			}
		case auth.ModeWrite:
			if !isMutatingTool(toolName) {
				sendError(w, req.ID, -32001, "forbidden: write-mode key cannot call this tool")
				return
			}
		case auth.ModeAppend:
			// Append: read + create-new only. Destructive/modifying mutating
			// tools (forget/evolve/trust/merge/…) are refused. The engine also
			// refuses Evolve/Forget for append-mode as a transport-agnostic
			// backstop, so this is defense in depth, not the only gate.
			if !isReadOnlyTool(toolName) && !isAdditiveTool(toolName) {
				sendError(w, req.ID, -32001, "forbidden: append-mode key cannot call this tool (create-new and read only)")
				return
			}
		case auth.ModeFull:
			// full mode: no tool restriction within the pinned vault.
		default:
			// Unknown mode — fail-closed.
			sendError(w, req.ID, -32001, "forbidden: unrecognized key mode")
			return
		}
	}

	// Cluster single-writer gate (#596). Every mutating tool is refused on a
	// non-Cortex node with the leader named, rather than being accepted locally
	// and silently never replicated. isMutatingTool is the same classification
	// the write-mode credential check above uses, so a new mutating tool is
	// covered the moment it is classified — there is no second list.
	//
	// Read tools are untouched: a Lobe serving reads is the entire point of a
	// Lobe. This runs AFTER credential checks so an unauthenticated caller
	// cannot use it to learn cluster topology.
	if s.writeGate != nil && isMutatingTool(req.Params.Name) {
		if err := s.writeGate(); err != nil {
			sendError(w, req.ID, -32002, err.Error())
			return
		}
	}

	// muninn_create_workflow_vault is privileged: it requires an mk_ full-mode
	// key AND the opt-in flag. A cap_ bearer (IsCapability, not IsAPIKey) is
	// rejected here — this is the structural recursion guard. No capability can
	// mint further capabilities, because capabilities do not satisfy IsAPIKey.
	// This check runs BEFORE handler dispatch (handlers do not receive
	// AuthContext) and AFTER mode enforcement. Write-mode keys pass mode
	// enforcement (the tool is mutating) but fail here because Mode != ModeFull.
	// NOTE: the guard deliberately checks IsAPIKey, NOT IsCapability — this is
	// the security-critical invariant (see TestCreateWorkflowVault_RecursionGuard).
	if req.Params.Name == "muninn_create_workflow_vault" {
		if !s.agentVaultCreate {
			sendError(w, req.ID, -32001, "forbidden: agent vault creation disabled (set MUNINN_AGENT_VAULT_CREATE=1)")
			return
		}
		if !(a.IsAPIKey && a.Mode == auth.ModeFull) {
			sendError(w, req.ID, -32001, "forbidden: muninn_create_workflow_vault requires a full-mode mk_ key")
			return
		}
	}

	if s.authStore != nil {
		release, err := s.authStore.BeginVaultUse(vault)
		if err != nil {
			sendError(w, req.ID, -32001, "forbidden: vault unavailable")
			return
		}
		defer release()
	}
	if a.IsAPIKey && s.authKeys != nil {
		key, err := s.authKeys.ValidateAPIKey(a.Token)
		if err != nil || key.Vault != vault || key.Mode != a.Mode {
			sendError(w, req.ID, -32001, "forbidden: invalid api key")
			return
		}
	}
	if a.IsCapability && s.capKeys != nil {
		cap, err := s.capKeys.ValidateCapability(a.Token)
		if err != nil || cap.Vault != vault || cap.Mode != a.Mode {
			sendError(w, req.ID, -32001, "forbidden: invalid capability")
			return
		}
	}

	handler, found := s.toolHandlers()[req.Params.Name]
	if !found {
		sendError(w, req.ID, -32602, "unknown tool: "+req.Params.Name)
		return
	}

	// COG-11: inject the credential's mode into ctx so engine-layer code (e.g.
	// engine.go:2005's auth.ObserveFromContext(ctx)) can see it. gRPC
	// (internal/transport/grpc/server.go:172) and REST (internal/auth/middleware.go:49)
	// already do this; the MCP surface must match so observe-mode credentials get
	// ReadOnly=true and skip Hebbian/PAS/activation-log side effects.
	//
	// An authorized session with no explicit mode — the static mdb_ token and the
	// open-server (zero-config) deployment, which both have full tool access — is
	// mapped to ModeFull, matching REST's public path (internal/auth/middleware.go:74).
	// Without this, resolveTrust (SEC-14) would reject trust=verified on the default
	// deployment even though the caller has full access. mk_/cap_ sessions carry
	// their real key/cap Mode and are left untouched, so an observe key still cannot
	// stamp verified.
	mode := a.Mode
	if mode == "" && a.Authorized {
		mode = auth.ModeFull
	}
	ctx = context.WithValue(ctx, auth.ContextMode, mode)
	// Label pipeline: the engine (the only holder of k_q) hashes the raw
	// credential and MCP session into the ids a recall event and a label
	// record. Raw values are never persisted or logged.
	rawSession, _ := ctx.Value(noticeSessionCtxKey{}).(string)
	ctx = auth.WithCallerIdentity(ctx, a.Token, rawSession)
	// Who may see per-id feedback outcomes: a credential that can READ this
	// vault (it could recall the same facts anyway); a write-mode key gets the
	// uniform response. An unpinned credential may read every vault, so a
	// wrong-vault label can name the vault it belongs to.
	ctx = withFeedbackAccess(ctx, feedbackAccess{canRead: mode != auth.ModeWrite, allVaults: a.Vault == ""})
	// An observe credential is always effectively read-only, for every tool:
	// none of its loads may stamp the L1 cache's access time, which later
	// recalls score as recency (engine.Read and recall already honour this
	// per call; tools without a read_only flag of their own did not).
	if mode == auth.ModeObserve {
		ctx = storage.ContextWithNoAccessCacheStamp(ctx)
	}

	tw := &toolCallWriter{ResponseWriter: w}
	handler(ctx, tw, req.ID, vault, args)
	if tw.rejectReason != "" {
		// req.Params.Name is a registered tool here (found above), so the tool
		// label is bounded by the tool table.
		metrics.MCPArgRejectionsTotal.WithLabelValues(req.Params.Name, tw.rejectReason).Inc()
	}
}

// Argument-shape rejection reasons (the closed label set of
// muninn_mcp_arg_rejections_total).
const (
	argRejectInvalidParams    = "invalid_params"    // generic: any other -32602
	argRejectMissingField     = "missing_field"     // a required argument is absent or empty
	argRejectConflictingAlias = "conflicting_alias" // an argument and its accepted alias disagree
)

// toolCallWriter wraps the response writer for one tool call so a handler's
// argument rejection can be counted without threading a recorder through
// every handler signature. Unwrap keeps http.ResponseController working.
type toolCallWriter struct {
	http.ResponseWriter
	rejectReason string
}

func (w *toolCallWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// sendArgError is sendError(-32602) with a specific rejection reason for the
// argument-rejection counter.
func sendArgError(w http.ResponseWriter, id json.RawMessage, reason, message string) {
	if tw, ok := w.(*toolCallWriter); ok {
		tw.rejectReason = reason
	}
	sendError(w, id, -32602, message)
}

// toolHandlerFunc is the signature every MCP tool handler shares.
type toolHandlerFunc func(context.Context, http.ResponseWriter, json.RawMessage, string, map[string]any)

// toolHandlers is the tool dispatch table: the single authoritative list of
// which tool names this server serves. It was a map literal inside
// dispatchToolCall until #731, with registeredToolNames() a hand-maintained
// mirror of it kept in sync by a comment. A tool present here but missing from
// that mirror was invisible to every classification test, so the mirror is now
// derived from these keys instead (see registeredToolNames).
func (s *MCPServer) toolHandlers() map[string]toolHandlerFunc {
	return map[string]toolHandlerFunc{
		"muninn_remember":       s.handleRemember,
		"muninn_remember_batch": s.handleRememberBatch,
		"muninn_recall":         s.handleRecall,
		"muninn_read":           s.handleRead,
		"muninn_forget":         s.handleForget,
		"muninn_link":           s.handleLink,
		"muninn_contradictions": s.handleContradictions,
		"muninn_status":         s.handleStatus,
		"muninn_evolve":         s.handleEvolve,
		"muninn_resolve_fork":   s.handleResolveFork,
		"muninn_consolidate":    s.handleConsolidate,
		"muninn_session":        s.handleSession,
		"muninn_decide":         s.handleDecide,
		// Epic 18: tools 12-17
		"muninn_restore":                   s.handleRestore,
		"muninn_traverse":                  s.handleTraverse,
		"muninn_explain":                   s.handleExplain,
		"muninn_state":                     s.handleState,
		"muninn_compare_and_set":           s.handleCompareAndSet,
		"muninn_claim":                     s.handleClaim,
		"muninn_release":                   s.handleRelease,
		"muninn_list_deleted":              s.handleListDeleted,
		"muninn_retry_enrich":              s.handleRetryEnrich,
		"muninn_get_enrichment_candidates": s.handleGetEnrichmentCandidates,
		"muninn_apply_enrichment":          s.handleApplyEnrichment,
		"muninn_guide":                     s.handleGuide,
		// Hierarchical memory tools
		"muninn_where_left_off": s.handleWhereLeftOff,

		"muninn_remember_tree": s.handleRememberTree,
		"muninn_recall_tree":   s.handleRecallTree,
		"muninn_add_child":     s.handleAddChild,

		// Entity reverse index
		"muninn_find_by_entity": s.handleFindByEntity,

		// Entity lifecycle state
		"muninn_entity_state":       s.handleEntityState,
		"muninn_entity_state_batch": s.handleEntityStateBatch,

		// Entity cluster detection
		"muninn_entity_clusters": s.handleEntityClusters,

		// Knowledge graph export
		"muninn_export_graph": s.handleExportGraph,

		// Entity similarity detection and merge
		"muninn_similar_entities": s.handleSimilarEntities,
		"muninn_merge_entity":     s.handleMergeEntity,

		// Entity timeline
		"muninn_entity_timeline": s.handleEntityTimeline,

		// Enrichment replay
		"muninn_replay_enrichment": s.handleReplayEnrichment,

		// Provenance audit trail
		"muninn_provenance": s.handleProvenance,

		// Explicit feedback (useful=true reinforces access; see the tool description)
		"muninn_feedback": s.handleFeedback,

		// Entity aggregate view
		"muninn_entity":   s.handleEntity,
		"muninn_entities": s.handleEntities,

		// Trust label
		"muninn_trust": s.handleSetTrust,

		// In-place retag (#720)
		"muninn_update_tags": s.handleUpdateTags,

		// RFC #597: privileged workflow-vault creation (recursion-guarded in
		// dispatchToolCall).
		"muninn_create_workflow_vault": s.handleCreateWorkflowVault,

		// THE PUSH: prospective memory (arm an intention on entity cues).
		"muninn_intend": s.handleIntend,
	}
}

// registeredToolNames returns, sorted, the tool names registered in the handler
// dispatch map. Tests use it to verify that the classification tables cover
// every registered tool. It is DERIVED from toolHandlers() rather than
// hand-maintained, so a tool cannot be registered without the classification
// tests seeing it (#731).
//
// The zero-value receiver is never invoked — only the method VALUES are built,
// to take their keys — so no handler runs and nothing dereferences it.
func registeredToolNames() []string {
	handlers := new(MCPServer).toolHandlers()
	names := make([]string, 0, len(handlers))
	for name := range handlers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *MCPServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	a := authFromRequest(r, s.token, s.authKeys, s.capKeys)
	if !a.Authorized {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	sessionID := newSessionID()
	var streamID string
	if a.Token != "" {
		streamID = r.Header.Get(mcpSessionHeader)
	}

	principalKey := auth.TokenPrincipal(a.Token)
	var authCheck func() error
	if a.IsAPIKey || a.IsCapability {
		tok := a.Token
		authCheck = func() error {
			refreshed := authFromToken(tok, s.token, s.authKeys, s.capKeys)
			if !refreshed.Authorized {
				return errors.New("credential no longer valid")
			}
			return nil
		}
	}

	handle, err := s.streams.Register(r.Context(), stream.StreamMeta{
		Kind:         stream.KindMCPSSE,
		SessionID:    sessionID,
		Vault:        a.Vault,
		PrincipalKey: principalKey,
		AuthCheck:    authCheck,
	})
	if err != nil {
		if errors.Is(err, stream.ErrAuthRevoked) {
			unauthorized(w)
			return
		}
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	if err := handle.CheckAuth(); err != nil {
		handle.Close()
		unauthorized(w)
		return
	}

	queueCap := s.streams.Config().SessionMaxItems
	if queueCap < 1 {
		queueCap = stream.DefaultSessionMaxItems
	}
	sess := &sseSession{
		ch:     make(chan sseMessage, queueCap),
		token:  a.Token,
		handle: handle,
	}

	s.sseSessionsMu.Lock()
	if streamID != "" {
		if s.streamableSessions[streamID] != nil {
			s.sseSessionsMu.Unlock()
			handle.Close()
			http.Error(w, "session already streaming", http.StatusConflict)
			return
		}
		s.streamableSessions[streamID] = sess
	}
	s.sseSessions[sessionID] = sess
	s.sseSessionsMu.Unlock()

	defer func() {
		wasRevoked := errors.Is(context.Cause(handle.Context()), stream.ErrAuthRevoked)
		s.sseSessionsMu.Lock()
		delete(s.sseSessions, sessionID)
		if streamID != "" && s.streamableSessions[streamID] == sess {
			delete(s.streamableSessions, streamID)
		}
		if wasRevoked {
			now := time.Now()
			if len(s.revokedSessionIDs) >= 1024 {
				for k, exp := range s.revokedSessionIDs {
					if now.After(exp) {
						delete(s.revokedSessionIDs, k)
					}
				}
				if len(s.revokedSessionIDs) >= 1024 {
					for k := range s.revokedSessionIDs {
						delete(s.revokedSessionIDs, k)
						if len(s.revokedSessionIDs) < 512 {
							break
						}
					}
				}
			}
			s.revokedSessionIDs[sessionID] = now.Add(5 * time.Minute)
		}
		s.sseSessionsMu.Unlock()
		handle.Close()
		sess.drainPermits()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	rc := http.NewResponseController(w)
	msgEndpoint := fmt.Sprintf("/mcp/message?sessionId=%s", sessionID)
	fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", msgEndpoint)
	flusher.Flush()

	slog.Info("mcp: SSE stream open", "session", sessionID[:8])
	ctx := handle.Context()
	keepalive := time.NewTicker(30 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			reason := handle.CloseReason()
			if errors.Is(context.Cause(ctx), stream.ErrAuthRevoked) && r.Context().Err() == nil {
				_ = rc.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
				_, _ = fmt.Fprintf(w, "event: error\ndata: {\"error\":\"unauthorized\",\"reason\":\"auth_revoked\"}\n\n")
				flusher.Flush()
			} else if reason != "" && reason != "closed" && r.Context().Err() == nil {
				_ = rc.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
				_, _ = fmt.Fprintf(w, "event: shutdown\ndata: {\"reason\":%q,\"reconnect\":true}\n\n", reason)
				flusher.Flush()
			}
			slog.Info("mcp: SSE stream closed", "session", sessionID[:8], "reason", reason)
			return
		case <-keepalive.C:
			if err := handle.CheckAuth(); err != nil {
				_ = rc.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
				_, _ = fmt.Fprintf(w, "event: error\ndata: {\"error\":\"unauthorized\",\"reason\":\"auth_revoked\"}\n\n")
				flusher.Flush()
				return
			}
			_ = rc.SetWriteDeadline(time.Now().Add(s.effectiveSSEWriteTimeout()))
			_, wErr := fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
			_ = rc.SetWriteDeadline(time.Time{})
			if wErr != nil {
				handle.Cancel("wedged")
				return
			}
		case msg, ok := <-sess.ch:
			if !ok {
				slog.Info("mcp: SSE channel closed", "session", sessionID[:8])
				return
			}
			keepGoing := func(m sseMessage) bool {
				defer m.permit.Release()
				if err := handle.CheckAuth(); err != nil {
					_ = rc.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
					_, _ = fmt.Fprintf(w, "event: error\ndata: {\"error\":\"unauthorized\",\"reason\":\"auth_revoked\"}\n\n")
					flusher.Flush()
					return false
				}
				_ = rc.SetWriteDeadline(time.Now().Add(s.effectiveSSEWriteTimeout()))
				_, wErr := fmt.Fprintf(w, "event: message\ndata: %s\n\n", m.data)
				flusher.Flush()
				_ = rc.SetWriteDeadline(time.Time{})
				if wErr != nil {
					_ = rc.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
					_, _ = fmt.Fprintf(w, "event: close\ndata: {\"reason\":\"slow_consumer\",\"reconnect\":true}\n\n")
					flusher.Flush()
					handle.Cancel("wedged")
					return false
				}
				slog.Info("mcp: SSE flushed event", "session", sessionID[:8], "bytes", len(m.data))
				return true
			}(msg)
			if !keepGoing {
				return
			}
		}
	}
}

// handleSSEMessage handles POST requests from SSE clients, processes the RPC,
// and pushes the response to the client's SSE stream.
func (s *MCPServer) handleSSEMessage(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("sessionId")
	if sessionID == "" {
		http.Error(w, "missing sessionId", http.StatusBadRequest)
		return
	}

	s.sseSessionsMu.RLock()
	sess, exists := s.sseSessions[sessionID]
	revokedExp, wasRevoked := s.revokedSessionIDs[sessionID]
	s.sseSessionsMu.RUnlock()
	if !exists {
		if wasRevoked && time.Now().Before(revokedExp) {
			unauthorized(w)
			return
		}
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}

	caller := authFromContext(r.Context())
	if r.Header.Get("Authorization") == "" && sess.token != "" {
		caller = authFromToken(sess.token, s.token, s.authKeys, s.capKeys)
	}
	if !caller.Authorized || !sess.matches(caller.Token) {
		unauthorized(w)
		return
	}
	ctx := contextWithAuth(r.Context(), caller)
	s.processAndPushSSE(w, r.WithContext(withNoticeSession(ctx, sessionID)), sess)
}

func (sess *sseSession) matches(token string) bool {
	if sess.token == "" {
		return token == ""
	}
	return auth.ValidateStaticToken(token, sess.token)
}

func (s *MCPServer) handleStreamablePost(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get(mcpSessionHeader)
	if id != "" {
		r = r.WithContext(withNoticeSession(r.Context(), id))
		s.sseSessionsMu.RLock()
		sess := s.streamableSessions[id]
		s.sseSessionsMu.RUnlock()
		if sess != nil && sess.matches(authFromContext(r.Context()).Token) {
			s.processAndPushSSE(w, r, sess)
			return
		}
	}
	s.handleRPC(w, r)
}

type sseResponse struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *sseResponse) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *sseResponse) Write(data []byte) (int, error) {
	return w.body.Write(data)
}

func (s *MCPServer) processAndPushSSE(w http.ResponseWriter, r *http.Request, sess *sseSession) {
	baseline := int64(app.MCPMaxPageBytes)
	if maxSess := s.streams.Config().SessionMaxBytes; maxSess > 0 && baseline > maxSess/2 {
		baseline = maxSess / 2
		if baseline < 256 {
			baseline = 256
		}
	}
	estBytes := r.ContentLength
	if estBytes < baseline {
		estBytes = baseline
	}

	permit, err := sess.handle.Reserve(r.Context(), estBytes)
	if err != nil {
		var overload *stream.OverloadError
		if errors.As(err, &overload) {
			w.Header().Set("Retry-After", strconv.Itoa(overload.RetryAfterSeconds()))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			sendError(w, nil, app.MCPCodeOverloaded, overload.Error())
			return
		}
		if errors.Is(err, stream.ErrAuthRevoked) {
			unauthorized(w)
			return
		}
		http.Error(w, "stream closed", http.StatusServiceUnavailable)
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			permit.Release()
		}
	}()

	rpcCtx, cancelRPC := context.WithCancel(context.WithoutCancel(r.Context()))
	stopCancel := context.AfterFunc(sess.handle.Context(), cancelRPC)
	defer func() {
		stopCancel()
		cancelRPC()
	}()

	response := &sseResponse{ResponseWriter: w}
	s.handleRPC(response, r.WithContext(rpcCtx))
	if response.body.Len() == 0 {
		if response.status != 0 {
			w.WriteHeader(response.status)
		}
		return
	}

	data := append([]byte(nil), response.body.Bytes()...)
	if adjErr := permit.TryAdjust(int64(len(data))); adjErr != nil {
		var overload *stream.OverloadError
		if errors.As(adjErr, &overload) {
			sess.handle.Cancel("reply_cap_exceeded")
		}
		if response.status != 0 {
			w.WriteHeader(response.status)
		}
		if _, err := w.Write(data); err != nil {
			slog.Warn("mcp: POST body write failed", "err", err)
		}
		return
	}

	select {
	case <-sess.handle.Context().Done():
	default:
		select {
		case sess.ch <- sseMessage{data: data, permit: permit}:
			handedOff = true
		case <-sess.handle.Context().Done():
		}
	}
	if response.status != 0 {
		w.WriteHeader(response.status)
	}
	if _, err := w.Write(data); err != nil {
		slog.Warn("mcp: POST body write failed", "err", err)
	}
}

func newSessionID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (s *MCPServer) handleInitialize(w http.ResponseWriter, req *JSONRPCRequest) {
	w.Header().Set(mcpSessionHeader, newSessionID())
	sendResult(w, req.ID, map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    "muninn",
			"version": "1.0.0",
		},
		"instructions": mcpInstructions,
	})
}

func (s *MCPServer) handleListTools(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"tools": exposedToolDefinitions(r)})
}

func (s *MCPServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	payload := map[string]any{
		"status": "ok",
		"pid":    os.Getpid(),
	}
	if s.bootNonce != "" {
		payload["boot_nonce"] = s.bootNonce
	}
	_ = json.NewEncoder(w).Encode(payload)
}

// sendResult writes a successful JSON-RPC response.
func sendResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

// SetStorageWritableProbe wires the storage-writability signal muninn_status
// folds into health. The probe must be cheap (REST's is a cached atomic,
// refreshed every 30s by a background sentinel-file write).
func (s *MCPServer) SetStorageWritableProbe(probe func() bool) { s.storageWritable = probe }

// sendError writes a JSON-RPC error response.
func sendError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	// Every -32602 from a tool handler is an argument-shape rejection; record
	// it on the dispatch writer (generic reason unless the handler named one
	// via sendArgError) so dispatchToolCall can count it per tool.
	if code == -32602 {
		if tw, ok := w.(*toolCallWriter); ok && tw.rejectReason == "" {
			tw.rejectReason = argRejectInvalidParams
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &JSONRPCError{Code: code, Message: message},
	})
}

// mustJSON marshals v to JSON.
// On marshal failure it logs the error and returns an empty JSON object
// rather than panicking — marshal errors are caused by non-serialisable types
// in dynamic handler data, not programmer bugs in static schema definitions.
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		slog.Error("mcp: mustJSON marshal failed", "error", err)
		return "{}"
	}
	return string(b)
}
