package rest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOldVaultKeyCannotAccessRenamedWorkflow(t *testing.T) {
	env := newScopeEnv(t)
	ctx := t.Context()
	const oldName = "wf-manifest"
	const newName = "archive"
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	token, _, err := env.eng.CreateWorkflowVault(ctx, oldName, "worker", start, start.Add(time.Hour))
	require.NoError(t, err)
	key, meta, err := env.store.GenerateAPIKey(oldName, "operator", auth.ModeFull, nil)
	require.NoError(t, err)
	original, err := env.eng.Write(ctx, &mbp.WriteRequest{Vault: oldName, Concept: "private", Content: "original record"})
	require.NoError(t, err)
	path := "/api/engrams/" + original.ID
	status, body := env.get(t, path, key, false)
	require.Equal(t, http.StatusOK, status, string(body))
	status, body = env.post(t, "/api/admin/vaults/"+oldName+"/rename", `{"new_name":"archive"}`, "", true)
	require.Equal(t, http.StatusOK, status, string(body))
	_, err = env.store.ValidateCapability(token)
	assert.Error(t, err)
	assert.ErrorIs(t, env.store.APIKeyStillValid(&meta), auth.ErrKeyNoLongerValid)
	status, _ = env.get(t, path, key, false)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = env.post(t, "/api/engrams", `{"concept":"unexpected","content":"must stay out"}`, key, false)
	assert.Equal(t, http.StatusUnauthorized, status)
	for _, test := range []struct {
		admin bool
		want  int
	}{{false, http.StatusUnauthorized}, {true, http.StatusConflict}} {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, env.url+path+"?vault="+oldName, nil)
		require.NoError(t, err)
		if test.admin {
			req.AddCookie(&http.Cookie{Name: "muninn_session", Value: env.session})
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, test.want, resp.StatusCode, "delete via old name, admin=%t", test.admin)
	}
	keys, err := env.store.ListAPIKeys(oldName)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.Equal(t, meta.ID, keys[0].ID)
	status, body = env.get(t, path+"?vault="+newName, "", true)
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), "original record")
}

func (e *scopeEnv) adminVaultRequest(t *testing.T, method, path, body string, want int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, e.url+"/api/admin/"+path, strings.NewReader(body))
	require.NoError(t, err)
	req.AddCookie(&http.Cookie{Name: "muninn_session", Value: e.session})
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, string(got))
}

func TestAdminVaultOwnership(t *testing.T) {
	env := newScopeEnv(t)
	const config = "vaults/config"
	env.adminVaultRequest(t, http.MethodPut, config, `{"name":"wf-created","workflow_expires_at":"2000-01-01T00:00:00Z"}`, http.StatusOK)
	assert.True(t, env.eng.VaultNameExists("wf-created"))
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	for _, name := range []string{"wf-private", "wf-tuned"} {
		_, _, err := env.eng.CreateWorkflowVault(t.Context(), name, "worker", start, start.Add(time.Hour))
		require.NoError(t, err)
	}
	env.adminVaultRequest(t, http.MethodPut, config, `{"name":"wf-private","public":false}`, http.StatusOK)
	env.adminVaultRequest(t, http.MethodPut, "vault/wf-tuned/plasticity", `{"preset":"reference"}`, http.StatusOK)
	for _, name := range []string{"wf-created", "wf-private", "wf-tuned"} {
		record, err := env.store.GetVaultRecord(name)
		require.NoError(t, err)
		assert.Nil(t, record.WorkflowExpiresAt, name)
	}
}

func TestAdminDeleteConfigOnlyVaultRetiresCapabilities(t *testing.T) {
	env := newScopeEnv(t)
	const name = "wf-config-only"
	expiry := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	require.NoError(t, env.store.SetVaultConfig(auth.VaultConfig{Name: name}))
	token, _, err := env.store.GenerateCapability(name, "worker", auth.ModeFull, "workflow_vault", &expiry)
	require.NoError(t, err)
	require.False(t, env.eng.VaultNameExists(name))
	env.adminVaultRequest(t, http.MethodDelete, "vaults/"+name, "", http.StatusNoContent)
	_, err = env.store.ValidateCapability(token)
	assert.Error(t, err)
	_, _, err = env.eng.CreateWorkflowVault(t.Context(), name, "next", expiry, expiry.Add(time.Hour))
	require.NoError(t, err)
}

func TestAdminVaultChangesDuringReclamation(t *testing.T) {
	env := newScopeEnv(t)
	const name = "wf-retiring"
	start := time.Date(2099, 4, 2, 10, 0, 0, 0, time.UTC)
	expiry := start.Add(time.Hour)
	_, cap, err := env.eng.CreateWorkflowVault(t.Context(), name, "worker", start, expiry)
	require.NoError(t, err)
	removed, err := env.store.ReclaimWorkflowVault(env.eng.Store().(auth.WorkflowVaultRegistry), name, expiry.Add(time.Second), func() (func(), error) {
		t.Run("revoke", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodDelete, "vaults/"+name+"/capabilities/"+cap.ID, "", http.StatusConflict)
		})
		t.Run("create key", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodPost, "keys", `{"vault":"wf-retiring","label":"operator"}`, http.StatusConflict)
		})
		t.Run("clone", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodPost, "vaults/"+name+"/clone", `{"new_name":"copy"}`, http.StatusConflict)
		})
		t.Run("merge", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodPost, "vaults/"+name+"/merge-into", `{"target":"pilot-station"}`, http.StatusConflict)
		})
		t.Run("import", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodPost, "vaults/import?vault="+name, "", http.StatusConflict)
		})
		t.Run("export", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodGet, "vaults/"+name+"/export", "", http.StatusConflict)
		})
		t.Run("markdown", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodGet, "vaults/"+name+"/export-markdown", "", http.StatusConflict)
		})
		t.Run("reembed", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodPost, "vaults/"+name+"/reembed", "", http.StatusConflict)
		})
		t.Run("rebuild", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodPost, "vaults/"+name+"/reindex-hnsw", "", http.StatusConflict)
		})
		t.Run("reindex", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodPost, "vaults/"+name+"/reindex-fts", "", http.StatusConflict)
		})
		t.Run("reset", func(t *testing.T) {
			env.adminVaultRequest(t, http.MethodPost, "vaults/"+name+"/repair-watermark/reset", `{"which":"all"}`, http.StatusConflict)
		})
		return func() {}, nil
	})
	require.NoError(t, err)
	require.True(t, removed)
}

type pausedVaultBody struct {
	io.Reader
	started chan struct{}
	resume  chan struct{}
}

func (b *pausedVaultBody) Read(p []byte) (int, error) {
	if b.started != nil {
		close(b.started)
		<-b.resume
		b.started = nil
	}
	return b.Reader.Read(p)
}

func TestActiveRESTVaultRequest(t *testing.T) {
	env := newScopeEnv(t)
	server := NewServer("127.0.0.1:0", NewEngineWrapper(env.eng, nil), env.store, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, "", nil)
	started, resume := make(chan struct{}), make(chan struct{})
	body := &pausedVaultBody{strings.NewReader(`{"concept":"pending","content":"protected memory"}`), started, resume}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/engrams", body)
	req.Header.Set("Authorization", "Bearer "+env.key(t, auth.ModeFull))
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.Handler().ServeHTTP(rec, req)
	}()
	select {
	case <-started:
		assert.Error(t, env.eng.RenameVault(t.Context(), env.pinned, "different"))
	case <-done:
		t.Fatalf("write returned before decoding body with HTTP %d", rec.Code)
	case <-time.After(5 * time.Second):
		close(resume)
		<-done
		t.Fatal("request did not reach body decoding")
	}
	close(resume)
	<-done
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	require.NoError(t, env.eng.RenameVault(t.Context(), env.pinned, "different"))
}

func TestStalePublicConfigCannotOpenRenamedVault(t *testing.T) {
	env := newScopeEnv(t)
	store := env.eng.Store().(*storage.PebbleStore)
	ws := store.ResolveVaultPrefix(env.public)
	require.NoError(t, store.RenameVault(ws, env.public, "archive"))
	status, body := env.get(t, "/api/engrams?vault="+env.public, "", false)
	require.Equal(t, http.StatusUnauthorized, status, string(body))
	status, body = env.get(t, "/api/engrams?vault=archive", "", true)
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), "Entry 0 in the "+env.public+" log.")
}

func TestAdminRequestsAfterDefaultRename(t *testing.T) {
	env := newScopeEnv(t)
	_, err := env.eng.Write(t.Context(), &mbp.WriteRequest{Vault: "default", Concept: "manifest", Content: "cargo at pier nine"})
	require.NoError(t, err)
	env.adminVaultRequest(t, http.MethodPost, "vaults/default/rename", `{"new_name":"archive"}`, http.StatusOK)

	status, body := env.get(t, "/api/vaults", "", true)
	assert.Equal(t, http.StatusOK, status, string(body))
	assert.Contains(t, string(body), `"archive"`)
	status, body = env.get(t, "/api/stats", "", true)
	assert.Equal(t, http.StatusOK, status, string(body))
	var stats statBody
	require.NoError(t, json.Unmarshal(body, &stats))
	assert.Equal(t, "server", stats.Scope)
	assert.Equal(t, int64(11), stats.EngramCount)
	status, body = env.post(t, "/api/hello", hello("archive"), "", true)
	assert.Equal(t, http.StatusOK, status, string(body))
	assert.Contains(t, string(body), `"vault_id":"archive"`)
	status, body = env.post(t, "/api/hello", hello("default"), "", true)
	assert.Equal(t, http.StatusConflict, status, string(body))

	for _, path := range []string{"/api/engrams", "/api/stats?vault=default", "/api/admin/entity-graph?vault=default", "/api/admin/embed/status?vault=default", "/api/admin/vaults/default/export-markdown"} {
		status, _ = env.get(t, path, "", true)
		assert.Equal(t, http.StatusConflict, status, path)
	}
	status, body = env.get(t, "/api/engrams?vault=archive", "", true)
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), "cargo at pier nine")
	env.adminVaultRequest(t, http.MethodPost, "vaults/archive/rename", `{"new_name":"default"}`, http.StatusOK)
	status, body = env.get(t, "/api/engrams", "", true)
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), "cargo at pier nine")
}

func TestVaultSpaceRequiresAdminSession(t *testing.T) {
	env := newScopeEnv(t)
	key, _, err := env.store.GenerateAPIKey(env.pinned, "reader", auth.ModeFull, nil)
	require.NoError(t, err)
	path := "/api/admin/vaults/" + env.pinned + "/space"
	for _, bearer := range []string{"", key, "cap_invalid"} {
		code, _ := env.get(t, path, bearer, false)
		assert.Equal(t, http.StatusUnauthorized, code)
		code, _ = env.post(t, path+"/rollback", "", bearer, false)
		assert.Equal(t, http.StatusUnauthorized, code)
	}
	code, body := env.get(t, path, "", true)
	require.Equal(t, http.StatusOK, code, string(body))
	assert.Contains(t, string(body), `"rollback_eligible":false`)
	code, _ = env.post(t, path+"/rollback", "", "", true)
	assert.Equal(t, http.StatusConflict, code)
	code, _ = env.get(t, "/api/admin/vaults/missing/space", "", true)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = env.get(t, "/api/admin/vaults/BAD/space", "", true)
	assert.Equal(t, http.StatusBadRequest, code)
}
