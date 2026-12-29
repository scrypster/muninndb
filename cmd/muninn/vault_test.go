package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/stretchr/testify/assert"
)

func TestVaultParseArgs_ExtractsNameAndYesFlag(t *testing.T) {
	name, yes, _ := parseVaultArgs([]string{"my-vault", "--yes"}, "delete")
	if name != "my-vault" {
		t.Errorf("expected name 'my-vault', got %q", name)
	}
	if !yes {
		t.Error("expected yes=true")
	}
}

func TestVaultParseArgs_YesFlagWithShortForm(t *testing.T) {
	name, yes, _ := parseVaultArgs([]string{"-y", "my-vault"}, "delete")
	if name != "my-vault" {
		t.Errorf("expected name 'my-vault', got %q", name)
	}
	if !yes {
		t.Error("expected yes=true with -y flag")
	}
}

func TestVaultParseArgs_EmptyName(t *testing.T) {
	out := captureStdout(func() {
		name, _, _ := parseVaultArgs([]string{"--yes"}, "delete")
		_ = name
	})
	if !strings.Contains(out, "Usage:") {
		t.Errorf("expected Usage message for empty name, got: %q", out)
	}
}

func TestVaultDeleteCommand_YesFlagSkipsConfirmation(t *testing.T) {
	// With --yes, runVaultDelete should not read from stdin.
	// It will try to make an HTTP request which may fail (no server).
	// Verify parseVaultArgs works correctly for the delete case.
	name, yes, _ := parseVaultArgs([]string{"test-vault", "--yes"}, "delete")
	if !yes || name == "" {
		t.Error("expected --yes flag to be parsed correctly")
	}
}

func TestVaultClearCommand_ParseArgs(t *testing.T) {
	name, yes, _ := parseVaultArgs([]string{"work", "-y"}, "clear")
	if name != "work" {
		t.Errorf("got %q", name)
	}
	if !yes {
		t.Error("expected yes")
	}
}

func TestDoVaultRequest_NoContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		doVaultRequestForce("DELETE", srv.URL+"/api/admin/vaults/test", "Vault deleted.", false)
	})
	if !strings.Contains(out, "Vault deleted.") {
		t.Errorf("expected success message, got: %q", out)
	}
}

func TestDoVaultRequest_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		doVaultRequestForce("DELETE", srv.URL+"/api/admin/vaults/missing", "Vault deleted.", false)
	})
	if !strings.Contains(out, "not found") {
		t.Errorf("expected 'not found' message, got: %q", out)
	}
}

func TestDoVaultRequest_Conflict(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		doVaultRequestForce("DELETE", srv.URL+"/api/admin/vaults/default", "Vault deleted.", false)
	})
	if !strings.Contains(out, "Protected vault") {
		t.Errorf("expected 'Protected vault' message, got: %q", out)
	}
}

func TestDoVaultRequest_Unauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		doVaultRequestForce("DELETE", srv.URL+"/api/admin/vaults/test", "Vault deleted.", false)
	})
	if !strings.Contains(out, "Not authenticated") {
		t.Errorf("expected 'Not authenticated' message, got: %q", out)
	}
}

func TestDoVaultRequest_ConnectionRefused(t *testing.T) {
	// Use a port that is not listening.
	out := captureStdout(func() {
		doVaultRequestForce("DELETE", "http://127.0.0.1:19999/api/admin/vaults/test", "Vault deleted.", false)
	})
	if !strings.Contains(out, "Error connecting") {
		t.Errorf("expected connection error message, got: %q", out)
	}
}

func TestRunVault_NoArgs(t *testing.T) {
	out := captureStdout(func() {
		runVault([]string{})
	})
	if !strings.Contains(out, "Usage:") {
		t.Errorf("expected Usage message, got: %q", out)
	}
}

func TestRunVault_UnknownSubcommand(t *testing.T) {
	out := captureStdout(func() {
		runVault([]string{"purge"})
	})
	if !strings.Contains(out, "Unknown vault command") {
		t.Errorf("expected unknown command message, got: %q", out)
	}
}

func TestVaultCopyRequests(t *testing.T) {
	for _, test := range []struct {
		name     string
		command  func([]string) error
		args     []string
		action   string
		wantBody string
	}{
		{"clone", runVaultClone, []string{"src", "dst"}, "clone", `{"new_name":"dst"}`},
		{"merge", runVaultMerge, []string{"src", "dst", "--yes"}, "merge-into", `{"target":"dst","delete_source":false}`},
		{"move", runVaultMerge, []string{"src", "dst", "--yes", "--delete-source"}, "merge-into", `{"target":"dst","delete_source":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			cleanup := withMockVaultServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.RequestURI() == "/api/admin/vaults/src/job-status?job_id=transfer" {
					io.WriteString(w, `{"job_id":"transfer","status":"done","pct":100}`)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/api/admin/vaults/src/"+test.action || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected request %s %s %s", r.Method, r.URL, r.Header.Get("Content-Type"))
					http.NotFound(w, r)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				assert.JSONEq(t, test.wantBody, string(body))
				w.WriteHeader(http.StatusAccepted)
				io.WriteString(w, `{"job_id":"transfer"}`)
			})
			defer cleanup()
			if err := test.command(test.args); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestVaultJobArguments(t *testing.T) {
	for _, args := range [][]string{
		{"clone"}, {"clone", "one"}, {"merge"}, {"merge", "src"}, {"import"}, {"reembed"},
	} {
		t.Run(strings.Join(args, "-"), func(t *testing.T) {
			cleanup := withMockVaultServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/auth/login" {
					http.SetCookie(w, &http.Cookie{Name: "muninn_session", Value: "s"})
					return
				}
				t.Errorf("invalid command submitted a request to %s", r.URL)
				http.NotFound(w, r)
			})
			defer cleanup()
			var stderr string
			code, _ := exitStatus(t, func() { stderr = captureStderr(func() { runVault(args) }) })
			if code != 1 || !strings.Contains(stderr, "Usage: muninn vault "+args[0]) {
				t.Errorf("want usage and exit 1, got %d and %q", code, stderr)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// renderBar tests
// ---------------------------------------------------------------------------

func TestRenderBar_CopyingPhase(t *testing.T) {
	snap := vaultjob.StatusSnapshot{Pct: 50, Phase: "copying", CopyCurrent: 50, CopyTotal: 100}
	bar := renderBar(snap)
	if !strings.Contains(bar, "50.0%") {
		t.Errorf("expected 50%% in bar, got: %q", bar)
	}
	if !strings.Contains(bar, "Copying") {
		t.Errorf("expected 'Copying' in bar, got: %q", bar)
	}
}

func TestRenderBar_IndexingPhase(t *testing.T) {
	snap := vaultjob.StatusSnapshot{Pct: 75, Phase: "indexing", CopyCurrent: 100, CopyTotal: 100}
	bar := renderBar(snap)
	if !strings.Contains(bar, "Re-indexing") {
		t.Errorf("expected 'Re-indexing', got: %q", bar)
	}
}

func TestRenderBar_100Pct(t *testing.T) {
	snap := vaultjob.StatusSnapshot{Pct: 100, Phase: "done", CopyCurrent: 100, CopyTotal: 100}
	bar := renderBar(snap)
	if !strings.Contains(bar, "100.0%") {
		t.Errorf("expected 100%%, got: %q", bar)
	}
}

func TestRenderBar_ZeroPct(t *testing.T) {
	snap := vaultjob.StatusSnapshot{Pct: 0, Phase: "copying", CopyCurrent: 0, CopyTotal: 200}
	bar := renderBar(snap)
	if !strings.Contains(bar, " 0.0%") {
		t.Errorf("expected 0%%, got: %q", bar)
	}
	// All 20 chars should be empty blocks
	if !strings.Contains(bar, strings.Repeat("░", 20)) {
		t.Errorf("expected all empty blocks at 0%%, got: %q", bar)
	}
}

func TestRenderBar_OverflowClamped(t *testing.T) {
	// pct > 100 should still produce a valid bar (filled clamped to 20)
	snap := vaultjob.StatusSnapshot{Pct: 110, Phase: "copying", CopyCurrent: 110, CopyTotal: 100}
	bar := renderBar(snap)
	if bar == "" {
		t.Error("expected non-empty bar")
	}
	// No panic, no index out of range
}

// ---------------------------------------------------------------------------
// isTerminal test
// ---------------------------------------------------------------------------

func TestIsTerminal_ReturnsResult(t *testing.T) {
	// Just verify it doesn't panic
	_ = isTerminal()
}

// ---------------------------------------------------------------------------
// fetchJobStatus tests
// ---------------------------------------------------------------------------

func TestFetchJobStatus(t *testing.T) {
	for _, test := range []struct {
		name, response string
		wantError      bool
	}{
		{"complete", `{"job_id":"abc","status":"done","phase":"copying","pct":100,"copy_current":50,"copy_total":50}`, false},
		{"invalid JSON", `{"job_id":`, true},
		{"other job", `{"job_id":"another","status":"done"}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cleanup := withMockVaultServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/api/admin/vaults/myvault/job-status?job_id=abc" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				io.WriteString(w, test.response)
			})
			defer cleanup()
			snap, err := fetchJobStatus("abc", "myvault")
			if test.wantError {
				if err == nil {
					t.Errorf("accepted invalid response %+v", snap)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if snap.Status != "done" || snap.Pct != 100 || snap.CopyTotal != 50 || snap.CopyCurrent != 50 {
				t.Errorf("unexpected snapshot %+v", snap)
			}
		})
	}
}

func TestFetchJobStatus_ConnectionRefused(t *testing.T) {
	withNoServer(t)
	if _, err := fetchJobStatus("some-job", "some-vault"); err == nil {
		t.Error("successful status on a refused connection")
	}
}

// ---------------------------------------------------------------------------
// vault behavior tests
// ---------------------------------------------------------------------------

func TestRunVaultBehavior_NoArgs_PrintsUsage(t *testing.T) {
	out := captureStdout(func() {
		runVaultBehavior([]string{})
	})
	if !strings.Contains(out, "Usage:") {
		t.Errorf("expected Usage in output, got: %q", out)
	}
	if !strings.Contains(out, "behavior") {
		t.Errorf("expected 'behavior' in usage, got: %q", out)
	}
}

func TestRunVaultBehavior_InvalidMode_PrintsError(t *testing.T) {
	oldBase := vaultAdminBase
	defer func() { vaultAdminBase = oldBase }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"config":null,"resolved":{"behavior_mode":"autonomous"}}`))
	}))
	defer srv.Close()
	vaultAdminBase = srv.URL

	out := captureStdout(func() {
		runVaultBehavior([]string{"default", "--mode", "invalid-mode"})
	})
	if !strings.Contains(out, "invalid behavior mode") {
		t.Errorf("expected 'invalid behavior mode' error, got: %q", out)
	}
}

func TestRunVaultBehavior_SetMode_Success(t *testing.T) {
	oldBase := vaultAdminBase
	defer func() { vaultAdminBase = oldBase }()

	var capturedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"config":null,"resolved":{"behavior_mode":"autonomous"}}`))
			return
		}
		buf := new(strings.Builder)
		io.Copy(buf, r.Body)
		capturedBody = buf.String()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	vaultAdminBase = srv.URL

	out := captureStdout(func() {
		runVaultBehavior([]string{"default", "--mode", "selective"})
	})
	if !strings.Contains(out, "selective") {
		t.Errorf("expected 'selective' in success output, got: %q", out)
	}
	if !strings.Contains(capturedBody, "selective") {
		t.Errorf("PUT body should contain 'selective', got: %q", capturedBody)
	}
}

func TestRunVaultBehavior_SetInstructions_Success(t *testing.T) {
	oldBase := vaultAdminBase
	defer func() { vaultAdminBase = oldBase }()

	var capturedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"config":null,"resolved":{"behavior_mode":"autonomous"}}`))
			return
		}
		buf := new(strings.Builder)
		io.Copy(buf, r.Body)
		capturedBody = buf.String()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	vaultAdminBase = srv.URL

	out := captureStdout(func() {
		runVaultBehavior([]string{"default", "--mode", "custom", "--instructions", "remember only errors"})
	})
	if !strings.Contains(out, "custom") {
		t.Errorf("expected 'custom' in success output, got: %q", out)
	}
	if !strings.Contains(capturedBody, "remember only errors") {
		t.Errorf("PUT body should contain instructions, got: %q", capturedBody)
	}
	if !strings.Contains(capturedBody, "behavior_instructions") {
		t.Errorf("PUT body should contain behavior_instructions key, got: %q", capturedBody)
	}
}

func TestRunVaultBehavior_GetCurrentMode_Success(t *testing.T) {
	oldBase := vaultAdminBase
	defer func() { vaultAdminBase = oldBase }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"config":null,"resolved":{"behavior_mode":"prompted","behavior_instructions":""}}`))
	}))
	defer srv.Close()
	vaultAdminBase = srv.URL

	out := captureStdout(func() {
		runVaultBehavior([]string{"default"})
	})
	if !strings.Contains(out, "prompted") {
		t.Errorf("expected 'prompted' in GET output, got: %q", out)
	}
}

func TestRunVault_NoArgs_IncludesBehavior(t *testing.T) {
	out := captureStdout(func() {
		runVault([]string{})
	})
	if !strings.Contains(out, "behavior") {
		t.Errorf("expected 'behavior' in usage, got: %q", out)
	}
}

// ---------------------------------------------------------------------------
// RunVault usage includes clone and merge
// ---------------------------------------------------------------------------

func TestRunVault_NoArgs_IncludesCloneAndMerge(t *testing.T) {
	out := captureStdout(func() {
		runVault([]string{})
	})
	if !strings.Contains(out, "clone") {
		t.Errorf("expected 'clone' in usage, got: %q", out)
	}
	if !strings.Contains(out, "merge") {
		t.Errorf("expected 'merge' in usage, got: %q", out)
	}
}

// ---------------------------------------------------------------------------
// rename tests
// ---------------------------------------------------------------------------

func TestVaultRename_RequiresAtLeastOneArg(t *testing.T) {
	out := captureStdout(func() {
		runVaultRename([]string{})
	})
	if !strings.Contains(out, "Usage:") {
		t.Errorf("expected Usage message for no args, got: %q", out)
	}
}

func TestVaultRename_RequiresTwoArgs(t *testing.T) {
	out := captureStdout(func() {
		runVaultRename([]string{"only-one"})
	})
	if !strings.Contains(out, "Usage:") {
		t.Errorf("expected Usage message, got: %q", out)
	}
}

func TestVaultRename_Success(t *testing.T) {
	oldBase := vaultAdminBase
	defer func() { vaultAdminBase = oldBase }()

	var capturedMethod, capturedPath, capturedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		buf := new(strings.Builder)
		io.Copy(buf, r.Body)
		capturedBody = buf.String()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"old_name":"old-vault","new_name":"new-vault"}`))
	}))
	defer srv.Close()
	vaultAdminBase = srv.URL

	out := captureStdout(func() {
		runVaultRename([]string{"old-vault", "new-vault"})
	})

	if capturedMethod != "POST" {
		t.Errorf("expected POST, got %q", capturedMethod)
	}
	if capturedPath != "/api/admin/vaults/old-vault/rename" {
		t.Errorf("unexpected path: %q", capturedPath)
	}
	if !strings.Contains(capturedBody, `"new_name":"new-vault"`) {
		t.Errorf("body should contain new_name, got: %q", capturedBody)
	}
	if !strings.Contains(out, `Vault renamed from "old-vault" to "new-vault"`) {
		t.Errorf("expected success message, got: %q", out)
	}
}

func TestVaultRename_ServerError(t *testing.T) {
	oldBase := vaultAdminBase
	defer func() { vaultAdminBase = oldBase }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"message":"vault not found"}}`))
	}))
	defer srv.Close()
	vaultAdminBase = srv.URL

	out := captureStdout(func() {
		runVaultRename([]string{"old-vault", "new-vault"})
	})
	if !strings.Contains(out, "vault not found") {
		t.Errorf("expected 'vault not found' error, got: %q", out)
	}
}

func TestVaultRename_ConnectionRefused(t *testing.T) {
	oldBase := vaultAdminBase
	defer func() { vaultAdminBase = oldBase }()

	vaultAdminBase = "http://127.0.0.1:19999"
	out := captureStdout(func() {
		runVaultRename([]string{"old-vault", "new-vault"})
	})
	if !strings.Contains(out, "Error connecting") {
		t.Errorf("expected connection error message, got: %q", out)
	}
}

// ---------------------------------------------------------------------------
// vault plasticity tests
// ---------------------------------------------------------------------------

func TestRunVaultPlasticity_NoName(t *testing.T) {
	out := captureStdout(func() {
		runVaultPlasticity([]string{})
	})
	if !strings.Contains(out, "Usage:") {
		t.Errorf("expected usage message, got: %q", out)
	}
}

func TestRunVaultPlasticity_GetPrintsResolved(t *testing.T) {
	cleanup := withMockVaultServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("expected GET, got %q", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"config":{"preset":"knowledge-graph"},"resolved":{"hop_depth":4,"actr_heb_scale":8}}`))
	})
	defer cleanup()

	out := captureStdout(func() {
		runVaultPlasticity([]string{"research"})
	})
	if !strings.Contains(out, "preset: knowledge-graph") {
		t.Errorf("expected resolved preset in output, got: %q", out)
	}
	if !strings.Contains(out, "hop_depth") {
		t.Errorf("expected resolved config fields in output, got: %q", out)
	}
}

func TestRunVaultPlasticity_SetPresetMergePUT(t *testing.T) {
	var putBody map[string]any
	cleanup := withMockVaultServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case "GET":
			// Existing config carries an unrelated override that must survive the merge.
			w.Write([]byte(`{"config":{"preset":"default","recall_mode":"deep"},"resolved":{}}`))
		case "PUT":
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &putBody)
			w.Write([]byte(`{"config":{},"resolved":{}}`))
		default:
			t.Errorf("unexpected method %q", r.Method)
		}
	})
	defer cleanup()

	out := captureStdout(func() {
		runVaultPlasticity([]string{"research", "--preset", "knowledge-graph"})
	})
	if putBody["preset"] != "knowledge-graph" {
		t.Errorf("expected preset set to knowledge-graph in PUT body, got: %v", putBody)
	}
	if putBody["recall_mode"] != "deep" {
		t.Errorf("expected pre-existing recall_mode preserved (non-destructive merge), got: %v", putBody)
	}
	if !strings.Contains(out, "updated") {
		t.Errorf("expected confirmation message, got: %q", out)
	}
}

func TestRunVaultPlasticity_SetFieldsCoercion(t *testing.T) {
	var putBody map[string]any
	cleanup := withMockVaultServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" {
			w.Write([]byte(`{"config":{},"resolved":{}}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &putBody)
		w.Write([]byte(`{"config":{},"resolved":{}}`))
	})
	defer cleanup()

	captureStdout(func() {
		runVaultPlasticity([]string{"research",
			"--set", "hop_depth=4",
			"--set", "hebbian_enabled=false",
			"--set", "actr_heb_scale=8.0",
			"--set", "traversal_profile=causal",
		})
	})
	// JSON numbers decode to float64; bools to bool; strings to string.
	if v, ok := putBody["hop_depth"].(float64); !ok || v != 4 {
		t.Errorf("expected hop_depth=4 (number), got: %v (%T)", putBody["hop_depth"], putBody["hop_depth"])
	}
	if v, ok := putBody["hebbian_enabled"].(bool); !ok || v != false {
		t.Errorf("expected hebbian_enabled=false (bool), got: %v (%T)", putBody["hebbian_enabled"], putBody["hebbian_enabled"])
	}
	if v, ok := putBody["actr_heb_scale"].(float64); !ok || v != 8.0 {
		t.Errorf("expected actr_heb_scale=8.0 (number), got: %v (%T)", putBody["actr_heb_scale"], putBody["actr_heb_scale"])
	}
	if putBody["traversal_profile"] != "causal" {
		t.Errorf("expected traversal_profile=causal (string), got: %v", putBody["traversal_profile"])
	}
}

func TestRunVaultPlasticity_InvalidPreset(t *testing.T) {
	out := captureStdout(func() {
		runVaultPlasticity([]string{"research", "--preset", "bogus"})
	})
	if !strings.Contains(out, "unknown preset") {
		t.Errorf("expected unknown-preset error, got: %q", out)
	}
}

func TestRunVaultPlasticity_UnknownField(t *testing.T) {
	out := captureStdout(func() {
		runVaultPlasticity([]string{"research", "--set", "not_a_field=1"})
	})
	if !strings.Contains(out, "unknown plasticity field") {
		t.Errorf("expected unknown-field error, got: %q", out)
	}
}

func TestRunVaultPlasticity_InvalidValue(t *testing.T) {
	out := captureStdout(func() {
		runVaultPlasticity([]string{"research", "--set", "hop_depth=abc"})
	})
	if !strings.Contains(out, "invalid value") {
		t.Errorf("expected invalid-value error, got: %q", out)
	}
}

func TestVaultSpaceCommands(t *testing.T) {
	for _, tc := range []struct {
		args                  []string
		input, method, suffix string
		status                int
		failure               string
	}{
		{[]string{"status", "library"}, "", "GET", "", 200, ""},
		{[]string{"rollback", "library", "--yes"}, "", "POST", "/rollback", 200, ""},
		{[]string{"rollback", "library"}, "library\n", "POST", "/rollback", 409, "grace expired"},
		{[]string{"rollback", "library"}, "different\n", "", "", 0, "cancelled"},
		{[]string{"status", "library", "--yes"}, "", "", "", 0, "Usage"},
		{[]string{"rollback", "../other", "--yes"}, "", "", "", 0, "Usage"},
		{[]string{"rollback", "library", "--force"}, "", "", "", 0, "Usage"},
		{[]string{"list"}, "", "", "", 0, "Usage"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cleanup := withMockVaultServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.method, r.Method)
				assert.Equal(t, "/api/admin/vaults/library/space"+tc.suffix, r.URL.RequestURI())
				cookie, err := r.Cookie("muninn_session")
				if assert.NoError(t, err) {
					assert.Equal(t, "test-session", cookie.Value)
				}
				if tc.status == 409 {
					w.WriteHeader(409)
					io.WriteString(w, `{"error":{"message":"grace expired"}}`)
					return
				}
				io.WriteString(w, `{"vault":"library","active":{"model":"custom"},"rollback_eligible":true}`)
			})
			defer cleanup()
			vaultCookieHost = hostOf(vaultAdminBase)
			var err error
			out := captureStdout(func() { err = runVaultSpace(tc.args, strings.NewReader(tc.input)) })
			if tc.failure != "" {
				assert.ErrorContains(t, err, tc.failure)
				return
			}
			assert.NoError(t, err)
			assert.JSONEq(t, `{"vault":"library","active":{"model":"custom"},"rollback_eligible":true}`, out)
		})
	}
}
