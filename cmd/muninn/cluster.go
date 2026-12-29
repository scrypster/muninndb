package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/config"
)

func runCluster(args []string) {
	if len(args) == 0 {
		printClusterHelp()
		osExit(1)
		return
	}

	remaining, username, password, prompted := parseAdminFlags(args)
	if len(remaining) == 0 {
		printClusterHelp()
		osExit(1)
		return
	}

	sub := remaining[0]
	subArgs := remaining[1:]

	login := func(addr string) error {
		return authenticateAdminAt(addr, username, password, prompted)
	}
	switch sub {
	case "info":
		runClusterInfo(subArgs)
	case "status":
		runClusterStatus(subArgs)
	case "failover":
		runClusterFailover(subArgs, login)
	case "add-node":
		runClusterAddNode(subArgs)
	case "remove-node":
		runClusterRemoveNode(subArgs)
	case "enable":
		osExit(runClusterEnable(subArgs, login))
	case "disable":
		osExit(runClusterDisable(subArgs, login))
	default:
		fmt.Fprintf(os.Stderr, "Unknown cluster subcommand: %q\n", sub)
		printClusterHelp()
		osExit(1)
	}
}

func printClusterHelp() {
	fmt.Println("Usage: muninn cluster <command> [options]")
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  info          Show cluster state (members, roles, epoch, cortex)")
	fmt.Println("  status        Show health + replication lag per node")
	fmt.Println("  failover      Trigger an election or hand off with --target <node_id>")
	fmt.Println("  add-node      Show instructions for adding a node to the cluster")
	fmt.Println("  remove-node   Show instructions for removing a node from the cluster")
	fmt.Println("  enable        Enable cluster mode on the running node")
	fmt.Println("  disable       Disable cluster mode on the running node")
	fmt.Println()
	fmt.Println("Flags:")
	fmt.Printf("  --addr <url>   Server address (default: %s)\n", clusterAddrDefault())
	fmt.Println("  --json         Output raw JSON")
}

// runClusterInfo displays cluster topology and node status.
func runClusterInfo(args []string) {
	fs := flag.NewFlagSet("cluster info", flag.ContinueOnError)
	addr := fs.String("addr", clusterAddrDefault(), "Server address")
	outputJSON := fs.Bool("json", false, "Output raw JSON")
	fs.Parse(args)

	resp, err := httpGet(*addr + "/v1/cluster/info")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: failed to reach server at %s: %v\n", *addr, err)
		os.Exit(1)
	}

	var data map[string]interface{}
	if err := json.Unmarshal(resp, &data); err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid JSON response: %v\n", err)
		os.Exit(1)
	}

	// Check if cluster is disabled
	if enabled, ok := data["enabled"].(bool); ok && !enabled {
		fmt.Println("  Cluster mode is not enabled.")
		os.Exit(0)
	}

	if *outputJSON {
		fmt.Println(string(resp))
		return
	}

	// Table output
	nodeID := getString(data, "node_id")
	role := getString(data, "role")
	isLeader := getBool(data, "is_leader")
	epoch := getUint64(data, "epoch")
	cortexID := getString(data, "cortex_id")
	members := getMembers(data, "members")

	leaderMark := ""
	if isLeader {
		leaderMark = " (leader)"
	}

	fmt.Printf("\n  Node ID:    %s\n", nodeID)
	fmt.Printf("  Role:       %s%s\n", role, leaderMark)
	fmt.Printf("  Epoch:      %d\n", epoch)
	fmt.Printf("  Cortex ID:  %s\n", cortexID)
	fmt.Println()
	fmt.Println("  Members:")
	fmt.Println("    NODE                      ROLE         LAST_SEQ        ADDR")
	for _, m := range members {
		mid := getString(m, "node_id")
		mrole := getString(m, "role")
		lastSeq := getUint64(m, "last_seq")
		addr := getString(m, "addr")
		fmt.Printf("    %-26s %-12s %10d      %s\n", mid, mrole, lastSeq, addr)
	}
	fmt.Println()
}

// runClusterStatus shows cluster health and per-node replication lag.
func runClusterStatus(args []string) {
	fs := flag.NewFlagSet("cluster status", flag.ContinueOnError)
	addr := fs.String("addr", clusterAddrDefault(), "Server address")
	outputJSON := fs.Bool("json", false, "Output raw JSON")
	fs.Parse(args)

	healthResp, healthCode, err := httpGetStatus(*addr + "/v1/cluster/health")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: failed to reach server at %s: %v\n", *addr, err)
		os.Exit(1)
	}
	if healthCode != http.StatusOK {
		// The server was reached and answered, so neither message says it was
		// not: that sends an operator looking at the network. A replica a
		// leader has refused answers 503 with the reason, from the moment it
		// starts, and the reason is the thing to show.
		if reason := healthRefusalReason(healthResp); reason != "" {
			fmt.Fprintf(os.Stderr, "Error: node is refusing to replicate: %s\n", reason)
		} else {
			fmt.Fprintf(os.Stderr, "Error: server at %s answered HTTP %d: %s\n", *addr, healthCode, strings.TrimSpace(string(healthResp)))
		}
		osExit(1)
		return
	}

	var health map[string]interface{}
	if err := json.Unmarshal(healthResp, &health); err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid JSON response: %v\n", err)
		os.Exit(1)
	}

	nodesResp, err := httpGet(*addr + "/v1/cluster/nodes")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: failed to reach server at %s: %v\n", *addr, err)
		os.Exit(1)
	}

	var nodesData map[string]interface{}
	if err := json.Unmarshal(nodesResp, &nodesData); err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid JSON response: %v\n", err)
		os.Exit(1)
	}

	if *outputJSON {
		// Combined output
		combined := map[string]interface{}{
			"health": health,
			"nodes":  nodesData,
		}
		data, _ := json.MarshalIndent(combined, "", "  ")
		fmt.Println(string(data))
		return
	}

	// Table output
	if getBool(health, "unknown_loss") {
		fmt.Println("  Warning: the previous leader may have acknowledged writes that did not replicate.")
	}
	status := getString(health, "status")
	role := getString(health, "role")
	isLeader := getBool(health, "is_leader")
	epoch := getUint64(health, "epoch")
	lag := getUint64(health, "replication_lag")

	leaderMark := ""
	if isLeader {
		leaderMark = " (leader)"
	}

	fmt.Printf("\n  Cluster Status: %s\n", status)
	fmt.Printf("  Role:           %s%s\n", role, leaderMark)
	fmt.Printf("  Epoch:          %d\n", epoch)
	fmt.Printf("  Replication Lag: %d\n", lag)
	fmt.Println()

	nodes := getMembers(nodesData, "nodes")
	if len(nodes) > 0 {
		fmt.Println("  Nodes:")
		fmt.Println("    NODE                      ROLE         LAG             LAST_SEQ")
		for _, n := range nodes {
			nid := getString(n, "node_id")
			nrole := getString(n, "role")
			nseq := getUint64(n, "last_seq")
			// For this table, we'd need per-node lag which requires calling /v1/replication/lag for each
			// For now, just show the info we have
			fmt.Printf("    %-26s %-12s %-15s %d\n", nid, nrole, "-", nseq)
		}
	}
	fmt.Println()
}

// runClusterFailover triggers a manual failover/election.
func runClusterFailover(args []string, login func(string) error) {
	fs := flag.NewFlagSet("cluster failover", flag.ContinueOnError)
	addr := fs.String("addr", clusterAddrDefault(), "Server address")
	yes := fs.Bool("yes", false, "Skip confirmation prompt")
	target := fs.String("target", "", "Transfer leadership to this node")
	if err := fs.Parse(args); err != nil {
		osExit(1)
		return
	}

	if !*yes {
		fmt.Print("  ⚠  This will change cluster leadership. Continue? (y/N): ")
		var confirm string
		fmt.Scanln(&confirm)
		if strings.ToLower(confirm) != "y" {
			fmt.Println("  Cancelled.")
			return
		}
	}

	if *target != "" {
		if err := login(*addr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			osExit(1)
			return
		}
		body, _ := json.Marshal(map[string]string{"target_node_id": *target})
		if _, err := httpPostJSON(*addr+"/api/admin/cluster/failover", body); err != nil {
			fmt.Fprintln(os.Stderr, err)
			osExit(1)
			return
		}
		fmt.Printf("Leadership transferred to %s.\n", *target)
		return
	}
	resp, err := httpPost(*addr + "/v1/replication/promote")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: failed to reach server at %s: %v\n", *addr, err)
		osExit(1)
		return
	}

	var result map[string]interface{}
	if err := json.Unmarshal(resp, &result); err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid response: %v\n", err)
		osExit(1)
		return
	}

	if triggered := getBool(result, "triggered"); triggered {
		fmt.Println("  ✓ Election triggered.")
	} else {
		fmt.Println("  Election not triggered.")
		osExit(1)
	}
}

// runClusterAddNode shows instructions for adding a new node.
func runClusterAddNode(args []string) {
	fs := flag.NewFlagSet("cluster add-node", flag.ContinueOnError)
	fs.Parse(args)

	fmt.Println()
	fmt.Println("Adding a New Node to a protocol 3 cluster")
	fmt.Println("Define every member before the first election. Use the same members and cluster_secret on all peers.")
	fmt.Println("In cluster.yaml set enabled: true, a unique node_id and bind_addr, and a shared secret of at least 32 bytes.")
	fmt.Println("Configure mutual TLS for non-loopback addresses. Example members for two local nodes")
	fmt.Println("members:")
	fmt.Println("  - {id: alpha, addr: '127.0.0.1:8479', role: primary}")
	fmt.Println("  - {id: beta, addr: '127.0.0.1:8480', role: replica}")
	fmt.Println("Protocol 3 fixes membership at the first election. Editing an established roster invalidates its saved policy.")
}

// runClusterRemoveNode shows instructions for removing a node (not yet implemented).
func runClusterRemoveNode(args []string) {
	fs := flag.NewFlagSet("cluster remove-node", flag.ContinueOnError)
	nodeID := fs.String("node", "", "Node ID to remove")
	fs.Parse(args)

	if *nodeID == "" {
		fmt.Println("  Error: --node <nodeID> is required")
		os.Exit(1)
	}

	fmt.Println()
	fmt.Printf("Removing %s from a running cluster is not yet supported. Protocol 3 fixes membership at the first election.\n", *nodeID)
	fmt.Println("Stopping a node leaves its vote in the quorum. Keep a majority online.")
}

// runClusterEnable enables cluster mode on a running node via the admin API.
func runClusterEnable(args []string, login func(string) error) int {
	fs := flag.NewFlagSet("cluster enable", flag.ContinueOnError)
	addr := fs.String("addr", clusterAddrDefault(), "MuninnDB admin address")
	role := fs.String("role", "primary", "Node role: primary|replica|sentinel|observer")
	bindAddr := fs.String("bind-addr", "", "Cluster bind address (IP:port)")
	nodeID := fs.String("node-id", "", "Stable ID for this node")
	seeds := fs.String("seeds", "", "Comma-separated replica IDs and addresses (id@host:port)")
	cortexAddr := fs.String("cortex-addr", "", "Initial primary in id@host:port form for non-primary roles")
	secret := fs.String("secret", "", "Cluster secret")
	yes := fs.Bool("yes", false, "Skip confirmation prompt")

	if err := fs.Parse(args); err != nil {
		return 1
	}
	if *bindAddr == "" {
		fmt.Fprintln(os.Stderr, "error: --bind-addr is required")
		fs.Usage()
		return 1
	}
	if *role != "primary" && *cortexAddr == "" {
		fmt.Fprintln(os.Stderr, "error: --cortex-addr is required for non-primary roles")
		return 1
	}

	if !*yes {
		fmt.Printf("Enable cluster mode on %s? (role=%s, bind=%s) [y/N] ", *addr, *role, *bindAddr)
		var answer string
		fmt.Scanln(&answer)
		if answer != "y" && answer != "Y" {
			fmt.Println("Aborted.")
			return 0
		}
	}

	var peers []string
	if *seeds != "" {
		peers = strings.Split(*seeds, ",")
	}
	payload := map[string]any{
		"node_id":        *nodeID,
		"seeds":          peers,
		"role":           *role,
		"bind_addr":      *bindAddr,
		"cluster_secret": *secret,
		"cortex_addr":    *cortexAddr,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "internal error: marshal payload: %v\n", err)
		return 1
	}

	if err := login(*addr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	body, err := httpPostJSON(*addr+"/api/admin/cluster/enable", data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	var result map[string]any
	if err := json.Unmarshal(body, &result); err == nil {
		if getBool(result, "restart_required") {
			fmt.Println("Cluster configuration saved. Restart muninn to enable clustering.")
			return 0
		}
		if respRole, ok := result["role"].(string); ok {
			fmt.Printf("Cluster mode enabled (role=%s).\n", respRole)
			return 0
		}
	}
	fmt.Println("Cluster mode enabled.")
	return 0
}

// runClusterDisable disables cluster mode on a running node via the admin API.
func runClusterDisable(args []string, login func(string) error) int {
	fs := flag.NewFlagSet("cluster disable", flag.ContinueOnError)
	addr := fs.String("addr", clusterAddrDefault(), "MuninnDB admin address")
	yes := fs.Bool("yes", false, "Skip confirmation prompt")

	if err := fs.Parse(args); err != nil {
		return 1
	}
	if !*yes {
		fmt.Print("Disable cluster mode? [y/N] ")
		var answer string
		fmt.Scanln(&answer)
		if answer != "y" && answer != "Y" {
			fmt.Println("Aborted.")
			return 0
		}
	}

	if err := login(*addr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if _, err := httpPostJSON(*addr+"/api/admin/cluster/disable", nil); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	fmt.Println("Cluster mode disabled.")
	return 0
}

// Helper functions for HTTP calls and JSON parsing

// clusterAddrDefault is the default admin address for cluster commands: loopback
// REST with the scheme the local daemon serves (so the default works against a
// local TLS node). An explicit --addr (including a remote one) overrides it.
func clusterAddrDefault() string {
	return localScheme() + "://127.0.0.1:" + defaultRESTPort
}

// clusterSecretFromDisk reads the cluster shared secret from the local
// cluster.yaml (or the cluster: section of muninn.yaml) in the daemon's data
// directory, so CLI cluster subcommands can attach the same
// "Authorization: Bearer <cluster_secret>" credential /v1/cluster/* and
// /v1/replication/* require (withClusterAuth in internal/transport/rest) —
// without it every `muninn cluster info|status|failover` 401'd against a
// healthy, correctly-configured daemon (#632). Returns "" (no header
// attached) if the config can't be read or has no secret set — the server's
// own error response then explains why, rather than the CLI guessing.
func clusterSecretFromDisk() string {
	cfg, err := config.LoadClusterConfig(defaultDataDir())
	if err != nil {
		return ""
	}
	return cfg.ClusterSecret
}

// addClusterSecretAuth attaches the cluster shared-secret bearer token to a
// request bound for /v1/cluster/* or /v1/replication/* (#632).
func addClusterSecretAuth(req *http.Request) {
	if secret := clusterSecretFromDisk(); secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
}

func httpGet(url string) ([]byte, error) {
	client := httpClientForURL(url, 5*time.Second)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	addClusterSecretAuth(req)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	return body, nil
}

// httpGetStatus is httpGet for a caller that needs the body of an answer that
// is not 200. It returns the status code instead of turning it into an error.
// An error means the server was not reached or the body could not be read.
func httpGetStatus(url string) (body []byte, status int, err error) {
	client := httpClientForURL(url, 5*time.Second)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	addClusterSecretAuth(req)
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// healthRefusalReason returns the reason a /v1/cluster/health body gives for a
// node that has stopped replicating, or "" when the body carries none.
func healthRefusalReason(body []byte) string {
	var health struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return ""
	}
	return health.Reason
}

func httpPost(url string) ([]byte, error) {
	client := httpClientForURL(url, 5*time.Second)
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	addClusterSecretAuth(req)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	return body, nil
}

// httpPostJSON POSTs to an /api/admin/* route, attaching the admin session
// cookie obtained by authenticateAdmin (mirrors doVaultRequestForce's use of
// addSessionCookie for `muninn vault` — #632).
func httpPostJSON(url string, body []byte) ([]byte, error) {
	client := httpClientForURL(url, 35*time.Second)
	var bodyReader *bytes.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	} else {
		bodyReader = bytes.NewReader([]byte{})
	}
	req, err := http.NewRequest(http.MethodPost, url, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	addSessionCookie(req)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	return respBody, nil
}

func getString(data map[string]interface{}, key string) string {
	if v, ok := data[key].(string); ok {
		return v
	}
	return ""
}

func getBool(data map[string]interface{}, key string) bool {
	if v, ok := data[key].(bool); ok {
		return v
	}
	return false
}

func getUint64(data map[string]interface{}, key string) uint64 {
	if v, ok := data[key].(float64); ok {
		return uint64(v)
	}
	return 0
}

func getMembers(data map[string]interface{}, key string) []map[string]interface{} {
	if members, ok := data[key].([]interface{}); ok {
		var result []map[string]interface{}
		for _, m := range members {
			if mmap, ok := m.(map[string]interface{}); ok {
				result = append(result, mmap)
			}
		}
		return result
	}
	return nil
}
