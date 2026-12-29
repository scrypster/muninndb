package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func TestShutdownWith200OpenSSEStreamsUnderOneSecond(t *testing.T) {
	srv := New("127.0.0.1:0", &fakeEngine{}, "shared", nil, nil, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.ServeListener(ln)
	}()

	const streamCount = 200
	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        streamCount + 16,
			MaxIdleConnsPerHost: streamCount + 16,
			MaxConnsPerHost:     streamCount + 16,
		},
	}
	t.Cleanup(client.CloseIdleConnections)

	opened := make([]*http.Response, 0, streamCount)
	var mu sync.Mutex
	var openWG sync.WaitGroup
	var openErr atomic.Value

	for range streamCount {
		openWG.Add(1)
		go func() {
			defer openWG.Done()
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/mcp", nil)
			if err != nil {
				openErr.CompareAndSwap(nil, err)
				return
			}
			req.Header.Set("Authorization", "Bearer shared")
			resp, err := client.Do(req)
			if err != nil {
				openErr.CompareAndSwap(nil, err)
				return
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				openErr.CompareAndSwap(nil, fmt.Errorf("status %d", resp.StatusCode))
				return
			}
			buf := make([]byte, 64)
			if _, err := resp.Body.Read(buf); err != nil {
				resp.Body.Close()
				openErr.CompareAndSwap(nil, err)
				return
			}
			mu.Lock()
			opened = append(opened, resp)
			mu.Unlock()
		}()
	}
	openWG.Wait()
	defer func() {
		for _, r := range opened {
			r.Body.Close()
		}
	}()
	if v := openErr.Load(); v != nil {
		t.Fatalf("failed opening 200 streams: %v", v)
	}

	start := time.Now()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), time.Second)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown failed with 200 open SSE streams after %v: %v", time.Since(start), err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("Shutdown took %v, want < 1s", elapsed)
	}
	<-serveDone

	rebind, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port %s not released cleanly after shutdown: %v", addr, err)
	}
	rebind.Close()
}

type countingLinkEngine struct {
	fakeEngine
	calls     atomic.Int32
	last      *mbp.LinkRequest
	lastWrite *mbp.WriteRequest
	mu        sync.Mutex
}

func (e *countingLinkEngine) Link(_ context.Context, req *mbp.LinkRequest) (*mbp.LinkResponse, error) {
	e.calls.Add(1)
	e.mu.Lock()
	e.last = req
	e.mu.Unlock()
	return &mbp.LinkResponse{OK: true}, nil
}

func (e *countingLinkEngine) Write(_ context.Context, req *mbp.WriteRequest) (*mbp.WriteResponse, error) {
	e.calls.Add(1)
	e.mu.Lock()
	e.lastWrite = req
	e.mu.Unlock()
	return &mbp.WriteResponse{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV"}, nil
}

type gatedFlusherWriter struct {
	mu       sync.Mutex
	header   http.Header
	code     int
	buf      strings.Builder
	flushes  int
	blockCh  chan struct{}
	blocked  chan struct{}
	unblock  sync.Once
	blockOnN int
}

func newGatedFlusherWriter(blockOnFlush int) *gatedFlusherWriter {
	return &gatedFlusherWriter{
		header:   make(http.Header),
		blockCh:  make(chan struct{}),
		blocked:  make(chan struct{}),
		blockOnN: blockOnFlush,
	}
}

func (w *gatedFlusherWriter) Header() http.Header { return w.header }
func (w *gatedFlusherWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.code = code
	w.mu.Unlock()
}
func (w *gatedFlusherWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	return n, err
}
func (w *gatedFlusherWriter) Flush() {
	w.mu.Lock()
	w.flushes++
	n := w.flushes
	w.mu.Unlock()
	if n == w.blockOnN {
		close(w.blocked)
		<-w.blockCh
	}
}
func (w *gatedFlusherWriter) Release() {
	w.unblock.Do(func() { close(w.blockCh) })
}

func TestBoundMCPSSE_PreDispatchBackpressure429NoSideEffects(t *testing.T) {
	eng := &countingLinkEngine{}
	srv := New(":0", eng, "shared", nil, nil, nil)
	srv.SetStreamRegistry(stream.NewRegistry(stream.Config{
		SessionMaxItems: 2,
		SessionMaxBytes: 1 << 20,
		GlobalMaxBytes:  4 << 20,
		ReserveWait:     30 * time.Millisecond,
		RetryAfter:      2 * time.Second,
	}))

	initReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	initReq.Header.Set("Authorization", "Bearer shared")
	initW := httptest.NewRecorder()
	srv.srv.Handler.ServeHTTP(initW, initReq)
	sessionID := initW.Header().Get(mcpSessionHeader)
	if sessionID == "" {
		t.Fatal("missing session ID")
	}

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	gw := newGatedFlusherWriter(2)
	defer gw.Release()

	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		sseReq := httptest.NewRequest(http.MethodGet, "/mcp", nil).WithContext(sseCtx)
		sseReq.Header.Set("Authorization", "Bearer shared")
		sseReq.Header.Set(mcpSessionHeader, sessionID)
		srv.srv.Handler.ServeHTTP(gw, sseReq)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		srv.sseSessionsMu.RLock()
		_, bound := srv.streamableSessions[sessionID]
		srv.sseSessionsMu.RUnlock()
		if bound {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("SSE session never bound")
		}
		time.Sleep(5 * time.Millisecond)
	}

	post := func(id int) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"muninn_link","arguments":{"source_id":"a","target_id":"b","relation":"supports"}}}`, id)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer shared")
		req.Header.Set(mcpSessionHeader, sessionID)
		w := httptest.NewRecorder()
		srv.srv.Handler.ServeHTTP(w, req)
		return w
	}

	w1 := post(10)
	if w1.Code != http.StatusOK {
		t.Fatalf("post 1 = %d, want 200", w1.Code)
	}
	select {
	case <-gw.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE writer never blocked on flush 2")
	}

	w2 := post(11)
	if w2.Code != http.StatusOK {
		t.Fatalf("post 2 = %d, want 200", w2.Code)
	}
	if got := eng.calls.Load(); got != 2 {
		t.Fatalf("engine calls after 2 admitted posts = %d, want 2", got)
	}

	before := eng.calls.Load()
	w3 := post(12)
	if w3.Code != http.StatusTooManyRequests {
		t.Fatalf("post 3 on saturated session = HTTP %d, want 429", w3.Code)
	}
	if ra := w3.Header().Get("Retry-After"); ra != "2" {
		t.Fatalf("Retry-After = %q, want 2", ra)
	}
	if eng.calls.Load() != before {
		t.Fatalf("engine was called on 429 rejected request: calls %d -> %d", before, eng.calls.Load())
	}

	gw.Release()
	sseCancel()
	<-sseDone
}

type largeSessionEngine struct {
	fakeEngine
	entries []SessionEntry
}

func (e *largeSessionEngine) Session(_ context.Context, _ string, req SessionRequest) (*SessionSummary, error) {
	start := 0
	if req.Before != "" {
		for i, entry := range e.entries {
			if entry.ID == req.Before {
				start = i + 1
				break
			}
		}
	}
	if req.Offset > 0 {
		start += req.Offset
	}
	if start > len(e.entries) {
		start = len(e.entries)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	end := start + limit
	if end > len(e.entries) {
		end = len(e.entries)
	}
	page := append([]SessionEntry(nil), e.entries[start:end]...)
	truncated := end < len(e.entries)
	nextBefore := ""
	if truncated && len(page) > 0 {
		nextBefore = page[len(page)-1].ID
	}
	return &SessionSummary{
		Writes:     page,
		Since:      req.Since,
		Total:      len(e.entries),
		Returned:   len(page),
		Truncated:  truncated,
		Offset:     req.Offset,
		Limit:      limit,
		NextBefore: nextBefore,
	}, nil
}

func TestHandleSession_Enforces16KiBWireBudgetAndOversizedRow1(t *testing.T) {
	entries := make([]SessionEntry, 60)
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for i := range entries {
		entries[i] = SessionEntry{
			ID:        fmt.Sprintf("01JTESTSESSION0000000000%02d", 60-i),
			Concept:   strings.Repeat("alpha-beta-gamma-", 30),
			CreatedAt: base.Add(-time.Duration(i) * time.Minute),
		}
	}
	srv := newTestServerWith(&largeSessionEngine{entries: entries})

	seen := make(map[string]bool)
	cursor := ""
	for pageNum := range 20 {
		args := map[string]any{
			"vault": "default",
			"since": "2026-01-01T00:00:00Z",
			"limit": 60,
		}
		if cursor != "" {
			args["cursor"] = cursor
		}
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      pageNum + 1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "muninn_session", "arguments": args},
		})
		w := postRPC(t, srv, string(payload))
		if len(w.Body.Bytes()) > 16384 {
			t.Fatalf("page %d wire response is %d bytes, exceeds 16384", pageNum, len(w.Body.Bytes()))
		}
		resp := decodeResp(t, w.Body.String())
		if resp.Error != nil {
			t.Fatalf("page %d error: %+v", pageNum, resp.Error)
		}
		inner := extractInnerJSON(t, resp)
		writes, _ := inner["writes"].([]any)
		for _, raw := range writes {
			row, _ := raw.(map[string]any)
			idStr, _ := row["id"].(string)
			if seen[idStr] {
				t.Fatalf("duplicate id %s across cursor pages", idStr)
			}
			seen[idStr] = true
		}
		nextCursor, _ := inner["next_cursor"].(string)
		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}
	if len(seen) != len(entries) {
		t.Fatalf("cursor walk visited %d entries, want %d", len(seen), len(entries))
	}

	tampered := postRPC(t, srv, `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"muninn_session","arguments":{"vault":"default","since":"2026-01-01T00:00:00Z","cursor":"forged.sig"}}}`)
	tamperedResp := decodeResp(t, tampered.Body.String())
	if tamperedResp.Error == nil || tamperedResp.Error.Code != -32602 {
		t.Fatalf("forged cursor = %+v, want -32602", tamperedResp)
	}

	oversized := []SessionEntry{
		{
			ID:        "01JOVERSIZED00000000000001",
			Concept:   strings.Repeat("日本語テスト", 3500),
			CreatedAt: base,
		},
	}
	srvOversized := newTestServerWith(&largeSessionEngine{entries: oversized})
	w2 := postRPC(t, srvOversized, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"muninn_session","arguments":{"vault":"default","since":"2026-01-01T00:00:00Z"}}}`)
	if len(w2.Body.Bytes()) > 16384 {
		t.Fatalf("oversized single-row muninn_session wire response is %d bytes, exceeds 16384", len(w2.Body.Bytes()))
	}
	resp2 := decodeResp(t, w2.Body.String())
	if resp2.Error != nil {
		t.Fatalf("unexpected error: %+v", resp2.Error)
	}
	inner := extractInnerJSON(t, resp2)
	writes, _ := inner["writes"].([]any)
	if len(writes) != 1 {
		t.Fatalf("expected 1 minimal row, got %d", len(writes))
	}
	row0, _ := writes[0].(map[string]any)
	if _, hasTrunc := row0["truncated_fields"]; !hasTrunc {
		t.Fatalf("expected truncated_fields on oversized row, got %+v", row0)
	}
	if cont, _ := row0["continuation"].(string); !strings.Contains(cont, "muninn_read(") {
		t.Fatalf("expected muninn_read continuation on oversized row, got %+v", row0)
	}
}

func TestCanonicalAliases_LinkTraverseEvolve(t *testing.T) {
	eng := &countingLinkEngine{}
	srv := newTestServerWith(eng)

	w := postRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"muninn_link","arguments":{"source_id":"a","target_id":"b","rel_type":"supports"}}}`)
	resp := decodeResp(t, w.Body.String())
	if resp.Error != nil {
		t.Fatalf("muninn_link rel_type alias failed: %+v", resp.Error)
	}
	inner := extractInnerJSON(t, resp)
	if notes, _ := inner["notes"].([]any); len(notes) == 0 {
		t.Fatalf("expected deprecation note on rel_type alias, got %+v", inner)
	}

	wConflict := postRPC(t, srv, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"muninn_link","arguments":{"source_id":"a","target_id":"b","relation":"supports","rel_type":"contradicts"}}}`)
	respConflict := decodeResp(t, wConflict.Body.String())
	if respConflict.Error == nil || respConflict.Error.Code != -32602 {
		t.Fatalf("expected -32602 on conflicting relation/rel_type, got %+v", respConflict)
	}
	if !strings.Contains(respConflict.Error.Message, "relation") || !strings.Contains(respConflict.Error.Message, "rel_type") {
		t.Fatalf("conflict error must name both fields: %q", respConflict.Error.Message)
	}

	wTravConflict := postRPC(t, srv, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"muninn_traverse","arguments":{"start_id":"a","relations":["supports"],"rel_types":["contradicts"]}}}`)
	respTravConflict := decodeResp(t, wTravConflict.Body.String())
	if respTravConflict.Error == nil || respTravConflict.Error.Code != -32602 {
		t.Fatalf("expected -32602 on conflicting relations/rel_types, got %+v", respTravConflict)
	}

	wInlineAlias := postRPC(t, srv, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"muninn_remember","arguments":{"content":"inline rel alias","relationships":[{"target_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","rel_type":"supports"}]}}}`)
	respInlineAlias := decodeResp(t, wInlineAlias.Body.String())
	if respInlineAlias.Error != nil {
		t.Fatalf("inline rel_type alias failed: %+v", respInlineAlias.Error)
	}
	if eng.lastWrite == nil || len(eng.lastWrite.Relationships) != 1 || eng.lastWrite.Relationships[0].Relation != "supports" {
		t.Fatalf("inline rel_type alias not resolved onto WriteRequest: %+v", eng.lastWrite)
	}

	wInlineConflict := postRPC(t, srv, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"muninn_remember","arguments":{"content":"inline rel conflict","relationships":[{"target_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","relation":"supports","rel_type":"contradicts"}]}}}`)
	respInlineConflict := decodeResp(t, wInlineConflict.Body.String())
	if respInlineConflict.Error == nil || respInlineConflict.Error.Code != -32602 {
		t.Fatalf("expected -32602 on conflicting inline relation/rel_type, got %+v", respInlineConflict)
	}
}

func TestEntityTimeline_16KiBWireBudgetAndUnknownEntity(t *testing.T) {
	entries := make([]engine.TimelineEntry, 40)
	base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for i := range entries {
		entries[i] = engine.TimelineEntry{
			EngramID:  fmt.Sprintf("01JTIMELINE0000000000000%02d", i),
			Concept:   strings.Repeat("timeline-concept-", 10),
			Summary:   strings.Repeat("summary-detail-text-", 35),
			CreatedAt: base.Add(time.Duration(i) * time.Hour),
		}
	}
	tl := &engine.EntityTimeline{
		Entity:       "MegaEntity",
		Exists:       true,
		FirstSeen:    base,
		MentionCount: len(entries),
		Entries:      entries,
		Count:        len(entries),
	}
	srv := newTestServerWith(&entityTimelineEngine{timeline: tl})
	w := postRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"muninn_entity_timeline","arguments":{"vault":"default","entity_name":"MegaEntity","limit":40}}}`)
	if len(w.Body.Bytes()) > 16384 {
		t.Fatalf("muninn_entity_timeline wire response is %d bytes, exceeds 16384 byte ceiling", len(w.Body.Bytes()))
	}
	resp := decodeResp(t, w.Body.String())
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(extractInnerJSONString(t, resp)), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if nc, _ := out["next_cursor"].(string); nc == "" {
		t.Fatalf("expected non-empty next_cursor on truncated timeline page, got %+v", out)
	}

	unknownTL := &engine.EntityTimeline{
		Entity:       "NoSuchEntity",
		Exists:       false,
		MentionCount: 0,
		Entries:      []engine.TimelineEntry{},
		Count:        0,
	}
	srvUnknown := newTestServerWith(&entityTimelineEngine{timeline: unknownTL})
	wUnknown := postRPC(t, srvUnknown, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"muninn_entity_timeline","arguments":{"vault":"default","entity_name":"NoSuchEntity"}}}`)
	respUnknown := decodeResp(t, wUnknown.Body.String())
	if respUnknown.Error != nil {
		t.Fatalf("unknown entity must not return JSON-RPC error, got %+v", respUnknown.Error)
	}
	unknownInner := extractInnerJSON(t, respUnknown)
	existsRaw, hasExists := unknownInner["exists"]
	exists, okExists := existsRaw.(bool)
	if !hasExists || !okExists || exists {
		t.Fatalf("expected explicit exists=false, got %+v", unknownInner)
	}
	mcRaw, hasMC := unknownInner["mention_count"]
	mc, okMC := mcRaw.(float64)
	if !hasMC || !okMC || mc != 0 {
		t.Fatalf("expected explicit mention_count=0, got %+v", unknownInner)
	}
	cntRaw, hasCnt := unknownInner["count"]
	cnt, okCnt := cntRaw.(float64)
	if !hasCnt || !okCnt || cnt != 0 {
		t.Fatalf("expected explicit count=0, got %+v", unknownInner)
	}
	entsRaw, hasEnts := unknownInner["entries"]
	ents, okEnts := entsRaw.([]any)
	if !hasEnts || !okEnts || len(ents) != 0 {
		t.Fatalf("expected explicit empty entries array, got %+v", unknownInner)
	}
}

func extractInnerJSONString(t *testing.T, resp JSONRPCResponse) string {
	t.Helper()
	resMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("result not a map: %T", resp.Result)
	}
	content, ok := resMap["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("missing content: %+v", resMap)
	}
	first, _ := content[0].(map[string]any)
	txt, _ := first["text"].(string)
	return txt
}
