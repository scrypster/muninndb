package clusterwire

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/replication"
)

const grant = 10 * time.Second

type clock struct{ now atomic.Int64 }

func (c *clock) Mono() time.Duration { return time.Duration(c.now.Load()) }
func (c *clock) Wait(ctx context.Context, d time.Duration) error {
	c.now.Add(int64(d))
	return ctx.Err()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func want(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("got %v, want %v", err, target)
	}
}

type cluster struct {
	clock *clock
	peers map[string]*Transport
	disks map[string]*disk
}

func newCluster(t *testing.T, extra ...replication.Member) *cluster {
	t.Helper()
	clk := &clock{}
	c := newClusterWithClock(t, clk, grant, 30*time.Second, extra...)
	c.clock = clk
	return c
}

func newClusterWithClock(t *testing.T, clk replication.Clock, duration, timeout time.Duration, extra ...replication.Member) *cluster {
	t.Helper()
	return newClusterWithListeners(t, clk, duration, timeout, make(map[string]net.Listener), extra...)
}

func newClusterWithListeners(t *testing.T, clk replication.Clock, duration, timeout time.Duration, listeners map[string]net.Listener, extra ...replication.Member) *cluster {
	t.Helper()
	members := append([]replication.Member{{ID: "c", Role: replication.Cortex}, {ID: "a", Role: replication.Lobe}, {ID: "s", Role: replication.Sentinel}}, extra...)
	policy := replication.Policy{ClusterID: "test", MembershipGen: 7, HistoryID: replication.Digest{1}, ManifestDigest: replication.Digest{2}, Members: members, GrantDuration: duration}
	cert := httptest.NewTLSServer(nil)
	roots := x509.NewCertPool()
	roots.AddCert(cert.Certificate())
	cfg := Config{
		ClientTLS:        &tls.Config{RootCAs: roots},
		ServerTLS:        &tls.Config{Certificates: cert.TLS.Certificates},
		Timeout:          timeout,
		MaxSnapshotBytes: 64 << 20,
		Peers:            make(map[string]string),
	}
	cert.Close()
	c := &cluster{peers: make(map[string]*Transport), disks: make(map[string]*disk)}
	for _, m := range members {
		l := listeners[m.ID]
		if l == nil {
			var err error
			l, err = net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			listeners[m.ID] = l
		}
		t.Cleanup(func() { l.Close() })
		cfg.Peers[m.ID] = "https://" + l.Addr().String()
		c.disks[m.ID] = newDisk(t, policy.HistoryID)
	}
	for _, m := range members {
		local := replication.Config{Policy: policy, ID: m.ID, Secret: bytes.Repeat([]byte{3}, 32)}
		d := c.disks[m.ID]
		peer, err := New(cfg, local, clk, d, d, d)
		must(t, err)
		c.peers[m.ID] = peer
		done := make(chan error, 1)
		go func() { done <- peer.Serve(listeners[m.ID]) }()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			must(t, peer.Shutdown(ctx))
			want(t, <-done, http.ErrServerClosed)
		})
	}
	return c
}

func (c *cluster) start(t *testing.T) {
	t.Helper()
	for id, peer := range c.peers {
		for other := range c.peers {
			if id < other {
				must(t, peer.Connect(t.Context(), other))
			}
		}
	}
	must(t, c.peers["c"].Node.Promote(t.Context(), 1))
	for _, id := range []string{"a", "b"} {
		if peer := c.peers[id]; peer != nil {
			must(t, peer.Node.CatchUp(t.Context(), "c"))
		}
	}
}

func (c *cluster) partition(ids ...string) func() {
	var restore []func()
	for id, peer := range c.peers {
		for other, origin := range peer.peers {
			if slices.Contains(ids, id) != slices.Contains(ids, other) {
				peer.peers[other] = "https://127.0.0.1:0"
				restore = append(restore, func() { peer.peers[other] = origin })
			}
		}
	}
	return func() {
		for _, f := range restore {
			f()
		}
	}
}

func write(t *testing.T, node *replication.Node, payload string) replication.Position {
	t.Helper()
	a, err := node.Admit()
	must(t, err)
	p, err := a.Commit(t.Context(), []byte(payload))
	must(t, err)
	return p
}

func TestVersionBarrier(t *testing.T) {
	c := newCluster(t)
	client := c.peers["a"]
	_, hello := client.Node.Begin("c")
	required := hello.Version
	for _, offered := range []replication.Version{
		{}, {PeerProtocol: 2, StorageSchema: 3, ManifestDigest: required.ManifestDigest},
		{PeerProtocol: 3, StorageSchema: 1, ManifestDigest: required.ManifestDigest},
		{PeerProtocol: 3, StorageSchema: 2, ManifestDigest: required.ManifestDigest},
		{PeerProtocol: 3, StorageSchema: 3, ManifestDigest: replication.Digest{9}},
		{PeerProtocol: 3, StorageSchema: 3},
	} {
		hello.Version = offered
		for path, msg := range map[string]any{
			helloPath: hello, joinPath: join{Hello: hello},
			rpcPath:      request{Version: offered, RPC: replication.Request{Op: replication.Grant, Term: 9}},
			snapshotPath: request{Version: offered, RPC: replication.Request{Op: replication.Fetch}},
		} {
			err := client.exchange(t.Context(), "c", path, msg, nil)
			var mismatch *replication.IncompatibleVersionError
			if !errors.As(err, &mismatch) || mismatch.HTTPStatus() != 426 || mismatch.Required != required || mismatch.Offered != offered {
				t.Fatalf("%s: unexpected version response %v", path, err)
			}
		}
	}
	for _, body := range []string{`{}`, `{"Version":{"PeerProtocol":3,"StorageSchema":3,"ManifestDigest":[2]}}`} {
		_, err := client.post(t.Context(), "c", helloPath, []byte(body), "", client.timeout)
		var mismatch *replication.IncompatibleVersionError
		if !errors.As(err, &mismatch) || mismatch.Required != required {
			t.Fatal("missing or truncated version", err)
		}
	}
	state, err := c.disks["c"].Load()
	must(t, err)
	if state.Term != 0 || state.VotedFor != "" {
		t.Fatal("incompatible vote persisted")
	}
	want(t, c.peers["c"].Node.Promote(t.Context(), 1), replication.ErrAuthentication)
	c.start(t)
	must(t, c.peers["c"].Node.Renew(t.Context()))
}

func TestAuthentication(t *testing.T) {
	c := newCluster(t)
	a := c.peers["a"]
	ctx := t.Context()
	begin := func() join {
		i, h := a.Node.Begin("c")
		var challenge replication.Challenge
		must(t, a.exchange(ctx, "c", helloPath, h, &challenge))
		proof, err := i.Join(challenge)
		must(t, err)
		return join{h, challenge.Hello.Nonce, proof}
	}
	var ack replication.Digest
	j := begin()
	j.Proof[0] ^= 1
	want(t, a.exchange(ctx, "c", joinPath, j, &ack), replication.ErrAuthentication)
	j = begin()
	j.ChallengeNonce[0] ^= 1
	want(t, a.exchange(ctx, "c", joinPath, j, &ack), replication.ErrAuthentication)
	j = begin()
	c.clock.now.Add(int64(a.timeout))
	want(t, a.exchange(ctx, "c", joinPath, j, &ack), replication.ErrAuthentication)
	j = begin()
	must(t, a.exchange(ctx, "c", joinPath, j, &ack))
	want(t, a.exchange(ctx, "c", helloPath, j.Hello, &replication.Challenge{}), replication.ErrAuthentication)
	want(t, a.exchange(ctx, "c", joinPath, j, &ack), replication.ErrAuthentication)
	c.start(t)
	s := a.sessions["c"]
	data, err := json.Marshal(request{Peer: "a", Sequence: s.sent.Add(1), Version: a.version, Status: true})
	must(t, err)
	tag := mac(s.key, []byte(rpcPath), data)
	post := func(tag replication.Digest) error {
		res, err := a.post(ctx, "c", rpcPath, data, hex.EncodeToString(tag[:]), a.timeout)
		if err == nil {
			res.Close()
		}
		return err
	}
	forged := tag
	forged[0] ^= 1
	want(t, post(forged), replication.ErrAuthentication)
	must(t, post(tag))
	want(t, post(tag), replication.ErrAuthentication)
	must(t, a.Connect(ctx, "c"))
	want(t, post(tag), replication.ErrAuthentication)
}

func TestOrderedAppend(t *testing.T) {
	c := newCluster(t)
	c.start(t)
	leader := c.peers["c"]
	write(t, leader.Node, "first")
	end := write(t, leader.Node, "second")
	first, err := c.disks["c"].Entry(1)
	must(t, err)
	second, err := c.disks["c"].Entry(2)
	must(t, err)
	appendToPeer := func(entries ...replication.Entry) error {
		_, err := leader.AppendEntries(t.Context(), "a", 1, entries)
		return err
	}
	bad := first
	bad.CRC32C++
	want(t, appendToPeer(bad), replication.ErrCorrupt)
	bad = first
	bad.Digest[0] ^= 1
	want(t, appendToPeer(bad), replication.ErrCorrupt)
	want(t, appendToPeer(second), replication.ErrGap)
	must(t, appendToPeer(first, first, second))
	applied, err := c.disks["a"].Load()
	must(t, err)
	if applied.Applied != end {
		t.Fatal("append did not persist the final position", applied.Applied)
	}
	must(t, c.peers["a"].Node.CatchUp(t.Context(), "c"))
	state, code, err := leader.Status(t.Context(), "a")
	must(t, err)
	if code != 200 || state.Applied != end {
		t.Fatal(code, state.Applied)
	}
}

func TestPartition(t *testing.T) {
	c := newCluster(t, replication.Member{ID: "b", Role: replication.Lobe}, replication.Member{ID: "s2", Role: replication.Sentinel})
	c.start(t)
	ctx := t.Context()
	a, b, leader := c.peers["a"].Node, c.peers["b"].Node, c.peers["c"].Node
	write(t, leader, "shared")
	must(t, b.CatchUp(ctx, "c"))
	tail := write(t, leader, "tail")
	must(t, a.CatchUp(ctx, "c"))
	heal := c.partition("c", "a")
	want(t, leader.Renew(ctx), replication.ErrQuorum)
	c.clock.now.Add(int64(grant))
	want(t, b.Promote(ctx, 2), replication.ErrPosition)
	for _, id := range []string{"b", "s", "s2"} {
		state, err := c.disks[id].Load()
		must(t, err)
		if state.Term != 2 || state.VotedFor != "b" {
			t.Fatal("missing grant", id)
		}
	}
	_, err := b.Admit()
	want(t, err, replication.ErrFenced)
	heal()
	reconnect := c.partition("c")
	c.clock.now.Add(int64(grant))
	want(t, b.Promote(ctx, 3), replication.ErrPosition)
	c.clock.now.Add(int64(grant))
	must(t, a.Promote(ctx, 4))
	next := write(t, a, "continued")
	if next.Seq != tail.Seq+1 {
		t.Fatal(next)
	}
	reconnect()
	for _, n := range []*replication.Node{b, leader} {
		must(t, n.CatchUp(ctx, "a"))
		if state, code := n.Status(); code != 200 || state.Head != next {
			t.Fatal(code, state.Head)
		}
	}
}

func TestHandoff(t *testing.T) {
	c := newCluster(t)
	c.start(t)
	leader := c.peers["c"].Node
	accepted := make([]*replication.Admission, 200)
	for i := range accepted {
		a, err := leader.Admit()
		must(t, err)
		accepted[i] = a
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	var h replication.Handoff
	var handoffErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		h, handoffErr = leader.Handoff(ctx, "drain", "a")
	}()
	defer func() { cancel(); <-done }()
	for {
		a, err := leader.Admit()
		if errors.Is(err, replication.ErrFenced) {
			break
		}
		must(t, err)
		a.Cancel()
		must(t, ctx.Err())
		runtime.Gosched()
	}
	for _, a := range accepted {
		_, err := a.Commit(ctx, []byte("accepted"))
		must(t, err)
	}
	<-done
	must(t, handoffErr)
	state, code, err := c.peers["c"].Status(ctx, "a")
	must(t, err)
	if code != 200 || state.Completed != h || h.Final.Seq != 200 || state.Head != h.Final {
		t.Fatal(code, h, state.Head)
	}
	_, err = leader.Admit()
	want(t, err, replication.ErrFenced)
	if p := write(t, c.peers["a"].Node, "new leader"); p.Seq != 201 {
		t.Fatal(p)
	}
}

func TestReturningCortex(t *testing.T) {
	for _, name := range []string{"clean", "unshipped"} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			c.start(t)
			ctx := t.Context()
			old, next := c.peers["c"], c.peers["a"]
			tail := write(t, old.Node, "shared")
			must(t, next.Node.CatchUp(ctx, "c"))
			heal := c.partition("c")
			if name == "unshipped" {
				tail = write(t, old.Node, "unshipped")
			}
			c.clock.now.Add(int64(grant))
			must(t, next.Node.Promote(ctx, 2))
			var pinned replication.Position
			for range 66 {
				pinned = write(t, next.Node, "snapshot")
			}
			must(t, next.Node.Prune(ctx))
			if c.disks["a"].retention.Floor.Seq <= tail.Seq {
				t.Fatal("floor did not pass returning head")
			}
			heal()
			d := c.disks["c"]
			if name == "unshipped" {
				want(t, old.Node.CatchUp(ctx, "a"), replication.ErrHalted)
				state, code, err := next.Status(ctx, "c")
				must(t, err)
				marker, err := d.read(haltKey)
				must(t, err)
				if code != 503 || !state.Halted || state.Head != tail || len(d.installed) != 0 || !bytes.Equal(marker, []byte{1}) {
					t.Fatal(code, state.Head, marker)
				}
				return
			}
			var suffix replication.Position
			d.onStage = func() {
				if _, code := old.Node.Status(); code != 503 {
					t.Fatal("healthy during install")
				}
				suffix = write(t, next.Node, "suffix")
			}
			must(t, old.Node.CatchUp(ctx, "a"))
			state, code, err := next.Status(ctx, "c")
			must(t, err)
			if code != 200 || state.Head != suffix || suffix.Seq != pinned.Seq+1 || len(d.installed) != 1 {
				t.Fatal(code, state.Head, suffix, len(d.installed))
			}
			install := d.installed[0]
			if install.Head != pinned || install.Term != 2 || install.VotedFor != "a" {
				t.Fatal(install)
			}
			for seq := uint64(1); seq <= suffix.Seq; seq++ {
				got, err := d.read(dataKey(seq))
				must(t, err)
				expected, err := c.disks["a"].read(dataKey(seq))
				must(t, err)
				if !bytes.Equal(got, expected) {
					t.Fatal("wrong record", seq)
				}
			}
		})
	}
}

func TestInterruptedSnapshotPreservesHaltUntilProof(t *testing.T) {
	ctx := t.Context()
	other := newCluster(t)
	other.start(t)
	write(t, other.peers["c"].Node, "conflicting")
	conflict, err := other.disks["c"].Entry(1)
	must(t, err)

	c := newCluster(t)
	c.start(t)
	leader, follower := c.peers["c"], c.peers["a"]
	prefix := write(t, leader.Node, "shared")
	must(t, follower.Node.CatchUp(ctx, "c"))
	_, err = leader.AppendEntries(ctx, "a", 1, []replication.Entry{conflict})
	want(t, err, replication.ErrHalted)
	var head replication.Position
	for range 66 {
		head = write(t, leader.Node, "newer")
	}
	must(t, leader.Node.Prune(ctx))
	d := c.disks["a"]
	limit := follower.snapshotLimit
	follower.snapshotLimit = 64
	want(t, follower.Node.CatchUp(ctx, "c"), replication.ErrCorrupt)
	state, err := d.Load()
	must(t, err)
	marker, err := d.read(haltKey)
	must(t, err)
	if !state.Halted || !state.InstallingSnapshot || state.Head != prefix || len(d.installed) != 0 || !bytes.Equal(marker, []byte{1}) {
		t.Fatal(state, marker)
	}
	follower.snapshotLimit = limit
	must(t, follower.Node.CatchUp(ctx, "c"))
	if len(d.installed) != 1 || !d.installed[0].Halted || d.installed[0].Term != state.Term || d.installed[0].VotedFor != state.VotedFor {
		t.Fatal(d.installed)
	}
	state, code, err := leader.Status(ctx, "a")
	must(t, err)
	if state.Halted || code != 200 || state.Head != head {
		t.Fatal(code, state)
	}
}
