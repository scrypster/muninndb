package provider

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

type BreakerState uint8

const (
	BreakerClosed BreakerState = iota
	BreakerOpen
	BreakerHalfOpen
)

func (s BreakerState) String() string {
	switch s {
	case BreakerClosed:
		return "closed"
	case BreakerOpen:
		return "open"
	case BreakerHalfOpen:
		return "half_open"
	default:
		return "unknown"
	}
}

type BreakerOpenError struct {
	Reason  string
	RetryAt time.Time
	Timeout bool
}

func (e *BreakerOpenError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("query circuit breaker open: %s", e.Reason)
	}
	return "query circuit breaker open"
}

type QueryBreakerConfig struct {
	Clock              Clock
	Jitter             func(time.Duration) time.Duration
	Supervisor         *Manager
	InitialHold        time.Duration
	MaxHold            time.Duration
	TransientWindow    time.Duration
	TransientThreshold int
}

const (
	defaultQueryInitialHold        = 5 * time.Second
	defaultQueryMaxHold            = 60 * time.Second
	defaultQueryTransientWindow    = 10 * time.Second
	defaultQueryTransientThreshold = 2
)

type QueryCircuitBreaker struct {
	mu                 sync.Mutex
	clock              Clock
	jitter             func(time.Duration) time.Duration
	supervisor         *Manager
	initialHold        time.Duration
	maxHold            time.Duration
	transientWindow    time.Duration
	transientThreshold int

	state          BreakerState
	openUntil      time.Time
	openCount      int
	probeInFlight  bool
	transientTimes []time.Time
	lastReason     string
	lastWasTimeout bool
}

func NewQueryCircuitBreaker(cfg QueryBreakerConfig) *QueryCircuitBreaker {
	clk := cfg.Clock
	if clk == nil {
		clk = SystemClock()
	}
	jitter := cfg.Jitter
	if jitter == nil {
		jitter = defaultJitter
	}
	initHold := cfg.InitialHold
	if initHold <= 0 {
		initHold = defaultQueryInitialHold
	}
	maxHold := cfg.MaxHold
	if maxHold <= 0 {
		maxHold = defaultQueryMaxHold
	}
	win := cfg.TransientWindow
	if win <= 0 {
		win = defaultQueryTransientWindow
	}
	thresh := cfg.TransientThreshold
	if thresh <= 0 {
		thresh = defaultQueryTransientThreshold
	}
	return &QueryCircuitBreaker{
		clock:              clk,
		jitter:             jitter,
		supervisor:         cfg.Supervisor,
		initialHold:        initHold,
		maxHold:            maxHold,
		transientWindow:    win,
		transientThreshold: thresh,
		state:              BreakerClosed,
	}
}

func (b *QueryCircuitBreaker) SetSupervisor(mgr *Manager) {
	b.mu.Lock()
	b.supervisor = mgr
	b.mu.Unlock()
}

func (b *QueryCircuitBreaker) State() BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *QueryCircuitBreaker) Allow() (func(error), error) {
	b.mu.Lock()
	now := b.clock.Now()

	if b.supervisor != nil {
		snap := b.supervisor.Status()
		switch snap.State {
		case StatePausedOperatorAction:
			b.mu.Unlock()
			return nil, &BreakerOpenError{Reason: fmt.Sprintf("provider paused (%s)", snap.LastError)}
		case StateThrottled:
			if snap.RetryNotBefore.After(now) {
				b.mu.Unlock()
				return nil, &BreakerOpenError{Reason: "provider throttled (429)", RetryAt: snap.RetryNotBefore}
			}
		case StateDegradedTransient:
			b.mu.Unlock()
			return nil, &BreakerOpenError{Reason: fmt.Sprintf("provider degraded (%s)", snap.LastError)}
		case StateInitializing:
			b.mu.Unlock()
			return nil, &BreakerOpenError{Reason: "provider initializing"}
		}
	}

	switch b.state {
	case BreakerOpen:
		if now.Before(b.openUntil) {
			err := &BreakerOpenError{
				Reason:  b.lastReason,
				RetryAt: b.openUntil,
				Timeout: b.lastWasTimeout,
			}
			b.mu.Unlock()
			return nil, err
		}
		b.state = BreakerHalfOpen
		b.probeInFlight = true
		b.mu.Unlock()
		return b.finishHalfOpen, nil

	case BreakerHalfOpen:
		err := &BreakerOpenError{
			Reason:  b.lastReason,
			RetryAt: b.openUntil,
			Timeout: b.lastWasTimeout,
		}
		b.mu.Unlock()
		return nil, err

	default:
		b.mu.Unlock()
		return b.finishClosed, nil
	}
}

func (b *QueryCircuitBreaker) finishClosed(err error) {
	if err == nil {
		b.mu.Lock()
		b.openCount = 0
		cutoff := b.clock.Now().Add(-b.transientWindow)
		kept := b.transientTimes[:0]
		for _, ts := range b.transientTimes {
			if !ts.Before(cutoff) {
				kept = append(kept, ts)
			}
		}
		b.transientTimes = kept
		b.mu.Unlock()
		return
	}
	if errors.Is(err, context.Canceled) && !IsTimeoutError(err) {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()

	if IsTimeoutError(err) {
		b.openLocked(now, "query embed timeout", true)
		return
	}

	cls := ClassifyError(err)
	switch cls.Class {
	case ErrorClassOperatorAction:
		b.openLocked(now, cls.Reason, false)
	case ErrorClassRateLimited:
		hold := cls.RetryAfter
		if hold <= 0 {
			hold = b.nextHoldLocked()
		}
		b.state = BreakerOpen
		b.openUntil = now.Add(hold)
		b.lastReason = cls.Reason
		b.lastWasTimeout = false
		b.transientTimes = b.transientTimes[:0]
	case ErrorClassTransient:
		cutoff := now.Add(-b.transientWindow)
		kept := b.transientTimes[:0]
		for _, ts := range b.transientTimes {
			if !ts.Before(cutoff) {
				kept = append(kept, ts)
			}
		}
		kept = append(kept, now)
		b.transientTimes = kept
		if len(b.transientTimes) >= b.transientThreshold {
			b.openLocked(now, cls.Reason, false)
		}
	}
}

func (b *QueryCircuitBreaker) finishHalfOpen(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probeInFlight = false
	if err == nil {
		b.state = BreakerClosed
		b.openCount = 0
		b.openUntil = time.Time{}
		b.transientTimes = b.transientTimes[:0]
		b.lastReason = ""
		b.lastWasTimeout = false
		return
	}
	now := b.clock.Now()
	if IsTimeoutError(err) {
		b.openLocked(now, "query embed timeout", true)
		return
	}
	cls := ClassifyError(err)
	if cls.Class == ErrorClassNone {
		b.state = BreakerOpen
		b.openUntil = now.Add(b.initialHold)
		return
	}
	b.openLocked(now, cls.Reason, false)
}

func (b *QueryCircuitBreaker) openLocked(now time.Time, reason string, timeout bool) {
	b.state = BreakerOpen
	b.openCount++
	hold := b.nextHoldLocked()
	b.openUntil = now.Add(hold)
	b.lastReason = reason
	b.lastWasTimeout = timeout
	b.transientTimes = b.transientTimes[:0]
}

func (b *QueryCircuitBreaker) nextHoldLocked() time.Duration {
	shift := b.openCount - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 6 {
		shift = 6
	}
	hold := b.initialHold * time.Duration(1<<shift)
	if hold > b.maxHold || hold <= 0 {
		hold = b.maxHold
	}
	hold = b.jitter(hold)
	if hold > b.maxHold {
		hold = b.maxHold
	}
	return hold
}

func IsBreakerOpen(err error) bool {
	var bo *BreakerOpenError
	return errors.As(err, &bo)
}
