package rest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
)

func TestResolveForkRoute(t *testing.T) {
	env := newRealRESTEnv(t, false)
	ws := env.pstore.ResolveVaultPrefix("default")
	for _, action := range []string{"unlink", "retire_other"} {
		t.Run(action, func(t *testing.T) {
			write := func(text string) storage.ULID {
				t.Helper()
				id, err := env.pstore.WriteEngram(t.Context(), ws, &storage.Engram{Concept: text, Content: text})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			root, keep, rival := write("origin "+action), write("keep "+action), write("rival "+action)
			body := ResolveForkRequest{Vault: "default", Action: action, LineageID: root.String(), KeepID: keep.String()}
			post := func(mode string, want int) {
				t.Helper()
				token, _, err := env.authStore.GenerateAPIKey("default", "fork", mode, nil)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/engrams/resolve-fork", bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				env.srv.mux.ServeHTTP(w, req)
				if w.Code != want {
					t.Fatalf("%s: want %d, got %d: %s", mode, want, w.Code, w.Body)
				}
				if want == http.StatusOK {
					var result ResolveForkResponse
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.KeepID != keep.String() || result.Action != action {
						t.Fatalf("response: %s", w.Body)
					}
				}
			}
			post(auth.ModeFull, 400)
			if action == "unlink" {
				body.UnlinkIDs = []string{rival.String()}
			} else {
				body.RetireIDs = []string{rival.String()}
			}
			body.LineageID = storage.NewULID().String()
			post(auth.ModeFull, 404)
			body.LineageID = root.String()
			post(auth.ModeFull, 409)
			for _, id := range []storage.ULID{keep, rival} {
				if err := env.pstore.WriteAssociation(t.Context(), ws, id, root, &storage.Association{TargetID: root, RelType: storage.RelSupersedes, Weight: 1}); err != nil {
					t.Fatal(err)
				}
			}
			for _, mode := range []string{auth.ModeObserve, auth.ModeAppend, auth.ModeWrite} {
				post(mode, 403)
			}
			post(auth.ModeFull, 200)
			if ids, err := env.pstore.SupersedersOf(t.Context(), ws, root); err != nil || len(ids) != 1 || ids[0] != keep {
				t.Fatalf("successors: %v, %v", ids, err)
			}
			if eng, err := env.pstore.GetEngram(t.Context(), ws, rival); err != nil || (eng.State == storage.StateSoftDeleted) != (action == "retire_other") {
				t.Fatalf("unexpected rival: %+v, %v", eng, err)
			}
		})
	}
}

func TestResolveForkAuthless(t *testing.T) {
	env := newRealRESTEnv(t, false)
	srv := NewServer("127.0.0.1:0", env.srv.engine, nil, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, t.TempDir(), nil)
	defer srv.Close()
	ws := env.pstore.ResolveVaultPrefix("default")
	var ids []storage.ULID
	for _, name := range []string{"root", "keep", "rival"} {
		id, err := env.pstore.WriteEngram(t.Context(), ws, &storage.Engram{Concept: name, Content: name})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	for _, id := range ids[1:] {
		if err := env.pstore.WriteAssociation(t.Context(), ws, id, ids[0], &storage.Association{TargetID: ids[0], RelType: storage.RelSupersedes, Weight: 1}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(ResolveForkRequest{Vault: "default", Action: "unlink", LineageID: ids[0].String(), KeepID: ids[1].String(), UnlinkIDs: []string{ids[2].String()}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/engrams/resolve-fork", bytes.NewReader(raw)))
	if w.Code != 200 {
		t.Fatalf("authless resolve: %d %s", w.Code, w.Body)
	}
}
