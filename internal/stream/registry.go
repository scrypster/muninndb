package stream

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type Kind string

const (
	KindMCPSSE            Kind = "mcp_sse"
	KindUIEvents          Kind = "ui_events"
	KindRESTSubscribe     Kind = "rest_subscribe"
	KindRESTClusterEvents Kind = "rest_cluster_events"
	KindGRPCSubscribe     Kind = "grpc_subscribe"
	KindMBPSubscription   Kind = "mbp_subscription"
)

const (
	DefaultSessionMaxItems = 64
	DefaultSessionMaxBytes = int64(2 << 20)
	DefaultGlobalMaxBytes  = int64(64 << 20)
	DefaultReserveWait     = 250 * time.Millisecond
	DefaultRetryAfter      = time.Second
)

var (
	ErrRegistrySealed = errors.New("stream registry sealed")
	ErrStreamClosed   = errors.New("stream closed")
	ErrOverloaded     = errors.New("stream overloaded")
	ErrAuthRevoked    = errors.New("stream authorization revoked")
)

type AuthRevokedError struct {
	Reason string
	Err    error
}

func AuthRevokedWithReason(reason string, err error) error {
	if reason == "" {
		reason = "auth_revoked"
	}
	return &AuthRevokedError{Reason: reason, Err: err}
}

func (e *AuthRevokedError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", ErrAuthRevoked.Error(), e.Reason, e.Err)
	}
	return fmt.Sprintf("%s: %s", ErrAuthRevoked.Error(), e.Reason)
}

func (e *AuthRevokedError) Unwrap() []error {
	if e.Err != nil {
		return []error{ErrAuthRevoked, e.Err}
	}
	return []error{ErrAuthRevoked}
}

type OverloadError struct {
	RetryAfter time.Duration
	Scope      string
	Reason     string
}

func (e *OverloadError) Error() string {
	return fmt.Sprintf("stream overloaded (%s): %s", e.Scope, e.Reason)
}

func (e *OverloadError) Unwrap() error {
	return ErrOverloaded
}

func (e *OverloadError) RetryAfterSeconds() int {
	secs := int((e.RetryAfter + time.Second - 1) / time.Second)
	if secs < 1 {
		return 1
	}
	return secs
}

type Config struct {
	SessionMaxItems int
	SessionMaxBytes int64
	GlobalMaxBytes  int64
	ReserveWait     time.Duration
	RetryAfter      time.Duration
}

func DefaultConfig() Config {
	return Config{
		SessionMaxItems: DefaultSessionMaxItems,
		SessionMaxBytes: DefaultSessionMaxBytes,
		GlobalMaxBytes:  DefaultGlobalMaxBytes,
		ReserveWait:     DefaultReserveWait,
		RetryAfter:      DefaultRetryAfter,
	}
}

func normalizeConfig(cfg Config) Config {
	if cfg.SessionMaxItems <= 0 {
		cfg.SessionMaxItems = DefaultSessionMaxItems
	}
	if cfg.SessionMaxBytes <= 0 {
		cfg.SessionMaxBytes = DefaultSessionMaxBytes
	}
	if cfg.GlobalMaxBytes <= 0 {
		cfg.GlobalMaxBytes = DefaultGlobalMaxBytes
	}
	if cfg.ReserveWait <= 0 {
		cfg.ReserveWait = DefaultReserveWait
	}
	if cfg.RetryAfter <= 0 {
		cfg.RetryAfter = DefaultRetryAfter
	}
	return cfg
}

type StreamMeta struct {
	Kind         Kind
	SessionID    string
	Vault        string
	PrincipalKey string
	AuthCheck    func() error
}

type Registry struct {
	cfg Config

	mu                  sync.Mutex
	sealed              bool
	sealReason          string
	handles             map[string]*Handle
	globalReservedBytes int64
	capNotify           chan struct{}

	nextID atomic.Uint64
}

func NewRegistry(cfg Config) *Registry {
	return &Registry{
		cfg:       normalizeConfig(cfg),
		handles:   make(map[string]*Handle),
		capNotify: make(chan struct{}),
	}
}

func (r *Registry) Config() Config {
	return r.cfg
}

func (r *Registry) Register(parent context.Context, meta StreamMeta) (*Handle, error) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	id := strconv.FormatUint(r.nextID.Add(1), 10)
	h := &Handle{
		id:       id,
		registry: r,
		meta:     meta,
		ctx:      ctx,
		cancel:   cancel,
		permits:  make(map[*Permit]struct{}),
	}

	r.mu.Lock()
	if r.sealed {
		reason := r.sealReason
		r.mu.Unlock()
		cancel(ErrRegistrySealed)
		return nil, fmt.Errorf("%w: %s", ErrRegistrySealed, reason)
	}
	r.handles[id] = h
	r.mu.Unlock()

	if meta.AuthCheck != nil {
		if err := h.CheckAuth(); err != nil {
			h.Close()
			return nil, err
		}
	}

	return h, nil
}

func (r *Registry) SealAndCancel(reason string) int {
	if reason == "" {
		reason = "shutdown"
	}
	cause := fmt.Errorf("%w: %s", ErrRegistrySealed, reason)

	r.mu.Lock()
	r.sealed = true
	if r.sealReason == "" {
		r.sealReason = reason
	}
	toCancel := make([]*Handle, 0, len(r.handles))
	for _, h := range r.handles {
		if !h.closed {
			h.closed = true
			h.closeReason = reason
			h.closeErr = cause
			toCancel = append(toCancel, h)
		}
	}
	r.broadcastLocked()
	r.mu.Unlock()

	for _, h := range toCancel {
		h.cancel(cause)
	}
	return len(toCancel)
}

var cancelByPrincipalBeforeCancelHook atomic.Pointer[func(principalKey, reason string)]

func SetCancelByPrincipalBeforeCancelHookForTesting(fn func(principalKey, reason string)) func() {
	if fn == nil {
		cancelByPrincipalBeforeCancelHook.Store(nil)
		return func() {}
	}
	cancelByPrincipalBeforeCancelHook.Store(&fn)
	return func() { cancelByPrincipalBeforeCancelHook.Store(nil) }
}

func (r *Registry) CancelByPrincipal(principalKey, reason string) int {
	if principalKey == "" {
		return 0
	}
	if reason == "" {
		reason = "auth_revoked"
	}
	cause := AuthRevokedWithReason(reason, nil)

	r.mu.Lock()
	var toCancel []*Handle
	for _, h := range r.handles {
		if h.meta.PrincipalKey == principalKey && !h.closed {
			h.closed = true
			h.closeReason = reason
			h.closeErr = cause
			toCancel = append(toCancel, h)
		}
	}
	if len(toCancel) > 0 {
		r.broadcastLocked()
	}
	r.mu.Unlock()

	if len(toCancel) > 0 {
		if hook := cancelByPrincipalBeforeCancelHook.Load(); hook != nil {
			(*hook)(principalKey, reason)
		}
	}

	for _, h := range toCancel {
		h.cancel(cause)
	}
	return len(toCancel)
}

func (r *Registry) CancelByKind(kind Kind, reason string) int {
	if reason == "" {
		reason = "cancelled"
	}
	cause := fmt.Errorf("%w: %s", ErrStreamClosed, reason)

	r.mu.Lock()
	var toCancel []*Handle
	for _, h := range r.handles {
		if h.meta.Kind == kind && !h.closed {
			h.closed = true
			h.closeReason = reason
			h.closeErr = cause
			toCancel = append(toCancel, h)
		}
	}
	if len(toCancel) > 0 {
		r.broadcastLocked()
	}
	r.mu.Unlock()

	for _, h := range toCancel {
		h.cancel(cause)
	}
	return len(toCancel)
}

func (r *Registry) ActiveCount() int {
	r.mu.Lock()
	n := len(r.handles)
	r.mu.Unlock()
	return n
}

func (r *Registry) Sealed() bool {
	r.mu.Lock()
	s := r.sealed
	r.mu.Unlock()
	return s
}

func (r *Registry) GlobalReservedBytes() int64 {
	r.mu.Lock()
	b := r.globalReservedBytes
	r.mu.Unlock()
	return b
}

func (r *Registry) broadcastLocked() {
	close(r.capNotify)
	r.capNotify = make(chan struct{})
}

type Handle struct {
	id       string
	registry *Registry
	meta     StreamMeta
	ctx      context.Context
	cancel   context.CancelCauseFunc

	closed        bool
	closeReason   string
	closeErr      error
	reservedItems int
	reservedBytes int64
	permits       map[*Permit]struct{}
}

func (h *Handle) ID() string               { return h.id }
func (h *Handle) Context() context.Context { return h.ctx }
func (h *Handle) Kind() Kind               { return h.meta.Kind }
func (h *Handle) Meta() StreamMeta         { return h.meta }

func (h *Handle) CloseReason() string {
	r := h.registry
	r.mu.Lock()
	reason := h.closeReason
	r.mu.Unlock()
	return reason
}

func (h *Handle) CloseErr() error {
	_, err := h.closeState()
	return err
}

func (h *Handle) closeState() (bool, error) {
	r := h.registry
	r.mu.Lock()
	closed := h.closed || r.sealed
	cause := h.closeErr
	if cause == nil && r.sealed {
		cause = fmt.Errorf("%w: %s", ErrRegistrySealed, r.sealReason)
	}
	r.mu.Unlock()
	return closed, cause
}

func (h *Handle) Closed() bool {
	closed, _ := h.closeState()
	return closed
}

func (h *Handle) ReservedItems() int {
	r := h.registry
	r.mu.Lock()
	n := h.reservedItems
	r.mu.Unlock()
	return n
}

func (h *Handle) ReservedBytes() int64 {
	r := h.registry
	r.mu.Lock()
	b := h.reservedBytes
	r.mu.Unlock()
	return b
}

func (h *Handle) CheckAuth() error {
	if closed, closeErr := h.closeState(); closed {
		if closeErr != nil {
			return closeErr
		}
		if cause := context.Cause(h.ctx); cause != nil {
			return cause
		}
		return ErrStreamClosed
	}
	if h.meta.AuthCheck == nil {
		return nil
	}
	if err := h.meta.AuthCheck(); err != nil {
		reason := "auth_revoked"
		var revTyped *AuthRevokedError
		if errors.As(err, &revTyped) && revTyped.Reason != "" {
			reason = revTyped.Reason
		}
		revErr := err
		if !errors.Is(err, ErrAuthRevoked) {
			revErr = fmt.Errorf("%w: %w", ErrAuthRevoked, err)
		}
		h.cancelWithCause(reason, revErr)
		return revErr
	}
	return nil
}

func (h *Handle) Cancel(reason string) {
	if reason == "" {
		reason = "closed"
	}
	h.cancelWithCause(reason, fmt.Errorf("%w: %s", ErrStreamClosed, reason))
}

func (h *Handle) cancelWithCause(reason string, cause error) {
	r := h.registry
	r.mu.Lock()
	already := h.closed
	if !already {
		h.closed = true
		h.closeReason = reason
		h.closeErr = cause
		r.broadcastLocked()
	}
	r.mu.Unlock()

	if !already {
		h.cancel(cause)
	}
}

func (h *Handle) Close() {
	r := h.registry
	r.mu.Lock()
	already := h.closed
	reclaimed := len(h.permits) > 0
	if !already {
		h.closed = true
		if h.closeReason == "" {
			h.closeReason = "closed"
		}
		if h.closeErr == nil {
			h.closeErr = ErrStreamClosed
		}
	}
	for p := range h.permits {
		if !p.released {
			p.released = true
			h.reservedItems--
			h.reservedBytes -= p.bytes
			r.globalReservedBytes -= p.bytes
		}
		delete(h.permits, p)
	}
	if h.reservedItems < 0 {
		h.reservedItems = 0
	}
	if h.reservedBytes < 0 {
		h.reservedBytes = 0
	}
	if r.globalReservedBytes < 0 {
		r.globalReservedBytes = 0
	}
	delete(r.handles, h.id)
	if !already || reclaimed {
		r.broadcastLocked()
	}
	r.mu.Unlock()

	if !already {
		h.cancel(ErrStreamClosed)
	}
}

func (h *Handle) Reserve(ctx context.Context, estimatedBytes int64) (*Permit, error) {
	if estimatedBytes < 1 {
		estimatedBytes = 1
	}
	if err := h.CheckAuth(); err != nil {
		return nil, err
	}

	r := h.registry
	if estimatedBytes > r.cfg.SessionMaxBytes {
		return nil, &OverloadError{
			RetryAfter: r.cfg.RetryAfter,
			Scope:      "session",
			Reason:     fmt.Sprintf("estimated payload %d exceeds session cap %d", estimatedBytes, r.cfg.SessionMaxBytes),
		}
	}
	if estimatedBytes > r.cfg.GlobalMaxBytes {
		return nil, &OverloadError{
			RetryAfter: r.cfg.RetryAfter,
			Scope:      "global",
			Reason:     fmt.Sprintf("estimated payload %d exceeds global cap %d", estimatedBytes, r.cfg.GlobalMaxBytes),
		}
	}

	var timer *time.Timer
	var timerCh <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	waited := false
	for {
		if waited {
			if err := h.CheckAuth(); err != nil {
				return nil, err
			}
		}

		r.mu.Lock()
		if r.sealed {
			reason := r.sealReason
			r.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrRegistrySealed, reason)
		}
		if h.closed {
			cause := h.closeErr
			reason := h.closeReason
			r.mu.Unlock()
			if cause != nil {
				return nil, cause
			}
			return nil, fmt.Errorf("%w: %s", ErrStreamClosed, reason)
		}

		scope, reason := r.checkCapacityLocked(h, estimatedBytes)
		if scope == "" {
			h.reservedItems++
			h.reservedBytes += estimatedBytes
			r.globalReservedBytes += estimatedBytes
			p := &Permit{handle: h, bytes: estimatedBytes}
			if h.permits == nil {
				h.permits = make(map[*Permit]struct{})
			}
			h.permits[p] = struct{}{}
			r.mu.Unlock()
			if waited {
				if err := h.CheckAuth(); err != nil {
					p.Release()
					return nil, err
				}
			}
			return p, nil
		}
		notifyCh := r.capNotify
		r.mu.Unlock()

		if timer == nil {
			timer = time.NewTimer(r.cfg.ReserveWait)
			timerCh = timer.C
		}

		select {
		case <-notifyCh:
			waited = true
			continue
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-h.ctx.Done():
			if err := context.Cause(h.ctx); err != nil {
				return nil, err
			}
			if err := h.CloseErr(); err != nil {
				return nil, err
			}
			return nil, ErrStreamClosed
		case <-timerCh:
			return nil, &OverloadError{
				RetryAfter: r.cfg.RetryAfter,
				Scope:      scope,
				Reason:     reason,
			}
		}
	}
}

func (r *Registry) checkCapacityLocked(h *Handle, estimatedBytes int64) (string, string) {
	if h.reservedItems+1 > r.cfg.SessionMaxItems {
		return "session", fmt.Sprintf("session item queue at cap (%d/%d)", h.reservedItems, r.cfg.SessionMaxItems)
	}
	if h.reservedBytes+estimatedBytes > r.cfg.SessionMaxBytes {
		return "session", fmt.Sprintf("session byte budget at cap (%d/%d)", h.reservedBytes, r.cfg.SessionMaxBytes)
	}
	if r.globalReservedBytes+estimatedBytes > r.cfg.GlobalMaxBytes {
		return "global", fmt.Sprintf("global stream byte budget at cap (%d/%d)", r.globalReservedBytes, r.cfg.GlobalMaxBytes)
	}
	return "", ""
}

type Permit struct {
	handle   *Handle
	bytes    int64
	released bool
}

func (p *Permit) TryAdjust(actualBytes int64) error {
	if p == nil || p.handle == nil {
		return ErrStreamClosed
	}
	if actualBytes < 1 {
		actualBytes = 1
	}
	r := p.handle.registry
	r.mu.Lock()
	if p.released || p.handle.closed || r.sealed {
		r.mu.Unlock()
		return ErrStreamClosed
	}
	delta := actualBytes - p.bytes
	if delta > 0 {
		if p.handle.reservedBytes+delta > r.cfg.SessionMaxBytes {
			capBytes := r.cfg.SessionMaxBytes
			retryAfter := r.cfg.RetryAfter
			r.mu.Unlock()
			return &OverloadError{
				RetryAfter: retryAfter,
				Scope:      "session",
				Reason:     fmt.Sprintf("reply payload %d exceeds session cap %d", actualBytes, capBytes),
			}
		}
		if r.globalReservedBytes+delta > r.cfg.GlobalMaxBytes {
			capBytes := r.cfg.GlobalMaxBytes
			retryAfter := r.cfg.RetryAfter
			r.mu.Unlock()
			return &OverloadError{
				RetryAfter: retryAfter,
				Scope:      "global",
				Reason:     fmt.Sprintf("reply payload %d exceeds global cap %d", actualBytes, capBytes),
			}
		}
	}
	p.bytes = actualBytes
	p.handle.reservedBytes += delta
	r.globalReservedBytes += delta
	if delta < 0 {
		r.broadcastLocked()
	}
	r.mu.Unlock()
	return nil
}

func (p *Permit) Release() {
	if p == nil || p.handle == nil {
		return
	}
	r := p.handle.registry
	r.mu.Lock()
	if p.released {
		r.mu.Unlock()
		return
	}
	p.released = true
	delete(p.handle.permits, p)
	p.handle.reservedItems--
	if p.handle.reservedItems < 0 {
		p.handle.reservedItems = 0
	}
	p.handle.reservedBytes -= p.bytes
	if p.handle.reservedBytes < 0 {
		p.handle.reservedBytes = 0
	}
	r.globalReservedBytes -= p.bytes
	if r.globalReservedBytes < 0 {
		r.globalReservedBytes = 0
	}
	r.broadcastLocked()
	r.mu.Unlock()
}
