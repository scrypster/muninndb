package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
)

func TestClassifyHTTPStatus_501IsTransient(t *testing.T) {
	cls := ClassifyHTTPStatus(http.StatusNotImplemented, 0, false)
	if cls.Class != ErrorClassTransient {
		t.Fatalf("HTTP 501 class = %v, want transient", cls.Class)
	}
}

func TestQueryCircuitBreaker_InterveningSuccessPreserves10sWindow(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	cb := NewQueryCircuitBreaker(QueryBreakerConfig{
		Clock:  clk,
		Jitter: func(d time.Duration) time.Duration { return d },
	})

	rel, err := cb.Allow()
	if err != nil {
		t.Fatalf("allow 1: %v", err)
	}
	rel(&stubHTTPStatusErr{provider: "openai", status: http.StatusServiceUnavailable})
	if cb.State() != BreakerClosed {
		t.Fatalf("state after 1st 503 = %v, want closed", cb.State())
	}

	clk.Advance(time.Second)
	rel, err = cb.Allow()
	if err != nil {
		t.Fatalf("allow 2: %v", err)
	}
	rel(nil)
	if cb.State() != BreakerClosed {
		t.Fatalf("state after intervening success = %v, want closed", cb.State())
	}

	clk.Advance(time.Second)
	rel, err = cb.Allow()
	if err != nil {
		t.Fatalf("allow 3: %v", err)
	}
	rel(&stubHTTPStatusErr{provider: "openai", status: http.StatusServiceUnavailable})
	if cb.State() != BreakerOpen {
		t.Fatalf("state after 2nd 503 within 10s (with intervening success) = %v, want open", cb.State())
	}
}

func TestManager_CoalescedCanaryAndShapeScopedConfirmation(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var canaryCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var shapesMu sync.Mutex
	var shapes []string

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-google",
		InitialState: StateHealthy,
		Clock:        clk,
		CanaryWithShape: func(_ context.Context, shape string) error {
			shapesMu.Lock()
			shapes = append(shapes, shape)
			shapesMu.Unlock()
			if shape == "summary" {
				if canaryCalls.Add(1) == 1 {
					close(started)
				}
				<-release
				return nil
			}
			canaryCalls.Add(1)
			return &stubHTTPStatusErr{provider: "google", status: http.StatusBadRequest}
		},
	})
	defer mgr.Stop()

	gen := mgr.AdmissionEpoch()
	out := mgr.ObserveItemErrorForShape(context.Background(), gen, "sum-1", "summary", &stubHTTPStatusErr{provider: "google", status: http.StatusBadRequest})
	if out.Disposition != DispositionDefer400 {
		t.Fatalf("first 400 = %v, want defer", out.Disposition)
	}

	var wg sync.WaitGroup
	outcomes := make([]ItemOutcome, 4)
	for i := range outcomes {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			outcomes[idx] = mgr.ObserveItemErrorForShape(context.Background(), gen, "sum-next", "summary", &stubHTTPStatusErr{provider: "google", status: http.StatusBadRequest})
		}(i)
	}
	<-started
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		f := mgr.inFlightCanary[mgr.canaryKeyLocked(gen, "summary")]
		callers := 0
		if f != nil {
			callers = f.callers
		}
		mgr.mu.Unlock()
		if callers >= len(outcomes) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()

	if got := canaryCalls.Load(); got != 1 {
		t.Fatalf("concurrent summary canaries = %d, want 1 coalesced call", got)
	}

	outE1 := mgr.ObserveItemErrorForShape(context.Background(), gen, "ent-1", "entities", &stubHTTPStatusErr{provider: "google", status: http.StatusBadRequest})
	if outE1.Disposition != DispositionDefer400 {
		t.Fatalf("entities 1st 400 after summary confirmation = %v, want defer (not auto-confirmed by summary canary)", outE1.Disposition)
	}
	outE2 := mgr.ObserveItemErrorForShape(context.Background(), gen, "ent-2", "entities", &stubHTTPStatusErr{provider: "google", status: http.StatusBadRequest})
	if outE2.Disposition != DispositionOperatorAction || len(outE2.ConfirmedItems) != 0 {
		t.Fatalf("entities systemic 400 = %+v, want operator_action with 0 confirmed items", outE2)
	}
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("state = %v, want paused_operator_action", mgr.State())
	}
}

func TestManager_SharedAccountWakeupAndProbeGating(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	accounts := NewAccountCoordinator()
	cred := CredentialRef("shared-key")

	var enrichProbes atomic.Int32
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
		Jitter:       func(d time.Duration) time.Duration { return d },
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
		Jitter:       func(d time.Duration) time.Duration { return d },
		Accounts:     accounts,
		Probe: func(context.Context) error {
			enrichProbes.Add(1)
			return nil
		},
	})
	embedMgr.Start(context.Background())
	enrichMgr.Start(context.Background())
	defer embedMgr.Stop()
	defer enrichMgr.Stop()

	embedMgr.ObserveItemError(context.Background(), embedMgr.AdmissionEpoch(), "e1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusTooManyRequests, retryAfter: 30 * time.Second, hasRetryAfter: true,
	})

	if enrichMgr.State() != StateThrottled {
		t.Fatalf("enrich state = %v, want throttled via shared account", enrichMgr.State())
	}

	readyDone := make(chan error, 1)
	go func() {
		readyDone <- enrichMgr.WaitUntilReady(context.Background())
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && clk.ActiveTimerCount() < 2 {
		time.Sleep(time.Millisecond)
	}
	enrichCycleBeforeClear := enrichMgr.SupervisorCycle()
	clk.Advance(30 * time.Second)

	select {
	case err := <-readyDone:
		if err != nil {
			t.Fatalf("WaitUntilReady returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("enrich WaitUntilReady stranded after shared account 429 expired")
	}
	if err := embedMgr.WaitUntilReady(context.Background()); err != nil {
		t.Fatalf("embed WaitUntilReady after 429 expired: %v", err)
	}
	if err := embedMgr.WaitIdle(context.Background()); err != nil {
		t.Fatalf("embed WaitIdle after 429 expired: %v", err)
	}
	if err := enrichMgr.WaitSupervisorCycle(context.Background(), enrichCycleBeforeClear+1); err != nil {
		t.Fatalf("WaitSupervisorCycle after account clear: %v", err)
	}

	cycleBefore503 := enrichMgr.SupervisorCycle()
	enrichMgr.ObserveItemError(context.Background(), enrichMgr.AdmissionEpoch(), "x1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusServiceUnavailable,
	})
	if err := enrichMgr.WaitSupervisorCycle(context.Background(), cycleBefore503+1); err != nil {
		t.Fatalf("WaitSupervisorCycle after 503: %v", err)
	}
	cycleBefore402 := enrichMgr.SupervisorCycle()
	embedMgr.ObserveItemError(context.Background(), embedMgr.AdmissionEpoch(), "e2", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusPaymentRequired,
	})
	if err := enrichMgr.WaitSupervisorCycle(context.Background(), cycleBefore402+1); err != nil {
		t.Fatalf("WaitSupervisorCycle after sibling 402: %v", err)
	}
	if clk.ActiveTimerCount() != 0 {
		t.Fatalf("active timers after sibling 402 = %d, want 0", clk.ActiveTimerCount())
	}

	for i := 0; i < 10; i++ {
		clk.Advance(time.Minute)
	}
	if err := enrichMgr.probeScheduled(context.Background(), enrichMgr.Generation()); err != nil {
		t.Fatalf("probeScheduled during sibling 402: %v", err)
	}
	if err := enrichMgr.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	if got := enrichProbes.Load(); got != 0 {
		t.Fatalf("enrich probed %d times during sibling 402 pause, want 0", got)
	}
}

func TestManager_OperatorPauseFencesLateSuccessAndPendingTimer(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var probeCalls atomic.Int32

	mgr := NewManager(ManagerConfig{
		Name:         "embed-openai",
		InitialState: StateHealthy,
		Clock:        clk,
		Jitter:       func(d time.Duration) time.Duration { return d },
		Probe: func(context.Context) error {
			probeCalls.Add(1)
			return nil
		},
	})
	mgr.Start(context.Background())
	defer mgr.Stop()

	if err := mgr.WaitSupervisorCycle(context.Background(), 1); err != nil {
		t.Fatalf("initial WaitSupervisorCycle: %v", err)
	}
	oldEpoch := mgr.AdmissionEpoch()
	oldGen := oldEpoch.StateEpoch
	cycleBefore503 := mgr.SupervisorCycle()
	mgr.ObserveItemError(context.Background(), oldEpoch, "item-1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusServiceUnavailable,
	})
	if err := mgr.WaitSupervisorCycle(context.Background(), cycleBefore503+1); err != nil {
		t.Fatalf("WaitSupervisorCycle after 503: %v", err)
	}
	if clk.ActiveTimerCount() == 0 {
		t.Fatal("expected armed backoff timer after 503")
	}

	cycleBefore401 := mgr.SupervisorCycle()
	mgr.ObserveItemError(context.Background(), oldEpoch, "item-2", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusUnauthorized,
	})
	if err := mgr.WaitSupervisorCycle(context.Background(), cycleBefore401+1); err != nil {
		t.Fatalf("WaitSupervisorCycle after 401: %v", err)
	}
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("state = %v, want paused_operator_action", mgr.State())
	}
	if mgr.Generation() <= oldGen {
		t.Fatalf("generation = %d, want bumped above %d on operator pause", mgr.Generation(), oldGen)
	}

	mgr.RecordSuccess(oldEpoch)
	mgr.RecordSuccess(mgr.AdmissionEpoch())
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("RecordSuccess cleared operator pause: state = %v", mgr.State())
	}

	clk.Advance(5 * time.Second)
	if err := mgr.probeScheduled(context.Background(), oldGen); err != nil {
		t.Fatalf("probeScheduled(oldGen): %v", err)
	}
	if err := mgr.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := probeCalls.Load(); got != 0 {
		t.Fatalf("pending timer probed %d times after operator pause, want 0", got)
	}
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("state after timer advance = %v, want paused_operator_action", mgr.State())
	}
}

func TestManager_PersistsPauseAndThrottleAcrossRestart(t *testing.T) {
	db, err := pebble.Open("provider-state-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	checkPersistedPauseAndThrottle(t, NewPebbleStateStore(db), func() {
		iter, err := db.NewIter(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer iter.Close()
		for iter.First(); iter.Valid(); iter.Next() {
			if strings.Contains(string(iter.Key()), "sk-super-secret-value") || strings.Contains(string(iter.Value()), "sk-super-secret-value") {
				t.Fatal("raw API secret leaked into persisted provider health store")
			}
		}
		if err := iter.Error(); err != nil {
			t.Fatal(err)
		}
	})
}

func checkPersistedPauseAndThrottle(t *testing.T, store StateStore, checkStorage func()) {
	t.Helper()
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	backend := BackendID{
		Endpoint:      "https://api.openai.com",
		CredentialRef: CredentialRef("sk-super-secret-value"),
		Model:         "text-embedding-3-small",
		Purpose:       "embed",
	}

	mgr1 := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      backend,
		InitialState: StateHealthy,
		Clock:        clk,
		StateStore:   store,
	})
	mgr1.ObserveItemError(context.Background(), mgr1.AdmissionEpoch(), "i1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusTooManyRequests, retryAfter: time.Hour, hasRetryAfter: true,
	})
	mgr1.Stop()

	clk.Advance(time.Minute)
	mgr2 := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      backend,
		InitialState: StateInitializing,
		Clock:        clk,
		StateStore:   store,
	})
	defer mgr2.Stop()
	if !mgr2.ShouldSkipStartupProbe() {
		t.Fatal("restarted manager inside 1h 429 window must skip startup probe")
	}
	if mgr2.State() != StateThrottled {
		t.Fatalf("restarted state = %v, want throttled", mgr2.State())
	}
	if got := mgr2.Status().RetryNotBefore.Sub(clk.Now()); got != 59*time.Minute {
		t.Fatalf("remaining throttle = %v, want 59m", got)
	}

	mgr2.ObserveItemError(context.Background(), mgr2.AdmissionEpoch(), "i2", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusPaymentRequired,
	})
	mgr2.Stop()

	checkStorage()

	mgr3 := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      backend,
		InitialState: StateInitializing,
		Clock:        clk,
		StateStore:   store,
		Probe:        func(context.Context) error { return nil },
	})
	defer mgr3.Stop()
	if !mgr3.ShouldSkipStartupProbe() || mgr3.State() != StatePausedOperatorAction {
		t.Fatalf("restarted 402 state = %v (skip=%v), want paused_operator_action and skip=true", mgr3.State(), mgr3.ShouldSkipStartupProbe())
	}

	newCredBackend := backend
	newCredBackend.CredentialRef = CredentialRef("sk-new-funded-key")
	mgrNewCred := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      newCredBackend,
		InitialState: StateInitializing,
		Clock:        clk,
		StateStore:   store,
	})
	defer mgrNewCred.Stop()
	if mgrNewCred.ShouldSkipStartupProbe() {
		t.Fatal("new credentials must not inherit old credential's persisted 402 pause")
	}

	if err := mgr3.Retry(context.Background()); !IsStateError(err) {
		t.Fatalf("explicit Retry before remaining 59m 429 deadline = %v, want StateError", err)
	}
	clk.Advance(59 * time.Minute)
	if err := mgr3.Retry(context.Background()); err != nil {
		t.Fatalf("explicit Retry after 429 deadline failed: %v", err)
	}
	mgr4 := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      backend,
		InitialState: StateInitializing,
		Clock:        clk,
		StateStore:   store,
	})
	defer mgr4.Stop()
	if mgr4.ShouldSkipStartupProbe() {
		t.Fatal("successful Retry must clear persisted pause across restart")
	}
}

func TestManager_StopCancelsAndDrainsExplicitRetry(t *testing.T) {
	probeEntered := make(chan struct{})
	probeExited := make(chan struct{})
	var eventsAfterStop atomic.Int32
	var stopped atomic.Bool

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		InitialState: StatePausedOperatorAction,
		Probe: func(ctx context.Context) error {
			close(probeEntered)
			<-ctx.Done()
			close(probeExited)
			return nil
		},
		OnStateChange: func(ev StateChangeEvent) {
			if stopped.Load() {
				eventsAfterStop.Add(1)
			}
		},
	})

	retryDone := make(chan error, 1)
	go func() {
		retryDone <- mgr.Retry(context.Background())
	}()

	<-probeEntered
	stopped.Store(true)
	mgr.Stop()

	select {
	case <-probeExited:
	default:
		t.Fatal("Stop returned before explicit Retry probe goroutine exited")
	}
	select {
	case <-retryDone:
	case <-time.After(time.Second):
		t.Fatal("explicit Retry did not return after Stop")
	}
	if got := eventsAfterStop.Load(); got != 0 {
		t.Fatalf("events published after Stop = %d, want 0", got)
	}
}

func TestManager_PerShape400Isolation_SystemicClassifyPlusItemSummary(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var shapesMu sync.Mutex
	var probedShapes []string

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		Backend:      BackendID{Endpoint: "https://api.openai.com", Model: "gpt-4o-mini", Purpose: "enrich"},
		InitialState: StateHealthy,
		Clock:        clk,
		CanaryWithShape: func(_ context.Context, shape string) error {
			shapesMu.Lock()
			probedShapes = append(probedShapes, shape)
			shapesMu.Unlock()
			if shape == "summary" {
				return nil
			}
			return &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest}
		},
	})
	defer mgr.Stop()

	gen := mgr.AdmissionEpoch()
	outC := mgr.ObserveItemErrorForShape(context.Background(), gen, "mem-1:4", "classification", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	if outC.Disposition != DispositionDefer400 || len(outC.ConfirmedItems) != 0 {
		t.Fatalf("classification 1st 400 = %+v, want defer with 0 confirmed", outC)
	}

	outS1 := mgr.ObserveItemErrorForShape(context.Background(), gen, "mem-1:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	if outS1.Disposition != DispositionDefer400 || len(outS1.ConfirmedItems) != 0 {
		t.Fatalf("summary 1st 400 after classification 400 = %+v, want defer with 0 confirmed", outS1)
	}

	if confirmed := mgr.RecordSuccess(gen); len(confirmed) != 0 {
		t.Fatalf("RecordSuccess confirmed pending 400s without matching synthetic canary: %v", confirmed)
	}

	outS2 := mgr.ObserveItemErrorForShape(context.Background(), gen, "mem-2:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	if outS2.Disposition != DispositionPermanentContent {
		t.Fatalf("summary 2nd distinct 400 = %+v, want permanent_content", outS2)
	}
	for _, item := range outS2.ConfirmedItems {
		if item == "mem-1:4" {
			t.Fatalf("summary canary wrongly confirmed pending classification item %q: %v", item, outS2.ConfirmedItems)
		}
	}
	if len(outS2.ConfirmedItems) != 2 {
		t.Fatalf("summary confirmed items = %v, want 2 summary items", outS2.ConfirmedItems)
	}

	flush := mgr.FlushPending400(context.Background(), gen)
	if flush.Disposition != DispositionOperatorAction {
		t.Fatalf("FlushPending400 disposition = %v, want operator_action for systemic classification 400", flush.Disposition)
	}
	for _, item := range flush.ConfirmedItems {
		if item == "mem-1:4" {
			t.Fatalf("systemic classification 400 must never be confirmed: %v", flush.ConfirmedItems)
		}
	}
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("manager state = %v, want paused_operator_action", mgr.State())
	}

	shapesMu.Lock()
	defer shapesMu.Unlock()
	sawSummary, sawClassify := false, false
	for _, s := range probedShapes {
		if s == "summary" {
			sawSummary = true
		}
		if s == "classification" {
			sawClassify = true
		}
	}
	if !sawSummary || !sawClassify {
		t.Fatalf("probed shapes = %v, want both summary and classification", probedShapes)
	}
}

func TestManager_SiblingProbeStartedBefore402CannotClearNewerAccountPause(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	accounts := NewAccountCoordinator()
	cred := CredentialRef("shared-key-epoch")

	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	var probeCount atomic.Int32

	embedMgr := NewManager(ManagerConfig{
		Name: "embed-openai",
		Backend: BackendID{
			Endpoint:      "https://api.openai.com",
			CredentialRef: cred,
			Model:         "text-embedding-3-small",
			Purpose:       "embed",
		},
		InitialState: StateDegradedTransient,
		Clock:        clk,
		Accounts:     accounts,
		Probe: func(context.Context) error {
			if probeCount.Add(1) == 1 {
				close(probeEntered)
				<-releaseProbe
			}
			return nil
		},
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

	probeDone := make(chan error, 1)
	go func() {
		probeDone <- embedMgr.Probe(context.Background())
	}()

	<-probeEntered
	enrichMgr.ObserveItemError(context.Background(), enrichMgr.AdmissionEpoch(), "item-1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusPaymentRequired,
	})
	if enrichMgr.State() != StatePausedOperatorAction {
		t.Fatalf("enrich state = %v, want paused_operator_action", enrichMgr.State())
	}

	close(releaseProbe)
	if err := <-probeDone; err != nil {
		t.Fatalf("sibling probe error = %v", err)
	}

	if embedMgr.State() != StatePausedOperatorAction {
		t.Fatalf("sibling probe started before 402 cleared account pause: embed state = %v", embedMgr.State())
	}
	if enrichMgr.State() != StatePausedOperatorAction {
		t.Fatalf("sibling probe started before 402 cleared account pause: enrich state = %v", enrichMgr.State())
	}

	if err := embedMgr.Retry(context.Background()); err != nil {
		t.Fatalf("explicit Retry after 402 failed: %v", err)
	}
	if embedMgr.State() != StateHealthy {
		t.Fatalf("embed state after post-402 Retry = %v, want healthy", embedMgr.State())
	}
}

func TestManager_LateBatchSuccessCannotErasePersisted429(t *testing.T) {
	db, err := pebble.Open("late-429-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := NewPebbleStateStore(db)
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	backend := BackendID{
		Endpoint:      "https://api.openai.com",
		CredentialRef: CredentialRef("sk-429-fence"),
		Model:         "text-embedding-3-small",
		Purpose:       "embed",
	}

	mgr1 := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      backend,
		InitialState: StateHealthy,
		Clock:        clk,
		StateStore:   store,
	})

	batchEpoch := mgr1.AdmissionEpoch()
	batchGen := batchEpoch.StateEpoch
	mgr1.ObserveItemError(context.Background(), batchEpoch, "q1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusTooManyRequests, retryAfter: time.Hour, hasRetryAfter: true,
	})
	if mgr1.Generation() <= batchGen {
		t.Fatalf("429 transition did not bump generation: got %d, want > %d", mgr1.Generation(), batchGen)
	}

	mgr1.RecordSuccess(batchEpoch)
	mgr1.RecordSuccess(mgr1.AdmissionEpoch())
	if mgr1.State() != StateThrottled {
		t.Fatalf("late RecordSuccess promoted throttled manager to %v", mgr1.State())
	}
	mgr1.Stop()

	clk.Advance(time.Minute)
	mgr2 := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      backend,
		InitialState: StateInitializing,
		Clock:        clk,
		StateStore:   store,
	})
	defer mgr2.Stop()
	if !mgr2.ShouldSkipStartupProbe() || mgr2.State() != StateThrottled {
		t.Fatalf("reopened manager lost persisted 429: state=%v skip=%v", mgr2.State(), mgr2.ShouldSkipStartupProbe())
	}
	if rem := mgr2.Status().RetryNotBefore.Sub(clk.Now()); rem != 59*time.Minute {
		t.Fatalf("remaining throttle after reopen = %v, want 59m", rem)
	}
}

type failingStateStore struct {
	loadErr   error
	saveErr   error
	deleteErr error
}

func (s *failingStateStore) Load(BackendID) (PersistedState, bool, error) {
	return PersistedState{}, false, s.loadErr
}
func (s *failingStateStore) Save(BackendID, PersistedState) error { return s.saveErr }
func (s *failingStateStore) Delete(BackendID) error               { return s.deleteErr }

func TestManager_StateStoreErrorsLoggedAndSurfaced(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	logs := &captureLogHandler{}
	fs := &failingStateStore{
		loadErr:   context.DeadlineExceeded,
		saveErr:   context.Canceled,
		deleteErr: context.DeadlineExceeded,
	}
	mgr := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      BackendID{Endpoint: "https://api.openai.com", Model: "m", Purpose: "embed"},
		InitialState: StateHealthy,
		Clock:        clk,
		StateStore:   fs,
		Logger:       slog.New(logs),
		Probe:        func(context.Context) error { return nil },
	})
	defer mgr.Stop()

	if mgr.Status().LastStoreError == "" {
		t.Fatal("load error was not surfaced in Status().LastStoreError")
	}
	if logs.countLevel(slog.LevelError) < 1 {
		t.Fatalf("load error was not logged at ERROR: count=%d", logs.countLevel(slog.LevelError))
	}

	mgr.ObserveItemError(context.Background(), mgr.AdmissionEpoch(), "i1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusTooManyRequests, retryAfter: time.Minute, hasRetryAfter: true,
	})
	if !strings.Contains(mgr.Status().LastStoreError, "canceled") {
		t.Fatalf("save error not surfaced: %q", mgr.Status().LastStoreError)
	}
	if logs.countLevel(slog.LevelError) < 2 {
		t.Fatalf("save error was not logged at ERROR: count=%d", logs.countLevel(slog.LevelError))
	}

	clk.Advance(time.Minute)
	if err := mgr.Probe(context.Background()); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if !strings.Contains(mgr.Status().LastStoreError, "deadline exceeded") {
		t.Fatalf("delete error not surfaced: %q", mgr.Status().LastStoreError)
	}
	if logs.countLevel(slog.LevelError) < 3 {
		t.Fatalf("delete error was not logged at ERROR: count=%d", logs.countLevel(slog.LevelError))
	}
}

func TestManager_400ConfirmationCacheClearedAcrossOutageRecovery(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var canaryCalls atomic.Int32
	var canaryShouldFail atomic.Bool

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		Backend:      BackendID{Endpoint: "https://api.openai.com", Model: "gpt-4o-mini", Purpose: "enrich"},
		InitialState: StateHealthy,
		Clock:        clk,
		Probe:        func(context.Context) error { return nil },
		CanaryWithShape: func(context.Context, string) error {
			canaryCalls.Add(1)
			if canaryShouldFail.Load() {
				return &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest}
			}
			return nil
		},
	})
	defer mgr.Stop()

	gen1 := mgr.AdmissionEpoch()
	out1 := mgr.ObserveItemErrorForShape(context.Background(), gen1, "m1:8", "summary:max_tokens=1024", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	if out1.Disposition != DispositionDefer400 {
		t.Fatalf("gen1 1st 400 = %v, want defer", out1.Disposition)
	}
	out2 := mgr.ObserveItemErrorForShape(context.Background(), gen1, "m2:8", "summary:max_tokens=1024", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	if out2.Disposition != DispositionPermanentContent || len(out2.ConfirmedItems) != 2 {
		t.Fatalf("gen1 2nd 400 = %+v, want confirmed 2 items", out2)
	}
	if got := canaryCalls.Load(); got != 1 {
		t.Fatalf("canaryCalls after gen1 confirmation = %d, want 1", got)
	}

	mgr.ObserveItemError(context.Background(), gen1, "auth-fail", &stubHTTPStatusErr{provider: "openai", status: http.StatusUnauthorized})
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("state after 401 = %v, want paused_operator_action", mgr.State())
	}
	if err := mgr.Retry(context.Background()); err != nil {
		t.Fatalf("Retry recovery: %v", err)
	}
	if mgr.State() != StateHealthy {
		t.Fatalf("state after Retry = %v, want healthy", mgr.State())
	}

	canaryShouldFail.Store(true)
	gen2 := mgr.AdmissionEpoch()
	if gen2.StateEpoch <= gen1.StateEpoch {
		t.Fatalf("generation after 401+recovery = %d, want > %d", gen2.StateEpoch, gen1.StateEpoch)
	}

	out3 := mgr.ObserveItemErrorForShape(context.Background(), gen2, "m3:8", "summary:max_tokens=1024", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	if out3.Disposition != DispositionDefer400 || len(out3.ConfirmedItems) != 0 {
		t.Fatalf("gen2 1st 400 reused gen1 confirmation cache: %+v", out3)
	}
	out4 := mgr.ObserveItemErrorForShape(context.Background(), gen2, "m4:8", "summary:max_tokens=1024", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	if out4.Disposition != DispositionOperatorAction || len(out4.ConfirmedItems) != 0 {
		t.Fatalf("gen2 2nd 400 = %+v, want operator_action with 0 confirmed", out4)
	}
	if got := canaryCalls.Load(); got != 2 {
		t.Fatalf("canaryCalls after gen2 = %d, want 2 (fresh canary required)", got)
	}
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("state after failed gen2 canary = %v, want paused_operator_action", mgr.State())
	}
}

func TestManager_Concurrent429MergesLongestDeadlineAndEscalatesTo402(t *testing.T) {
	t.Run("concurrent 10s then 3600s 429 persists 3600s and fences stale success", func(t *testing.T) {
		db, err := pebble.Open("merge-429-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		backend := BackendID{
			Endpoint:      "https://api.openai.com",
			CredentialRef: CredentialRef("sk-merge-429"),
			Model:         "text-embedding-3-small",
			Purpose:       "embed",
		}
		mgr := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      backend,
			InitialState: StateHealthy,
			Clock:        clk,
			StateStore:   store,
		})
		defer mgr.Stop()

		gen1, _, c1, err := mgr.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c1()
		gen2, _, c2, err := mgr.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c2()

		mgr.ObserveItemError(context.Background(), gen1, "a", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusTooManyRequests, retryAfter: 10 * time.Second, hasRetryAfter: true,
		})
		mgr.ObserveItemError(context.Background(), gen2, "b", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusTooManyRequests, retryAfter: time.Hour, hasRetryAfter: true,
		})

		mgr.RecordSuccess(gen1)
		if mgr.State() != StateThrottled {
			t.Fatalf("state = %v, want throttled", mgr.State())
		}
		if rem := mgr.Status().RetryNotBefore.Sub(clk.Now()); rem != time.Hour {
			t.Fatalf("live RetryNotBefore remaining = %v, want 1h", rem)
		}

		reopened := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      backend,
			InitialState: StateInitializing,
			Clock:        clk,
			StateStore:   store,
		})
		defer reopened.Stop()
		if rem := reopened.Status().RetryNotBefore.Sub(clk.Now()); rem != time.Hour {
			t.Fatalf("persisted RetryNotBefore remaining = %v, want 1h", rem)
		}
	})

	t.Run("concurrent 10s 429 then 402 escalates to operator pause and reverse does not downgrade", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		mgr := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      BackendID{Endpoint: "https://api.openai.com", CredentialRef: CredentialRef("sk-escalate"), Model: "m", Purpose: "embed"},
			InitialState: StateHealthy,
			Clock:        clk,
		})
		defer mgr.Stop()

		gen1, _, c1, err := mgr.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c1()
		gen2, _, c2, err := mgr.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c2()
		gen3, _, c3, err := mgr.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c3()

		mgr.ObserveItemError(context.Background(), gen1, "a", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusTooManyRequests, retryAfter: 10 * time.Second, hasRetryAfter: true,
		})
		mgr.ObserveItemError(context.Background(), gen2, "b", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusPaymentRequired,
		})
		if mgr.State() != StatePausedOperatorAction || mgr.Status().StatusCode != http.StatusPaymentRequired {
			t.Fatalf("state after concurrent 429->402 = (%v, %d), want (paused_operator_action, 402)", mgr.State(), mgr.Status().StatusCode)
		}

		mgr.ObserveItemError(context.Background(), gen3, "c", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusTooManyRequests, retryAfter: 5 * time.Minute, hasRetryAfter: true,
		})
		if mgr.State() != StatePausedOperatorAction {
			t.Fatalf("concurrent 429 downgraded paused_operator_action to %v", mgr.State())
		}

		mgr.RecordSuccess(gen1)
		if mgr.State() != StatePausedOperatorAction {
			t.Fatalf("stale RecordSuccess cleared operator pause: %v", mgr.State())
		}
	})
}

func TestManager_ExplicitRetryEnforces429DeadlineAndConsistentShared402Recovery(t *testing.T) {
	t.Run("shared 429 rejects explicit Retry before deadline without probing", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-shared-429-retry")
		var embedProbes, enrichProbes atomic.Int32

		embedMgr := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"},
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			Probe:        func(context.Context) error { embedProbes.Add(1); return nil },
		})
		enrichMgr := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"},
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			Probe:        func(context.Context) error { enrichProbes.Add(1); return nil },
		})
		defer embedMgr.Stop()
		defer enrichMgr.Stop()

		embedMgr.ObserveItemError(context.Background(), embedMgr.AdmissionEpoch(), "e1", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusTooManyRequests, retryAfter: time.Minute, hasRetryAfter: true,
		})

		err := enrichMgr.Retry(context.Background())
		var se *StateError
		if !IsStateError(err) || !errors.As(err, &se) || se.State != StateThrottled {
			t.Fatalf("enrich Retry during shared 429 = %v, want StateError(throttled)", err)
		}
		if enrichProbes.Load() != 0 || embedProbes.Load() != 0 {
			t.Fatalf("probes executed before 429 deadline: embed=%d enrich=%d", embedProbes.Load(), enrichProbes.Load())
		}
		if embedMgr.State() != StateThrottled || enrichMgr.State() != StateThrottled {
			t.Fatalf("states after rejected Retry: embed=%v enrich=%v, want both throttled", embedMgr.State(), enrichMgr.State())
		}

		clk.Advance(time.Minute)
		if err := enrichMgr.Retry(context.Background()); err != nil {
			t.Fatalf("enrich Retry after 429 deadline failed: %v", err)
		}
		if enrichProbes.Load() != 1 {
			t.Fatalf("enrich probe count after deadline = %d, want 1", enrichProbes.Load())
		}
	})

	t.Run("shared 402 recovery via sibling Retry restores both live managers and persisted Pebble state", func(t *testing.T) {
		db, err := pebble.Open("shared-402-recovery-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-shared-402-recovery")
		embedBackend := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}
		enrichBackend := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}

		embedMgr := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      embedBackend,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe:        func(context.Context) error { return nil },
		})
		enrichMgr := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      enrichBackend,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe:        func(context.Context) error { return nil },
		})
		defer embedMgr.Stop()
		defer enrichMgr.Stop()

		embedMgr.ObserveItemError(context.Background(), embedMgr.AdmissionEpoch(), "e1", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusPaymentRequired,
		})
		if embedMgr.State() != StatePausedOperatorAction || enrichMgr.State() != StatePausedOperatorAction {
			t.Fatalf("states after embed 402: embed=%v enrich=%v, want both paused_operator_action", embedMgr.State(), enrichMgr.State())
		}

		if err := enrichMgr.Retry(context.Background()); err != nil {
			t.Fatalf("enrich Retry after funding: %v", err)
		}
		if embedMgr.State() != StateHealthy || enrichMgr.State() != StateHealthy {
			t.Fatalf("live states after sibling Retry: embed=%v enrich=%v, want both healthy", embedMgr.State(), enrichMgr.State())
		}

		accountsAfterRestart := NewAccountCoordinator()
		embedRestarted := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      embedBackend,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accountsAfterRestart,
			StateStore:   store,
		})
		enrichRestarted := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      enrichBackend,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accountsAfterRestart,
			StateStore:   store,
		})
		defer embedRestarted.Stop()
		defer enrichRestarted.Stop()

		if embedRestarted.State() != StateHealthy || enrichRestarted.State() != StateHealthy {
			t.Fatalf("reconstructed states after restart: embed=%v enrich=%v, want both healthy", embedRestarted.State(), enrichRestarted.State())
		}
		if embedRestarted.ShouldSkipStartupProbe() || enrichRestarted.ShouldSkipStartupProbe() {
			t.Fatalf("reconstructed managers still skip startup probe: embed=%v enrich=%v", embedRestarted.ShouldSkipStartupProbe(), enrichRestarted.ShouldSkipStartupProbe())
		}
	})
}

func TestManager_400ConfirmationInvalidatedBySharedOutageAndInFlight503(t *testing.T) {
	t.Run("shared account 402 recovery invalidates healthy sibling 400 confirmation cache", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-r4-1-shared")
		var canaryCalls atomic.Int32
		var canaryShouldFail atomic.Bool

		enrichMgr := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"},
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			Probe:        func(context.Context) error { return nil },
			CanaryWithShape: func(context.Context, string) error {
				canaryCalls.Add(1)
				if canaryShouldFail.Load() {
					return &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest}
				}
				return nil
			},
		})
		embedMgr := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"},
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			Probe:        func(context.Context) error { return nil },
		})
		defer enrichMgr.Stop()
		defer embedMgr.Stop()

		gen := enrichMgr.AdmissionEpoch()
		out1 := enrichMgr.ObserveItemErrorForShape(context.Background(), gen, "m1:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
		if out1.Disposition != DispositionDefer400 {
			t.Fatalf("initial 1st 400 = %+v, want defer", out1)
		}
		out2 := enrichMgr.ObserveItemErrorForShape(context.Background(), gen, "m2:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
		if out2.Disposition != DispositionPermanentContent || len(out2.ConfirmedItems) != 2 {
			t.Fatalf("initial 2nd 400 = %+v, want permanent_content with 2 items", out2)
		}
		if got := canaryCalls.Load(); got != 1 {
			t.Fatalf("canaryCalls = %d, want 1", got)
		}

		embedMgr.ObserveItemError(context.Background(), embedMgr.AdmissionEpoch(), "e1", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusPaymentRequired,
		})
		if enrichMgr.State() != StatePausedOperatorAction {
			t.Fatalf("enrich state during shared 402 = %v, want paused_operator_action", enrichMgr.State())
		}
		if err := embedMgr.Retry(context.Background()); err != nil {
			t.Fatalf("embed Retry recovery: %v", err)
		}
		if enrichMgr.State() != StateHealthy {
			t.Fatalf("enrich state after shared recovery = %v, want healthy", enrichMgr.State())
		}

		canaryShouldFail.Store(true)
		genAfter := enrichMgr.AdmissionEpoch()
		out3 := enrichMgr.ObserveItemErrorForShape(context.Background(), genAfter, "m3:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
		if out3.Disposition != DispositionDefer400 || len(out3.ConfirmedItems) != 0 {
			t.Fatalf("post-outage 1st 400 reused stale confirmation cache: %+v", out3)
		}
		out4 := enrichMgr.ObserveItemErrorForShape(context.Background(), genAfter, "m4:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
		if out4.Disposition != DispositionOperatorAction || len(out4.ConfirmedItems) != 0 {
			t.Fatalf("post-outage 2nd 400 = %+v, want operator_action with 0 confirmed", out4)
		}
		if got := canaryCalls.Load(); got != 2 {
			t.Fatalf("canaryCalls after shared outage recovery = %d, want 2", got)
		}
		if enrichMgr.State() != StatePausedOperatorAction {
			t.Fatalf("enrich state after failed post-outage canary = %v, want paused_operator_action", enrichMgr.State())
		}
	})

	t.Run("in-flight successful canary discarded after 503 transient outage", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		canaryEntered := make(chan struct{})
		releaseCanary := make(chan struct{})
		var canaryCalls atomic.Int32

		mgr := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      BackendID{Endpoint: "https://api.openai.com", Model: "gpt-4o-mini", Purpose: "enrich"},
			InitialState: StateHealthy,
			Clock:        clk,
			Probe:        func(context.Context) error { return nil },
			CanaryWithShape: func(context.Context, string) error {
				if canaryCalls.Add(1) == 1 {
					close(canaryEntered)
					<-releaseCanary
				}
				return nil
			},
		})
		defer mgr.Stop()

		gen := mgr.AdmissionEpoch()
		out1 := mgr.ObserveItemErrorForShape(context.Background(), gen, "m1:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
		if out1.Disposition != DispositionDefer400 {
			t.Fatalf("1st 400 = %+v, want defer", out1)
		}

		done := make(chan ItemOutcome, 1)
		go func() {
			done <- mgr.ObserveItemErrorForShape(context.Background(), gen, "m2:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
		}()

		<-canaryEntered
		mgr.ObserveItemError(context.Background(), gen, "transient-1", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusServiceUnavailable,
		})
		if mgr.State() != StateDegradedTransient {
			t.Fatalf("state after 503 = %v, want degraded_transient", mgr.State())
		}

		close(releaseCanary)
		out2 := <-done
		if out2.Disposition == DispositionPermanentContent || len(out2.ConfirmedItems) != 0 {
			t.Fatalf("in-flight canary after 503 confirmed permanent rejection: %+v", out2)
		}
		if mgr.State() != StateDegradedTransient {
			t.Fatalf("state after released canary = %v, want degraded_transient", mgr.State())
		}

		clk.Advance(time.Minute)
		if err := mgr.Probe(context.Background()); err != nil {
			t.Fatalf("recovery Probe: %v", err)
		}
		if mgr.State() != StateHealthy {
			t.Fatalf("state after recovery = %v, want healthy", mgr.State())
		}
		out3 := mgr.ObserveItemErrorForShape(context.Background(), mgr.AdmissionEpoch(), "m3:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
		if out3.Disposition != DispositionDefer400 || len(out3.ConfirmedItems) != 0 {
			t.Fatalf("post-503 400 reused discarded canary cache: %+v", out3)
		}
	})
}

func TestManager_Expired429HalfOpenProbe503EntersTransientBackoff(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	loopCtx, cancelLoop := context.WithCancel(context.Background())
	defer cancelLoop()

	var probes atomic.Int32
	mgr := NewManager(ManagerConfig{
		Name:           "enrich-openai",
		Backend:        BackendID{Endpoint: "https://api.openai.com", Model: "gpt-4o-mini", Purpose: "enrich"},
		InitialState:   StateHealthy,
		Clock:          clk,
		Jitter:         func(d time.Duration) time.Duration { return d },
		InitialBackoff: 5 * time.Second,
		MaxBackoff:     time.Minute,
		Probe: func(context.Context) error {
			if probes.Add(1) >= 5 {
				cancelLoop()
			}
			return &stubHTTPStatusErr{provider: "openai", status: http.StatusServiceUnavailable}
		},
	})
	defer mgr.Stop()

	mgr.Start(loopCtx)
	if err := mgr.WaitSupervisorCycle(context.Background(), 1); err != nil {
		t.Fatal(err)
	}

	cycleBefore429 := mgr.SupervisorCycle()
	mgr.ObserveItemError(context.Background(), mgr.AdmissionEpoch(), "rl-1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusTooManyRequests, retryAfter: time.Hour, hasRetryAfter: true,
	})
	if err := mgr.WaitSupervisorCycle(context.Background(), cycleBefore429+1); err != nil {
		t.Fatal(err)
	}

	cycleAtTimer := mgr.SupervisorCycle()
	clk.Advance(time.Hour)
	if err := mgr.WaitSupervisorCycle(context.Background(), cycleAtTimer+1); err != nil {
		t.Fatal(err)
	}
	if err := mgr.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := probes.Load(); got != 1 {
		t.Fatalf("probe count after expired 429 returned 503 = %d, want 1", got)
	}
	if mgr.State() != StateDegradedTransient {
		t.Fatalf("state after failed half-open probe = %v, want degraded_transient", mgr.State())
	}
	if delay := mgr.Status().RetryNotBefore.Sub(clk.Now()); delay <= 0 {
		t.Fatalf("backoff delay after failed half-open probe = %v, want > 0", delay)
	}
}

func TestManager_ConcurrentCanary402EscalatesBehindActive429(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	canaryEntered := make(chan struct{})
	releaseCanary := make(chan struct{})

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		Backend:      BackendID{Endpoint: "https://api.openai.com", CredentialRef: CredentialRef("sk-r4-3"), Model: "gpt-4o-mini", Purpose: "enrich"},
		InitialState: StateHealthy,
		Clock:        clk,
		CanaryWithShape: func(context.Context, string) error {
			close(canaryEntered)
			<-releaseCanary
			return &stubHTTPStatusErr{provider: "openai", status: http.StatusPaymentRequired}
		},
	})
	defer mgr.Stop()

	gen := mgr.AdmissionEpoch()
	out1 := mgr.ObserveItemErrorForShape(context.Background(), gen, "m1:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	if out1.Disposition != DispositionDefer400 {
		t.Fatalf("1st 400 = %+v, want defer", out1)
	}

	done := make(chan ItemOutcome, 1)
	go func() {
		done <- mgr.ObserveItemErrorForShape(context.Background(), gen, "m2:8", "summary", &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest})
	}()

	<-canaryEntered
	mgr.ObserveItemError(context.Background(), gen, "other-item", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusTooManyRequests, retryAfter: 10 * time.Minute, hasRetryAfter: true,
	})
	if mgr.State() != StateThrottled {
		t.Fatalf("state after ordinary 429 = %v, want throttled", mgr.State())
	}

	close(releaseCanary)
	out2 := <-done
	if out2.Disposition != DispositionOperatorAction {
		t.Fatalf("canary 402 outcome = %+v, want operator_action", out2)
	}
	if mgr.State() != StatePausedOperatorAction || mgr.Status().StatusCode != http.StatusPaymentRequired {
		t.Fatalf("state after canary 402 behind 429 = (%v, %d), want (paused_operator_action, 402)", mgr.State(), mgr.Status().StatusCode)
	}
}

func TestManager_429And402OrthogonalAcrossMemoryAccountAndPebble(t *testing.T) {
	db, err := pebble.Open("orthogonal-429-402-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := NewPebbleStateStore(db)
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	accounts := NewAccountCoordinator()
	cred := CredentialRef("sk-r4-4-orthogonal")
	embedBackend := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}
	enrichBackend := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}

	var embedProbes, enrichProbes atomic.Int32
	embedMgr := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      embedBackend,
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     accounts,
		StateStore:   store,
		Probe:        func(context.Context) error { embedProbes.Add(1); return nil },
	})
	enrichMgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		Backend:      enrichBackend,
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     accounts,
		StateStore:   store,
		Probe:        func(context.Context) error { enrichProbes.Add(1); return nil },
	})
	defer embedMgr.Stop()
	defer enrichMgr.Stop()

	gen := embedMgr.AdmissionEpoch()
	embedMgr.ObserveItemError(context.Background(), gen, "e1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusTooManyRequests, retryAfter: time.Hour, hasRetryAfter: true,
	})
	embedMgr.ObserveItemError(context.Background(), gen, "e2", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusPaymentRequired,
	})

	if embedMgr.State() != StatePausedOperatorAction || embedMgr.Status().StatusCode != http.StatusPaymentRequired {
		t.Fatalf("embed status = %+v, want paused 402", embedMgr.Status())
	}
	if rem := embedMgr.Status().RetryNotBefore.Sub(clk.Now()); rem != time.Hour {
		t.Fatalf("live RetryNotBefore remaining after 429+402 = %v, want 1h", rem)
	}
	saved, ok, err := store.Load(embedBackend)
	if err != nil || !ok {
		t.Fatalf("store.Load(embedBackend) = (%+v, %v, %v), want present", saved, ok, err)
	}
	if saved.State != StatePausedOperatorAction || saved.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("persisted state = (%v, %d), want (paused_operator_action, 402)", saved.State, saved.StatusCode)
	}
	if rem := saved.RetryNotBefore.Sub(clk.Now()); rem != time.Hour {
		t.Fatalf("persisted RetryNotBefore remaining = %v, want 1h", rem)
	}

	retryErr := enrichMgr.Retry(context.Background())
	var se *StateError
	if !IsStateError(retryErr) || !errors.As(retryErr, &se) || se.State != StateThrottled || se.RetryAfter != time.Hour {
		t.Fatalf("sibling Retry during 402+429 = %v, want throttled StateError(1h)", retryErr)
	}
	if enrichProbes.Load() != 0 || embedProbes.Load() != 0 {
		t.Fatalf("probes sent while 429 deadline active: embed=%d enrich=%d", embedProbes.Load(), enrichProbes.Load())
	}

	reopenedAccounts := NewAccountCoordinator()
	reopened := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      embedBackend,
		InitialState: StateInitializing,
		Clock:        clk,
		Accounts:     reopenedAccounts,
		StateStore:   store,
		Probe:        func(context.Context) error { t.Error("unexpected probe before 429 deadline"); return nil },
	})
	defer reopened.Stop()
	if reopened.State() != StatePausedOperatorAction || reopened.Status().RetryNotBefore.Sub(clk.Now()) != time.Hour {
		t.Fatalf("reopened status = %+v, want paused_operator_action with 1h RetryNotBefore", reopened.Status())
	}
	if err := reopened.Retry(context.Background()); !IsStateError(err) {
		t.Fatalf("reopened immediate Retry = %v, want StateError", err)
	}

	embedMgr.RecordProbeOutcomeAtEpoch(embedMgr.Generation(), embedMgr.AccountEpoch(), nil)
	if embedMgr.State() != StateThrottled || enrichMgr.State() != StateThrottled {
		t.Fatalf("states after 402 recovery with future 429 remaining: embed=%v enrich=%v, want both throttled", embedMgr.State(), enrichMgr.State())
	}
	if rem := accounts.ThrottleRemaining(embedBackend.AccountKey(), clk.Now()); rem != time.Hour {
		t.Fatalf("account ThrottleRemaining after 402 recovery = %v, want 1h", rem)
	}
	if rem := embedMgr.Status().RetryNotBefore.Sub(clk.Now()); rem != time.Hour {
		t.Fatalf("embed RetryNotBefore after 402 recovery = %v, want 1h", rem)
	}
	savedAfter, ok, err := store.Load(embedBackend)
	if err != nil || !ok || savedAfter.State != StateThrottled || savedAfter.RetryNotBefore.Sub(clk.Now()) != time.Hour {
		t.Fatalf("persisted state after 402 recovery with future 429 = (%+v, ok=%v, err=%v), want throttled with 1h deadline", savedAfter, ok, err)
	}
	if err := enrichMgr.Retry(context.Background()); !IsStateError(err) || enrichProbes.Load() != 0 {
		t.Fatalf("sibling Retry after 402 clear still before 429 deadline = %v (probes=%d), want throttled with 0 probes", err, enrichProbes.Load())
	}
}

func TestManager_DelayedPauseClearedCannotDeleteNewer402FromPebble(t *testing.T) {
	db, err := pebble.Open("delayed-pause-clear-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := NewPebbleStateStore(db)
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	accounts := NewAccountCoordinator()
	cred := CredentialRef("sk-r4-5-delayed")
	backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}
	backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}

	mgrA := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      backendA,
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     accounts,
		StateStore:   store,
		Probe:        func(context.Context) error { return nil },
	})
	defer mgrA.Stop()

	delayEntered := make(chan struct{})
	releaseDelay := make(chan struct{})
	var notifyCount atomic.Int32
	unsubDelay := accounts.Register(backendA.AccountKey(), func() {
		if notifyCount.Add(1) == 2 {
			close(delayEntered)
			<-releaseDelay
		}
	})
	defer unsubDelay()

	mgrB := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		Backend:      backendB,
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     accounts,
		StateStore:   store,
		Probe:        func(context.Context) error { return nil },
	})
	defer mgrB.Stop()

	mgrA.ObserveItemError(context.Background(), mgrA.AdmissionEpoch(), "a1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusPaymentRequired,
	})
	if accounts.Epoch(backendA.AccountKey()) != 1 {
		t.Fatalf("epoch after initial 402 = %d, want 1", accounts.Epoch(backendA.AccountKey()))
	}

	retryDone := make(chan error, 1)
	go func() {
		retryDone <- mgrA.Retry(context.Background())
	}()

	<-delayEntered
	if accounts.Epoch(backendA.AccountKey()) != 2 {
		t.Fatalf("epoch during recovery clear = %d, want 2", accounts.Epoch(backendA.AccountKey()))
	}

	genB, _, cancelB, err := mgrB.Admit(context.Background())
	if err != nil {
		t.Fatalf("mgrB Admit after epoch 2 clear failed: %v", err)
	}
	cancelB()
	mgrB.ObserveItemError(context.Background(), genB, "b1", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusPaymentRequired,
	})
	if accounts.Epoch(backendB.AccountKey()) != 3 {
		t.Fatalf("epoch after newer 402 = %d, want 3", accounts.Epoch(backendB.AccountKey()))
	}

	close(releaseDelay)
	if err := <-retryDone; err != nil {
		t.Fatalf("mgrA Retry: %v", err)
	}

	if mgrB.State() != StatePausedOperatorAction {
		t.Fatalf("mgrB state after delayed epoch 2 clear = %v, want paused_operator_action", mgrB.State())
	}
	saved, ok, err := store.Load(backendB)
	if err != nil || !ok || saved.State != StatePausedOperatorAction || saved.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("Pebble 0x33 record for backendB = (%+v, ok=%v, err=%v), want paused 402 preserved", saved, ok, err)
	}

	reconstructed := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		Backend:      backendB,
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     NewAccountCoordinator(),
		StateStore:   store,
	})
	defer reconstructed.Stop()
	if reconstructed.State() != StatePausedOperatorAction || reconstructed.Status().StatusCode != http.StatusPaymentRequired {
		t.Fatalf("reconstructed mgrB status = %+v, want paused_operator_action (402)", reconstructed.Status())
	}
}

func TestManager_AccountEpochChangeDuringRetryReconcilesLiveAndPebble(t *testing.T) {
	t.Run("held flush canary 429 arriving during explicit retry keeps live and Pebble consistent", func(t *testing.T) {
		db, err := pebble.Open("r5-2-held-canary-429-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-r5-2-held-canary")
		backend := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}

		canaryEntered := make(chan struct{})
		releaseCanary := make(chan struct{})
		probeEntered := make(chan struct{})
		releaseProbe := make(chan struct{})
		var probeCalls atomic.Int32

		mgr := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      backend,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe: func(context.Context) error {
				if probeCalls.Add(1) == 1 {
					close(probeEntered)
					<-releaseProbe
				}
				return nil
			},
			CanaryWithShape: func(context.Context, string) error {
				close(canaryEntered)
				<-releaseCanary
				return &stubHTTPStatusErr{
					provider:      "openai",
					status:        http.StatusTooManyRequests,
					retryAfter:    time.Hour,
					hasRetryAfter: true,
				}
			},
		})
		defer mgr.Stop()

		gen := mgr.AdmissionEpoch()
		out := mgr.ObserveItemErrorForShape(context.Background(), gen, "m1:8", "summary", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusBadRequest,
		})
		if out.Disposition != DispositionDefer400 {
			t.Fatalf("defer 400 = %+v, want defer", out)
		}

		flushDone := make(chan ItemOutcome, 1)
		go func() {
			flushDone <- mgr.FlushPending400(context.Background(), gen)
		}()
		<-canaryEntered

		mgr.ObserveItemError(context.Background(), gen, "billing", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusPaymentRequired,
		})
		if mgr.State() != StatePausedOperatorAction {
			t.Fatalf("state after 402 = %v, want paused_operator_action", mgr.State())
		}

		retryDone := make(chan error, 1)
		go func() {
			retryDone <- mgr.Retry(context.Background())
		}()
		<-probeEntered

		close(releaseCanary)
		<-flushDone

		close(releaseProbe)
		if err := <-retryDone; err != nil {
			t.Fatalf("explicit Retry failed: %v", err)
		}

		reconstructed := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      backend,
			InitialState: StateInitializing,
			Clock:        clk,
			Accounts:     NewAccountCoordinator(),
			StateStore:   store,
			Probe:        func(context.Context) error { return nil },
		})
		defer reconstructed.Stop()

		if mgr.State() != StateThrottled {
			t.Fatalf("live manager state = %v, want throttled (402 cleared, 1h 429 retained)", mgr.State())
		}
		if reconstructed.State() != mgr.State() {
			t.Fatalf("live state %v diverged from Pebble state %v", mgr.State(), reconstructed.State())
		}
		if liveRem, diskRem := mgr.Status().RetryNotBefore.Sub(clk.Now()), reconstructed.Status().RetryNotBefore.Sub(clk.Now()); liveRem != time.Hour || diskRem != time.Hour {
			t.Fatalf("RetryNotBefore remaining: live=%v disk=%v, want both 1h", liveRem, diskRem)
		}

		clk.Advance(time.Hour)
		if err := mgr.probeScheduled(context.Background(), mgr.Generation()); err != nil {
			t.Fatalf("live scheduled probe after 1h: %v", err)
		}
		if err := reconstructed.probeScheduled(context.Background(), reconstructed.Generation()); err != nil {
			t.Fatalf("reconstructed scheduled probe after 1h: %v", err)
		}
		if mgr.State() != StateHealthy || reconstructed.State() != StateHealthy {
			t.Fatalf("post-expiry states: live=%v reconstructed=%v, want both healthy", mgr.State(), reconstructed.State())
		}
	})

	t.Run("sibling late 429 during explicit retry does not leave obsolete 402 in Pebble", func(t *testing.T) {
		db, err := pebble.Open("r5-2-sibling-429-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-r5-2-sibling-429")
		backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}
		backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}

		probeEntered := make(chan struct{})
		releaseProbe := make(chan struct{})
		var probeCalls atomic.Int32

		mgrA := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      backendA,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe: func(context.Context) error {
				if probeCalls.Add(1) == 1 {
					close(probeEntered)
					<-releaseProbe
				}
				return nil
			},
		})
		mgrB := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      backendB,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe:        func(context.Context) error { return nil },
		})
		defer mgrA.Stop()
		defer mgrB.Stop()

		mgrA.ObserveItemError(context.Background(), mgrA.AdmissionEpoch(), "a1", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusPaymentRequired,
		})

		retryDone := make(chan error, 1)
		go func() {
			retryDone <- mgrA.Retry(context.Background())
		}()
		<-probeEntered

		mgrB.ObserveItemError(context.Background(), mgrB.AdmissionEpoch(), "b1", &stubHTTPStatusErr{
			provider:      "openai",
			status:        http.StatusTooManyRequests,
			retryAfter:    time.Hour,
			hasRetryAfter: true,
		})

		close(releaseProbe)
		if err := <-retryDone; err != nil {
			t.Fatalf("mgrA Retry failed: %v", err)
		}

		if mgrA.State() != StateThrottled || mgrB.State() != StateThrottled {
			t.Fatalf("states while 429 active: mgrA=%v mgrB=%v, want both throttled", mgrA.State(), mgrB.State())
		}

		savedMid, okMid, errMid := store.Load(backendA)
		if errMid != nil || !okMid {
			t.Fatalf("store.Load(backendA) while sibling 429 active = (%+v, ok=%v, err=%v), want persisted throttle", savedMid, okMid, errMid)
		}
		if savedMid.State != StateThrottled || savedMid.RetryNotBefore.Sub(clk.Now()) != time.Hour {
			t.Fatalf("persisted backendA while sibling 429 active = %+v (rem=%v), want throttled for 1h", savedMid, savedMid.RetryNotBefore.Sub(clk.Now()))
		}

		for _, initState := range []State{StateHealthy, StateInitializing} {
			var reconProbes atomic.Int32
			reconA := NewManager(ManagerConfig{
				Name:         "embed-openai",
				Backend:      backendA,
				InitialState: initState,
				Clock:        clk,
				Accounts:     NewAccountCoordinator(),
				StateStore:   store,
				Probe: func(context.Context) error {
					reconProbes.Add(1)
					return nil
				},
			})
			if reconA.State() != StateThrottled {
				reconA.Stop()
				t.Fatalf("reconstructed solo A (init=%v) at 12:00 state = %v, want throttled", initState, reconA.State())
			}
			if rem := reconA.Status().RetryNotBefore.Sub(clk.Now()); rem != time.Hour {
				reconA.Stop()
				t.Fatalf("reconstructed solo A (init=%v) RetryNotBefore rem = %v, want 1h", initState, rem)
			}
			if _, _, _, admitErr := reconA.Admit(context.Background()); !IsStateError(admitErr) {
				reconA.Stop()
				t.Fatalf("reconstructed solo A (init=%v) Admit at 12:00 = %v, want StateError", initState, admitErr)
			}
			if probeErr := reconA.Probe(context.Background()); !IsStateError(probeErr) {
				reconA.Stop()
				t.Fatalf("reconstructed solo A (init=%v) Probe at 12:00 = %v, want StateError", initState, probeErr)
			}
			if reconProbes.Load() != 0 {
				reconA.Stop()
				t.Fatalf("reconstructed solo A (init=%v) sent %d probes at 12:00, want 0", initState, reconProbes.Load())
			}
			reconA.Stop()
		}

		clk.Advance(time.Hour)
		if err := mgrB.Retry(context.Background()); err != nil {
			t.Fatalf("mgrB Retry after expiry failed: %v", err)
		}
		if mgrA.State() != StateHealthy || mgrB.State() != StateHealthy {
			t.Fatalf("live states after sibling expiry retry: mgrA=%v mgrB=%v, want both healthy", mgrA.State(), mgrB.State())
		}

		reconstructedA := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      backendA,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     NewAccountCoordinator(),
			StateStore:   store,
		})
		defer reconstructedA.Stop()
		if reconstructedA.State() != StateHealthy {
			t.Fatalf("reconstructed mgrA restored obsolete state %v (status=%d), want healthy", reconstructedA.State(), reconstructedA.Status().StatusCode)
		}
	})

	t.Run("new 402 pause epoch superseding in-flight retry preserves pause in memory and Pebble", func(t *testing.T) {
		db, err := pebble.Open("r5-2-superseding-402-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-r5-2-new-402")
		backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}
		backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}

		probeEntered := make(chan struct{})
		releaseProbe := make(chan struct{})
		var probeCalls atomic.Int32

		mgrA := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      backendA,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe: func(context.Context) error {
				if probeCalls.Add(1) == 1 {
					close(probeEntered)
					<-releaseProbe
				}
				return nil
			},
		})
		mgrB := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      backendB,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe:        func(context.Context) error { return nil },
		})
		defer mgrA.Stop()
		defer mgrB.Stop()

		mgrA.ObserveItemError(context.Background(), mgrA.AdmissionEpoch(), "a1", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusPaymentRequired,
		})

		retryDone := make(chan error, 1)
		go func() {
			retryDone <- mgrA.Retry(context.Background())
		}()
		<-probeEntered

		mgrB.ObserveItemError(context.Background(), mgrB.AdmissionEpoch(), "b-new-402", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusPaymentRequired,
		})

		close(releaseProbe)
		if err := <-retryDone; err != nil {
			t.Fatalf("mgrA Retry failed: %v", err)
		}

		if mgrA.State() != StatePausedOperatorAction || mgrB.State() != StatePausedOperatorAction {
			t.Fatalf("live states after superseded retry: mgrA=%v mgrB=%v, want both paused_operator_action", mgrA.State(), mgrB.State())
		}
		reconstructedA := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      backendA,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     NewAccountCoordinator(),
			StateStore:   store,
		})
		defer reconstructedA.Stop()
		if reconstructedA.State() != StatePausedOperatorAction || reconstructedA.Status().StatusCode != http.StatusPaymentRequired {
			t.Fatalf("reconstructed mgrA status = %+v, want paused 402 preserved", reconstructedA.Status())
		}

		if err := mgrB.Retry(context.Background()); err != nil {
			t.Fatalf("mgrB Retry clearing newer pause epoch failed: %v", err)
		}
		if mgrA.State() != StateHealthy || mgrB.State() != StateHealthy {
			t.Fatalf("states after matching clear: mgrA=%v mgrB=%v, want both healthy", mgrA.State(), mgrB.State())
		}
		reconstructedAfterClear := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      backendA,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     NewAccountCoordinator(),
			StateStore:   store,
		})
		defer reconstructedAfterClear.Stop()
		if reconstructedAfterClear.State() != StateHealthy {
			t.Fatalf("reconstructed mgrA after matching clear = %v, want healthy", reconstructedAfterClear.State())
		}
	})
}

func TestManager_CoalescedCanary429And402AppliedOnceAcross200Waiters(t *testing.T) {
	t.Run("200 waiters on single coalesced 429 advance generation once and share 1s delay", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		canaryEntered := make(chan struct{})
		releaseCanary := make(chan struct{})
		var canaryCalls atomic.Int32

		mgr := NewManager(ManagerConfig{
			Name:           "enrich-openai",
			Backend:        BackendID{Endpoint: "https://api.openai.com", CredentialRef: CredentialRef("sk-r5-3-429"), Model: "gpt-4o-mini", Purpose: "enrich"},
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			CanaryWithShape: func(context.Context, string) error {
				if canaryCalls.Add(1) == 1 {
					close(canaryEntered)
				}
				<-releaseCanary
				return &stubHTTPStatusErr{provider: "openai", status: http.StatusTooManyRequests}
			},
		})
		defer mgr.Stop()

		gen := mgr.AdmissionEpoch()
		out := mgr.ObserveItemErrorForShape(context.Background(), gen, "m1:8", "summary", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusBadRequest,
		})
		if out.Disposition != DispositionDefer400 {
			t.Fatalf("initial 400 = %+v, want defer", out)
		}

		const waiters = 200
		outcomes := make([]ItemOutcome, waiters)
		var wg sync.WaitGroup
		for i := range waiters {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				outcomes[idx] = mgr.FlushPending400(context.Background(), gen)
			}(i)
		}

		<-canaryEntered
		ck := mgr.canaryKeyLocked(gen, "summary")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mgr.mu.Lock()
			f := mgr.inFlightCanary[ck]
			n := 0
			if f != nil {
				n = f.callers
			}
			mgr.mu.Unlock()
			if n >= waiters {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseCanary)
		wg.Wait()

		if got := canaryCalls.Load(); got != 1 {
			t.Fatalf("canaryCalls = %d, want 1", got)
		}
		if got := mgr.Generation(); got != 2 {
			t.Fatalf("generation after 1 coalesced 429 = %d, want 2", got)
		}
		if got := mgr.Status().RetryNotBefore.Sub(clk.Now()); got != time.Second {
			t.Fatalf("RetryNotBefore remaining = %v, want 1s", got)
		}
		for i, o := range outcomes {
			if o.Disposition != DispositionRateLimited || o.Classification.RetryAfter != time.Second {
				t.Fatalf("waiter %d outcome = (%v, delay=%v), want (rate_limited, 1s)", i, o.Disposition, o.Classification.RetryAfter)
			}
		}
	})

	t.Run("200 waiters on single coalesced 402 record exactly one pause epoch", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		backend := BackendID{Endpoint: "https://api.openai.com", CredentialRef: CredentialRef("sk-r5-3-402"), Model: "gpt-4o-mini", Purpose: "enrich"}
		canaryEntered := make(chan struct{})
		releaseCanary := make(chan struct{})
		var canaryCalls atomic.Int32

		mgr := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      backend,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			CanaryWithShape: func(context.Context, string) error {
				if canaryCalls.Add(1) == 1 {
					close(canaryEntered)
				}
				<-releaseCanary
				return &stubHTTPStatusErr{provider: "openai", status: http.StatusPaymentRequired}
			},
		})
		defer mgr.Stop()

		gen := mgr.AdmissionEpoch()
		out := mgr.ObserveItemErrorForShape(context.Background(), gen, "m1:8", "summary", &stubHTTPStatusErr{
			provider: "openai", status: http.StatusBadRequest,
		})
		if out.Disposition != DispositionDefer400 {
			t.Fatalf("initial 400 = %+v, want defer", out)
		}

		const waiters = 200
		outcomes := make([]ItemOutcome, waiters)
		var wg sync.WaitGroup
		for i := range waiters {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				outcomes[idx] = mgr.FlushPending400(context.Background(), gen)
			}(i)
		}

		<-canaryEntered
		ck := mgr.canaryKeyLocked(gen, "summary")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mgr.mu.Lock()
			f := mgr.inFlightCanary[ck]
			n := 0
			if f != nil {
				n = f.callers
			}
			mgr.mu.Unlock()
			if n >= waiters {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseCanary)
		wg.Wait()

		if got := canaryCalls.Load(); got != 1 {
			t.Fatalf("canaryCalls = %d, want 1", got)
		}
		if got := mgr.Generation(); got != 2 {
			t.Fatalf("generation after 1 coalesced 402 = %d, want 2", got)
		}
		paused, pauseEpoch := accounts.PauseEpoch(backend.AccountKey())
		if !paused || pauseEpoch != 1 {
			t.Fatalf("account PauseEpoch = (paused=%v, epoch=%d), want (true, 1)", paused, pauseEpoch)
		}
		for i, o := range outcomes {
			if o.Disposition != DispositionOperatorAction || o.Classification.StatusCode != http.StatusPaymentRequired {
				t.Fatalf("waiter %d outcome = %+v, want operator_action 402", i, o)
			}
		}
	})
}

func TestManager_StaleFlushPreservesCurrentEpochPending400(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	var canaryCalls atomic.Int32

	mgr := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		Backend:      BackendID{Endpoint: "https://api.openai.com", Model: "gpt-4o-mini", Purpose: "enrich"},
		InitialState: StateHealthy,
		Clock:        clk,
		Probe:        func(context.Context) error { return nil },
		CanaryWithShape: func(context.Context, string) error {
			canaryCalls.Add(1)
			return &stubHTTPStatusErr{provider: "openai", status: http.StatusBadRequest}
		},
	})
	defer mgr.Stop()

	staleEpoch := mgr.AdmissionEpoch()
	mgr.ObserveItemError(context.Background(), staleEpoch, "auth", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusUnauthorized,
	})
	if err := mgr.Retry(context.Background()); err != nil {
		t.Fatalf("recovery Retry: %v", err)
	}
	curEpoch := mgr.AdmissionEpoch()
	if curEpoch.StateEpoch != 3 {
		t.Fatalf("current generation = %d, want 3", curEpoch.StateEpoch)
	}

	out := mgr.ObserveItemErrorForShape(context.Background(), curEpoch, "m1:8", "summary", &stubHTTPStatusErr{
		provider: "openai", status: http.StatusBadRequest,
	})
	if out.Disposition != DispositionDefer400 {
		t.Fatalf("queue in gen 3 = %+v, want defer", out)
	}

	_ = mgr.FlushPending400(context.Background(), staleEpoch)

	if got := mgr.Status().Consecutive400s; got != 1 {
		t.Fatalf("pending 400 count after stale flush = %d, want 1 preserved", got)
	}

	flush := mgr.FlushPending400(context.Background(), curEpoch)
	if flush.Disposition != DispositionOperatorAction {
		t.Fatalf("current flush disposition = %v, want operator_action", flush.Disposition)
	}
	if got := canaryCalls.Load(); got != 1 {
		t.Fatalf("canaryCalls = %d, want 1", got)
	}
	if mgr.State() != StatePausedOperatorAction {
		t.Fatalf("state after canary 400 = %v, want paused_operator_action", mgr.State())
	}
}

func TestManager_Overlapping429And503PreserveLongestProviderRetryAfter(t *testing.T) {
	runOverlap := func(t *testing.T, first503 bool) {
		t.Helper()
		db, err := pebble.Open("r6-4-overlap-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		var probes atomic.Int32
		backend := BackendID{
			Endpoint:      "https://api.openai.com",
			CredentialRef: CredentialRef("sk-r6-4"),
			Model:         "gpt-4o-mini",
			Purpose:       "enrich",
		}
		mgr := NewManager(ManagerConfig{
			Name:           "enrich-openai",
			Backend:        backend,
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			StateStore:     store,
			Probe: func(context.Context) error {
				probes.Add(1)
				return nil
			},
		})
		defer mgr.Stop()

		epoch := mgr.AdmissionEpoch()
		err429 := &stubHTTPStatusErr{
			provider:      "openai",
			status:        http.StatusTooManyRequests,
			retryAfter:    time.Minute,
			hasRetryAfter: true,
		}
		err503 := &stubHTTPStatusErr{
			provider:      "openai",
			status:        http.StatusServiceUnavailable,
			retryAfter:    time.Hour,
			hasRetryAfter: true,
		}

		var secondOut ItemOutcome
		if first503 {
			mgr.ObserveItemError(context.Background(), epoch, "e503", err503)
			secondOut = mgr.ObserveItemError(context.Background(), epoch, "e429", err429)
		} else {
			mgr.ObserveItemError(context.Background(), epoch, "e429", err429)
			secondOut = mgr.ObserveItemError(context.Background(), epoch, "e503", err503)
		}

		if mgr.State() != StateThrottled {
			t.Fatalf("state = %v, want throttled", mgr.State())
		}
		if rem := mgr.Status().RetryNotBefore.Sub(clk.Now()); rem != time.Hour {
			t.Fatalf("Status().RetryNotBefore remaining = %v, want 1h", rem)
		}
		if secondOut.Classification.RetryAfter != time.Hour {
			t.Fatalf("second outcome RetryAfter = %v, want 1h", secondOut.Classification.RetryAfter)
		}
		saved, ok, err := store.Load(backend)
		if err != nil || !ok || saved.State != StateThrottled || saved.RetryNotBefore.Sub(clk.Now()) != time.Hour {
			t.Fatalf("persisted state = (%+v, ok=%v, err=%v), want throttled with 1h deadline", saved, ok, err)
		}

		clk.Advance(time.Minute)
		retryErr := mgr.Retry(context.Background())
		var se *StateError
		if !errors.As(retryErr, &se) {
			t.Fatalf("explicit Retry at 12:01 err = %v, want *StateError", retryErr)
		}
		if se.RetryAfter != 59*time.Minute {
			t.Fatalf("explicit Retry at 12:01 RetryAfter = %v, want 59m", se.RetryAfter)
		}
		if got := probes.Load(); got != 0 {
			t.Fatalf("explicit Retry at 12:01 sent %d probes, want 0", got)
		}

		clk.Advance(59 * time.Minute)
		if err := mgr.Retry(context.Background()); err != nil {
			t.Fatalf("explicit Retry at 13:00 failed: %v", err)
		}
		if got := probes.Load(); got != 1 {
			t.Fatalf("probe count at 13:00 = %d, want 1", got)
		}
		if mgr.State() != StateHealthy {
			t.Fatalf("state after 13:00 recovery = %v, want healthy", mgr.State())
		}
	}

	t.Run("60s 429 then 3600s 503 preserves 3600s deadline", func(t *testing.T) {
		runOverlap(t, false)
	})
	t.Run("3600s 503 then 60s 429 preserves 3600s deadline", func(t *testing.T) {
		runOverlap(t, true)
	})
	t.Run("un-headered local 503 backoff still permits explicit Retry", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		var probes atomic.Int32
		mgr := NewManager(ManagerConfig{
			Name:           "enrich-openai",
			Backend:        BackendID{Endpoint: "https://api.openai.com", Model: "gpt-4o-mini", Purpose: "enrich"},
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			InitialBackoff: 30 * time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe: func(context.Context) error {
				probes.Add(1)
				return nil
			},
		})
		defer mgr.Stop()

		mgr.ObserveItemError(context.Background(), mgr.AdmissionEpoch(), "e503-local", &stubHTTPStatusErr{
			provider: "openai",
			status:   http.StatusServiceUnavailable,
		})
		if mgr.State() != StateDegradedTransient {
			t.Fatalf("state = %v, want degraded_transient", mgr.State())
		}
		if rem := mgr.Status().RetryNotBefore.Sub(clk.Now()); rem != 30*time.Second {
			t.Fatalf("local backoff remaining = %v, want 30s", rem)
		}
		if err := mgr.Retry(context.Background()); err != nil {
			t.Fatalf("explicit Retry past un-headered local 503 backoff failed: %v", err)
		}
		if got := probes.Load(); got != 1 {
			t.Fatalf("probe count = %d, want 1", got)
		}
		if mgr.State() != StateHealthy {
			t.Fatalf("state after explicit Retry = %v, want healthy", mgr.State())
		}
	})
}

func TestManager_SiblingClearedThrottleKeepsInFlightLocalProbeAuthoritative(t *testing.T) {
	t.Run("scheduled supervisor probe applies 1h 429 after sibling clears expired 60s 429", func(t *testing.T) {
		db, err := pebble.Open("r7-1-scheduled-probe-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-r7-1-scheduled")
		backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}
		backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}

		aProbeEntered := make(chan struct{})
		releaseAProbe := make(chan struct{})
		var releaseOnce sync.Once
		releaseA := func() { releaseOnce.Do(func() { close(releaseAProbe) }) }
		var aProbeCalls atomic.Int32

		mgrA := NewManager(ManagerConfig{
			Name:           "enrich-openai",
			Backend:        backendA,
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       accounts,
			StateStore:     store,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe: func(context.Context) error {
				if aProbeCalls.Add(1) == 1 {
					close(aProbeEntered)
					<-releaseAProbe
					return &stubHTTPStatusErr{
						provider:      "openai",
						status:        http.StatusTooManyRequests,
						retryAfter:    time.Hour,
						hasRetryAfter: true,
					}
				}
				return nil
			},
		})
		mgrB := NewManager(ManagerConfig{
			Name:           "embed-openai",
			Backend:        backendB,
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       accounts,
			StateStore:     store,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe: func(ctx context.Context) error {
				select {
				case <-aProbeEntered:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		})
		defer mgrA.Stop()
		defer mgrB.Stop()
		defer releaseA()

		epochA, _, cancelA, err := mgrA.Admit(context.Background())
		if err != nil {
			t.Fatalf("mgrA initial Admit: %v", err)
		}
		defer cancelA()
		epochB, _, cancelB, err := mgrB.Admit(context.Background())
		if err != nil {
			t.Fatalf("mgrB initial Admit: %v", err)
		}
		defer cancelB()

		err60 := &stubHTTPStatusErr{
			provider:      "openai",
			status:        http.StatusTooManyRequests,
			retryAfter:    time.Minute,
			hasRetryAfter: true,
		}
		mgrA.ObserveItemError(context.Background(), epochA, "a1", err60)
		mgrB.ObserveItemError(context.Background(), epochB, "b1", err60)

		loopCtx, cancelLoop := context.WithCancel(context.Background())
		defer cancelLoop()
		mgrA.Start(loopCtx)
		mgrB.Start(loopCtx)

		waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelWait()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if clk.ActiveTimerCount() >= 2 && mgrA.SupervisorCycle() >= 1 && mgrB.SupervisorCycle() >= 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if clk.ActiveTimerCount() < 2 {
			t.Fatalf("active timers = %d, want 2", clk.ActiveTimerCount())
		}

		cleared := make(chan struct{})
		unsubscribe := accounts.Register(backendA.AccountKey(), func() { close(cleared) })
		defer unsubscribe()
		bCycleBefore := mgrB.SupervisorCycle()
		aCycleBefore := mgrA.SupervisorCycle()
		clk.Advance(time.Minute)

		select {
		case <-aProbeEntered:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for mgrA scheduled probe to start")
		}
		select {
		case <-cleared:
			unsubscribe()
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for mgrB to clear the throttle")
		}
		if err := mgrB.WaitSupervisorCycle(waitCtx, bCycleBefore+1); err != nil {
			t.Fatalf("wait mgrB recovery cycle: %v", err)
		}
		if err := mgrB.WaitIdle(waitCtx); err != nil {
			t.Fatalf("wait mgrB idle: %v", err)
		}
		if mgrB.State() != StateHealthy {
			t.Fatalf("mgrB state after recovery = %v, want healthy", mgrB.State())
		}

		if _, _, _, admitErr := mgrA.Admit(context.Background()); !IsStateError(admitErr) {
			t.Fatalf("mgrA admitted work while its local probe was still in flight: err=%v", admitErr)
		}
		if savedDuring, okDuring, errDuring := store.Load(backendA); errDuring != nil || !okDuring {
			t.Fatalf("mgrA Pebble record deleted while local probe in flight: (%+v, ok=%v, err=%v)", savedDuring, okDuring, errDuring)
		}

		releaseA()
		if err := mgrA.WaitSupervisorCycle(waitCtx, aCycleBefore+1); err != nil {
			t.Fatalf("wait mgrA post-probe cycle: %v", err)
		}
		if err := mgrA.WaitIdle(waitCtx); err != nil {
			t.Fatalf("wait mgrA idle: %v", err)
		}

		for _, tc := range []struct {
			name string
			mgr  *Manager
		}{
			{name: "mgrA", mgr: mgrA},
			{name: "mgrB", mgr: mgrB},
		} {
			_, _, _, admitErr := tc.mgr.Admit(context.Background())
			var se *StateError
			if !errors.As(admitErr, &se) {
				t.Fatalf("%s Admit after A's 1h 429 = %v, want *StateError", tc.name, admitErr)
			}
			if se.State != StateThrottled || se.RetryAfter != time.Hour {
				t.Fatalf("%s Admit error = (state=%v retry=%v), want (throttled, 1h)", tc.name, se.State, se.RetryAfter)
			}
		}

		savedAfter, okAfter, errAfter := store.Load(backendA)
		if errAfter != nil || !okAfter {
			t.Fatalf("store.Load(backendA) after 1h 429 = (%+v, ok=%v, err=%v), want persisted 1h throttle", savedAfter, okAfter, errAfter)
		}
		if savedAfter.State != StateThrottled || savedAfter.RetryNotBefore.Sub(clk.Now()) != time.Hour || savedAfter.RateLimitUntil.Sub(clk.Now()) != time.Hour {
			t.Fatalf("persisted backendA = (%+v, rem=%v), want throttled for 1h", savedAfter, savedAfter.RetryNotBefore.Sub(clk.Now()))
		}
	})

	t.Run("canceled explicit retry honors deferred sibling throttle clear", func(t *testing.T) {
		db, err := pebble.Open("r7-1-canceled-retry-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-r7-1-canceled")
		backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}
		backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}

		aProbeEntered := make(chan struct{})
		mgrA := NewManager(ManagerConfig{
			Name:         "enrich-openai",
			Backend:      backendA,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe: func(ctx context.Context) error {
				close(aProbeEntered)
				<-ctx.Done()
				return ctx.Err()
			},
		})
		mgrB := NewManager(ManagerConfig{
			Name:         "embed-openai",
			Backend:      backendB,
			InitialState: StateHealthy,
			Clock:        clk,
			Accounts:     accounts,
			StateStore:   store,
			Probe:        func(context.Context) error { return nil },
		})
		defer mgrA.Stop()
		defer mgrB.Stop()

		err60 := &stubHTTPStatusErr{provider: "openai", status: http.StatusTooManyRequests, retryAfter: time.Minute, hasRetryAfter: true}
		mgrA.ObserveItemError(context.Background(), mgrA.AdmissionEpoch(), "a1", err60)
		mgrB.ObserveItemError(context.Background(), mgrB.AdmissionEpoch(), "b1", err60)
		clk.Advance(time.Minute)

		probeCtx, cancelProbe := context.WithCancel(context.Background())
		retryDone := make(chan error, 1)
		go func() {
			retryDone <- mgrA.Retry(probeCtx)
		}()
		<-aProbeEntered

		if err := mgrB.Retry(context.Background()); err != nil {
			t.Fatalf("mgrB Retry: %v", err)
		}
		if _, _, _, admitErr := mgrA.Admit(context.Background()); !IsStateError(admitErr) {
			t.Fatalf("mgrA admitted work while probe still active: %v", admitErr)
		}

		cancelProbe()
		if err := <-retryDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled mgrA Retry err = %v, want context.Canceled", err)
		}
		if mgrA.State() != StateHealthy {
			t.Fatalf("mgrA state after canceled probe with deferred sibling clear = %v, want healthy", mgrA.State())
		}
		if saved, ok, err := store.Load(backendA); err != nil || ok {
			t.Fatalf("Pebble record after deferred clear = (%+v, ok=%v, err=%v), want deleted", saved, ok, err)
		}
	})

	t.Run("explicit retry applies 402, 429, and 503 after sibling retry succeeds", func(t *testing.T) {
		cases := []struct {
			name       string
			probeErr   error
			wantAState State
			wantACode  int
			wantADelay time.Duration
			wantBState State
			wantBDelay time.Duration
		}{
			{
				name:       "402 pauses both managers",
				probeErr:   &stubHTTPStatusErr{provider: "openai", status: http.StatusPaymentRequired},
				wantAState: StatePausedOperatorAction,
				wantACode:  http.StatusPaymentRequired,
				wantBState: StatePausedOperatorAction,
			},
			{
				name: "3600s 429 throttles both managers",
				probeErr: &stubHTTPStatusErr{
					provider:      "openai",
					status:        http.StatusTooManyRequests,
					retryAfter:    time.Hour,
					hasRetryAfter: true,
				},
				wantAState: StateThrottled,
				wantACode:  http.StatusTooManyRequests,
				wantADelay: time.Hour,
				wantBState: StateThrottled,
				wantBDelay: time.Hour,
			},
			{
				name: "3600s 503 degrades only A",
				probeErr: &stubHTTPStatusErr{
					provider:      "openai",
					status:        http.StatusServiceUnavailable,
					retryAfter:    time.Hour,
					hasRetryAfter: true,
				},
				wantAState: StateDegradedTransient,
				wantACode:  http.StatusServiceUnavailable,
				wantADelay: time.Hour,
				wantBState: StateHealthy,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db, err := pebble.Open("r7-1-explicit-retry-test", &pebble.Options{FS: vfs.NewMem()})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()

				store := NewPebbleStateStore(db)
				clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
				accounts := NewAccountCoordinator()
				cred := CredentialRef("sk-r7-1-explicit-" + tc.name)
				backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}
				backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}

				aProbeEntered := make(chan struct{})
				releaseAProbe := make(chan struct{})
				var releaseOnce sync.Once
				releaseA := func() { releaseOnce.Do(func() { close(releaseAProbe) }) }

				mgrA := NewManager(ManagerConfig{
					Name:           "enrich-openai",
					Backend:        backendA,
					InitialState:   StateHealthy,
					Clock:          clk,
					Jitter:         func(d time.Duration) time.Duration { return d },
					Accounts:       accounts,
					StateStore:     store,
					InitialBackoff: time.Second,
					MaxBackoff:     2 * time.Minute,
					Probe: func(context.Context) error {
						close(aProbeEntered)
						<-releaseAProbe
						return tc.probeErr
					},
				})
				mgrB := NewManager(ManagerConfig{
					Name:           "embed-openai",
					Backend:        backendB,
					InitialState:   StateHealthy,
					Clock:          clk,
					Jitter:         func(d time.Duration) time.Duration { return d },
					Accounts:       accounts,
					StateStore:     store,
					InitialBackoff: time.Second,
					MaxBackoff:     2 * time.Minute,
					Probe:          func(context.Context) error { return nil },
				})
				defer mgrA.Stop()
				defer mgrB.Stop()
				defer releaseA()

				err60 := &stubHTTPStatusErr{
					provider:      "openai",
					status:        http.StatusTooManyRequests,
					retryAfter:    time.Minute,
					hasRetryAfter: true,
				}
				mgrA.ObserveItemError(context.Background(), mgrA.AdmissionEpoch(), "a1", err60)
				mgrB.ObserveItemError(context.Background(), mgrB.AdmissionEpoch(), "b1", err60)

				clk.Advance(time.Minute)

				retryDone := make(chan error, 1)
				go func() {
					retryDone <- mgrA.Retry(context.Background())
				}()

				select {
				case <-aProbeEntered:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for mgrA explicit Retry probe")
				}

				if err := mgrB.Retry(context.Background()); err != nil {
					t.Fatalf("mgrB explicit Retry: %v", err)
				}
				if mgrB.State() != StateHealthy {
					t.Fatalf("mgrB state after explicit Retry = %v, want healthy", mgrB.State())
				}

				if _, _, _, admitErr := mgrA.Admit(context.Background()); !IsStateError(admitErr) {
					t.Fatalf("mgrA admitted work while explicit Retry probe was in flight: err=%v", admitErr)
				}

				releaseA()
				if retryErr := <-retryDone; retryErr == nil {
					t.Fatalf("mgrA explicit Retry returned nil, want %v", tc.probeErr)
				}

				snapA := mgrA.Status()
				if snapA.State != tc.wantAState || snapA.StatusCode != tc.wantACode {
					t.Fatalf("mgrA status = (state=%v code=%d), want (%v, %d)", snapA.State, snapA.StatusCode, tc.wantAState, tc.wantACode)
				}
				if tc.wantADelay > 0 {
					if rem := snapA.RetryNotBefore.Sub(clk.Now()); rem != tc.wantADelay {
						t.Fatalf("mgrA RetryNotBefore remaining = %v, want %v", rem, tc.wantADelay)
					}
				}
				if _, _, _, admitErr := mgrA.Admit(context.Background()); !IsStateError(admitErr) {
					t.Fatalf("mgrA Admit after probe failure = %v, want StateError", admitErr)
				}

				savedA, okA, errA := store.Load(backendA)
				if errA != nil || !okA || savedA.State != tc.wantAState || savedA.StatusCode != tc.wantACode {
					t.Fatalf("store.Load(backendA) = (%+v, ok=%v, err=%v), want state=%v code=%d", savedA, okA, errA, tc.wantAState, tc.wantACode)
				}

				if mgrB.State() != tc.wantBState {
					t.Fatalf("mgrB state = %v, want %v", mgrB.State(), tc.wantBState)
				}
				if tc.wantBState == StateHealthy {
					_, _, cancelB, admitErr := mgrB.Admit(context.Background())
					if admitErr != nil {
						t.Fatalf("mgrB Admit = %v, want nil", admitErr)
					}
					cancelB()
				} else {
					_, _, _, admitErr := mgrB.Admit(context.Background())
					var se *StateError
					if !errors.As(admitErr, &se) || se.State != tc.wantBState {
						t.Fatalf("mgrB Admit = %v, want StateError(%v)", admitErr, tc.wantBState)
					}
					if tc.wantBDelay > 0 && se.RetryAfter != tc.wantBDelay {
						t.Fatalf("mgrB Admit RetryAfter = %v, want %v", se.RetryAfter, tc.wantBDelay)
					}
				}
			})
		}
	})
}

func TestManager_RestartKeepsBackend503SeparateFromAccount429(t *testing.T) {
	runOrder := func(t *testing.T, first503 bool) {
		t.Helper()
		db, err := pebble.Open("r7-2-restart-503-429-test", &pebble.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store := NewPebbleStateStore(db)
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-r7-2-separate")
		backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}
		backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}

		mgrA := NewManager(ManagerConfig{
			Name:           "enrich-openai",
			Backend:        backendA,
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       accounts,
			StateStore:     store,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe:          func(context.Context) error { return nil },
		})
		mgrB := NewManager(ManagerConfig{
			Name:           "embed-openai",
			Backend:        backendB,
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       accounts,
			StateStore:     store,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe:          func(context.Context) error { return nil },
		})
		defer mgrA.Stop()
		defer mgrB.Stop()

		epochA := mgrA.AdmissionEpoch()
		err429 := &stubHTTPStatusErr{
			provider:      "openai",
			status:        http.StatusTooManyRequests,
			retryAfter:    time.Minute,
			hasRetryAfter: true,
		}
		err503 := &stubHTTPStatusErr{
			provider:      "openai",
			status:        http.StatusServiceUnavailable,
			retryAfter:    time.Hour,
			hasRetryAfter: true,
		}
		if first503 {
			mgrA.ObserveItemError(context.Background(), epochA, "e503", err503)
			mgrA.ObserveItemError(context.Background(), epochA, "e429", err429)
		} else {
			mgrA.ObserveItemError(context.Background(), epochA, "e429", err429)
			mgrA.ObserveItemError(context.Background(), epochA, "e503", err503)
		}

		clk.Advance(30 * time.Second)

		midAccounts := NewAccountCoordinator()
		midA := NewManager(ManagerConfig{
			Name:           "enrich-openai",
			Backend:        backendA,
			InitialState:   StateInitializing,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       midAccounts,
			StateStore:     store,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe:          func(context.Context) error { return nil },
		})
		midB := NewManager(ManagerConfig{
			Name:           "embed-openai",
			Backend:        backendB,
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       midAccounts,
			StateStore:     store,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe:          func(context.Context) error { return nil },
		})
		if rem := midAccounts.ThrottleRemaining(backendB.AccountKey(), clk.Now()); rem != 30*time.Second {
			midA.Stop()
			midB.Stop()
			t.Fatalf("reconstructed at 12:00:30 AccountCoordinator ThrottleRemaining = %v, want 30s", rem)
		}
		var midSE *StateError
		if _, _, _, err := midA.Admit(context.Background()); !errors.As(err, &midSE) || midSE.RetryAfter != 59*time.Minute+30*time.Second {
			midA.Stop()
			midB.Stop()
			t.Fatalf("reconstructed A Admit at 12:00:30 = %v, want 59m30s", err)
		}
		if _, _, _, err := midB.Admit(context.Background()); !errors.As(err, &midSE) || midSE.RetryAfter != 30*time.Second {
			midA.Stop()
			midB.Stop()
			t.Fatalf("reconstructed B Admit at 12:00:30 = %v, want 30s", err)
		}
		midA.Stop()
		midB.Stop()

		clk.Advance(30 * time.Second)

		if rem := mgrA.Status().RetryNotBefore.Sub(clk.Now()); rem != 59*time.Minute {
			t.Fatalf("live mgrA RetryNotBefore remaining at 12:01 = %v, want 59m", rem)
		}
		if mgrA.State() != StateDegradedTransient {
			t.Fatalf("live mgrA state at 12:01 = %v, want degraded_transient", mgrA.State())
		}
		if _, _, cancelB, err := mgrB.Admit(context.Background()); err != nil {
			t.Fatalf("live mgrB Admit at 12:01 = %v, want nil", err)
		} else {
			cancelB()
		}

		freshAccounts := NewAccountCoordinator()
		var reconAProbes, reconBProbes atomic.Int32
		reconA := NewManager(ManagerConfig{
			Name:           "enrich-openai",
			Backend:        backendA,
			InitialState:   StateInitializing,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       freshAccounts,
			StateStore:     store,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe: func(context.Context) error {
				reconAProbes.Add(1)
				return nil
			},
		})
		reconB := NewManager(ManagerConfig{
			Name:           "embed-openai",
			Backend:        backendB,
			InitialState:   StateInitializing,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       freshAccounts,
			StateStore:     store,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
			Probe: func(context.Context) error {
				reconBProbes.Add(1)
				return nil
			},
		})
		defer reconA.Stop()
		defer reconB.Stop()

		if !reconA.ShouldSkipStartupProbe() {
			t.Fatalf("reconstructed A at 12:01 ShouldSkipStartupProbe = false, want true")
		}
		if reconA.State() != mgrA.State() {
			t.Fatalf("reconstructed A state = %v, live A state = %v, want match", reconA.State(), mgrA.State())
		}
		if rem := reconA.Status().RetryNotBefore.Sub(clk.Now()); rem != 59*time.Minute {
			t.Fatalf("reconstructed A RetryNotBefore remaining at 12:01 = %v, want 59m", rem)
		}
		var seA *StateError
		for range 1000 {
			if _, _, _, err := reconA.Admit(context.Background()); !errors.As(err, &seA) || seA.RetryAfter != 59*time.Minute {
				t.Fatalf("reconstructed A Admit at 12:01 = %v, want *StateError(59m)", err)
			}
			if err := reconA.Retry(context.Background()); !errors.As(err, &seA) || seA.RetryAfter != 59*time.Minute {
				t.Fatalf("reconstructed A Retry at 12:01 = %v, want *StateError(59m)", err)
			}
		}
		if reconAProbes.Load() != 0 {
			t.Fatalf("reconstructed A sent %d probes during 1000 retries at 12:01, want 0", reconAProbes.Load())
		}

		if rem := freshAccounts.ThrottleRemaining(backendB.AccountKey(), clk.Now()); rem != 0 {
			t.Fatalf("fresh AccountCoordinator ThrottleRemaining at 12:01 = %v, want 0", rem)
		}
		if reconB.ShouldSkipStartupProbe() {
			t.Fatalf("reconstructed B at 12:01 ShouldSkipStartupProbe = true, want false (503 leaked into shared throttle)")
		}
		if err := reconB.Probe(context.Background()); err != nil {
			t.Fatalf("reconstructed B startup probe at 12:01 = %v, want nil", err)
		}
		if reconBProbes.Load() != 1 {
			t.Fatalf("reconstructed B probe count = %d, want 1", reconBProbes.Load())
		}
		if reconB.State() != StateHealthy {
			t.Fatalf("reconstructed B state after startup probe = %v, want healthy", reconB.State())
		}
		for range 1000 {
			if _, _, cancelB, err := reconB.Admit(context.Background()); err != nil {
				t.Fatalf("reconstructed B Admit at 12:01 = %v, want nil", err)
			} else {
				cancelB()
			}
		}

		clk.Advance(59 * time.Minute)
		if err := reconA.Retry(context.Background()); err != nil {
			t.Fatalf("reconstructed A Retry at 13:00 = %v, want nil", err)
		}
		if reconAProbes.Load() != 1 || reconA.State() != StateHealthy {
			t.Fatalf("reconstructed A after 13:00 recovery = (probes=%d state=%v), want (1, healthy)", reconAProbes.Load(), reconA.State())
		}
		if savedAfter, okAfter, errAfter := store.Load(backendA); errAfter != nil || okAfter {
			t.Fatalf("Pebble record after 13:00 recovery = (%+v, ok=%v, err=%v), want deleted", savedAfter, okAfter, errAfter)
		}
	}

	t.Run("60s 429 then 3600s 503", func(t *testing.T) {
		runOrder(t, false)
	})
	t.Run("3600s 503 then 60s 429", func(t *testing.T) {
		runOrder(t, true)
	})
}

func TestManager_SharedAccountAdmitReportsLongestApplicableDeadline(t *testing.T) {
	runOrder := func(t *testing.T, first503 bool) {
		t.Helper()
		clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
		accounts := NewAccountCoordinator()
		cred := CredentialRef("sk-r7-3-admit")
		backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}
		backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}

		mgrA := NewManager(ManagerConfig{
			Name:           "enrich-openai",
			Backend:        backendA,
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       accounts,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
		})
		mgrB := NewManager(ManagerConfig{
			Name:           "embed-openai",
			Backend:        backendB,
			InitialState:   StateHealthy,
			Clock:          clk,
			Jitter:         func(d time.Duration) time.Duration { return d },
			Accounts:       accounts,
			InitialBackoff: time.Second,
			MaxBackoff:     2 * time.Minute,
		})
		defer mgrA.Stop()
		defer mgrB.Stop()

		epochA := mgrA.AdmissionEpoch()
		err429 := &stubHTTPStatusErr{
			provider:      "openai",
			status:        http.StatusTooManyRequests,
			retryAfter:    time.Minute,
			hasRetryAfter: true,
		}
		err503 := &stubHTTPStatusErr{
			provider:      "openai",
			status:        http.StatusServiceUnavailable,
			retryAfter:    time.Hour,
			hasRetryAfter: true,
		}
		if first503 {
			mgrA.ObserveItemError(context.Background(), epochA, "e503", err503)
			mgrA.ObserveItemError(context.Background(), epochA, "e429", err429)
		} else {
			mgrA.ObserveItemError(context.Background(), epochA, "e429", err429)
			mgrA.ObserveItemError(context.Background(), epochA, "e503", err503)
		}

		var seA, seB *StateError
		if _, _, _, err := mgrA.Admit(context.Background()); !errors.As(err, &seA) || seA.RetryAfter != time.Hour {
			t.Fatalf("mgrA Admit at 12:00 = %v, want *StateError with RetryAfter=1h", err)
		}
		if _, _, _, err := mgrB.Admit(context.Background()); !errors.As(err, &seB) || seB.RetryAfter != time.Minute {
			t.Fatalf("mgrB Admit at 12:00 = %v, want *StateError with RetryAfter=1m", err)
		}

		clk.Advance(time.Minute)

		if _, _, _, err := mgrA.Admit(context.Background()); !errors.As(err, &seA) || seA.RetryAfter != 59*time.Minute {
			t.Fatalf("mgrA Admit at 12:01 = %v, want *StateError with RetryAfter=59m", err)
		}
		if _, _, cancelB, err := mgrB.Admit(context.Background()); err != nil {
			t.Fatalf("mgrB Admit at 12:01 = %v, want nil", err)
		} else {
			cancelB()
		}
	}

	t.Run("60s 429 then 3600s 503", func(t *testing.T) {
		runOrder(t, false)
	})
	t.Run("3600s 503 then 60s 429", func(t *testing.T) {
		runOrder(t, true)
	})
}

func TestManager_Expired429Recovery503WithRetryAfterTransitionsToDegraded503(t *testing.T) {
	db, err := pebble.Open("r7-4-expired-429-503-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := NewPebbleStateStore(db)
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	accounts := NewAccountCoordinator()
	cred := CredentialRef("sk-r7-4-expired")
	backendA := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "gpt-4o-mini", Purpose: "enrich"}
	backendB := BackendID{Endpoint: "https://api.openai.com", CredentialRef: cred, Model: "text-embedding-3-small", Purpose: "embed"}

	mgrA := NewManager(ManagerConfig{
		Name:           "enrich-openai",
		Backend:        backendA,
		InitialState:   StateHealthy,
		Clock:          clk,
		Jitter:         func(d time.Duration) time.Duration { return d },
		Accounts:       accounts,
		StateStore:     store,
		InitialBackoff: time.Second,
		MaxBackoff:     2 * time.Minute,
		Probe: func(context.Context) error {
			return &stubHTTPStatusErr{
				provider:      "openai",
				status:        http.StatusServiceUnavailable,
				retryAfter:    time.Hour,
				hasRetryAfter: true,
			}
		},
	})
	mgrB := NewManager(ManagerConfig{
		Name:           "embed-openai",
		Backend:        backendB,
		InitialState:   StateHealthy,
		Clock:          clk,
		Jitter:         func(d time.Duration) time.Duration { return d },
		Accounts:       accounts,
		StateStore:     store,
		InitialBackoff: time.Second,
		MaxBackoff:     2 * time.Minute,
		Probe:          func(context.Context) error { return nil },
	})
	defer mgrA.Stop()
	defer mgrB.Stop()

	mgrA.ObserveItemError(context.Background(), mgrA.AdmissionEpoch(), "rl-1", &stubHTTPStatusErr{
		provider:      "openai",
		status:        http.StatusTooManyRequests,
		retryAfter:    time.Minute,
		hasRetryAfter: true,
	})
	if mgrA.State() != StateThrottled {
		t.Fatalf("mgrA state after 60s 429 = %v, want throttled", mgrA.State())
	}

	clk.Advance(time.Minute)
	wantDeadline := clk.Now().Add(time.Hour)

	if err := mgrA.Retry(context.Background()); err == nil {
		t.Fatal("mgrA recovery probe returned nil, want 503 error")
	}

	snapA := mgrA.Status()
	if snapA.State != StateDegradedTransient || snapA.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("mgrA live status = (state=%v code=%d), want (degraded_transient, 503)", snapA.State, snapA.StatusCode)
	}
	if !snapA.RetryNotBefore.Equal(wantDeadline) {
		t.Fatalf("mgrA live RetryNotBefore = %v, want %v", snapA.RetryNotBefore, wantDeadline)
	}

	savedA, okA, errA := store.Load(backendA)
	if errA != nil || !okA {
		t.Fatalf("store.Load(backendA) = (%+v, ok=%v, err=%v), want persisted degraded_transient 503", savedA, okA, errA)
	}
	if savedA.State != StateDegradedTransient || savedA.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("persisted backendA = (state=%v code=%d), want (degraded_transient, 503)", savedA.State, savedA.StatusCode)
	}
	if !savedA.RetryNotBefore.Equal(wantDeadline) || !savedA.ProviderRetryUntil.Equal(wantDeadline) || !savedA.RateLimitUntil.IsZero() {
		t.Fatalf("persisted backendA deadlines = (retry=%v rate=%v provider=%v), want (13:01, zero, 13:01)", savedA.RetryNotBefore, savedA.RateLimitUntil, savedA.ProviderRetryUntil)
	}

	if rem := accounts.ThrottleRemaining(backendB.AccountKey(), clk.Now()); rem != 0 {
		t.Fatalf("shared account ThrottleRemaining = %v, want 0", rem)
	}
	if mgrB.State() != StateHealthy {
		t.Fatalf("mgrB state = %v, want healthy", mgrB.State())
	}
	if _, _, cancelB, err := mgrB.Admit(context.Background()); err != nil {
		t.Fatalf("mgrB Admit = %v, want nil", err)
	} else {
		cancelB()
	}

	clk.Advance(time.Minute)
	freshAccounts := NewAccountCoordinator()
	reconA := NewManager(ManagerConfig{
		Name:         "enrich-openai",
		Backend:      backendA,
		InitialState: StateInitializing,
		Clock:        clk,
		Accounts:     freshAccounts,
		StateStore:   store,
	})
	reconB := NewManager(ManagerConfig{
		Name:         "embed-openai",
		Backend:      backendB,
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     freshAccounts,
		StateStore:   store,
	})
	defer reconA.Stop()
	defer reconB.Stop()

	reconSnapA := reconA.Status()
	if reconSnapA.State != StateDegradedTransient || reconSnapA.StatusCode != http.StatusServiceUnavailable || !reconSnapA.RetryNotBefore.Equal(wantDeadline) {
		t.Fatalf("reconstructed A status = %+v, want (degraded_transient, 503, %v)", reconSnapA, wantDeadline)
	}
	if !reconA.ShouldSkipStartupProbe() {
		t.Fatal("reconstructed A ShouldSkipStartupProbe = false, want true")
	}
	if reconB.ShouldSkipStartupProbe() || freshAccounts.ThrottleRemaining(backendB.AccountKey(), clk.Now()) != 0 {
		t.Fatalf("reconstructed B wrongly throttled after restart: skip=%v rem=%v", reconB.ShouldSkipStartupProbe(), freshAccounts.ThrottleRemaining(backendB.AccountKey(), clk.Now()))
	}
	if _, _, cancelB, err := reconB.Admit(context.Background()); err != nil {
		t.Fatalf("reconstructed B Admit = %v, want nil", err)
	} else {
		cancelB()
	}
}

func sharedProviderConfigs(clk Clock, store StateStore) (ManagerConfig, ManagerConfig) {
	a := ManagerConfig{
		Backend:      BackendID{Endpoint: "https://provider.example", CredentialRef: CredentialRef("test"), Model: "model-a", Purpose: "enrich"},
		InitialState: StateHealthy,
		Clock:        clk,
		Accounts:     NewAccountCoordinator(),
		StateStore:   store,
	}
	b := a
	b.Backend.Model, b.Backend.Purpose = "model-b", "embed"
	return a, b
}

func TestManager_DeferredPauseClearWithProbeFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		code         int
		delay        time.Duration
		newPause     bool
		wantA, wantB State
	}{
		{"transient", 503, time.Hour, false, StateDegradedTransient, StateHealthy},
		{"throttle", 429, time.Hour, false, StateThrottled, StateThrottled},
		{"local backoff", 503, 0, false, StateDegradedTransient, StateHealthy},
		{"superseding pause", 503, time.Hour, true, StatePausedOperatorAction, StatePausedOperatorAction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := pebble.Open("pause", &pebble.Options{FS: vfs.NewMem()})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			store := NewPebbleStateStore(db)
			clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
			cfgA, cfgB := sharedProviderConfigs(clk, store)
			b := NewManager(cfgB)
			defer b.Stop()
			failure := &stubHTTPStatusErr{status: tc.code, retryAfter: tc.delay, hasRetryAfter: tc.delay > 0}
			pause := &stubHTTPStatusErr{status: 402}
			firstProbe := true
			cfgA.Probe = func(ctx context.Context) error {
				if !firstProbe {
					return nil
				}
				firstProbe = false
				if err := b.Retry(ctx); err != nil {
					t.Errorf("sibling retry: %v", err)
				}
				if tc.newPause {
					b.ObserveItemError(ctx, b.AdmissionEpoch(), "new", pause)
				}
				return failure
			}
			a := NewManager(cfgA)
			defer a.Stop()
			epoch, _, cancel, err := a.Admit(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			a.ObserveItemError(t.Context(), epoch, "original", pause)
			var events []StateChangeEvent
			a.AddStateListener(func(ev StateChangeEvent) { events = append(events, ev) })
			if err := a.Retry(t.Context()); err != failure {
				t.Fatalf("retry: %v", err)
			}
			wantCode := tc.code
			if tc.newPause {
				wantCode = 402
			}
			if snap := a.Status(); snap.State != tc.wantA || snap.StatusCode != wantCode || b.State() != tc.wantB {
				t.Errorf("after retry A=%+v B=%+v", snap, b.Status())
			}
			if !tc.newPause && (len(events) != 1 || events[0].From != StatePausedOperatorAction || events[0].To != tc.wantA) {
				t.Errorf("expected one transition from paused to %v, got %+v", tc.wantA, events)
			}
			saved, ok, err := store.Load(cfgA.Backend)
			if err != nil || ok != (tc.delay > 0) || ok && (saved.State != tc.wantA || saved.StatusCode != wantCode || saved.RetryNotBefore.Sub(clk.Now()) != tc.delay) {
				t.Errorf("persisted A=%+v ok=%v err=%v", saved, ok, err)
			}
			clk.Advance(time.Hour)
			restartA, restartB := sharedProviderConfigs(clk, store)
			for _, cfg := range []ManagerConfig{restartA, restartB} {
				m := NewManager(cfg)
				defer m.Stop()
				if tc.newPause {
					if m.Status().StatusCode != 402 {
						t.Errorf("new pause lost: %+v", m.Status())
					}
				} else if m.State() != StateHealthy {
					t.Errorf("expired restriction restored: %+v", m.Status())
				}
			}
			if !tc.newPause {
				ctx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancelWait()
				a.Start(ctx)
				if err := a.WaitUntilReady(ctx); err != nil {
					t.Fatalf("automatic recovery at expiry: %v, status=%+v", err, a.Status())
				}
			}
		})
	}
}

func TestManager_SharedPauseGatesRecoveryProbe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result error
		want   State
	}{
		{"success", nil, StateHealthy},
		{"canceled", context.Canceled, StateHealthy},
		{"paused", &stubHTTPStatusErr{status: 402}, StatePausedOperatorAction},
		{"throttled", &stubHTTPStatusErr{status: 429, retryAfter: time.Hour, hasRetryAfter: true}, StateThrottled},
		{"degraded", &stubHTTPStatusErr{status: 503, retryAfter: time.Hour, hasRetryAfter: true}, StateDegradedTransient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfgA, cfgB := sharedProviderConfigs(SystemClock(), nil)
				b := NewManager(cfgB)
				defer b.Stop()
				b.ObserveItemError(t.Context(), b.AdmissionEpoch(), "billing", &stubHTTPStatusErr{status: 402})
				var a *Manager
				unsubscribe := cfgA.Accounts.Register(cfgA.Backend.AccountKey(), func() {
					if _, _, cancel, err := a.Admit(t.Context()); err == nil {
						cancel()
						t.Error("A admitted before its clear callback")
					}
				})
				defer unsubscribe()
				release := make(chan struct{})
				cfgA.Probe = func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-release:
						return tc.result
					}
				}
				a = NewManager(cfgA)
				defer a.Stop()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- a.Retry(ctx) }()
				synctest.Wait()
				if err := b.Retry(t.Context()); err != nil {
					t.Fatal(err)
				}
				unsubscribe()
				if _, _, end, err := b.Admit(t.Context()); err != nil {
					t.Fatal(err)
				} else {
					end()
				}
				if snap := a.Status(); snap.State != StatePausedOperatorAction || snap.StatusCode != 402 || snap.LastError == "" {
					t.Errorf("held probe status: %+v", snap)
				}
				ready := make(chan error, 2)
				for range cap(ready) {
					go func() { ready <- a.WaitUntilReady(t.Context()) }()
				}
				synctest.Wait()
				if len(ready) != 0 {
					t.Error("waiters returned before probe completion")
				}
				admitted := 0
				for range 1000 {
					_, _, end, err := a.Admit(t.Context())
					var se *StateError
					if err == nil {
						admitted++
						end()
					} else if !errors.As(err, &se) || se.State != StatePausedOperatorAction || se.StatusCode != 402 {
						t.Fatalf("held probe Admit: %v", err)
					}
				}
				if admitted != 0 {
					t.Errorf("admitted %d/1000 during probe", admitted)
				}
				if tc.result == context.Canceled {
					cancel()
				} else {
					close(release)
				}
				synctest.Wait()
				if err := <-done; err != tc.result || a.State() != tc.want {
					t.Fatalf("retry=%v status=%+v", err, a.Status())
				}
				if tc.want == StateHealthy {
					if len(ready) != cap(ready) {
						t.Fatal("waiters still blocked")
					}
					for range cap(ready) {
						if err := <-ready; err != nil {
							t.Fatal(err)
						}
					}
				} else if len(ready) != 0 {
					t.Error("waiters returned after failure")
				}
			})
		})
	}
}

func TestManager_RestartRestoresMaskedTransient(t *testing.T) {
	for _, code := range []int{502, 504} {
		for _, mask := range []int{429, 402} {
			for _, first := range []bool{false, true} {
				for _, offset := range []time.Duration{0, time.Minute} {
					name := fmt.Sprintf("%d/mask%d/transientFirst=%t/restartAt=%v", code, mask, first, offset)
					t.Run(name, func(t *testing.T) {
						checkMaskedTransientRestart(t, code, mask, first, offset)
					})
				}
			}
		}
	}
}

func checkMaskedTransientRestart(t *testing.T, code, mask int, first bool, offset time.Duration) {
	t.Helper()
	db, err := pebble.Open("transient", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewPebbleStateStore(db)
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC))
	cfg, _ := sharedProviderConfigs(clk, store)
	m := NewManager(cfg)
	defer m.Stop()
	failures := []*stubHTTPStatusErr{
		{status: mask, retryAfter: time.Minute, hasRetryAfter: mask == 429},
		{provider: "upstream", status: code, retryAfter: time.Hour, hasRetryAfter: true},
	}
	if first {
		failures[0], failures[1] = failures[1], failures[0]
	}
	var epochs [2]AdmissionEpoch
	for i := range epochs {
		epoch, _, cancel, err := m.Admit(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		epochs[i] = epoch
	}
	for i, failure := range failures {
		m.ObserveItemError(t.Context(), epochs[i], fmt.Sprint(i), failure)
	}
	at := newFakeClock(clk.Now().Add(offset))
	cfgA, cfgB := sharedProviderConfigs(at, store)
	a, b := NewManager(cfgA), NewManager(cfgB)
	defer a.Stop()
	defer b.Stop()
	at.Advance(time.Minute - offset)
	if mask == 402 {
		if b.Status().StatusCode != 402 {
			t.Fatal("missing shared pause")
		}
		if err := b.Retry(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	reason := fmt.Sprintf("upstream HTTP %d", code)
	if s := a.Status(); s.State != StateDegradedTransient || s.StatusCode != code || s.LastError != reason || s.RetryNotBefore.Sub(at.Now()) != 59*time.Minute {
		t.Errorf("reconstructed status: %+v", s)
	}
	_, _, _, admitErr := a.Admit(t.Context())
	for _, err := range []error{admitErr, a.Retry(t.Context())} {
		var se *StateError
		if !errors.As(err, &se) || se.State != StateDegradedTransient || se.StatusCode != code || se.Reason != reason || se.RetryAfter != 59*time.Minute {
			t.Errorf("reconstructed restriction: %+v", se)
		}
	}
	if _, _, end, err := b.Admit(t.Context()); err != nil {
		t.Fatal(err)
	} else {
		end()
	}
}

func TestManager_RestartLegacyMaskedRetry(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 7, 21, 12, 1, 0, 0, time.UTC))
	store := NewMemoryStateStore()
	cfg, _ := sharedProviderConfigs(clk, store)
	deadline := clk.Now().Add(59 * time.Minute)
	err := store.Save(cfg.Backend, PersistedState{
		State: StateThrottled, StatusCode: 429, RateLimitUntil: clk.Now(),
		ProviderRetryUntil: deadline, RetryNotBefore: deadline,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(cfg)
	defer m.Stop()
	if s := m.Status(); s.State != StateDegradedTransient || s.StatusCode != 503 || s.LastError != "HTTP 503 transient upstream error" || !s.RetryNotBefore.Equal(deadline) {
		t.Fatalf("legacy transient fallback: %+v", s)
	}
}
