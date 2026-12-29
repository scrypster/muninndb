package provider

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	clk      *fakeClock
	deadline time.Time
	ch       chan time.Time
	stopped  bool
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{
		clk:      c,
		deadline: c.now.Add(d),
		ch:       make(chan time.Time, 1),
	}
	if d <= 0 {
		t.ch <- c.now
		t.stopped = true
	} else {
		c.timers = append(c.timers, t)
	}
	return t
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	return c.NewTimer(d).C()
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	remaining := c.timers[:0]
	var fire []*fakeTimer
	for _, t := range c.timers {
		if t.stopped {
			continue
		}
		if !t.deadline.After(now) {
			t.stopped = true
			fire = append(fire, t)
		} else {
			remaining = append(remaining, t)
		}
	}
	c.timers = remaining
	c.mu.Unlock()

	for _, t := range fire {
		select {
		case t.ch <- now:
		default:
		}
	}
}

func (c *fakeClock) ActiveTimerCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	wasActive := !t.stopped
	t.stopped = true
	return wasActive
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	wasActive := !t.stopped
	t.stopped = false
	t.deadline = t.clk.now.Add(d)
	t.clk.timers = append(t.clk.timers, t)
	return wasActive
}

type stubHTTPStatusErr struct {
	provider      string
	status        int
	retryAfter    time.Duration
	hasRetryAfter bool
}

func (e *stubHTTPStatusErr) Error() string           { return "stub http error" }
func (e *stubHTTPStatusErr) ProviderStatusCode() int { return e.status }
func (e *stubHTTPStatusErr) ProviderRetryAfter() (time.Duration, bool) {
	return e.retryAfter, e.hasRetryAfter
}
func (e *stubHTTPStatusErr) ProviderName() string { return e.provider }

type captureLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}
func (h *captureLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureLogHandler) countLevel(lvl slog.Level) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == lvl {
			n++
		}
	}
	return n
}

func TestClassifyHTTPResponse_DrainsBodyAndClassifiesFourWays(t *testing.T) {
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	const secret = "super-secret-memory-text"

	cases := []struct {
		name      string
		status    int
		retryHdr  string
		wantClass ErrorClass
		wantRetry time.Duration
		wantHasRA bool
	}{
		{"401 auth", 401, "", ErrorClassOperatorAction, 0, false},
		{"402 billing", 402, "", ErrorClassOperatorAction, 0, false},
		{"403 forbidden", 403, "", ErrorClassOperatorAction, 0, false},
		{"404 missing model", 404, "", ErrorClassOperatorAction, 0, false},
		{"429 delta seconds", 429, "15", ErrorClassRateLimited, 15 * time.Second, true},
		{"429 http date", 429, now.Add(30 * time.Second).Format(http.TimeFormat), ErrorClassRateLimited, 30 * time.Second, true},
		{"400 bad request", 400, "", ErrorClassPermanentContent, 0, false},
		{"413 too large", 413, "", ErrorClassPermanentContent, 0, false},
		{"422 unprocessable", 422, "", ErrorClassPermanentContent, 0, false},
		{"408 timeout", 408, "", ErrorClassTransient, 0, false},
		{"500 server error", 500, "", ErrorClassTransient, 0, false},
		{"503 unavailable", 503, "", ErrorClassTransient, 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := bytes.NewBufferString(`{"error":"` + secret + `"}`)
			resp := &http.Response{
				StatusCode: tc.status,
				Header:     make(http.Header),
				Body:       io.NopCloser(buf),
			}
			if tc.retryHdr != "" {
				resp.Header.Set("Retry-After", tc.retryHdr)
			}
			cls := DrainAndClassifyHTTPResponse("openai", resp, now)
			if cls.Class != tc.wantClass {
				t.Fatalf("class = %v, want %v", cls.Class, tc.wantClass)
			}
			if cls.HasRetryAfter != tc.wantHasRA || cls.RetryAfter != tc.wantRetry {
				t.Fatalf("retry_after = (%v, %v), want (%v, %v)", cls.RetryAfter, cls.HasRetryAfter, tc.wantRetry, tc.wantHasRA)
			}
			if strings.Contains(cls.Reason, secret) {
				t.Fatalf("classification leaked response body: %q", cls.Reason)
			}
			if buf.Len() != 0 {
				t.Fatalf("response body was not drained: %d bytes left", buf.Len())
			}
		})
	}
}

func TestManager_402StormPausesWithOneErrorAndZeroBackgroundRetries(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	logs := &captureLogHandler{}
	var probeCalls atomic.Int32
	probeAllowed := atomic.Bool{}

	mgr := NewManager(ManagerConfig{
		Name: "enrich-openai",
		Backend: BackendID{
			Endpoint:      "https://api.openai.com",
			CredentialRef: CredentialRef("sk-test-secret"),
			Model:         "gpt-4o-mini",
			Purpose:       "enrich",
		},
		InitialState: StateHealthy,
		Clock:        clk,
		Jitter:       func(d time.Duration) time.Duration { return d },
		Logger:       slog.New(logs),
		Probe: func(context.Context) error {
			probeCalls.Add(1)
			if !probeAllowed.Load() {
				return &stubHTTPStatusErr{provider: "openai", status: 402}
			}
			return nil
		},
	})
	mgr.Start(context.Background())
	defer mgr.Stop()

	gen, inFlightCtx, cancel, err := mgr.Admit(context.Background())
	if err != nil {
		t.Fatalf("Admit healthy: %v", err)
	}
	defer cancel()

	for i := 0; i < 200; i++ {
		out := mgr.ObserveItemError(context.Background(), gen, "item", &stubHTTPStatusErr{provider: "openai", status: 402})
		if out.Disposition != DispositionOperatorAction {
			t.Fatalf("iter %d: disposition = %v, want operator_action", i, out.Disposition)
		}
	}

	select {
	case <-inFlightCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("in-flight attempt was not cancelled on PausedOperatorAction transition")
	}

	if got := mgr.State(); got != StatePausedOperatorAction {
		t.Fatalf("state = %v, want paused_operator_action", got)
	}
	if got := logs.countLevel(slog.LevelError); got != 1 {
		t.Fatalf("error log count = %d, want exactly 1", got)
	}

	for i := 0; i < 100; i++ {
		clk.Advance(time.Minute)
	}
	if got := probeCalls.Load(); got != 0 {
		t.Fatalf("background probe calls while paused = %d, want 0", got)
	}
	if got := clk.ActiveTimerCount(); got != 0 {
		t.Fatalf("active background timers while paused = %d, want 0", got)
	}

	if _, _, _, err := mgr.Admit(context.Background()); !IsStateError(err) {
		t.Fatalf("Admit while paused = %v, want StateError", err)
	}

	probeAllowed.Store(true)
	if err := mgr.Retry(context.Background()); err != nil {
		t.Fatalf("explicit operator Retry failed: %v", err)
	}
	if got := mgr.State(); got != StateHealthy {
		t.Fatalf("state after Retry = %v, want healthy", got)
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}
}

func TestManager_Systemic400Canary_PausesWithoutPoisoningRecords(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var canaryCalls atomic.Int32

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		InitialState: StateHealthy,
		Clock:        clk,
		Canary: func(context.Context) error {
			canaryCalls.Add(1)
			return &stubHTTPStatusErr{provider: "openai", status: 400}
		},
	})
	defer mgr.Stop()

	gen := mgr.AdmissionEpoch()
	out1 := mgr.ObserveItemError(context.Background(), gen, "eng-1", &stubHTTPStatusErr{provider: "openai", status: 400})
	if out1.Disposition != DispositionDefer400 || len(out1.ConfirmedItems) != 0 {
		t.Fatalf("first 400: got %+v, want defer with 0 confirmed", out1)
	}
	if canaryCalls.Load() != 0 {
		t.Fatalf("canary called after 1st 400, want 0")
	}

	out2 := mgr.ObserveItemError(context.Background(), gen, "eng-2", &stubHTTPStatusErr{provider: "openai", status: 400})
	if out2.Disposition != DispositionOperatorAction || len(out2.ConfirmedItems) != 0 {
		t.Fatalf("second 400 with failing canary: got %+v, want operator_action with 0 confirmed", out2)
	}
	if canaryCalls.Load() != 1 {
		t.Fatalf("canary calls = %d, want 1", canaryCalls.Load())
	}
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("state = %v, want paused_operator_action", mgr.State())
	}
}

func TestManager_PerItem400Canary_ConfirmsAndLatchesOnlyBadRecords(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var canaryCalls atomic.Int32

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		InitialState: StateHealthy,
		Clock:        clk,
		Canary: func(context.Context) error {
			canaryCalls.Add(1)
			return nil
		},
	})
	defer mgr.Stop()

	gen := mgr.AdmissionEpoch()
	out1 := mgr.ObserveItemError(context.Background(), gen, "bad-1", &stubHTTPStatusErr{provider: "openai", status: 400})
	if out1.Disposition != DispositionDefer400 {
		t.Fatalf("first 400 disposition = %v, want defer", out1.Disposition)
	}
	out2 := mgr.ObserveItemError(context.Background(), gen, "bad-2", &stubHTTPStatusErr{provider: "openai", status: 400})
	if out2.Disposition != DispositionPermanentContent {
		t.Fatalf("second 400 disposition = %v, want permanent_content", out2.Disposition)
	}
	if len(out2.ConfirmedItems) != 2 || out2.ConfirmedItems[0] != "bad-1" || out2.ConfirmedItems[1] != "bad-2" {
		t.Fatalf("confirmed = %v, want [bad-1 bad-2]", out2.ConfirmedItems)
	}
	if canaryCalls.Load() != 1 {
		t.Fatalf("canary calls = %d, want 1", canaryCalls.Load())
	}
	if mgr.State() != StateHealthy {
		t.Fatalf("state = %v, want healthy", mgr.State())
	}
}

func TestManager_SharedAccountCoordinator_AndGenerationFencing(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	accounts := NewAccountCoordinator()
	cred := CredentialRef("shared-secret-key")

	embedMgr := NewManager(ManagerConfig{
		Name: "embed-openai",
		Backend: BackendID{
			Endpoint:      "https://api.openai.com",
			CredentialRef: cred,
			Model:         "text-embedding-3-small",
			Purpose:       "embed",
		},
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     accounts,
	})
	enrichMgr := NewManager(ManagerConfig{
		Name: "enrich-openai",
		Backend: BackendID{
			Endpoint:      "https://api.openai.com",
			CredentialRef: cred,
			Model:         "gpt-4o-mini",
			Purpose:       "enrich",
		},
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     accounts,
	})
	defer embedMgr.Stop()
	defer enrichMgr.Stop()

	oldEpoch := enrichMgr.AdmissionEpoch()
	enrichMgr.ObserveItemError(context.Background(), oldEpoch, "eng-1", &stubHTTPStatusErr{provider: "openai", status: 402})

	if embedMgr.State() != StatePausedOperatorAction {
		t.Fatalf("embed manager sharing account credentials state = %v, want paused_operator_action", embedMgr.State())
	}
	if _, _, _, err := embedMgr.Admit(context.Background()); !IsStateError(err) {
		t.Fatalf("embed Admit should be blocked by shared account 402, got %v", err)
	}

	newGen := enrichMgr.Reload(BackendID{
		Endpoint:      "https://api.openai.com",
		CredentialRef: CredentialRef("new-funded-key"),
		Model:         "gpt-4o-mini",
		Purpose:       "enrich",
	}, func(context.Context) error { return nil }, nil)
	if err := enrichMgr.Probe(context.Background()); err != nil {
		t.Fatalf("Probe new generation: %v", err)
	}
	if enrichMgr.State() != StateHealthy {
		t.Fatalf("new gen state = %v, want healthy", enrichMgr.State())
	}
	enrichMgr.ObserveItemError(context.Background(), oldEpoch, "late-item", &stubHTTPStatusErr{provider: "openai", status: 402})
	if enrichMgr.Generation() != newGen || enrichMgr.State() != StateHealthy {
		t.Fatalf("stale generation reply corrupted new generation: gen=%d state=%v", enrichMgr.Generation(), enrichMgr.State())
	}
}

func TestManager_CoalescedRetryProbe(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		InitialState: StatePausedOperatorAction,
		Clock:        clk,
		Probe: func(context.Context) error {
			if calls.Add(1) == 1 {
				close(started)
			}
			<-release
			return nil
		},
	})
	defer mgr.Stop()

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = mgr.Retry(context.Background())
		}(i)
	}
	<-started
	if err := mgr.WaitForInFlightProbeCallers(context.Background(), len(errs)); err != nil {
		t.Fatalf("WaitForInFlightProbeCallers: %v", err)
	}
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("coalesced retry triggered %d probes, want 1", calls.Load())
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d err = %v", i, err)
		}
	}
}

func TestQueryCircuitBreaker_TimeoutTransientHalfOpenAndPreemption(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	cb := NewQueryCircuitBreaker(QueryBreakerConfig{
		Clock:  clk,
		Jitter: func(d time.Duration) time.Duration { return d },
	})

	rel, err := cb.Allow()
	if err != nil {
		t.Fatalf("closed Allow: %v", err)
	}
	rel(&stubHTTPStatusErr{provider: "ollama", status: 503})
	if cb.State() != BreakerClosed {
		t.Fatalf("1 transient error should keep breaker closed, got %v", cb.State())
	}

	clk.Advance(11 * time.Second)
	rel, err = cb.Allow()
	if err != nil {
		t.Fatalf("closed Allow after window: %v", err)
	}
	rel(&stubHTTPStatusErr{provider: "ollama", status: 503})
	if cb.State() != BreakerClosed {
		t.Fatalf("transient error outside 10s window should keep breaker closed, got %v", cb.State())
	}

	clk.Advance(3 * time.Second)
	rel, err = cb.Allow()
	if err != nil {
		t.Fatalf("closed Allow within window: %v", err)
	}
	rel(&stubHTTPStatusErr{provider: "ollama", status: 503})
	if cb.State() != BreakerOpen {
		t.Fatalf("2 transient errors within 10s should open breaker, got %v", cb.State())
	}

	if _, err := cb.Allow(); !IsBreakerOpen(err) {
		t.Fatalf("Allow while open = %v, want BreakerOpenError", err)
	}

	clk.Advance(5 * time.Second)
	probeRel, err := cb.Allow()
	if err != nil {
		t.Fatalf("single half-open probe should be admitted after 5s, got %v", err)
	}
	if _, err := cb.Allow(); !IsBreakerOpen(err) {
		t.Fatalf("concurrent query during half-open probe should fast-fail, got %v", err)
	}
	probeRel(context.DeadlineExceeded)
	if cb.State() != BreakerOpen {
		t.Fatalf("failed half-open probe should re-open breaker, got %v", cb.State())
	}

	clk.Advance(9 * time.Second)
	if _, err := cb.Allow(); !IsBreakerOpen(err) {
		t.Fatalf("second open hold should be 10s (backoff), admitted early at 9s")
	}
	clk.Advance(1 * time.Second)
	probeRel, err = cb.Allow()
	if err != nil {
		t.Fatalf("half-open probe after 10s backoff failed: %v", err)
	}
	probeRel(nil)
	if cb.State() != BreakerClosed {
		t.Fatalf("successful half-open probe should close breaker, got %v", cb.State())
	}

	rel, err = cb.Allow()
	if err != nil {
		t.Fatalf("closed Allow before timeout: %v", err)
	}
	rel(context.DeadlineExceeded)
	if cb.State() != BreakerOpen {
		t.Fatalf("1 timeout must open breaker immediately, got %v", cb.State())
	}

	clk.Advance(5 * time.Second)
	probeRel, _ = cb.Allow()
	probeRel(nil)

	mgr := NewManager(ManagerConfig{
		Name:         "embed-openai",
		InitialState: StateHealthy,
		Clock:        clk,
	})
	defer mgr.Stop()
	cb.SetSupervisor(mgr)

	mgr.ObserveItemError(context.Background(), mgr.AdmissionEpoch(), "item", &stubHTTPStatusErr{
		provider: "openai", status: 429, retryAfter: 30 * time.Second, hasRetryAfter: true,
	})
	if _, err := cb.Allow(); !IsBreakerOpen(err) {
		t.Fatalf("429 supervisor state must preempt closed breaker immediately, got %v", err)
	}

	mgr.ObserveItemError(context.Background(), mgr.AdmissionEpoch(), "item", &stubHTTPStatusErr{
		provider: "openai", status: 402,
	})
	if _, err := cb.Allow(); !IsBreakerOpen(err) {
		t.Fatalf("PausedOperatorAction supervisor state must preempt breaker immediately, got %v", err)
	}
}

func TestManager_TransientBackoffAndLivePromotion(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var attempts atomic.Int32
	healthyCh := make(chan struct{})
	probeStarted := make(chan int32, 10)

	mgr := NewManager(ManagerConfig{
		Name:         "embed-ollama",
		InitialState: StateDegradedTransient,
		Clock:        clk,
		Jitter:       func(d time.Duration) time.Duration { return d },
		Probe: func(context.Context) error {
			n := attempts.Add(1)
			probeStarted <- n
			if n < 3 {
				return &stubHTTPStatusErr{provider: "ollama", status: 503}
			}
			return nil
		},
		OnStateChange: func(ev StateChangeEvent) {
			if ev.To == StateHealthy {
				close(healthyCh)
			}
		},
	})
	mgr.RecordProbeOutcome(mgr.Generation(), &stubHTTPStatusErr{provider: "ollama", status: 503})
	mgr.Start(context.Background())
	defer mgr.Stop()

	waitTimer := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if clk.ActiveTimerCount() >= want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d active timer(s), got %d", want, clk.ActiveTimerCount())
	}

	waitTimer(1)
	clk.Advance(time.Second)
	if n := <-probeStarted; n != 1 {
		t.Fatalf("attempt = %d, want 1", n)
	}
	if err := mgr.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}

	waitTimer(1)
	clk.Advance(2 * time.Second)
	if n := <-probeStarted; n != 2 {
		t.Fatalf("attempt = %d, want 2", n)
	}
	if err := mgr.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}

	waitTimer(1)
	clk.Advance(4 * time.Second)
	if n := <-probeStarted; n != 3 {
		t.Fatalf("attempt = %d, want 3", n)
	}

	select {
	case <-healthyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("manager did not promote to Healthy")
	}
	if mgr.State() != StateHealthy {
		t.Fatalf("state = %v, want healthy", mgr.State())
	}
}
