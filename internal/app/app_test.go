package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/stream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOpCatalog_AuthAndEnumeration(t *testing.T) {
	cat := DefaultCatalog()
	if len(cat.MCPTools()) != 46 {
		t.Fatalf("MCPTools count = %d, want 46", len(cat.MCPTools()))
	}
	readSpec, ok := cat.Lookup("session")
	if !ok || readSpec.Class != ClassRead {
		t.Fatalf("session spec = %+v, ok=%v", readSpec, ok)
	}
	if err := cat.Authorize(readSpec, auth.ModeObserve, false); err != nil {
		t.Fatalf("observe should read: %v", err)
	}
	if err := cat.Authorize(readSpec, auth.ModeWrite, false); err == nil {
		t.Fatal("write-only should not read")
	}

	mutSpec, ok := cat.Lookup("evolve")
	if !ok || mutSpec.Class != ClassMutate {
		t.Fatalf("evolve spec = %+v, ok=%v", mutSpec, ok)
	}
	if err := cat.Authorize(mutSpec, auth.ModeObserve, false); err == nil {
		t.Fatal("observe must not mutate")
	}
	if err := cat.Authorize(mutSpec, auth.ModeAppend, false); err == nil {
		t.Fatal("append must not mutate existing")
	}
	if err := cat.Authorize(mutSpec, auth.ModeFull, false); err != nil {
		t.Fatalf("full should mutate: %v", err)
	}
}

func TestAliasResolution(t *testing.T) {
	res, err := ResolveRelationAlias(map[string]any{"rel_type": "supports"})
	if err != nil || !res.Found || res.Value != "supports" || len(res.Notes) == 0 {
		t.Fatalf("ResolveRelationAlias legacy = %+v, err=%v", res, err)
	}
	_, err = ResolveRelationAlias(map[string]any{"relation": "supports", "rel_type": "contradicts"})
	if err == nil || !strings.Contains(err.Error(), "relation") || !strings.Contains(err.Error(), "rel_type") {
		t.Fatalf("expected conflict error naming both fields, got %v", err)
	}

	relRes, err := ResolveRelationsAlias(map[string]any{"relation": "depends_on"})
	if err != nil || !relRes.Found || len(relRes.Values) != 1 || relRes.Values[0] != "depends_on" || len(relRes.Notes) == 0 {
		t.Fatalf("ResolveRelationsAlias singular = %+v, err=%v", relRes, err)
	}
	_, err = ResolveRelationsAlias(map[string]any{"relations": []any{"supports"}, "rel_type": "contradicts"})
	if err == nil || !strings.Contains(err.Error(), "relations") || !strings.Contains(err.Error(), "rel_type") {
		t.Fatalf("expected conflict error naming both fields, got %v", err)
	}

	nc, err := ResolveNewContentAlias(map[string]any{"content": "updated text"})
	if err != nil || !nc.Found || nc.Value != "updated text" || len(nc.Notes) == 0 {
		t.Fatalf("ResolveNewContentAlias = %+v, err=%v", nc, err)
	}
}

func TestCursorCodec_RejectsTamperedCrossScopeAndExpired(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	codec := NewCursorCodec([]byte("cursor-test-secret-32-bytes-long"), time.Hour, func() time.Time { return now })

	want := CursorExpectation{
		Vault:       "default",
		Incarnation: "inc1",
		Op:          "session",
		ScopeHash:   HashCursorField("scopeA"),
		FilterHash:  HashCursorField("since:2026-01-01"),
		Dir:         "desc",
	}
	tok, err := codec.Sign(CursorPayload{
		Vault:       want.Vault,
		Incarnation: want.Incarnation,
		Op:          want.Op,
		ScopeHash:   want.ScopeHash,
		FilterHash:  want.FilterHash,
		Dir:         want.Dir,
		LastKey:     "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	got, err := codec.Verify(tok, want)
	if err != nil || got.LastKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("Verify valid: %+v, err=%v", got, err)
	}

	if _, err := codec.Verify(tok+"tamper", want); err == nil {
		t.Fatal("accepted tampered signature")
	}
	wrongScope := want
	wrongScope.ScopeHash = HashCursorField("scopeB")
	if _, err := codec.Verify(tok, wrongScope); err == nil {
		t.Fatal("accepted cross-scope cursor")
	}
	wrongInc := want
	wrongInc.Incarnation = "inc2"
	if _, err := codec.Verify(tok, wrongInc); err == nil {
		t.Fatal("accepted stale incarnation cursor")
	}

	now = now.Add(2 * time.Hour)
	if _, err := codec.Verify(tok, want); err == nil {
		t.Fatal("accepted expired cursor")
	}
}

func TestPageEncoder_WireExactAndOversizedRow1(t *testing.T) {
	type row struct {
		ID              string   `json:"id"`
		Text            string   `json:"text"`
		TruncatedFields []string `json:"truncated_fields,omitempty"`
		Continuation    string   `json:"continuation,omitempty"`
	}
	type envelope struct {
		Rows       []row  `json:"rows"`
		NextCursor string `json:"next_cursor,omitempty"`
		Truncated  bool   `json:"truncated"`
	}

	items := []row{
		{ID: "01TEST00000000000000000001", Text: strings.Repeat("日本語abc", 1000)},
		{ID: "01TEST00000000000000000002", Text: "short"},
	}

	page, err := EncodePage(PageSpec[row, envelope]{
		Items:    items,
		MaxBytes: 512,
		BuildEnvelope: func(rows []row, nextCursor string, truncated bool) envelope {
			return envelope{Rows: rows, NextCursor: nextCursor, Truncated: truncated}
		},
		MakeCursor: func(last row) (string, error) {
			return "cursor-" + last.ID, nil
		},
		ShrinkRow: func(item row, previewBytes int) row {
			preview, cut := TruncateUTF8Runes(item.Text, previewBytes)
			out := row{ID: item.ID, Text: preview}
			if cut {
				out.TruncatedFields = []string{"text"}
				out.Continuation = ReadContinuation(item.ID)
			}
			return out
		},
	})
	if err != nil {
		t.Fatalf("EncodePage: %v", err)
	}
	raw, _ := json.Marshal(page.Envelope)
	if len(raw) > 512 {
		t.Fatalf("encoded wire size %d > 512", len(raw))
	}
	if len(page.Items) != 1 || !page.Truncated || page.NextCursor == "" {
		t.Fatalf("unexpected page shape: %+v", page)
	}
	if !utf8.ValidString(page.Items[0].Text) {
		t.Fatal("truncated preview is not valid UTF-8")
	}
	if page.Items[0].Continuation != "muninn_read(01TEST00000000000000000001)" {
		t.Fatalf("continuation = %q", page.Items[0].Continuation)
	}
}

type testLeaderErr struct{}

func (testLeaderErr) Error() string { return "not leader" }
func (testLeaderErr) LeaderInfo() (string, string, string) {
	return "replica", "node-1", "10.0.0.1:8475"
}

func TestSurfaceErrorMapping(t *testing.T) {
	rm := ToREST(auth.ErrAdminNotFound)
	if rm.HTTPStatus != http.StatusNotFound || rm.WireCode != MBPCodeEngramNotFound {
		t.Fatalf("admin not found REST = %+v", rm)
	}

	unavailable := errors.Join(errors.New("private detail"), ErrClusterUnavailable)
	refusal := ToREST(unavailable)
	if refusal.HTTPStatus != http.StatusServiceUnavailable || refusal.WireCode != 5004 || refusal.Message != ErrClusterUnavailable.Error() {
		t.Fatalf("cluster unavailable REST = %+v", refusal)
	}
	if code, _ := ToMCP(unavailable); code != -32002 {
		t.Fatalf("cluster unavailable MCP = %d", code)
	}
	lm := ToREST(testLeaderErr{})
	if lm.HTTPStatus != http.StatusMisdirectedRequest || lm.WireCode != MBPCodeNotCortex || lm.Headers.Get("X-Muninn-Cortex") != "10.0.0.1:8475" {
		t.Fatalf("not leader REST = %+v", lm)
	}
	if code, _ := ToMBP(testLeaderErr{}); code != 4015 {
		t.Fatalf("not leader MBP = %d, want 4015", code)
	}
	if st, _ := status.FromError(ToGRPC(testLeaderErr{})); st.Code() != codes.FailedPrecondition {
		t.Fatalf("not leader gRPC = %v, want FailedPrecondition", st.Code())
	}

	if code, _ := ToMCP(Conflict("cas conflict", errors.New("stale"))); code != -32009 {
		t.Fatalf("conflict MCP = %d, want -32009", code)
	}
	if code, _ := ToMBP(NewError(CodeIdempotencyConflict, "dup")); code != 4004 {
		t.Fatalf("idempotency MBP = %d, want 4004", code)
	}
	om := ToREST(&stream.OverloadError{RetryAfter: 2 * time.Second, Scope: "session", Reason: "full"})
	if om.HTTPStatus != http.StatusTooManyRequests || om.Headers.Get("Retry-After") != "2" {
		t.Fatalf("overload REST = %+v", om)
	}
}
