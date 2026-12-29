//go:build integration

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/replication"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2replication "github.com/scrypster/muninndb/internal/v2/replication"
	v2storage "github.com/scrypster/muninndb/internal/v2/storage"
	pb "github.com/scrypster/muninndb/proto/gen/go/muninn/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func daemonRequest(t *testing.T, client *http.Client, url, body string, want int) (http.Header, string) {
	t.Helper()
	var resp *http.Response
	var err error
	if body == "" {
		resp, err = client.Get(url)
	} else {
		resp, err = client.Post(url, "application/json", strings.NewReader(body))
	}
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, "%s: %s", url, data)
	return resp.Header, string(data)
}

func waitHTTP(ctx context.Context, url string, status int, fragment string) error {
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			data, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err == nil && resp.StatusCode == status && bytes.Contains(data, []byte(fragment)) {
				return nil
			}
		}
		if err := waitLease(ctx, 10*time.Millisecond); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func TestDaemonClusterCutover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	nodes := make([]map[string]string, 2)
	var members []config.ClusterMember
	for i, id := range []string{"alpha", "beta"} {
		addrs, err := allocateAddresses("rest", "ui", "grpc", "mbp", "mcp", "cluster", "metrics")
		require.NoError(t, err)
		nodes[i] = addrs
		members = append(members, config.ClusterMember{ID: id, Addr: addrs["cluster"], Role: []string{"primary", "replica"}[i]})
	}
	ca := t.TempDir()
	issuer := replication.NewClusterTLS(config.TLSConfig{Enabled: true, AutoGenDir: ca})
	require.NoError(t, issuer.Bootstrap("probe", ca))
	tlsConfig, err := issuer.ClientTLSConfig()
	require.NoError(t, err)
	peerClient := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}, Timeout: 5 * time.Second}
	defer peerClient.CloseIdleConnections()
	dirs := []string{}
	var stops []func()
	var stoppedHead v2replication.Position
	for i, node := range nodes {
		dir := t.TempDir()
		cfg := config.ClusterDefaults()
		dirs = append(dirs, dir)
		cfg.Enabled = true
		require.NoError(t, issuer.RotateCert(members[i].ID))
		certDir := t.TempDir()
		cfg.TLS = config.TLSConfig{Enabled: true, CAFile: filepath.Join(ca, "ca.crt"), CertFile: filepath.Join(certDir, "peer.crt"), KeyFile: filepath.Join(certDir, "peer.key")}
		for name, path := range map[string]string{"node.crt": cfg.TLS.CertFile, "node.key": cfg.TLS.KeyFile} {
			raw, err := os.ReadFile(filepath.Join(ca, name))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0600))
		}
		cfg.NodeID = members[i].ID
		cfg.Role = members[i].Role
		cfg.BindAddr = node["cluster"]
		cfg.ClusterSecret = strings.Repeat("q", 32)
		cfg.Members = members
		cfg.HeartbeatMS = 50
		cfg.LeaseTTL = 1
		require.NoError(t, config.SaveClusterConfig(dir, cfg))
		cmd := daemonCommand(dir, node, "--daemon", "--data", dir, "--metrics-addr", node["metrics"], "--log-level", "debug")
		cmd.Env = append(cmd.Env, "MUNINN_LOCAL_EMBED=0")
		var output bytes.Buffer
		cmd.Stderr = &output
		require.NoError(t, cmd.Start())
		stop := sync.OnceFunc(func() {
			start := time.Now()
			_ = cmd.Process.Signal(os.Interrupt)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("daemon exit: %v", err)
				}
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Error("shutdown timeout")
			}
			assert.NotContains(t, output.String(), "persist recall event failed")
			assert.NotContains(t, output.String(), "no live write authority")
			if t.Failed() {
				t.Log(output.String())
				return
			}
			elapsed := time.Since(start)
			require.Less(t, elapsed, time.Second)
			t.Logf("%s shutdown %s", cfg.NodeID, elapsed)
			for _, addr := range node {
				ln, err := net.Listen("tcp", addr)
				require.NoError(t, err)
				ln.Close()
			}
			db, err := v2storage.Open(v2storage.Options{Path: filepath.Join(dir, "pebble-v2"), Clock: policy.NewSystemClock(), ReadOnly: true})
			require.NoError(t, err)
			state, err := db.Cluster().Load()
			require.NoError(t, err)
			require.NoError(t, db.Close())
			if stoppedHead.Seq != 0 {
				require.Equal(t, stoppedHead, state.Head)
			}
			stoppedHead = state.Head
		})
		stops = append(stops, stop)
		t.Cleanup(stop)
	}
	leader := "http://" + nodes[0]["rest"]
	follower := "http://" + nodes[1]["rest"]
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	for _, base := range []string{leader, follower} {
		require.NoError(t, waitHTTP(ctx, base+"/api/ready", 200, ""))
	}
	for _, version := range []string{`{"PeerProtocol":2,"StorageSchema":3}`, `{"PeerProtocol":3,"StorageSchema":2}`} {
		for _, op := range []string{"hello", "join"} {
			body := `{"Version":` + version + `}`
			if op == "join" {
				body = `{"Hello":` + body + `}`
			}
			_, result := daemonRequest(t, peerClient, "https://"+nodes[0]["cluster"]+"/v2/cluster/"+op, body, 426)
			require.Contains(t, result, `"PeerProtocol":3`)
			require.Contains(t, result, `"StorageSchema":3`)
		}
	}
	for _, sub := range []string{"info", "status"} {
		out, err := daemonCommand(dirs[0], nodes[0], "cluster", sub, "--json", "--addr", leader).CombinedOutput()
		require.NoError(t, err, string(out))
		require.Contains(t, string(out), "beta")
	}
	daemonRequest(t, client, "http://"+nodes[0]["ui"]+"/api/auth/login", `{"username":"root","password":"password"}`, 200)
	daemonRequest(t, client, leader+"/api/admin/cluster/nodes", `{"addr":"127.0.0.1:9090"}`, 409)
	settings, err := http.NewRequestWithContext(ctx, http.MethodPut, leader+"/api/admin/cluster/settings", strings.NewReader(`{"heartbeat_ms":500}`))
	require.NoError(t, err)
	resp, err := client.Do(settings)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	events, err := client.Get(leader + "/api/admin/cluster/events")
	require.NoError(t, err)
	defer events.Body.Close()
	require.Equal(t, 200, events.StatusCode)
	const write = `{"vault":"default","concept":"tree","content":"pear orchard"}`
	_, data := daemonRequest(t, client, leader+"/api/engrams", write, 201)
	var row struct{ ID string }
	require.NoError(t, json.Unmarshal([]byte(data), &row))
	require.NotEmpty(t, row.ID)
	pear, err := storage.ParseULID(row.ID)
	require.NoError(t, err)
	require.NoError(t, waitHTTP(ctx, follower+"/api/engrams/"+row.ID+"?read_only=true", 200, "pear orchard"))
	_, stats := daemonRequest(t, http.DefaultClient, follower+"/api/stats", "", 200)
	require.Contains(t, stats, "\"engram_count\":1")
	require.NoError(t, waitHTTP(ctx, follower+"/api/ready", 200, "ready"))
	headers, _ := daemonRequest(t, client, follower+"/api/engrams", write, 421)
	require.Equal(t, nodes[0]["cluster"], headers.Get("X-Muninn-Cortex"))
	line, err := bufio.NewReader(events.Body).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "event: entry\n", line)
	events.Body.Close()
	const recall = `{"vault":"default","context":["orchard"]}`
	_, result := daemonRequest(t, client, follower+"/api/activate", recall, 200)
	require.Contains(t, result, "pear orchard")
	_, workers := daemonRequest(t, client, follower+"/api/workers", "", 200)
	require.NotContains(t, workers, `"enabled":true`)
	require.Contains(t, workers, `"status":"disabled"`)
	transfer := func(from, to int) {
		t.Helper()
		source := "http://" + nodes[from]["rest"]
		target := "http://" + nodes[to]["rest"]
		handoff := daemonCommand(dirs[from], nodes[from], "cluster", "failover", "--target", members[to].ID, "--addr", source, "--yes")
		handoff.Env = slices.DeleteFunc(handoff.Env, func(kv string) bool {
			return strings.HasPrefix(kv, "MUNINNDB_UI_URL=") || strings.HasPrefix(kv, "MUNINNDB_ADMIN_URL=")
		})
		out, err := handoff.CombinedOutput()
		require.NoError(t, err, string(out))
		require.NoError(t, waitHTTP(ctx, target+"/api/ready", 200, ""))
		require.NoError(t, waitHTTP(ctx, target+"/api/workers", 200, `"enabled":true`))
		require.NoError(t, waitHTTP(ctx, source+"/api/workers", 200, `"status":"disabled"`))
	}
	transfer(0, 1)
	_, data = daemonRequest(t, client, follower+"/api/engrams", `{"vault":"default","concept":"fruit","content":"apple orchard"}`, 201)
	require.NoError(t, json.Unmarshal([]byte(data), &row))
	require.NoError(t, waitHTTP(ctx, leader+"/api/engrams/"+row.ID+"?read_only=true", 200, "apple orchard"))
	for _, base := range []string{leader, follower} {
		_, stats := daemonRequest(t, http.DefaultClient, base+"/api/stats", "", 200)
		require.Contains(t, stats, "\"engram_count\":2")
	}
	require.NoError(t, waitHTTP(ctx, leader+"/api/ready", 200, "ready"))
	activate := func() {
		t.Helper()
		for range 3 {
			_, result := daemonRequest(t, client, follower+"/api/activate", recall, 200)
			require.Contains(t, result, "apple orchard")
			require.Contains(t, result, "pear orchard")
		}
	}
	activate()
	transfer(1, 0)
	transfer(0, 1)
	activate()
	stops[1]()
	apple, err := storage.ParseULID(row.ID)
	require.NoError(t, err)
	_, db, err := openReadOnlyStore(dirs[1])
	require.NoError(t, err)
	defer db.Close()
	ws := db.VaultPrefix("default")
	weight, err := db.GetAssocWeight(ctx, ws, pear, apple)
	require.NoError(t, err)
	require.Positive(t, weight)
	transitions, err := db.GetTopTransitions(ctx, ws, pear, 1)
	require.NoError(t, err)
	require.Len(t, transitions, 1)
	require.Equal(t, apple, storage.ULID(transitions[0].ID))
	require.Positive(t, transitions[0].Count)
	require.NoError(t, waitHTTP(ctx, leader+"/api/ready", 503, "unavailable"))
	_, unavailable := daemonRequest(t, client, leader+"/api/engrams", write, 503)
	assert.Contains(t, unavailable, "cluster has no healthy write authority")
	conn, err := grpc.NewClient(nodes[0]["grpc"], grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	_, err = pb.NewMuninnDBClient(conn).Write(ctx, &pb.WriteRequest{Vault: "default", Concept: "tree", Content: "pear orchard"})
	assert.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	peer, err := net.DialTimeout("tcp", nodes[0]["mbp"], time.Second)
	require.NoError(t, err)
	defer peer.Close()
	require.NoError(t, peer.SetDeadline(time.Now().Add(3*time.Second)))
	send := func(kind uint8, req any) *mbp.Frame {
		payload, err := mbp.EncodeMsgpack(req)
		require.NoError(t, err)
		require.NoError(t, mbp.WriteFrame(peer, &mbp.Frame{Version: 1, Type: kind, CorrelationID: uint64(kind), Payload: payload}))
		frame, err := mbp.ReadFrame(peer)
		require.NoError(t, err)
		return frame
	}
	require.Equal(t, mbp.TypeHelloOK, send(mbp.TypeHello, mbp.HelloRequest{Vault: "default", Version: "1"}).Type)
	frame := send(mbp.TypeWrite, mbp.WriteRequest{Vault: "default", Concept: "tree", Content: "pear orchard"})
	require.Equal(t, mbp.TypeError, frame.Type)
	var refusal mbp.ErrorPayload
	require.NoError(t, mbp.DecodeMsgpack(frame.Payload, &refusal))
	assert.Equal(t, mbp.ErrShardUnavailable, refusal.Code, refusal.Message)
	_, rpc := daemonRequest(t, client, "http://"+nodes[0]["mcp"]+"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"muninn_remember","arguments":`+write+`}}`, 200)
	require.Contains(t, rpc, `"code":-32002`)
}

func TestStartMigratesLegacy(t *testing.T) {
	dir := t.TempDir()
	raw, err := pebble.Open(filepath.Join(dir, "pebble"), &pebble.Options{})
	require.NoError(t, err)
	require.NoError(t, raw.Set([]byte("\xffmig_ver"), binary.BigEndian.AppendUint64(nil, 7), nil))
	require.NoError(t, raw.Set([]byte("\x2f\x02schema_version"), binary.BigEndian.AppendUint64(nil, 2), nil))
	stamp := time.Unix(1700000000, 0).UTC()
	ws := keys.VaultPrefix("default")
	require.NoError(t, raw.Set(keys.VaultMetaKey(ws), []byte("default"), nil))
	var key storage.ULID
	for i := range 1000 {
		key = storage.NewULID()
		value, err := erf.EncodeV2(&erf.Engram{ID: key, CreatedAt: stamp, UpdatedAt: stamp, LastAccess: stamp, Concept: "tree", Content: fmt.Sprintf("orchard notes %d", i), Confidence: 1, State: uint8(storage.StateActive)})
		require.NoError(t, err)
		err = raw.Set(keys.EngramKey(ws, key), value, nil)
		require.NoError(t, err)
	}
	require.NoError(t, raw.Close())
	addr, err := allocateAddresses("cluster")
	require.NoError(t, err)
	cfg := config.ClusterDefaults()
	cfg.Enabled, cfg.Role, cfg.BindAddr = true, "primary", addr["cluster"]
	cfg.ClusterSecret = strings.Repeat("s", 32)
	cfg.LeaseTTL, cfg.HeartbeatMS = 1, 50
	require.NoError(t, config.SaveClusterConfig(dir, cfg))
	cmd := muninnCmd(dir, "start")
	cmd.Env = append(cmd.Env, "MUNINN_LOCAL_EMBED=0")
	t.Cleanup(func() { muninnCmd(dir, "stop").Run(); waitForDead(5 * time.Second) })
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	require.Contains(t, string(output), "muninn started")
	log, logErr := os.ReadFile(filepath.Join(dir, "muninn.log"))
	require.NoError(t, logErr)
	require.Contains(t, string(log), "muninn doctor remove-legacy-db")
	rest := "http://" + integrationAddrs["rest"]
	daemonRequest(t, http.DefaultClient, rest+"/api/ready", "", http.StatusOK)
	_, data := daemonRequest(t, http.DefaultClient, rest+"/api/engrams/"+key.String()+"?read_only=true", "", 200)
	require.Contains(t, data, "orchard notes 999")
	result := mcpTool(t, readTokenFile(), "muninn_read", map[string]any{"vault": "default", "id": key.String()})
	require.Equal(t, "orchard notes 999", result["content"])
	require.DirExists(t, filepath.Join(dir, "pebble"))
	require.DirExists(t, filepath.Join(dir, "pebble-v2"))
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	daemonRequest(t, client, "http://"+integrationAddrs["ui"]+"/api/auth/login", `{"username":"root","password":"password"}`, 200)
	backup := filepath.Join(t.TempDir(), "backup")
	body, err := json.Marshal(map[string]string{"output_dir": backup})
	require.NoError(t, err)
	daemonRequest(t, client, rest+"/api/admin/backup", string(body), 200)
	_, store, err := openReadOnlyStore(backup)
	require.NoError(t, err)
	defer store.Close()
	memory, err := store.GetEngram(t.Context(), store.VaultPrefix("default"), key)
	require.NoError(t, err)
	require.Equal(t, "orchard notes 999", memory.Content)
	require.FileExists(t, filepath.Join(backup, "auth_secret"))
}

func TestDaemonClusterCutoverRestart(t *testing.T) {
	dir := t.TempDir()
	addr, err := allocateAddresses("cluster")
	require.NoError(t, err)
	cfg := config.ClusterDefaults()
	cfg.Enabled, cfg.Role, cfg.BindAddr = true, "primary", addr["cluster"]
	cfg.ClusterSecret = strings.Repeat("s", 32)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "cluster-tls"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "auth_secret"), bytes.Repeat([]byte{42}, 32), 0600))
	require.NoError(t, config.SaveClusterConfig(dir, cfg))
	t.Setenv("MUNINN_LOCAL_EMBED", "0")
	t.Cleanup(func() { muninnCmd(dir, "stop").Run(); waitForDead(5 * time.Second) })
	for range 2 {
		start := time.Now()
		out, err := muninnCmd(dir, "start").CombinedOutput()
		require.NoError(t, err, string(out))
		elapsed := time.Since(start)
		t.Logf("start with lease %ds took %s", cfg.LeaseTTL, elapsed)
		require.Less(t, elapsed, 2*time.Duration(cfg.LeaseTTL)*time.Second)
		daemonRequest(t, http.DefaultClient, "http://"+integrationAddrs["rest"]+"/api/ready", "", 200)
		out, err = muninnCmd(dir, "stop").CombinedOutput()
		require.NoError(t, err, string(out))
		require.True(t, waitForDead(5*time.Second))
	}
}

func TestDaemonClusterCutoverStaggeredRestart(t *testing.T) {
	t.Setenv("MUNINN_LOCAL_EMBED", "0")
	dirs := []string{t.TempDir(), t.TempDir()}
	nodes := make([]map[string]string, 2)
	members := []config.ClusterMember{{ID: "alpha", Role: "primary"}, {ID: "beta", Role: "replica"}}
	for i := range nodes {
		addrs, err := allocateAddresses("rest", "ui", "grpc", "mbp", "mcp", "cluster")
		require.NoError(t, err)
		nodes[i] = addrs
		members[i].Addr = addrs["cluster"]
	}
	for i, dir := range dirs {
		cfg := config.ClusterDefaults()
		cfg.Enabled, cfg.Role, cfg.NodeID, cfg.BindAddr = true, members[i].Role, members[i].ID, members[i].Addr
		cfg.ClusterSecret, cfg.Members = strings.Repeat("s", 32), members
		require.NoError(t, config.SaveClusterConfig(dir, cfg))
		t.Cleanup(func() { daemonCommand(dir, nodes[i], "stop").Run() })
	}
	for boot := range 2 {
		var output [2]bytes.Buffer
		var starts sync.WaitGroup
		var result [2]error
		for i, dir := range dirs {
			if i == 1 && boot == 1 {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				err := waitHTTP(ctx, "http://"+nodes[0]["mcp"]+"/mcp/health", 200, `"phase":"cluster_formation"`)
				cancel()
				assert.NoError(t, err)
				assert.NoError(t, waitLease(t.Context(), 6*time.Second))
			}
			starts.Go(func() {
				cmd := daemonCommand(dir, nodes[i], "start")
				cmd.Stdout, cmd.Stderr = &output[i], &output[i]
				result[i] = cmd.Run()
			})
		}
		starts.Wait()
		for i, err := range result {
			require.NoError(t, err, output[i].String())
			daemonRequest(t, http.DefaultClient, "http://"+nodes[i]["rest"]+"/api/ready", "", 200)
		}
		for i, dir := range dirs {
			out, err := daemonCommand(dir, nodes[i], "stop").CombinedOutput()
			require.NoError(t, err, string(out))
		}
	}
}
