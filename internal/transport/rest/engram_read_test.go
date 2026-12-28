package rest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestGetEngramReadOnly(t *testing.T) {
	eng, cleanup := newRESTRetryEnrichEnv(t)
	defer cleanup()
	s := NewServer("", NewEngineWrapper(eng, nil), nil, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, "", nil)
	store := eng.Store()
	ws := store.ResolveVaultPrefix("default")
	start := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	seed := func(concept string) storage.ULID {
		t.Helper()
		id, err := store.WriteEngram(t.Context(), ws, &storage.Engram{
			Concept: concept, Content: "read for review", CreatedAt: start, UpdatedAt: start, LastAccess: start, AccessCount: 7,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	read := func(id storage.ULID, query string, mode func(*http.Request) *http.Request, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, mode(httptest.NewRequest("GET", "/api/engrams/"+id.String()+query, nil)))
		if w.Code != status {
			t.Errorf("GET %s: want %d, got %d %s", query, status, w.Code, w.Body.String())
		}
		if status == http.StatusOK {
			var got ReadResponse
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.ID != id.String() || got.Content != "read for review" {
				t.Fatalf("GET %s: %s", query, w.Body.String())
			}
		}
	}

	audit, normal := seed("audit"), seed("ordinary")
	read(audit, "?read_only=true", withFullCtx, http.StatusOK)
	read(audit, "?read_only=false", withObserveCtx, http.StatusOK)
	read(audit, "?read_only=bad", withFullCtx, http.StatusBadRequest)
	read(audit, "?read_only=false&read_only=true", withFullCtx, http.StatusBadRequest)
	read(normal, "", withFullCtx, http.StatusOK)
	eng.Stop()
	got, err := store.GetEngramUncached(t.Context(), ws, audit)
	if err != nil || got.AccessCount != 7 || !got.LastAccess.Equal(start) || store.EngramLastAccessNs(ws, audit) != 0 {
		t.Errorf("read-only access changed recency or count: %+v, err=%v", got, err)
	}
	got, err = store.GetEngramUncached(t.Context(), ws, normal)
	if err != nil || got.AccessCount != 8 || !got.LastAccess.After(start) {
		t.Errorf("ordinary read did not reinforce once: %+v, err=%v", got, err)
	}
}
