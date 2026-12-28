package mcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestRememberReportsFallbackRelationOnEachWrite(t *testing.T) {
	eng, srv, _, cleanup := newDebtServer(t)
	defer cleanup()
	target := callTool(t, srv, "muninn_remember", `{"vault":"clay","content":"Original glaze formula"}`)["id"].(string)
	entry := func(content, relation string) string {
		return fmt.Sprintf(`"content":%q,"relationships":[{"target_id":%q,"relation":%q}]`, content, target, relation)
	}
	check := func(row map[string]any, rejected string, want storage.RelType) {
		t.Helper()
		hint, _ := row["hint"].(string)
		if rejected != "" && (!strings.Contains(hint, rejected) || !strings.Contains(hint, "relates_to") || !strings.Contains(hint, "supersedes")) {
			t.Errorf("missing fallback and valid alternatives for %q: %v", rejected, row)
		}
		if rejected == "" && strings.Contains(hint, "relates_to") {
			t.Errorf("unrelated item inherited a warning: %v", row)
		}
		edges, err := eng.GetAssociations(t.Context(), "clay", row["id"].(string), 10)
		if err != nil || len(edges) != 1 || edges[0].TargetID.String() != target || edges[0].RelType != want || edges[0].Weight != 0.9 {
			t.Fatalf("stored edges %v, err=%v", edges, err)
		}
	}
	single := callTool(t, srv, "muninn_remember", `{"vault":"clay",`+entry("Firing chart", "superseded_by")+`}`)
	check(single, "superseded_by", storage.RelRelatesTo)
	batch := callTool(t, srv, "muninn_remember_batch", fmt.Sprintf(`{"vault":"clay","memories":[{%s},{%s}]}`, entry("Test tile", "proves"), entry("Clay source", "references")))
	rows := batch["results"].([]any)
	check(rows[0].(map[string]any), "proves", storage.RelRelatesTo)
	check(rows[1].(map[string]any), "", storage.RelReferences)
}

func TestRememberReportsSkippedRelationships(t *testing.T) {
	_, srv, _, cleanup := newDebtServer(t)
	defer cleanup()
	args := `{"vault":"clay","content":"Firing schedule","relationships":[` + strings.Repeat(`{"relation":"supports"},`, 30) + `{"relation":"references","target_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}]}`
	row := callTool(t, srv, "muninn_remember", args)
	hint, _ := row["hint"].(string)
	if !strings.Contains(hint, "30") || !strings.Contains(hint, "target_id") || !strings.Contains(hint, "1 relationship") {
		t.Fatalf("expected separate notices for missing fields and the extra item, got %v", row)
	}
}

func TestDirectLinkConflictRecovery(t *testing.T) {
	_, srv, _, cleanup := newDebtServer(t)
	defer cleanup()
	first := callTool(t, srv, "muninn_remember", `{"vault":"clay","content":"first"}`)["id"].(string)
	second := callTool(t, srv, "muninn_remember", `{"vault":"clay","content":"second"}`)["id"].(string)
	args := func(rel string) string {
		return fmt.Sprintf(`{"vault":"clay","source_id":%q,"target_id":%q,"relation":%q}`, first, second, rel)
	}
	out := callTool(t, srv, "muninn_link", args("advances"))
	if !strings.Contains(fmt.Sprint(out["hint"]), "advances") {
		t.Errorf("fallback %v", out)
	}
	msg := callToolRPCError(t, srv, "muninn_link", args("supports"))
	for _, part := range []string{"relates_to", "supports", "0.8", "different weight"} {
		if !strings.Contains(msg, part) {
			t.Errorf("missing %q: %q", part, msg)
		}
	}
}

func TestRememberBoundsRelationshipWarnings(t *testing.T) {
	_, srv, _, cleanup := newDebtServer(t)
	defer cleanup()
	target := callTool(t, srv, "muninn_remember", `{"vault":"clay","content":"Stoneware"}`)["id"].(string)
	rels := make([]string, 1000)
	for i := range rels {
		rels[i] = fmt.Sprintf(`{"target_id":%q,"relation":"replaces_%d_%s"}`, target, i, strings.Repeat("x", 160))
	}
	row := callTool(t, srv, "muninn_remember", `{"vault":"clay","content":"Porcelain","relationships":[`+strings.Join(rels, ",")+`]}`)
	hint, _ := row["hint"].(string)
	if len(hint) > 1024 || strings.Count(hint, "replaces_") != 5 || !strings.Contains(hint, "+25 more") || !strings.Contains(hint, "970 relationship") {
		t.Fatalf("unexpected warning (%d bytes): %s", len(hint), hint)
	}
}

func TestRememberRefusesSameWeightForDifferentRelations(t *testing.T) {
	eng, srv, _, cleanup := newDebtServer(t)
	defer cleanup()
	target := callTool(t, srv, "muninn_remember", `{"vault":"clay","content":"Clay sample"}`)["id"].(string)
	conflict := fmt.Sprintf(`[{"target_id":%q,"relation":"supports"},{"target_id":%q,"relation":"depends_on"}]`, target, target)
	batch := callTool(t, srv, "muninn_remember_batch", fmt.Sprintf(`{"vault":"clay","memories":[{"content":"Tile sample","relationships":%s},{"content":"Slip sample"}]}`, conflict))
	rows := batch["results"].([]any)
	if rows[0].(map[string]any)["status"] != "error" || rows[1].(map[string]any)["status"] != "ok" {
		t.Errorf("expected only the conflicting item to fail: %v", batch)
	}
	msg := callToolRPCError(t, srv, "muninn_remember", fmt.Sprintf(`{"vault":"clay","content":"Mixing chart","relationships":%s}`, conflict))
	for _, part := range []string{"supports", "depends_on", "0.9"} {
		if !strings.Contains(msg, part) {
			t.Errorf("refusal %q must name %q", msg, part)
		}
	}
	fixed := strings.Replace(conflict, `"depends_on"`, `"depends_on","weight":0.4`, 1)
	saved := callTool(t, srv, "muninn_remember", fmt.Sprintf(`{"vault":"clay","content":"Mixing chart","relationships":%s}`, fixed))
	edges, err := eng.GetAssociations(t.Context(), "clay", saved["id"].(string), 10)
	if err != nil || len(edges) != 2 || edges[0].RelType != storage.RelSupports || edges[1].RelType != storage.RelDependsOn {
		t.Fatalf("writing corrected weights: edges=%v err=%v", edges, err)
	}
}
