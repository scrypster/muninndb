package rest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/fts"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestChangeAdminPassword_NotFoundReturns404(t *testing.T) {
	store := newTestAuthStore(t)
	srv := newTestServer(t, store)

	body, _ := json.Marshal(map[string]string{
		"username":     "missing-admin",
		"new_password": "new-strong-password-123",
	})
	req := httptest.NewRequest(http.MethodPut, "/api/admin/password", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("PUT /api/admin/password for unknown user returned HTTP %d (body=%q), want 404", w.Code, w.Body.String())
	}
}

func TestRESTCanonicalAliases_EvolveAndLink(t *testing.T) {
	store := newTestAuthStore(t)
	if err := store.SetVaultConfig(auth.VaultConfig{Name: "default", Public: true}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}
	srv := newTestServer(t, store)

	req := httptest.NewRequest(http.MethodPost, "/api/engrams/01ARZ3NDEKTSV4RRFFQ69G5FAV/evolve",
		strings.NewReader(`{"content":"alias replacement","reason":"test alias"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("evolve content alias returned HTTP %d (%q), want 200", w.Code, w.Body.String())
	}

	reqConflict := httptest.NewRequest(http.MethodPost, "/api/engrams/01ARZ3NDEKTSV4RRFFQ69G5FAV/evolve",
		strings.NewReader(`{"new_content":"a","content":"b","reason":"conflict"}`))
	reqConflict.Header.Set("Content-Type", "application/json")
	wConflict := httptest.NewRecorder()
	srv.mux.ServeHTTP(wConflict, reqConflict)
	if wConflict.Code != http.StatusBadRequest {
		t.Fatalf("evolve conflicting aliases returned HTTP %d (%q), want 400", wConflict.Code, wConflict.Body.String())
	}
	if !strings.Contains(wConflict.Body.String(), "new_content") || !strings.Contains(wConflict.Body.String(), "content") {
		t.Fatalf("conflict response should name both fields: %q", wConflict.Body.String())
	}

	reqLink := httptest.NewRequest(http.MethodPost, "/api/link",
		strings.NewReader(`{"source_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","target_id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","relation":"supports"}`))
	reqLink.Header.Set("Content-Type", "application/json")
	wLink := httptest.NewRecorder()
	srv.mux.ServeHTTP(wLink, reqLink)
	if wLink.Code != http.StatusOK {
		t.Fatalf("link canonical relation string returned HTTP %d (%q), want 200", wLink.Code, wLink.Body.String())
	}

	reqLinkConflict := httptest.NewRequest(http.MethodPost, "/api/link",
		strings.NewReader(`{"source_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","target_id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","relation":"supports","rel_type":2}`))
	reqLinkConflict.Header.Set("Content-Type", "application/json")
	wLinkConflict := httptest.NewRecorder()
	srv.mux.ServeHTTP(wLinkConflict, reqLinkConflict)
	if wLinkConflict.Code != http.StatusBadRequest {
		t.Fatalf("link conflicting relation/rel_type returned HTTP %d (%q), want 400", wLinkConflict.Code, wLinkConflict.Body.String())
	}

	reqTrav := httptest.NewRequest(http.MethodPost, "/api/traverse",
		strings.NewReader(`{"start_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","relation":"supports"}`))
	reqTrav.Header.Set("Content-Type", "application/json")
	wTrav := httptest.NewRecorder()
	srv.mux.ServeHTTP(wTrav, reqTrav)
	if wTrav.Code != http.StatusOK {
		t.Fatalf("traverse singular relation alias returned HTTP %d (%q), want 200", wTrav.Code, wTrav.Body.String())
	}

	reqTravConflict := httptest.NewRequest(http.MethodPost, "/api/traverse",
		strings.NewReader(`{"start_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","relations":["supports"],"rel_types":["contradicts"]}`))
	reqTravConflict.Header.Set("Content-Type", "application/json")
	wTravConflict := httptest.NewRecorder()
	srv.mux.ServeHTTP(wTravConflict, reqTravConflict)
	if wTravConflict.Code != http.StatusBadRequest {
		t.Fatalf("traverse conflicting aliases returned HTTP %d (%q), want 400", wTravConflict.Code, wTravConflict.Body.String())
	}
}

func TestRESTEntityTimeline_UnknownEntityReturns200Empty(t *testing.T) {
	dir := t.TempDir()
	db := v2test.Open(t, v2.Options{Path: dir + "/pebble"})
	pebbleStore := v2bridge.New(db, policy.NewSystemClock())
	t.Cleanup(func() { _ = pebbleStore.Close() })
	authStore := auth.NewV2Store(db, policy.NewSystemClock())
	if err := authStore.SetVaultConfig(auth.VaultConfig{Name: "default", Public: true}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}
	ftsIdx := fts.NewV2Index(pebbleStore)
	hnswReg := hnswpkg.NewV2Registry(pebbleStore, nil)
	act := activation.New(pebbleStore, activation.NewFTSAdapter(ftsIdx), activation.NewHNSWAdapter(hnswReg), activation.NewNoopEmbedder())
	eng := engine.NewEngine(engine.EngineConfig{
		Store:            pebbleStore,
		AuthStore:        authStore,
		FTSIndex:         ftsIdx,
		ActivationEngine: act,
		Embedder:         activation.NewNoopEmbedder(),
		HNSWRegistry:     hnswReg,
	})
	t.Cleanup(eng.Stop)

	srv := NewServer("localhost:0", NewEngineWrapper(eng, hnswReg), authStore, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, dir, nil)
	t.Cleanup(func() { _ = srv.Close() })

	req := httptest.NewRequest(http.MethodGet, "/api/entities/UnknownEntity/timeline", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/entities/UnknownEntity/timeline = HTTP %d (%q), want 200", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	existsRaw, hasExists := resp["exists"]
	exists, okExists := existsRaw.(bool)
	if !hasExists || !okExists || exists {
		t.Fatalf("expected explicit exists=false, got %+v", resp)
	}
	mcRaw, hasMC := resp["mention_count"]
	mc, okMC := mcRaw.(float64)
	if !hasMC || !okMC || mc != 0 {
		t.Fatalf("expected explicit mention_count=0, got %+v", resp)
	}
	cntRaw, hasCnt := resp["count"]
	cnt, okCnt := cntRaw.(float64)
	if !hasCnt || !okCnt || cnt != 0 {
		t.Fatalf("expected explicit count=0, got %+v", resp)
	}
	entsRaw, hasEnts := resp["entries"]
	ents, okEnts := entsRaw.([]any)
	if !hasEnts || !okEnts || len(ents) != 0 {
		t.Fatalf("expected explicit empty entries array, got %+v", resp)
	}
}
