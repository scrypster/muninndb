package mcp

import (
	"slices"
	"strings"
	"testing"

	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func TestRecallOverMCP_ExplicitZeroThreshold(t *testing.T) {
	eng, adapter, cleanup := newRealEngineAdapter(t)
	defer cleanup()
	srv := newTestServerWith(adapter)
	empty := callTool(t, srv, "muninn_recall", `{"vault":"empty","query":"harbor navigation","read_only":true,"threshold":0}`)
	if hint, _ := empty["hint"].(string); hint == "" || strings.Contains(hint, "lower") {
		t.Errorf("empty recall at zero should not suggest lowering the threshold: %q", hint)
	}

	write := func(content string, confidence float32) string {
		t.Helper()
		resp, err := eng.Write(t.Context(), &mbp.WriteRequest{
			Vault: "default", Concept: content, Content: content, Confidence: confidence,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp.ID
	}
	strong := write("harbor navigation charts", 1)
	faint := write("harbor navigation lights", 0.08)
	unrelated := write("pine forest", 1)
	eng.WaitWriteTimeIdle()

	for _, tc := range []struct {
		args string
		want []string
	}{
		{`"mode":"recent"`, []string{strong}},
		{`"mode":"recent","threshold":0.01`, []string{strong, faint}},
		{`"mode":"recent","threshold":0.0`, []string{strong, faint, unrelated}},
		{`"mode":"semantic","threshold":0`, []string{strong, faint, unrelated}},
		{`"mode":"semantic"`, nil},
		{`"mode":"recent","threshold":-1`, []string{strong}},
	} {
		args := `{"query":"harbor navigation","read_only":true,` + tc.args + `}`
		response := callTool(t, srv, "muninn_recall", args)
		got := memoryIDs(t, response)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.args, got, tc.want)
			continue
		}
		if i := slices.Index(got, unrelated); i >= 0 {
			row := response["memories"].([]any)[i].(map[string]any)
			if row["score"] != float64(0) {
				t.Errorf("%s: score = %v, want 0", tc.args, row["score"])
			}
		}
	}
}
