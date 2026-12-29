package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultDaemonStartupTimeout   = 15 * time.Second
	defaultDaemonMigratingTimeout = 6 * time.Hour
	defaultDaemonPollInterval     = 200 * time.Millisecond
)

var errDaemonExitedEarly = errors.New("daemon exited before becoming ready")

type healthProbeResult struct {
	ready            bool
	migrating        bool
	status           string
	phase            string
	pid              int
	bootNonce        string
	validJSON        bool
	formationTimeout time.Duration
}

type daemonReadyOptions struct {
	healthURL        string
	expectedPID      int
	expectedNonce    string
	startupTimeout   time.Duration
	migratingTimeout time.Duration
	pollInterval     time.Duration
	onMigrating      func(string)
}

func daemonMigratingTimeout() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("MUNINN_MIGRATION_WAIT_TIMEOUT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return defaultDaemonMigratingTimeout
}

func probeDaemonHealthOnce(ctx context.Context, u string, insecure bool) (healthProbeResult, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	if insecure {
		client.Transport = insecureLoopbackTransport
		client.CheckRedirect = loopbackOnlyRedirect
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return healthProbeResult{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return healthProbeResult{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var payload struct {
		Status           string `json:"status"`
		Phase            string `json:"phase"`
		PID              int    `json:"pid"`
		BootNonce        string `json:"boot_nonce"`
		FormationSeconds int64  `json:"formation_timeout_seconds"`
	}
	if len(body) == 0 || json.Unmarshal(body, &payload) != nil || strings.TrimSpace(payload.Status) == "" {
		return healthProbeResult{}, nil
	}
	status := strings.ToLower(strings.TrimSpace(payload.Status))
	if resp.StatusCode != http.StatusOK && status != "failed" && status != "error" {
		return healthProbeResult{}, nil
	}
	res := healthProbeResult{
		status:           status,
		phase:            payload.Phase,
		pid:              payload.PID,
		bootNonce:        payload.BootNonce,
		validJSON:        true,
		formationTimeout: time.Duration(payload.FormationSeconds) * time.Second,
	}
	switch status {
	case "migrating":
		res.migrating = true
	case "ok", "ready", "healthy":
		res.ready = true
	}
	return res, nil
}

func probeDaemonHealth(ctx context.Context, u string) healthProbeResult {
	switch {
	case strings.HasPrefix(u, "https://"):
		res, _ := probeDaemonHealthOnce(ctx, u, isLoopbackURL(u))
		return res
	case strings.HasPrefix(u, "http://"):
		res, err := probeDaemonHealthOnce(ctx, u, false)
		if err == nil && (res.ready || res.migrating || res.status != "") {
			return res
		}
		httpsURL := "https://" + strings.TrimPrefix(u, "http://")
		res, _ = probeDaemonHealthOnce(ctx, httpsURL, isLoopbackURL(httpsURL))
		return res
	default:
		res, _ := probeDaemonHealthOnce(ctx, u, false)
		return res
	}
}

func migrationReporter(out io.Writer) func(string) {
	return func(phase string) {
		if phase != "" {
			fmt.Fprintf(out, "muninn migrating database (phase: %s)...\n", phase)
		} else {
			fmt.Fprintln(out, "muninn migrating database...")
		}
	}
}

func waitForDaemonReady(ctx context.Context, opts daemonReadyOptions, exitCh <-chan error, isAlive func() bool) error {
	if opts.startupTimeout <= 0 {
		opts.startupTimeout = defaultDaemonStartupTimeout
	}
	if opts.migratingTimeout <= 0 {
		opts.migratingTimeout = defaultDaemonMigratingTimeout
	}
	if opts.pollInterval <= 0 {
		opts.pollInterval = defaultDaemonPollInterval
	}
	deadline := time.Now().Add(opts.startupTimeout)
	migrating := false
	forming := false
	lastPhase := ""
	exited := func(err error) error {
		if err != nil {
			return fmt.Errorf("%w: %v", errDaemonExitedEarly, err)
		}
		return fmt.Errorf("%w: exited with status 0", errDaemonExitedEarly)
	}
	for {
		select {
		case err := <-exitCh:
			return exited(err)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if isAlive != nil && !isAlive() {
			return errDaemonExitedEarly
		}
		if !time.Now().Before(deadline) {
			if migrating {
				return fmt.Errorf("daemon still migrating after %v (phase %s)", opts.migratingTimeout, lastPhase)
			}
			return errors.New("health check timed out")
		}
		probeCtx, cancel := context.WithDeadline(ctx, deadline)
		result := make(chan healthProbeResult, 1)
		go func() { result <- probeDaemonHealth(probeCtx, opts.healthURL) }()
		var res healthProbeResult
		select {
		case err := <-exitCh:
			cancel()
			return exited(err)
		case <-ctx.Done():
			cancel()
			return ctx.Err()
		case res = <-result:
			cancel()
		}
		matched := (opts.expectedPID <= 0 || res.pid == opts.expectedPID) && (opts.expectedNonce == "" || res.bootNonce == opts.expectedNonce)
		if matched {
			if res.ready {
				select {
				case err := <-exitCh:
					return exited(err)
				default:
				}
				if isAlive != nil && !isAlive() {
					return errDaemonExitedEarly
				}
				return nil
			}
			if res.status == "failed" || res.status == "error" {
				return fmt.Errorf("daemon reported %s during startup", res.status)
			}
			if res.phase == "cluster_formation" && !forming {
				forming = true
				migrating = false
				deadline = time.Now().Add(max(35*time.Second, res.formationTimeout+10*time.Second))
			}
			if res.migrating {
				if !migrating {
					deadline = time.Now().Add(opts.migratingTimeout)
				}
				if opts.onMigrating != nil && (!migrating || res.phase != lastPhase) {
					opts.onMigrating(res.phase)
				}
				migrating = true
				lastPhase = res.phase
			}
		}
		delay := time.Until(deadline)
		if delay > opts.pollInterval {
			delay = opts.pollInterval
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case err := <-exitCh:
			timer.Stop()
			return exited(err)
		case <-timer.C:
		}
	}
}

// parseExplicitFlag scans osArgs for an explicit --name value or --name=value
// occurrence and returns the value. Returns "" if the flag is not present.
// Used to detect user-supplied values that must be forwarded to the daemon.
func parseExplicitFlag(name string, osArgs []string) string {
	long := "--" + name
	short := "-" + name
	for i, arg := range osArgs {
		if (arg == long || arg == short) && i+1 < len(osArgs) {
			return osArgs[i+1]
		}
		if after, ok := strings.CutPrefix(arg, long+"="); ok {
			return after
		}
		if after, ok := strings.CutPrefix(arg, short+"="); ok {
			return after
		}
	}
	return ""
}

// buildDaemonArgs constructs the argument list for the forked daemon process.
// It forwards --listen-host when non-default, --cors-origins when non-empty,
// and any explicitly provided per-service address flags (--rest-addr, --mbp-addr,
// --grpc-addr, --mcp-addr, --ui-addr) so they take effect in the daemon.
//
// The MCP bearer token is intentionally NOT passed as a CLI argument to avoid
// exposing it in `ps` output. The daemon reads it directly from
// ~/.muninn/mcp.token at startup via readTokenFile().
func buildDaemonArgs(dataDir string, dev bool, osArgs []string, listenHostEnv, corsOriginsEnv string) []string {
	args := []string{"--daemon", "--data", dataDir}
	if dev {
		args = append(args, "--dev")
	}
	// --listen-host: forward when non-default
	listenHost := parseListenHost(osArgs, listenHostEnv)
	if listenHost != "127.0.0.1" {
		args = append(args, "--listen-host", listenHost)
	}
	// --cors-origins: forward from flag or env (flag wins)
	corsOrigins := corsOriginsEnv
	if v := parseExplicitFlag("cors-origins", osArgs); v != "" {
		corsOrigins = v
	}
	if corsOrigins != "" {
		args = append(args, "--cors-origins", corsOrigins)
	}
	// Per-service address overrides: forward any that the user explicitly set.
	// These take priority over --listen-host defaults inside the daemon.
	for _, name := range []string{"rest-addr", "mbp-addr", "grpc-addr", "mcp-addr", "ui-addr", "metrics-addr"} {
		if v := parseExplicitFlag(name, osArgs); v != "" {
			args = append(args, "--"+name, v)
		}
	}
	return args
}

// runStart forks muninn as a background daemon and waits for health check.
// checkStartArgs rejects any argument `muninn start` cannot honour.
//
// runStart resolves its data directory from defaultDataDir() and its listen
// addresses from the server defaults. It has never read --data, --mcp-addr, or
// any other flag — but it also never complained about them, so
//
//	muninn start --data /tmp/scratch --mcp-addr 127.0.0.1:9260
//
// looked like it launched an isolated instance while actually opening
// $MUNINNDB_DATA (or ~/.muninn/data) on the default ports. That is principle #1
// violated on the one argument that decides WHICH DATABASE is opened, with the
// operator's real vault as the silent substitute.
//
// This fails CLOSED rather than trying to wire the flags up: guessing at which
// subset to honour is how this class of bug is created, and a caller who wanted
// an isolated instance is better served by an error naming the invocation that
// supports one than by a daemon quietly attached to production data.
//
// The subcommand word itself is tolerated because some dispatch paths pass it
// through in the argument slice.
func checkStartArgs(args []string) error {
	var rejected []string
	for _, a := range args {
		if a == "start" || a == "start:web" || a == "" {
			continue
		}
		if strings.HasPrefix(a, "-") {
			name := a
			if i := strings.IndexByte(name, '='); i >= 0 {
				name = name[:i]
			}
			rejected = append(rejected, name)
			continue
		}
		rejected = append(rejected, a)
	}
	if len(rejected) == 0 {
		return nil
	}
	return fmt.Errorf("`muninn start` does not accept %s.\n"+
		"  It always uses the default data directory (MUNINNDB_DATA, else ~/.muninn/data) and the\n"+
		"  default ports, so these arguments would have been silently ignored.\n"+
		"  To run an instance with an explicit data directory or addresses, invoke the daemon directly:\n"+
		"    muninn --daemon --data <dir> [--rest-addr host:port] [--mcp-addr host:port]",
		strings.Join(rejected, ", "))
}

func runStart(webEnabled bool) error {
	return launchDaemon(webEnabled, "")
}

func launchDaemon(webEnabled bool, candidate string) error {
	dataDir := defaultDataDir()
	pidPath := filepath.Join(dataDir, "muninn.pid")

	// First-run hint: if data dir doesn't exist, suggest init
	if _, err := os.Stat(dataDir); os.IsNotExist(err) {
		fmt.Println("Tip: First time? Run 'muninn init' for guided setup and AI tool configuration.")
		fmt.Println()
	}

	// Check already running
	if pid, err := readPID(pidPath); err == nil {
		switch probeProcess(pid) {
		case processRunning:
			fmt.Printf("muninn already running (pid %d)\n", pid)
			return nil
		case processUnknown:
			// Same rule as stop: a PID we could not resolve is not a stale
			// PID. Clearing it here and starting a second daemon would race
			// the first one for the database. The Pebble lock check below
			// catches that on Unix, but it always reports "not held" on
			// Windows.
			err := fmt.Errorf(
				"cannot determine whether pid %d from %s is running — refusing to start a second daemon",
				pid, pidPath)
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			fmt.Fprintln(os.Stderr, "")
			fmt.Fprintln(os.Stderr, "Check whether the daemon is still alive, and remove the PID file only")
			fmt.Fprintln(os.Stderr, "once you know it is not:")
			fmt.Fprintf(os.Stderr, "  %s\n", pidPath)
			return err
		}
		os.Remove(pidPath)
	}

	// Guard against dual-ownership conflict with systemd (or any external
	// process that already holds the Pebble flock). If we spawn a child that
	// immediately exits due to lock contention, systemd's Restart=on-failure
	// loop kicks in and both sides race forever.
	if isPebbleLockHeld(dataDir) {
		fmt.Fprintln(os.Stderr, "error: another process is already holding the MuninnDB database lock.")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "If MuninnDB is managed by systemd, use systemctl instead of the CLI:")
		fmt.Fprintln(os.Stderr, "  systemctl status muninndb")
		fmt.Fprintln(os.Stderr, "  systemctl start  muninndb")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "If no daemon should be running, find and stop the process holding the lock:")
		fmt.Fprintf(os.Stderr, "  fuser %s/pebble-v2/LOCK\n", dataDir)
		fmt.Fprintf(os.Stderr, "  lsof  %s/pebble-v2/LOCK\n", dataDir)
		return errors.New("database lock held by another process")
	}

	// Ensure data directory exists
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create data dir: %v\n", err)
		return err
	}

	// Determine dev mode from os.Args
	dev := false
	for _, arg := range os.Args {
		if arg == "--dev" {
			dev = true
			break
		}
	}

	args := buildDaemonArgs(dataDir, dev, os.Args[1:], os.Getenv("MUNINN_LISTEN_HOST"), os.Getenv("MUNINN_CORS_ORIGINS"))
	if !webEnabled {
		args = append(args, "--no-web")
	}

	var nonceBuf [16]byte
	_, _ = rand.Read(nonceBuf[:])
	bootNonce := hex.EncodeToString(nonceBuf[:])

	executable := os.Args[0]
	if candidate != "" {
		executable = candidate
	}
	cmd := exec.Command(executable, args...)
	cmd.SysProcAttr = daemonSysProcAttr()
	daemonExtraSetup(cmd)
	cmd.Stdout = nil
	logPath := logFilePath()
	lf, logErr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	env := append(os.Environ(), "MUNINN_BOOT_NONCE="+bootNonce)
	if logErr == nil {
		cmd.Stderr = lf
		env = append(env, "MUNINN_LOG_FILE="+logPath)
	} else {
		cmd.Stderr = nil
	}
	cmd.Env = env
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		if lf != nil {
			lf.Close()
		}
		fmt.Fprintf(os.Stderr, "failed to start: %v\n", err)
		return err
	}

	// Close parent's copy — child has inherited the fd
	if lf != nil {
		lf.Close()
	}

	// Write PID file immediately so stop works even if health check is slow
	if err := writePID(pidPath, cmd.Process.Pid); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not write PID file: %v\n", err)
	}

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
		close(exitCh)
	}()

	mcpPort := mcpPortFromArgs(args)
	if parseExplicitFlag("mcp-addr", args) == "" {
		mcpPort = portFromAddr(os.Getenv("MUNINN_MCP_ADDR"), mcpPort)
	}
	mcpHealthURL := healthURL("MUNINNDB_MCP_URL", "http", mcpPort) + "/mcp/health"
	readyErr := waitForDaemonReady(context.Background(), daemonReadyOptions{
		healthURL:        mcpHealthURL,
		expectedPID:      cmd.Process.Pid,
		expectedNonce:    bootNonce,
		startupTimeout:   defaultDaemonStartupTimeout,
		migratingTimeout: daemonMigratingTimeout(),
		pollInterval:     defaultDaemonPollInterval,
		onMigrating:      migrationReporter(os.Stdout),
	}, exitCh, func() bool {
		return probeProcess(cmd.Process.Pid) != processDead
	})
	if readyErr == nil {
		fmt.Printf("muninn started (pid %d)\n", cmd.Process.Pid)
		fmt.Println()
		printStatusDisplay(true)
		fmt.Println()
		return nil
	}
	if candidate != "" {
		stopErr := stopFailedCandidate(cmd.Process, exitCh)
		readyErr = errors.Join(readyErr, stopErr)
		if pid, err := readPID(pidPath); stopErr == nil && err == nil && pid == cmd.Process.Pid {
			readyErr = errors.Join(readyErr, removeSidecars(dataDir, pidPath))
		}
	}
	if errors.Is(readyErr, errDaemonExitedEarly) {
		if candidate == "" {
			_ = os.Remove(pidPath)
		}
		fmt.Fprintf(os.Stderr, "muninn exited before becoming ready: %v\n", readyErr)
	} else {
		fmt.Fprintf(os.Stderr, "muninn started but readiness check failed: %v\n", readyErr)
	}
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  Last log entries:")
	printLastN(logFilePath(), 20, "")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  For more detail: muninn logs")
	return readyErr
}

func stopFailedCandidate(proc *os.Process, exited <-chan error) error {
	select {
	case <-exited:
		return nil
	default:
	}
	if err := stopProcess(proc); err == nil {
		select {
		case <-exited:
			return nil
		case <-time.After(upgradeDaemonStopTimeout):
		}
	}
	if err := proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("stop failed upgrade candidate: %w", err)
	}
	<-exited
	return nil
}

// removeSidecars deletes the PID file and the address file that the daemon
// leaves next to its data directory. A file that is already gone is not an
// error; anything else is reported so callers do not announce a cleanup that
// did not happen.
func removeSidecars(dataDir, pidPath string) error {
	var errs []error
	for _, p := range []string{pidPath, filepath.Join(dataDir, addrsFileName), filepath.Join(dataDir, logDestFileName)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// runStop signals the running daemon to shut down.
func runStop() {
	dataDir := defaultDataDir()
	pidPath := filepath.Join(dataDir, "muninn.pid")
	pid, err := readPID(pidPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		osExit(1)
		return
	}
	switch probeProcess(pid) {
	case processDead:
		// Stale PID file: the daemon crashed or was kill -9'd without cleanup.
		// Signalling this dead PID would fail with "process already finished";
		// instead remove the stale sidecars and report the daemon as stopped.
		if err := removeSidecars(dataDir, pidPath); err != nil {
			fmt.Fprintf(os.Stderr,
				"muninn not running (pid %d), but its stale files could not be removed: %v\n", pid, err)
			osExit(1)
			return
		}
		fmt.Printf("muninn not running (removed stale PID file for pid %d)\n", pid)
		return
	case processUnknown:
		// We could not establish that the process is gone. Removing the
		// sidecars here would orphan a daemon that is still holding the
		// database lock, leaving nothing on disk to find it by.
		fmt.Fprintf(os.Stderr,
			"cannot determine whether pid %d is running — leaving %s in place\n", pid, pidPath)
		osExit(1)
		return
	}
	// processRunning: signal it, below.
	proc, err := os.FindProcess(pid)
	if err != nil {
		fmt.Fprintf(os.Stderr, "process not found: %v\n", err)
		osExit(1)
		return
	}
	if err := stopProcess(proc); err != nil {
		fmt.Fprintf(os.Stderr, "failed to stop: %v\n", err)
		osExit(1)
		return
	}

	if err := waitForProcessExit(pid, 35*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "muninn (pid %d) did not stop within 35s — aborting\n", pid)
		fmt.Fprintf(os.Stderr, "Check 'muninn logs' for details. You can force-kill with: kill -9 %d\n", pid)
		osExit(1)
		return
	}

	fmt.Printf("muninn stopped (pid %d)\n", pid)
	os.Remove(pidPath)
	os.Remove(filepath.Join(dataDir, addrsFileName))
}

// mcpPortFromArgs extracts the MCP port from daemon args.
// Returns defaultMCPPort if --mcp-addr is absent or unparseable.
func mcpPortFromArgs(args []string) string {
	if v := parseExplicitFlag("mcp-addr", args); v != "" {
		if _, p, err := net.SplitHostPort(v); err == nil && p != "" {
			return p
		}
	}
	return defaultMCPPort
}

// waitForProcessExit polls isProcessRunning every 100ms until the process
// exits or the timeout elapses. Returns an error if the process is still
// running after the timeout. A 300ms buffer is added after exit to let the
// kernel fully release the Pebble flock before the caller proceeds.
func waitForProcessExit(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !isProcessRunning(pid) {
			time.Sleep(300 * time.Millisecond)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("process %d still running after %v", pid, timeout)
}

// runStatus prints service health and exits. Uses shared printStatusDisplay.
func runStatus() {
	state := printStatusDisplay(false)
	if state == stateStopped {
		osExit(1)
	}
}

func runStartService(service string) {
	switch service {
	case "web":
		fmt.Println("Web UI is not yet implemented (planned for Epic 16)")
	default:
		fmt.Fprintf(os.Stderr, "unknown service: %s\n", service)
		osExit(1)
	}
}

func runStopService(service string) {
	switch service {
	case "web":
		fmt.Println("Web UI is not yet implemented (planned for Epic 16)")
	default:
		fmt.Fprintf(os.Stderr, "unknown service: %s\n", service)
		osExit(1)
	}
}

func defaultDataDir() string {
	if d := os.Getenv("MUNINNDB_DATA"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".muninn", "data")
}
