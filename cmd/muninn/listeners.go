package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultListenerBindRetries = 3
	defaultListenerBindDelay   = 200 * time.Millisecond
)

type listenerSpec struct {
	name string
	addr string
}

type boundListeners struct {
	mu        sync.Mutex
	listeners map[string]net.Listener
}

func (b *boundListeners) Peek(name string) net.Listener {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.listeners[name]
}

func (b *boundListeners) Take(name string) net.Listener {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ln, ok := b.listeners[name]
	if !ok {
		return nil
	}
	delete(b.listeners, name)
	return ln
}

func (b *boundListeners) Addr(name string) string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ln, ok := b.listeners[name]
	if !ok || ln == nil {
		return ""
	}
	return ln.Addr().String()
}

func (b *boundListeners) CloseAll() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for name, ln := range b.listeners {
		if ln != nil {
			_ = ln.Close()
		}
		delete(b.listeners, name)
	}
}

func isAddrInUse(err error) bool {
	if err == nil {
		return false
	}
	if isAddrInUseErrno(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "address already in use") || strings.Contains(msg, "only one usage of each socket address")
}

func listenWithRetry(ctx context.Context, listenFn func(network, addr string) (net.Listener, error), addr string, retries int, delay time.Duration) (net.Listener, error) {
	if listenFn == nil {
		listenFn = net.Listen
	}
	if retries < 0 {
		retries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		ln, err := listenFn("tcp", addr)
		if err == nil {
			return ln, nil
		}
		lastErr = err
		if !isAddrInUse(err) || attempt == retries {
			return nil, lastErr
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, lastErr
}

func preBindListeners(ctx context.Context, specs []listenerSpec, retries int, delay time.Duration, listenFn func(network, addr string) (net.Listener, error)) (*boundListeners, error) {
	bound := &boundListeners{listeners: make(map[string]net.Listener, len(specs))}
	for _, spec := range specs {
		if strings.TrimSpace(spec.addr) == "" {
			continue
		}
		ln, err := listenWithRetry(ctx, listenFn, spec.addr, retries, delay)
		if err != nil {
			bound.CloseAll()
			return nil, fmt.Errorf("bind %s on %s: %w", spec.name, spec.addr, err)
		}
		bound.listeners[spec.name] = ln
	}
	return bound, nil
}

type deadlineListener interface {
	SetDeadline(time.Time) error
}

type handoffListener struct {
	inner    net.Listener
	detached atomic.Bool
}

func newHandoffListener(inner net.Listener) *handoffListener {
	return &handoffListener{inner: inner}
}

func (h *handoffListener) Accept() (net.Conn, error) {
	for {
		if h.detached.Load() {
			return nil, net.ErrClosed
		}
		if dl, ok := h.inner.(deadlineListener); ok {
			_ = dl.SetDeadline(time.Now().Add(50 * time.Millisecond))
		}
		conn, err := h.inner.Accept()
		if err != nil {
			if h.detached.Load() {
				return nil, net.ErrClosed
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return nil, err
		}
		return conn, nil
	}
}

func (h *handoffListener) Detach() {
	h.detached.Store(true)
	if dl, ok := h.inner.(deadlineListener); ok {
		_ = dl.SetDeadline(time.Now())
	}
}

func (h *handoffListener) RestoreDeadline() {
	if dl, ok := h.inner.(deadlineListener); ok {
		_ = dl.SetDeadline(time.Time{})
	}
}

func (h *handoffListener) Close() error {
	h.Detach()
	return nil
}

func (h *handoffListener) Addr() net.Addr {
	return h.inner.Addr()
}

type startupProbeState struct {
	mu     sync.RWMutex
	status string
	phase  string
}

func startMigrationHealthProbes(mcpLn, restLn net.Listener, tlsCfg *tls.Config, pid int, bootNonce string, formationTimeout time.Duration) (func(status, phase string), func(context.Context)) {
	state := &startupProbeState{status: "migrating", phase: "migrations"}
	setPhase := func(status, phase string) {
		state.mu.Lock()
		state.status = status
		state.phase = phase
		state.mu.Unlock()
	}

	writeStatus := func(w http.ResponseWriter, code int) {
		state.mu.RLock()
		st, ph := state.status, state.phase
		state.mu.RUnlock()
		payload := map[string]any{
			"status": st,
			"phase":  ph,
			"pid":    pid,
		}
		if ph == "cluster_formation" {
			payload["formation_timeout_seconds"] = int64(formationTimeout / time.Second)
		}
		if bootNonce != "" {
			payload["boot_nonce"] = bootNonce
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(payload)
	}

	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("/mcp/health", func(w http.ResponseWriter, r *http.Request) {
		writeStatus(w, http.StatusOK)
	})
	mcpMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeStatus(w, http.StatusServiceUnavailable)
	})

	restMux := http.NewServeMux()
	restMux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeStatus(w, http.StatusOK)
	})
	restMux.HandleFunc("/api/ready", func(w http.ResponseWriter, r *http.Request) {
		writeStatus(w, http.StatusServiceUnavailable)
	})
	restMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeStatus(w, http.StatusServiceUnavailable)
	})

	type activeProbe struct {
		srv *http.Server
		hl  *handoffListener
		wg  sync.WaitGroup
	}
	var probes []*activeProbe

	launch := func(ln net.Listener, handler http.Handler) {
		if ln == nil {
			return
		}
		hl := newHandoffListener(ln)
		var serveLn net.Listener = hl
		if tlsCfg != nil {
			serveLn = tls.NewListener(hl, tlsCfg)
		}
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
		p := &activeProbe{srv: srv, hl: hl}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			_ = srv.Serve(serveLn)
		}()
		probes = append(probes, p)
	}

	launch(mcpLn, mcpMux)
	launch(restLn, restMux)

	var stopOnce sync.Once
	stop := func(ctx context.Context) {
		stopOnce.Do(func() {
			for _, p := range probes {
				p.hl.Detach()
				_ = p.srv.Shutdown(ctx)
				p.wg.Wait()
				p.hl.RestoreDeadline()
			}
		})
	}
	return setPhase, stop
}
