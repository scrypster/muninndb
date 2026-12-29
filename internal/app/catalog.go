package app

import (
	"fmt"
	"slices"
	"sort"

	"github.com/scrypster/muninndb/internal/auth"
)

type OpClass string

const (
	ClassControl OpClass = "control"
	ClassRead    OpClass = "read"
	ClassAppend  OpClass = "append"
	ClassMutate  OpClass = "mutate"
	ClassAdmin   OpClass = "admin"
)

type ScopeRule string

const (
	ScopeNone  ScopeRule = "none"
	ScopeVault ScopeRule = "vault"
	ScopeAdmin ScopeRule = "admin"
)

type AliasRule struct {
	Canonical string
	Legacy    []string
}

type OpSpec struct {
	Name           string
	MCPTool        string
	Class          OpClass
	Scope          ScopeRule
	FullOnly       bool
	LeaderRequired bool
	Aliases        []AliasRule
}

type OpCatalog struct {
	byName map[string]OpSpec
	byMCP  map[string]OpSpec
	order  []OpSpec
}

var defaultCatalog = newDefaultCatalog()

func DefaultCatalog() *OpCatalog {
	return defaultCatalog
}

func newDefaultCatalog() *OpCatalog {
	specs := []OpSpec{
		{Name: "health", Class: ClassControl, Scope: ScopeNone},
		{Name: "ready", Class: ClassControl, Scope: ScopeNone},
		{Name: "hello", Class: ClassControl, Scope: ScopeVault},
		{Name: "subscribe", Class: ClassRead, Scope: ScopeVault},
		{Name: "unsubscribe", Class: ClassRead, Scope: ScopeVault},
		{Name: "vault_space_status", Class: ClassAdmin, Scope: ScopeAdmin},
		{Name: "vault_space_rollback", Class: ClassAdmin, Scope: ScopeAdmin, LeaderRequired: true},
		{Name: "change_admin_password", Class: ClassAdmin, Scope: ScopeAdmin, LeaderRequired: true},

		{Name: "contradictions", MCPTool: "muninn_contradictions", Class: ClassRead, Scope: ScopeVault},
		{Name: "entities", MCPTool: "muninn_entities", Class: ClassRead, Scope: ScopeVault},
		{Name: "entity", MCPTool: "muninn_entity", Class: ClassRead, Scope: ScopeVault},
		{Name: "entity_clusters", MCPTool: "muninn_entity_clusters", Class: ClassRead, Scope: ScopeVault},
		{Name: "entity_timeline", MCPTool: "muninn_entity_timeline", Class: ClassRead, Scope: ScopeVault},
		{Name: "explain", MCPTool: "muninn_explain", Class: ClassRead, Scope: ScopeVault},
		{Name: "export_graph", MCPTool: "muninn_export_graph", Class: ClassRead, Scope: ScopeVault},
		{Name: "find_by_entity", MCPTool: "muninn_find_by_entity", Class: ClassRead, Scope: ScopeVault},
		{Name: "get_enrichment_candidates", MCPTool: "muninn_get_enrichment_candidates", Class: ClassRead, Scope: ScopeVault},
		{Name: "guide", MCPTool: "muninn_guide", Class: ClassRead, Scope: ScopeVault},
		{Name: "list_deleted", MCPTool: "muninn_list_deleted", Class: ClassRead, Scope: ScopeVault},
		{Name: "provenance", MCPTool: "muninn_provenance", Class: ClassRead, Scope: ScopeVault},
		{Name: "read", MCPTool: "muninn_read", Class: ClassRead, Scope: ScopeVault},
		{Name: "recall", MCPTool: "muninn_recall", Class: ClassRead, Scope: ScopeVault},
		{Name: "recall_tree", MCPTool: "muninn_recall_tree", Class: ClassRead, Scope: ScopeVault},
		{Name: "session", MCPTool: "muninn_session", Class: ClassRead, Scope: ScopeVault},
		{Name: "similar_entities", MCPTool: "muninn_similar_entities", Class: ClassRead, Scope: ScopeVault},
		{Name: "status", MCPTool: "muninn_status", Class: ClassRead, Scope: ScopeVault},
		{
			Name:    "traverse",
			MCPTool: "muninn_traverse",
			Class:   ClassRead,
			Scope:   ScopeVault,
			Aliases: []AliasRule{{Canonical: "relations", Legacy: []string{"rel_types", "relation", "rel_type"}}},
		},
		{Name: "where_left_off", MCPTool: "muninn_where_left_off", Class: ClassRead, Scope: ScopeVault},

		{Name: "add_child", MCPTool: "muninn_add_child", Class: ClassAppend, Scope: ScopeVault, LeaderRequired: true},
		{Name: "feedback", MCPTool: "muninn_feedback", Class: ClassAppend, Scope: ScopeVault, LeaderRequired: true},
		{
			Name:           "remember",
			MCPTool:        "muninn_remember",
			Class:          ClassAppend,
			Scope:          ScopeVault,
			LeaderRequired: true,
			Aliases:        []AliasRule{{Canonical: "relation", Legacy: []string{"rel_type"}}},
		},
		{
			Name:           "remember_batch",
			MCPTool:        "muninn_remember_batch",
			Class:          ClassAppend,
			Scope:          ScopeVault,
			LeaderRequired: true,
			Aliases:        []AliasRule{{Canonical: "relation", Legacy: []string{"rel_type"}}},
		},
		{Name: "remember_tree", MCPTool: "muninn_remember_tree", Class: ClassAppend, Scope: ScopeVault, LeaderRequired: true},

		{
			Name:           "apply_enrichment",
			MCPTool:        "muninn_apply_enrichment",
			Class:          ClassMutate,
			Scope:          ScopeVault,
			LeaderRequired: true,
			Aliases:        []AliasRule{{Canonical: "relation", Legacy: []string{"rel_type"}}},
		},
		{Name: "claim", MCPTool: "muninn_claim", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "compare_and_set", MCPTool: "muninn_compare_and_set", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "consolidate", MCPTool: "muninn_consolidate", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "create_workflow_vault", MCPTool: "muninn_create_workflow_vault", Class: ClassMutate, Scope: ScopeAdmin, LeaderRequired: true},
		{Name: "decide", MCPTool: "muninn_decide", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "entity_state", MCPTool: "muninn_entity_state", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "entity_state_batch", MCPTool: "muninn_entity_state_batch", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{
			Name:           "evolve",
			MCPTool:        "muninn_evolve",
			Class:          ClassMutate,
			Scope:          ScopeVault,
			LeaderRequired: true,
			Aliases:        []AliasRule{{Canonical: "new_content", Legacy: []string{"content"}}},
		},
		{Name: "forget", MCPTool: "muninn_forget", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "intend", MCPTool: "muninn_intend", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{
			Name:           "link",
			MCPTool:        "muninn_link",
			Class:          ClassMutate,
			Scope:          ScopeVault,
			LeaderRequired: true,
			Aliases:        []AliasRule{{Canonical: "relation", Legacy: []string{"rel_type"}}},
		},
		{Name: "merge_entity", MCPTool: "muninn_merge_entity", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "release", MCPTool: "muninn_release", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "replay_enrichment", MCPTool: "muninn_replay_enrichment", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "resolve_fork", MCPTool: "muninn_resolve_fork", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true, FullOnly: true},
		{Name: "restore", MCPTool: "muninn_restore", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "retry_enrich", MCPTool: "muninn_retry_enrich", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "state", MCPTool: "muninn_state", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "trust", MCPTool: "muninn_trust", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
		{Name: "update_tags", MCPTool: "muninn_update_tags", Class: ClassMutate, Scope: ScopeVault, LeaderRequired: true},
	}

	c := &OpCatalog{
		byName: make(map[string]OpSpec, len(specs)),
		byMCP:  make(map[string]OpSpec, len(specs)),
		order:  make([]OpSpec, len(specs)),
	}
	copy(c.order, specs)
	for _, spec := range specs {
		c.byName[spec.Name] = spec
		if spec.MCPTool != "" {
			c.byMCP[spec.MCPTool] = spec
		}
	}
	return c
}

func (c *OpCatalog) All() []OpSpec {
	return slices.Clone(c.order)
}

func (c *OpCatalog) Lookup(name string) (OpSpec, bool) {
	spec, ok := c.byName[name]
	return spec, ok
}

func (c *OpCatalog) LookupMCP(tool string) (OpSpec, bool) {
	spec, ok := c.byMCP[tool]
	return spec, ok
}

func (c *OpCatalog) MCPTools() []string {
	out := make([]string, 0, len(c.byMCP))
	for name := range c.byMCP {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (c *OpCatalog) Authorize(spec OpSpec, mode string, isAdmin bool) error {
	if spec.Class == ClassControl {
		return nil
	}
	if spec.Class == ClassAdmin {
		if !isAdmin {
			return NewError(CodePermissionDenied, fmt.Sprintf("forbidden: %s requires admin session", spec.Name))
		}
		return nil
	}
	if spec.FullOnly && mode != auth.ModeFull {
		return NewError(CodePermissionDenied, "forbidden: "+spec.Name+" requires full mode")
	}
	switch mode {
	case auth.ModeFull:
		return nil
	case auth.ModeObserve:
		if spec.Class != ClassRead {
			return NewError(CodePermissionDenied, "forbidden: observe-mode key cannot call this operation")
		}
		return nil
	case auth.ModeWrite:
		if spec.Class != ClassAppend && spec.Class != ClassMutate {
			return NewError(CodePermissionDenied, "forbidden: write-mode key cannot call this operation")
		}
		return nil
	case auth.ModeAppend:
		if spec.Class != ClassRead && spec.Class != ClassAppend {
			return NewError(CodePermissionDenied, "forbidden: append-mode key cannot call this operation")
		}
		return nil
	default:
		return NewError(CodePermissionDenied, "forbidden: unrecognized key mode")
	}
}
