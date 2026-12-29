package clusterwire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/replication"
)

func TestPendingChallengesSurviveFlood(t *testing.T) {
	c := newCluster(t)
	a := c.peers["a"]
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	i, h := a.Node.Begin("c")
	var challenge replication.Challenge
	must(t, a.exchange(ctx, "c", helloPath, h, &challenge))
	proof, err := i.Join(challenge)
	must(t, err)
	sendHello := func() int {
		_, other := a.Node.Begin("c")
		b, err := json.Marshal(other)
		must(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.peers["c"]+helloPath, bytes.NewReader(b))
		must(t, err)
		res, err := a.client.Do(req)
		must(t, err)
		defer res.Body.Close()
		_, err = io.Copy(io.Discard, res.Body)
		must(t, err)
		return res.StatusCode
	}
	if status := sendHello(); status != http.StatusOK {
		t.Fatal("second HELLO refused", status)
	}
	refused := 0
	for range 200 {
		switch status := sendHello(); status {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			refused++
		case http.StatusOK:
		default:
			t.Fatal("unexpected HELLO status", status)
		}
	}
	if refused == 0 {
		t.Error("unbounded HELLO admission")
	}
	var ack replication.Digest
	must(t, a.exchange(ctx, "c", joinPath, join{h, challenge.Hello.Nonce, proof}, &ack))
	must(t, i.Finish(ack))
	if status := sendHello(); status != http.StatusOK {
		t.Fatal("JOIN did not release its challenge", status)
	}
	c.clock.now.Add(int64(a.timeout))
	must(t, a.Connect(ctx, "c"))
}

func TestTrailingResponseBytes(t *testing.T) {
	c := newCluster(t)
	c.start(t)
	pruneLeader(t, c, "payload")
	leader, follower := c.peers["c"], c.peers["a"]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leader.serve(w, r)
		io.WriteString(w, "UNAUTHENTICATED_TRAILING_GARBAGE")
	}))
	defer server.Close()
	follower.peers["c"] = server.URL
	t.Run("rpc", func(t *testing.T) {
		_, _, err := follower.Status(t.Context(), "c")
		want(t, err, replication.ErrCorrupt)
	})
	t.Run("snapshot", func(t *testing.T) {
		want(t, follower.Node.CatchUp(t.Context(), "c"), replication.ErrCorrupt)
		if len(c.disks["a"].installed) != 0 {
			t.Fatal("installed snapshot with trailing data")
		}
	})
}

type failedBody struct{ err error }

func (b failedBody) Read([]byte) (int, error) { return 0, b.err }

func TestRPCBodyLimits(t *testing.T) {
	peer := newCluster(t).peers["c"]
	payload := "{}" + strings.Repeat(" ", controlLimit)
	for _, tc := range []struct {
		name, mac string
		body      io.Reader
		status    int
	}{
		{"missing", "", strings.NewReader(payload), 413},
		{"malformed", strings.Repeat("x", 64), strings.NewReader(payload), 413},
		{"short", strings.Repeat("0", 62), strings.NewReader(payload), 413},
		{"valid syntax", strings.Repeat("A", 64), strings.NewReader(payload), 426},
		{"broken", "", failedBody{io.ErrUnexpectedEOF}, 400},
		{"timeout", "", failedBody{context.DeadlineExceeded}, 408},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, rpcPath, tc.body)
			r.Header.Set("X-Cluster-MAC", tc.mac)
			w := httptest.NewRecorder()
			peer.serve(w, r)
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d", w.Code, tc.status)
			}
		})
	}
}

func TestHandshakeUnavailable(t *testing.T) {
	c := newCluster(t)
	a := c.peers["a"]
	for _, path := range []string{helloPath, joinPath} {
		t.Run(path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path {
					w.WriteHeader(http.StatusServiceUnavailable)
					io.WriteString(w, "{}")
					return
				}
				c.peers["c"].serve(w, r)
			}))
			defer server.Close()
			a.peers["c"] = server.URL
			want(t, a.Connect(t.Context(), "c"), replication.ErrUnavailable)
		})
	}
}

func TestTransferThirdPeerError(t *testing.T) {
	c := newCluster(t, replication.Member{ID: "b", Role: replication.Lobe})
	c.start(t)
	target := c.peers["a"]
	target.mu.Lock()
	delete(target.sessions, "b")
	target.mu.Unlock()
	_, err := c.peers["c"].Node.Handoff(t.Context(), "drain", "a")
	want(t, err, replication.ErrHandoffOutcomeUnknown)
	if !errors.Is(err, replication.ErrPosition) || errors.Is(err, replication.ErrAuthentication) {
		t.Errorf("third peer failure reported as %v", err)
	}
	for _, cause := range []error{replication.ErrAuthentication, replication.ErrHalted} {
		want(t, remoteError(errorCode(cause)), cause)
		wrapped := fmt.Errorf("%w: b: %w", replication.ErrPosition, cause)
		want(t, remoteError(errorCode(wrapped)), replication.ErrPosition)
	}
}
