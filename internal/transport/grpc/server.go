package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/app"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/storage"
	streampkg "github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	pb "github.com/scrypster/muninndb/proto/gen/go/muninn/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

// EngineAPI is the interface the gRPC server requires from the engine.
type EngineAPI interface {
	Hello(ctx context.Context, req *pb.HelloRequest) (*pb.HelloResponse, error)
	Write(ctx context.Context, req *pb.WriteRequest) (*pb.WriteResponse, error)
	BatchWrite(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error)
	Read(ctx context.Context, req *pb.ReadRequest) (*pb.ReadResponse, error)
	Activate(ctx context.Context, req *pb.ActivateRequest) (*pb.ActivateResponse, error)
	Link(ctx context.Context, req *pb.LinkRequest) (*pb.LinkResponse, error)
	Forget(ctx context.Context, req *pb.ForgetRequest) (*pb.ForgetResponse, error)
	BatchForget(ctx context.Context, req *pb.BatchForgetRequest) (*pb.BatchForgetResponse, error)
	Stat(ctx context.Context, req *pb.StatRequest) (*pb.StatResponse, error)
	ListVaults(ctx context.Context, req *pb.ListVaultsRequest) (*pb.ListVaultsResponse, error)
	Subscribe(ctx context.Context, req *pb.SubscribeRequest) (*pb.SubscribeResponse, error)
	SubscribeWithDeliver(ctx context.Context, req *pb.SubscribeRequest, deliver trigger.DeliverFunc) (string, error)
	Unsubscribe(ctx context.Context, subID string) error
	AdjustConfidence(ctx context.Context, req *pb.AdjustConfidenceRequest) (*pb.AdjustConfidenceResponse, error)
}

// Server implements the MuninnDB gRPC service.
type Server struct {
	pb.UnimplementedMuninnDBServer
	addr      string
	engine    EngineAPI
	authStore *auth.Store
	gs        *grpc.Server
	tlsConfig *tls.Config // nil = plain TCP

	// streamRecheck overrides subscribeRecheckInterval when positive. Tests
	// set it so they do not wait thirty seconds for an idle stream's check.
	streamRecheck time.Duration
	streams       *streampkg.Registry
}

func (s *Server) SetStreamRegistry(reg *streampkg.Registry) {
	if reg != nil {
		s.streams = reg
		if s.authStore != nil {
			s.authStore.RegisterRevocationHook(s, func(principalKey, reason string) {
				reg.CancelByPrincipal(principalKey, reason)
			})
		}
	}
}

// notCortexUnaryInterceptor turns a write refused by the cluster single-writer
// gate into FailedPrecondition with the leader hint, rather than the
// codes.Unknown a bare error would produce (#596). It sits at the interceptor
// chain so every RPC — present and future — inherits the mapping; there is no
// per-handler list to keep in sync.
//
// FailedPrecondition, not Unavailable: the gRPC spec reserves Unavailable for
// "retry the SAME call against the SAME backend", which is exactly wrong here.
// FailedPrecondition tells the client to fix something first — go to the Cortex.
func notCortexUnaryInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	resp, err := handler(ctx, req)
	return resp, mapNotCortex(err)
}

func notCortexStreamInterceptor(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	return mapNotCortex(handler(srv, ss))
}

func mapNotCortex(err error) error {
	if errors.Is(err, app.ErrClusterUnavailable) || errors.Is(err, mbp.ErrNotLeader) {
		return app.ToGRPC(err)
	}
	return err
}

func denyReadOnlyMutation(ctx context.Context) error {
	if auth.ReadOnlyFromContext(ctx) {
		return status.Error(codes.PermissionDenied, "read-only key cannot write")
	}
	return nil
}

// denyWriteOnlyRead rejects write-mode (ingest-only) keys on RPCs that return
// stored memory or vault state: Read, Activate, Stat, ListVaults, Subscribe,
// and AdjustConfidence (which returns an engram's confidence).
// It is the gRPC counterpart of REST's auth.WriteOnlyGuard and of MCP's
// write-mode tool gate. Which RPCs are reads is pinned against the service
// descriptor by TestEveryRPCHasAModeClass, and the behaviour for every mode
// and every RPC by TestCredentialModeMatrix.
func denyWriteOnlyRead(ctx context.Context) error {
	if auth.WriteOnlyFromContext(ctx) {
		return status.Error(codes.PermissionDenied, "write-only key cannot read")
	}
	return nil
}

// msgInvalidVaultName is what a request is told when it names something no
// vault can be called (auth.IsValidVaultName). A caller with no key names a
// vault before it has shown any credential, and the name is looked up to find
// out whether that vault is public; a message can carry megabytes in that
// field. The name is checked first, and the refusal does not repeat it
// (SEC-27). The status code is the one the request got before the check
// existed: Unauthenticated with no key, PermissionDenied for a key naming a
// vault that is not its own. Every path that makes a vault public has checked
// its name against the same rule, so this refuses no vault that could have
// been reached.
const msgInvalidVaultName = "invalid vault name"

// resolveRequestVault validates the vault named in an RPC request against the
// authenticated context and returns the vault to hand to the engine. It mirrors
// the REST layer's validateResolvedVault so gRPC enforces the same vault model:
//
//   - Keyed request: the key's vault is authoritative. An empty request vault
//     resolves to it; any other value is PermissionDenied (a key scoped to
//     vault A can never operate on vault B, even a public one). The auth
//     interceptor validates the key but does not pin the vault — this is where
//     the pin is enforced.
//   - Unkeyed request: the request vault (default "default") must be a vault
//     configured Public, else Unauthenticated. This re-check is essential for
//     streaming RPCs (Activate, Subscribe), where the interceptor runs before
//     the first message arrives and can only pre-authorize "default".
//
// Fails closed when no auth store is present.
func (s *Server) resolveRequestVault(ctx context.Context, reqVault string) (string, error) {
	reqVault = strings.TrimSpace(reqVault)
	if key, ok := ctx.Value(auth.ContextAPIKey).(*auth.APIKey); ok && key != nil {
		if reqVault != "" && reqVault != key.Vault {
			if !auth.IsValidVaultName(reqVault) {
				return "", status.Error(codes.PermissionDenied, msgInvalidVaultName)
			}
			return "", status.Errorf(codes.PermissionDenied, "api key is not authorized for vault %q", reqVault)
		}
		return key.Vault, nil
	}

	vault := reqVault
	if vault == "" {
		vault = "default"
	}
	// A name no vault can have is refused as that, before it is looked up or
	// repeated back: see msgInvalidVaultName.
	if !auth.IsValidVaultName(vault) {
		return "", status.Error(codes.Unauthenticated, msgInvalidVaultName)
	}
	if s.authStore == nil {
		return "", status.Errorf(codes.Unauthenticated, "vault %q requires an API key", vault)
	}
	cfg, err := s.authStore.GetVaultConfig(vault)
	if err != nil || !cfg.Public {
		return "", status.Errorf(codes.Unauthenticated, "vault %q requires an API key", vault)
	}
	return vault, nil
}

// NewServer creates a new gRPC server.
// authStore is required and used to validate API keys on every inbound RPC.
// tlsConfig, if non-nil, enables TLS using gRPC transport credentials.
func NewServer(addr string, engine EngineAPI, authStore *auth.Store, tlsConfig *tls.Config) *Server {
	kasp := keepalive.ServerParameters{
		Time:              10 * time.Second, // seconds, ping interval
		Timeout:           5 * time.Second,  // seconds, ping timeout
		MaxConnectionIdle: 5 * time.Minute,  // 5 minutes
		MaxConnectionAge:  30 * time.Minute, // 30 minutes
	}

	server := &Server{
		addr:      addr,
		engine:    engine,
		authStore: authStore,
		tlsConfig: tlsConfig,
		streams:   streampkg.NewRegistry(streampkg.DefaultConfig()),
	}
	if authStore != nil {
		reg := server.streams
		authStore.RegisterRevocationHook(server, func(principalKey, reason string) {
			reg.CancelByPrincipal(principalKey, reason)
		})
	}

	opts := []grpc.ServerOption{
		grpc.MaxConcurrentStreams(500),
		grpc.StatsHandler(connTagger{}),
		grpc.KeepaliveParams(kasp),
		grpc.ChainUnaryInterceptor(server.authUnaryInterceptor, notCortexUnaryInterceptor),
		grpc.ChainStreamInterceptor(server.authStreamInterceptor, notCortexStreamInterceptor),
	}
	if tlsConfig != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsConfig)))
		slog.Info("grpc: TLS enabled", "addr", addr)
	}

	gs := grpc.NewServer(opts...)
	server.gs = gs

	pb.RegisterMuninnDBServer(gs, server)
	return server
}

// authUnaryInterceptor is a gRPC unary server interceptor that enforces API key
// authentication. It mirrors the logic of auth.VaultAuthMiddleware:
//
//   - If an "authorization" or "x-api-key" metadata value is present, the token is
//     validated via the auth store. An invalid token always results in
//     codes.Unauthenticated regardless of vault visibility.
//   - If no token is provided, the vault config is consulted. Non-public vaults
//     (including unconfigured vaults, which default to fail-closed) require a key.
//     Public vaults run in full mode.
//
// The vault name is read from the request if it implements VaultNamer; otherwise
// "default" is used.
func (s *Server) authUnaryInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	vault := "default"
	type vaultNamer interface{ GetVault() string }
	if vn, ok := req.(vaultNamer); ok {
		if v := vn.GetVault(); v != "" {
			vault = v
		}
	}

	var token string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			token, _ = strings.CutPrefix(vals[0], "Bearer ")
		}
		if token == "" {
			if vals := md.Get("x-api-key"); len(vals) > 0 {
				token = vals[0]
			}
		}
	}

	if token != "" {
		key, err := s.authStore.ValidateAPIKey(token)
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, "invalid api key")
		}
		// Inject auth context values so downstream handlers can inspect them.
		ctx = context.WithValue(ctx, auth.ContextVault, key.Vault)
		ctx = context.WithValue(ctx, auth.ContextMode, key.Mode)
		ctx = context.WithValue(ctx, auth.ContextAPIKey, &key)
		return handler(ctx, req)
	}

	// No token — check vault config (fail-closed: unconfigured vaults require a key).
	if !auth.IsValidVaultName(vault) {
		return nil, status.Error(codes.Unauthenticated, msgInvalidVaultName)
	}
	cfg, err := s.authStore.GetVaultConfig(vault)
	if err != nil || !cfg.Public {
		return nil, status.Errorf(codes.Unauthenticated, "vault %q requires an API key", vault)
	}

	ctx = context.WithValue(ctx, auth.ContextVault, vault)
	ctx = context.WithValue(ctx, auth.ContextMode, auth.ModeFull)
	return handler(ctx, req)
}

// wrappedStream wraps a grpc.ServerStream and overrides its context so that
// auth values injected by authStreamInterceptor are visible to handlers.
type wrappedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (w *wrappedStream) Context() context.Context { return w.ctx }

// authStreamInterceptor is a gRPC stream server interceptor that enforces API key
// authentication for streaming RPCs (Activate, Subscribe). Because the first
// message has not yet been received when the interceptor runs, the vault is
// always resolved as "default". The auth logic otherwise mirrors
// authUnaryInterceptor.
func (s *Server) authStreamInterceptor(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	ctx := ss.Context()

	var token string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			token, _ = strings.CutPrefix(vals[0], "Bearer ")
		}
		if token == "" {
			if vals := md.Get("x-api-key"); len(vals) > 0 {
				token = vals[0]
			}
		}
	}

	if token != "" {
		key, err := s.authStore.ValidateAPIKey(token)
		if err != nil {
			return status.Error(codes.Unauthenticated, "invalid api key")
		}
		ctx = context.WithValue(ctx, auth.ContextVault, key.Vault)
		ctx = context.WithValue(ctx, auth.ContextMode, key.Mode)
		ctx = context.WithValue(ctx, auth.ContextAPIKey, &key)
		return handler(srv, &wrappedStream{ss, ctx})
	}

	// No token — check default vault config (fail-closed). Public default vault
	// requests run in full mode.
	cfg, err := s.authStore.GetVaultConfig("default")
	if err != nil || !cfg.Public {
		return status.Errorf(codes.Unauthenticated, "vault %q requires an API key", "default")
	}

	ctx = context.WithValue(ctx, auth.ContextVault, "default")
	ctx = context.WithValue(ctx, auth.ContextMode, auth.ModeFull)
	return handler(srv, &wrappedStream{ss, ctx})
}

func (s *Server) Serve(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.addr, err)
	}
	return s.ServeListener(ctx, listener)
}

func (s *Server) ServeListener(ctx context.Context, listener net.Listener) error {
	slog.Info("grpc: listening", "addr", listener.Addr().String())
	defer listener.Close()

	go s.gs.Serve(listener)

	<-ctx.Done()
	if s.streams != nil {
		s.streams.CancelByKind(streampkg.KindGRPCSubscribe, "shutdown")
	}
	s.gs.GracefulStop()
	return nil
}

func (s *Server) Shutdown(ctx context.Context) error {
	if s.streams != nil {
		s.streams.CancelByKind(streampkg.KindGRPCSubscribe, "shutdown")
	}
	done := make(chan struct{})
	go func() {
		s.gs.GracefulStop()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.gs.Stop()
		return ctx.Err()
	}
}

func (s *Server) ForceStop() {
	if s.streams != nil {
		s.streams.CancelByKind(streampkg.KindGRPCSubscribe, "shutdown")
	}
	s.gs.Stop()
}

// RPC Handlers

// Hello implements the Hello RPC.
func (s *Server) Hello(ctx context.Context, req *pb.HelloRequest) (*pb.HelloResponse, error) {
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return nil, err
	}
	req.Vault = vault
	resp, err := s.engine.Hello(ctx, req)
	if err != nil {
		slog.Error("hello failed", "error", err)
		return nil, err
	}
	return resp, nil
}

// Write implements the Write RPC.
func (s *Server) Write(ctx context.Context, req *pb.WriteRequest) (*pb.WriteResponse, error) {
	if err := denyReadOnlyMutation(ctx); err != nil {
		return nil, err
	}
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return nil, err
	}
	req.Vault = vault
	resp, err := s.engine.Write(ctx, req)
	if err != nil {
		slog.Error("write failed", "error", err)
		return nil, err
	}
	return resp, nil
}

// BatchWrite implements the BatchWrite RPC.
func (s *Server) BatchWrite(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
	if err := denyReadOnlyMutation(ctx); err != nil {
		return nil, err
	}
	for _, w := range req.Requests {
		vault, err := s.resolveRequestVault(ctx, w.Vault)
		if err != nil {
			return nil, err
		}
		w.Vault = vault
	}
	resp, err := s.engine.BatchWrite(ctx, req)
	if err != nil {
		slog.Error("batch write failed", "error", err)
		return nil, err
	}
	return resp, nil
}

// Read implements the Read RPC.
func (s *Server) Read(ctx context.Context, req *pb.ReadRequest) (*pb.ReadResponse, error) {
	if err := denyWriteOnlyRead(ctx); err != nil {
		return nil, err
	}
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return nil, err
	}
	req.Vault = vault
	resp, err := s.engine.Read(ctx, req)
	if err != nil {
		slog.Error("read failed", "error", err)
		return nil, err
	}
	return resp, nil
}

// Forget implements the Forget RPC.
func (s *Server) Forget(ctx context.Context, req *pb.ForgetRequest) (*pb.ForgetResponse, error) {
	if err := denyReadOnlyMutation(ctx); err != nil {
		return nil, err
	}
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return nil, err
	}
	req.Vault = vault
	resp, err := s.engine.Forget(ctx, req)
	if err != nil {
		slog.Error("forget failed", "error", err)
		return nil, err
	}
	return resp, nil
}

// BatchForget implements the BatchForget RPC.
func (s *Server) BatchForget(ctx context.Context, req *pb.BatchForgetRequest) (*pb.BatchForgetResponse, error) {
	if err := denyReadOnlyMutation(ctx); err != nil {
		return nil, err
	}
	for _, r := range req.Requests {
		vault, err := s.resolveRequestVault(ctx, r.Vault)
		if err != nil {
			return nil, err
		}
		r.Vault = vault
	}
	return s.engine.BatchForget(ctx, req)
}

// Stat implements the Stat RPC.
func (s *Server) Stat(ctx context.Context, req *pb.StatRequest) (*pb.StatResponse, error) {
	if err := denyWriteOnlyRead(ctx); err != nil {
		return nil, err
	}
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return nil, err
	}
	req.Vault = vault
	resp, err := s.engine.Stat(ctx, req)
	if err != nil {
		slog.Error("stat failed", "error", err)
		return nil, err
	}
	return resp, nil
}

// ListVaults implements the ListVaults RPC.
// Requires a valid API key — anonymous/public-vault callers are rejected to
// prevent cross-vault name enumeration by unauthenticated clients. A key is
// pinned to one vault and is told about that vault only: enumeration by an
// authenticated client is the same disclosure (SEC-25).
func (s *Server) ListVaults(ctx context.Context, req *pb.ListVaultsRequest) (*pb.ListVaultsResponse, error) {
	key, _ := ctx.Value(auth.ContextAPIKey).(*auth.APIKey)
	if key == nil {
		return nil, status.Error(codes.Unauthenticated, "ListVaults requires an API key")
	}
	if err := denyWriteOnlyRead(ctx); err != nil {
		return nil, err
	}
	resp, err := s.engine.ListVaults(ctx, req)
	if err != nil {
		slog.Error("list vaults failed", "error", err)
		return nil, err
	}
	// The key's own vault, whatever else the server holds.
	resp.Vaults = []string{key.Vault}
	return resp, nil
}

// Link implements the Link RPC.
func (s *Server) Link(ctx context.Context, req *pb.LinkRequest) (*pb.LinkResponse, error) {
	if err := denyReadOnlyMutation(ctx); err != nil {
		return nil, err
	}
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return nil, err
	}
	req.Vault = vault
	resp, err := s.engine.Link(ctx, req)
	if err != nil {
		// A link that would replace an edge of another relation at the same
		// weight in the same direction (STO-15) is refused, and the caller
		// changes the weight. Bare, it reached the client as codes.Unknown and
		// was logged here as a server fault.
		if errors.Is(err, storage.ErrAssocRelTypeCollision) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		slog.Error("link failed", "error", err)
		return nil, err
	}
	return resp, nil
}

// AdjustConfidence implements the AdjustConfidence RPC. Mirrors Link:
// denyReadOnlyMutation rejects observe-mode keys, resolveRequestVault rewrites
// req.Vault to the canonical bound vault, then the engine adapter handles ULID
// parsing and the documented sentinel→codes mapping.
func (s *Server) AdjustConfidence(ctx context.Context, req *pb.AdjustConfidenceRequest) (*pb.AdjustConfidenceResponse, error) {
	if err := denyReadOnlyMutation(ctx); err != nil {
		return nil, err
	}
	// The response carries the resulting confidence, and with delta 0 nothing
	// changes: for an ingest-only key that is a read (SEC-19).
	if err := denyWriteOnlyRead(ctx); err != nil {
		return nil, err
	}
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return nil, err
	}
	req.Vault = vault
	resp, err := s.engine.AdjustConfidence(ctx, req)
	if err != nil {
		slog.Error("adjust_confidence failed", "error", err)
		return nil, err
	}
	return resp, nil
}

// Activate implements the Activate RPC (server-streaming).
func (s *Server) Activate(req *pb.ActivateRequest, stream pb.MuninnDB_ActivateServer) error {
	ctx := stream.Context()
	if err := denyWriteOnlyRead(ctx); err != nil {
		return err
	}
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return err
	}
	req.Vault = vault
	resp, err := s.engine.Activate(ctx, req)
	if err != nil {
		slog.Error("activate failed", "error", err)
		return err
	}

	// Send response to client
	if err := stream.Send(resp); err != nil {
		slog.Error("send activate response failed", "error", err)
		return err
	}

	return nil
}

// maxSubscribeStreamsPerConnection is how many Subscribe streams one client
// connection may have open at once. It is the number an MBP connection is
// allowed (mbp.maxSubscriptionsPerConnection) for the same reason: a vault
// allows 100 subscriptions in all, and without a limit of its own one
// connection could hold every one of them. A client that needs more opens
// another connection. This bounds what ONE connection takes; it does not stop
// a caller who opens many connections (SEC-26 residual).
const maxSubscribeStreamsPerConnection = 8

// connState is what the server keeps about one client connection.
type connState struct {
	subscribeStreams atomic.Int32 // Subscribe streams open on it now
}

type connStateKey struct{}

// connOf returns the state of the connection an RPC arrived on, or nil for a
// handler called without a transport (as unit tests do).
func connOf(ctx context.Context) *connState {
	c, _ := ctx.Value(connStateKey{}).(*connState)
	return c
}

// connTagger is a stats.Handler whose only job is to give each client
// connection a connState, carried in the context every RPC on that connection
// inherits. gRPC has no other per-connection hook: a handler sees a stream,
// and the peer address alone does not say when a connection has been replaced.
type connTagger struct{}

func (connTagger) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return context.WithValue(ctx, connStateKey{}, &connState{})
}
func (connTagger) HandleConn(context.Context, stats.ConnStats) {}
func (connTagger) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}
func (connTagger) HandleRPC(context.Context, stats.RPCStats) {}

// subscribeRecheckInterval is the longest an open Subscribe stream with nothing
// to deliver goes without asking whether it is still authorised (SEC-23). It is
// the interval of the REST subscription stream's keepalive, which does the same
// job there.
const subscribeRecheckInterval = 30 * time.Second

func subscriptionEnded(err error, vault string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, auth.ErrVaultNoLongerPublic):
		return status.Errorf(codes.Unauthenticated, "vault %q requires an API key", vault)
	default:
		return status.Error(codes.Unauthenticated, auth.ErrKeyNoLongerValid.Error())
	}
}

// Subscribe implements the Subscribe RPC (bidirectional streaming).
// The client sends one SubscribeRequest; the server streams ActivationPush
// messages until the client disconnects or the subscription TTL expires.
//
// The stream is authorised for as long as what authorised it holds: the server
// asks again before every push and periodically in between, and ends the
// stream with Unauthenticated when the key is no longer valid or the vault is
// no longer public (SEC-23).
func (s *Server) Subscribe(stream pb.MuninnDB_SubscribeServer) error {
	ctx := stream.Context()
	if err := denyWriteOnlyRead(ctx); err != nil {
		return err
	}

	// One connection holds a bounded number of Subscribe streams at a time, so
	// that it cannot take every subscription its vault allows (SEC-26). The
	// place is taken before anything is read from the stream and given back
	// when the stream ends, however it ends.
	if conn := connOf(ctx); conn != nil {
		if conn.subscribeStreams.Add(1) > maxSubscribeStreamsPerConnection {
			conn.subscribeStreams.Add(-1)
			return status.Error(codes.ResourceExhausted, "subscription limit reached for this connection")
		}
		defer conn.subscribeStreams.Add(-1)
	}

	req, err := stream.Recv()
	if err != nil {
		return err
	}

	// Enforce vault scope on the subscription's vault. The stream interceptor
	// runs before this first message, so for unkeyed sessions it could only
	// pre-authorize "default"; re-resolve here against the actual vault.
	vault, err := s.resolveRequestVault(ctx, req.Vault)
	if err != nil {
		return err
	}
	req.Vault = vault

	// Buffered push channel. The deliver func is non-blocking: it drops the push
	// if the channel is full so the trigger worker goroutine is never blocked.
	// When the stream context is cancelled the deliver func returns an error,
	// which causes DeliveryRouter to remove the subscription automatically.
	pushCh := make(chan *trigger.ActivationPush, 32)

	deliver := func(ctx context.Context, push *trigger.ActivationPush) error {
		select {
		case pushCh <- push:
			return nil
		case <-ctx.Done():
			// Stream closed — signal DeliveryRouter to remove this subscription.
			return ctx.Err()
		default:
			// Client too slow — drop this push, keep subscription alive.
			return nil
		}
	}

	subID, stillAuthorized, err := s.authStore.OpenStream(ctx, vault, func() (string, error) {
		return s.engine.SubscribeWithDeliver(ctx, req, deliver)
	})
	if err != nil {
		if errors.Is(err, trigger.ErrVaultSubscriptionLimitReached) || errors.Is(err, trigger.ErrGlobalSubscriptionLimitReached) {
			return status.Error(codes.ResourceExhausted, "subscription limit reached")
		}
		slog.Error("subscribe failed", "error", err)
		return err
	}
	defer s.engine.Unsubscribe(context.Background(), subID)

	streamHandle, regErr := s.streams.Register(ctx, streampkg.StreamMeta{
		Kind:         streampkg.KindGRPCSubscribe,
		SessionID:    subID,
		Vault:        vault,
		PrincipalKey: auth.PrincipalKeyFromContext(ctx),
		AuthCheck:    stillAuthorized,
	})
	if regErr != nil {
		if errors.Is(regErr, streampkg.ErrAuthRevoked) {
			if err := subscriptionEnded(stillAuthorized(), vault); err != nil {
				return err
			}
			return status.Error(codes.Unauthenticated, auth.ErrKeyNoLongerValid.Error())
		}
		return status.Error(codes.Unavailable, "server shutting down")
	}
	defer streamHandle.Close()

	if err := streamHandle.CheckAuth(); err != nil {
		if endErr := subscriptionEnded(stillAuthorized(), vault); endErr != nil {
			return endErr
		}
		return status.Error(codes.Unauthenticated, auth.ErrKeyNoLongerValid.Error())
	}

	if err := stream.Send(&pb.ActivationPush{
		SubscriptionId: subID,
		Trigger:        "subscription_created",
		At:             time.Now().UnixNano(),
	}); err != nil {
		return err
	}

	interval := subscribeRecheckInterval
	if s.streamRecheck > 0 {
		interval = s.streamRecheck
	}
	recheck := time.NewTicker(interval)
	defer recheck.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-streamHandle.Context().Done():
			if errors.Is(context.Cause(streamHandle.Context()), streampkg.ErrAuthRevoked) {
				if err := subscriptionEnded(stillAuthorized(), vault); err != nil {
					return err
				}
				return status.Error(codes.Unauthenticated, auth.ErrKeyNoLongerValid.Error())
			}
			reason := streamHandle.CloseReason()
			if reason == "" {
				reason = "shutdown"
			}
			_ = stream.Send(&pb.ActivationPush{
				SubscriptionId: subID,
				Trigger:        reason,
				At:             time.Now().UnixNano(),
			})
			return nil
		case <-recheck.C:
			if err := subscriptionEnded(stillAuthorized(), vault); err != nil {
				return err
			}
		case push, ok := <-pushCh:
			if !ok {
				return nil
			}
			if err := subscriptionEnded(stillAuthorized(), vault); err != nil {
				return err
			}
			pbPush := &pb.ActivationPush{
				SubscriptionId: push.SubscriptionID,
				Trigger:        string(push.Trigger),
				PushNumber:     int32(push.PushNumber),
				At:             push.At.UnixNano(),
			}
			if push.Engram != nil {
				pbPush.Activation = &pb.ActivationItem{
					Id:      push.Engram.ID.String(),
					Concept: push.Engram.Concept,
					Content: push.Engram.Content,
					Score:   float32(push.Score),
					Why:     push.Why,
				}
			}
			if err := stream.Send(pbPush); err != nil {
				slog.Error("grpc send push failed", "error", err)
				return err
			}
		}
	}
}
