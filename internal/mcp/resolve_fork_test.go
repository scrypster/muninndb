package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/scrypster/muninndb/internal/app"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
)

func TestResolveForkTool(t *testing.T) {
	env := newRealMCPEnv(t)
	ws := env.pstore.ResolveVaultPrefix("default")
	write := func(content string) storage.ULID {
		t.Helper()
		id, err := env.pstore.WriteEngram(t.Context(), ws, &storage.Engram{Concept: content, Content: content})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for _, action := range []string{"unlink", "retire_other"} {
		t.Run(action, func(t *testing.T) {
			root, keep, rival := write("origin "+action), write("keep "+action), write("rival "+action)
			for _, id := range []storage.ULID{keep, rival} {
				if err := env.pstore.WriteAssociation(t.Context(), ws, id, root, &storage.Association{TargetID: root, RelType: storage.RelSupersedes, Weight: 1}); err != nil {
					t.Fatal(err)
				}
			}
			args := map[string]any{"lineage_id": root.String(), "keep_id": keep.String(), "action": action}
			call := func(mode string, want int) {
				t.Helper()
				token, _, err := env.authStore.GenerateAPIKey("default", "fork", mode, nil)
				if err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "muninn_resolve_fork", "arguments": args}})
				if err != nil {
					t.Fatal(err)
				}
				w := postRPCWithToken(t, env.srv, token, string(body))
				var response struct {
					Error  struct{ Code int }
					Result struct{ Content []struct{ Text string } }
				}
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Error.Code != want {
					t.Fatalf("mode %s: want code %d, got %s", mode, want, w.Body.String())
				}
				if want == 0 && (len(response.Result.Content) != 1 || !strings.Contains(response.Result.Content[0].Text, keep.String())) {
					t.Fatalf("missing result: %s", w.Body.String())
				}
			}
			call(auth.ModeFull, app.MCPCodeInvalidParams)
			if action == "unlink" {
				args["unlink_ids"] = []string{rival.String()}
			} else {
				args["retire_ids"] = []string{rival.String()}
			}
			for _, mode := range []string{auth.ModeObserve, auth.ModeAppend, auth.ModeWrite} {
				call(mode, app.MCPCodeUnauthorized)
			}
			call(auth.ModeFull, 0)
			call(auth.ModeFull, app.MCPCodeConflict)
			if ids, err := env.pstore.SupersedersOf(t.Context(), ws, root); err != nil || len(ids) != 1 || ids[0] != keep {
				t.Fatalf("successors: %v, %v", ids, err)
			}
			if eng, err := env.pstore.GetEngram(t.Context(), ws, rival); err != nil || (eng.State == storage.StateSoftDeleted) != (action == "retire_other") {
				t.Fatalf("unexpected rival: %+v, %v", eng, err)
			}
		})
	}
}
