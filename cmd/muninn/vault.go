package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
)

func printVaultUsage() {
	fmt.Println("Usage: muninn vault <command> [flags]")
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  create      <name> [--public]                    Create and register a new vault")
	fmt.Println("  list        [--pattern <glob>]                   List vaults (every vault when signed in as admin)")
	fmt.Println("  delete      <name> [--yes] [--force]             Delete a vault and all its memories")
	fmt.Println("  clear       <name> [--yes] [--force]             Remove all memories from a vault")
	fmt.Println("  clone       <source> <new-name>                  Clone a vault into a new vault")
	fmt.Println("  merge       <source> <target> [--delete-source] [--yes]  Merge source into target vault")
	fmt.Println("  export      --vault <name> [--output <file>] [--reset-metadata]  Export vault to .muninn archive")
	fmt.Println("  export-markdown --vault <name> [--output <file>] [--all-vaults]  Export vault notes to markdown .tgz")
	fmt.Println("  import      <file> --vault <name> [--reset-metadata]             Import .muninn archive into new vault")
	fmt.Println("  reindex-fts <name>                               Rebuild FTS index with Porter2 stemming")
	fmt.Println("  reindex-hnsw <name>                              Rebuild the vector graph in the background")
	fmt.Println("  repair-watermark-reset <name> --which <evolve|assoc_weight|all>  Re-arm a repair pass on this node")
	fmt.Println("  rename      <old-name> <new-name>                  Rename a vault (metadata only)")
	fmt.Println("  reembed     <name>                               Clear embeddings and re-embed with current model")
	fmt.Println("  recall-mode <vault> [mode]                        Get or set default recall mode")
	fmt.Println("  behavior    <vault> [--mode <mode>] [--instructions <text>]  Get or set vault behavior mode")
	fmt.Println("  plasticity  <vault> [--preset <name>] [--set <key>=<value>]...  Get or set vault plasticity config")
	fmt.Println()
	fmt.Println("Auth flags (MySQL-style, optional):")
	fmt.Println("  -u <user>         Admin username (default: root)")
	fmt.Println("  -p                Prompt for password")
	fmt.Println("  -p<password>      Inline password (no space)")
	fmt.Println("  -h <host:port>    Server host:port (default: 127.0.0.1:8475)")
}

func runVault(args []string) {
	if len(args) == 0 {
		printVaultUsage()
		return
	}

	// Parse auth flags (-u, -p, -h), leaving the subcommand and its args.
	remaining, username, password, prompted := parseAdminFlags(args)
	if len(remaining) == 0 {
		printVaultUsage()
		return
	}

	sub := remaining[0]
	subArgs := remaining[1:]

	// "list": every vault on the server is an admin's answer. Without an admin
	// session the server lists only the vault open to the caller, so sign in
	// when that is possible without getting in the way — with the credentials
	// given, or the defaults — and say so plainly when the list is the short
	// one. It never prompts unless -p asked it to.
	if sub == "list" {
		signIn := signInForVaultList(username, password, prompted)
		// Signed in means signed in to the server the list comes from. A
		// session issued by another host is not sent there (sessionCookieFor).
		if signIn == signedIn && !signedInTo(vaultAdminBase) {
			signIn = signInElsewhere
		}
		outcome := runVaultList(subArgs)
		printVaultListNotice(signIn, outcome)
		if code := vaultListExitCode(signIn, outcome); code != 0 {
			osExit(code)
		}
		return
	}

	// Validate the subcommand before authenticating so typos get fast feedback.
	switch sub {
	case "create", "delete", "clear", "clone", "merge", "rename", "export", "export-markdown", "import", "reindex-fts", "reindex-hnsw", "repair-watermark-reset", "reembed", "recall-mode", "behavior", "plasticity":
	default:
		fmt.Printf("Unknown vault command: %q\n", sub)
		printVaultUsage()
		return
	}

	// Authenticate with the admin API.
	if err := authenticateAdmin(username, password, prompted); err != nil {
		fmt.Fprintf(os.Stderr, "Authentication failed: %v\n", err)
		fmt.Fprintln(os.Stderr, "Is muninn running? Try: muninn status")
		osExit(1)
		return
	}

	switch sub {
	case "create":
		runVaultCreate(subArgs)
	case "delete":
		runVaultDelete(subArgs)
	case "clear":
		runVaultClear(subArgs)
	case "clone":
		runVaultClone(subArgs)
	case "rename":
		runVaultRename(subArgs)
	case "merge":
		runVaultMerge(subArgs)
	case "export", "export-markdown":
		export := runVaultExport
		if sub == "export-markdown" {
			export = runVaultExportMarkdown
		}
		if err := export(subArgs); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			osExit(1)
		}
	case "import":
		runVaultImport(subArgs)
	case "reindex-fts":
		runVaultReindexFTS(subArgs)
	case "reindex-hnsw":
		runVaultReindexHNSW(subArgs)
	case "repair-watermark-reset":
		runVaultRepairWatermarkReset(subArgs)
	case "reembed":
		runVaultReembed(subArgs)
	case "recall-mode":
		runVaultRecallMode(subArgs)
	case "behavior":
		runVaultBehavior(subArgs)
	case "plasticity":
		runVaultPlasticity(subArgs)
	}
}

// ---------------------------------------------------------------------------
// vault create
// ---------------------------------------------------------------------------

func runVaultCreate(args []string) {
	var name string
	var public bool

	for _, a := range args {
		switch a {
		case "--public":
			public = true
		default:
			if !strings.HasPrefix(a, "-") && name == "" {
				name = a
			}
		}
	}

	if name == "" {
		fmt.Println("Usage: muninn vault create <vault-name> [--public]")
		fmt.Println()
		fmt.Println("  Registers a new vault in the auth store.")
		fmt.Println("  By default the vault is locked (API key required). Use --public to allow open access.")
		fmt.Println("  The vault will appear in 'muninn vault list' immediately after creation.")
		return
	}

	bodyBytes, err := json.Marshal(map[string]any{"name": name, "public": public})
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	reqURL := fmt.Sprintf("%s/api/admin/vaults/config", vaultAdminBase)
	client := httpClientForURL(reqURL, 10*time.Second)
	req, err := http.NewRequest("PUT", reqURL, bytes.NewReader(bodyBytes))
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	addSessionCookie(req)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		printHTTPError(resp)
		return
	}

	fmt.Printf("  Vault %q created.\n", name)
	if public {
		fmt.Println("  Access: public (no API key required)")
	} else {
		fmt.Println("  Access: locked (API key required — use 'muninn api-key create' to generate one)")
	}
}

func runVaultDelete(args []string) {
	name, yes, force := parseVaultArgs(args, "delete")
	if name == "" {
		return
	}
	if !yes && !confirmVaultAction(name, "delete") {
		fmt.Println("Cancelled.")
		return
	}
	doVaultRequestForce("DELETE",
		fmt.Sprintf("%s/api/admin/vaults/%s", vaultAdminBase, url.PathEscape(name)),
		"Vault deleted.", force)
}

func runVaultClear(args []string) {
	name, yes, force := parseVaultArgs(args, "clear")
	if name == "" {
		return
	}
	if !yes && !confirmVaultAction(name, "clear") {
		fmt.Println("Cancelled.")
		return
	}
	doVaultRequestForce("POST",
		fmt.Sprintf("%s/api/admin/vaults/%s/clear", vaultAdminBase, url.PathEscape(name)),
		"Vault cleared.", force)
}

// ---------------------------------------------------------------------------
// vault list
// ---------------------------------------------------------------------------

// vaultListOutcome is what happened when `vault list` asked the server.
type vaultListOutcome int

const (
	vaultsListed         vaultListOutcome = iota // the server answered with a list, which was printed
	vaultListRefused                             // 401: the server lists nothing to this caller
	vaultListUnreachable                         // the server could not be reached
	vaultListFailed                              // any other failure, already reported
)

// printVaultListNotice says what the list just printed is, when it is not
// every vault. Each line is true of the case it is printed in:
//
//   - Signed in as admin to the server that answered, the list is complete and
//     there is nothing to add.
//   - Not signed in, the server answers a caller with no credential with the
//     ONE vault that request is on, the default vault, and only when that vault
//     is public (SEC-25). It is not "the public vaults": another public vault
//     is not listed either.
//   - Not signed in with the default vault locked, the server lists nothing.
//   - When the server was not reached, or failed some other way, nothing was
//     listed and the error already printed is the whole story.
//
// It also says why there is no session, because the reasons call for different
// things: the default credentials were refused, none were tried because the
// server is another machine, or the session held belongs to another host.
func printVaultListNotice(signIn vaultSignIn, outcome vaultListOutcome) {
	if signIn == signedIn || (outcome != vaultsListed && outcome != vaultListRefused) {
		return
	}
	const howTo = "To list every vault: muninn vault list -u <admin user> -p"
	if outcome == vaultsListed {
		fmt.Println()
		fmt.Println("Not signed in as admin, so this is not every vault. Without a sign-in the")
		fmt.Println("server lists only the default vault, and only because it is public. No")
		fmt.Println("other vault is listed, public ones included.")
	} else {
		fmt.Println("Not signed in as admin, and the default vault is not public, so the server")
		fmt.Println("lists no vaults to this command.")
	}
	switch signIn {
	case signInNotAttempted:
		fmt.Println("No credentials were given, and the default ones are not sent to another machine.")
	case signInElsewhere:
		fmt.Println("The sign-in went to a different host from the one the list came from, and a")
		fmt.Println("session is sent only to the host that issued it. Set MUNINNDB_UI_URL to the")
		fmt.Println("sign-in address of the server you are listing, or use -h.")
	}
	fmt.Println(howTo)
}

// vaultListExitCode is the status `vault list` and `show vaults` exit with. It
// is zero only when a list was printed and nothing the user asked for failed:
// a script must be able to tell a list from no list, and a refused password
// from a short list.
func vaultListExitCode(signIn vaultSignIn, outcome vaultListOutcome) int {
	if outcome != vaultsListed || signIn == signInRefused {
		return 1
	}
	return 0
}

func runVaultList(args []string) vaultListOutcome {
	var pattern string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--pattern":
			if i+1 < len(args) {
				i++
				pattern = args[i]
			}
		case strings.HasPrefix(a, "--pattern="):
			pattern = strings.TrimPrefix(a, "--pattern=")
		case !strings.HasPrefix(a, "-") && pattern == "":
			pattern = a
		}
	}

	apiURL := vaultAdminBase + "/api/vaults"
	resp, err := getWithAdminSession(apiURL)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return vaultListUnreachable
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		// Not an error to report by number: the server lists nothing to a caller
		// it has no session for when the default vault is locked. The caller
		// says so (printVaultListNotice).
		return vaultListRefused
	}
	if resp.StatusCode != http.StatusOK {
		fmt.Printf("Error: HTTP %d\n", resp.StatusCode)
		return vaultListFailed
	}

	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		fmt.Printf("Error parsing response: %v\n", err)
		return vaultListFailed
	}

	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		var wrapped map[string][]string
		if err2 := json.Unmarshal(raw, &wrapped); err2 == nil {
			names = wrapped["vaults"]
		}
	}

	if len(names) == 0 {
		fmt.Println("No vaults found.")
		return vaultsListed
	}

	var matched int
	for _, name := range names {
		if pattern != "" {
			ok, _ := path.Match(pattern, name)
			if !ok {
				continue
			}
		}
		matched++
		fmt.Printf("  %s\n", name)
	}

	if pattern != "" {
		fmt.Printf("\n  %d of %d vaults matched %q\n", matched, len(names), pattern)
	} else {
		fmt.Printf("\n  %d vault(s)\n", matched)
	}
	return vaultsListed
}

// parseVaultArgs parses: <name> [--yes|-y] [--force|-f]
func parseVaultArgs(args []string, cmd string) (name string, yes bool, force bool) {
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "--force", "-f":
			force = true
		default:
			if !strings.HasPrefix(a, "-") {
				name = a
			}
		}
	}
	if name == "" {
		fmt.Printf("Usage: muninn vault %s <vault-name> [--yes] [--force]\n", cmd)
	}
	return
}

// confirmVaultAction prompts the user to type the vault name to confirm.
func confirmVaultAction(name, action string) bool {
	fmt.Printf("\n  WARNING: This will %s vault %q and all its memories.\n", action, name)
	fmt.Printf("  Type the vault name to confirm: ")
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Scan()
	typed := strings.TrimSpace(scanner.Text())
	if typed != name {
		fmt.Printf("  Confirmation did not match %q.\n", name)
		return false
	}
	return true
}

func doVaultRequestForce(method, reqURL, successMsg string, force bool) {
	client := httpClientForURL(reqURL, 10*time.Second)
	req, err := http.NewRequest(method, reqURL, nil)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	if force {
		req.Header.Set("X-Allow-Default", "true")
	}
	addSessionCookie(req)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNoContent:
		fmt.Println(" ", successMsg)
	case http.StatusNotFound:
		fmt.Println("  Vault not found.")
	case http.StatusConflict:
		if !force {
			fmt.Println("  Protected vault. Use --force to operate on the default vault.")
		} else {
			fmt.Println("  Protected vault. Cannot override.")
		}
	case http.StatusUnauthorized:
		fmt.Println("  Not authenticated. Use -u <user> -p to authenticate.")
	default:
		fmt.Printf("  Error: HTTP %d\n", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// vault clone
// ---------------------------------------------------------------------------

func runVaultClone(args []string) {
	if len(args) < 2 {
		fmt.Println("Usage: muninn vault clone <source-vault> <new-name>")
		return
	}
	source := args[0]
	newName := args[1]

	fmt.Printf("Cloning vault %q to %q...\n", source, newName)

	bodyBytes, err := json.Marshal(map[string]any{"new_name": newName})
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req, err := http.NewRequest("POST",
		fmt.Sprintf("%s/api/admin/vaults/%s/clone", vaultAdminBase, url.PathEscape(source)),
		bytes.NewReader(bodyBytes))
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	addSessionCookie(req)

	client := httpClientForURL(req.URL.String(), 10*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		printHTTPError(resp)
		return
	}

	var result struct {
		JobID string `json:"job_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.JobID == "" {
		fmt.Println("  Error: could not read job ID from response.")
		return
	}

	pollProgressBar(result.JobID, source)
}

// ---------------------------------------------------------------------------
// vault rename
// ---------------------------------------------------------------------------

func runVaultRename(args []string) {
	if len(args) < 2 {
		fmt.Println("Usage: muninn vault rename <old-name> <new-name>")
		return
	}
	oldName := args[0]
	newName := args[1]

	bodyBytes, err := json.Marshal(map[string]any{"new_name": newName})
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req, err := http.NewRequest("POST",
		fmt.Sprintf("%s/api/admin/vaults/%s/rename", vaultAdminBase, url.PathEscape(oldName)),
		bytes.NewReader(bodyBytes))
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	addSessionCookie(req)

	client := httpClientForURL(req.URL.String(), 10*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		printHTTPError(resp)
		return
	}

	fmt.Printf("  Vault renamed from %q to %q.\n", oldName, newName)
}

// ---------------------------------------------------------------------------
// vault merge
// ---------------------------------------------------------------------------

func runVaultMerge(args []string) {
	var source, target string
	var deleteSource, yes bool

	for i, a := range args {
		switch {
		case a == "--delete-source":
			deleteSource = true
		case a == "--yes" || a == "-y":
			yes = true
		case source == "" && !strings.HasPrefix(a, "-"):
			source = a
		case target == "" && !strings.HasPrefix(a, "-") && i > 0:
			target = a
		}
	}

	if source == "" || target == "" {
		fmt.Println("Usage: muninn vault merge <source> <target> [--delete-source] [--yes]")
		return
	}

	if source == target {
		fmt.Fprintln(os.Stderr, "Error: cannot merge a vault into itself")
		osExit(1)
		return
	}

	if !yes {
		fmt.Printf("\n  Merge Vault Wizard\n")
		fmt.Printf("  Source: %q\n", source)
		fmt.Printf("  Target: %q\n", target)
		if deleteSource {
			fmt.Printf("  Source vault will be deleted after merge.\n")
		}
		fmt.Printf("\n  Type 'merge' to confirm: ")
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Scan()
		if strings.TrimSpace(scanner.Text()) != "merge" {
			fmt.Println("Cancelled.")
			return
		}
	}

	fmt.Printf("Merging %q into %q...\n", source, target)

	bodyBytes, err := json.Marshal(map[string]any{"target": target, "delete_source": deleteSource})
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req, err := http.NewRequest("POST",
		fmt.Sprintf("%s/api/admin/vaults/%s/merge-into", vaultAdminBase, url.PathEscape(source)),
		bytes.NewReader(bodyBytes))
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	addSessionCookie(req)

	client := httpClientForURL(req.URL.String(), 10*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		printHTTPError(resp)
		return
	}

	var result struct {
		JobID string `json:"job_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.JobID == "" {
		fmt.Println("  Error: could not read job ID from response.")
		return
	}

	pollProgressBar(result.JobID, source)
}

// ---------------------------------------------------------------------------
// vault reindex-fts
// ---------------------------------------------------------------------------

func runVaultReindexFTS(args []string) {
	var vaultName string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && vaultName == "" {
			vaultName = a
		}
	}
	if vaultName == "" {
		fmt.Println("Usage: muninn vault reindex-fts <vault-name>")
		fmt.Println("  Rebuilds the FTS index for the vault using the current Porter2-stemmed tokenizer.")
		fmt.Println("  Old posting lists are deleted and re-created with stemmed tokens.")
		fmt.Println("  After this completes, the vault FTS version marker is set to 1.")
		return
	}

	fmt.Printf("Re-indexing FTS for vault %q...\n", vaultName)

	reqURL := fmt.Sprintf("%s/api/admin/vaults/%s/reindex-fts", vaultAdminBase, url.PathEscape(vaultName))
	client := httpClientForURL(reqURL, 30*time.Minute)
	req, err := http.NewRequest("POST", reqURL, nil)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	addSessionCookie(req)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var result struct {
			Vault            string `json:"vault"`
			EngramsReindexed int64  `json:"engrams_reindexed"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			fmt.Println("  Done (could not parse response).")
			return
		}
		fmt.Printf("  Re-indexed %d engrams in vault %q.\n", result.EngramsReindexed, result.Vault)
		fmt.Println("  FTS version marker set to 1 (Porter2 stemming active).")
	case http.StatusNotFound:
		fmt.Println("  Vault not found.")
	case http.StatusUnauthorized:
		fmt.Println("  Not authenticated. Use -u <user> -p to authenticate.")
	default:
		printHTTPError(resp)
	}
}

// ---------------------------------------------------------------------------
// vault reindex-hnsw
// ---------------------------------------------------------------------------

func runVaultReindexHNSW(args []string) {
	var vaultName string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && vaultName == "" {
			vaultName = a
		}
	}
	if vaultName == "" {
		fmt.Println("Usage: muninn vault reindex-hnsw <vault-name>")
		fmt.Println("  Rebuilds the vault's vector graph in the background. Vector search keeps")
		fmt.Println("  working from the current graph until the rebuilt one replaces it.")
		fmt.Println("  Progress: hnsw_rebuild in the admin observability snapshot.")
		return
	}
	reqURL := fmt.Sprintf("%s/api/admin/vaults/%s/reindex-hnsw", vaultAdminBase, url.PathEscape(vaultName))
	client := httpClientForURL(reqURL, 30*time.Second)
	req, err := http.NewRequest("POST", reqURL, nil)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	addSessionCookie(req)
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusAccepted:
		fmt.Printf("  Vector graph rebuild queued for vault %q (runs in the background).\n", vaultName)
	case http.StatusConflict:
		fmt.Println("  A rebuild of this vault is already in progress.")
	case http.StatusNotFound:
		fmt.Println("  Vault not found.")
	case http.StatusUnauthorized:
		fmt.Println("  Not authenticated. Use -u <user> -p to authenticate.")
	default:
		printHTTPError(resp)
	}
}

// ---------------------------------------------------------------------------
// vault repair-watermark-reset
// ---------------------------------------------------------------------------

// runVaultRepairWatermarkReset is the #761 operator escape hatch: deletes a
// per-vault repair watermark (0x2B evolve entity-link repair, 0x2E full-weight
// association repair, or both) so the next boot re-scans instead of trusting a
// prior clean pass. Node-local: neither repair pass is leader-gated or
// replicated (each cluster node runs its own startup pass), so this resets
// only the node this CLI is pointed at (-h); an operator suspecting several
// nodes are affected runs it once per node.
func runVaultRepairWatermarkReset(args []string) {
	var vaultName, which string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--which" && i+1 < len(args):
			i++
			which = args[i]
		case strings.HasPrefix(a, "--which="):
			which = strings.TrimPrefix(a, "--which=")
		case !strings.HasPrefix(a, "-") && vaultName == "":
			vaultName = a
		}
	}
	if vaultName == "" || which == "" {
		fmt.Println("Usage: muninn vault repair-watermark-reset <vault-name> --which <evolve|assoc_weight|all>")
		fmt.Println("  Deletes the named repair watermark on THIS node so the next boot re-scans.")
		fmt.Println("  Neither repair pass is leader-gated or replicated — run this once per node")
		fmt.Println("  you suspect is affected (use -h <host:port> to target a specific node).")
		return
	}

	fmt.Printf("Resetting repair watermark %q for vault %q...\n", which, vaultName)

	bodyBytes, err := json.Marshal(map[string]string{"which": which})
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	reqURL := fmt.Sprintf("%s/api/admin/vaults/%s/repair-watermark/reset", vaultAdminBase, url.PathEscape(vaultName))
	client := httpClientForURL(reqURL, 30*time.Second)
	req, err := http.NewRequest("POST", reqURL, bytes.NewReader(bodyBytes))
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	addSessionCookie(req)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var result struct {
			Vault string `json:"vault"`
			Which string `json:"which"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			fmt.Println("  Done (could not parse response).")
			return
		}
		fmt.Printf("  Watermark %q reset for vault %q. It will re-scan on this node's next boot.\n", result.Which, result.Vault)
	case http.StatusBadRequest:
		printHTTPError(resp)
	case http.StatusNotFound:
		fmt.Println("  Vault not found.")
	case http.StatusUnauthorized:
		fmt.Println("  Not authenticated. Use -u <user> -p to authenticate.")
	default:
		printHTTPError(resp)
	}
}

// ---------------------------------------------------------------------------
// vault reembed
// ---------------------------------------------------------------------------

func runVaultReembed(args []string) {
	var vaultName string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && vaultName == "" {
			vaultName = a
		}
	}
	if vaultName == "" {
		fmt.Println("Usage: muninn vault reembed <vault-name>")
		fmt.Println("  Clears stale embeddings and lets the RetroactiveProcessor")
		fmt.Println("  re-embed every engram with the current embedding model.")
		fmt.Println("  The vault stays queryable during migration (degraded recall).")
		return
	}

	fmt.Printf("Re-embedding vault %q...\n", vaultName)

	reqURL := fmt.Sprintf("%s/api/admin/vaults/%s/reembed", vaultAdminBase, url.PathEscape(vaultName))
	client := httpClientForURL(reqURL, 30*time.Second)
	req, err := http.NewRequest("POST", reqURL, nil)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	addSessionCookie(req)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		printHTTPError(resp)
		return
	}

	var result struct {
		JobID string `json:"job_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.JobID == "" {
		fmt.Println("  Error: could not read job ID from response.")
		return
	}

	pollProgressBar(result.JobID, vaultName)
	fmt.Println("  Embedding flags cleared. RetroactiveProcessor will re-embed in the background.")
	fmt.Println("  Monitor progress: GET /api/admin/embed/status")
}

// ---------------------------------------------------------------------------
// progress bar
// ---------------------------------------------------------------------------

type statusSnap struct {
	Status       string  `json:"status"`
	Phase        string  `json:"phase"`
	CopyTotal    int64   `json:"copy_total"`
	CopyCurrent  int64   `json:"copy_current"`
	IndexTotal   int64   `json:"index_total"`
	IndexCurrent int64   `json:"index_current"`
	Pct          float64 `json:"pct"`
	Error        string  `json:"error,omitempty"`
}

// printHTTPError decodes and prints the JSON error body from a non-success response.
func printHTTPError(resp *http.Response) {
	fmt.Printf("  Error: %v\n", responseError(resp))
}

func responseError(resp *http.Response) error {
	var errResp struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&errResp); err == nil && errResp.Error.Message != "" {
		return errors.New(errResp.Error.Message)
	}
	return fmt.Errorf("HTTP %d", resp.StatusCode)
}

const pollTimeout = 30 * time.Minute

func pollProgressBar(jobID, vaultName string) {
	isTTY := isTerminal()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(pollTimeout)

	for {
		select {
		case <-deadline:
			if isTTY {
				fmt.Println()
			}
			fmt.Printf("Timed out after %s waiting for job to complete.\n", pollTimeout)
			fmt.Printf("The job may still be running on the server.\n")
			fmt.Printf("Check status: muninn vault job-status %s\n", jobID)
			os.Exit(1)
		case <-ticker.C:
			snap := fetchJobStatus(jobID, vaultName)
			if snap == nil {
				fmt.Println("Job not found.")
				return
			}

			bar := renderBar(*snap)
			if isTTY {
				fmt.Printf("\r%s", bar)
			} else {
				fmt.Printf("%s\n", bar)
			}

			if snap.Status == "done" {
				if isTTY {
					fmt.Println()
				}
				fmt.Println("Done!")
				return
			}
			if snap.Status == "error" {
				if isTTY {
					fmt.Println()
				}
				fmt.Printf("Error: %s\n", snap.Error)
				return
			}
		}
	}
}

func fetchJobStatus(jobID, vaultName string) *statusSnap {
	u := fmt.Sprintf("%s/api/admin/vaults/%s/job-status?job_id=%s",
		vaultAdminBase, url.PathEscape(vaultName), url.QueryEscape(jobID))
	client := httpClientForURL(u, 5*time.Second)
	req, _ := http.NewRequest("GET", u, nil)
	addSessionCookie(req)
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var snap statusSnap
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		return nil
	}
	return &snap
}

func renderBar(snap statusSnap) string {
	pct := snap.Pct
	filled := int(pct / 5) // 20-char bar
	if filled > 20 {
		filled = 20
	}
	bar := strings.Repeat("█", filled) + strings.Repeat("░", 20-filled)
	phase := "Copying"
	current, total := snap.CopyCurrent, snap.CopyTotal
	if snap.Phase == "indexing" {
		phase = "Re-indexing"
		current, total = snap.IndexCurrent, snap.IndexTotal
	}
	return fmt.Sprintf("[%s] %5.1f%%  %s  (%d/%d)",
		bar, pct, phase, current, total)
}

func isTerminal() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// ---------------------------------------------------------------------------
// vault export
// ---------------------------------------------------------------------------

func runVaultExport(args []string) error {
	var vaultName, outputFile string
	var resetMetadata bool

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--vault" || a == "-v":
			if i+1 < len(args) {
				i++
				vaultName = args[i]
			}
		case strings.HasPrefix(a, "--vault="):
			vaultName = strings.TrimPrefix(a, "--vault=")
		case a == "--output" || a == "-o":
			if i+1 < len(args) {
				i++
				outputFile = args[i]
			}
		case strings.HasPrefix(a, "--output="):
			outputFile = strings.TrimPrefix(a, "--output=")
		case a == "--reset-metadata":
			resetMetadata = true
		case !strings.HasPrefix(a, "-") && vaultName == "":
			vaultName = a
		}
	}

	if vaultName == "" {
		return errors.New("Usage: muninn vault export --vault <name> [--output <file>] [--reset-metadata]")
	}

	if outputFile == "" {
		outputFile = vaultName + ".muninn"
	}

	exportURL := fmt.Sprintf("%s/api/admin/vaults/%s/export", vaultAdminBase, url.PathEscape(vaultName))
	if resetMetadata {
		exportURL += "?reset_metadata=true"
	}

	fmt.Printf("Exporting vault %q to %q...\n", vaultName, outputFile)

	return downloadVaultArchive(exportURL, outputFile)
}

// ---------------------------------------------------------------------------
// vault export-markdown
// ---------------------------------------------------------------------------

func runVaultExportMarkdown(args []string) error {
	var vaultName, outputFile string
	var allVaults bool

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--vault" || a == "-v":
			if i+1 < len(args) {
				i++
				vaultName = args[i]
			}
		case strings.HasPrefix(a, "--vault="):
			vaultName = strings.TrimPrefix(a, "--vault=")
		case a == "--output" || a == "-o":
			if i+1 < len(args) {
				i++
				outputFile = args[i]
			}
		case strings.HasPrefix(a, "--output="):
			outputFile = strings.TrimPrefix(a, "--output=")
		case a == "--all-vaults":
			allVaults = true
		case !strings.HasPrefix(a, "-") && vaultName == "":
			vaultName = a
		}
	}

	if allVaults {
		names, err := listVaultNamesAdmin()
		if err != nil {
			return fmt.Errorf("listing vaults: %w", err)
		}
		var failures []error
		for _, name := range names {
			fmt.Printf("Exporting vault %q...\n", name)
			dest := filepath.Join(outputFile, name+".markdown.tgz")
			if err := exportVaultMarkdownOne(name, dest); err != nil {
				failures = append(failures, fmt.Errorf("exporting %q: %w", name, err))
			}
		}
		return errors.Join(failures...)
	}

	if vaultName == "" {
		return errors.New("Usage: muninn vault export-markdown --vault <name> [--output <file>] [--all-vaults]")
	}

	if outputFile == "" {
		outputFile = vaultName + ".markdown.tgz"
	}

	return exportVaultMarkdownOne(vaultName, outputFile)
}

func exportVaultMarkdownOne(vaultName, outputFile string) error {
	exportURL := fmt.Sprintf("%s/api/admin/vaults/%s/export-markdown", vaultAdminBase, url.PathEscape(vaultName))
	return downloadVaultArchive(exportURL, outputFile)
}

func downloadVaultArchive(exportURL, outputFile string) error {
	client := httpClientForURL(exportURL, 30*time.Minute)
	req, err := http.NewRequest("GET", exportURL, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	addSessionCookie(req)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connecting to MuninnDB: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}

	if info, err := os.Lstat(outputFile); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to replace non-regular file %q", outputFile)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(outputFile), ".muninn-export-*.tmp")
	if err != nil {
		return fmt.Errorf("create output file: %w", err)
	}
	defer os.Remove(f.Name())

	n, err := copyVaultArchive(f, resp.Body)
	closeErr := f.Close()
	if err != nil {
		return fmt.Errorf("writing archive: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close archive: %w", closeErr)
	}
	if err := os.Rename(f.Name(), outputFile); err != nil {
		return fmt.Errorf("save archive: %w", err)
	}
	fmt.Printf("  Exported %d bytes to %q\n", n, outputFile)
	return nil
}

func copyVaultArchive(dst *os.File, src io.Reader) (int64, error) {
	gz, err := gzip.NewReader(io.TeeReader(src, dst))
	if err != nil {
		return 0, err
	}
	defer gz.Close()
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return 0, err
	}
	return dst.Seek(0, io.SeekCurrent)
}

// listVaultNamesAdmin lists every vault on the server. It needs the admin
// session its callers have already signed in for: without one the server
// answers with the caller's own vault only, and "all vaults" would quietly
// mean one.
func listVaultNamesAdmin() ([]string, error) {
	apiURL := vaultAdminBase + "/api/vaults"
	resp, err := getWithAdminSession(apiURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var names []string
	if err := json.NewDecoder(resp.Body).Decode(&names); err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// ---------------------------------------------------------------------------
// vault import
// ---------------------------------------------------------------------------

func runVaultImport(args []string) {
	var filePath, vaultName string
	var resetMetadata bool

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--vault" || a == "-v":
			if i+1 < len(args) {
				i++
				vaultName = args[i]
			}
		case strings.HasPrefix(a, "--vault="):
			vaultName = strings.TrimPrefix(a, "--vault=")
		case a == "--reset-metadata":
			resetMetadata = true
		case !strings.HasPrefix(a, "-") && filePath == "":
			filePath = a
		}
	}

	if filePath == "" || vaultName == "" {
		fmt.Println("Usage: muninn vault import <file> --vault <name> [--reset-metadata]")
		return
	}

	f, err := os.Open(filePath)
	if err != nil {
		fmt.Printf("Error opening archive: %v\n", err)
		return
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		fmt.Printf("Error stat-ing archive: %v\n", err)
		return
	}

	importURL := fmt.Sprintf("%s/api/admin/vaults/import?vault=%s", vaultAdminBase, url.QueryEscape(vaultName))
	if resetMetadata {
		importURL += "&reset_metadata=true"
	}

	fmt.Printf("Importing %q into vault %q...\n", filePath, vaultName)

	client := httpClientForURL(importURL, 30*time.Minute)
	req, err := http.NewRequest("POST", importURL, f)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	req.ContentLength = stat.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	addSessionCookie(req)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		fmt.Println("Is muninn running? Try: muninn status")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		printHTTPError(resp)
		return
	}

	var result struct {
		JobID string `json:"job_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.JobID == "" {
		fmt.Println("  Error: could not read job ID from response.")
		return
	}

	pollProgressBar(result.JobID, vaultName)
}

// ---------------------------------------------------------------------------
// vault recall-mode
// ---------------------------------------------------------------------------

func runVaultRecallMode(args []string) {
	if len(args) == 0 {
		fmt.Println("Usage: muninn vault recall-mode <vault> [mode]")
		fmt.Println()
		fmt.Println("  With one argument, prints the vault's default recall mode.")
		fmt.Println("  With two arguments, sets the vault's default recall mode.")
		fmt.Println()
		fmt.Println("  Valid modes: semantic, recent, balanced, deep")
		return
	}

	vaultName := args[0]
	plasticityURL := fmt.Sprintf("%s/api/admin/vault/%s/plasticity", vaultAdminBase, url.PathEscape(vaultName))

	if len(args) == 1 {
		// GET current recall mode
		client := httpClientForURL(plasticityURL, 5*time.Second)
		req, err := http.NewRequest("GET", plasticityURL, nil)
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			return
		}
		addSessionCookie(req)
		resp, err := client.Do(req)
		if err != nil {
			fmt.Printf("Error connecting to MuninnDB: %v\n", err)
			fmt.Println("Is muninn running? Try: muninn status")
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			printHTTPError(resp)
			return
		}

		var data struct {
			Resolved struct {
				RecallMode string `json:"recall_mode"`
			} `json:"resolved"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
			fmt.Printf("Error parsing response: %v\n", err)
			return
		}
		mode := data.Resolved.RecallMode
		if mode == "" {
			mode = "balanced"
		}
		fmt.Printf("  Vault %q recall mode: %s\n", vaultName, mode)
		return
	}

	// SET recall mode
	newMode := args[1]
	validModes := map[string]bool{"semantic": true, "recent": true, "balanced": true, "deep": true}
	if !validModes[newMode] {
		fmt.Printf("Error: invalid recall mode %q (valid: semantic, recent, balanced, deep)\n", newMode)
		return
	}

	// GET current plasticity config
	client := httpClientForURL(plasticityURL, 5*time.Second)
	getReq, err := http.NewRequest("GET", plasticityURL, nil)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	addSessionCookie(getReq)
	getResp, err := client.Do(getReq)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		return
	}
	defer getResp.Body.Close()

	if getResp.StatusCode != http.StatusOK {
		printHTTPError(getResp)
		return
	}

	var data struct {
		Config json.RawMessage `json:"config"`
	}
	if err := json.NewDecoder(getResp.Body).Decode(&data); err != nil {
		fmt.Printf("Error parsing response: %v\n", err)
		return
	}

	// Merge recall_mode into existing config
	var cfgMap map[string]any
	if data.Config != nil && string(data.Config) != "null" {
		if err := json.Unmarshal(data.Config, &cfgMap); err != nil {
			cfgMap = map[string]any{}
		}
	} else {
		cfgMap = map[string]any{}
	}
	cfgMap["recall_mode"] = newMode

	bodyBytes, err := json.Marshal(cfgMap)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	putReq, err := http.NewRequest("PUT", plasticityURL, bytes.NewReader(bodyBytes))
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	putReq.Header.Set("Content-Type", "application/json")
	addSessionCookie(putReq)

	putResp, err := client.Do(putReq)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		return
	}
	defer putResp.Body.Close()

	if putResp.StatusCode != http.StatusOK {
		printHTTPError(putResp)
		return
	}

	fmt.Printf("  Vault %q recall mode set to: %s\n", vaultName, newMode)
}

// ---------------------------------------------------------------------------
// vault behavior
// ---------------------------------------------------------------------------

// runVaultBehavior implements `muninn vault behavior <vault> [--mode <m>] [--instructions <text>]`.
// With no flags it prints the vault's current behavior mode.
// With --mode (and optionally --instructions) it updates the vault's plasticity config.
// PUT semantics are idempotent: calling with the same mode twice is safe.
func runVaultBehavior(args []string) {
	if len(args) == 0 {
		fmt.Println("Usage: muninn vault behavior <vault> [--mode <mode>] [--instructions <text>]")
		fmt.Println()
		fmt.Println("  With no flags, prints the vault's current behavior mode.")
		fmt.Println("  With --mode, sets the behavior mode for this vault.")
		fmt.Println()
		fmt.Println("  Valid modes: autonomous, prompted, selective, custom")
		fmt.Println("  Use --instructions with --mode custom to provide freeform guidance.")
		return
	}

	vaultName := args[0]
	plasticityURL := fmt.Sprintf("%s/api/admin/vault/%s/plasticity", vaultAdminBase, url.PathEscape(vaultName))

	// Parse optional flags.
	var newMode, newInstructions string
	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "--mode" && i+1 < len(args):
			i++
			newMode = args[i]
		case strings.HasPrefix(args[i], "--mode="):
			newMode = strings.TrimPrefix(args[i], "--mode=")
		case args[i] == "--instructions" && i+1 < len(args):
			i++
			newInstructions = args[i]
		case strings.HasPrefix(args[i], "--instructions="):
			newInstructions = strings.TrimPrefix(args[i], "--instructions=")
		}
	}

	client := httpClientForURL(plasticityURL, 5*time.Second)

	if newMode == "" && newInstructions == "" {
		// GET current behavior mode.
		req, err := http.NewRequest("GET", plasticityURL, nil)
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			return
		}
		addSessionCookie(req)
		resp, err := client.Do(req)
		if err != nil {
			fmt.Printf("Error connecting to MuninnDB: %v\n", err)
			fmt.Println("Is muninn running? Try: muninn status")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			printHTTPError(resp)
			return
		}
		var data struct {
			Resolved struct {
				BehaviorMode         string `json:"behavior_mode"`
				BehaviorInstructions string `json:"behavior_instructions"`
			} `json:"resolved"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
			fmt.Printf("Error parsing response: %v\n", err)
			return
		}
		mode := data.Resolved.BehaviorMode
		if mode == "" {
			mode = "autonomous"
		}
		fmt.Printf("  Vault %q behavior mode: %s\n", vaultName, mode)
		if data.Resolved.BehaviorInstructions != "" {
			fmt.Printf("  Custom instructions: %s\n", data.Resolved.BehaviorInstructions)
		}
		return
	}

	// Validate mode if provided.
	validModes := map[string]bool{"autonomous": true, "prompted": true, "selective": true, "custom": true}
	if newMode != "" && !validModes[newMode] {
		fmt.Printf("Error: invalid behavior mode %q (valid: autonomous, prompted, selective, custom)\n", newMode)
		return
	}

	// GET current plasticity config so we do a merge-PUT (idempotent, non-destructive).
	getReq, err := http.NewRequest("GET", plasticityURL, nil)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	addSessionCookie(getReq)
	getResp, err := client.Do(getReq)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		return
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		printHTTPError(getResp)
		return
	}
	var data struct {
		Config json.RawMessage `json:"config"`
	}
	if err := json.NewDecoder(getResp.Body).Decode(&data); err != nil {
		fmt.Printf("Error parsing response: %v\n", err)
		return
	}

	var cfgMap map[string]any
	if data.Config != nil && string(data.Config) != "null" {
		if err := json.Unmarshal(data.Config, &cfgMap); err != nil {
			cfgMap = map[string]any{}
		}
	} else {
		cfgMap = map[string]any{}
	}
	if newMode != "" {
		cfgMap["behavior_mode"] = newMode
	}
	if newInstructions != "" {
		cfgMap["behavior_instructions"] = newInstructions
	}

	bodyBytes, err := json.Marshal(cfgMap)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	putReq, err := http.NewRequest("PUT", plasticityURL, bytes.NewReader(bodyBytes))
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	putReq.Header.Set("Content-Type", "application/json")
	addSessionCookie(putReq)

	putResp, err := client.Do(putReq)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		return
	}
	defer putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		printHTTPError(putResp)
		return
	}

	if newMode != "" {
		fmt.Printf("  Vault %q behavior mode set to: %s\n", vaultName, newMode)
	}
	if newInstructions != "" {
		fmt.Printf("  Vault %q custom instructions updated.\n", vaultName)
	}
}

// ---------------------------------------------------------------------------
// vault plasticity
// ---------------------------------------------------------------------------

// plasticityFieldKinds maps each settable plasticity JSON key to the Go kind of
// its value, derived by reflection over auth.PlasticityConfig. Pointer override
// fields are dereferenced to their element kind. The internal "version" field is
// excluded — it is managed by the engine, not the operator.
func plasticityFieldKinds() map[string]reflect.Kind {
	kinds := map[string]reflect.Kind{}
	t := reflect.TypeOf(auth.PlasticityConfig{})
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" || tag == "version" {
			continue
		}
		ft := f.Type
		if ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		kinds[tag] = ft.Kind()
	}
	return kinds
}

// coercePlasticityValue converts a raw string flag value into the typed value
// expected by the plasticity field, so the merged JSON round-trips correctly
// through the admin PUT handler (which decodes into a typed auth.PlasticityConfig).
func coercePlasticityValue(kind reflect.Kind, raw string) (any, error) {
	switch kind {
	case reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("expected a boolean (true/false), got %q", raw)
		}
		return b, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("expected an integer, got %q", raw)
		}
		return n, nil
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("expected a number, got %q", raw)
		}
		return f, nil
	default:
		// String fields (preset, traversal_profile, behavior_*, recall_mode, …).
		return raw, nil
	}
}

// applyPlasticitySet parses a single "key=value" --set argument, validates the
// key against the known plasticity fields, coerces the value to the field's type,
// and records it in changes.
func applyPlasticitySet(kv string, kinds map[string]reflect.Kind, changes map[string]any) error {
	key, val, found := strings.Cut(kv, "=")
	if !found || key == "" {
		return fmt.Errorf("invalid --set %q (expected key=value)", kv)
	}
	kind, ok := kinds[key]
	if !ok {
		return fmt.Errorf("unknown plasticity field %q", key)
	}
	if key == "preset" && !auth.ValidPlasticityPreset(val) {
		return fmt.Errorf("unknown preset %q (valid: default, reference, scratchpad, knowledge-graph, working)", val)
	}
	coerced, err := coercePlasticityValue(kind, val)
	if err != nil {
		return fmt.Errorf("invalid value for %q: %w", key, err)
	}
	changes[key] = coerced
	return nil
}

// runVaultPlasticity implements
// `muninn vault plasticity <vault> [--preset <name>] [--set <key>=<value>]...`.
// With no flags it prints the vault's resolved plasticity config (and active preset).
// With --preset and/or one or more --set flags it does a merge-PUT against the
// admin plasticity endpoint, mirroring runVaultRecallMode/runVaultBehavior: the PUT
// handler replaces the stored config, so we GET the current config, merge the
// requested changes into it, and PUT the whole thing back (non-destructive).
func runVaultPlasticity(args []string) {
	if len(args) == 0 {
		fmt.Println("Usage: muninn vault plasticity <vault> [--preset <name>] [--set <key>=<value>]...")
		fmt.Println()
		fmt.Println("  With no flags, prints the vault's resolved plasticity config.")
		fmt.Println("  --preset <name>     Set the preset: default, reference, scratchpad, knowledge-graph, working")
		fmt.Println("  --set <key>=<value> Set an individual override field (repeatable).")
		fmt.Println()
		fmt.Println("  Example: muninn vault plasticity research --preset knowledge-graph")
		fmt.Println("  Example: muninn vault plasticity research --set hop_depth=4 --set actr_heb_scale=8.0")
		return
	}

	vaultName := args[0]
	plasticityURL := fmt.Sprintf("%s/api/admin/vault/%s/plasticity", vaultAdminBase, url.PathEscape(vaultName))

	// Parse flags, collecting requested changes.
	kinds := plasticityFieldKinds()
	changes := map[string]any{}
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--preset" && i+1 < len(args):
			i++
			if err := applyPlasticitySet("preset="+args[i], kinds, changes); err != nil {
				fmt.Printf("Error: %v\n", err)
				return
			}
		case strings.HasPrefix(a, "--preset="):
			if err := applyPlasticitySet("preset="+strings.TrimPrefix(a, "--preset="), kinds, changes); err != nil {
				fmt.Printf("Error: %v\n", err)
				return
			}
		case a == "--set" && i+1 < len(args):
			i++
			if err := applyPlasticitySet(args[i], kinds, changes); err != nil {
				fmt.Printf("Error: %v\n", err)
				return
			}
		case strings.HasPrefix(a, "--set="):
			if err := applyPlasticitySet(strings.TrimPrefix(a, "--set="), kinds, changes); err != nil {
				fmt.Printf("Error: %v\n", err)
				return
			}
		default:
			fmt.Printf("Error: unknown flag or argument %q\n", a)
			return
		}
	}

	client := httpClientForURL(plasticityURL, 5*time.Second)

	if len(changes) == 0 {
		// GET and pretty-print the resolved config.
		req, err := http.NewRequest("GET", plasticityURL, nil)
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			return
		}
		addSessionCookie(req)
		resp, err := client.Do(req)
		if err != nil {
			fmt.Printf("Error connecting to MuninnDB: %v\n", err)
			fmt.Println("Is muninn running? Try: muninn status")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			printHTTPError(resp)
			return
		}
		var data struct {
			Config   json.RawMessage `json:"config"`
			Resolved json.RawMessage `json:"resolved"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
			fmt.Printf("Error parsing response: %v\n", err)
			return
		}
		var cfg struct {
			Preset string `json:"preset"`
		}
		_ = json.Unmarshal(data.Config, &cfg)
		preset := cfg.Preset
		if preset == "" {
			preset = "default"
		}
		fmt.Printf("  Vault %q plasticity (preset: %s)\n", vaultName, preset)
		var resolved map[string]any
		if err := json.Unmarshal(data.Resolved, &resolved); err == nil {
			pretty, _ := json.MarshalIndent(resolved, "  ", "  ")
			fmt.Printf("  Resolved config:\n  %s\n", pretty)
		}
		return
	}

	// SET: GET current config, merge changes, PUT back (non-destructive).
	getReq, err := http.NewRequest("GET", plasticityURL, nil)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	addSessionCookie(getReq)
	getResp, err := client.Do(getReq)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		return
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		printHTTPError(getResp)
		return
	}
	var data struct {
		Config json.RawMessage `json:"config"`
	}
	if err := json.NewDecoder(getResp.Body).Decode(&data); err != nil {
		fmt.Printf("Error parsing response: %v\n", err)
		return
	}

	var cfgMap map[string]any
	if data.Config != nil && string(data.Config) != "null" {
		if err := json.Unmarshal(data.Config, &cfgMap); err != nil {
			cfgMap = map[string]any{}
		}
	} else {
		cfgMap = map[string]any{}
	}
	for k, v := range changes {
		cfgMap[k] = v
	}

	bodyBytes, err := json.Marshal(cfgMap)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	putReq, err := http.NewRequest("PUT", plasticityURL, bytes.NewReader(bodyBytes))
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	putReq.Header.Set("Content-Type", "application/json")
	addSessionCookie(putReq)

	putResp, err := client.Do(putReq)
	if err != nil {
		fmt.Printf("Error connecting to MuninnDB: %v\n", err)
		return
	}
	defer putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		printHTTPError(putResp)
		return
	}

	// Report what changed, with preset first and the rest sorted for stable output.
	fmt.Printf("  Vault %q plasticity updated:\n", vaultName)
	if v, ok := changes["preset"]; ok {
		fmt.Printf("    preset = %v\n", v)
	}
	keys := make([]string, 0, len(changes))
	for k := range changes {
		if k != "preset" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("    %s = %v\n", k, changes[k])
	}
}
