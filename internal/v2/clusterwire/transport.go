package clusterwire

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/scrypster/muninndb/internal/v2/replication"
)

const (
	helloPath    = "/v2/cluster/hello"
	joinPath     = "/v2/cluster/join"
	rpcPath      = "/v2/cluster/rpc"
	snapshotPath = "/v2/cluster/snapshot"
	controlLimit = 64 << 10
	messageLimit = 24 << 20
)

type Config struct {
	Peers                map[string]string
	ClientTLS, ServerTLS *tls.Config
	Timeout              time.Duration
	MaxSnapshotBytes     int64
}

type Transport struct {
	Handle         func(context.Context, string, replication.Digest, replication.Request) (replication.Reply, error)
	Node           *replication.Node
	id             string
	clock          replication.Clock
	version        replication.Version
	peers          map[string]string
	client         *http.Client
	server         *http.Server
	lifetime       context.Context
	stop           context.CancelFunc
	snapshotLimit  int64
	timeout        time.Duration
	voteTimeout    time.Duration
	handoffTimeout time.Duration
	mu             sync.Mutex
	conns          map[*trackedConn]struct{}
	handlers       sync.WaitGroup
	pending        map[challengeID]pending
	sessions       map[string]*session
	connecting     map[string]bool
	secret         []byte
	policy         replication.Digest
}

var _ replication.PeerTransport = (*Transport)(nil)

func validOrigin(u *url.URL) bool {
	if u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()
}

func New(cfg Config, local replication.Config, clock replication.Clock, store replication.StateStore, sink replication.StorageSink, log replication.LogStore) (*Transport, error) {
	if cfg.Timeout <= 0 || cfg.MaxSnapshotBytes <= 0 || cfg.ClientTLS != nil && cfg.ClientTLS.InsecureSkipVerify {
		return nil, errors.New("clusterwire requires a positive timeout, snapshot limit and verified TLS")
	}
	peers := make(map[string]string)
	voters := 0
	for _, member := range local.Members {
		if member.Role != replication.Observer {
			voters++
		}
		if member.ID == local.ID {
			continue
		}
		raw := cfg.Peers[member.ID]
		u, err := url.Parse(raw)
		if err != nil || !validOrigin(u) {
			return nil, fmt.Errorf("invalid peer origin for %q: require HTTPS or loopback HTTP", member.ID)
		}
		peers[member.ID] = u.String()
	}
	dialer := &net.Dialer{Timeout: cfg.Timeout}
	pool := &http.Transport{
		DialContext:            dialer.DialContext,
		TLSHandshakeTimeout:    cfg.Timeout,
		IdleConnTimeout:        cfg.Timeout,
		MaxResponseHeaderBytes: controlLimit,
		DisableCompression:     true,
	}
	if cfg.ClientTLS != nil {
		pool.TLSClientConfig = cfg.ClientTLS.Clone()
	}
	t := &Transport{
		id:            local.ID,
		clock:         clock,
		peers:         peers,
		snapshotLimit: cfg.MaxSnapshotBytes,
		timeout:       cfg.Timeout,
		version: replication.Version{
			PeerProtocol:   replication.PeerProtocol,
			StorageSchema:  replication.StorageSchema,
			ManifestDigest: local.ManifestDigest,
		},
		client: &http.Client{
			Transport:     pool,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		conns:      make(map[*trackedConn]struct{}),
		pending:    make(map[challengeID]pending),
		sessions:   make(map[string]*session),
		connecting: make(map[string]bool),
		secret:     bytes.Clone(local.Secret),
	}
	node, err := replication.New(local, clock, store, sink, log, t)
	if err != nil {
		return nil, err
	}
	t.Node = node
	t.Handle = node.Handle
	drift := time.Duration(local.MaxClockDriftPPM)
	fast, slow := 1000000+drift, 1000000-drift
	handoffWait := (local.GrantDuration*fast + slow - 1) / slow
	electionBudget := max(local.GrantDuration, cfg.Timeout)
	conservativeGrant := local.GrantDuration * slow / fast
	t.handoffTimeout = handoffWait + min(math.MaxInt64-handoffWait, electionBudget)
	t.voteTimeout = min(cfg.Timeout, max(time.Nanosecond, conservativeGrant/time.Duration(voters+1)))
	t.policy = policyDigest(local.Policy)
	t.lifetime, t.stop = context.WithCancel(context.Background())
	t.server = &http.Server{
		Handler:           http.HandlerFunc(t.serve),
		BaseContext:       func(net.Listener) context.Context { return t.lifetime },
		ReadHeaderTimeout: cfg.Timeout,
		ReadTimeout:       cfg.Timeout,
		IdleTimeout:       cfg.Timeout,
		MaxHeaderBytes:    controlLimit,
	}
	if cfg.ServerTLS != nil {
		t.server.TLSConfig = cfg.ServerTLS.Clone()
	}
	return t, nil
}

type trackingListener struct {
	net.Listener
	transport *Transport
}

type trackedConn struct {
	net.Conn
	transport *Transport
}

func (l trackingListener) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &trackedConn{Conn: raw, transport: l.transport}
	l.transport.mu.Lock()
	l.transport.conns[c] = struct{}{}
	l.transport.mu.Unlock()
	return c, nil
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.transport.mu.Lock()
	delete(c.transport.conns, c)
	c.transport.mu.Unlock()
	return err
}

func (t *Transport) Serve(l net.Listener) error {
	l = trackingListener{Listener: l, transport: t}
	if t.server.TLSConfig != nil {
		return t.server.ServeTLS(l, "", "")
	}
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		l.Close()
		return errors.New("plaintext cluster listener requires loopback")
	}
	return t.server.Serve(l)
}

func (t *Transport) Shutdown(ctx context.Context) error {
	t.mu.Lock()
	t.stop()
	t.mu.Unlock()
	defer t.client.CloseIdleConnections()
	err := t.server.Shutdown(ctx)
	if err != nil {
		t.mu.Lock()
		conns := maps.Clone(t.conns)
		t.mu.Unlock()
		for c := range conns {
			c.Close()
		}
		err = errors.Join(err, t.server.Close())
	}
	t.handlers.Wait()
	return err
}

func writeDeadline(parent context.Context, timeout time.Duration) time.Time {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	return deadline
}

func (t *Transport) serve(w http.ResponseWriter, r *http.Request) {
	t.mu.Lock()
	if t.lifetime.Err() != nil {
		t.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	t.handlers.Add(1)
	t.mu.Unlock()
	defer t.handlers.Done()
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	signature := parseMAC(r.Header.Get("X-Cluster-MAC"))
	limit := int64(controlLimit)
	if r.URL.Path == rpcPath && signature != nil {
		limit = messageLimit
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	http.NewResponseController(w).SetWriteDeadline(writeDeadline(r.Context(), t.timeout))
	if err != nil {
		var netErr net.Error
		switch {
		case errors.As(err, new(*http.MaxBytesError)):
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		case errors.As(err, &netErr) && netErr.Timeout():
			w.WriteHeader(http.StatusRequestTimeout)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}
	switch r.URL.Path {
	case helloPath:
		var h replication.Hello
		if !t.decodeRequest(w, data, &h) {
			return
		}
		c, err := t.challenge(h)
		respond(w, c, err)
	case joinPath:
		var j join
		if !t.decodeRequest(w, data, &j) {
			return
		}
		ack, err := t.accept(j)
		respond(w, ack, err)
	case rpcPath, snapshotPath:
		t.rpc(w, r, data, signature)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func decode(data []byte, value any) error {
	return jsonv2.Unmarshal(data, value, json.FormatByteArrayAsArray(true))
}

func (t *Transport) decodeRequest(w http.ResponseWriter, data []byte, value any) bool {
	err := decode(data, value)
	if err == nil {
		return true
	}
	var invalid *jsonv2.SemanticError
	if errors.As(err, &invalid) && strings.Contains(string(invalid.JSONPointer), "/Version") {
		respond(w, nil, &replication.IncompatibleVersionError{Required: t.version})
	} else {
		w.WriteHeader(http.StatusBadRequest)
	}
	return false
}

func respond(w http.ResponseWriter, value any, err error) {
	w.Header().Set("Content-Type", "application/json")
	var mismatch *replication.IncompatibleVersionError
	if errors.As(err, &mismatch) {
		w.WriteHeader(mismatch.HTTPStatus())
		value = mismatch
	} else if errors.Is(err, replication.ErrUnavailable) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	} else if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	json.NewEncoder(w).Encode(value)
}

func readJSON(r io.Reader, value any) error {
	b, err := io.ReadAll(io.LimitReader(r, controlLimit+1))
	if err != nil {
		return err
	}
	if len(b) > controlLimit {
		return replication.ErrCorrupt
	}
	return decode(b, value)
}

type responseBody struct {
	io.ReadCloser
	status  int
	ctx     context.Context
	cancel  context.CancelCauseFunc
	timer   *time.Timer
	release func()
}

func (b *responseBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

func (t *Transport) post(ctx context.Context, peer, path string, data []byte, tag string, timeout time.Duration) (*responseBody, error) {
	origin, ok := t.peers[peer]
	if !ok {
		return nil, replication.ErrAuthentication
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tag != "" {
		req.Header.Set("X-Cluster-MAC", tag)
	}
	if t.lifetime.Err() != nil {
		return nil, replication.ErrUnavailable
	}
	body := &responseBody{}
	var cancel context.CancelFunc
	if path == snapshotPath {
		ctx, body.cancel = context.WithCancelCause(ctx)
		body.timer = time.AfterFunc(timeout, func() {
			body.cancel(errors.Join(replication.ErrUnavailable, context.DeadlineExceeded))
		})
		cancel = func() {
			body.timer.Stop()
			body.cancel(nil)
		}
	} else {
		ctx, cancel = context.WithTimeoutCause(ctx, timeout, errors.Join(replication.ErrUnavailable, context.DeadlineExceeded))
	}
	stop := context.AfterFunc(t.lifetime, cancel)
	body.release = func() { stop(); cancel() }
	res, err := t.client.Do(req.WithContext(ctx))
	if err != nil {
		body.release()
		if callerErr := req.Context().Err(); callerErr != nil {
			return nil, callerErr
		}
		return nil, errors.Join(replication.ErrUnavailable, err)
	}
	body.ReadCloser = res.Body
	body.status = res.StatusCode
	body.ctx = ctx
	switch res.StatusCode {
	case http.StatusOK:
		return body, nil
	case http.StatusServiceUnavailable:
		if path == rpcPath || path == snapshotPath {
			return body, nil
		}
		body.Close()
		return nil, replication.ErrUnavailable
	case http.StatusUpgradeRequired:
		defer body.Close()
		var mismatch replication.IncompatibleVersionError
		if err := readJSON(body, &mismatch); err != nil {
			return nil, err
		}
		return nil, &mismatch
	case http.StatusUnauthorized, http.StatusForbidden:
		body.Close()
		return nil, replication.ErrAuthentication
	default:
		body.Close()
		return nil, fmt.Errorf("cluster HTTP status %d: %w", res.StatusCode, replication.ErrCorrupt)
	}
}
