package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestResolveRESTLinkRelation_TwoDifferentUnknownNamesConflict(t *testing.T) {
	if _, _, _, err := ResolveRESTLinkRelation("custom_alpha", "custom_beta"); err == nil {
		t.Fatal("expected conflict error for two different unknown relation names")
	} else {
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != CodeInvalidArgument {
			t.Fatalf("expected CodeInvalidArgument, got %v", err)
		}
	}

	relType, known, _, err := ResolveRESTLinkRelation("custom_alpha", "CUSTOM_ALPHA")
	if err != nil {
		t.Fatalf("matching unknown relation names should succeed, got: %v", err)
	}
	if known || relType != uint16(storage.RelRelatesTo) {
		t.Fatalf("expected unknown fallback (relType=%d, known=false), got (%d, %v)", storage.RelRelatesTo, relType, known)
	}

	if _, err := ResolveInlineRelationStrings("custom_a", "custom_b"); err == nil {
		t.Fatal("expected conflict error from ResolveInlineRelationStrings for differing unknown names")
	} else {
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != CodeInvalidArgument {
			t.Fatalf("expected CodeInvalidArgument, got %v", err)
		}
	}

	if _, _, _, err := ResolveRESTLinkRelation("custom_a", float64(0)); err == nil {
		t.Fatal("expected conflict when unknown relation string paired with numeric rel_type 0")
	}
}

func TestEncodePage_RejectsImpossibleBudget(t *testing.T) {
	type env struct {
		Header string   `json:"header"`
		Items  []string `json:"items"`
	}
	_, err := EncodePage(PageSpec[string, env]{
		Items:    []string{"hello"},
		MaxBytes: 10,
		BuildEnvelope: func(items []string, _ string, _ bool) env {
			return env{Header: "this-header-alone-exceeds-ten-bytes", Items: items}
		},
		MeasureWire: func(e env) (int, error) {
			b, err := json.Marshal(e)
			return len(b), err
		},
	})
	if err == nil {
		t.Fatal("expected EncodePage to fail when empty envelope exceeds MaxBytes")
	}
	if !errors.Is(err, ErrBudgetTooSmall) {
		t.Fatalf("expected ErrBudgetTooSmall, got %v", err)
	}
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument error, got %v", err)
	}
	mcpCode, mcpMsg := ToMCP(err)
	if mcpCode != MCPCodeInvalidParams {
		t.Fatalf("ToMCP(ErrBudgetTooSmall) = %d (%q), want %d (-32602, never -32700)", mcpCode, mcpMsg, MCPCodeInvalidParams)
	}
	if !strings.Contains(mcpMsg, "increase max_bytes to at least") {
		t.Fatalf("expected actionable minimum byte guidance in %q", mcpMsg)
	}
	restMap := ToREST(err)
	if restMap.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("ToREST(ErrBudgetTooSmall) status = %d, want 400", restMap.HTTPStatus)
	}
}

func TestRelationAliases_UniformLowercaseCanonicalization(t *testing.T) {
	a, err := ResolveRelationAlias(map[string]any{"relation": "SUPERSEDES", "rel_type": "supersedes"})
	if err != nil {
		t.Fatalf("ResolveRelationAlias(SUPERSEDES, supersedes): %v", err)
	}
	b, err := ResolveRelationAlias(map[string]any{"relation": "supersedes", "rel_type": "SUPERSEDES"})
	if err != nil {
		t.Fatalf("ResolveRelationAlias(supersedes, SUPERSEDES): %v", err)
	}
	if a.Value != "supersedes" || b.Value != "supersedes" {
		t.Fatalf("expected canonical lowercase supersedes for both orders, got a=%q b=%q", a.Value, b.Value)
	}

	ia, err := ResolveInlineRelationStrings("SUPERSEDES", "supersedes")
	if err != nil {
		t.Fatalf("ResolveInlineRelationStrings(SUPERSEDES, supersedes): %v", err)
	}
	ib, err := ResolveInlineRelationStrings("supersedes", "SUPERSEDES")
	if err != nil {
		t.Fatalf("ResolveInlineRelationStrings(supersedes, SUPERSEDES): %v", err)
	}
	if ia.Value != "supersedes" || ib.Value != "supersedes" {
		t.Fatalf("inline canonicalization mismatch: ia=%q ib=%q", ia.Value, ib.Value)
	}

	ra, ka, _, err := ResolveRESTLinkRelation("SUPERSEDES", "supersedes")
	if err != nil {
		t.Fatalf("ResolveRESTLinkRelation(SUPERSEDES, supersedes): %v", err)
	}
	rb, kb, _, err := ResolveRESTLinkRelation("supersedes", "SUPERSEDES")
	if err != nil {
		t.Fatalf("ResolveRESTLinkRelation(supersedes, SUPERSEDES): %v", err)
	}
	if !ka || !kb || ra != uint16(storage.RelSupersedes) || rb != uint16(storage.RelSupersedes) {
		t.Fatalf("REST link canonicalization mismatch: (%d,%v) vs (%d,%v), want (%d,true)", ra, ka, rb, kb, storage.RelSupersedes)
	}

	rels, err := ResolveRelationsAlias(map[string]any{"relations": []any{"SUPPORTS", "SUPERSEDES"}, "rel_types": []any{"supersedes", "supports"}})
	if err != nil {
		t.Fatalf("ResolveRelationsAlias mixed case: %v", err)
	}
	if !slices.Equal(rels.Values, []string{"supports", "supersedes"}) {
		t.Fatalf("ResolveRelationsAlias values = %v, want [supports supersedes]", rels.Values)
	}
}

func TestResolveEntityPredicateAlias_PreservesCaseExactPredicatesAndDetectsConflict(t *testing.T) {
	upper, err := ResolveEntityPredicateAlias(map[string]any{"relation": " Owns "})
	if err != nil || !upper.Found || upper.Value != "Owns" {
		t.Fatalf("ResolveEntityPredicateAlias(Owns) = (%+v, %v), want Value=Owns", upper, err)
	}
	lower, err := ResolveEntityPredicateAlias(map[string]any{"rel_type": "owns"})
	if err != nil || !lower.Found || lower.Value != "owns" || len(lower.Notes) == 0 {
		t.Fatalf("ResolveEntityPredicateAlias(rel_type=owns) = (%+v, %v), want Value=owns with note", lower, err)
	}
	same, err := ResolveEntityPredicateAlias(map[string]any{"relation": "Owns", "rel_type": "Owns"})
	if err != nil || !same.Found || same.Value != "Owns" || len(same.Notes) == 0 {
		t.Fatalf("ResolveEntityPredicateAlias(matching) = (%+v, %v), want Value=Owns with note", same, err)
	}
	if _, err := ResolveEntityPredicateAlias(map[string]any{"relation": "Owns", "rel_type": "owns"}); err == nil {
		t.Fatal("expected conflict error when relation and rel_type differ only by case for free-form entity predicates")
	} else {
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != CodeInvalidArgument {
			t.Fatalf("expected CodeInvalidArgument, got %v", err)
		}
	}
}
