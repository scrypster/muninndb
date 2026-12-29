package clusterwire

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/replication"
)

type monotonicClock struct{ start time.Time }

func (c monotonicClock) Mono() time.Duration { return time.Since(c.start) }
func (monotonicClock) Wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func TestHandoffOutlivesRPCTimeout(t *testing.T) {
	c := newClusterWithClock(t, monotonicClock{time.Now()}, 400*time.Millisecond, 200*time.Millisecond)
	c.start(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, err := c.peers["c"].Node.Handoff(ctx, "drain", "a")
	must(t, err)
	if state, status := c.peers["a"].Node.Status(); status != 200 || state.Completed != h {
		t.Fatal(status, state.Completed)
	}
}

func stallVotes(t *testing.T, peer *Transport, id string, flushHeaders bool, expected ...replication.Operation) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q request
		if err := readJSON(r.Body, &q); err != nil {
			t.Error(err)
			return
		}
		if flushHeaders {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		}
		i := int(calls.Add(1)) - 1
		if i >= len(expected) || q.RPC.Op != expected[i] {
			t.Errorf("unexpected call %d to %s: %v", i, id, q.RPC.Op)
		}
		<-r.Context().Done()
	}))
	t.Cleanup(func() {
		server.Close()
		if got := int(calls.Load()); got != len(expected) {
			t.Errorf("got %d calls to %s, want %v", got, id, expected)
		}
	})
	peer.peers[id] = server.URL
}

func TestRenewWithSilentVoters(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		extra   []replication.Member
	}{
		{"short timeout", 100 * time.Millisecond, nil},
		{"one of three", 600 * time.Millisecond, nil},
		{"two of five", 600 * time.Millisecond, []replication.Member{{ID: "b", Role: replication.Lobe}, {ID: "s2", Role: replication.Sentinel}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClusterWithClock(t, monotonicClock{time.Now()}, 300*time.Millisecond, tc.timeout, tc.extra...)
			c.start(t)
			leader := c.peers["c"]
			if len(tc.extra) == 0 {
				stallVotes(t, leader, "s", false, replication.Grant)
			} else {
				stallVotes(t, leader, "b", false, replication.Grant)
				stallVotes(t, leader, "s2", false, replication.Grant)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			must(t, leader.Node.Renew(ctx))
		})
	}
}

func TestPromoteWithStalledLeader(t *testing.T) {
	for _, tc := range []struct {
		name              string
		duration, timeout time.Duration
		flushHeaders      bool
	}{
		{"silent", 300 * time.Millisecond, 600 * time.Millisecond, false},
		{"headers only", 400 * time.Millisecond, 80 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := monotonicClock{time.Now()}
			c := newClusterWithClock(t, clk, tc.duration, tc.timeout)
			c.start(t)
			a := c.peers["a"]
			stallVotes(t, a, "c", tc.flushHeaders, replication.Grant, replication.Freeze)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			must(t, clk.Wait(ctx, tc.duration))
			must(t, a.Node.Promote(ctx, 2))
			authority, err := a.Node.Authority()
			must(t, err)
			if authority.LeaderID != "a" || authority.Term != 2 {
				t.Fatal("unexpected leader", authority)
			}
		})
	}
}

func TestVoteCallerDeadline(t *testing.T) {
	for _, tc := range []struct {
		name         string
		flushHeaders bool
	}{
		{"before headers", false},
		{"after headers", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			c.start(t)
			a := c.peers["a"]
			stallVotes(t, a, "c", tc.flushHeaders, replication.Freeze)
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, err := a.Call(ctx, "c", a.sessions["c"].key, replication.Request{Op: replication.Freeze})
			if err != context.DeadlineExceeded {
				t.Fatalf("expected caller deadline, got %v", err)
			}
		})
	}
}

func pruneLeader(t *testing.T, c *cluster, payload string) replication.Position {
	t.Helper()
	leader := c.peers["c"].Node
	var head replication.Position
	for range 66 {
		head = write(t, leader, payload)
	}
	must(t, leader.Prune(t.Context()))
	return head
}

const snapshotTimeout = 400 * time.Millisecond

func TestSnapshotProgress(t *testing.T) {
	c := newClusterWithClock(t, monotonicClock{time.Now()}, grant, snapshotTimeout)
	c.start(t)
	head := pruneLeader(t, c, strings.Repeat("p", 32<<10))
	d := c.disks["a"]
	d.onPut = func() { time.Sleep(13 * time.Millisecond) }
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	must(t, c.peers["a"].Node.CatchUp(ctx, "c"))
	if elapsed := time.Since(start); elapsed <= 2*snapshotTimeout {
		t.Fatalf("snapshot took %v, want more than twice the progress timeout", elapsed)
	}
	if len(d.installed) != 1 || d.installed[0].Head != head {
		t.Fatal("snapshot did not install at the pruned leader's head")
	}
}

func TestStalledSnapshot(t *testing.T) {
	c := newClusterWithClock(t, monotonicClock{time.Now()}, grant, snapshotTimeout)
	c.start(t)
	a := c.peers["a"]
	key := a.sessions["c"].key
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag, err := hex.DecodeString(r.Header.Get("X-Cluster-MAC"))
		if err != nil || len(tag) != len(key) {
			t.Error("missing request tag")
			return
		}
		frames := chain{key: key, tag: replication.Digest(tag)}
		header, err := json.Marshal(response{Status: 200, Manifest: &replication.Manifest{Count: 1}})
		if err != nil || frames.write(w, header) != nil {
			t.Error("could not send snapshot manifest")
			return
		}
		w.(http.Flusher).Flush()
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer peer.Close()
	a.peers["c"] = peer.URL
	for _, mode := range []string{"request", "chunks", "progress"} {
		t.Run(mode, func(t *testing.T) {
			timeout := 2 * time.Second
			if mode == "request" {
				timeout = snapshotTimeout / 2
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			reply, err := a.Call(ctx, "c", key, replication.Request{Op: replication.Fetch})
			must(t, err)
			defer reply.Snapshot.Close()
			if mode == "chunks" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 50*time.Millisecond)
				defer stop()
			}
			for _, err := range reply.Snapshot.Chunks(ctx) {
				if mode != "progress" {
					want(t, err, context.DeadlineExceeded)
				} else if ctx.Err() != nil || !errors.Is(err, replication.ErrUnavailable) {
					t.Fatalf("expected progress timeout before caller deadline, got %v", err)
				}
				return
			}
			t.Fatal("missing stream error")
		})
	}
}

func TestShutdownClosesBlockedWriter(t *testing.T) {
	done := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		chunk := make([]byte, 64<<10)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	lifetime, stop := context.WithCancel(t.Context())
	server.Config.BaseContext = func(net.Listener) context.Context { return lifetime }
	server.Start()
	defer server.Close()
	tr := &Transport{server: server.Config, client: server.Client(), stop: stop}
	res, err := tr.client.Get(server.URL)
	must(t, err)
	defer res.Body.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	shutdown := make(chan error, 1)
	go func() { shutdown <- tr.Shutdown(ctx) }()
	select {
	case err := <-shutdown:
		want(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		res.Body.Close()
		t.Fatalf("shutdown exceeded deadline: %v", <-shutdown)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler still blocked writing after shutdown")
	}
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("listener still accepting connections")
	}
}

type stalledTLSListener struct {
	net.Listener
	blocked chan struct{}
}

func (l stalledTLSListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &stalledTLSConn{Conn: c, blocked: l.blocked, closed: ctx.Done(), cancel: cancel}, nil
}

type stalledTLSConn struct {
	net.Conn
	blocked  chan struct{}
	closed   <-chan struct{}
	cancel   context.CancelFunc
	timedOut bool
}

func (c *stalledTLSConn) Write(p []byte) (int, error) {
	if c.timedOut {
		select {
		case c.blocked <- struct{}{}:
		default:
		}
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		case <-time.After(5 * time.Second):
			return 0, context.DeadlineExceeded
		}
	}
	n, err := c.Conn.Write(p)
	var netErr net.Error
	c.timedOut = errors.As(err, &netErr) && netErr.Timeout()
	return n, err
}

func (c *stalledTLSConn) Close() error {
	c.cancel()
	return c.Conn.Close()
}

func TestShutdownDrainsStalledTLSSnapshot(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	blocked := make(chan struct{}, 1)
	listeners := map[string]net.Listener{"c": stalledTLSListener{l, blocked}}
	c := newClusterWithListeners(t, monotonicClock{time.Now()}, grant, time.Second, listeners)
	c.start(t)
	head := pruneLeader(t, c, strings.Repeat("x", 128<<10))
	a := c.peers["a"]
	state, _ := a.Node.Status()
	reply, err := a.Call(t.Context(), "c", a.sessions["c"].key, replication.Request{Op: replication.Fetch, HistoryID: state.HistoryID})
	must(t, err)
	if reply.Snapshot == nil {
		t.Fatal("missing snapshot")
	}
	defer reply.Snapshot.Close()
	if reply.Snapshot.Manifest().Position != head {
		t.Fatal("wrong snapshot position")
	}
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("TLS close did not stall after the snapshot write timed out")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = c.peers["c"].Shutdown(ctx)
	elapsed := time.Since(start)
	c.disks["c"].close()
	want(t, err, context.DeadlineExceeded)
	if elapsed > time.Second {
		t.Fatalf("shutdown took %v with a stalled TLS reader", elapsed)
	}
}
