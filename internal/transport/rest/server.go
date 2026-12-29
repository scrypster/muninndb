package rest

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/oklog/ulid/v2"
	"github.com/scrypster/muninndb/internal/app"
	"github.com/scrypster/muninndb/internal/audit"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/metrics"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/stream"
	mbp "github.com/scrypster/muninndb/internal/transport/mbp"
	"golang.org/x/time/rate"
)

// isValidEngramID returns true if id is a syntactically valid ULID.
// Used at REST handler boundaries to return 400 instead of 500 when a caller
// passes a malformed ID (e.g. a word like "rebuild" in the URL path).
func isValidEngramID(id string) bool {
	// ParseStrict is intentionally used over Parse: it rejects Crockford-confusable
	// characters (I→1, L→1, O→0) rather than silently remapping them, so callers
	// must supply IDs exactly as the system issued them.
	_, err := ulid.ParseStrict(id)
	return err == nil
}

// ctxKeyRequestID is the typed context key used to propagate the request ID
// through the middleware chain to sendError.
type ctxKeyRequestID struct{}

// statusRecorder wraps http.ResponseWriter to capture the HTTP status code
// written by downstream handlers for use in metrics instrumentation.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Flush implements http.Flusher so that long-lived handlers (e.g. SSE) receive
// a Flusher-capable writer after passing through loggingMiddleware. Without this,
// the w.(http.Flusher) type assertion in handleSubscribe always fails because
// loggingMiddleware wraps w with statusRecorder before calling the handler.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the underlying http.ResponseWriter so that
// http.NewResponseController can reach the network connection. Without this,
// the SetWriteDeadline call in handleSubscribe (which clears the REST server's
// 15s WriteTimeout for long-lived SSE streams) silently fails and SSE
// connections on the REST port are killed after 15 seconds. See issue #437.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Server is an HTTP REST server for the MuninnDB engine.
type Server struct {
	addr          string
	engine        EngineAPI
	authStore     *auth.Store
	sessionSecret []byte   // for admin session validation
	corsOrigins   []string // allowed CORS origins; nil = no cross-origin allowed
	mux           *http.ServeMux
	server        *http.Server
	tlsConfig     *tls.Config // nil = plain TCP

	// sseKeepalive overrides sseKeepaliveInterval when positive. Tests set it
	// so they do not wait thirty seconds for a keepalive.
	sseKeepalive time.Duration

	// Embedder info — set at construction time, static for the lifetime of the server.
	embedProvider            string // "ollama", "openai", "voyage", or "none"
	embedModel               string // model name, or "" if none
	embedHardwareAccelerated *bool  // nil for cloud/noop providers; true/false for Ollama

	// Enrichment info — set at construction time, static for the lifetime of the server.
	enrichProvider string // "ollama", "openai", "anthropic", "google", or ""
	enrichModel    string // model name, or ""

	// MCP info — set at construction time for the /api/admin/mcp-info endpoint.
	mcpAddr     string // MCP listen address, e.g. ":8750"
	mcpHasToken bool   // whether a bearer token is configured

	pluginRegistry *plugin.Registry
	pluginConfigMu sync.Mutex

	// dataDir is the server's data directory, used for reading/writing plugin_config.json.
	dataDir string

	// coordinator is the optional cluster coordinator; nil when cluster is disabled.
	writeGate   func() error // cluster single-writer gate (#596); nil = standalone
	coordinator Coordinator

	auditLog *audit.Logger

	// Health check fields.
	startTime       time.Time
	version         string // set at construction time; empty falls back to "dev"
	dbWritable      atomic.Bool
	subsystemsReady atomic.Bool

	shutdown     chan struct{}
	shutdownDone chan struct{}
	ready        chan struct{}
	wg           sync.WaitGroup
	shutdownM    sync.Mutex
	bootNonce    string

	streams *stream.Registry
	cursors *app.CursorCodec

	accessLogEnabled bool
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

func (s *Server) SetReady(ready bool) {
	s.subsystemsReady.Store(ready)
}

func (s *Server) SetBootNonce(nonce string) {
	s.bootNonce = nonce
}

// EmbedInfo carries static embedder metadata set at server construction time.
type EmbedInfo struct {
	Provider            string // "ollama", "openai", "voyage", or "none"
	Model               string // model name, or ""
	HardwareAccelerated *bool  // nil for cloud/noop providers; true/false for Ollama
}

// EnrichInfo carries static enrichment metadata set at server construction time.
type EnrichInfo struct {
	Provider string // "ollama", "openai", "anthropic", "google", or ""
	Model    string // model name, or ""
}

// MCPInfo carries static MCP server metadata set at server construction time.
type MCPInfo struct {
	Addr     string // MCP listen address, e.g. ":8750"
	HasToken bool   // whether a bearer token is configured
}

// NewServer creates a new REST server.
//
// sessionSecret is used to validate admin session cookies on /api/admin/* routes.
// corsOrigins is the set of allowed CORS origins; nil disables cross-origin access.
func NewServer(addr string, engine EngineAPI, authStore *auth.Store, sessionSecret []byte, corsOrigins []string, embedInfo EmbedInfo, enrichInfo EnrichInfo, pluginRegistry *plugin.Registry, dataDir string, tlsConfig *tls.Config, mcpInfo ...MCPInfo) *Server {
	mux := http.NewServeMux()
	s := &Server{
		addr:                     addr,
		engine:                   engine,
		authStore:                authStore,
		sessionSecret:            sessionSecret,
		corsOrigins:              corsOrigins,
		mux:                      mux,
		embedProvider:            embedInfo.Provider,
		embedModel:               embedInfo.Model,
		embedHardwareAccelerated: embedInfo.HardwareAccelerated,
		enrichProvider:           enrichInfo.Provider,
		enrichModel:              enrichInfo.Model,
		pluginRegistry:           pluginRegistry,
		dataDir:                  dataDir,
		tlsConfig:                tlsConfig,
		startTime:                time.Now(),
		shutdown:                 make(chan struct{}),
		shutdownDone:             make(chan struct{}),
		ready:                    make(chan struct{}),
		streams:                  stream.NewRegistry(stream.DefaultConfig()),
		cursors:                  app.NewCursorCodec(sessionSecret, 0, nil),
		accessLogEnabled:         os.Getenv("MUNINN_ACCESS_LOG") != "0",
	}
	// Subsystems are considered ready immediately unless explicitly marked otherwise.
	s.subsystemsReady.Store(true)
	if s.authStore != nil {
		reg := s.streams
		s.authStore.RegisterRevocationHook(s, func(principalKey, reason string) {
			reg.CancelByPrincipal(principalKey, reason)
		})
	}
	if len(mcpInfo) > 0 {
		s.mcpAddr = mcpInfo[0].Addr
		s.mcpHasToken = mcpInfo[0].HasToken
	}
	s.probeDBWritabilityOnce()
	go s.probeDBWritability()

	// Replication routes — cluster auth required when cluster is active.
	mux.HandleFunc("GET /v1/replication/status", s.withClusterAuthMiddleware(s.withPublicMiddleware(s.handleReplicationStatus)))
	mux.HandleFunc("GET /v1/replication/lag", s.withClusterAuthMiddleware(s.withPublicMiddleware(s.handleReplicationLag)))
	mux.HandleFunc("POST /v1/replication/promote", s.withClusterAuthMiddleware(s.withPublicMiddleware(s.handleReplicationPromote)))

	// Cluster routes — cluster auth required when cluster is active.
	mux.HandleFunc("GET /v1/cluster/info", s.withClusterAuthMiddleware(s.withPublicMiddleware(s.handleClusterInfo)))
	mux.HandleFunc("GET /v1/cluster/health", s.withClusterAuthMiddleware(s.withPublicMiddleware(s.handleClusterHealth)))
	mux.HandleFunc("GET /v1/cluster/nodes", s.withClusterAuthMiddleware(s.withPublicMiddleware(s.handleClusterNodes)))
	mux.HandleFunc("GET /v1/cluster/cognitive/consistency", s.withClusterAuthMiddleware(s.withPublicMiddleware(s.handleCognitiveConsistency)))

	// Public routes — no auth, no body size limit (health/auth handshake).
	mux.HandleFunc("GET /api/openapi.yaml", s.withPublicMiddleware(s.handleOpenAPISpec))
	// Hello registers a vault's name, which is a write. It is behind vault auth
	// like every other route that names a vault (SEC-29).
	mux.HandleFunc("POST /api/hello", s.withVaultAuth(auth.AdminSelectsVault, s.handleHello))
	mux.HandleFunc("GET /api/health", s.withPublicMiddleware(s.handleHealth))
	mux.HandleFunc("GET /api/ready", s.withPublicMiddleware(s.handleReady))
	mux.HandleFunc("GET /api/workers", s.withPublicMiddleware(s.handleWorkerStats))

	// Authenticated vault routes — require Bearer API key.
	mux.HandleFunc("POST /api/engrams/batch", s.withMiddleware(auth.ReadOnlyGuard(s.withCortexWrite(s.handleBatchCreate))))
	mux.HandleFunc("POST /api/engrams", s.withMiddleware(auth.ReadOnlyGuard(s.withCortexWrite(s.handleCreateEngram))))
	mux.HandleFunc("GET /api/engrams/{id}", s.withMiddleware(auth.WriteOnlyGuard(s.handleGetEngram)))
	mux.HandleFunc("DELETE /api/engrams/{id}", s.withMiddleware(auth.ReadOnlyGuard(s.withCortexWrite(s.handleDeleteEngram))))
	mux.HandleFunc("POST /api/activate", s.withMiddleware(auth.WriteOnlyGuard(s.handleActivate)))
	mux.HandleFunc("POST /api/link", s.withMiddleware(auth.ReadOnlyGuard(s.withCortexWrite(s.handleLink))))
	mux.HandleFunc("GET /api/stats", s.withVaultAuth(auth.AdminSelectsVault, auth.WriteOnlyGuard(s.handleStats)))
	mux.HandleFunc("GET /api/engrams", s.withMiddleware(auth.WriteOnlyGuard(s.handleListEngrams)))
	mux.HandleFunc("GET /api/engrams/{id}/links", s.withMiddleware(auth.WriteOnlyGuard(s.handleGetEngramLinks)))
	mux.HandleFunc("POST /api/engrams/links/batch", s.withMiddleware(auth.WriteOnlyGuard(s.handleBatchGetEngramLinks)))
	mux.HandleFunc("GET /api/vaults", s.withVaultAuth(auth.AdminSelectsVault, auth.WriteOnlyGuard(s.handleListVaults)))
	mux.HandleFunc("GET /api/vaults/stats", s.withAdminMiddleware(s.handleVaultStats()))
	mux.HandleFunc("GET /api/session", s.withMiddleware(auth.WriteOnlyGuard(s.handleGetSession)))
	mux.HandleFunc("GET /api/entities/{name}/timeline", s.withMiddleware(auth.WriteOnlyGuard(s.handleEntityTimeline)))
	mux.HandleFunc("GET /api/activity-counts", s.withMiddleware(auth.WriteOnlyGuard(s.handleGetActivityCounts)))
	// SSE subscribe — long-lived; bypasses write timeout via ResponseController.
	mux.HandleFunc("GET /api/subscribe", s.withVaultAuth(auth.VaultStream, auth.WriteOnlyGuard(s.handleSubscribe)))

	// Extended vault routes — operations that were previously MCP-only.
	// These POST operations mutate existing engrams and return engram data in
	// their response body — write-only keys must not be able to extract vault
	// data via any response path.
	mux.HandleFunc("POST /api/engrams/{id}/evolve", s.withMiddleware(auth.ReadOnlyGuard(auth.WriteOnlyGuard(s.withCortexWrite(s.handleEvolve)))))
	mux.HandleFunc("POST /api/engrams/resolve-fork", s.withMiddleware(auth.ReadOnlyGuard(auth.WriteOnlyGuard(s.withCortexWrite(s.handleResolveFork)))))
	mux.HandleFunc("POST /api/consolidate", s.withMiddleware(auth.ReadOnlyGuard(auth.WriteOnlyGuard(s.withCortexWrite(s.handleConsolidateEngrams)))))
	mux.HandleFunc("POST /api/decide", s.withMiddleware(auth.ReadOnlyGuard(auth.WriteOnlyGuard(s.withCortexWrite(s.handleDecide)))))
	mux.HandleFunc("POST /api/engrams/{id}/restore", s.withMiddleware(auth.ReadOnlyGuard(auth.WriteOnlyGuard(s.withCortexWrite(s.handleRestore)))))
	mux.HandleFunc("POST /api/traverse", s.withMiddleware(auth.WriteOnlyGuard(s.handleTraverse)))
	mux.HandleFunc("POST /api/explain", s.withMiddleware(auth.WriteOnlyGuard(s.handleExplain)))
	mux.HandleFunc("PUT /api/engrams/{id}/state", s.withMiddleware(auth.ReadOnlyGuard(auth.WriteOnlyGuard(s.withCortexWrite(s.handleSetState)))))
	mux.HandleFunc("PUT /api/engrams/{id}/tags", s.withMiddleware(auth.ReadOnlyGuard(auth.WriteOnlyGuard(s.withCortexWrite(s.handleUpdateTags)))))
	mux.HandleFunc("GET /api/deleted", s.withMiddleware(auth.WriteOnlyGuard(s.handleListDeleted)))
	mux.HandleFunc("POST /api/engrams/{id}/retry-enrich", s.withMiddleware(auth.ReadOnlyGuard(auth.WriteOnlyGuard(s.withCortexWrite(s.handleRetryEnrich)))))
	mux.HandleFunc("GET /api/contradictions", s.withMiddleware(auth.WriteOnlyGuard(s.handleContradictions)))
	mux.HandleFunc("GET /api/guide", s.withMiddleware(auth.WriteOnlyGuard(s.handleGuide)))

	// Admin routes — require valid admin session cookie, return JSON 401 on failure.
	mux.HandleFunc("POST /api/admin/keys", s.withAdminMiddleware(s.withCortexWrite(s.handleCreateAPIKey(authStore))))
	mux.HandleFunc("GET /api/admin/keys", s.withAdminMiddleware(s.handleListAPIKeys(authStore)))
	mux.HandleFunc("DELETE /api/admin/keys/{id}", s.withAdminMiddleware(s.withCortexWrite(s.handleRevokeAPIKey(authStore))))
	mux.HandleFunc("PUT /api/admin/vaults/config", s.withAdminMiddleware(s.withCortexWrite(s.handleSetVaultConfig(authStore))))
	mux.HandleFunc("PUT /api/admin/password", s.withAdminMiddleware(s.withCortexWrite(s.handleChangeAdminPassword(authStore))))
	mux.HandleFunc("GET /api/admin/embed/status", s.withAdminVault(s.handleEmbedStatus))
	mux.HandleFunc("GET /api/admin/mcp-info", s.withAdminMiddleware(s.handleMCPInfo))
	mux.HandleFunc("GET /api/admin/entity-graph", s.withAdminMiddleware(s.handleEntityGraph))
	mux.HandleFunc("GET /api/admin/plugins", s.withAdminMiddleware(s.handlePlugins))
	mux.HandleFunc("GET /api/admin/vault/{name}/plasticity", s.withAdminMiddleware(s.handleGetVaultPlasticity(authStore)))
	mux.HandleFunc("PUT /api/admin/vault/{name}/plasticity", s.withAdminMiddleware(s.withCortexWrite(s.handlePutVaultPlasticity(authStore))))
	mux.HandleFunc("GET /api/admin/vaults/{name}/capabilities", s.withAdminMiddleware(s.handleListCapabilities(authStore)))
	mux.HandleFunc("DELETE /api/admin/vaults/{name}/capabilities/{capID}", s.withAdminMiddleware(s.withCortexWrite(s.handleRevokeCapability(authStore))))
	mux.HandleFunc("GET /api/admin/plugin-config", s.withAdminMiddleware(s.handleGetPluginConfig))
	mux.HandleFunc("PUT /api/admin/plugin-config", s.withAdminMiddleware(s.handlePutPluginConfig))
	mux.HandleFunc("DELETE /api/admin/vaults/{name}", s.withAdminMiddleware(s.withCortexWrite(s.handleDeleteVault)))
	mux.HandleFunc("POST /api/admin/vaults/{name}/clear", s.withAdminMiddleware(s.withCortexWrite(s.handleClearVault)))
	mux.HandleFunc("POST /api/admin/vaults/{name}/clone", s.withAdminMiddleware(s.withCortexWrite(s.handleCloneVault)))
	mux.HandleFunc("POST /api/admin/vaults/{name}/merge-into", s.withAdminMiddleware(s.withCortexWrite(s.handleMergeVault)))
	mux.HandleFunc("GET /api/admin/vaults/{name}/job-status", s.withAdminMiddleware(s.handleVaultJobStatus))
	mux.HandleFunc("GET /api/admin/vaults/{name}/export", s.withAdminMiddleware(s.handleExportVault))
	mux.HandleFunc("GET /api/admin/vaults/{name}/export-markdown", s.withAdminVault(s.handleExportVaultMarkdown))
	mux.HandleFunc("POST /api/admin/vaults/import", s.withAdminMiddlewareNoSizeLimit(s.withLargeBody(s.withCortexWrite(s.handleImportVault))))
	mux.HandleFunc("POST /api/admin/vaults/{name}/reindex-fts", s.withAdminMiddleware(s.withCortexWrite(s.handleReindexFTSVault)))
	mux.HandleFunc("POST /api/admin/vaults/{name}/reindex-hnsw", s.withAdminVault(s.withCortexWrite(s.handleRebuildVectorIndex)))
	mux.HandleFunc("POST /api/admin/vaults/{name}/repair-watermark/reset", s.withAdminMiddleware(s.handleResetRepairWatermark))
	mux.HandleFunc("GET /api/admin/vaults/{name}/space", s.withAdminMiddleware(s.handleVaultSpace))
	mux.HandleFunc("POST /api/admin/vaults/{name}/space/rollback", s.withAdminMiddleware(s.withCortexWrite(s.handleVaultSpace)))
	mux.HandleFunc("POST /api/admin/vaults/{name}/reembed", s.withAdminMiddleware(s.withCortexWrite(s.handleReembedVault)))
	mux.HandleFunc("POST /api/admin/vaults/{name}/rename", s.withAdminMiddleware(s.withCortexWrite(s.handleRenameVault)))
	mux.HandleFunc("POST /api/admin/backup", s.withAdminMiddleware(s.handleBackup))
	mux.HandleFunc("GET /api/admin/observability", s.withAdminMiddleware(s.handleObservability))
	mux.HandleFunc("POST /api/admin/contradictions/resolve", s.withAdminMiddleware(s.withCortexWrite(s.handleResolveContradiction)))

	// Cluster management — session auth required
	mux.HandleFunc("GET /api/admin/cluster/overview", s.withAdminMiddleware(s.handleAdminClusterOverview))
	mux.HandleFunc("GET /api/admin/cluster/token", s.withAdminMiddleware(s.handleAdminClusterToken))
	mux.HandleFunc("POST /api/admin/cluster/token/regenerate", s.withAdminMiddleware(s.handleAdminClusterRegenerateToken))
	mux.HandleFunc("POST /api/admin/cluster/enable", s.withAdminMiddleware(s.handleAdminClusterEnable))
	mux.HandleFunc("POST /api/admin/cluster/disable", s.withAdminMiddleware(s.handleAdminClusterDisable))
	mux.HandleFunc("POST /api/admin/cluster/nodes", s.withAdminMiddleware(s.handleAdminClusterAddNode))
	mux.HandleFunc("DELETE /api/admin/cluster/nodes/{id}", s.withAdminMiddleware(s.handleAdminClusterRemoveNode))
	mux.HandleFunc("POST /api/admin/cluster/failover", s.withAdminMiddleware(s.handleAdminClusterFailover))
	mux.HandleFunc("POST /api/admin/cluster/tls/rotate", s.withAdminMiddleware(s.handleAdminClusterRotateTLS))
	mux.HandleFunc("GET /api/admin/cluster/settings", s.withAdminMiddleware(s.handleAdminClusterGetSettings))
	mux.HandleFunc("PUT /api/admin/cluster/settings", s.withAdminMiddleware(s.handleAdminClusterSettings))
	mux.HandleFunc("POST /api/admin/cluster/nodes/test", s.withAdminMiddleware(s.handleAdminClusterTestNode))
	mux.HandleFunc("GET /api/admin/cluster/events", s.withAdminMiddleware(s.handleAdminClusterEvents))

	// Build the global and per-IP rate limiters from env vars with fallback defaults.
	const defaultGlobalRPS = 1000
	const defaultPerIPRPS = 100
	globalRPS := envIntDefault("MUNINN_RATE_LIMIT_GLOBAL_RPS", defaultGlobalRPS)
	if globalRPS <= 0 {
		slog.Warn("MUNINN_RATE_LIMIT_GLOBAL_RPS is <= 0, using default", "value", globalRPS, "default", defaultGlobalRPS)
		globalRPS = defaultGlobalRPS
	}
	perIPRPS := envIntDefault("MUNINN_RATE_LIMIT_PER_IP_RPS", defaultPerIPRPS)
	if perIPRPS <= 0 {
		slog.Warn("MUNINN_RATE_LIMIT_PER_IP_RPS is <= 0, using default", "value", perIPRPS, "default", defaultPerIPRPS)
		perIPRPS = defaultPerIPRPS
	}
	globalLimiter := rate.NewLimiter(rate.Limit(globalRPS), globalRPS*2)
	ipCache, _ := lru.New[string, *rate.Limiter](50_000)

	s.server = &http.Server{
		Addr:           addr,
		Handler:        newRateLimitMiddleware(globalLimiter, ipCache, perIPRPS)(s.corsMiddleware(mux)),
		ReadTimeout:    15 * time.Second,
		WriteTimeout:   15 * time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 1 << 16, // 64 KB
	}

	return s
}

// SetAuditLogger attaches an audit.Logger to the server. Must be called before
// Serve. Safe to call with nil (disables audit logging).
func (s *Server) SetAuditLogger(l *audit.Logger) {
	s.auditLog = l
}

// EmitAudit records a single admin action. No-op when no audit logger is configured.
// Exported so it can be called from tests and UI server wrappers.
func (s *Server) EmitAudit(r *http.Request, action, targetType, targetID, result string, meta map[string]string) {
	if s.auditLog == nil {
		return
	}
	e := audit.AuditEvent{
		Timestamp:  time.Now().UTC(),
		EventID:    ulid.Make().String(),
		ActorType:  "admin",
		ActorID:    "admin",
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		Result:     result,
		ClientIP:   r.RemoteAddr,
		Metadata:   meta,
	}
	if rid, ok := r.Context().Value(ctxKeyRequestID{}).(string); ok {
		e.RequestID = rid
	}
	s.auditLog.Log(e)
}

// emitAuditErr is the error-path variant. Sets Result "error" and captures err.Error().
func (s *Server) emitAuditErr(r *http.Request, action, targetType, targetID string, err error, meta map[string]string) {
	result := "ok"
	if err != nil {
		result = "error"
		if meta == nil {
			meta = map[string]string{"error": err.Error()}
		} else {
			meta["error"] = err.Error()
		}
	}
	s.EmitAudit(r, action, targetType, targetID, result, meta)
}

// Handler returns the HTTP handler for the REST API, so it can be mounted on another mux.
func (s *Server) Handler() http.Handler {
	return s.server.Handler
}

func (s *Server) SetAdminLoginHandler(login http.HandlerFunc) {
	s.mux.HandleFunc("POST /api/auth/login", s.withPublicMiddleware(login))
}

// SetCoordinator wires in the cluster coordinator. Pass nil to disable cluster endpoints.
// Must be called before Serve.
func (s *Server) SetCoordinator(coord Coordinator) {
	s.coordinator = coord
}

// DisableCluster clears the active coordinator.
// Safe to call when coordinator is nil (no-op).
func (s *Server) DisableCluster() {
	s.coordinator = nil
}

// ActiveCoordinator returns the current coordinator, or nil if cluster mode is off.
func (s *Server) ActiveCoordinator() Coordinator {
	return s.coordinator
}

// SetDataDir sets the data directory used for persisting cluster configuration.
func (s *Server) SetDataDir(dir string) { s.dataDir = dir }

// DBWritable reports the cached data-directory writability probe (the
// db_writable of /api/health). Cheap: an atomic load.
func (s *Server) DBWritable() bool { return s.dbWritable.Load() }

// SetVersion sets the version string reported by the health endpoint.
func (s *Server) SetVersion(v string) { s.version = v }

// probeDBWritability runs a periodic background check of data directory writability.
// It writes and deletes a small sentinel file every 30 seconds rather than on every
// health request, so load-balancer probes (fired 2-10x/sec) never touch the disk.
func (s *Server) probeDBWritabilityOnce() {
	if s.dataDir == "" {
		s.dbWritable.Store(true)
		return
	}
	testFile := s.dataDir + "/.health_probe"
	err := os.WriteFile(testFile, []byte("1"), 0600)
	if err == nil {
		os.Remove(testFile)
	}
	s.dbWritable.Store(err == nil)
}

func (s *Server) probeDBWritability() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.probeDBWritabilityOnce()
		case <-s.shutdown:
			return
		}
	}
}

// enableClusterRuntime persists a cluster configuration. It deliberately does
// NOT start a coordinator (#628).
//
// Clustering cannot be switched on in a running process, and the previous
// attempt to do so produced the worst of the three available outcomes. The
// storage layer's replication hook (storage.PebbleStoreConfig.RepLogAppend) is
// captured when the PebbleStore is constructed at boot, and it is only
// populated when cluster.yaml said Enabled at that moment. A coordinator built
// afterwards therefore has a replication log that nothing ever appends to: the
// node reports itself clustered, accepts Lobes, ships them a snapshot — and
// every subsequent write it accepts is invisible to replication. It also never
// received SetMOL, so it never prunes, and it registered joiners as voters
// against a quorum the boot path would have computed differently.
//
// A half-initialised coordinator that looks enabled and cannot replicate is a
// silently-wrong result, which is the failure class this project ranks worst.
// Requiring a restart makes that state unrepresentable rather than merely
// discouraged: there is no code path that constructs a coordinator outside boot.
// The cost is one restart; the alternative was a replica that looks complete
// and is not.
//
// The caller reports 202 Accepted with restart_required so the operator is told
// plainly, instead of being congratulated on a cluster that is not running.
func (s *Server) enableClusterRuntime(_ context.Context, cfg config.ClusterConfig) error {
	if s.dataDir == "" {
		return nil
	}
	if err := config.SaveClusterConfig(s.dataDir, cfg); err != nil {
		return fmt.Errorf("persist config: %w", err)
	}
	// Read the file back before reporting success. The restart is the only
	// thing that starts clustering, so an unreadable cluster.yaml would turn
	// "restart to activate" into a node that comes back up unclustered with no
	// explanation. SaveClusterConfig fills auto-generated fields (NodeID);
	// confirming they round-trip is what makes the promised restart honest.
	saved, err := config.LoadClusterConfig(s.dataDir)
	if err != nil {
		return fmt.Errorf("reload config after save: %w", err)
	}
	if !saved.Enabled || saved.NodeID == "" {
		return fmt.Errorf("persisted cluster config is incomplete (enabled=%v node_id=%q); a restart would not start clustering",
			saved.Enabled, saved.NodeID)
	}
	return nil
}

// persistClusterDisabled writes Enabled=false to the cluster config file.
func (s *Server) persistClusterDisabled() error {
	if s.dataDir == "" {
		return nil
	}
	existing, err := config.LoadClusterConfig(s.dataDir)
	if err != nil {
		existing = config.ClusterConfig{}
	}
	existing.Enabled = false
	return config.SaveClusterConfig(s.dataDir, existing)
}

// applyAndPersistSettings merges settings into the cluster config file.
func (s *Server) applyAndPersistSettings(req clusterSettingsRequest) error {
	if s.dataDir == "" {
		return nil
	}
	cfg, err := config.LoadClusterConfig(s.dataDir)
	if err != nil {
		return err
	}
	if req.HeartbeatMS != nil {
		cfg.HeartbeatMS = *req.HeartbeatMS
	}
	if req.SDOWNBeats != nil {
		cfg.SDOWNBeats = *req.SDOWNBeats
	}
	if req.CCSIntervalS != nil {
		cfg.CCSIntervalS = *req.CCSIntervalS
	}
	if req.ReconcileHeal != nil {
		cfg.ReconcileHeal = *req.ReconcileHeal
	}
	return config.SaveClusterConfig(s.dataDir, cfg)
}

func (s *Server) Serve(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.addr, err)
	}
	return s.ServeListener(ctx, listener)
}

func (s *Server) ServeListener(ctx context.Context, listener net.Listener) error {
	if s.tlsConfig != nil {
		listener = tls.NewListener(listener, s.tlsConfig)
		slog.Info("rest: TLS enabled", "addr", listener.Addr().String())
	}
	slog.Info("rest: listening", "addr", listener.Addr().String())

	s.wg.Add(1)
	close(s.ready)
	go func() {
		defer s.wg.Done()
		if err := s.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
		}
	}()

	<-s.shutdown
	<-s.shutdownDone
	s.wg.Wait()

	return nil
}

func (s *Server) Close() error {
	s.subsystemsReady.Store(false)
	if s.streams != nil {
		s.streams.CancelByKind(stream.KindRESTSubscribe, "shutdown")
		s.streams.CancelByKind(stream.KindRESTClusterEvents, "shutdown")
	}
	return s.server.Close()
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownM.Lock()
	defer s.shutdownM.Unlock()

	select {
	case <-s.shutdown:
		return nil
	default:
	}

	s.subsystemsReady.Store(false)
	if s.streams != nil {
		s.streams.CancelByKind(stream.KindRESTSubscribe, "shutdown")
		s.streams.CancelByKind(stream.KindRESTClusterEvents, "shutdown")
	}
	close(s.shutdown)
	defer close(s.shutdownDone)

	// Wait for Serve to have called wg.Add(1) before we call wg.Wait; without this,
	// a Shutdown that races with Serve startup would see a zero-count wg and return
	// before the goroutine is even launched (DATA RACE on wg internals).
	select {
	case <-s.ready:
	case <-ctx.Done():
		return ctx.Err()
	}

	shutErr := s.server.Shutdown(ctx)

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return shutErr
	case <-ctx.Done():
		if shutErr != nil {
			return shutErr
		}
		return ctx.Err()
	}
}

// Middleware

// withPublicMiddleware applies observability middleware + a 64 KB body size limit
// (no auth). Use for health checks, readiness probes, and the HELLO handshake.
// MaxBytesReader is a no-op on GET requests (no body), so it is safe to apply
// universally across all public routes.
func (s *Server) withPublicMiddleware(handler http.HandlerFunc) http.HandlerFunc {
	return s.recoveryMiddleware(s.requestIDMiddleware(s.loggingMiddleware(s.publicBodySizeMiddleware(handler))))
}

// publicBodySizeMiddleware limits request bodies to 64 KB on public (unauthenticated)
// routes. This is smaller than the 4 MB limit used on authenticated routes because
// public endpoints (health, ready, hello) never legitimately need large payloads.
func (s *Server) publicBodySizeMiddleware(next http.HandlerFunc) http.HandlerFunc {
	const maxBody = 64 * 1024 // 64 KB
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		next(w, r)
	}
}

// withMiddleware applies the full chain: observability + body size limit + vault auth.
// All vault-scoped data routes use this.
// Admin session cookies bypass vault locking so the Web UI can access any vault.
// If authStore is nil (e.g. in tests), vault auth is skipped.
func (s *Server) withMiddleware(handler http.HandlerFunc) http.HandlerFunc {
	return s.withVaultAuth(auth.VaultRequest, handler)
}

func (s *Server) withVaultAuth(route auth.VaultRoute, handler http.HandlerFunc) http.HandlerFunc {
	wrapped := func(w http.ResponseWriter, r *http.Request) {
		if auth.ObserveFromContext(r.Context()) {
			r = r.WithContext(storage.ContextWithNoAccessCacheStamp(r.Context()))
		}
		handler(w, r)
	}
	if s.authStore == nil {
		return s.withPublicMiddleware(s.bodySizeMiddleware(wrapped))
	}
	return s.withPublicMiddleware(s.bodySizeMiddleware(s.authStore.VaultAuthWithAdminBypass(s.sessionSecret, route, wrapped)))
}

// withAdminMiddleware applies observability + body size limit + admin session auth.
// Returns JSON 401 (not a redirect) on auth failure — suitable for REST API callers.
// If authStore is nil or sessionSecret is empty, admin auth is skipped (e.g. in tests).
func (s *Server) withAdminMiddleware(handler http.HandlerFunc) http.HandlerFunc {
	if s.authStore == nil || len(s.sessionSecret) == 0 {
		return s.withPublicMiddleware(s.bodySizeMiddleware(handler))
	}
	return s.withPublicMiddleware(s.bodySizeMiddleware(s.authStore.AdminAPIMiddleware(s.sessionSecret, handler)))
}

func (s *Server) withAdminVault(handler http.HandlerFunc) http.HandlerFunc {
	return s.withAdminMiddleware(func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if name == "" {
			name = r.URL.Query().Get("vault")
		}
		if s.authStore != nil && name != "" {
			release, err := s.authStore.BeginVaultUse(name)
			if err != nil {
				s.sendVaultError(r, w, err)
				return
			}
			defer release()
		}
		handler(w, r)
	})
}

// withAdminMiddlewareNoSizeLimit is like withAdminMiddleware but omits all body
// size limits (both the 64 KB publicBodySizeMiddleware in withPublicMiddleware
// and the 4 MB bodySizeMiddleware). Use this for routes that apply their own
// limit (e.g. withLargeBody) so multiple MaxBytesReader wrappers don't compound.
func (s *Server) withAdminMiddlewareNoSizeLimit(handler http.HandlerFunc) http.HandlerFunc {
	if s.authStore == nil || len(s.sessionSecret) == 0 {
		return s.recoveryMiddleware(s.requestIDMiddleware(s.loggingMiddleware(handler)))
	}
	return s.recoveryMiddleware(s.requestIDMiddleware(s.loggingMiddleware(
		s.authStore.AdminAPIMiddleware(s.sessionSecret, handler))))
}

// bodySizeMiddleware limits request bodies to 4 MB to prevent resource exhaustion.
func (s *Server) bodySizeMiddleware(next http.HandlerFunc) http.HandlerFunc {
	const maxBody = 4 << 20 // 4 MB
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		next(w, r)
	}
}

// withLargeBody replaces the body size limit with 512 MB for bulk import operations.
func (s *Server) withLargeBody(next http.HandlerFunc) http.HandlerFunc {
	const maxBody = 512 << 20 // 512 MB
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		next(w, r)
	}
}

func (s *Server) recoveryMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				// Re-panic for ErrAbortHandler so Go's HTTP server can close the
				// connection cleanly. This is used by the export handler to signal
				// a truncated stream when streaming has already begun.
				if err == http.ErrAbortHandler {
					panic(err)
				}
				slog.Error("panic", "error", err, "path", r.URL.Path, "stack", string(debug.Stack()))
				s.sendError(r, w, http.StatusInternalServerError, ErrInternal, "internal server error")
			}
		}()
		next(w, r)
	}
}

func (s *Server) requestIDMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-ID")
		if requestID == "" {
			requestID = uuid.New().String()
		}
		r.Header.Set("X-Request-ID", requestID)
		ctx := context.WithValue(r.Context(), ctxKeyRequestID{}, requestID)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) loggingMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next(rec, r)
		duration := time.Since(start).Seconds()
		elapsed := time.Duration(duration * float64(time.Second))

		// Use the route pattern (set by Go 1.22+ ServeMux) to avoid high-cardinality
		// path labels from per-resource IDs.
		path := r.Pattern
		if path == "" {
			path = "unknown"
		}

		statusClass := fmt.Sprintf("%dxx", rec.status/100)
		metrics.RESTRequestDuration.WithLabelValues(r.Method, path, statusClass).Observe(duration)

		if s.accessLogEnabled {
			slog.Info("request", "method", r.Method, "path", r.URL.Path, "duration_ms", elapsed.Milliseconds())
		}
	}
}

// Handlers

func (s *Server) handleHello(w http.ResponseWriter, r *http.Request) {
	var req HelloRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	vault, status, err := s.helloVault(r, req.Vault)
	if err != nil {
		s.sendError(r, w, status, ErrInvalidEngram, err.Error())
		return
	}
	req.Vault = vault
	resp, err := s.engine.Hello(r.Context(), &req)
	if err != nil {
		if auth.AdminSessionFromContext(r.Context()) && isVaultConflict(err) {
			s.sendVaultError(r, w, err)
			return
		}
		s.sendError(r, w, http.StatusUnauthorized, ErrAuthFailed, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

// helloVault is the vault a hello may register: the one the request was
// authorised for, never one the caller only named (SEC-29). The engine records
// the name of the vault it is handed, so what reaches it has to be a vault the
// caller is entitled to.
//
//   - With a key it is the key's vault. Naming any other is refused.
//   - With no key it is the public vault the request named, which the auth
//     middleware has already checked is public.
//   - Under an admin session it is the vault named in the body, which is how
//     the console registers a vault it has just created; an admin may use any
//     vault, so the name only has to be a vault name.
//
// A server built with no auth store authorises nothing anywhere, and takes the
// name as given, as before.
func (s *Server) helloVault(r *http.Request, named string) (string, int, error) {
	named = strings.TrimSpace(named)
	if s.authStore == nil {
		return named, 0, nil
	}
	if auth.AdminSessionFromContext(r.Context()) {
		if named == "" {
			named = ctxVault(r)
		}
		if !isValidVaultName(named) {
			return "", http.StatusBadRequest, errors.New("invalid vault name")
		}
		return named, 0, nil
	}
	vault, err := resolveHandlerVault(r, named)
	if err != nil {
		return "", http.StatusBadRequest, err
	}
	return vault, 0, nil
}

func normalizeInlineRelationships(rels []mbp.InlineRelationship) error {
	for i := range rels {
		r := &rels[i]
		res, err := app.ResolveInlineRelationStrings(r.Relation, r.RelType)
		if err != nil {
			return err
		}
		if res.Found {
			r.Relation = res.Value
		}
		r.RelType = ""
	}
	return nil
}

func (s *Server) handleCreateEngram(w http.ResponseWriter, r *http.Request) {
	req, err := decodeRequest[WriteRequest](r.Body)
	if err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, err.Error())
		return
	}
	if err := normalizeInlineRelationships(req.Relationships); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, err.Error())
		return
	}
	vault, resolveErr := resolveHandlerVault(r, req.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	req.Vault = vault
	resp, err := s.engine.Write(r.Context(), req)
	if err != nil {
		s.sendEngramWriteError(r, w, err)
		return
	}
	s.sendJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleBatchCreate(w http.ResponseWriter, r *http.Request) {
	type batchRequest struct {
		Engrams []WriteRequest `json:"engrams"`
	}
	body, err := decodeRequest[batchRequest](r.Body)
	if err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, err.Error())
		return
	}
	if len(body.Engrams) == 0 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'engrams' array is required and must not be empty")
		return
	}
	if len(body.Engrams) > 50 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'engrams' exceeds maximum batch size of 50")
		return
	}

	reqs := make([]*WriteRequest, len(body.Engrams))
	vault, resolveErr := resolveBatchHandlerVault(r, body.Engrams)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	for i := range body.Engrams {
		if err := normalizeInlineRelationships(body.Engrams[i].Relationships); err != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, fmt.Sprintf("engrams[%d]: %s", i, err.Error()))
			return
		}
		body.Engrams[i].Vault = vault
		reqs[i] = &body.Engrams[i]
	}

	responses, errs := s.engine.WriteBatch(r.Context(), reqs)

	type batchItemResult struct {
		Index  int    `json:"index"`
		ID     string `json:"id,omitempty"`
		Status string `json:"status"`
		Error  string `json:"error,omitempty"`
	}
	results := make([]batchItemResult, len(reqs))
	for i := range reqs {
		if errs[i] != nil {
			results[i] = batchItemResult{Index: i, Status: "error", Error: errs[i].Error()}
		} else {
			results[i] = batchItemResult{Index: i, ID: responses[i].ID, Status: "ok"}
		}
	}

	s.sendJSON(w, http.StatusCreated, map[string]any{"results": results})
}

func (s *Server) handleGetEngram(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "missing engram id")
		return
	}
	if !isValidEngramID(id) {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid engram id format")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid query string")
		return
	}
	var readOnly bool
	if values, ok := query["read_only"]; ok {
		readOnly, err = strconv.ParseBool(values[0])
		if len(values) != 1 || err != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "read_only must be a single boolean")
			return
		}
	}
	resp, err := s.engine.Read(r.Context(), &ReadRequest{ID: id, Vault: ctxVault(r), ReadOnly: readOnly})
	if err != nil {
		if errors.Is(err, engine.ErrEngramNotFound) {
			s.sendError(r, w, http.StatusNotFound, ErrEngramNotFound, err.Error())
		} else {
			s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		}
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteEngram(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "missing engram id")
		return
	}
	if !isValidEngramID(id) {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid engram id format")
		return
	}
	resp, err := s.engine.Forget(r.Context(), &ForgetRequest{ID: id, Vault: ctxVault(r)})
	if err != nil {
		if errors.Is(err, engine.ErrEngramNotFound) {
			s.sendError(r, w, http.StatusNotFound, ErrEngramNotFound, err.Error())
		} else {
			s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		}
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

// activateTimeout is read once at startup from MUNINN_ACTIVATE_TIMEOUT (seconds).
// Default: 30s. The context deadline ensures deep BFS traversals cannot run unbounded.
var activateTimeout = func() time.Duration {
	secs := envIntDefault("MUNINN_ACTIVATE_TIMEOUT", 30)
	return time.Duration(secs) * time.Second
}()

func (s *Server) handleActivate(w http.ResponseWriter, r *http.Request) {
	req, err := decodeActivation(r.Body)
	if err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, err.Error())
		return
	}
	vault, resolveErr := resolveHandlerVault(r, req.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	req.Vault = vault
	// Clamp a negative threshold: below zero is out-of-domain on the wire.
	// In-process, a negative threshold is the diagnostic gate-bypass Explain
	// uses (activation.Run treats <0 as "gate nothing"); that contract is
	// deliberately NOT exposed to external callers, so the wire behaviour for
	// out-of-range input stays what it always was — the engine default.
	if req.Threshold < 0 {
		req.Threshold = 0
	}
	// Validate the recall mode here (fail fast with a 400), but forward it
	// instead of stamping preset values into the request — the engine is the
	// single preset decider, because only it knows the effective scoring mode
	// and preset thresholds are scale-bound (#704: stamping deep's
	// ACT-R-calibrated 0.1 here silently emptied rrf vaults).
	if req.Mode != "" {
		if _, err := auth.LookupRecallMode(req.Mode); err != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, err.Error())
			return
		}
	}
	// Apply a hard activation timeout so deep BFS traversals on large vaults
	// cannot run unbounded. MUNINN_ACTIVATE_TIMEOUT (default 30s) is capped
	// to the outer WriteTimeout so we never wait longer than the HTTP server allows.
	ctx, cancel := context.WithTimeout(r.Context(), activateTimeout)
	defer cancel()
	// The response is mbp.ActivateResponse verbatim (sendJSON), so it carries
	// the COG-35 associated block: the engine may build it and record its
	// ids as served.
	resp, err := s.engine.Activate(mbp.WithAssociatedRendered(ctx), req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			s.sendError(r, w, http.StatusGatewayTimeout, ErrIndexError, "activation timeout: query took too long")
			return
		}
		s.sendError(r, w, http.StatusInternalServerError, ErrIndexError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleLink(w http.ResponseWriter, r *http.Request) {
	var req LinkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	relType, _, _, relErr := app.ResolveRESTLinkRelation(req.Relation, req.RelType)
	if relErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, relErr.Error())
		return
	}
	vault, resolveErr := resolveHandlerVault(r, req.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	req.Vault = vault
	mbpReq := &mbp.LinkRequest{
		SourceID: req.SourceID,
		TargetID: req.TargetID,
		RelType:  relType,
		Weight:   req.Weight,
		Vault:    req.Vault,
	}
	resp, err := s.engine.Link(r.Context(), mbpReq)
	if err != nil {
		if errors.Is(err, engine.ErrInvalidID) {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, err.Error())
			return
		}
		if errors.Is(err, engine.ErrEngramNotFound) {
			s.sendError(r, w, http.StatusNotFound, ErrEngramNotFound, err.Error())
			return
		}
		if errors.Is(err, engine.ErrEngramSoftDeleted) {
			s.sendError(r, w, http.StatusConflict, ErrInvalidAssociation, err.Error())
			return
		}
		// A link that would replace an edge of another relation at the same
		// weight in the same direction (STO-15) is the caller's to change, by
		// writing it at another weight. It is a conflict with what is stored,
		// not a server fault: a 500 hid the reason and made clients retry it.
		if errors.Is(err, storage.ErrAssocRelTypeCollision) {
			s.sendError(r, w, http.StatusConflict, ErrInvalidAssociation, err.Error())
			return
		}
		s.sendError(r, w, http.StatusInternalServerError, ErrInvalidAssociation, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

// handleStats answers about the caller's own vault. Only a verified admin
// session — the console's dashboard — gets the server-wide answer (every
// vault's coherence entry, the vault count, the on-disk size); a vault API key
// or an open vault entitles the caller to one vault and to nothing about the
// others (SEC-24).
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	vault := ctxVault(r)
	admin := auth.AdminSessionFromContext(r.Context())
	if admin {
		vault = r.URL.Query().Get("vault")
	}
	resp, err := s.engine.Stat(r.Context(), &StatRequest{Vault: vault, ServerWide: admin})
	if err != nil {
		s.sendVaultError(r, w, err)
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleWorkerStats(w http.ResponseWriter, r *http.Request) {
	stats := s.engine.WorkerStats()
	s.sendJSON(w, http.StatusOK, stats)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ver := s.version
	if ver == "" {
		ver = "dev"
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(HealthResponse{
		Status:        "ok",
		Version:       ver,
		UptimeSeconds: int64(time.Since(s.startTime).Seconds()),
		DBWritable:    s.dbWritable.Load(),
		PID:           os.Getpid(),
		BootNonce:     s.bootNonce,
	})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if !s.subsystemsReady.Load() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "initializing"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.coordinator != nil {
		if _, halted := s.coordinator.ReplicationHalt(); halted {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(ReadyResponse{Status: "unavailable"})
			return
		}
	}
	json.NewEncoder(w).Encode(ReadyResponse{Status: "ready"})
}

// ctxVault returns the vault name resolved by the auth middleware for this request.
// The middleware always sets a non-empty vault in context (defaulting to "default");
// this helper ensures handlers never pass an empty vault name to the engine.
func ctxVault(r *http.Request) string {
	if v, ok := r.Context().Value(auth.ContextVault).(string); ok && v != "" {
		return v
	}
	return "default"
}

func resolveHandlerVault(r *http.Request, providedVault string) (string, error) {
	resolvedVault := ctxVault(r)
	if err := validateResolvedVault(providedVault, resolvedVault); err != nil {
		return "", err
	}
	return resolvedVault, nil
}

func resolveBatchHandlerVault(r *http.Request, reqs []WriteRequest) (string, error) {
	resolvedVault := ctxVault(r)
	for i := range reqs {
		if err := validateResolvedVault(reqs[i].Vault, resolvedVault); err != nil {
			return "", fmt.Errorf("engrams[%d].vault: %w", i, err)
		}
	}
	return resolvedVault, nil
}

func validateResolvedVault(providedVault, resolvedVault string) error {
	providedVault = strings.TrimSpace(providedVault)
	if providedVault == "" || providedVault == resolvedVault {
		return nil
	}
	return fmt.Errorf("vault must match the authenticated request vault")
}

// Utility methods

func (s *Server) sendJSON(w http.ResponseWriter, statusCode int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		slog.Error("rest: failed to encode response", "err", err)
	}
}

func (s *Server) sendAppError(r *http.Request, w http.ResponseWriter, err error) {
	mapped := app.ToREST(err)
	for k, vals := range mapped.Headers {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	s.sendError(r, w, mapped.HTTPStatus, ErrorCode(mapped.WireCode), mapped.Message)
}

func restWireBytes(v any) (int, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	return len(b) + 1, nil
}

func (s *Server) sendError(r *http.Request, w http.ResponseWriter, statusCode int, code ErrorCode, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)

	displayMsg := message
	if statusCode >= 500 && !(statusCode == http.StatusServiceUnavailable && code == ErrShardUnavailable && message == ErrClusterUnavailable.Error()) {
		slog.Error("rest: internal error", "code", code, "message", message, "status", statusCode)
		displayMsg = "an internal error occurred"
	}

	var requestID string
	if r != nil {
		if id, ok := r.Context().Value(ctxKeyRequestID{}).(string); ok {
			requestID = id
		}
	}

	json.NewEncoder(w).Encode(ErrorResponse{
		Error: ErrorDetail{
			Code:      code,
			Message:   displayMsg,
			RequestID: requestID,
		},
	})
}

// corsMiddleware adds CORS headers when the request Origin is in s.corsOrigins.
// If corsOrigins is empty, no cross-origin access is allowed (no ACAO header set).
// OPTIONS preflight always returns 204 so browsers can probe the policy.
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && len(s.corsOrigins) > 0 {
			for _, allowed := range s.corsOrigins {
				if origin == allowed {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
					w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Request-ID, X-Allow-Default")
					w.Header().Set("Vary", "Origin")
					break
				}
			}
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// envIntDefault reads an integer environment variable by key. If the variable is
// unset, empty, non-numeric, or outside [1, 100000], the provided default is
// returned and a warning is logged for invalid (non-empty) values.
func envIntDefault(key string, def int) int {
	s := os.Getenv(key)
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 1 || v > 100000 {
		slog.Warn("invalid env var value, using default", "key", key, "value", s, "default", def)
		return def
	}
	return v
}

// newRateLimitMiddleware returns an http.Handler middleware that enforces both a
// global token-bucket limiter and a per-IP token-bucket limiter. Requests that
// exceed either limit receive an immediate 429 JSON response and never enter the
// downstream recovery/logging chain.
//
// The client IP is taken from the direct TCP connection (r.RemoteAddr) only;
// proxy headers are not trusted.
func newRateLimitMiddleware(global *rate.Limiter, ipCache *lru.Cache[string, *rate.Limiter], perIPRPS int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Check global limiter first.
			if !global.Allow() {
				res := global.Reserve()
				delay := res.Delay()
				res.Cancel()
				retryAfter := int(delay.Seconds()) + 1
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				metrics.RateLimitRejections.WithLabelValues("global").Inc()
				writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate limit exceeded")
				return
			}

			// Resolve the client IP.
			ip := clientIP(r)

			// Look up or create the per-IP limiter.
			limiter, ok := ipCache.Get(ip)
			if !ok {
				limiter = rate.NewLimiter(rate.Limit(perIPRPS), perIPRPS*2)
				ipCache.Add(ip, limiter)
			}

			if !limiter.Allow() {
				res := limiter.Reserve()
				delay := res.Delay()
				res.Cancel()
				retryAfter := int(delay.Seconds()) + 1
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				metrics.RateLimitRejections.WithLabelValues("per_ip").Inc()
				writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate limit exceeded")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// clientIP returns the direct TCP peer IP from r.RemoteAddr with the port
// stripped. Proxy headers (X-Forwarded-For, X-Real-IP) are intentionally
// ignored because they are attacker-controlled without a trusted proxy list.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// clusterAuthWarnOnce ensures the misconfiguration warning is logged only once.
var clusterAuthWarnOnce sync.Once

// withClusterAuth returns a per-handler middleware that gates access to cluster
// and replication routes based on whether the cluster is active and whether a
// shared secret has been configured.
//
// Behaviour:
//   - cluster inactive (coordinator == nil): pass through, no auth required.
//   - cluster active + secret empty: reject all requests with 403; log once.
//   - cluster active + secret non-empty: require "Authorization: Bearer <token>";
//     reject with 401 on mismatch (constant-time compare).
func withClusterAuth(secret string, clusterActive bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !clusterActive {
				// Cluster is disabled; no auth required.
				next.ServeHTTP(w, r)
				return
			}

			if secret == "" {
				// Cluster is active but no secret is configured — this is a
				// misconfiguration. Reject all callers and warn once.
				clusterAuthWarnOnce.Do(func() {
					slog.Warn("rest: cluster is active but no cluster secret is set; all replication/cluster requests will be rejected with 403")
				})
				writeError(w, http.StatusForbidden, "cluster_auth_misconfigured", "cluster auth is not configured")
				return
			}

			// Extract and validate Bearer token. auth.ValidateStaticToken enforces
			// a length cap before the constant-time compare to prevent DoS via
			// large Authorization header allocations.
			token, found := auth.ParseBearerToken(r.Header.Get("Authorization"))
			if !found {
				writeError(w, http.StatusUnauthorized, "cluster_auth_required", "cluster authorization required")
				return
			}
			if !auth.ValidateStaticToken(token, secret) {
				writeError(w, http.StatusUnauthorized, "cluster_auth_failed", "invalid cluster token")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// withClusterAuthMiddleware wraps a handler with cluster auth using the server's
// current coordinator state. The coordinator state is evaluated per-request so
// that routes added at construction time respect coordinator changes made later
// via SetCoordinator / DisableCluster.
func (s *Server) withClusterAuthMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		clusterActive := s.coordinator != nil
		var secret string
		if clusterActive {
			secret = s.coordinator.ClusterSecret()
		}
		withClusterAuth(secret, clusterActive)(next).ServeHTTP(w, r)
	}
}

func (s *Server) handleListEngrams(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	vault := ctxVault(r)

	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	if offset < 0 {
		offset = 0
	}

	sortBy := q.Get("sort") // "created" or "accessed"

	var tags []string
	if raw := q.Get("tags"); raw != "" {
		for _, t := range strings.Split(raw, ",") {
			if t = strings.TrimSpace(t); t != "" {
				tags = append(tags, t)
			}
		}
	}

	state := q.Get("state")

	var minConf, maxConf float64
	if v := q.Get("min_confidence"); v != "" {
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid min_confidence: %s", v), http.StatusBadRequest)
			return
		}
		minConf = parsed
	}
	if v := q.Get("max_confidence"); v != "" {
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid max_confidence: %s", v), http.StatusBadRequest)
			return
		}
		maxConf = parsed
	}

	since := q.Get("since")
	before := q.Get("before")

	req := &ListEngramsRequest{
		Vault:   vault,
		Limit:   limit,
		Offset:  offset,
		Sort:    sortBy,
		Tags:    tags,
		State:   state,
		MinConf: float32(minConf),
		MaxConf: float32(maxConf),
		Since:   since,
		Before:  before,
	}

	resp, err := s.engine.ListEngrams(r.Context(), req)
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetEngramLinks(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "missing engram id")
		return
	}
	if !isValidEngramID(id) {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid engram id format")
		return
	}
	vault := ctxVault(r)
	resp, err := s.engine.GetEngramLinks(r.Context(), &GetEngramLinksRequest{ID: id, Vault: vault})
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

// handleBatchGetEngramLinks returns associations for multiple engrams in one call.
// POST /api/engrams/links/batch
// Body: {"ids": ["ulid1", ...], "vault": "x", "max_per_node": 50}
// Response 200: {"links": {"id1": [{target_id, rel_type, weight, co_activation_count}], ...}}
func (s *Server) handleBatchGetEngramLinks(w http.ResponseWriter, r *http.Request) {
	var req BatchGetEngramLinksRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	if len(req.IDs) == 0 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'ids' array is required and must not be empty")
		return
	}
	if len(req.IDs) > 200 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'ids' exceeds maximum batch size of 200")
		return
	}
	vault, resolveErr := resolveHandlerVault(r, req.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	req.Vault = vault
	resp, err := s.engine.GetBatchEngramLinks(r.Context(), &req)
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListVaults(w http.ResponseWriter, r *http.Request) {
	vaults, err := s.engine.ListVaults(r.Context())
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}

	// Merge in vaults that exist in the auth config but haven't had an engram
	// written yet (or a Hello call pre-fix). This ensures newly created vaults
	// appear in the dropdown immediately after creation.
	if s.authStore != nil {
		cfgs, cfgErr := s.authStore.ListVaultConfigs()
		if cfgErr == nil {
			seen := make(map[string]struct{}, len(vaults))
			for _, v := range vaults {
				seen[v] = struct{}{}
			}
			for _, cfg := range cfgs {
				if cfg.Name != "" {
					if _, ok := seen[cfg.Name]; !ok {
						vaults = append(vaults, cfg.Name)
					}
				}
			}
		}
	}

	// Every vault for the admin session (the console's vault picker and
	// `muninn vault list`); for a key or an open vault, only the caller's own
	// (SEC-25). A server built with no auth store authenticates nothing, on
	// any route, and has no caller to scope to.
	if s.authStore != nil {
		vaults = auth.VaultsVisibleTo(r.Context(), vaults)
	}
	s.sendJSON(w, http.StatusOK, vaults)
}

func (s *Server) handleVaultStats() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Get all vaults using the same merge pattern as handleListVaults.
		if _, err := s.engine.ListVaults(r.Context()); err != nil {
			s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
			return
		}
		vaultNames := s.collectVaultNames(r, s.authStore)

		type vaultStat struct {
			Name        string `json:"name"`
			EngramCount int64  `json:"engram_count"`
		}

		result := make([]vaultStat, 0, len(vaultNames))
		for _, name := range vaultNames {
			req := &mbp.StatRequest{Vault: name}
			stat, err := s.engine.Stat(r.Context(), req)
			if err != nil {
				stat = &mbp.StatResponse{}
			}
			result = append(result, vaultStat{Name: name, EngramCount: stat.EngramCount})
		}
		s.sendJSON(w, http.StatusOK, result)
	}
}

type entityTimelinePager interface {
	GetEntityTimelinePage(ctx context.Context, vault, entityName string, afterCreatedAt time.Time, afterID string, maxCreatedAt time.Time, maxID string, limit int) (*engine.EntityTimeline, error)
}

type vaultIncarnationProvider interface {
	VaultIncarnation(vault string) string
}

func (s *Server) vaultIncarnation(vault string) string {
	if p, ok := s.engine.(vaultIncarnationProvider); ok {
		if inc := p.VaultIncarnation(vault); inc != "" {
			return inc
		}
	}
	return "v0:" + vault
}

func (s *Server) restCursorScopeHash(r *http.Request, vault string) string {
	mode, _ := r.Context().Value(auth.ContextMode).(string)
	admin := strconv.FormatBool(auth.AdminSessionFromContext(r.Context()))
	keyID := ""
	if k, ok := r.Context().Value(auth.ContextAPIKey).(*auth.APIKey); ok && k != nil {
		keyID = k.ID
	}
	return app.HashCursorField(vault, mode, admin, keyID)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	vault := ctxVault(r)
	q := r.URL.Query()
	sinceStr := strings.TrimSpace(q.Get("since"))
	explicitSince := sinceStr != ""
	since := time.Now().UTC().Add(-24 * time.Hour)
	if explicitSince {
		if t, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			since = t.UTC()
		}
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	if offset < 0 {
		offset = 0
	}
	maxBytes, _ := strconv.Atoi(q.Get("max_bytes"))
	before := q.Get("before")
	cursorStr := q.Get("cursor")
	if before != "" && cursorStr != "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, app.FormatConflictMessage("cursor", "before"))
		return
	}
	if before != "" {
		if _, err := storage.ParseULID(before); err != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, fmt.Sprintf("invalid 'before' cursor: %v", err))
			return
		}
	}

	callerScope := s.restCursorScopeHash(r, vault)
	incarnation := s.vaultIncarnation(vault)
	filterHash := app.HashCursorField("default")
	if explicitSince {
		filterHash = app.HashCursorField("explicit", since.UTC().Format(time.RFC3339Nano))
	}
	var highKey string
	if cursorStr != "" {
		payload, vErr := s.cursors.Verify(cursorStr, app.CursorExpectation{
			Vault:       vault,
			Incarnation: incarnation,
			Op:          "session",
			ScopeHash:   callerScope,
			FilterHash:  filterHash,
			Dir:         "desc",
		})
		if vErr != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, vErr.Error())
			return
		}
		if !explicitSince && payload.Cutoff != "" {
			parsedCutoff, err := time.Parse(time.RFC3339Nano, payload.Cutoff)
			if err != nil {
				s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid session cursor cutoff")
				return
			}
			since = parsedCutoff.UTC()
		}
		before = payload.LastKey
		highKey = payload.HighKey
	}

	resp, err := s.engine.GetSession(r.Context(), &GetSessionRequest{
		Vault:  vault,
		Since:  since,
		Before: before,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		s.sendAppError(r, w, err)
		return
	}
	if afterInc := s.vaultIncarnation(vault); afterInc != incarnation {
		if cursorStr != "" {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid cursor: vault was cleared or recreated")
			return
		}
		incarnation = afterInc
		resp, err = s.engine.GetSession(r.Context(), &GetSessionRequest{
			Vault:  vault,
			Since:  since,
			Before: before,
			Limit:  limit,
			Offset: offset,
		})
		if err != nil {
			s.sendAppError(r, w, err)
			return
		}
		if s.vaultIncarnation(vault) != incarnation {
			s.sendError(r, w, http.StatusConflict, ErrInvalidEngram, "vault was cleared during session read; retry")
			return
		}
	}
	if highKey == "" && len(resp.Entries) > 0 {
		highKey = resp.Entries[0].ID
	}

	budget := app.ResolveTransportBudget(maxBytes)
	page, err := app.EncodePage(app.PageSpec[SessionItem, GetSessionResponse]{
		Items:        resp.Entries,
		HasMoreAfter: resp.Truncated || (offset+len(resp.Entries) < resp.Total),
		MaxBytes:     budget,
		BuildEnvelope: func(items []SessionItem, nextCursor string, truncated bool) GetSessionResponse {
			if items == nil {
				items = []SessionItem{}
			}
			out := *resp
			out.Entries = items
			out.Truncated = truncated
			if truncated && len(items) > 0 {
				out.NextBefore = items[len(items)-1].ID
				out.NextCursor = nextCursor
			} else {
				out.NextBefore = ""
				out.NextCursor = ""
			}
			return out
		},
		MakeCursor: func(last SessionItem) (string, error) {
			return s.cursors.Sign(app.CursorPayload{
				Vault:       vault,
				Incarnation: incarnation,
				Op:          "session",
				ScopeHash:   callerScope,
				FilterHash:  filterHash,
				Dir:         "desc",
				Cutoff:      since.UTC().Format(time.RFC3339Nano),
				HighKey:     highKey,
				LastKey:     last.ID,
			})
		},
		ShrinkRow: func(item SessionItem, previewBytes int) SessionItem {
			conceptBudget := previewBytes / 2
			contentBudget := previewBytes - conceptBudget
			conceptPreview, cutConcept := app.TruncateUTF8Runes(item.Concept, conceptBudget)
			contentPreview, cutContent := app.TruncateUTF8Runes(item.Content, contentBudget)
			out := SessionItem{
				ID:        item.ID,
				Concept:   conceptPreview,
				Content:   contentPreview,
				CreatedAt: item.CreatedAt,
			}
			var fields []string
			if cutConcept {
				fields = append(fields, "concept")
			}
			if cutContent {
				fields = append(fields, "content")
			}
			if len(fields) > 0 {
				out.TruncatedFields = fields
				out.Continuation = app.ReadContinuation(item.ID)
			}
			return out
		},
		MeasureWire: func(env GetSessionResponse) (int, error) {
			return restWireBytes(env)
		},
	})
	if err != nil {
		s.sendAppError(r, w, err)
		return
	}
	s.sendJSON(w, http.StatusOK, page.Envelope)
}

func parseRESTTimelineKey(raw string) (time.Time, string, error) {
	tsStr, idStr, ok := strings.Cut(raw, ":")
	nanos, pErr := strconv.ParseInt(tsStr, 10, 64)
	if !ok || pErr != nil || idStr == "" {
		return time.Time{}, "", app.InvalidArgument("invalid entity timeline cursor", "cursor")
	}
	return time.Unix(0, nanos).UTC(), idStr, nil
}

func (s *Server) handleEntityTimeline(w http.ResponseWriter, r *http.Request) {
	entityName := strings.TrimSpace(r.PathValue("name"))
	if entityName == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "entity name is required")
		return
	}
	pager, ok := s.engine.(entityTimelinePager)
	if !ok {
		s.sendError(r, w, http.StatusNotImplemented, ErrInternal, "entity timeline not supported")
		return
	}

	vault := ctxVault(r)
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	maxBytes, _ := strconv.Atoi(q.Get("max_bytes"))
	cursorStr := q.Get("cursor")

	callerScope := s.restCursorScopeHash(r, vault)
	incarnation := s.vaultIncarnation(vault)
	filterHash := app.HashCursorField(strings.ToLower(entityName))
	var afterCreatedAt time.Time
	var afterID string
	var maxCreatedAt time.Time
	var maxID string
	var highKey string
	if cursorStr != "" {
		payload, vErr := s.cursors.Verify(cursorStr, app.CursorExpectation{
			Vault:       vault,
			Incarnation: incarnation,
			Op:          "entity_timeline",
			ScopeHash:   callerScope,
			FilterHash:  filterHash,
			Dir:         "asc",
		})
		if vErr != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, vErr.Error())
			return
		}
		var pErr error
		afterCreatedAt, afterID, pErr = parseRESTTimelineKey(payload.LastKey)
		if pErr != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, pErr.Error())
			return
		}
		highKey = payload.HighKey
		if highKey != "" {
			maxCreatedAt, maxID, pErr = parseRESTTimelineKey(highKey)
			if pErr != nil {
				s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, pErr.Error())
				return
			}
		}
	}

	tl, err := pager.GetEntityTimelinePage(r.Context(), vault, entityName, afterCreatedAt, afterID, maxCreatedAt, maxID, limit)
	if err != nil {
		s.sendAppError(r, w, err)
		return
	}
	if afterInc := s.vaultIncarnation(vault); afterInc != incarnation {
		if cursorStr != "" {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid cursor: vault was cleared or recreated")
			return
		}
		incarnation = afterInc
		tl, err = pager.GetEntityTimelinePage(r.Context(), vault, entityName, afterCreatedAt, afterID, maxCreatedAt, maxID, limit)
		if err != nil {
			s.sendAppError(r, w, err)
			return
		}
		if s.vaultIncarnation(vault) != incarnation {
			s.sendError(r, w, http.StatusConflict, ErrInvalidEngram, "vault was cleared during entity timeline read; retry")
			return
		}
	}
	if tl == nil {
		tl = &engine.EntityTimeline{
			Entity:       entityName,
			Exists:       false,
			MentionCount: 0,
			Entries:      []engine.TimelineEntry{},
			Count:        0,
		}
	}
	if highKey == "" {
		if tl.HighKey != "" {
			highKey = tl.HighKey
		} else if len(tl.Entries) > 0 {
			last := tl.Entries[len(tl.Entries)-1]
			highKey = fmt.Sprintf("%d:%s", last.CreatedAt.UTC().UnixNano(), last.EngramID)
		}
	}

	budget := app.ResolveTransportBudget(maxBytes)
	page, err := app.EncodePage(app.PageSpec[engine.TimelineEntry, engine.EntityTimeline]{
		Items:        tl.Entries,
		HasMoreAfter: tl.Exists && tl.Truncated,
		MaxBytes:     budget,
		BuildEnvelope: func(items []engine.TimelineEntry, nextCursor string, truncated bool) engine.EntityTimeline {
			if items == nil {
				items = []engine.TimelineEntry{}
			}
			if !tl.Exists {
				return engine.EntityTimeline{
					Entity:       entityName,
					Exists:       false,
					MentionCount: 0,
					Entries:      []engine.TimelineEntry{},
					Count:        0,
				}
			}
			out := *tl
			out.Entries = items
			out.Count = len(items)
			out.Truncated = truncated
			out.NextCursor = nextCursor
			return out
		},
		MakeCursor: func(last engine.TimelineEntry) (string, error) {
			return s.cursors.Sign(app.CursorPayload{
				Vault:       vault,
				Incarnation: incarnation,
				Op:          "entity_timeline",
				ScopeHash:   callerScope,
				FilterHash:  filterHash,
				Dir:         "asc",
				HighKey:     highKey,
				LastKey:     fmt.Sprintf("%d:%s", last.CreatedAt.UTC().UnixNano(), last.EngramID),
			})
		},
		ShrinkRow: func(item engine.TimelineEntry, previewBytes int) engine.TimelineEntry {
			conceptBudget := previewBytes / 2
			summaryBudget := previewBytes - conceptBudget
			conceptPreview, cutConcept := app.TruncateUTF8Runes(item.Concept, conceptBudget)
			summaryPreview, cutSummary := app.TruncateUTF8Runes(item.Summary, summaryBudget)
			out := engine.TimelineEntry{
				EngramID:  item.EngramID,
				Concept:   conceptPreview,
				CreatedAt: item.CreatedAt,
				Summary:   summaryPreview,
			}
			var fields []string
			if cutConcept {
				fields = append(fields, "concept")
			}
			if cutSummary {
				fields = append(fields, "summary")
			}
			if len(fields) > 0 {
				out.TruncatedFields = fields
				out.Continuation = app.ReadContinuation(item.EngramID)
			}
			return out
		},
		ShrinkEnvelope: func(env engine.EntityTimeline, maxFieldBytes int) engine.EntityTimeline {
			truncatedName, _ := app.TruncateUTF8Runes(env.Entity, maxFieldBytes)
			env.Entity = truncatedName
			return env
		},
		MeasureWire: func(env engine.EntityTimeline) (int, error) {
			return restWireBytes(env)
		},
	})
	if err != nil {
		s.sendAppError(r, w, err)
		return
	}
	s.sendJSON(w, http.StatusOK, page.Envelope)
}

// maxTimezoneNameLen bounds the accepted length of the tz query parameter.
// IANA timezone names are well under this; the cap keeps untrusted input from
// reaching time.LoadLocation with an unreasonably long string.
const maxTimezoneNameLen = 64

func (s *Server) handleGetActivityCounts(w http.ResponseWriter, r *http.Request) {
	vault := ctxVault(r)

	// Validate days parameter — reject malformed input.
	daysStr := r.URL.Query().Get("days")
	days := 7
	if daysStr != "" {
		d, err := strconv.Atoi(daysStr)
		if err != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid 'days' parameter: must be an integer")
			return
		}
		if d < 1 || d > 180 {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid 'days' parameter: must be between 1 and 180")
			return
		}
		days = d
	}

	// Resolve the timezone used for day bucketing. Clients send their IANA
	// name (e.g. "America/Los_Angeles") so the chart groups activity by the
	// viewer's local calendar day. A missing, overlong, or unrecognized value
	// falls back to UTC rather than erroring, so a bad client value can never
	// break the chart and the default behavior is unchanged.
	loc := time.UTC
	if tzStr := r.URL.Query().Get("tz"); tzStr != "" && len(tzStr) <= maxTimezoneNameLen {
		if l, err := time.LoadLocation(tzStr); err == nil {
			loc = l
		}
	}

	// Validate until parameter — reject malformed input, normalize to end-of-day in loc.
	untilStr := r.URL.Query().Get("until")
	var until time.Time
	if untilStr != "" {
		t, err := time.Parse("2006-01-02", untilStr)
		if err != nil {
			s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid 'until' parameter: expected YYYY-MM-DD format")
			return
		}
		// End of that day in loc (ms-precision to match ULID granularity).
		until = time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 999000000, loc)
	} else {
		// Default: end of today in loc.
		now := time.Now().In(loc)
		until = time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 999000000, loc)
	}

	// since = start of the first day in the window (00:00:00.000 in loc).
	since := time.Date(until.Year(), until.Month(), until.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -(days - 1))

	resp, err := s.engine.GetActivityCounts(r.Context(), &ActivityCountsRequest{Vault: vault, Since: since, Until: until})
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleEvolve(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "missing engram id")
		return
	}
	if !isValidEngramID(id) {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid engram id format")
		return
	}
	var body struct {
		NewContent string `json:"new_content"`
		Content    string `json:"content"`
		Reason     string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	ncRes, aliasErr := app.ResolveNewContentStrings(body.NewContent, body.Content)
	if aliasErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, aliasErr.Error())
		return
	}
	if !ncRes.Found || body.Reason == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'new_content' and 'reason' are required")
		return
	}
	resp, err := s.engine.Evolve(r.Context(), ctxVault(r), id, ncRes.Value, body.Reason)
	if err != nil {
		s.sendEngramWriteError(r, w, err)
		return
	}
	if len(ncRes.Notes) > 0 {
		resp.Notes = append(resp.Notes, ncRes.Notes...)
	}
	s.sendJSON(w, http.StatusOK, resp)
}

type forkResolver interface {
	ResolveFork(context.Context, *ResolveForkRequest) (*ResolveForkResponse, error)
}

func (s *Server) handleResolveFork(w http.ResponseWriter, r *http.Request) {
	if s.authStore != nil {
		mode, _ := r.Context().Value(auth.ContextMode).(string)
		spec, _ := app.DefaultCatalog().Lookup("resolve_fork")
		if err := app.DefaultCatalog().Authorize(spec, mode, false); err != nil {
			s.sendAppError(r, w, err)
			return
		}
	} else {
		r = r.WithContext(context.WithValue(r.Context(), auth.ContextMode, auth.ModeFull))
	}
	var req ResolveForkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendAppError(r, w, app.InvalidArgument("invalid request body"))
		return
	}
	vault, err := resolveHandlerVault(r, req.Vault)
	if err != nil {
		s.sendAppError(r, w, app.InvalidArgument(err.Error()))
		return
	}
	req.Vault = vault
	resolver, ok := s.engine.(forkResolver)
	if !ok {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, "fork resolution unavailable")
		return
	}
	resp, err := resolver.ResolveFork(r.Context(), &req)
	if err != nil {
		s.sendAppError(r, w, err)
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleConsolidateEngrams(w http.ResponseWriter, r *http.Request) {
	var body ConsolidateRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	if len(body.IDs) < 2 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'ids' must contain at least 2 engram IDs")
		return
	}
	if len(body.IDs) > 50 {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'ids' exceeds maximum of 50")
		return
	}
	if body.MergedContent == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'merged_content' is required")
		return
	}
	vault, resolveErr := resolveHandlerVault(r, body.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	resp, err := s.engine.Consolidate(r.Context(), vault, body.IDs, body.MergedContent)
	if err != nil {
		s.sendEngramWriteError(r, w, err)
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDecide(w http.ResponseWriter, r *http.Request) {
	var body DecideRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	if body.Decision == "" || body.Rationale == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'decision' and 'rationale' are required")
		return
	}
	vault, resolveErr := resolveHandlerVault(r, body.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	resp, err := s.engine.Decide(r.Context(), vault, body.Decision, body.Rationale, body.Alternatives, body.EvidenceIDs)
	if err != nil {
		s.sendEngramWriteError(r, w, err)
		return
	}
	s.sendJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "missing engram id")
		return
	}
	if !isValidEngramID(id) {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid engram id format")
		return
	}
	resp, err := s.engine.Restore(r.Context(), ctxVault(r), id)
	if err != nil {
		if errors.Is(err, engine.ErrEngramNotFound) {
			s.sendError(r, w, http.StatusNotFound, ErrEngramNotFound, err.Error())
		} else {
			s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		}
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleTraverse(w http.ResponseWriter, r *http.Request) {
	var body TraverseRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	if body.StartID == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'start_id' is required")
		return
	}
	if body.MaxHops <= 0 {
		body.MaxHops = 3
	}
	if body.MaxHops > 5 {
		body.MaxHops = 5
	}
	if body.MaxNodes <= 0 {
		body.MaxNodes = 50
	}
	if body.MaxNodes > 100 {
		body.MaxNodes = 100
	}
	aliasArgs := make(map[string]any, 4)
	if len(body.Relations) > 0 {
		aliasArgs["relations"] = body.Relations
	}
	if len(body.RelTypes) > 0 {
		aliasArgs["rel_types"] = body.RelTypes
	}
	if body.Relation != "" {
		aliasArgs["relation"] = body.Relation
	}
	if body.RelType != "" {
		aliasArgs["rel_type"] = body.RelType
	}
	relRes, aliasErr := app.ResolveRelationsAlias(aliasArgs)
	if aliasErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, aliasErr.Error())
		return
	}
	body.RelTypes = relRes.Values
	body.Relations = relRes.Values
	vault, resolveErr := resolveHandlerVault(r, body.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	resp, err := s.engine.Traverse(r.Context(), vault, &body)
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	if len(relRes.Notes) > 0 {
		resp.Notes = append(resp.Notes, relRes.Notes...)
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleExplain(w http.ResponseWriter, r *http.Request) {
	var body ExplainRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	if body.EngramID == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "'engram_id' is required")
		return
	}
	vault, resolveErr := resolveHandlerVault(r, body.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	resp, err := s.engine.Explain(r.Context(), vault, &body)
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSetState(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "missing engram id")
		return
	}
	if !isValidEngramID(id) {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid engram id format")
		return
	}
	var body SetStateRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	validStates := map[string]bool{
		"planning": true, "active": true, "paused": true, "blocked": true,
		"completed": true, "cancelled": true, "archived": true,
	}
	if !validStates[body.State] {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram,
			"'state' must be one of: planning, active, paused, blocked, completed, cancelled, archived")
		return
	}
	vault, resolveErr := resolveHandlerVault(r, body.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	if err := s.engine.UpdateState(r.Context(), vault, id, body.State, body.Reason); err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, SetStateResponse{
		ID:      id,
		State:   body.State,
		Updated: true,
	})
}

func (s *Server) handleUpdateTags(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "missing engram id")
		return
	}
	if !isValidEngramID(id) {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid engram id format")
		return
	}
	var body UpdateTagsRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid request body")
		return
	}
	vault, resolveErr := resolveHandlerVault(r, body.Vault)
	if resolveErr != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, resolveErr.Error())
		return
	}
	if body.Tags == nil {
		body.Tags = []string{}
	}
	if err := s.engine.UpdateTags(r.Context(), vault, id, body.Tags); err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, UpdateTagsResponse{
		ID:   id,
		Tags: body.Tags,
	})
}

func (s *Server) handleListDeleted(w http.ResponseWriter, r *http.Request) {
	vault := ctxVault(r)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	resp, err := s.engine.ListDeleted(r.Context(), vault, limit)
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRetryEnrich(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "missing engram id")
		return
	}
	if !isValidEngramID(id) {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "invalid engram id format")
		return
	}
	resp, err := s.engine.RetryEnrich(r.Context(), ctxVault(r), id)
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrEnrichmentError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleContradictions(w http.ResponseWriter, r *http.Request) {
	resp, err := s.engine.GetContradictions(r.Context(), ctxVault(r))
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleResolveContradiction(w http.ResponseWriter, r *http.Request) {
	var req ResolveContradictionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, err.Error())
		return
	}
	if req.IDA == "" || req.IDB == "" {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, "id_a and id_b are required")
		return
	}
	vault := ctxVault(r)
	if err := s.engine.ResolveContradiction(r.Context(), vault, req.IDA, req.IDB); err != nil {
		s.sendVaultError(r, w, err)
		return
	}
	s.sendJSON(w, http.StatusOK, ResolveContradictionResponse{Resolved: true})
	s.EmitAudit(r, "contradiction.resolve", "vault", vault, "ok", nil)
}

func (s *Server) handleGuide(w http.ResponseWriter, r *http.Request) {
	guide, err := s.engine.GetGuide(r.Context(), ctxVault(r))
	if err != nil {
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
		return
	}
	s.sendJSON(w, http.StatusOK, GuideResponse{Guide: guide})
}

func subscriptionEnded(err error, vault string) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, auth.ErrVaultNoLongerPublic):
		return fmt.Sprintf("vault %q requires an API key", vault)
	case errors.Is(err, auth.ErrSessionRevoked), errors.Is(err, auth.ErrSessionExpired), errors.Is(err, auth.ErrSessionInvalid):
		return err.Error()
	default:
		return auth.ErrKeyNoLongerValid.Error()
	}
}

// sseKeepaliveInterval is how often an open subscription stream is sent a ping.
// It is also the longest a stream with nothing to deliver goes without asking
// whether it is still authorised (SEC-23).
const sseKeepaliveInterval = 30 * time.Second

// handleSubscribe opens a long-lived SSE connection. The client receives
// ActivationPush events as JSON-encoded server-sent events.
//
// Delivery is best-effort: if the client reads too slowly, pushes are dropped
// (the subscription stays alive). The connection sends a keepalive ping every
// 30 seconds so reverse proxies do not close idle streams.
//
// Query params:
//
//	vault     — vault name (optional; must match the authenticated vault when provided)
//	context   — (repeatable) subscription context strings for semantic matching
//	threshold — float32 score threshold, default 0.5
//	on_write  — "true"|"1" to receive a push on every qualifying write
//	            (alias: "push_on_write", which is what the SDKs send)
//	ttl       — subscription TTL in seconds, 0 = no expiry
//	rate      — max pushes/sec, default 10
//
// The stream is authorised for as long as what authorised it holds: before
// every push and on every keepalive the server asks again, and ends the stream
// with an "error" event when the key is no longer valid or the vault is no
// longer public (SEC-23).
func (s *Server) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	vault := ctxVault(r)
	contextStrs := q["context"]

	threshold := float32(0.5)
	if v := q.Get("threshold"); v != "" {
		if f, err := strconv.ParseFloat(v, 32); err == nil {
			threshold = float32(f)
		}
	}
	if threshold < 0 || threshold > 1 {
		threshold = 0.5
	}
	ttl := 0
	if v := q.Get("ttl"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			ttl = i
		}
	}
	if ttl < 0 {
		ttl = 0
	}
	rateLimit := 10
	if v := q.Get("rate"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			rateLimit = i
		}
	}
	if rateLimit < 1 {
		rateLimit = 1
	} else if rateLimit > 1000 {
		rateLimit = 1000
	}
	// Accept both "on_write" (original server param) and "push_on_write" (the name
	// all three SDKs — Python, Node, Swift — actually send). Accepting both keeps
	// existing SDK clients working without a breaking rename. See issue #437.
	pushOnWriteParam := func(name string) bool {
		v := q.Get(name)
		return v == "true" || v == "1"
	}
	pushOnWrite := pushOnWriteParam("on_write") || pushOnWriteParam("push_on_write")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	// Buffered channel for pushes. The deliver func is non-blocking: it drops
	// pushes when the channel is full rather than blocking the trigger worker.
	pushCh := make(chan *trigger.ActivationPush, 32)

	// T6: local drop counter — tracks consecutive drops for this connection.
	// We use a plain int64 because deliver and the SSE loop are sequential
	// (deliver puts into pushCh; the SSE loop drains it), but deliver may be
	// called from any goroutine, so we use an atomic for safety.
	var consecutiveDrops int64

	deliver := func(ctx context.Context, push *trigger.ActivationPush) error {
		select {
		case pushCh <- push:
			// Successful delivery — reset consecutive drop counter.
			atomic.StoreInt64(&consecutiveDrops, 0)
		default:
			// Client too slow — drop this push, keep subscription alive.
			atomic.AddInt64(&consecutiveDrops, 1)
		}
		return nil
	}

	req := &mbp.SubscribeRequest{
		Context:     contextStrs,
		Threshold:   threshold,
		Vault:       vault,
		TTL:         ttl,
		RateLimit:   rateLimit,
		PushOnWrite: pushOnWrite,
	}

	subID, stillAuthorized, err := s.authStore.OpenStream(r.Context(), vault, func() (string, error) {
		return s.engine.SubscribeWithDeliver(r.Context(), req, deliver)
	})
	if isVaultConflict(err) {
		if auth.AdminSessionFromContext(r.Context()) {
			s.sendVaultError(r, w, err)
		} else {
			http.Error(w, `{"error":"vault unavailable"}`, http.StatusUnauthorized)
		}
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	if err != nil {
		var errMsg string
		if errors.Is(err, trigger.ErrVaultSubscriptionLimitReached) || errors.Is(err, trigger.ErrGlobalSubscriptionLimitReached) {
			errMsg = "subscription limit reached"
		} else {
			errMsg = err.Error()
		}
		fmt.Fprintf(w, "event: error\ndata: {\"error\":%q}\n\n", errMsg)
		flusher.Flush()
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.engine.Unsubscribe(ctx, subID)
	}()

	streamHandle, regErr := s.streams.Register(r.Context(), stream.StreamMeta{
		Kind:         stream.KindRESTSubscribe,
		SessionID:    subID,
		Vault:        vault,
		PrincipalKey: auth.PrincipalKeyFromContext(r.Context()),
		AuthCheck:    stillAuthorized,
	})
	if regErr != nil {
		if errors.Is(regErr, stream.ErrAuthRevoked) {
			reason := subscriptionEnded(stillAuthorized(), vault)
			if reason == "" {
				reason = auth.ErrKeyNoLongerValid.Error()
			}
			fmt.Fprintf(w, "event: error\ndata: {\"error\":%q}\n\n", reason)
		} else {
			fmt.Fprintf(w, "event: error\ndata: {\"error\":\"server shutting down\"}\n\n")
		}
		flusher.Flush()
		return
	}
	defer streamHandle.Close()

	if err := streamHandle.CheckAuth(); err != nil {
		reason := subscriptionEnded(stillAuthorized(), vault)
		if reason == "" {
			reason = auth.ErrKeyNoLongerValid.Error()
		}
		fmt.Fprintf(w, "event: error\ndata: {\"error\":%q}\n\n", reason)
		flusher.Flush()
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	fmt.Fprintf(w, "event: subscribed\ndata: {\"id\":%q}\n\n", subID)
	flusher.Flush()

	keepalive := sseKeepaliveInterval
	if s.sseKeepalive > 0 {
		keepalive = s.sseKeepalive
	}
	ping := time.NewTicker(keepalive)
	defer ping.Stop()

	streamEnded := func() bool {
		reason := subscriptionEnded(stillAuthorized(), vault)
		if reason == "" {
			return false
		}
		fmt.Fprintf(w, "event: error\ndata: {\"error\":%q}\n\n", reason)
		flusher.Flush()
		return true
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-streamHandle.Context().Done():
			if errors.Is(context.Cause(streamHandle.Context()), stream.ErrAuthRevoked) {
				reason := subscriptionEnded(stillAuthorized(), vault)
				if reason == "" {
					reason = auth.ErrKeyNoLongerValid.Error()
				}
				fmt.Fprintf(w, "event: error\ndata: {\"error\":%q}\n\n", reason)
				flusher.Flush()
				return
			}
			reason := streamHandle.CloseReason()
			if reason == "" {
				reason = "shutdown"
			}
			fmt.Fprintf(w, "event: shutdown\ndata: {\"reason\":%q}\n\n", reason)
			flusher.Flush()
			return
		case <-ping.C:
			if streamEnded() {
				return
			}
			fmt.Fprintf(w, "event: ping\ndata: {}\n\n")
			flusher.Flush()
		case push, ok := <-pushCh:
			if !ok {
				return
			}
			if streamEnded() {
				return
			}
			// T6: Check whether the deliver func has been dropping pushes for this
			// connection. If consecutiveDrops reached 50, the client is too slow and
			// we terminate the stream so the worker goroutine isn't blocked indefinitely.
			if atomic.LoadInt64(&consecutiveDrops) >= 50 {
				slog.Warn("SSE: slow subscriber disconnected", "sub_id", subID,
					"consecutive_drops", atomic.LoadInt64(&consecutiveDrops))
				return
			}
			data, err := json.Marshal(map[string]interface{}{
				"subscription_id": push.SubscriptionID,
				"trigger":         string(push.Trigger),
				"score":           push.Score,
				"push_number":     push.PushNumber,
				"at":              push.At.UnixNano(),
				"engram": func() interface{} {
					if push.Engram == nil {
						return nil
					}
					return map[string]interface{}{
						"id":      push.Engram.ID.String(),
						"concept": push.Engram.Concept,
						"content": push.Engram.Content,
					}
				}(),
				"why": push.Why,
			})
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: push\ndata: %s\n\n", data)
			flusher.Flush()
		}
	}
}
