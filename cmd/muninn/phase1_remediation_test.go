package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/backup"
	"github.com/scrypster/muninndb/internal/transport/rest"
)

type slowRESTEngine struct {
	rest.EngineAPI
	started chan struct{}
	release chan struct{}
}

func (e *slowRESTEngine) Stat(_ context.Context, _ *rest.StatRequest) (*rest.StatResponse, error) {
	close(e.started)
	<-e.release
	return &rest.StatResponse{}, nil
}

type blockingCheckpointer struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
	done    atomic.Bool
}

func (c *blockingCheckpointer) Checkpoint(_ string) error {
	c.once.Do(func() { close(c.started) })
	<-c.release
	c.done.Store(true)
	return nil
}

func TestRunGracefulShutdown_RefusesCloseStoreWhenWorkerOrTransportHangs(t *testing.T) {
	t.Run("hanging phase 3 worker skips closeStore and returns error", func(t *testing.T) {
		releaseWorker := make(chan struct{})
		defer close(releaseWorker)
		var storeClosed atomic.Bool

		err := runGracefulShutdown(shutdownPlan{
			cognitiveWorkers: []namedStop{
				{
					name: "stuck-contradiction",
					stop: func() error {
						<-releaseWorker
						return nil
					},
				},
			},
			closeStore: func() error {
				storeClosed.Store(true)
				return nil
			},
			phase1Graceful: 20 * time.Millisecond,
			phase1Total:    40 * time.Millisecond,
			phase2Timeout:  20 * time.Millisecond,
			phase3Timeout:  40 * time.Millisecond,
			phase4Timeout:  100 * time.Millisecond,
		})
		if !errors.Is(err, errShutdownIncomplete) {
			t.Fatalf("runGracefulShutdown err = %v, want errShutdownIncomplete", err)
		}
		if storeClosed.Load() {
			t.Fatal("closeStore ran even though a phase 3 worker failed to stop within budget")
		}
	})

	t.Run("real REST server slow handler timing out at phase1Graceful skips closeStore", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		released := false
		defer func() {
			if !released {
				close(release)
			}
		}()

		slowEng := &slowRESTEngine{started: started, release: release}
		restSrv := rest.NewServer("127.0.0.1:0", slowEng, nil, nil, nil, rest.EmbedInfo{}, rest.EnrichInfo{}, nil, t.TempDir(), nil)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		serveCtx, serveCancel := context.WithCancel(context.Background())
		defer serveCancel()
		serveDone := make(chan error, 1)
		go func() { serveDone <- restSrv.ServeListener(serveCtx, ln) }()

		reqDone := make(chan struct{})
		go func() {
			defer close(reqDone)
			resp, reqErr := http.Get("http://" + ln.Addr().String() + "/api/stats")
			if reqErr == nil {
				resp.Body.Close()
			}
		}()

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("slow REST handler never started")
		}

		var storeClosed atomic.Bool
		err = runGracefulShutdown(shutdownPlan{
			transports: []transportShutdown{
				{
					name:       "rest",
					shutdown:   restSrv.Shutdown,
					forceClose: restSrv.Close,
				},
			},
			closeStore: func() error {
				storeClosed.Store(true)
				return nil
			},
			phase1Graceful: 50 * time.Millisecond,
			phase1Total:    250 * time.Millisecond,
			phase2Timeout:  20 * time.Millisecond,
			phase3Timeout:  20 * time.Millisecond,
			phase4Timeout:  100 * time.Millisecond,
		})
		if !errors.Is(err, errShutdownIncomplete) {
			t.Fatalf("runGracefulShutdown with timed-out real REST handler err = %v, want errShutdownIncomplete", err)
		}
		if storeClosed.Load() {
			t.Fatal("closeStore ran even though real REST handler timed out and remained active")
		}

		released = true
		close(release)
		select {
		case <-reqDone:
		case <-time.After(2 * time.Second):
			t.Fatal("REST request did not finish after release")
		}
		select {
		case <-serveDone:
		case <-time.After(2 * time.Second):
			t.Fatal("REST ServeListener did not exit after release")
		}
	})

	t.Run("phase 2 joins backup scheduler before closing store", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		cp := &blockingCheckpointer{started: started, release: release}
		sched := backup.New(backup.Config{
			Interval:  5 * time.Millisecond,
			BackupDir: t.TempDir(),
			Retain:    1,
		}, cp)
		schedCtx, schedCancel := context.WithCancel(context.Background())
		backupDone := sched.Start(schedCtx)

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			schedCancel()
			close(release)
			<-backupDone
			t.Fatal("backup scheduler never started checkpoint")
		}

		var storeClosedWhileCheckpointRunning atomic.Bool
		var storeClosed atomic.Bool
		go func() {
			time.Sleep(40 * time.Millisecond)
			close(release)
		}()

		err := runGracefulShutdown(shutdownPlan{
			cancelServer: schedCancel,
			backgroundWorkers: []namedStop{
				{
					name: "backup_scheduler",
					stop: func() error {
						<-backupDone
						return nil
					},
				},
			},
			closeStore: func() error {
				if !cp.done.Load() {
					storeClosedWhileCheckpointRunning.Store(true)
				}
				storeClosed.Store(true)
				return nil
			},
			phase1Graceful: 20 * time.Millisecond,
			phase1Total:    40 * time.Millisecond,
			phase2Timeout:  500 * time.Millisecond,
			phase3Timeout:  20 * time.Millisecond,
			phase4Timeout:  100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("runGracefulShutdown with completing backup checkpoint err = %v, want nil", err)
		}
		if storeClosedWhileCheckpointRunning.Load() {
			t.Fatal("closeStore ran before backup scheduler finished its active checkpoint")
		}
		if !storeClosed.Load() {
			t.Fatal("closeStore did not run after backup scheduler exited cleanly")
		}
	})

	t.Run("hanging backup scheduler skips closeStore", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		cp := &blockingCheckpointer{started: started, release: release}
		sched := backup.New(backup.Config{
			Interval:  5 * time.Millisecond,
			BackupDir: t.TempDir(),
			Retain:    1,
		}, cp)
		schedCtx, schedCancel := context.WithCancel(context.Background())
		backupDone := sched.Start(schedCtx)
		defer func() {
			schedCancel()
			close(release)
			<-backupDone
		}()

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("backup scheduler never started checkpoint")
		}

		var storeClosed atomic.Bool
		err := runGracefulShutdown(shutdownPlan{
			cancelServer: schedCancel,
			backgroundWorkers: []namedStop{
				{
					name: "backup_scheduler",
					stop: func() error {
						<-backupDone
						return nil
					},
				},
			},
			closeStore: func() error {
				storeClosed.Store(true)
				return nil
			},
			phase1Graceful: 20 * time.Millisecond,
			phase1Total:    40 * time.Millisecond,
			phase2Timeout:  40 * time.Millisecond,
			phase3Timeout:  20 * time.Millisecond,
			phase4Timeout:  100 * time.Millisecond,
		})
		if !errors.Is(err, errShutdownIncomplete) {
			t.Fatalf("runGracefulShutdown with stuck backup checkpoint err = %v, want errShutdownIncomplete", err)
		}
		if storeClosed.Load() {
			t.Fatal("closeStore ran while backup checkpoint was still active")
		}
	})
}

func TestProbeAndWaitForDaemonReady_RequiresMatchingPIDAndNonce(t *testing.T) {
	t.Run("rejects non-JSON 200 response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("plain text ok"))
		}))
		defer srv.Close()

		res, err := probeDaemonHealthOnce(t.Context(), srv.URL, false)
		if err != nil {
			t.Fatalf("probeDaemonHealthOnce: %v", err)
		}
		if res.ready || res.migrating || res.validJSON {
			t.Fatalf("non-JSON 200 must not report ready/migrating/validJSON: %+v", res)
		}
	})

	t.Run("rejects mismatched pid or boot_nonce and accepts exact match", func(t *testing.T) {
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch mode.Load() {
			case 0:
				_, _ = w.Write([]byte(`{"status":"ok","pid":999999,"boot_nonce":"nonce-expected"}`))
			case 1:
				_, _ = w.Write([]byte(`{"status":"ok","pid":4242,"boot_nonce":"wrong-nonce"}`))
			default:
				_, _ = w.Write([]byte(`{"status":"ok","pid":4242,"boot_nonce":"nonce-expected"}`))
			}
		}))
		defer srv.Close()

		exitCh := make(chan error, 1)
		errMismatchPID := waitForDaemonReady(context.Background(), daemonReadyOptions{
			healthURL:      srv.URL,
			expectedPID:    4242,
			expectedNonce:  "nonce-expected",
			startupTimeout: 60 * time.Millisecond,
			pollInterval:   15 * time.Millisecond,
		}, exitCh, func() bool { return true })
		if errMismatchPID == nil {
			t.Fatal("waitForDaemonReady accepted mismatched PID")
		}

		mode.Store(1)
		errMismatchNonce := waitForDaemonReady(context.Background(), daemonReadyOptions{
			healthURL:      srv.URL,
			expectedPID:    4242,
			expectedNonce:  "nonce-expected",
			startupTimeout: 60 * time.Millisecond,
			pollInterval:   15 * time.Millisecond,
		}, exitCh, func() bool { return true })
		if errMismatchNonce == nil {
			t.Fatal("waitForDaemonReady accepted mismatched boot_nonce")
		}

		mode.Store(2)
		if err := waitForDaemonReady(context.Background(), daemonReadyOptions{
			healthURL:      srv.URL,
			expectedPID:    4242,
			expectedNonce:  "nonce-expected",
			startupTimeout: time.Second,
			pollInterval:   15 * time.Millisecond,
		}, exitCh, func() bool { return true }); err != nil {
			t.Fatalf("waitForDaemonReady rejected exact pid+boot_nonce match: %v", err)
		}
	})
}

func TestMigrationHealthProbes_ServeMigratingAnd503ReadyThenHandoff(t *testing.T) {
	bound, err := preBindListeners(context.Background(), []listenerSpec{
		{name: "mcp", addr: "127.0.0.1:0"},
		{name: "rest", addr: "127.0.0.1:0"},
	}, 1, 10*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("preBindListeners: %v", err)
	}
	defer bound.CloseAll()

	mcpAddr := bound.Addr("mcp")
	restAddr := bound.Addr("rest")
	const nonce = "test-migration-nonce-01"
	setPhase, stopProbes := startMigrationHealthProbes(bound.Peek("mcp"), bound.Peek("rest"), nil, os.Getpid(), nonce, 90*time.Second)
	setPhase("migrating", "schema_v2")

	client := &http.Client{Timeout: time.Second}
	checkHealth := func(u string) {
		t.Helper()
		resp, err := client.Get(u)
		if err != nil {
			t.Fatalf("GET %s: %v", u, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", u, resp.StatusCode)
		}
		var payload map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatalf("decode %s: %v", u, err)
		}
		if payload["status"] != "migrating" {
			t.Fatalf("%s status = %v, want migrating", u, payload["status"])
		}
		if payload["phase"] != "schema_v2" {
			t.Fatalf("%s phase = %v, want schema_v2", u, payload["phase"])
		}
		if payload["boot_nonce"] != nonce {
			t.Fatalf("%s boot_nonce = %v, want %q", u, payload["boot_nonce"], nonce)
		}
		if int(payload["pid"].(float64)) != os.Getpid() {
			t.Fatalf("%s pid = %v, want %d", u, payload["pid"], os.Getpid())
		}
	}

	checkHealth("http://" + mcpAddr + "/mcp/health")
	checkHealth("http://" + restAddr + "/api/health")

	readyResp, err := client.Get("http://" + restAddr + "/api/ready")
	if err != nil {
		t.Fatalf("GET /api/ready during migration: %v", err)
	}
	readyResp.Body.Close()
	if readyResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /api/ready during migration = %d, want 503", readyResp.StatusCode)
	}

	setPhase("initializing", "cluster_formation")
	formation, err := probeDaemonHealthOnce(t.Context(), "http://"+mcpAddr+"/mcp/health", false)
	if err != nil || formation.ready || formation.formationTimeout != 90*time.Second {
		t.Fatalf("cluster formation probe = %+v, %v", formation, err)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	stopProbes(stopCtx)
	stopCancel()

	realREST := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":"ok","pid":%d,"boot_nonce":%q}`, os.Getpid(), nonce)
		}),
	}
	restLn := bound.Take("rest")
	go func() { _ = realREST.Serve(restLn) }()
	defer realREST.Close()

	afterResp, err := client.Get("http://" + restAddr + "/api/health")
	if err != nil {
		t.Fatalf("GET /api/health after handoff: %v", err)
	}
	body, _ := io.ReadAll(afterResp.Body)
	afterResp.Body.Close()
	if afterResp.StatusCode != http.StatusOK {
		t.Fatalf("after handoff status = %d body=%q", afterResp.StatusCode, string(body))
	}
	res, err := probeDaemonHealthOnce(t.Context(), "http://"+restAddr+"/api/health", false)
	if err != nil || !res.ready || res.pid != os.Getpid() || res.bootNonce != nonce {
		t.Fatalf("probeDaemonHealthOnce after handoff = (%+v, %v), want ready=true matching pid/nonce", res, err)
	}
}
