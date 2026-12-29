package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/fts"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/logging"
	"github.com/scrypster/muninndb/internal/mcp"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/stream"
	grpcpkg "github.com/scrypster/muninndb/internal/transport/grpc"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/transport/rest"
	"github.com/scrypster/muninndb/internal/ui"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	webui "github.com/scrypster/muninndb/web"
)

func TestPreBindListeners_RetriesEADDRINUSEAndUnwindsOnPartialFailure(t *testing.T) {
	t.Run("retries transient EADDRINUSE and succeeds", func(t *testing.T) {
		blocker, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen blocker: %v", err)
		}
		addr := blocker.Addr().String()
		go func() {
			time.Sleep(25 * time.Millisecond)
			_ = blocker.Close()
		}()

		bound, err := preBindListeners(context.Background(), []listenerSpec{
			{name: "rest", addr: addr},
		}, 3, 30*time.Millisecond, nil)
		if err != nil {
			t.Fatalf("expected bind to succeed after blocker closed, got: %v", err)
		}
		defer bound.CloseAll()
		if got := bound.Addr("rest"); got != addr {
			t.Fatalf("bound addr = %q, want %q", got, addr)
		}
	})

	t.Run("unwinds earlier bound ports on partial bind failure", func(t *testing.T) {
		blocker, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen blocker: %v", err)
		}
		defer blocker.Close()

		var capturedAddrs []string
		wrappedListen := func(network, addr string) (net.Listener, error) {
			ln, err := net.Listen(network, addr)
			if err == nil && addr == "127.0.0.1:0" {
				capturedAddrs = append(capturedAddrs, ln.Addr().String())
			}
			return ln, err
		}

		specs := []listenerSpec{
			{name: "mbp", addr: "127.0.0.1:0"},
			{name: "rest", addr: "127.0.0.1:0"},
			{name: "grpc", addr: "127.0.0.1:0"},
			{name: "mcp", addr: blocker.Addr().String()},
		}
		bound, err := preBindListeners(context.Background(), specs, 2, 10*time.Millisecond, wrappedListen)
		if err == nil {
			bound.CloseAll()
			t.Fatal("expected partial bind failure on occupied mcp port")
		}
		if len(capturedAddrs) != 3 {
			t.Fatalf("captured %d earlier listeners, want 3", len(capturedAddrs))
		}
		for _, a := range capturedAddrs {
			ln, rebindErr := net.Listen("tcp", a)
			if rebindErr != nil {
				t.Fatalf("earlier bound port %s was not unwound: %v", a, rebindErr)
			}
			_ = ln.Close()
		}
	})
}

func TestRunGracefulShutdown_200OpenSSEStreamsSubSecondAndPhaseOrdering(t *testing.T) {
	dir := t.TempDir()
	db := v2test.Open(t, v2.Options{Path: dir + "/pebble"})
	store := v2bridge.New(db, policy.NewSystemClock())
	authStore := auth.NewV2Store(db, policy.NewSystemClock())
	ftsIndex := fts.NewV2Index(store)
	hnswReg := hnswpkg.NewV2Registry(store, nil)
	actEngine := activation.New(store, activation.NewFTSAdapter(ftsIndex), activation.NewHNSWAdapter(hnswReg), activation.NewNoopEmbedder())
	eng := engine.NewEngine(engine.EngineConfig{
		Store:            store,
		AuthStore:        authStore,
		FTSIndex:         ftsIndex,
		ActivationEngine: actEngine,
		Embedder:         activation.NewNoopEmbedder(),
		HNSWRegistry:     hnswReg,
	})
	pStore := plugin.NewStoreAdapter(store, hnswReg)
	reg := stream.NewRegistry(stream.DefaultConfig())
	ring := logging.NewRingBuffer(256, nil)

	bound, err := preBindListeners(context.Background(), []listenerSpec{
		{name: "mbp", addr: "127.0.0.1:0"},
		{name: "rest", addr: "127.0.0.1:0"},
		{name: "grpc", addr: "127.0.0.1:0"},
		{name: "mcp", addr: "127.0.0.1:0"},
		{name: "ui", addr: "127.0.0.1:0"},
	}, 1, 10*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("preBindListeners: %v", err)
	}
	defer bound.CloseAll()

	mbpAddr := bound.Addr("mbp")
	restAddr := bound.Addr("rest")
	grpcAddr := bound.Addr("grpc")
	mcpAddr := bound.Addr("mcp")
	uiAddr := bound.Addr("ui")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mbpSrv := mbp.NewServer(mbpAddr, eng, authStore, nil)
	mbpSrv.SetStreamRegistry(reg)
	restWrapper := rest.NewEngineWrapper(eng, hnswReg)
	restSrv := rest.NewServer(restAddr, restWrapper, authStore, nil, nil, rest.EmbedInfo{Provider: "none"}, rest.EnrichInfo{}, plugin.NewRegistry(), dir, nil)
	restSrv.SetStreamRegistry(reg)
	grpcSrv := grpcpkg.NewServer(grpcAddr, grpcpkg.NewEngineAdapter(eng), authStore, nil)
	grpcSrv.SetStreamRegistry(reg)
	mcpSrv := mcp.New(mcpAddr, mcp.NewEngineAdapter(eng, nil, pStore), "", nil, nil, nil)
	mcpSrv.SetStreamRegistry(reg)
	uiSrv, err := ui.NewServer(webui.FS, restWrapper, restSrv.Handler(), authStore, nil, ring, nil, nil)
	if err != nil {
		t.Fatalf("ui.NewServer: %v", err)
	}
	uiSrv.SetStreamRegistry(reg)

	go func() { _ = mbpSrv.ServeListener(ctx, bound.Take("mbp")) }()
	go func() { _ = restSrv.ServeListener(ctx, bound.Take("rest")) }()
	go func() { _ = grpcSrv.ServeListener(ctx, bound.Take("grpc")) }()
	go func() { _ = mcpSrv.ServeListener(bound.Take("mcp")) }()
	if err := uiSrv.StartListener(ctx, bound.Take("ui")); err != nil {
		t.Fatalf("uiSrv.StartListener: %v", err)
	}

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConnsPerHost: 256,
			MaxConnsPerHost:     256,
		},
	}
	defer client.CloseIdleConnections()

	const totalStreams = 200
	var openWG sync.WaitGroup
	var streamClosed atomic.Int32
	for i := 0; i < totalStreams; i++ {
		url := "http://" + mcpAddr + "/mcp"
		if i%2 == 1 {
			url = "http://" + uiAddr + "/events"
		}
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("open stream %d (%s): %v", i, url, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("stream %d status = %d", i, resp.StatusCode)
		}
		openWG.Add(1)
		go func(r *http.Response) {
			defer openWG.Done()
			defer r.Body.Close()
			buf := make([]byte, 256)
			for {
				if _, readErr := r.Body.Read(buf); readErr != nil {
					streamClosed.Add(1)
					return
				}
			}
		}(resp)
	}

	deadline := time.Now().Add(2 * time.Second)
	for reg.ActiveCount() < totalStreams && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := reg.ActiveCount(); got != totalStreams {
		t.Fatalf("active streams = %d, want %d", got, totalStreams)
	}

	var mu sync.Mutex
	var order []string
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	readyCodeAfterMark := 0
	start := time.Now()
	shutErr := runGracefulShutdown(shutdownPlan{
		markNotReady: func() {
			restSrv.SetReady(false)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/ready", nil)
			restSrv.Handler().ServeHTTP(rec, req)
			readyCodeAfterMark = rec.Code
			record("phase1_not_ready")
		},
		streamRegistry: reg,
		cancelServer:   cancel,
		transports: []transportShutdown{
			{name: "mbp", shutdown: mbpSrv.Shutdown, forceClose: mbpSrv.Close},
			{name: "rest", shutdown: restSrv.Shutdown, forceClose: restSrv.Close},
			{name: "grpc", shutdown: grpcSrv.Shutdown, forceClose: func() error { grpcSrv.ForceStop(); return nil }},
			{name: "mcp", shutdown: mcpSrv.Shutdown, forceClose: mcpSrv.Close},
			{name: "ui", shutdown: uiSrv.Stop, forceClose: uiSrv.Close},
		},
		backgroundWorkers: []namedStop{
			{name: "bg", stop: func() error { record("phase2_bg"); return nil }},
		},
		stopEngine: func() {
			record("phase3_engine")
			eng.Stop()
		},
		cognitiveWorkers: []namedStop{
			{name: "cog", stop: func() error { record("phase3_cog"); return nil }},
		},
		closeStore: func() error {
			record("phase4_store")
			return store.Close()
		},
	})
	elapsed := time.Since(start)
	if shutErr != nil {
		t.Fatalf("runGracefulShutdown returned error: %v", shutErr)
	}
	if elapsed >= time.Second {
		t.Fatalf("shutdown with %d open SSE streams took %v, want < 1s", totalStreams, elapsed)
	}
	if readyCodeAfterMark != http.StatusServiceUnavailable {
		t.Fatalf("/api/ready after markNotReady = %d, want 503", readyCodeAfterMark)
	}

	doneCh := make(chan struct{})
	go func() {
		openWG.Wait()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(time.Second):
		t.Fatalf("only %d/%d SSE clients saw EOF after shutdown", streamClosed.Load(), totalStreams)
	}

	wantOrder := []string{"phase1_not_ready", "phase2_bg", "phase3_engine", "phase3_cog", "phase4_store"}
	if fmt.Sprint(order) != fmt.Sprint(wantOrder) {
		t.Fatalf("shutdown phase order = %v, want %v", order, wantOrder)
	}

	for _, addr := range []string{mbpAddr, restAddr, grpcAddr, mcpAddr, uiAddr} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("port %s was not released after shutdown: %v", addr, err)
		}
		_ = ln.Close()
	}
}

func TestRunGracefulShutdown_ForceClosesStragglerAndPreservesPhase4Budget(t *testing.T) {
	unblockStraggler := make(chan struct{})
	var healthyForced atomic.Bool
	var stragglerForced atomic.Bool
	var storeClosed atomic.Bool

	start := time.Now()
	err := runGracefulShutdown(shutdownPlan{
		transports: []transportShutdown{
			{
				name: "healthy",
				shutdown: func(ctx context.Context) error {
					return nil
				},
				forceClose: func() error {
					healthyForced.Store(true)
					return nil
				},
			},
			{
				name: "straggler",
				shutdown: func(ctx context.Context) error {
					<-unblockStraggler
					return nil
				},
				forceClose: func() error {
					if stragglerForced.CompareAndSwap(false, true) {
						close(unblockStraggler)
					}
					return nil
				},
			},
		},
		closeStore: func() error {
			storeClosed.Store(true)
			return nil
		},
		phase1Graceful: 60 * time.Millisecond,
		phase1Total:    200 * time.Millisecond,
		phase2Timeout:  50 * time.Millisecond,
		phase3Timeout:  50 * time.Millisecond,
		phase4Timeout:  200 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("runGracefulShutdown failed: %v", err)
	}
	if healthyForced.Load() {
		t.Fatal("healthy transport should not be force-closed")
	}
	if !stragglerForced.Load() {
		t.Fatal("straggler transport was not force-closed at grace deadline")
	}
	if !storeClosed.Load() {
		t.Fatal("phase 4 store close did not execute")
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("shutdown with straggler took %v, expected prompt force-close", elapsed)
	}
}

func TestWaitForDaemonReady_DetectsImmediateChildExit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	exitCh := make(chan error, 1)
	exitCh <- errors.New("exit status 1")

	start := time.Now()
	err := waitForDaemonReady(context.Background(), daemonReadyOptions{
		healthURL:      srv.URL,
		startupTimeout: 5 * time.Second,
		pollInterval:   50 * time.Millisecond,
	}, exitCh, func() bool { return false })
	elapsed := time.Since(start)
	if !errors.Is(err, errDaemonExitedEarly) {
		t.Fatalf("waitForDaemonReady err = %v, want errDaemonExitedEarly", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("child exit detection took %v, want immediate", elapsed)
	}
}

func TestWaitForDaemonReady_RespectsMigratingStatusUntilReady(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n <= 3 {
			_, _ = w.Write([]byte(`{"status":"migrating","phase":"copy"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	exitCh := make(chan error, 1)
	var phases []string
	err := waitForDaemonReady(context.Background(), daemonReadyOptions{
		healthURL:        srv.URL,
		startupTimeout:   35 * time.Millisecond,
		migratingTimeout: 2 * time.Second,
		pollInterval:     20 * time.Millisecond,
		onMigrating: func(phase string) {
			phases = append(phases, phase)
		},
	}, exitCh, func() bool { return true })
	if err != nil {
		t.Fatalf("expected waitForDaemonReady to wait through migrating state, got: %v", err)
	}
	if len(phases) != 1 || phases[0] != "copy" {
		t.Fatalf("reported migrating phases = %v, want [copy]", phases)
	}
	if got := calls.Load(); got < 4 {
		t.Fatalf("expected at least 4 health probes, got %d", got)
	}
}

func TestUpgradeDaemonStopTimeout_Is35Seconds(t *testing.T) {
	if upgradeDaemonStopTimeout != 35*time.Second {
		t.Fatalf("upgradeDaemonStopTimeout = %v, want 35s", upgradeDaemonStopTimeout)
	}
}
