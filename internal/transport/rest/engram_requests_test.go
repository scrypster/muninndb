package rest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage/erf"
)

func TestEngramRequestsRejectUnknownFields(t *testing.T) {
	s := NewServer("", &MockEngine{}, nil, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, "", nil)
	for _, test := range []struct{ path, body, field string }{
		{"/api/activate", `{"context":["kiln"],"limit":1}`, "limit"},
		{"/api/activate", `{"context":["kiln"],"filters":[{"field":"created_after","value":"bad date"}]}`, "created_after"},
		{"/api/activate", `{"context":["kiln"],"filters":[{"field":"created_after","vale":"2024-01-01"}]}`, "vale"},
		{"/api/activate", `{"context":["kiln"],"filters":[{"field":"tag_prefix","op":"gte","value":["batch:"]}]}`, "tag_prefix"},
		{"/api/activate", `{"context":["kiln"],"filters":[{"field":"tags_all","op":"any","value":["batch:01"]}]}`, "tags_all"},
		{"/api/activate", `{"context":["kiln"],"filters":[{"field":"unknown_filter","value":10}]}`, "unknown_filter"},
		{"/api/activate", `{"context":["kiln"],"filters":[{"field":"created_after","op":"lt","value":"2024-03-01"}]}`, "created_after"},
		{"/api/engrams", `{"concept":"kiln","content":"clay","created_by":"potter"}`, "created_by"},
		{"/api/engrams/batch", `{"engrams":[{"concept":"kiln","content":"clay","created_by":"potter"}]}`, "created_by"},
		{"/api/engrams", `{"concept":"kiln","content":"clay"} {}`, "body"},
	} {
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, withFullCtx(httptest.NewRequest("POST", test.path, strings.NewReader(test.body))))
		var out ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusBadRequest || !strings.Contains(out.Error.Message, test.field) {
			t.Errorf("%s: want 400 naming %q, got %d %s", test.path, test.field, w.Code, w.Body.String())
		}
	}
}

func TestActivateCreationWindowAndDefaultLimit(t *testing.T) {
	eng, cleanup := newRESTRetryEnrichEnv(t)
	defer cleanup()
	s := NewServer("", NewEngineWrapper(eng, nil), nil, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, "", nil)
	start := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	var ids []string
	for i := range 25 {
		created := start.AddDate(0, 0, i)
		write, err := eng.Write(t.Context(), &WriteRequest{
			Vault: "default", Concept: "glaze firing", Content: fmt.Sprintf("kiln observation number %d", i),
			CreatedAt: &created, Tags: []string{fmt.Sprintf("batch:%02d", i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, write.ID)
	}
	eng.WaitWriteTimeIdle()
	recall := func(options string) []ActivationItem {
		t.Helper()
		w := httptest.NewRecorder()
		body := `{"context":["kiln"],"read_only":true,"include_weak":true` + options + `}`
		s.mux.ServeHTTP(w, withFullCtx(httptest.NewRequest("POST", "/api/activate", strings.NewReader(body))))
		var response ActivateResponse
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK {
			t.Fatalf("recall %s: %d %s", options, w.Code, w.Body.String())
		}
		return response.Activations
	}
	if got := recall(""); len(got) != 20 {
		t.Errorf("default recall returned %d matches, want 20", len(got))
	}
	if got := recall(`,"filters":[{"field":"state","op":"eq","value":"paused"}]`); len(got) != 0 {
		t.Fatalf("got %d matches for a lifecycle state absent from this vault", len(got))
	}
	for _, options := range []string{
		`,"filters":[{"field":"tags_all","value":["batch:11"]}]`,
		`,"filters":[{"field":"tags_any","op":"any","value":["batch:11","missing"]}]`,
		`,"filters":[{"field":"tag_prefix","op":"eq","value":["batch:","11"]}]`,
		`,"since":"2024-03-12T00:00:00Z","before":"2024-03-13T00:00:00Z"`,
		`,"filters":[{"field":"created_after","op":">=","value":"2024-03-12"},{"field":"created_before","op":"<","value":"2024-03-13"}]`,
	} {
		got := recall(options)
		if len(got) != 1 || got[0].ID != ids[11] {
			t.Errorf("filter %s: want only %s, got %d matches", options, ids[11], len(got))
		}
	}
}

func TestEngramUTF8ByteLimits(t *testing.T) {
	eng, cleanup := newRESTRetryEnrichEnv(t)
	defer cleanup()
	s := NewServer("", NewEngineWrapper(eng, nil), nil, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, "", nil)
	for _, test := range []struct {
		field string
		limit int
	}{
		{"concept", erf.MaxConceptBytes},
		{"content", erf.MaxContentBytes},
	} {
		body := map[string]any{"concept": "glaze", "content": "kiln"}
		atLimit := strings.Repeat("a", test.limit-2) + "é"
		body[test.field] = atLimit + "a"
		w, out := postEngram(t, s, auth.ModeFull, body)
		msg := restErrMessage(out)
		if w.Code != http.StatusBadRequest || !strings.Contains(msg, test.field) || !strings.Contains(msg, fmt.Sprint(test.limit)) || !strings.Contains(msg, fmt.Sprint(test.limit+1)) || !strings.Contains(msg, "bytes") {
			t.Errorf("oversized %s: %d %.180s", test.field, w.Code, w.Body.String())
		}
		body[test.field] = atLimit
		if w, _ := postEngram(t, s, auth.ModeFull, body); w.Code != http.StatusCreated {
			t.Fatalf("at limit %s: %d %.180s", test.field, w.Code, w.Body.String())
		}
	}
}

func TestWriteReceiptUsesPersistedCreationTime(t *testing.T) {
	eng, cleanup := newRESTRetryEnrichEnv(t)
	defer cleanup()
	s := NewServer("", NewEngineWrapper(eng, nil), nil, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, "", nil)
	created := time.Date(2000, 1, 1, 0, 0, 0, 123456789, time.UTC)
	post := func(content, key, hint string) WriteResponse {
		t.Helper()
		body := map[string]any{"concept": "kiln", "content": content, "created_at": created}
		if key != "" {
			body["idempotent_id"] = key
			body["upsert_mode"] = true
		}
		w, _ := postEngram(t, s, auth.ModeFull, body)
		var receipt WriteResponse
		if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || w.Code != http.StatusCreated || receipt.Hint != hint {
			t.Fatalf("%s: %d %s", content, w.Code, w.Body.String())
		}
		read, err := eng.Read(t.Context(), &ReadRequest{Vault: "default", ID: receipt.ID, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		if read.CreatedAt != receipt.CreatedAt || hint != "upsert-evolved" && read.CreatedAt != created.UnixNano() {
			t.Errorf("%s (%s): receipt %d, persisted %d, requested %d", content, hint, receipt.CreatedAt, read.CreatedAt, created.UnixNano())
		}
		return receipt
	}
	first := post("First firing", "", "")
	if dup := post("First firing", "", "duplicate_content"); dup.ID != first.ID {
		t.Fatal("changed ID on duplicate")
	}
	head := post("Plan", "schedule", "upsert-created")
	if same := post("Plan", "schedule", "upsert-identical"); same.ID != head.ID {
		t.Fatal("changed ID on identical upsert")
	}
	if next := post("Revised plan", "schedule", "upsert-evolved"); next.ID == head.ID {
		t.Fatal("missing successor")
	}
}
