package ui_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/logging"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/ui"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestUIEvents_GapFrameOnOverrun(t *testing.T) {
	ring := logging.NewRingBuffer(3, nil)
	for i := range 10 {
		ring.Add(logging.LogEntry{Level: "INFO", Time: time.Now().UTC(), Msg: "line", Attrs: map[string]string{"i": string(rune('0' + i))}})
	}

	srv, err := ui.NewServer(makeMockFS(), &mockEngine{}, http.NotFoundHandler(), nil, nil, ring, nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	reg := stream.NewRegistry(stream.DefaultConfig())
	srv.SetStreamRegistry(reg)

	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/events?after_seq=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer resp.Body.Close()

	sc := bufio.NewScanner(resp.Body)
	var sawGap bool
	var dropped float64
	for sc.Scan() {
		line := sc.Text()
		if line == "event: gap" {
			if sc.Scan() {
				dataLine := strings.TrimPrefix(sc.Text(), "data: ")
				var payload map[string]any
				if err := json.Unmarshal([]byte(dataLine), &payload); err != nil {
					t.Fatalf("unmarshal gap: %v", err)
				}
				dropped, _ = payload["dropped"].(float64)
				sawGap = true
				break
			}
		}
	}
	if !sawGap || dropped != 6 {
		t.Fatalf("sawGap=%v dropped=%v, want true and 6 (seqs 2..7 dropped when ring holds 8..10)", sawGap, dropped)
	}
	reg.SealAndCancel("shutdown")
}

func TestUIEvents_CancelOnLogoutAndShutdown(t *testing.T) {
	opts := storage.DefaultOptions()
	opts.FS = vfs.NewMem()
	db := v2test.New(t)

	authStore := auth.NewV2Store(db, policy.NewSystemClock())
	if err := authStore.CreateAdmin("admin", "secret-pass-123"); err != nil {
		t.Fatal(err)
	}
	secret := []byte("ui-test-session-secret-32-bytes!")
	token, err := auth.NewSessionToken("admin", secret)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := ui.NewServer(makeMockFS(), &mockEngine{}, http.NotFoundHandler(), authStore, secret, logging.NewRingBuffer(16, nil), nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	reg := stream.NewRegistry(stream.DefaultConfig())
	srv.SetStreamRegistry(reg)

	ts := httptest.NewServer(srv)
	defer ts.Close()

	sseReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: token})
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events status = %d, want 200", sseResp.StatusCode)
	}

	streamDone := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		var out strings.Builder
		for sc.Scan() {
			out.WriteString(sc.Text())
			out.WriteByte('\n')
		}
		streamDone <- out.String()
	}()

	logoutReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/logout", nil)
	logoutReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: token})
	logoutResp, err := ts.Client().Do(logoutReq)
	if err != nil {
		t.Fatalf("POST /api/auth/logout: %v", err)
	}
	logoutResp.Body.Close()

	select {
	case body := <-streamDone:
		if !strings.Contains(body, `"logout"`) {
			t.Fatalf("expected logout shutdown event, got %q", body)
		}
	case <-time.After(time.Second):
		t.Fatal("/events stream did not close promptly on logout")
	}

	reopenReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/events", nil)
	reopenReq.AddCookie(&http.Cookie{Name: "muninn_session", Value: token})
	reopenResp, err := ts.Client().Do(reopenReq)
	if err != nil {
		t.Fatal(err)
	}
	reopenResp.Body.Close()
	if reopenResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("logged-out session cookie reopened /events with status %d, want 401", reopenResp.StatusCode)
	}
}
