package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
)

func openSSE(t *testing.T, srv *MCPServer, token, session string) (string, func() string) {
	t.Helper()
	httpServer := httptest.NewServer(srv.srv.Handler)
	t.Cleanup(httpServer.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", httpServer.URL+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set(mcpSessionHeader, session)
	resp, err := httpServer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open stream: %s", resp.Status)
	}
	scanner := bufio.NewScanner(resp.Body)
	next := func() string {
		t.Helper()
		for scanner.Scan() {
			if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
				return data
			}
		}
		t.Fatalf("stream ended before the expected message: %v", scanner.Err())
		return ""
	}
	return next(), next
}

func TestSSERepliesBelongToTheRequestingSession(t *testing.T) {
	srv := New(":0", &fakeEngine{}, "shared", nil, nil, nil)
	post := func(path, session, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), "POST", path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer shared")
		req.Header.Set(mcpSessionHeader, session)
		w := httptest.NewRecorder()
		srv.srv.Handler.ServeHTTP(w, req)
		return w
	}
	initialize := func() string {
		t.Helper()
		w := post("/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
		id := w.Header().Get(mcpSessionHeader)
		if id == "" {
			t.Fatal("initialize returned no session ID")
		}
		return id
	}
	first, second := initialize(), initialize()
	endpoint, firstEvent := openSSE(t, srv, "shared", first)
	_, secondEvent := openSSE(t, srv, "shared", second)
	reply := post("/mcp", second, `{"jsonrpc":"2.0","id":4242,"method":"ping"}`)
	if got := secondEvent(); got != strings.TrimSpace(reply.Body.String()) || !strings.Contains(got, `"id":4242`) {
		t.Fatalf("requester's stream received %q, POST returned %q", got, reply.Body)
	}
	legacy := post(endpoint, "", `{"jsonrpc":"2.0","id":53,"method":"ping"}`)
	if got := firstEvent(); got != strings.TrimSpace(legacy.Body.String()) || !strings.Contains(got, `"id":53`) {
		t.Fatalf("unrelated session received %q before its own response", got)
	}
	bad := post("/mcp", "", "{")
	var rpc JSONRPCResponse
	if err := json.Unmarshal(bad.Body.Bytes(), &rpc); err != nil || rpc.Error == nil || rpc.Error.Code != -32700 {
		t.Fatalf("unbound POST lost its parse error: HTTP %d %q", bad.Code, bad.Body)
	}
	var clients sync.WaitGroup
	for range 10 {
		clients.Go(func() {
			for range 20 {
				w := post("/mcp", "", `{"jsonrpc":"2.0","id":17,"method":"ping"}`)
				if !strings.Contains(w.Body.String(), `"id":17`) {
					t.Error(w.Body.String())
				}
			}
		})
	}
	clients.Wait()
	post("/mcp", first, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	post("/mcp", first, `{"jsonrpc":"2.0","id":54,"method":"ping"}`)
	if got := firstEvent(); !strings.Contains(got, `"id":54`) {
		t.Fatalf("unbound requests reached a stream: %q", got)
	}
}

func TestSSEMessageCannotBorrowAnotherCredential(t *testing.T) {
	store := newMockKeyStore(auth.APIKey{ID: "observer", Vault: "other", Mode: auth.ModeObserve})
	srv := newAuthTestServer(store)
	endpoint, _ := openSSE(t, srv, "mdb_static", "")
	r := httptest.NewRequest("POST", endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	r.Header.Set("Authorization", "Bearer mk_observer")
	w := httptest.NewRecorder()
	srv.srv.Handler.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("session accepted another credential: HTTP %d", w.Code)
	}
}
