package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type BackendID struct {
	Endpoint      string
	CredentialRef string
	Model         string
	Purpose       string
}

func (b BackendID) AccountKey() AccountKey {
	return AccountKey{Endpoint: b.Endpoint, CredentialRef: b.CredentialRef}
}

type State uint8

const (
	StateInitializing State = iota
	StateHealthy
	StateDegradedTransient
	StateThrottled
	StatePausedOperatorAction
)

func (s State) String() string {
	switch s {
	case StateInitializing:
		return "initializing"
	case StateHealthy:
		return "healthy"
	case StateDegradedTransient:
		return "degraded_transient"
	case StateThrottled:
		return "throttled"
	case StatePausedOperatorAction:
		return "paused_operator_action"
	default:
		return "unknown"
	}
}

type StateError struct {
	Name       string
	State      State
	StatusCode int
	Reason     string
	RetryAfter time.Duration
}

func (e *StateError) Error() string {
	name := e.Name
	if name == "" {
		name = "provider"
	}
	if e.RetryAfter > 0 {
		return fmt.Sprintf("provider %q state=%s retry_after=%s: %s", name, e.State, e.RetryAfter.Round(time.Millisecond), e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("provider %q state=%s: %s", name, e.State, e.Reason)
	}
	return fmt.Sprintf("provider %q state=%s", name, e.State)
}

type StateChangeEvent struct {
	Name       string
	Generation uint64
	From       State
	To         State
	StatusCode int
	Reason     string
	RetryAt    time.Time
}

type StatusSnapshot struct {
	Name            string
	Backend         BackendID
	Generation      uint64
	State           State
	StatusCode      int
	LastError       string
	LastStoreError  string
	RetryNotBefore  time.Time
	Consecutive400s int
}

type ItemDisposition uint8

const (
	DispositionOK ItemDisposition = iota
	DispositionTransient
	DispositionRateLimited
	DispositionPermanentContent
	DispositionDefer400
	DispositionOperatorAction
)

type ItemOutcome struct {
	Disposition    ItemDisposition
	ConfirmedItems []string
	Classification Classification
}

const (
	defaultInitialBackoff = time.Second
	defaultMaxBackoff     = 2 * time.Minute
	defaultCanaryTTL      = 60 * time.Second
)

type ManagerConfig struct {
	Name            string
	Backend         BackendID
	InitialState    State
	Clock           Clock
	Jitter          func(time.Duration) time.Duration
	Accounts        *AccountCoordinator
	StateStore      StateStore
	Probe           func(ctx context.Context) error
	Canary          func(ctx context.Context) error
	CanaryWithShape func(ctx context.Context, shape string) error
	OnStateChange   func(StateChangeEvent)
	Logger          *slog.Logger
	InitialBackoff  time.Duration
	MaxBackoff      time.Duration
	CanaryTTL       time.Duration
}

type AdmissionEpoch struct {
	ConfigGen    uint64
	StateEpoch   uint64
	HealthEpoch  uint64
	AccountEpoch uint64
}

type restriction struct {
	state   State
	code    int
	reason  string
	retryAt time.Time
}

type probeFlight struct {
	gate                  restriction
	done                  chan struct{}
	err                   error
	callers               int
	deferredPauseClear    bool
	deferredClearedEpoch  uint64
	deferredThrottleClear bool
}

type canaryFlight struct {
	done      chan struct{}
	callers   int
	outcome   ItemOutcome
	succeeded bool
}

type persistOp struct {
	seq     uint64
	backend BackendID
	delete  bool
	save    bool
	state   PersistedState
}

type shape400Pending struct {
	rawShape    string
	items       []string
	distinctIDs map[string]struct{}
}

type canaryScopeKey struct {
	configGen    uint64
	stateEpoch   uint64
	healthEpoch  uint64
	accountEpoch uint64
	purpose      string
	shape        string
}

type Manager struct {
	mu                  sync.Mutex
	persistMu           sync.Mutex
	persistedSeq        uint64
	persistSeq          uint64
	name                string
	backend             BackendID
	configGen           uint64
	generation          uint64
	healthEpoch         uint64
	activeWindowEpoch   uint64
	pausedAccountEpoch  uint64
	initialized         bool
	state               State
	statusCode          int
	lastError           string
	rateLimitReason     string
	lastStoreError      string
	retryNotBefore      time.Time
	rateLimitUntil      time.Time
	providerRetryUntil  time.Time
	providerRetryStatus int
	providerRetryReason string
	backoffStep         int
	pausedLogged        bool

	pending400ByShape map[canaryScopeKey]*shape400Pending
	canaryConfirmed   map[canaryScopeKey]time.Time

	clock          Clock
	jitter         func(time.Duration) time.Duration
	accounts       *AccountCoordinator
	unsubAccount   func()
	stateStore     StateStore
	probeFn        func(ctx context.Context) error
	canaryFn       func(ctx context.Context) error
	canaryShapeFn  func(ctx context.Context, shape string) error
	listeners      []func(StateChangeEvent)
	logger         *slog.Logger
	initialBackoff time.Duration
	maxBackoff     time.Duration
	canaryTTL      time.Duration

	genCtx     context.Context
	genCancel  context.CancelFunc
	stopCtx    context.Context
	stopCancel context.CancelFunc

	stateChanged   chan struct{}
	wakeCh         chan struct{}
	probeCallersCh chan struct{}
	loopCh         chan struct{}
	loopCycle      uint64

	inFlightProbe  *probeFlight
	inFlightCanary map[canaryScopeKey]*canaryFlight
	activeProbes   int
	idleWaiters    chan struct{}

	started    bool
	stopped    bool
	loopCancel context.CancelFunc
	loopWG     sync.WaitGroup
	probeWG    sync.WaitGroup
}

func NewManager(cfg ManagerConfig) *Manager {
	clk := cfg.Clock
	if clk == nil {
		clk = SystemClock()
	}
	jitter := cfg.Jitter
	if jitter == nil {
		jitter = defaultJitter
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	initBackoff := cfg.InitialBackoff
	if initBackoff <= 0 {
		initBackoff = defaultInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	canaryTTL := cfg.CanaryTTL
	if canaryTTL <= 0 {
		canaryTTL = defaultCanaryTTL
	}
	genCtx, genCancel := context.WithCancel(context.Background())
	stopCtx, stopCancel := context.WithCancel(context.Background())
	m := &Manager{
		name:              cfg.Name,
		backend:           cfg.Backend,
		configGen:         1,
		generation:        1,
		healthEpoch:       1,
		activeWindowEpoch: 1,
		initialized:       cfg.InitialState == StateHealthy,
		state:             cfg.InitialState,
		pending400ByShape: make(map[canaryScopeKey]*shape400Pending),
		canaryConfirmed:   make(map[canaryScopeKey]time.Time),
		clock:             clk,
		jitter:            jitter,
		accounts:          cfg.Accounts,
		stateStore:        cfg.StateStore,
		probeFn:           cfg.Probe,
		canaryFn:          cfg.Canary,
		canaryShapeFn:     cfg.CanaryWithShape,
		logger:            logger,
		initialBackoff:    initBackoff,
		maxBackoff:        maxBackoff,
		canaryTTL:         canaryTTL,
		genCtx:            genCtx,
		genCancel:         genCancel,
		stopCtx:           stopCtx,
		stopCancel:        stopCancel,
		stateChanged:      make(chan struct{}),
		wakeCh:            make(chan struct{}, 1),
		probeCallersCh:    make(chan struct{}),
		loopCh:            make(chan struct{}),
		inFlightCanary:    make(map[canaryScopeKey]*canaryFlight),
		idleWaiters:       make(chan struct{}),
	}
	if cfg.OnStateChange != nil {
		m.listeners = append(m.listeners, cfg.OnStateChange)
	}
	var initPause bool
	var initPauseCode int
	var initPauseReason string
	var initThrottle bool
	var initThrottleUntil time.Time
	if m.stateStore != nil {
		saved, ok, err := m.stateStore.Load(m.backend)
		if err != nil {
			m.lastStoreError = err.Error()
			m.logger.Error("failed to load persisted provider health state",
				"provider", m.name,
				"purpose", m.backend.Purpose,
				"model", m.backend.Model,
				"endpoint", RedactEndpoint(m.backend.Endpoint),
				"error", err,
			)
		} else if ok {
			now := m.clock.Now()
			savedRateLimit := saved.RateLimitUntil
			savedProviderRetry := saved.ProviderRetryUntil
			if savedRateLimit.IsZero() && savedProviderRetry.IsZero() && !saved.RetryNotBefore.IsZero() {
				if saved.State == StateDegradedTransient {
					savedProviderRetry = saved.RetryNotBefore
				} else {
					savedRateLimit = saved.RetryNotBefore
				}
			}
			deleteExpired := func() {
				if delErr := m.stateStore.Delete(m.backend); delErr != nil {
					m.lastStoreError = delErr.Error()
					m.logger.Error("failed to delete expired provider health state",
						"provider", m.name,
						"purpose", m.backend.Purpose,
						"model", m.backend.Model,
						"endpoint", RedactEndpoint(m.backend.Endpoint),
						"error", delErr,
					)
				}
			}
			hasRateLimit := savedRateLimit.After(now)
			hasProviderRetry := savedProviderRetry.After(now) &&
				(saved.State == StatePausedOperatorAction || saved.State == StateThrottled || saved.State == StateDegradedTransient)
			switch {
			case saved.State == StatePausedOperatorAction:
				m.state = StatePausedOperatorAction
				m.statusCode = saved.StatusCode
				m.lastError = saved.Reason
				if saved.StatusCode == http.StatusPaymentRequired {
					initPause = true
					initPauseCode = saved.StatusCode
					initPauseReason = saved.Reason
				}
			case saved.State == StateThrottled && hasRateLimit:
				m.state = StateThrottled
				m.statusCode = http.StatusTooManyRequests
				m.lastError = saved.Reason
			case saved.State == StateThrottled || saved.State == StateDegradedTransient:
				if hasProviderRetry {
					m.state = StateDegradedTransient
				} else {
					deleteExpired()
				}
			}
			if hasRateLimit && (saved.State == StatePausedOperatorAction || saved.State == StateThrottled) {
				m.rateLimitUntil = savedRateLimit
				m.retryNotBefore = savedRateLimit
				m.rateLimitReason = "HTTP 429 rate limited"
				if saved.State == StateThrottled {
					m.rateLimitReason = saved.Reason
				}
				initThrottle = true
				initThrottleUntil = savedRateLimit
			}
			if hasProviderRetry {
				m.providerRetryUntil = savedProviderRetry
				m.providerRetryStatus = saved.ProviderRetryStatus
				m.providerRetryReason = saved.ProviderRetryReason
				if m.providerRetryStatus == 0 && saved.State == StateDegradedTransient {
					m.providerRetryStatus = saved.StatusCode
					m.providerRetryReason = saved.Reason
				}
				if m.providerRetryStatus == 0 {
					m.providerRetryStatus = http.StatusServiceUnavailable
				}
				if m.providerRetryReason == "" {
					m.providerRetryReason = fmt.Sprintf("HTTP %d transient upstream error", m.providerRetryStatus)
				}
				if m.state == StateDegradedTransient {
					m.statusCode = m.providerRetryStatus
					m.lastError = m.providerRetryReason
				}
				if savedProviderRetry.After(m.retryNotBefore) {
					m.retryNotBefore = savedProviderRetry
				}
			}
			if saved.State == StatePausedOperatorAction || initThrottle || hasProviderRetry {
				m.generation = max(m.generation, saved.Generation)
				m.activeWindowEpoch = m.generation
			}
		}
	}
	if m.accounts != nil {
		key := m.backend.AccountKey()
		var notifyPause, notifyThrottle func()
		if key.Valid() {
			if initPause {
				var pauseEpoch uint64
				pauseEpoch, notifyPause = m.accounts.recordOperatorPause(key, initPauseCode, initPauseReason)
				m.pausedAccountEpoch = pauseEpoch
			}
			if initThrottle {
				_, notifyThrottle = m.accounts.recordThrottle(key, initThrottleUntil)
			}
		}
		m.unsubAccount = m.accounts.registerEvents(key, m.onAccountChange)
		if notifyPause != nil {
			notifyPause()
		}
		if notifyThrottle != nil {
			notifyThrottle()
		}
	}
	return m
}

func defaultJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return d + time.Duration(rand.Float64()*0.25*float64(d))
}

func (m *Manager) onAccountChange(ev AccountEvent) {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	now := m.clock.Now()
	m.healthEpoch++
	clear(m.pending400ByShape)
	clear(m.canaryConfirmed)

	var stateEv *StateChangeEvent
	var pOp *persistOp
	var listeners []func(StateChangeEvent)
	key := m.backend.AccountKey()
	matchesAccount := ev.AccountKey.Valid() && ev.AccountKey == key
	pauseCleared := matchesAccount && ev.Kind == AccountEventPauseCleared
	throttleCleared := matchesAccount && ev.ClearedThrottle

	if m.inFlightProbe != nil {
		if pauseCleared {
			m.inFlightProbe.deferredPauseClear = true
			if ev.ClearedEpoch > m.inFlightProbe.deferredClearedEpoch {
				m.inFlightProbe.deferredClearedEpoch = ev.ClearedEpoch
			}
		}
		if throttleCleared {
			m.inFlightProbe.deferredThrottleClear = true
		}
		m.signalStateLocked()
		m.wakeLocked()
	} else {
		var applied bool
		stateEv, pOp, applied = m.applyAccountClearLocked(now, pauseCleared, ev.ClearedEpoch, throttleCleared)
		if applied {
			listeners = m.copyListenersLocked()
		} else {
			m.signalStateLocked()
			m.wakeLocked()
		}
	}
	m.mu.Unlock()

	m.applyPersistOp(pOp)
	if stateEv != nil {
		dispatchStateEvent(listeners, *stateEv)
	}
}

func (m *Manager) transitionInitializingAfterAccountClearLocked(reason string) (*StateChangeEvent, *persistOp) {
	from := m.state
	m.generation++
	m.activeWindowEpoch = m.generation
	m.state = StateInitializing
	m.statusCode = 0
	m.lastError = ""
	m.retryNotBefore = time.Time{}
	m.rateLimitUntil = time.Time{}
	m.providerRetryUntil = time.Time{}
	m.providerRetryStatus = 0
	m.providerRetryReason = ""
	m.rateLimitReason = ""
	m.backoffStep = 0
	m.pausedLogged = false
	m.pausedAccountEpoch = 0
	m.signalStateLocked()
	m.wakeLocked()
	pOp := m.nextPersistOpLocked(persistOp{backend: m.backend, delete: true})
	return &StateChangeEvent{
		Name:       m.name,
		Generation: m.generation,
		From:       from,
		To:         StateInitializing,
		Reason:     reason,
	}, pOp
}

func (m *Manager) accountClearAppliesLocked(now time.Time, pauseCleared bool, clearedEpoch uint64, throttleCleared bool) bool {
	key := m.backend.AccountKey()
	accountPaused, pauseEpoch := m.accounts.PauseEpoch(key)
	switch m.state {
	case StatePausedOperatorAction:
		return pauseCleared && m.statusCode == http.StatusPaymentRequired &&
			m.pausedAccountEpoch > 0 && m.pausedAccountEpoch <= clearedEpoch &&
			(!accountPaused || pauseEpoch <= clearedEpoch)
	case StateThrottled:
		return throttleCleared && !accountPaused && !m.rateLimitUntil.After(now) &&
			m.accounts.ThrottleRemaining(key, now) == 0
	}
	return false
}

func (m *Manager) applyAccountClearLocked(now time.Time, pauseCleared bool, clearedEpoch uint64, throttleCleared bool) (*StateChangeEvent, *persistOp, bool) {
	if !m.accountClearAppliesLocked(now, pauseCleared, clearedEpoch, throttleCleared) {
		return nil, nil, false
	}
	if m.state == StatePausedOperatorAction {
		key := m.backend.AccountKey()
		if accRetry := m.accounts.ThrottleRemaining(key, now); accRetry > 0 {
			if candidate := now.Add(accRetry); candidate.After(m.rateLimitUntil) {
				m.rateLimitUntil = candidate
				if m.rateLimitReason == "" {
					m.rateLimitReason = "account rate limited"
				}
			}
		}
		if m.rateLimitUntil.After(now) {
			ev, pOp := m.transitionThrottledAfterPauseClearLocked(now)
			return ev, pOp, true
		}
		if m.providerRetryUntil.After(now) {
			ev, pOp := m.transitionRecoveredLocked(now)
			return ev, pOp, true
		}
		if m.initialized || m.probeFn == nil {
			ev, pOp := m.transitionHealthyLocked()
			return ev, pOp, true
		}
		ev, pOp := m.transitionInitializingAfterAccountClearLocked("shared account pause cleared")
		return ev, pOp, true
	}
	if m.state == StateThrottled {
		if m.providerRetryUntil.After(now) {
			ev, pOp := m.transitionRecoveredLocked(now)
			return ev, pOp, true
		}
		if !m.retryNotBefore.After(now) {
			if m.initialized || m.probeFn == nil {
				ev, pOp := m.transitionHealthyLocked()
				return ev, pOp, true
			}
			ev, pOp := m.transitionInitializingAfterAccountClearLocked("shared account throttle cleared")
			return ev, pOp, true
		}
	}
	return nil, nil, false
}

func (m *Manager) applyPersistOp(op *persistOp) {
	if op == nil || m.stateStore == nil {
		return
	}
	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	if op.seq > 0 && op.seq <= m.persistedSeq {
		return
	}
	if op.seq > 0 {
		m.mu.Lock()
		latest := m.persistSeq
		m.mu.Unlock()
		if op.seq < latest {
			return
		}
	}
	var err error
	opName := ""
	if op.delete {
		opName = "delete"
		err = m.stateStore.Delete(op.backend)
	} else if op.save {
		opName = "save"
		err = m.stateStore.Save(op.backend, op.state)
	}
	if op.seq > m.persistedSeq {
		m.persistedSeq = op.seq
	}
	if err != nil {
		m.mu.Lock()
		m.lastStoreError = err.Error()
		m.mu.Unlock()
		m.logger.Error("failed to persist provider health state",
			"provider", m.name,
			"purpose", op.backend.Purpose,
			"model", op.backend.Model,
			"endpoint", RedactEndpoint(op.backend.Endpoint),
			"op", opName,
			"error", err,
		)
		return
	}
	if opName != "" {
		m.mu.Lock()
		m.lastStoreError = ""
		m.mu.Unlock()
	}
}

func (m *Manager) nextPersistOpLocked(op persistOp) *persistOp {
	m.persistSeq++
	op.seq = m.persistSeq
	return &op
}

func (m *Manager) currentAdmissionEpochLocked() AdmissionEpoch {
	return AdmissionEpoch{
		ConfigGen:    m.configGen,
		StateEpoch:   m.generation,
		HealthEpoch:  m.healthEpoch,
		AccountEpoch: m.accounts.Epoch(m.backend.AccountKey()),
	}
}

func (m *Manager) AdmissionEpoch() AdmissionEpoch {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.currentAdmissionEpochLocked()
}

func canaryKeyForEpoch(epoch AdmissionEpoch, purpose, shape string) canaryScopeKey {
	return canaryScopeKey{
		configGen:    epoch.ConfigGen,
		stateEpoch:   epoch.StateEpoch,
		healthEpoch:  epoch.HealthEpoch,
		accountEpoch: epoch.AccountEpoch,
		purpose:      purpose,
		shape:        shape,
	}
}

func (m *Manager) canaryKeyLocked(epoch AdmissionEpoch, shape string) canaryScopeKey {
	return canaryKeyForEpoch(epoch, m.backend.Purpose, shape)
}

func (m *Manager) matchesCurrentAdmissionEpochLocked(epoch AdmissionEpoch) bool {
	return epoch.ConfigGen == m.configGen &&
		epoch.StateEpoch == m.generation &&
		epoch.HealthEpoch == m.healthEpoch &&
		epoch.AccountEpoch == m.accounts.Epoch(m.backend.AccountKey())
}

func (m *Manager) isCanaryScopeHealthyLocked(epoch AdmissionEpoch, ck canaryScopeKey, now time.Time) bool {
	if m.stopped {
		return false
	}
	if !m.matchesCurrentAdmissionEpochLocked(epoch) {
		return false
	}
	if ck.configGen != epoch.ConfigGen ||
		ck.stateEpoch != epoch.StateEpoch ||
		ck.healthEpoch != epoch.HealthEpoch ||
		ck.accountEpoch != epoch.AccountEpoch {
		return false
	}
	return m.effectiveStateLocked(now) == StateHealthy
}

func (m *Manager) staleOrNonHealthyOutcomeLocked(now time.Time, fallback Classification) ItemOutcome {
	if m.effectiveStateLocked(now) != StateHealthy {
		return m.nonHealthyOutcomeLocked(now, fallback)
	}
	return ItemOutcome{
		Disposition: DispositionTransient,
		Classification: Classification{
			Class:  ErrorClassTransient,
			Reason: "stale admission epoch",
		},
	}
}

func (m *Manager) effectiveProviderDeadlineLocked(now time.Time) time.Time {
	var deadline time.Time
	if m.rateLimitUntil.After(now) {
		deadline = m.rateLimitUntil
	}
	if m.providerRetryUntil.After(now) && m.providerRetryUntil.After(deadline) {
		deadline = m.providerRetryUntil
	}
	if accRetry := m.accounts.ThrottleRemaining(m.backend.AccountKey(), now); accRetry > 0 {
		if candidate := now.Add(accRetry); candidate.After(deadline) {
			deadline = candidate
		}
	}
	return deadline
}

func (m *Manager) nonHealthyOutcomeLocked(now time.Time, fallback Classification) ItemOutcome {
	r := m.effectiveRestrictionLocked(now)
	switch r.state {
	case StatePausedOperatorAction:
		cls := Classification{
			Class:      ErrorClassOperatorAction,
			StatusCode: r.code,
			Reason:     r.reason,
		}
		return ItemOutcome{Disposition: DispositionOperatorAction, Classification: cls}
	case StateThrottled:
		wait := max(0, r.retryAt.Sub(now))
		reason := m.rateLimitReason
		if reason == "" {
			reason = m.lastError
		}
		if reason == "" {
			reason = "account rate limited"
		}
		return ItemOutcome{
			Disposition: DispositionRateLimited,
			Classification: Classification{
				Class:         ErrorClassRateLimited,
				StatusCode:    http.StatusTooManyRequests,
				RetryAfter:    wait,
				HasRetryAfter: wait > 0,
				Reason:        reason,
			},
		}
	default:
		cls := fallback
		if r.state == StateDegradedTransient {
			wait := max(0, r.retryAt.Sub(now))
			cls = Classification{
				Class:         ErrorClassTransient,
				StatusCode:    r.code,
				RetryAfter:    wait,
				HasRetryAfter: wait > 0,
				Reason:        r.reason,
			}
		}
		return ItemOutcome{Disposition: DispositionTransient, Classification: cls}
	}
}

func (m *Manager) acceptsFailureEpochLocked(epoch AdmissionEpoch) bool {
	return epoch.ConfigGen == m.configGen &&
		epoch.StateEpoch >= m.activeWindowEpoch &&
		epoch.StateEpoch <= m.generation
}

func (m *Manager) acceptsFailureGenLocked(gen uint64) bool {
	return gen >= m.activeWindowEpoch && gen <= m.generation
}

func distinctItemID(itemKey string) string {
	if idx := strings.IndexByte(itemKey, ':'); idx > 0 {
		return itemKey[:idx]
	}
	return itemKey
}

func (m *Manager) AccountEpoch() uint64 {
	m.mu.Lock()
	ac := m.accounts
	key := m.backend.AccountKey()
	m.mu.Unlock()
	return ac.Epoch(key)
}

func (m *Manager) saveStateLocked(now time.Time) *persistOp {
	state := PersistedState{
		State:      m.state,
		StatusCode: m.statusCode,
		Reason:     m.lastError,
		Generation: m.generation,
		UpdatedAt:  now.UTC(),
	}
	if m.rateLimitUntil.After(now) {
		state.RateLimitUntil = m.rateLimitUntil.UTC()
		state.RetryNotBefore = state.RateLimitUntil
	}
	if m.providerRetryUntil.After(now) {
		state.ProviderRetryUntil = m.providerRetryUntil.UTC()
		state.ProviderRetryStatus = m.providerRetryStatus
		state.ProviderRetryReason = m.providerRetryReason
		if state.ProviderRetryUntil.After(state.RetryNotBefore) {
			state.RetryNotBefore = state.ProviderRetryUntil
		}
	}
	return m.nextPersistOpLocked(persistOp{backend: m.backend, save: true, state: state})
}

func (m *Manager) ShouldSkipStartupProbe() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()
	st := m.effectiveStateLocked(now)
	return st == StatePausedOperatorAction || st == StateThrottled || m.providerRetryUntil.After(now)
}

func (m *Manager) AddStateListener(fn func(StateChangeEvent)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	m.listeners = append(m.listeners, fn)
	m.mu.Unlock()
}

func (m *Manager) SetAccountCoordinator(ac *AccountCoordinator) {
	if ac == nil {
		return
	}
	m.mu.Lock()
	if m.stopped || m.accounts == ac {
		m.mu.Unlock()
		return
	}
	oldUnsub := m.unsubAccount
	m.accounts = ac
	m.healthEpoch++
	clear(m.pending400ByShape)
	clear(m.canaryConfirmed)
	key := m.backend.AccountKey()
	now := m.clock.Now()
	var notifyPause, notifyThrottle func()
	if key.Valid() {
		if m.state == StatePausedOperatorAction && m.statusCode == http.StatusPaymentRequired {
			var pauseEpoch uint64
			pauseEpoch, notifyPause = ac.recordOperatorPause(key, m.statusCode, m.lastError)
			m.pausedAccountEpoch = pauseEpoch
		}
		if m.rateLimitUntil.After(now) {
			_, notifyThrottle = ac.recordThrottle(key, m.rateLimitUntil)
		}
	}
	m.unsubAccount = nil
	m.mu.Unlock()

	if oldUnsub != nil {
		oldUnsub()
	}
	unsub := ac.registerEvents(key, m.onAccountChange)
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		unsub()
		return
	}
	m.unsubAccount = unsub
	m.signalStateLocked()
	m.wakeLocked()
	m.mu.Unlock()

	if notifyPause != nil {
		notifyPause()
	}
	if notifyThrottle != nil {
		notifyThrottle()
	}
}

func (m *Manager) Name() string {
	return m.name
}

func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.effectiveStateLocked(m.clock.Now())
}

func (m *Manager) Generation() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.generation
}

func (m *Manager) ConfigGeneration() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configGen
}

func (m *Manager) Status() StatusSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.effectiveRestrictionLocked(m.clock.Now())
	maxConsec := 0
	for _, p := range m.pending400ByShape {
		if n := len(p.distinctIDs); n > maxConsec {
			maxConsec = n
		}
	}
	return StatusSnapshot{
		Name:            m.name,
		Backend:         m.backend,
		Generation:      m.generation,
		State:           r.state,
		StatusCode:      r.code,
		LastError:       r.reason,
		LastStoreError:  m.lastStoreError,
		RetryNotBefore:  r.retryAt,
		Consecutive400s: maxConsec,
	}
}

func (m *Manager) effectiveStateLocked(now time.Time) State {
	return m.effectiveRestrictionLocked(now).state
}

func (m *Manager) effectiveRestrictionLocked(now time.Time) restriction {
	r := restriction{state: m.state, code: m.statusCode, reason: m.lastError, retryAt: m.retryNotBefore}
	paused, code, reason, retryAfter := m.accounts.Check(m.backend.AccountKey(), now)
	if retryAfter > 0 && now.Add(retryAfter).After(r.retryAt) {
		r.retryAt = now.Add(retryAfter)
	}
	if m.rateLimitUntil.After(now) && m.rateLimitUntil.After(r.retryAt) {
		r.retryAt = m.rateLimitUntil
	}
	if m.providerRetryUntil.After(now) && m.providerRetryUntil.After(r.retryAt) {
		r.retryAt = m.providerRetryUntil
	}
	if paused {
		r.state, r.code, r.reason = StatePausedOperatorAction, code, reason
	} else if r.state != StatePausedOperatorAction && m.inFlightProbe != nil && m.inFlightProbe.gate.state == StatePausedOperatorAction {
		gate := m.inFlightProbe.gate
		r.state, r.code, r.reason = gate.state, gate.code, gate.reason
	}
	if r.state == StatePausedOperatorAction {
		if !r.retryAt.After(now) {
			r.retryAt = time.Time{}
		}
		return r
	}
	switch {
	case retryAfter > 0:
		r.state, r.code, r.reason = StateThrottled, http.StatusTooManyRequests, reason
	case m.rateLimitUntil.After(now):
		r.state, r.code, r.reason = StateThrottled, http.StatusTooManyRequests, m.rateLimitReason
		if r.reason == "" {
			r.reason = "HTTP 429 rate limited"
		}
	case m.state == StateThrottled && m.providerRetryUntil.After(now):
		r.state, r.code, r.reason = StateDegradedTransient, m.providerRetryStatus, m.providerRetryReason
		if r.code == 0 {
			r.code = http.StatusServiceUnavailable
		}
		if r.reason == "" {
			r.reason = fmt.Sprintf("HTTP %d transient upstream error", r.code)
		}
	case m.state == StateHealthy && m.inFlightProbe != nil && m.inFlightProbe.gate.state == StateThrottled:
		r = m.inFlightProbe.gate
	}
	return r
}

func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	if m.started || m.stopped {
		m.mu.Unlock()
		return
	}
	m.started = true
	loopCtx, cancel := context.WithCancel(ctx)
	m.loopCancel = cancel
	m.loopWG.Add(1)
	m.mu.Unlock()
	go m.superviseLoop(loopCtx)
}

func (m *Manager) Stop() {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	cancel := m.loopCancel
	genCancel := m.genCancel
	stopCancel := m.stopCancel
	unsub := m.unsubAccount
	m.unsubAccount = nil
	m.signalStateLocked()
	m.signalLoopLocked()
	m.mu.Unlock()

	if unsub != nil {
		unsub()
	}
	if stopCancel != nil {
		stopCancel()
	}
	if genCancel != nil {
		genCancel()
	}
	if cancel != nil {
		cancel()
	}
	m.loopWG.Wait()
	m.probeWG.Wait()
}

func (m *Manager) WaitIdle(ctx context.Context) error {
	for {
		m.mu.Lock()
		if m.activeProbes == 0 {
			m.mu.Unlock()
			return nil
		}
		waitCh := m.idleWaiters
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCh:
		}
	}
}

func (m *Manager) WaitForInFlightProbeCallers(ctx context.Context, want int) error {
	for {
		m.mu.Lock()
		got := 0
		if m.inFlightProbe != nil {
			got = m.inFlightProbe.callers
		}
		ch := m.probeCallersCh
		m.mu.Unlock()
		if got >= want {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (m *Manager) SupervisorCycle() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loopCycle
}

func (m *Manager) WaitSupervisorCycle(ctx context.Context, target uint64) error {
	for {
		m.mu.Lock()
		if m.loopCycle >= target || m.stopped {
			m.mu.Unlock()
			return nil
		}
		ch := m.loopCh
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (m *Manager) Admit(ctx context.Context) (AdmissionEpoch, context.Context, context.CancelFunc, error) {
	m.mu.Lock()
	now := m.clock.Now()
	if m.stopped {
		m.mu.Unlock()
		return AdmissionEpoch{}, nil, nil, &StateError{Name: m.name, State: StatePausedOperatorAction, Reason: "manager stopped"}
	}
	r := m.effectiveRestrictionLocked(now)
	if r.state != StateHealthy {
		var wait time.Duration
		if r.state == StateThrottled || r.state == StateDegradedTransient {
			wait = max(0, r.retryAt.Sub(now))
		}
		m.mu.Unlock()
		return AdmissionEpoch{}, nil, nil, &StateError{
			Name:       m.name,
			State:      r.state,
			StatusCode: r.code,
			Reason:     r.reason,
			RetryAfter: wait,
		}
	}
	epoch := m.currentAdmissionEpochLocked()
	genCtx := m.genCtx
	m.mu.Unlock()
	runCtx, cancel := mergeCancel(ctx, genCtx)
	return epoch, runCtx, cancel, nil
}

func (m *Manager) WaitUntilReady(ctx context.Context) error {
	for {
		m.mu.Lock()
		if m.stopped {
			m.mu.Unlock()
			return context.Canceled
		}
		now := m.clock.Now()
		r := m.effectiveRestrictionLocked(now)
		if r.state == StateHealthy {
			m.mu.Unlock()
			return nil
		}
		var timerC <-chan time.Time
		var timer Timer
		if r.state == StateThrottled && r.retryAt.After(now) {
			timer = m.clock.NewTimer(r.retryAt.Sub(now))
			timerC = timer.C()
		}
		waitCh := m.stateChanged
		m.mu.Unlock()

		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return ctx.Err()
		case <-waitCh:
			if timer != nil {
				timer.Stop()
			}
		case <-timerC:
		}
	}
}

func (m *Manager) RecordProbeOutcome(gen uint64, err error) State {
	return m.RecordProbeOutcomeAtEpoch(gen, m.AccountEpoch(), err)
}

func (m *Manager) RecordProbeOutcomeAtEpoch(gen uint64, accEpoch uint64, err error) State {
	m.mu.Lock()
	if m.stopped || gen != m.generation {
		st := m.effectiveStateLocked(m.clock.Now())
		m.mu.Unlock()
		return st
	}
	now := m.clock.Now()
	var ev *StateChangeEvent
	var accountNotify func()
	var pOp *persistOp
	if err == nil {
		key := m.backend.AccountKey()
		var res accountRecoveryResult
		if m.accounts != nil && key.Valid() {
			res, accountNotify = m.accounts.clearPauseUpToEpochAt(key, accEpoch, now)
		}
		ev, pOp = m.reconcileSuccessfulProbeLocked(now, res)
	} else {
		cls := ClassifyProbeError(err)
		ev, accountNotify, pOp = m.applyClassificationLocked(cls)
	}
	st := m.effectiveStateLocked(now)
	listeners := m.copyListenersLocked()
	m.mu.Unlock()

	m.applyPersistOp(pOp)
	if accountNotify != nil {
		accountNotify()
	}
	if ev != nil {
		dispatchStateEvent(listeners, *ev)
	}
	return st
}

func (m *Manager) RecordSuccess(epoch AdmissionEpoch) []string {
	m.mu.Lock()
	now := m.clock.Now()
	if m.stopped || !m.matchesCurrentAdmissionEpochLocked(epoch) ||
		m.state == StatePausedOperatorAction || m.state == StateThrottled ||
		m.rateLimitUntil.After(now) || m.providerRetryUntil.After(now) ||
		m.effectiveStateLocked(now) == StatePausedOperatorAction ||
		m.effectiveStateLocked(now) == StateThrottled {
		m.mu.Unlock()
		return nil
	}
	var ev *StateChangeEvent
	var pOp *persistOp
	if m.state != StateHealthy {
		ev, pOp = m.transitionHealthyLocked()
	}
	listeners := m.copyListenersLocked()
	m.mu.Unlock()

	m.applyPersistOp(pOp)
	if ev != nil {
		dispatchStateEvent(listeners, *ev)
	}
	return nil
}

func (m *Manager) ObserveItemError(ctx context.Context, epoch AdmissionEpoch, itemKey string, err error) ItemOutcome {
	return m.ObserveItemErrorForShape(ctx, epoch, itemKey, "", err)
}

func (m *Manager) ObserveItemErrorForShape(ctx context.Context, epoch AdmissionEpoch, itemKey, shape string, err error) ItemOutcome {
	cls := ClassifyError(err)
	if cls.Class == ErrorClassNone {
		return ItemOutcome{Disposition: DispositionTransient, Classification: cls}
	}

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return ItemOutcome{Disposition: DispositionTransient, Classification: cls}
	}

	switch cls.Class {
	case ErrorClassOperatorAction:
		if !m.acceptsFailureEpochLocked(epoch) {
			disp := DispositionTransient
			if m.effectiveStateLocked(m.clock.Now()) == StatePausedOperatorAction {
				disp = DispositionOperatorAction
			}
			m.mu.Unlock()
			return ItemOutcome{Disposition: disp, Classification: cls}
		}
		clear(m.pending400ByShape)
		clear(m.canaryConfirmed)
		ev, accountNotify, pOp := m.applyClassificationLocked(cls)
		listeners := m.copyListenersLocked()
		m.mu.Unlock()
		m.applyPersistOp(pOp)
		if accountNotify != nil {
			accountNotify()
		}
		if ev != nil {
			dispatchStateEvent(listeners, *ev)
		}
		return ItemOutcome{Disposition: DispositionOperatorAction, Classification: cls}

	case ErrorClassRateLimited:
		if !m.acceptsFailureEpochLocked(epoch) {
			disp := DispositionTransient
			if m.effectiveStateLocked(m.clock.Now()) == StatePausedOperatorAction {
				disp = DispositionOperatorAction
			}
			m.mu.Unlock()
			return ItemOutcome{Disposition: disp, Classification: cls}
		}
		clear(m.pending400ByShape)
		clear(m.canaryConfirmed)
		ev, accountNotify, pOp := m.applyClassificationLocked(cls)
		out := m.outcomeForAppliedClassificationLocked(m.clock.Now(), cls)
		listeners := m.copyListenersLocked()
		m.mu.Unlock()
		m.applyPersistOp(pOp)
		if accountNotify != nil {
			accountNotify()
		}
		if ev != nil {
			dispatchStateEvent(listeners, *ev)
		}
		return out

	case ErrorClassTransient:
		if !m.acceptsFailureEpochLocked(epoch) {
			disp := DispositionTransient
			if m.effectiveStateLocked(m.clock.Now()) == StatePausedOperatorAction {
				disp = DispositionOperatorAction
			}
			m.mu.Unlock()
			return ItemOutcome{Disposition: disp, Classification: cls}
		}
		clear(m.pending400ByShape)
		clear(m.canaryConfirmed)
		ev, accountNotify, pOp := m.applyClassificationLocked(cls)
		out := m.outcomeForAppliedClassificationLocked(m.clock.Now(), cls)
		listeners := m.copyListenersLocked()
		m.mu.Unlock()
		m.applyPersistOp(pOp)
		if accountNotify != nil {
			accountNotify()
		}
		if ev != nil {
			dispatchStateEvent(listeners, *ev)
		}
		return out

	case ErrorClassPermanentContent:
		now := m.clock.Now()
		if !m.matchesCurrentAdmissionEpochLocked(epoch) || m.effectiveStateLocked(now) != StateHealthy {
			out := m.staleOrNonHealthyOutcomeLocked(now, cls)
			m.mu.Unlock()
			return out
		}
		if cls.StatusCode != http.StatusBadRequest {
			m.mu.Unlock()
			return ItemOutcome{
				Disposition:    DispositionPermanentContent,
				ConfirmedItems: []string{itemKey},
				Classification: cls,
			}
		}
		ck := m.canaryKeyLocked(epoch, shape)
		if until, ok := m.canaryConfirmed[ck]; ok && now.Before(until) {
			m.mu.Unlock()
			return ItemOutcome{
				Disposition:    DispositionPermanentContent,
				ConfirmedItems: []string{itemKey},
				Classification: cls,
			}
		}
		pending := m.pending400ByShape[ck]
		if pending == nil {
			pending = &shape400Pending{
				rawShape:    shape,
				distinctIDs: make(map[string]struct{}),
			}
			m.pending400ByShape[ck] = pending
		}
		if itemKey != "" && !slices.Contains(pending.items, itemKey) {
			pending.items = append(pending.items, itemKey)
		}
		if did := distinctItemID(itemKey); did != "" {
			pending.distinctIDs[did] = struct{}{}
		}
		if len(pending.distinctIDs) < 2 {
			m.mu.Unlock()
			return ItemOutcome{Disposition: DispositionDefer400, Classification: cls}
		}
		m.mu.Unlock()
		return m.disambiguate400WithCanary(ctx, epoch, ck, shape, itemKey, cls)
	}

	m.mu.Unlock()
	return ItemOutcome{Disposition: DispositionTransient, Classification: cls}
}

func (m *Manager) FlushPending400(ctx context.Context, epoch AdmissionEpoch) ItemOutcome {
	defaultCls := Classification{
		Class:      ErrorClassPermanentContent,
		StatusCode: http.StatusBadRequest,
		Reason:     "HTTP 400 rejected request content",
	}
	m.mu.Lock()
	now := m.clock.Now()
	if m.stopped {
		m.mu.Unlock()
		return ItemOutcome{Disposition: DispositionOK}
	}
	if !m.matchesCurrentAdmissionEpochLocked(epoch) {
		out := m.staleOrNonHealthyOutcomeLocked(now, defaultCls)
		m.mu.Unlock()
		return out
	}
	if m.effectiveStateLocked(now) != StateHealthy {
		out := m.nonHealthyOutcomeLocked(now, defaultCls)
		clear(m.pending400ByShape)
		m.mu.Unlock()
		return out
	}
	if len(m.pending400ByShape) == 0 {
		m.mu.Unlock()
		return ItemOutcome{Disposition: DispositionOK}
	}
	type shapeEntry struct {
		ck       canaryScopeKey
		rawShape string
	}
	entries := make([]shapeEntry, 0, len(m.pending400ByShape))
	for ck, pending := range m.pending400ByShape {
		if m.isCanaryScopeHealthyLocked(epoch, ck, now) && len(pending.items) > 0 {
			entries = append(entries, shapeEntry{ck: ck, rawShape: pending.rawShape})
		}
	}
	m.mu.Unlock()

	if len(entries) == 0 {
		return ItemOutcome{Disposition: DispositionOK}
	}
	slices.SortFunc(entries, func(a, b shapeEntry) int {
		if c := strings.Compare(a.ck.purpose, b.ck.purpose); c != 0 {
			return c
		}
		return strings.Compare(a.ck.shape, b.ck.shape)
	})

	var allConfirmed []string
	for _, entry := range entries {
		out := m.disambiguate400WithCanary(ctx, epoch, entry.ck, entry.rawShape, "", defaultCls)
		if out.Disposition == DispositionPermanentContent {
			allConfirmed = append(allConfirmed, out.ConfirmedItems...)
			continue
		}
		return ItemOutcome{
			Disposition:    out.Disposition,
			ConfirmedItems: allConfirmed,
			Classification: out.Classification,
		}
	}
	if len(allConfirmed) == 0 {
		return ItemOutcome{Disposition: DispositionOK}
	}
	return ItemOutcome{
		Disposition:    DispositionPermanentContent,
		ConfirmedItems: allConfirmed,
		Classification: defaultCls,
	}
}

func (m *Manager) disambiguate400WithCanary(ctx context.Context, epoch AdmissionEpoch, ck canaryScopeKey, rawShape, triggerItem string, origCls Classification) ItemOutcome {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return ItemOutcome{
			Disposition:    DispositionTransient,
			Classification: Classification{Class: ErrorClassTransient, Reason: "manager stopped"},
		}
	}
	if flight, ok := m.inFlightCanary[ck]; ok {
		flight.callers++
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return ItemOutcome{Disposition: DispositionTransient, Classification: ClassifyError(ctx.Err())}
		case <-flight.done:
			if flight.succeeded {
				var confirmed []string
				if triggerItem != "" {
					confirmed = []string{triggerItem}
				}
				return ItemOutcome{
					Disposition:    DispositionPermanentContent,
					ConfirmedItems: confirmed,
					Classification: origCls,
				}
			}
			return flight.outcome
		}
	}
	now := m.clock.Now()
	if !m.isCanaryScopeHealthyLocked(epoch, ck, now) {
		out := m.staleOrNonHealthyOutcomeLocked(now, origCls)
		m.mu.Unlock()
		return out
	}
	if m.pending400ByShape[ck] == nil {
		if until, ok := m.canaryConfirmed[ck]; ok && now.Before(until) {
			m.mu.Unlock()
			var confirmed []string
			if triggerItem != "" {
				confirmed = []string{triggerItem}
			}
			return ItemOutcome{
				Disposition:    DispositionPermanentContent,
				ConfirmedItems: confirmed,
				Classification: origCls,
			}
		}
		out := m.staleOrNonHealthyOutcomeLocked(now, origCls)
		m.mu.Unlock()
		return out
	}
	canaryShapeFn := m.canaryShapeFn
	canaryFn := m.canaryFn
	probeFn := m.probeFn
	stopCtx := m.stopCtx
	flight := &canaryFlight{done: make(chan struct{}), callers: 1}
	m.inFlightCanary[ck] = flight
	m.activeProbes++
	m.probeWG.Add(1)
	m.mu.Unlock()

	defer m.probeWG.Done()

	var canaryErr error
	if canaryShapeFn != nil || canaryFn != nil || probeFn != nil {
		canaryCtx, cancel := mergeCancel(ctx, stopCtx)
		switch {
		case canaryShapeFn != nil:
			canaryErr = canaryShapeFn(canaryCtx, rawShape)
		case canaryFn != nil:
			canaryErr = canaryFn(canaryCtx)
		default:
			canaryErr = probeFn(canaryCtx)
		}
		cancel()
	}

	m.mu.Lock()
	doneNow := m.clock.Now()
	var leaderOut ItemOutcome
	var ev *StateChangeEvent
	var accountNotify func()
	var pOp *persistOp
	var listeners []func(StateChangeEvent)

	if canaryErr == nil {
		pending, hasPending := m.pending400ByShape[ck]
		confirmedUntil, hasConfirmed := m.canaryConfirmed[ck]
		scopeConfirmed := hasPending || (hasConfirmed && doneNow.Before(confirmedUntil))
		if !m.isCanaryScopeHealthyLocked(epoch, ck, doneNow) || !scopeConfirmed {
			out := m.staleOrNonHealthyOutcomeLocked(doneNow, origCls)
			flight.outcome = out
			leaderOut = out
		} else {
			delete(m.pending400ByShape, ck)
			m.canaryConfirmed[ck] = doneNow.Add(m.canaryTTL)
			var confirmed []string
			if pending != nil {
				confirmed = append(confirmed, pending.items...)
			}
			if triggerItem != "" && !slices.Contains(confirmed, triggerItem) {
				confirmed = append(confirmed, triggerItem)
			}
			flight.succeeded = true
			leaderOut = ItemOutcome{
				Disposition:    DispositionPermanentContent,
				ConfirmedItems: confirmed,
				Classification: origCls,
			}
		}
	} else if m.stopped || !m.acceptsFailureEpochLocked(epoch) {
		out := ItemOutcome{Disposition: DispositionTransient, Classification: origCls}
		flight.outcome = out
		leaderOut = out
	} else {
		cls := ClassifyProbeError(canaryErr)
		if cls.Class == ErrorClassNone {
			out := ItemOutcome{Disposition: DispositionTransient, Classification: cls}
			flight.outcome = out
			leaderOut = out
		} else {
			clear(m.pending400ByShape)
			clear(m.canaryConfirmed)
			ev, accountNotify, pOp = m.applyClassificationLocked(cls)
			out := m.outcomeForAppliedClassificationLocked(doneNow, cls)
			flight.outcome = out
			leaderOut = out
			listeners = m.copyListenersLocked()
		}
	}

	stopped := m.stopped
	if m.inFlightCanary[ck] == flight {
		delete(m.inFlightCanary, ck)
	}
	m.activeProbes--
	if m.activeProbes == 0 {
		close(m.idleWaiters)
		m.idleWaiters = make(chan struct{})
	}
	close(flight.done)
	m.mu.Unlock()

	if !stopped {
		m.applyPersistOp(pOp)
		if accountNotify != nil {
			accountNotify()
		}
		if ev != nil {
			dispatchStateEvent(listeners, *ev)
		}
	}
	return leaderOut
}

func (m *Manager) outcomeForAppliedClassificationLocked(now time.Time, cls Classification) ItemOutcome {
	switch cls.Class {
	case ErrorClassOperatorAction:
		return ItemOutcome{Disposition: DispositionOperatorAction, Classification: cls}
	case ErrorClassRateLimited:
		if m.state == StatePausedOperatorAction {
			return m.nonHealthyOutcomeLocked(now, cls)
		}
		if deadline := m.effectiveProviderDeadlineLocked(now); deadline.After(now) {
			if rem := deadline.Sub(now); rem > cls.RetryAfter {
				cls.RetryAfter = rem
				cls.HasRetryAfter = true
			}
		}
		return ItemOutcome{Disposition: DispositionRateLimited, Classification: cls}
	default:
		if m.state == StatePausedOperatorAction || m.state == StateThrottled {
			return m.nonHealthyOutcomeLocked(now, cls)
		}
		if m.retryNotBefore.After(now) {
			if rem := m.retryNotBefore.Sub(now); rem > cls.RetryAfter {
				cls.RetryAfter = rem
				cls.HasRetryAfter = true
			}
		}
		if m.providerRetryUntil.After(now) {
			if rem := m.providerRetryUntil.Sub(now); rem > cls.RetryAfter {
				cls.RetryAfter = rem
				cls.HasRetryAfter = true
			}
		}
		return ItemOutcome{Disposition: DispositionTransient, Classification: cls}
	}
}

func (m *Manager) Retry(ctx context.Context) error {
	return m.Probe(ctx)
}

func (m *Manager) Probe(ctx context.Context) error {
	return m.probeInternal(ctx, true, 0)
}

func (m *Manager) probeScheduled(ctx context.Context, expectedGen uint64) error {
	return m.probeInternal(ctx, false, expectedGen)
}

func (m *Manager) probeInternal(ctx context.Context, allowFromPaused bool, expectedGen uint64) error {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return &StateError{Name: m.name, State: StatePausedOperatorAction, Reason: "manager stopped"}
	}
	now := m.clock.Now()
	var rateWait time.Duration
	if m.rateLimitUntil.After(now) {
		rateWait = m.rateLimitUntil.Sub(now)
	}
	if accRetry := m.accounts.ThrottleRemaining(m.backend.AccountKey(), now); accRetry > rateWait {
		rateWait = accRetry
	}
	var providerWait time.Duration
	if m.providerRetryUntil.After(now) {
		providerWait = m.providerRetryUntil.Sub(now)
	}
	if rateWait > 0 || providerWait > 0 {
		wait := rateWait
		if providerWait > wait {
			wait = providerWait
		}
		st := StateThrottled
		code := http.StatusTooManyRequests
		reason := m.rateLimitReason
		if rateWait == 0 && (m.state != StateThrottled || m.providerRetryUntil.After(now)) {
			st = m.state
			if st == StateHealthy || st == StateInitializing || st == StateThrottled {
				st = StateDegradedTransient
			}
			code = m.statusCode
			reason = m.lastError
			if m.state == StateThrottled {
				code = m.providerRetryStatus
				if code == 0 {
					code = http.StatusServiceUnavailable
				}
				reason = m.providerRetryReason
				if reason == "" {
					reason = fmt.Sprintf("HTTP %d transient upstream error", code)
				}
			}
		} else {
			if reason == "" {
				reason = m.lastError
			}
			if reason == "" {
				reason = "account rate limited"
			}
		}
		m.mu.Unlock()
		if !allowFromPaused {
			return nil
		}
		return &StateError{
			Name:       m.name,
			State:      st,
			StatusCode: code,
			Reason:     reason,
			RetryAfter: wait,
		}
	}
	if !allowFromPaused {
		if m.generation != expectedGen || m.effectiveStateLocked(now) == StatePausedOperatorAction {
			m.mu.Unlock()
			return nil
		}
		if m.retryNotBefore.After(now) {
			m.mu.Unlock()
			return nil
		}
	}
	if m.inFlightProbe != nil {
		flight := m.inFlightProbe
		flight.callers++
		m.signalProbeCallersLocked()
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-flight.done:
			return flight.err
		}
	}
	probeFn := m.probeFn
	configGen := m.configGen
	gen := m.generation
	accKey := m.backend.AccountKey()
	_, pauseEpoch := m.accounts.PauseEpoch(accKey)
	stopCtx := m.stopCtx
	flight := &probeFlight{done: make(chan struct{}), callers: 1, gate: m.effectiveRestrictionLocked(now)}
	m.inFlightProbe = flight
	m.activeProbes++
	m.probeWG.Add(1)
	m.signalProbeCallersLocked()
	m.mu.Unlock()

	defer m.probeWG.Done()

	var probeErr error
	if probeFn != nil {
		probeCtx, cancel := mergeCancel(ctx, stopCtx)
		probeErr = probeFn(probeCtx)
		cancel()
	}

	m.mu.Lock()
	var ev *StateChangeEvent
	var accountNotify func()
	var pOp *persistOp
	if !m.stopped {
		doneNow := m.clock.Now()
		if probeErr == nil {
			if gen == m.generation && configGen == m.configGen {
				key := m.backend.AccountKey()
				var res accountRecoveryResult
				if m.accounts != nil && key.Valid() {
					res, accountNotify = m.accounts.clearPauseForProbeAt(key, pauseEpoch, doneNow)
				}
				ev, pOp = m.reconcileSuccessfulProbeLocked(doneNow, res)
			}
		} else if configGen == m.configGen && m.acceptsFailureGenLocked(gen) {
			cls := ClassifyProbeError(probeErr)
			if cls.Class != ErrorClassNone {
				cleared := m.accountClearAppliesLocked(doneNow, flight.deferredPauseClear, flight.deferredClearedEpoch, flight.deferredThrottleClear)
				ev, accountNotify, pOp = m.applyFailureLocked(doneNow, cls, cleared)
			} else if flight.deferredPauseClear || flight.deferredThrottleClear {
				ev, pOp, _ = m.applyAccountClearLocked(doneNow, flight.deferredPauseClear, flight.deferredClearedEpoch, flight.deferredThrottleClear)
			}
		}
	}
	listeners := m.copyListenersLocked()
	stopped := m.stopped
	flight.err = probeErr
	if m.inFlightProbe == flight {
		m.inFlightProbe = nil
		m.signalStateLocked()
	}
	m.activeProbes--
	if m.activeProbes == 0 {
		close(m.idleWaiters)
		m.idleWaiters = make(chan struct{})
	}
	close(flight.done)
	m.mu.Unlock()

	if !stopped {
		m.applyPersistOp(pOp)
		if accountNotify != nil {
			accountNotify()
		}
		if ev != nil {
			dispatchStateEvent(listeners, *ev)
		}
	}
	return probeErr
}

func (m *Manager) Reload(backend BackendID, probeFn, canaryFn func(context.Context) error) uint64 {
	return m.ReloadWithShape(backend, probeFn, canaryFn, nil)
}

func (m *Manager) ReloadWithShape(backend BackendID, probeFn, canaryFn func(context.Context) error, canaryShapeFn func(context.Context, string) error) uint64 {
	m.mu.Lock()
	oldKey := m.backend.AccountKey()
	oldCancel := m.genCancel
	oldUnsub := m.unsubAccount
	from := m.state

	m.configGen++
	m.generation++
	m.healthEpoch++
	m.activeWindowEpoch = m.generation
	m.pausedAccountEpoch = 0
	m.initialized = false
	m.backend = backend
	m.probeFn = probeFn
	m.canaryFn = canaryFn
	m.canaryShapeFn = canaryShapeFn
	m.state = StateInitializing
	m.statusCode = 0
	m.lastError = ""
	m.rateLimitReason = ""
	m.retryNotBefore = time.Time{}
	m.rateLimitUntil = time.Time{}
	m.providerRetryUntil = time.Time{}
	m.providerRetryStatus = 0
	m.providerRetryReason = ""
	m.backoffStep = 0
	m.pausedLogged = false
	clear(m.pending400ByShape)
	clear(m.canaryConfirmed)
	m.genCtx, m.genCancel = context.WithCancel(context.Background())
	m.unsubAccount = nil
	pOp := m.nextPersistOpLocked(persistOp{backend: backend, delete: true})

	ev := StateChangeEvent{
		Name:       m.name,
		Generation: m.generation,
		From:       from,
		To:         StateInitializing,
		Reason:     "config reloaded",
	}
	gen := m.generation
	accounts := m.accounts
	listeners := m.copyListenersLocked()
	m.signalStateLocked()
	m.wakeLocked()
	m.mu.Unlock()

	if oldUnsub != nil {
		oldUnsub()
	}
	if oldCancel != nil {
		oldCancel()
	}
	if accounts != nil {
		accounts.Clear(oldKey)
		accounts.Clear(backend.AccountKey())
		unsub := accounts.registerEvents(backend.AccountKey(), m.onAccountChange)
		m.mu.Lock()
		if m.stopped {
			m.mu.Unlock()
			unsub()
		} else {
			m.unsubAccount = unsub
			m.mu.Unlock()
		}
	}
	m.applyPersistOp(pOp)
	dispatchStateEvent(listeners, ev)
	return gen
}

func (m *Manager) superviseLoop(ctx context.Context) {
	defer m.loopWG.Done()
	for {
		m.mu.Lock()
		if m.stopped || ctx.Err() != nil {
			m.mu.Unlock()
			return
		}
		now := m.clock.Now()
		state := m.state
		loopGen := m.generation
		accPaused, _, _, accRetry := m.accounts.Check(m.backend.AccountKey(), now)
		var delay time.Duration
		shouldProbe := false
		if !accPaused {
			switch state {
			case StateInitializing, StateDegradedTransient, StateThrottled:
				if m.retryNotBefore.After(now) {
					delay = m.retryNotBefore.Sub(now)
				}
				if m.rateLimitUntil.After(now) {
					if rem := m.rateLimitUntil.Sub(now); rem > delay {
						delay = rem
					}
				}
				if m.providerRetryUntil.After(now) {
					if rem := m.providerRetryUntil.Sub(now); rem > delay {
						delay = rem
					}
				}
				if accRetry > delay {
					delay = accRetry
				}
				shouldProbe = true
			case StateHealthy, StatePausedOperatorAction:
				shouldProbe = false
			}
		}
		var timer Timer
		if shouldProbe && delay > 0 {
			timer = m.clock.NewTimer(delay)
		}
		m.loopCycle++
		m.signalLoopLocked()
		m.mu.Unlock()

		if !shouldProbe {
			select {
			case <-ctx.Done():
				return
			case <-m.wakeCh:
				continue
			}
		}

		if timer != nil {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-m.wakeCh:
				timer.Stop()
				continue
			case <-timer.C():
			}
		}

		_ = m.probeScheduled(ctx, loopGen)
	}
}

func (m *Manager) transitionRecoveredLocked(now time.Time) (*StateChangeEvent, *persistOp) {
	if m.rateLimitUntil.After(now) {
		return m.transitionThrottledAfterPauseClearLocked(now)
	}
	if m.providerRetryUntil.After(now) {
		from := m.state
		m.generation++
		m.healthEpoch++
		m.activeWindowEpoch = m.generation
		m.state = StateDegradedTransient
		if m.providerRetryStatus != 0 {
			m.statusCode = m.providerRetryStatus
		} else if m.statusCode == 0 ||
			m.statusCode == http.StatusPaymentRequired ||
			m.statusCode == http.StatusUnauthorized ||
			m.statusCode == http.StatusForbidden ||
			m.statusCode == http.StatusTooManyRequests {
			m.statusCode = http.StatusServiceUnavailable
		}
		if m.providerRetryReason != "" {
			m.lastError = m.providerRetryReason
		} else if m.lastError == "" || from == StatePausedOperatorAction || from == StateThrottled {
			m.lastError = fmt.Sprintf("HTTP %d transient upstream error", m.statusCode)
		}
		m.rateLimitUntil = time.Time{}
		m.rateLimitReason = ""
		m.retryNotBefore = m.providerRetryUntil
		m.backoffStep = 0
		m.pausedLogged = false
		m.pausedAccountEpoch = 0
		clear(m.pending400ByShape)
		clear(m.canaryConfirmed)
		m.signalStateLocked()
		m.wakeLocked()
		pOp := m.saveStateLocked(now)
		return &StateChangeEvent{
			Name:       m.name,
			Generation: m.generation,
			From:       from,
			To:         StateDegradedTransient,
			StatusCode: m.statusCode,
			Reason:     m.lastError,
			RetryAt:    m.retryNotBefore,
		}, pOp
	}
	return m.transitionHealthyLocked()
}

func (m *Manager) transitionThrottledAfterPauseClearLocked(now time.Time) (*StateChangeEvent, *persistOp) {
	from := m.state
	m.generation++
	m.healthEpoch++
	m.activeWindowEpoch = m.generation
	m.state = StateThrottled
	m.statusCode = http.StatusTooManyRequests
	if m.rateLimitReason != "" {
		m.lastError = m.rateLimitReason
	} else {
		m.lastError = "HTTP 429 rate limited"
	}
	deadline := m.rateLimitUntil
	if m.providerRetryUntil.After(deadline) {
		deadline = m.providerRetryUntil
	}
	m.retryNotBefore = deadline
	m.backoffStep = 0
	m.pausedLogged = false
	m.pausedAccountEpoch = 0
	clear(m.pending400ByShape)
	clear(m.canaryConfirmed)
	m.signalStateLocked()
	m.wakeLocked()
	pOp := m.saveStateLocked(now)
	return &StateChangeEvent{
		Name:       m.name,
		Generation: m.generation,
		From:       from,
		To:         StateThrottled,
		StatusCode: http.StatusTooManyRequests,
		Reason:     m.lastError,
		RetryAt:    m.retryNotBefore,
	}, pOp
}

func (m *Manager) reconcileSuccessfulProbeLocked(now time.Time, res accountRecoveryResult) (*StateChangeEvent, *persistOp) {
	m.initialized = true
	effectiveThrottle := m.rateLimitUntil
	if !effectiveThrottle.After(now) {
		effectiveThrottle = time.Time{}
	}
	if res.throttleUntil.After(now) && res.throttleUntil.After(effectiveThrottle) {
		effectiveThrottle = res.throttleUntil
	}
	if !effectiveThrottle.IsZero() {
		m.rateLimitUntil = effectiveThrottle
		if m.rateLimitReason == "" {
			m.rateLimitReason = "account rate limited"
		}
	} else {
		m.rateLimitUntil = time.Time{}
		m.rateLimitReason = ""
	}
	if !m.providerRetryUntil.After(now) {
		m.providerRetryUntil = time.Time{}
		m.providerRetryStatus = 0
		m.providerRetryReason = ""
	}
	if res.pauseStillActive && m.state == StatePausedOperatorAction && m.statusCode == http.StatusPaymentRequired {
		m.healthEpoch++
		m.initialized = true
		if res.pauseStatus != 0 {
			m.statusCode = res.pauseStatus
		}
		if res.pauseReason != "" {
			m.lastError = res.pauseReason
		}
		m.pausedAccountEpoch = res.pauseEpoch
		deadline := m.rateLimitUntil
		if m.providerRetryUntil.After(deadline) {
			deadline = m.providerRetryUntil
		}
		m.retryNotBefore = deadline
		clear(m.pending400ByShape)
		clear(m.canaryConfirmed)
		m.signalStateLocked()
		pOp := m.saveStateLocked(now)
		return nil, pOp
	}
	return m.transitionRecoveredLocked(now)
}

func (m *Manager) transitionHealthyLocked() (*StateChangeEvent, *persistOp) {
	from := m.state
	if from != StateHealthy && from != StateInitializing {
		m.generation++
	}
	m.healthEpoch++
	m.activeWindowEpoch = m.generation
	m.initialized = true
	m.state = StateHealthy
	m.statusCode = 0
	m.lastError = ""
	m.rateLimitReason = ""
	m.retryNotBefore = time.Time{}
	m.rateLimitUntil = time.Time{}
	m.providerRetryUntil = time.Time{}
	m.providerRetryStatus = 0
	m.providerRetryReason = ""
	m.backoffStep = 0
	m.pausedLogged = false
	m.pausedAccountEpoch = 0
	clear(m.pending400ByShape)
	clear(m.canaryConfirmed)
	m.signalStateLocked()
	pOp := m.nextPersistOpLocked(persistOp{backend: m.backend, delete: true})
	if from == StateHealthy {
		return nil, pOp
	}
	return &StateChangeEvent{
		Name:       m.name,
		Generation: m.generation,
		From:       from,
		To:         StateHealthy,
	}, pOp
}

func (m *Manager) applyClassificationLocked(cls Classification) (*StateChangeEvent, func(), *persistOp) {
	return m.applyFailureLocked(m.clock.Now(), cls, false)
}

func (m *Manager) applyFailureLocked(now time.Time, cls Classification, cleared bool) (*StateChangeEvent, func(), *persistOp) {
	from := m.state
	keepPause := from == StatePausedOperatorAction && !cleared
	if cleared {
		m.pausedAccountEpoch = 0
		m.pausedLogged = false
		m.backoffStep = 0
		if !m.rateLimitUntil.After(now) {
			m.rateLimitUntil = time.Time{}
			m.rateLimitReason = ""
		}
	}
	switch cls.Class {
	case ErrorClassOperatorAction:
		m.generation++
		m.healthEpoch++
		m.state = StatePausedOperatorAction
		m.statusCode = cls.StatusCode
		m.lastError = cls.Reason
		if !m.rateLimitUntil.After(now) {
			m.rateLimitUntil = time.Time{}
			m.rateLimitReason = ""
		}
		if !m.providerRetryUntil.After(now) {
			m.providerRetryUntil = time.Time{}
			m.providerRetryStatus = 0
			m.providerRetryReason = ""
		}
		if accRetry := m.accounts.ThrottleRemaining(m.backend.AccountKey(), now); accRetry > 0 {
			if candidate := now.Add(accRetry); candidate.After(m.rateLimitUntil) {
				m.rateLimitUntil = candidate
				if m.rateLimitReason == "" {
					m.rateLimitReason = "account rate limited"
				}
			}
		}
		deadline := m.rateLimitUntil
		if m.providerRetryUntil.After(deadline) {
			deadline = m.providerRetryUntil
		}
		m.retryNotBefore = deadline
		m.backoffStep = 0
		clear(m.pending400ByShape)
		clear(m.canaryConfirmed)
		if m.genCancel != nil {
			m.genCancel()
			m.genCtx, m.genCancel = context.WithCancel(context.Background())
		}
		var accountNotify func()
		if cls.StatusCode == http.StatusPaymentRequired && m.accounts != nil && m.backend.AccountKey().Valid() {
			var pauseEpoch uint64
			pauseEpoch, accountNotify = m.accounts.recordOperatorPause(m.backend.AccountKey(), cls.StatusCode, cls.Reason)
			m.pausedAccountEpoch = pauseEpoch
		} else {
			m.pausedAccountEpoch = 0
		}
		pOp := m.saveStateLocked(now)
		if !m.pausedLogged {
			m.pausedLogged = true
			m.logger.Error("provider paused pending operator action",
				"provider", m.name,
				"purpose", m.backend.Purpose,
				"model", m.backend.Model,
				"endpoint", RedactEndpoint(m.backend.Endpoint),
				"status_code", cls.StatusCode,
				"reason", cls.Reason,
				"generation", m.generation,
			)
		}
		m.signalStateLocked()
		m.wakeLocked()
		if from == StatePausedOperatorAction {
			return nil, accountNotify, pOp
		}
		return &StateChangeEvent{
			Name:       m.name,
			Generation: m.generation,
			From:       from,
			To:         StatePausedOperatorAction,
			StatusCode: cls.StatusCode,
			Reason:     cls.Reason,
		}, accountNotify, pOp

	case ErrorClassRateLimited:
		clear(m.pending400ByShape)
		clear(m.canaryConfirmed)
		m.healthEpoch++
		if !m.providerRetryUntil.After(now) {
			m.providerRetryUntil = time.Time{}
			m.providerRetryStatus = 0
			m.providerRetryReason = ""
		}
		if keepPause {
			delay := m.initialBackoff
			if cls.HasRetryAfter && cls.RetryAfter > 0 {
				delay = cls.RetryAfter
			}
			until := now.Add(delay)
			var pOp *persistOp
			extended := false
			if until.After(m.rateLimitUntil) {
				m.rateLimitUntil = until
				m.rateLimitReason = cls.Reason
				extended = true
			}
			deadline := m.rateLimitUntil
			if m.providerRetryUntil.After(deadline) {
				deadline = m.providerRetryUntil
			}
			if deadline.After(m.retryNotBefore) {
				m.retryNotBefore = deadline
				extended = true
			}
			if extended {
				pOp = m.saveStateLocked(now)
				m.signalStateLocked()
			}
			var accountNotify func()
			if m.accounts != nil && m.backend.AccountKey().Valid() && m.rateLimitUntil.After(now) {
				_, accountNotify = m.accounts.recordThrottle(m.backend.AccountKey(), m.rateLimitUntil)
			}
			return nil, accountNotify, pOp
		}
		m.generation++
		m.state = StateThrottled
		m.statusCode = http.StatusTooManyRequests
		m.lastError = cls.Reason
		m.rateLimitReason = cls.Reason
		m.backoffStep++
		delay := m.nextBackoffLocked()
		if cls.HasRetryAfter && cls.RetryAfter > 0 {
			delay = cls.RetryAfter
		}
		until := now.Add(delay)
		if until.After(m.rateLimitUntil) {
			m.rateLimitUntil = until
		}
		if until.After(m.retryNotBefore) {
			m.retryNotBefore = until
		}
		if m.providerRetryUntil.After(m.retryNotBefore) {
			m.retryNotBefore = m.providerRetryUntil
		}
		var accountNotify func()
		if m.accounts != nil && m.backend.AccountKey().Valid() {
			_, accountNotify = m.accounts.recordThrottle(m.backend.AccountKey(), m.rateLimitUntil)
		}
		pOp := m.saveStateLocked(now)
		m.signalStateLocked()
		m.wakeLocked()
		return &StateChangeEvent{
			Name:       m.name,
			Generation: m.generation,
			From:       from,
			To:         StateThrottled,
			StatusCode: http.StatusTooManyRequests,
			Reason:     cls.Reason,
			RetryAt:    m.retryNotBefore,
		}, accountNotify, pOp

	default:
		clear(m.pending400ByShape)
		clear(m.canaryConfirmed)
		accRetry := m.accounts.ThrottleRemaining(m.backend.AccountKey(), now)
		throttleActive := m.state == StateThrottled && (m.rateLimitUntil.After(now) || accRetry > 0)
		hadProviderRetry := !m.providerRetryUntil.IsZero()
		if !m.providerRetryUntil.After(now) {
			m.providerRetryUntil = time.Time{}
			m.providerRetryStatus = 0
			m.providerRetryReason = ""
		}
		var explicitUntil time.Time
		extendedProvider := false
		if cls.HasRetryAfter && cls.RetryAfter > 0 {
			explicitUntil = now.Add(cls.RetryAfter)
			if explicitUntil.After(m.providerRetryUntil) {
				m.providerRetryUntil = explicitUntil
				m.providerRetryStatus = cls.StatusCode
				m.providerRetryReason = cls.Reason
				extendedProvider = true
			}
		}
		if keepPause {
			var pOp *persistOp
			if accRetry > 0 {
				if candidate := now.Add(accRetry); candidate.After(m.rateLimitUntil) {
					m.rateLimitUntil = candidate
					if m.rateLimitReason == "" {
						m.rateLimitReason = "account rate limited"
					}
				}
			}
			deadline := m.rateLimitUntil
			if m.providerRetryUntil.After(deadline) {
				deadline = m.providerRetryUntil
			}
			if extendedProvider || (!explicitUntil.IsZero() && explicitUntil.After(m.retryNotBefore)) {
				if deadline.After(m.retryNotBefore) {
					m.retryNotBefore = deadline
				}
				pOp = m.saveStateLocked(now)
				m.signalStateLocked()
			}
			return nil, nil, pOp
		}
		if throttleActive {
			if accRetry > 0 {
				if candidate := now.Add(accRetry); candidate.After(m.rateLimitUntil) {
					m.rateLimitUntil = candidate
					if m.rateLimitReason == "" {
						m.rateLimitReason = "account rate limited"
					}
				}
			}
			var pOp *persistOp
			if extendedProvider || (!explicitUntil.IsZero() && explicitUntil.After(m.retryNotBefore)) {
				if explicitUntil.After(m.retryNotBefore) {
					m.retryNotBefore = explicitUntil
				}
				if m.providerRetryUntil.After(m.retryNotBefore) {
					m.retryNotBefore = m.providerRetryUntil
				}
				pOp = m.saveStateLocked(now)
				m.signalStateLocked()
				m.wakeLocked()
			}
			return nil, nil, pOp
		}
		m.healthEpoch++
		if from == StateThrottled {
			m.backoffStep = 0
			m.rateLimitUntil = time.Time{}
			m.rateLimitReason = ""
		}
		m.state = StateDegradedTransient
		m.statusCode = cls.StatusCode
		m.lastError = cls.Reason
		m.backoffStep++
		delay := m.nextBackoffLocked()
		if cls.HasRetryAfter && cls.RetryAfter > 0 {
			delay = cls.RetryAfter
		}
		until := now.Add(delay)
		if until.After(m.retryNotBefore) {
			m.retryNotBefore = until
		}
		if m.providerRetryUntil.After(m.retryNotBefore) {
			m.retryNotBefore = m.providerRetryUntil
		}
		var pOp *persistOp
		if m.providerRetryUntil.After(now) {
			pOp = m.saveStateLocked(now)
		} else if cleared || from == StateThrottled || hadProviderRetry {
			pOp = m.nextPersistOpLocked(persistOp{backend: m.backend, delete: true})
		}
		m.signalStateLocked()
		m.wakeLocked()
		if from == StateDegradedTransient {
			return nil, nil, pOp
		}
		return &StateChangeEvent{
			Name:       m.name,
			Generation: m.generation,
			From:       from,
			To:         StateDegradedTransient,
			StatusCode: cls.StatusCode,
			Reason:     cls.Reason,
			RetryAt:    m.retryNotBefore,
		}, nil, pOp
	}
}

func (m *Manager) nextBackoffLocked() time.Duration {
	step := m.backoffStep - 1
	if step < 0 {
		step = 0
	}
	if step > 10 {
		step = 10
	}
	delay := m.initialBackoff * time.Duration(1<<step)
	if delay > m.maxBackoff || delay <= 0 {
		delay = m.maxBackoff
	}
	delay = m.jitter(delay)
	if delay > m.maxBackoff {
		delay = m.maxBackoff
	}
	return delay
}

func (m *Manager) signalStateLocked() {
	close(m.stateChanged)
	m.stateChanged = make(chan struct{})
}

func (m *Manager) signalProbeCallersLocked() {
	close(m.probeCallersCh)
	m.probeCallersCh = make(chan struct{})
}

func (m *Manager) signalLoopLocked() {
	close(m.loopCh)
	m.loopCh = make(chan struct{})
}

func (m *Manager) wakeLocked() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *Manager) copyListenersLocked() []func(StateChangeEvent) {
	if len(m.listeners) == 0 {
		return nil
	}
	out := make([]func(StateChangeEvent), len(m.listeners))
	copy(out, m.listeners)
	return out
}

func dispatchStateEvent(listeners []func(StateChangeEvent), ev StateChangeEvent) {
	for _, fn := range listeners {
		fn(ev)
	}
}

func mergeCancel(parent, guard context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(guard, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func IsStateError(err error) bool {
	var se *StateError
	return errors.As(err, &se)
}
