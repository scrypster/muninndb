package mcp

import (
	"fmt"
	"strings"

	"github.com/scrypster/muninndb/internal/storage"

	"github.com/scrypster/muninndb/internal/storage/erf"
)

// entitiesArrayDescription and entityItemsSchema define THE MIDDLE GEAR between
// a bare muninn_remember(content) — ~20 tokens, no concept, no entities, and
// invisible to every entity-based tool — and a fully-declared write, which costs
// roughly 8x the content in JSON. Measured on a 4,216-engram corpus, only 4.81%
// of writes carried any declaration and 29.9% carried an entity, because under
// time pressure the cheap path is the path taken.
//
// Two cheaper gears, in ascending order of cheapness:
//
//   - a BARE STRING name: ["PostgreSQL","Auth Service"]. The server resolves the
//     type from the vault's own entity table (see entityTypeResolver). ~15 extra
//     tokens for a whole entity set.
//   - [[markup]] in the content itself: ~2 tokens per entity, no JSON at all.
//
// The object form is unchanged and still wins wherever it is supplied: a
// declared type is never substituted (principle #1). `type` is deliberately NOT
// required — requiring it is the same class of client-side hard rejection the
// type enum was, where a caller who could not classify an entity dropped the
// whole entity, and that cost ~64pp of measured entity coverage.
const entitiesArrayDescription = "Entities mentioned in this memory. Providing these skips background entity extraction. " +
	"CHEAPEST FORM: a bare string name — [\"PostgreSQL\", \"Auth Service\"] — the server resolves each type from entities it already knows " +
	"(an unfamiliar name is stored as type \"other\", and the response says so). Full form: [{\"name\":\"PostgreSQL\",\"type\":\"database\"}]. " +
	"Both forms may be mixed in one array. Always include entities you can name, even untyped — entity coverage is what makes a memory findable."

func entityItemsSchema() map[string]any {
	return map[string]any{
		// A union type, not oneOf: the properties below stay visible to clients
		// that render schemas, while a bare string still validates.
		"type":        []string{"object", "string"},
		"description": "Either a bare entity NAME (\"PostgreSQL\") or an object {\"name\":..., \"type\":...}.",
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "description": "Entity name (e.g. 'PostgreSQL', 'Auth Service')."},
			"type": map[string]any{"type": "string", "description": entityTypeDescription},
		},
		"required": []string{"name"},
	}
}

// entityTypeDescription advertises the 14 recognised entity types (the single
// source of truth is validEntityTypes in handlers.go) as GUIDANCE rather than as
// a machine-enforced JSON-Schema `enum`. See tools_entity_enum_test.go for why.
const entityTypeDescription = "Entity type — OPTIONAL. Omit it and the server resolves the type from entities this vault already knows. " +
	"Recognised types: person, organization, location, " +
	"concept, technology, project, tool, database, service, framework, language, product, event, other. " +
	"Any other value is accepted and stored as 'other' — always include the entity even if you are unsure of its type."

// contentMarkupTip documents the cheapest entity-declaration gear there is: the
// caller brackets names inline and the server tokenizes them out. It is a string
// scan, never a model, and it only ever reads names the caller bracketed — it
// does not infer entities from prose (#713).
const contentMarkupTip = " TIP: wrap entity names in [[double brackets]] — \"Migrated [[Auth Service]] to [[PostgreSQL]] 16\" — " +
	"and they are registered as entities at ~2 tokens each. The brackets are removed from the stored text."

// inlineRelationshipsDescription documents the `relationships` parameter of
// muninn_remember. The supersedes sentences are load-bearing (COG-38): on a
// write that creates a memory, an inline supersedes is the same declaration as
// muninn_link(relation="supersedes") and has the same effect, including a write
// that is REFUSED where it cannot be honoured — a caller must be able to learn
// that from the schema, not from its first refusal. Kept short: every session
// pays for it.
const inlineRelationshipsDescription = "Relationships to existing memories. Creates associations at write time. " +
	"A `supersedes` relationship on a new memory does exactly what muninn_link(relation=\"supersedes\") does: it retires the target from present-tense recall, atomically with this write. " +
	"If the target is missing, forgotten, or already has a successor, the write is REFUSED and nothing is stored (the error names the target's current version only if visible). Append-mode keys are refused. " +
	"It is not applied when the write returns `duplicate_content` or uses upsert_mode — link those explicitly."

// inlineSupersedesBatchNote is the same rule for one item of
// muninn_remember_batch, where a refusal is per item.
const inlineSupersedesBatchNote = "A `supersedes` relationship on a new memory retires its target as muninn_link(relation=\"supersedes\") does; " +
	"an item whose target is missing, forgotten, or already superseded fails alone (the error names the current version only if visible) and the rest of the batch is stored."

var relationshipChoices = strings.Join(storage.RelationNames(), ", ")

const maxInlineRelationships = 30
const relationWeightRule = "Different relations from the same source to the same target need different weights."

func inlineRelationshipSchema(description string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": fmt.Sprintf("%s Only the first %d entries are processed.", description, maxInlineRelationships),
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"target_id": map[string]any{"type": "string", "description": "ID of the target memory (ULID)."},
				"relation":  map[string]any{"type": "string", "description": "Choose one of " + relationshipChoices + ". Unknown names default to relates_to."},
				"weight":    map[string]any{"type": "number", "description": "Association weight 0.0-1.0 (default 0.9). " + relationWeightRule},
			},
			"required": []string{"target_id", "relation"},
		},
	}
}

func allToolDefinitions() []ToolDefinition {
	contentDescription := fmt.Sprintf("The information to remember, up to %d UTF-8 bytes.", erf.MaxContentBytes) + contentMarkupTip
	conceptDescription := fmt.Sprintf("Short label for this memory, up to %d UTF-8 bytes.", erf.MaxConceptBytes)
	vaultProp := map[string]any{
		"type":        "string",
		"description": "Vault name to scope the operation (default: 'default'). Optional when authenticating via a vault-pinned mk_ key.",
	}
	// The 14 recognised entity types are advertised (in entityTypeDescription,
	// above) as GUIDANCE rather than as a machine-enforced JSON-Schema `enum`.
	//
	// The enum was strictly worse than useless. Server-side it was dead weight —
	// normalizeEntityType coerces any unrecognised value to "other" on every
	// user-facing write path, so it never changed what was stored. Client-side it
	// was a hard rejection: a writer whose entity did not map cleanly onto one of
	// the 14 buckets (or whose client validates before sending) dropped the
	// entity, and `required:["name","type"]` meant dropping the type dropped the
	// whole entity.
	//
	// A difference-in-differences control on a real 4,216-engram corpus
	// (aggregate counts only) attributed an entity-coverage collapse to exactly
	// this line: muninn_remember_batch never received the enum and held 87.9% ->
	// 90.2% coverage across the change, while single-write coverage fell 76.2% ->
	// 12.8% (DiD +65.7pp largest vault, +52.3pp overall). "The enrichment worker
	// died" is refuted by the same data — summarization and classification ran at
	// 92-100% throughout while entity coverage sat at 0-25%.
	//
	// Entity coverage caps every graph-shaped capability in the product, so an
	// entity the caller cannot confidently classify is worth strictly more than
	// no entity at all. Guidance, not a gate. Keep in sync with validEntityTypes.
	// entityTypeNames is the enforced vocabulary for the CORRECTION paths
	// (muninn_entity_state / _batch), where the caller is deliberately choosing a
	// type for an entity that already exists. There is no capture to suppress
	// there, so an enum is appropriate — unlike the WRITE paths above, where it
	// cost measured entity coverage. Keep in sync with validEntityTypes.
	entityTypeNames := []string{
		"person", "organization", "location", "concept", "technology",
		"project", "tool", "database", "service", "framework",
		"language", "product", "event", "other",
	}
	return []ToolDefinition{
		{
			Name:        "muninn_remember",
			Description: "Store a new piece of information (engram) in long-term memory. IMPORTANT: Keep each memory atomic — one concept, decision, or fact per memory. If a conversation covers multiple topics, use muninn_remember_batch to store them as separate memories. Atomic memories produce sharper recall, better associations, and more accurate contradiction detection. TIP: Provide ‘entities’ and ‘entity_relationships’ whenever you can identify them — this builds the knowledge graph immediately without requiring background enrichment. NOTE: If the exact same content already exists in the vault, the existing memory ID is returned instead of creating a duplicate. CAUTION: If this call is RE-ASSERTING or UPDATING a fact you already stored (a re-run score, a refreshed status), use muninn_evolve(id, ...) on the prior engram instead — calling muninn_remember repeatedly for the same evolving fact leaves every stale copy fully active and crowds recall with near-duplicates.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":       vaultProp,
					"content":     map[string]any{"type": "string", "description": contentDescription},
					"concept":     map[string]any{"type": "string", "description": conceptDescription},
					"tags":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional topic tags."},
					"confidence":  map[string]any{"type": "number", "description": "Confidence in (0,1] (default 1.0). A value above 1 is stored as 1; 0 or less means not supplied, so a write cannot store 0."},
					"importance":  map[string]any{"type": "number", "description": "Importance 0.0-1.0 — how much this memory matters (priority axis, orthogonal to confidence/truth). Memories with effective importance >= 0.7 are protected from capacity (max_engrams) pruning; importance does not affect decay or recall ranking. Omit to use a default derived from the memory type (decisions/goals/constraints rank higher than observations/events)."},
					"created_at":  map[string]any{"type": "string", "description": "ISO 8601 timestamp for when this memory was created (transaction time). Defaults to now."},
					"valid_from":  map[string]any{"type": "string", "description": "ISO 8601 timestamp for when this fact BECAME TRUE (application time — distinct from created_at, which records when it was stored). Defaults to created_at. Use for historical facts, e.g. storing today that the office moved last January."},
					"valid_until": map[string]any{"type": "string", "description": "ISO 8601 timestamp for when this fact STOPPED being true (exclusive — the window is [valid_from, valid_until)). Omit for facts that are still true. Facts with valid_until in the past are excluded from default recall; retrieve them with as_of or include_invalid."},
					"type":        map[string]any{"type": "string", "description": "Memory type — either a built-in name (fact, decision, observation, preference, issue, task, procedure, event, goal, constraint, identity, reference) or a free-form label (e.g. 'architectural_decision', 'coding_pattern'). Built-in names set the enum; free-form labels are stored as type_label with enum defaulting to 'fact'."},
					"type_label":  map[string]any{"type": "string", "description": "Explicit free-form type label (e.g. 'architectural_decision'). Overrides the label inferred from 'type'."},
					"trust":       map[string]any{"type": "string", "enum": []string{"verified", "inferred", "external", "untrusted"}, "description": "Provenance trust level. Default 'inferred' (all AI-generated content). 'verified' = human-confirmed/admin-certified and requires a write or full credential (rejected for observe credentials). 'external' = imported from another system; 'untrusted' = flagged unreliable."},
					"summary":     map[string]any{"type": "string", "description": "One-line summary of what this memory captures. Providing this skips background summarization."},
					"entities": map[string]any{
						"type":        "array",
						"description": entitiesArrayDescription,
						"items":       entityItemsSchema(),
					},
					"relationships": inlineRelationshipSchema(inlineRelationshipsDescription),
					"entity_relationships": map[string]any{
						"type":        "array",
						"description": "Typed semantic relationships between named entities in this memory. Populates the entity knowledge graph directly — no LLM enrichment required. Example: [{\"from_entity\":\"PostgreSQL\",\"to_entity\":\"Redis\",\"rel_type\":\"caches_with\",\"weight\":0.9}]. Common rel_types: uses, depends_on, caches_with, manages, owns, contradicts, supports, extends, implements, belongs_to.",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"from_entity": map[string]any{"type": "string", "description": "Source entity name (must match an entity in 'entities' or already known to the vault)."},
								"to_entity":   map[string]any{"type": "string", "description": "Target entity name."},
								"rel_type":    map[string]any{"type": "string", "description": "Relationship type (e.g. uses, depends_on, caches_with, manages, contradicts)."},
								"weight":      map[string]any{"type": "number", "description": "Confidence 0.0-1.0 (default 0.9)."},
							},
							"required": []string{"from_entity", "to_entity", "rel_type"},
						},
					},
					"op_id": map[string]any{
						"type":        "string",
						"description": "Optional idempotency key. If set and a receipt exists for this key, the cached engram ID is returned without re-creating.",
					},
					"upsert_mode": map[string]any{
						"type":        "boolean",
						"description": "Optional. With op_id set, keep one stable memory per key across repeated writes: created on first use, and on later writes with the SAME op_id either left alone (identical content) or EVOLVED (changed content — a new version supersedes the old one, which stays retrievable as history). Requires op_id. Differs from a plain op_id retry, which always returns the original unchanged even if the content differs. NOTE on the evolve step: content always comes from this call, and tags, memory type and type label are always inherited from the previous version (use muninn_update_tags to retag). Concept, importance and trust are inherited too UNLESS you supply them on this call, in which case your value is honored — the same on the evolve step as on the first write (trust=verified, supplied or inherited, requires a write or full credential). Confidence is NOT inherited: supply a confidence in (0,1] on this call and it is applied, otherwise the new version is stored at 1.0. These values apply only when the content CHANGES: an identical-content call is a no-op and applies none of them (an invalid or unauthorised trust is still rejected).",
					},
					"embedding": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "number"},
						"description": "Optional pre-computed embedding vector (array of floats). When provided, the server skips its own embedding step and uses this vector directly. The dimension must match the vault's existing embedding dimension, or the call will be rejected. Omit to let the server embed via its configured provider.",
					},
				},
				"required": []string{"content"},
			},
		},
		{
			Name: "muninn_remember_batch",
			Description: "Store multiple memories at once. More efficient than calling muninn_remember repeatedly. Maximum 50 per batch. Best practice: break complex topics into individual atomic memories — one concept, decision, or fact each. This produces sharper embeddings, better associations, and more accurate retrieval. " +
				"An item whose content exactly matches an existing memory is not stored again: its result carries `duplicate_of` (the existing id, also returned as `id`) and hint `duplicate_content`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"memories": map[string]any{
						"type":        "array",
						"description": "Array of memories to store (max 50).",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"content":     map[string]any{"type": "string", "description": contentDescription},
								"concept":     map[string]any{"type": "string", "description": conceptDescription},
								"tags":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional topic tags."},
								"confidence":  map[string]any{"type": "number", "description": "Confidence in (0,1] (default 1.0). A value above 1 is stored as 1; 0 or less means not supplied, so a write cannot store 0."},
								"importance":  map[string]any{"type": "number", "description": "Importance 0.0-1.0 (priority axis; >= 0.7 is protected from capacity pruning; does not affect decay or ranking). Omit for a type-derived default."},
								"created_at":  map[string]any{"type": "string", "description": "ISO 8601 timestamp (transaction time). Defaults to now."},
								"valid_from":  map[string]any{"type": "string", "description": "ISO 8601 timestamp for when this fact became true (application time). Defaults to created_at."},
								"valid_until": map[string]any{"type": "string", "description": "ISO 8601 timestamp for when this fact stopped being true (exclusive). Omit for facts still true."},
								"type":        map[string]any{"type": "string", "description": "Memory type — built-in name or free-form label."},
								"type_label":  map[string]any{"type": "string", "description": "Explicit free-form type label."},
								"trust":       map[string]any{"type": "string", "enum": []string{"verified", "inferred", "external", "untrusted"}, "description": "Provenance trust level. Default 'inferred'. 'verified' requires a write or full credential."},
								"summary":     map[string]any{"type": "string", "description": "One-line summary. Skips background summarization."},
								"entities": map[string]any{
									"type":        "array",
									"items":       entityItemsSchema(),
									"description": entitiesArrayDescription + " These populate the knowledge graph that association, traversal, and cross-memory features depend on.",
								},
								"relationships": inlineRelationshipSchema("Relationships to existing memories. " + inlineSupersedesBatchNote),
								"entity_relationships": map[string]any{
									"type": "array",
									"items": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"from_entity": map[string]any{"type": "string"},
											"to_entity":   map[string]any{"type": "string"},
											"rel_type":    map[string]any{"type": "string"},
											"weight":      map[string]any{"type": "number"},
										},
										"required": []string{"from_entity", "to_entity", "rel_type"},
									},
									"description": "Typed entity-to-entity relationships for this memory.",
								},
								"embedding": map[string]any{
									"type":        "array",
									"items":       map[string]any{"type": "number"},
									"description": "Optional pre-computed embedding vector for this memory. Must match the vault's embedding dimension.",
								},
							},
							"required": []string{"content"},
						},
					},
				},
				"required": []string{"memories"},
			},
		},
		{
			Name:        "muninn_recall",
			Description: "Search long-term memory. Simplest call: {\"query\": \"what we decided about caching\"} (or `context`: an array of phrases). Returns the best-matching memories. Judge each result by its `relevance_band`, NOT by `confidence`, which is belief that the stored fact is TRUE, not a measure of how well it matched. " + recallBandSentence + " Confidence affects ranking before the result limit. Even in semantic mode, a close match with low confidence can fall below the threshold or outside the limit. On default ACT-R scoring, `score` is content match x confidence, equal to `absolute_score` except where a declared contradiction (0.9x) or declared supersession moved it. `entity_boost`, `hebbian_boost` and `transition_boost` are evidence that a memory is ASSOCIATED with the matches or with recently recalled memories — not match strength; on default-scoring vaults they only break exact ties (with a real embedder matched rows practically never tie, so they do not change the order of matched rows), and associated memories can appear with `score` 0. With `threshold: 0` even candidates without a content match or an association can appear. A response whose rows would all be `weak` matched nothing clear of the noise floor: on a calibrated vault recall WITHHOLDS them by default and answers `abstained: true, abstained_reason: \"weak_only\"` with `weak_available` = how many — pass `include_weak: true` to receive them as neighbours to verify, not answers. One moderate or strong row returns the whole set as usual. An optional `associated` array (at most 3, compact, not counted against limit) lists memories that did NOT match but are associated with a returned one — each says why; follow them with muninn_read if relevant; include_associated: false omits it.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":     vaultProp,
					"query":     map[string]any{"type": "string", "description": "What to search for, as one plain string. Give this OR context (if both, query is one more context phrase)."},
					"context":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Search context phrases (alternative to query; a bare string is also accepted)."},
					"threshold": map[string]any{"type": "number", "description": "Minimum score from 0 to 1. Set 0 to admit even zero scores and include weak results. Filters and limit still apply. Omit it for the mode preset or the scoring default (ACT-R 0.1, weighted_sum 0.5, rrf 0.001). ACT-R checks absolute content score. Weighted sum and rrf check final score. On rrf vaults a threshold above 0.01 can exclude every result."},
					"limit":     map[string]any{"type": "integer", "description": "Max results to return (default 10). The response can exceed it in exactly one case: a returned memory with an unresolved declared contradiction whose disputing partner did not make the cut brings that partner along — only the partner, at most one per returned memory, never chained, at most min(limit, 3) extra rows in total, reported as conflict.adjacency_overflow."},
					"profile": map[string]any{
						"type":        "string",
						"description": "Traversal profile for BFS graph traversal. Leave unset for automatic inference from your context phrases.\n• default       — balanced retrieval across all edge types; contradiction edges dampened (0.3×)\n• causal        — follow cause/effect/dependency chains (Causes, DependsOn, Blocks, PrecededBy, FollowedBy)\n• confirmatory  — find supporting evidence; contradiction edges excluded (Supports, Implements, Refines, References)\n• adversarial   — surface conflicts and contradictions (Contradicts, Supersedes, Blocks; Contradicts boosted 1.5×)\n• structural    — follow project/person/hierarchy edges (IsPartOf, BelongsToProject, CreatedByPerson)\n\nWhen to specify explicitly:\n  Use 'causal' when asking why something happened or what something depends on.\n  Use 'adversarial' when auditing for inconsistencies or contradictions.\n  Use 'confirmatory' when looking for supporting evidence for a claim.\n  Use 'structural' when navigating project or organizational structure.",
					},
					"mode": map[string]any{
						"type":        "string",
						"enum":        []string{"semantic", "recent", "balanced", "deep"},
						"description": "Recall mode preset.\n• semantic  — 80% semantic similarity and 20% full-text relevance, multiplied by confidence (threshold=0.3). On rrf vaults, rank fusion still applies.\n• recent    — ALIAS of balanced: engine-default scoring and threshold. Like every mode sent here it replaces (ignores) the vault's default recall mode. It declares session-orientation intent (attaches the unresolved-contradiction readout). It does NOT list recent memories or favour recency beyond the default ranking. For topic-free orientation use muninn_where_left_off (single-user) or tags_any with your per-user tag (shared).\n• balanced  — engine defaults (no override)\n• deep      — exhaustive graph traversal, 4 hops (threshold=0.1); being an explicit exhaustive request it implies include_weak\nPreset thresholds are ACT-R-calibrated and apply only under ACT-R/weighted-sum scoring; on an rrf-fusion vault the preset threshold abstains and the rrf mode-aware default (~0.001) applies, so modes are safe to use there. An explicit threshold always wins.",
					},
					"since": map[string]any{
						"type":        "string",
						"description": "ISO 8601 timestamp (e.g. 2026-01-15T00:00:00Z). Only return memories CREATED after this time (transaction axis — when they were stored). For 'what was true at T', use as_of instead.",
					},
					"before": map[string]any{
						"type":        "string",
						"description": "ISO 8601 timestamp (e.g. 2026-01-20T00:00:00Z). Only return memories CREATED before this time (transaction axis).",
					},
					"as_of": map[string]any{
						"type":        "string",
						"description": "ISO 8601 timestamp. Time-travel on the VALIDITY axis: only return facts whose validity window [valid_from, valid_until) covers this moment — 'what was true at T', regardless of when it was stored. Default (omitted): 'what is true now' — facts whose valid_until has passed are excluded.",
					},
					"include_invalid": map[string]any{
						"type":        "boolean",
						"description": "When true, disables the validity gate: expired facts (valid_until <= now) are returned too, annotated with expired=true and their valid_until. Use to show history. Default false.",
					},
					"tags_all": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Only return memories carrying ALL of these tags (exact match, AND).",
					},
					"tags_any": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Only return memories carrying AT LEAST ONE of these tags (exact match, OR).",
					},
					"tag_filter": map[string]any{
						"type":        "object",
						"description": "Filter by a key:value tag convention via lexical comparison of the value after a prefix. Example: {\"prefix\":\"due:\",\"lte\":\"2026-06-17\"} matches memories tagged due:<date> where date <= 2026-06-17 (ISO dates sort lexically). A memory matches if any of its tags with that prefix satisfies the bound.",
						"properties": map[string]any{
							"prefix": map[string]any{"type": "string", "description": "Tag key prefix to match, e.g. \"due:\" or \"status:\"."},
							"lte":    map[string]any{"type": "string", "description": "Value (after prefix) must be <= this."},
							"gte":    map[string]any{"type": "string", "description": "Value must be >= this."},
							"lt":     map[string]any{"type": "string", "description": "Value must be < this."},
							"gt":     map[string]any{"type": "string", "description": "Value must be > this."},
							"eq":     map[string]any{"type": "string", "description": "Value must equal this."},
						},
						"required": []string{"prefix"},
					},
					"embedding": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "number"},
						"description": "Optional pre-computed query embedding vector (array of floats). When provided, the server uses this vector for semantic search instead of computing one from 'context'. The dimension must match the vault's existing embedding dimension, or the call will be rejected.",
					},
					"annotate": map[string]any{
						"type":        "boolean",
						"description": "When true, each result includes an annotations object with staleness, conflict, and supersession metadata. Default false. Independent of annotate: whenever a result belongs to a detected same-subject version cluster, annotations also carries an ADVISORY (never asserted) possibly_superseded_by/version_cluster/newest_of_cluster/cluster_size signal — a mechanical hint pointing an older cluster member at the newest, distinct from the authoritative superseded_by/current_version pair. Also independent of annotate: a memory under an UNRESOLVED declared contradicts link always carries annotations.unresolved_contradiction (naming the memory it disagrees with) and the response carries a top-level conflict block — its score has been demoted 10 percent below its earned value, so it must not be read as the answer without checking the annotation. Resolve it with muninn_evolve, muninn_forget(not_true_since=...), or muninn_link(relation=\"supersedes\").",
					},
					"caller": map[string]any{
						"type":        "string",
						"description": "Your ownership-lease identity (conventionally '{host}:{session}'). Memories checked out by a live lease owned by someone else are hidden; your own leased memories are returned normally. See muninn_claim.",
					},
					"include_leased": map[string]any{
						"type":        "boolean",
						"description": "When true, disables work-queue lease filtering so memories checked out by other owners are also returned (admin/debugging). Default false.",
					},
					"read_only": map[string]any{
						"type":        "boolean",
						"description": "When true, marks this recall as a pure read that must not trigger any write side effects. Always effectively true for observe-mode credentials -- passing read_only=false with an observe credential is rejected. Default false.",
					},
					"include_associated": map[string]any{
						"type":        "boolean",
						"description": "Default true. When a memory did not match your query but is ASSOCIATED with one that did (it shares a rare named entity with a returned memory) and did not make the cut, the response carries it in a separate `associated` array: at most 3 compact items (id, concept, why, strength, basis \"associated_not_matched\"; truncated: true when concept or why was shortened to fit), the array at most 600 bytes as JSON (the key not counted), not counted in total or against limit; `associated_omitted` says how many more qualified but did not fit. They are leads to follow, not answers. A muninn_feedback label on one is recorded as an associated item, not a ranked match. Pass false to omit the block.",
					},
					"include_weak": map[string]any{
						"type":        "boolean",
						"description": "When true, return the rows even if every one is `weak` (by default such a response is withheld with abstained_reason \"weak_only\" and a weak_available count). Implied by an explicit threshold, any tag/time filter, and mode=\"deep\". Default false.",
					},
				},
				// Neither query nor context is schema-required: exactly which one
				// is present is checked by the handler, which names both options.
				// (A top-level anyOf would express it, but several MCP clients
				// reject combinators in tool schemas.) query is emitted first.
				schemaPropertyOrderKey: []string{"query", "context"},
			},
		},
		{
			Name:        "muninn_read",
			Description: "Fetch a single memory by its ID. Returns full content plus any caller-provided entities (name, type) and entity relationships (from_entity, to_entity, rel_type) that were stored with the memory. Engine-generated co-occurrence data is excluded; use muninn_entity for that.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"id":    map[string]any{"type": "string", "description": "Memory ID (ULID)."},
					"read_only": map[string]any{
						"type":        "boolean",
						"description": "When true, this read must not trigger reinforcement (AccessCount/LastAccess bump) or implicit feedback side effects. Always effectively true for observe-mode credentials -- passing read_only=false with an observe credential is rejected. Default false.",
					},
				},
				"required": []string{"id"},
			},
		},
		{
			Name:        "muninn_forget",
			Description: "Soft-delete a memory to exclude it from recall. You can restore it while it remains in the vault. If the memory isn't wrong but simply STOPPED BEING TRUE, pass not_true_since instead: the memory is then invalidated on the validity axis (kept, not deleted) and remains retrievable via recall's as_of/include_invalid.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"id":    map[string]any{"type": "string", "description": "Memory ID to forget."},
					"not_true_since": map[string]any{
						"type":        "string",
						"description": "ISO 8601 timestamp. Instead of deleting, records that the fact stopped being true at this moment (sets valid_until). The memory stays active but drops out of default recall; as_of before this time still returns it.",
					},
					"hard": map[string]any{
						"type":        "boolean",
						"description": "Permanently delete this memory. You cannot restore it. Confirm with the caller first. Defaults to false. Incompatible with not_true_since.",
					},
				},
				"required": []string{"id"},
			},
		},
		{
			Name:        "muninn_link",
			Description: "Create or strengthen an association between two memories. " + relationWeightRule,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":     vaultProp,
					"source_id": map[string]any{"type": "string", "description": "Source memory ID."},
					"target_id": map[string]any{"type": "string", "description": "Target memory ID."},
					"relation": map[string]any{
						"type":        "string",
						"description": "Type of relationship between the two memories. Choose the most specific type:\n• supports          — this memory provides evidence or backing for the other\n• contradicts       — this memory conflicts with or refutes the other\n• depends_on        — this memory requires the other to be understood or true first\n• supersedes        — this memory replaces or updates the other (other is now outdated)\n• relates_to        — general association when no specific type fits (safe default)\n• is_part_of        — this memory is a component or section of the other\n• causes            — this memory is a cause or contributing factor to the other\n• preceded_by       — this memory chronologically follows the other\n• followed_by       — this memory chronologically precedes the other\n• created_by_person — this memory was authored or owned by the person in the other\n• belongs_to_project — this memory belongs to the project or context in the other\n• references        — this memory cites or links to the other without strong semantic weight\n• implements        — this memory is the concrete realization of the other (e.g. code for a spec)\n• blocks            — this memory is an obstacle preventing progress on the other\n• resolves          — this memory is the solution or fix for the other\n• refines           — this memory is a near-duplicate refinement or correction of the other",
					},
					"weight": map[string]any{"type": "number", "description": "Association weight 0.0-1.0 (default 0.8). " + relationWeightRule},
				},
				"required": []string{"source_id", "target_id", "relation"},
			},
		},
		{
			Name:        "muninn_contradictions",
			Description: "Check for known contradictions in this vault.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
				},
				"required": []string{},
			},
		},
		{
			Name: "muninn_status",
			Description: "Get health and capacity statistics for the vault. `health` is derived, not a constant: \"good\" when the embedder is up (or not yet exercised by a recall) and no cognitive worker is erroring or stopped; " +
				"otherwise \"degraded\" with one entry per cause in `health_reasons`. Also reports `embedder.state` (up | degraded_to_keyword | disabled | unknown), " +
				"each cognitive worker's state (active | idle | dormant | stopped | disabled | erroring) with `last_run_age_seconds`, `embeddings_pending` while an embed backfill runs, and `enrichment_mode`. " +
				"`storage` is writable | not_writable | unknown (a data directory that refuses writes is degraded). A dormant worker just has nothing to do — reported, not a degradation.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
				},
				"required": []string{},
			},
		},
		{
			Name: "muninn_evolve",
			Description: "Update a memory with new information. Creates a new version linked to the old one by a supersedes association, and soft-deletes the old version so it drops out of present-tense recall (never destroyed — as_of still sees it). Use this — not a repeated muninn_remember — whenever a new call is re-asserting or replacing a fact you already stored; otherwise every stale copy stays fully active and crowds recall with near-duplicates. " +
				"Evolve the CURRENT version: a memory that already has a successor is refused with an error naming its current version only if visible, because a second successor would fork its history. " +
				"`content` is accepted as an alias for `new_content` when `new_content` is absent (the response notes it).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":       vaultProp,
					"id":          map[string]any{"type": "string", "description": "ID of the memory to evolve."},
					"new_content": map[string]any{"type": "string", "description": "Updated information."},
					"reason":      map[string]any{"type": "string", "description": "Why this memory is being updated."},
					"concept": map[string]any{
						"type":        "string",
						"description": "Optional new label for the memory. When omitted the concept is inherited verbatim. Use this to correct concepts that encode mutable state (e.g. change \"answer owed\" to \"answer sent — closed\").",
					},
					"effective_at": map[string]any{
						"type":        "string",
						"description": "ISO 8601 timestamp for when the new version BECAME TRUE (application time; defaults to now). The old version's validity window closes at this moment and the new version's opens — use when the change happened before you recorded it.",
					},
					"importance": map[string]any{
						"type":        "number",
						"description": "Importance 0.0-1.0 for the new version. Omit to inherit the predecessor's explicitly asserted importance (an unset predecessor stays unset and keeps its type-derived default).",
					},
					"embedding": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "number"},
						"description": "Optional pre-computed embedding vector for the new version. When provided, the server skips its own embedding step. Must match the vault's existing embedding dimension.",
					},
					"entities": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name": map[string]any{"type": "string"},
								"type": map[string]any{"type": "string", "description": "One of: person, organization, location, product, concept, event, other."},
							},
							"required": []string{"name", "type"},
						},
						"description": "Optional replacement entities for the new version, for when the update changes what the memory is about. When omitted, the predecessor's entity links carry forward unchanged. Maximum 20.",
					},
				},
				"required": []string{"id", "new_content", "reason"},
			},
		},
		{
			Name:        "muninn_resolve_fork",
			Description: "Resolve a version fork in full mode. Name the predecessor and one direct successor to keep. Unlink detaches the other branches without deleting them. Retire_other also soft-deletes the listed versions. Both actions record provenance.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":      vaultProp,
					"action":     map[string]any{"type": "string", "enum": []string{"unlink", "retire_other"}},
					"lineage_id": map[string]any{"type": "string", "description": "ID of the predecessor with competing successors."},
					"keep_id":    map[string]any{"type": "string", "description": "Direct successor to retain."},
					"unlink_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "For unlink, list every other direct successor."},
					"retire_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "For retire_other, list every other direct successor and all their descendants."},
				},
				"required": []string{"lineage_id", "keep_id", "action"},
			},
		},
		{
			Name:        "muninn_consolidate",
			Description: "Merge multiple related memories into one. The originals are SUPERSEDED by the merged memory, exactly as muninn_evolve supersedes a predecessor: they leave present-day recall, but a query phrased against their wording still resolves to the merged memory, and they stay reachable as lineage via as_of/include_invalid. Maximum 50 IDs.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":          vaultProp,
					"ids":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "IDs of memories to merge (max 50)."},
					"merged_content": map[string]any{"type": "string", "description": "Content for the consolidated memory."},
				},
				"required": []string{"ids", "merged_content"},
			},
		},
		{
			Name: "muninn_session",
			Description: "Get a summary of recent memory activity since a timestamp — vault-wide: in a vault shared by multiple users or agents this includes other users' activity (admin/audit use there). " +
				"`writes` lists live memories created since `since`, NEWEST first, one page at a time (forgotten and superseded memories are excluded); " +
				"`total` counts the whole window, `returned` this page, and `truncated` is true when more remain (page with `before` = the response's `next_before`; `offset` also works but repeats items if writes land between pages). A `since` before 1970 (including Go's zero time) means from the beginning. " +
				"`activations` counts recalls since `since` that returned at least one result (read-only and empty recalls are not recorded; records are kept 90 days).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":     vaultProp,
					"since":     map[string]any{"type": "string", "description": "ISO 8601 timestamp. Return activity at or after this time."},
					"limit":     map[string]any{"type": "integer", "description": "Max writes to return (default 100, max 500)."},
					"offset":    map[string]any{"type": "integer", "description": "Skip this many of the newest writes (default 0). Not stable if writes land between pages — prefer `before`."},
					"before":    map[string]any{"type": "string", "description": "Paging cursor: the `next_before` of the previous page (same `since`). Returns only writes older than it, so new writes between pages cause no repeats."},
					"cursor":    map[string]any{"type": "string", "description": "Opaque signed keyset cursor from the previous page's `next_cursor`."},
					"max_bytes": map[string]any{"type": "integer", "description": "Maximum serialized response bytes (default and ceiling: 16384)."},
				},
				"required": []string{"since"},
			},
		},
		{
			Name:        "muninn_decide",
			Description: "Record a decision with rationale and link it to supporting evidence. The decision text becomes the memory's concept; when it is longer than the concept limit (512 bytes) the concept is cut at a sentence or word boundary, the full decision is kept in the stored content, and the response notes it.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":        vaultProp,
					"decision":     map[string]any{"type": "string", "description": "The decision made."},
					"rationale":    map[string]any{"type": "string", "description": "Reasoning behind the decision."},
					"alternatives": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Other options that were considered."},
					"evidence_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Memory IDs that support this decision."},
				},
				"required": []string{"decision", "rationale"},
			},
		},
		// Epic 18: tools 12-17
		{
			Name:        "muninn_restore",
			Description: "Recover a soft-deleted memory that is still in the vault. Returns the restored memory's state.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"id":    map[string]any{"type": "string", "description": "ID of the deleted memory to restore."},
				},
				"required": []string{"id"},
			},
		},
		{
			Name:        "muninn_traverse",
			Description: "Explore the memory graph by following associations from a starting memory. Use when you want to discover related memories structurally rather than by semantic search. Returns nodes and edges within the specified hop distance.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":           vaultProp,
					"start_id":        map[string]any{"type": "string", "description": "ID of the memory to start from."},
					"max_hops":        map[string]any{"type": "integer", "description": "Maximum BFS depth from the starting node (default 2, max 5)."},
					"max_nodes":       map[string]any{"type": "integer", "description": "Maximum number of memories to return (default 20, max 100)."},
					"relations":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional: filter to specific relation types (e.g. [\"depends_on\", \"supports\"]). Legacy aliases `rel_types`, `relation`, and `rel_type` are accepted."},
					"rel_types":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Deprecated alias for `relations`."},
					"follow_entities": map[string]any{"type": "boolean", "description": "When true, the BFS also traverses through shared entity links (e.g. two memories that both mention 'PostgreSQL' are connected even without a direct association). Entity-hop edges are assigned a lower weight (0.1) than direct association edges. Default false."},
				},
				"required": []string{"start_id"},
			},
		},
		{
			Name:        "muninn_explain",
			Description: "Show the full score breakdown for why a specific memory would be returned for a given query. Use for debugging recall quality — to understand why a memory ranked high or low. On default-scoring vaults the final score is the content score (content match x confidence) that orders recall; the association fields (entity, Hebbian, transition boosts) are reported beside it and do not change the order except to break exact ties.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":     vaultProp,
					"engram_id": map[string]any{"type": "string", "description": "ID of the memory to score-explain."},
					"query":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Context phrases to evaluate against (same format as muninn_recall context)."},
					"embedding": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "number"},
						"description": "Optional pre-computed query embedding vector. When provided, used for the semantic similarity component instead of embedding the query strings server-side. Required for accurate semantic scores in zero-config mode.",
					},
				},
				"required": []string{"engram_id", "query"},
			},
		},
		{
			Name:        "muninn_state",
			Description: "Transition a memory's lifecycle state. Use to mark work as active, completed, paused, blocked, or archived. Valid states: planning, active, paused, blocked, completed, cancelled, archived. A forgotten (soft-deleted) memory cannot change state — the call is refused; use muninn_restore to bring it back.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":  vaultProp,
					"id":     map[string]any{"type": "string", "description": "ID of the memory to update."},
					"state":  map[string]any{"type": "string", "enum": []string{"planning", "active", "paused", "blocked", "completed", "cancelled", "archived"}, "description": "The new lifecycle state."},
					"reason": map[string]any{"type": "string", "description": "Optional: why the state is being changed."},
				},
				"required": []string{"id", "state"},
			},
		},
		{
			Name:        "muninn_compare_and_set",
			Description: "Atomically transition a memory's lifecycle state only if it currently matches an expected state (compare-and-set). Use to avoid clobbering concurrent transitions. Returns whether it applied and the current state/owner on conflict. A forgotten (soft-deleted) memory cannot change state — the call is refused; use muninn_restore.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":        vaultProp,
					"id":           map[string]any{"type": "string", "description": "ID of the memory to update."},
					"expect_state": map[string]any{"type": "string", "enum": []string{"planning", "active", "paused", "blocked", "completed", "cancelled", "archived"}, "description": "Only apply if the current state equals this. Omit to skip the guard."},
					"set_state":    map[string]any{"type": "string", "enum": []string{"planning", "active", "paused", "blocked", "completed", "cancelled", "archived"}, "description": "The new lifecycle state to set when the guard holds."},
				},
				"required": []string{"id", "set_state"},
			},
		},
		{
			Name:        "muninn_claim",
			Description: "Atomically claim an advisory ownership lease on a memory so a fleet of agents can treat vault memories as a work queue and avoid double-processing the same item. Returns status acquired (was free), refreshed (already yours), reclaimed (took over a stale lease) or conflict (a live foreign owner holds it). A live foreign lease is never overwritten.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":    vaultProp,
					"id":       map[string]any{"type": "string", "description": "ID of the memory to claim."},
					"owner":    map[string]any{"type": "string", "description": "Stable holder identity, unique across hosts and sessions, conventionally '{host}:{session}'."},
					"ttl_secs": map[string]any{"type": "integer", "description": "Lease duration in seconds. The lease goes stale once this elapses without a refresh; pick a value that fits the unit of work."},
				},
				"required": []string{"id", "owner", "ttl_secs"},
			},
		},
		{
			Name:        "muninn_release",
			Description: "Release an ownership lease held by owner, making the memory immediately visible to recall again without waiting for the TTL. Idempotent: releasing an unleased memory, or one held by someone else, is a no-op.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"id":    map[string]any{"type": "string", "description": "ID of the memory to release."},
					"owner": map[string]any{"type": "string", "description": "The holder identity used when the lease was claimed."},
				},
				"required": []string{"id", "owner"},
			},
		},
		{
			Name:        "muninn_list_deleted",
			Description: "List soft-deleted memories, most recent deletion first. A null recoverable_until means soft deletion has no fixed expiry. Vault retention and permanent deletion can still remove a memory. Use muninn_restore to recover it.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"limit": map[string]any{"type": "integer", "description": "Max results to return (default 20, max 100)."},
				},
				"required": []string{},
			},
		},
		{
			Name:        "muninn_retry_enrich",
			Description: "Re-queue a memory for enrichment processing by active plugins (e.g. embedding or LLM summarization) that have not yet completed. Use when a memory was stored before a plugin was activated.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"id":    map[string]any{"type": "string", "description": "ID of the memory to re-enrich."},
				},
				"required": []string{"id"},
			},
		},
		{
			Name:        "muninn_get_enrichment_candidates",
			Description: "Return active memories that are missing one or more enrichment stages so an external MCP agent can enrich them without using the server-side enrich plugin.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"stages": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string", "enum": []string{"entities", "relationships", "classification", "summary"}},
						"description": "Which enrichment stages to look for. Defaults to all four stages.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of candidate memories to return in this call (default 50, max 200).",
					},
					"cursor": map[string]any{
						"type":        "string",
						"description": "Opaque pagination cursor returned by a previous call as next_cursor. Omit or pass an empty string to start from the beginning.",
					},
				},
				"required": []string{},
			},
		},
		{
			Name:        "muninn_apply_enrichment",
			Description: "Persist externally generated enrichment output for a single memory. Use this after an MCP agent reads candidates, generates summary/entities/relationships itself, and writes results back without relying on the server-side enrich plugin.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":               vaultProp,
					"id":                  map[string]any{"type": "string", "description": "ID of the memory to update."},
					"expected_updated_at": map[string]any{"type": "string", "description": "RFC3339Nano timestamp from the candidate response. Required unless paired (expected_input_rev, expected_stage_rev) are provided."},
					"expected_input_rev":  map[string]any{"type": "string", "description": "Optional v2 uint64 input revision string from the candidate response (pair with expected_stage_rev)."},
					"expected_stage_rev":  map[string]any{"type": "string", "description": "Optional v2 uint64 target stage revision string from the candidate response (pair with expected_input_rev)."},
					"summary":             map[string]any{"type": "string", "description": "Optional generated summary."},
					"memory_type":         map[string]any{"type": "string", "description": "Optional generated memory type."},
					"type_label":          map[string]any{"type": "string", "description": "Optional generated free-form type label."},
					"entities": map[string]any{
						"type":        "array",
						"description": "Optional extracted entities to persist.",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name":       map[string]any{"type": "string"},
								"type":       map[string]any{"type": "string", "description": entityTypeDescription},
								"confidence": map[string]any{"type": "number"},
							},
							"required": []string{"name", "type"},
						},
					},
					"relationships": map[string]any{
						"type":        "array",
						"description": "Optional extracted entity relationships to persist.",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"from_entity": map[string]any{"type": "string"},
								"to_entity":   map[string]any{"type": "string"},
								"rel_type":    map[string]any{"type": "string"},
								"weight":      map[string]any{"type": "number"},
							},
							"required": []string{"from_entity", "to_entity", "rel_type"},
						},
					},
					"stages_completed": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string", "enum": []string{"entities", "relationships", "classification", "summary"}},
						"description": "Optional explicit stage list to mark complete even when the generated output for a stage is empty.",
					},
					"source": map[string]any{"type": "string", "description": "Optional provenance/source label for the applied enrichment (default: mcp_agent)."},
				},
				"required": []string{"id"},
			},
		},
		{
			Name:        "muninn_guide",
			Description: "Get instructions on how to use MuninnDB effectively. Call this when you first connect or need a reminder of available capabilities and best practices.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
				},
				"required": []string{},
			},
		},
		{
			Name:        "muninn_where_left_off",
			Description: "Surface what was being worked on at the end of the last session. Returns the most recently accessed active memories, sorted by recency — vault-wide: in a vault shared by multiple users or agents this includes other users' activity, so prefer a tag-scoped muninn_recall there. In single-user vaults, call at session start to orient yourself before any user queries.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"limit": map[string]any{
						"type":        "integer",
						"description": "Max memories to return (default 10, max 50).",
					},
					"read_only": map[string]any{
						"type":        "boolean",
						"description": "When true, marks this call as a pure read. where_left_off never has write side effects regardless of this flag; it exists for API consistency with muninn_recall/muninn_read. Always effectively true for observe-mode credentials -- passing read_only=false with an observe credential is rejected. Default false.",
					},
					"exclude_type_labels": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Opt-in: type_label values to skip (e.g. \"session-log\"), so recency scan noise doesn't crowd out real memories. Excluded entries don't count against limit — the scan keeps going to fill it. Default: empty (no exclusion, all types included).",
					},
				},
				"required": []string{},
			},
		},
		// Entity reverse index tool
		{
			Name:        "muninn_find_by_entity",
			Description: "Return all memories that mention a given named entity. Uses the entity reverse index for fast O(matches) lookup. When the exact name has no matches, vault entity names are fuzzy-matched by token overlap (case/articles/separators ignored, e.g. 'knock' finds 'The Knock') and the response reports the resolution via matched_entity + fuzzy.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"entity_name": map[string]any{"type": "string", "description": "The entity name to look up (e.g. 'PostgreSQL', 'Alice')"},
					"vault":       vaultProp,
					"limit":       map[string]any{"type": "integer", "description": "Max results (1-50, default 20)"},
				},
				"required": []string{"entity_name"},
			},
		},
		// Entity lifecycle state tool
		{
			Name:        "muninn_entity_state",
			Description: "Set the lifecycle state of a named entity (active, deprecated, merged, resolved) and optionally correct its type. For state=merged, provide merged_into with the canonical entity name. The type field is optional — omit it to preserve the existing type.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"entity_name": map[string]any{"type": "string", "description": "The entity name to update"},
					"state":       map[string]any{"type": "string", "description": "New state: active, deprecated, merged, or resolved"},
					"merged_into": map[string]any{"type": "string", "description": "Canonical entity name (required when state=merged)"},
					"type":        map[string]any{"type": "string", "enum": entityTypeNames, "description": "Correct the entity type to one of the 14 recognised types (e.g. 'concept', 'technology', 'product'). Any other value is stored as 'other'. Omit to preserve the existing type."},
					"vault":       vaultProp,
				},
				"required": []string{"entity_name", "state"},
			},
		},
		// Batch entity lifecycle state tool
		{
			Name:        "muninn_entity_state_batch",
			Description: "Update lifecycle state (and optionally type) for multiple entities in one call. More efficient than calling muninn_entity_state repeatedly. Maximum 50 per batch. Partial success supported — check per-item status in results.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"operations": map[string]any{
						"type":        "array",
						"description": "Array of entity state operations (max 50).",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"entity_name": map[string]any{"type": "string", "description": "Entity name to update"},
								"state":       map[string]any{"type": "string", "description": "New state: active, deprecated, merged, or resolved"},
								"merged_into": map[string]any{"type": "string", "description": "Canonical entity name (required when state=merged)"},
								"type":        map[string]any{"type": "string", "enum": entityTypeNames, "description": "Correct the entity type to one of the 14 recognised types (e.g. 'concept', 'technology', 'product'). Any other value is stored as 'other'. Omit to preserve existing."},
							},
							"required": []string{"entity_name", "state"},
						},
					},
				},
				"required": []string{"operations"},
			},
		},
		// Hierarchical memory tools
		{
			Name:        "muninn_remember_tree",
			Description: "Store a nested hierarchy (project plan, task tree, outline) as a collection of linked engrams. Each node becomes a full engram with cognitive properties. Children are ordered by their position in the tree. Returns root_id and a node_map for future reference.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"root": map[string]any{
						"type":        "object",
						"description": "The root node of the tree. Each node may have a 'children' array for nesting.",
						"properties": map[string]any{
							"concept": map[string]any{"type": "string", "description": "Short label for this node."},
							"content": map[string]any{"type": "string", "description": "Content for this node."},
							"type":    map[string]any{"type": "string", "description": "Memory type (goal, task, etc.)."},
							"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"children": map[string]any{
								"type":        "array",
								"description": "Child nodes (same schema, recursive).",
								"items": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"concept": map[string]any{"type": "string", "description": "Short label for this node."},
										"content": map[string]any{"type": "string", "description": "Content for this node."},
										"type":    map[string]any{"type": "string", "description": "Memory type (goal, task, etc.)."},
										"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
										"children": map[string]any{
											"type":        "array",
											"description": "Child nodes (recursive).",
											"items": map[string]any{
												"type":        "object",
												"description": "Nested child node.",
												"properties": map[string]any{
													"concept": map[string]any{"type": "string", "description": "Short label."},
													"content": map[string]any{"type": "string", "description": "Content."},
													"type":    map[string]any{"type": "string", "description": "Memory type."},
													"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
													"children": map[string]any{
														"type":        "array",
														"description": "Further nested children.",
														"items": map[string]any{
															"type":        "object",
															"description": "Deeply nested child node.",
															"properties": map[string]any{
																"concept": map[string]any{"type": "string"},
																"content": map[string]any{"type": "string"},
																"type":    map[string]any{"type": "string"},
																"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
																"children": map[string]any{
																	"type":        "array",
																	"description": "Deeper nesting - allows arbitrary depth.",
																	"items":       map[string]any{},
																},
															},
														},
													},
												},
											},
										},
									},
									"required": []string{"concept", "content"},
								},
							},
						},
						"required": []string{"concept", "content"},
					},
				},
				"required": []string{"root"},
			},
		},
		{
			Name:        "muninn_recall_tree",
			Description: "Retrieve the complete, ordered hierarchy rooted at root_id. Returns all nodes in their original structured order, with state and metadata at each level. Use after muninn_recall finds the root engram's ID.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":             vaultProp,
					"root_id":           map[string]any{"type": "string", "description": "ULID of the root engram."},
					"max_depth":         map[string]any{"type": "integer", "description": "Maximum recursion depth. 0 = unlimited (default: 10)."},
					"limit":             map[string]any{"type": "integer", "description": "Max children per node per level. 0 = no limit (default: 0)."},
					"include_completed": map[string]any{"type": "boolean", "description": "Include completed nodes and their subtrees (default: true)."},
				},
				"required": []string{"root_id"},
			},
		},
		// Entity cluster detection
		{
			Name:        "muninn_entity_clusters",
			Description: "Return entity pairs that frequently co-occur in the same memories. Uses the co-occurrence index for fast O(pairs) lookup. Useful for discovering implicit relationships between entities.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":     vaultProp,
					"min_count": map[string]any{"type": "integer", "description": "Minimum co-occurrence count to include a pair (default 2)."},
					"top_n":     map[string]any{"type": "integer", "description": "Maximum number of entity pairs to return, sorted by count descending (default 20)."},
				},
				"required": []string{},
			},
		},
		// Knowledge graph export
		{
			Name:        "muninn_export_graph",
			Description: "Export the entity relationship graph for a vault as JSON-LD or GraphML. Nodes are named entities; edges are typed entity-to-entity relationships extracted from memories. Useful for visualisation, graph analysis, or knowledge-base integration.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":           vaultProp,
					"format":          map[string]any{"type": "string", "enum": []string{"json-ld", "graphml"}, "description": "Output format: 'json-ld' (default) or 'graphml'."},
					"include_engrams": map[string]any{"type": "boolean", "description": "When true, entity types are enriched from the entity record table (default false)."},
				},
				"required": []string{},
			},
		},
		{
			Name:        "muninn_add_child",
			Description: "Add a single child node to an existing parent in a tree. Writes the engram and wires the is_part_of association and ordinal key. Use for incremental tree updates without resending the whole tree.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":     vaultProp,
					"parent_id": map[string]any{"type": "string", "description": "ULID of the parent engram."},
					"concept":   map[string]any{"type": "string", "description": "Short label for the new child."},
					"content":   map[string]any{"type": "string", "description": "Content for the new child."},
					"type":      map[string]any{"type": "string", "description": "Memory type (task, goal, etc.)."},
					"tags":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ordinal":   map[string]any{"type": "integer", "description": "Explicit ordinal position. Omit to append at end."},
					"embedding": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "number"},
						"description": "Optional pre-computed embedding vector for this child. Must match the vault's existing embedding dimension.",
					},
				},
				"required": []string{"parent_id", "concept", "content"},
			},
		},
		// Entity similarity detection and merge
		{
			Name:        "muninn_similar_entities",
			Description: "Find entity names in a vault that are likely duplicates based on trigram similarity. Returns pairs of similar names that may need merging. Use muninn_merge_entity to merge confirmed duplicates.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":     vaultProp,
					"threshold": map[string]any{"type": "number", "description": "Minimum similarity score 0.0-1.0 to include a pair (default 0.85)."},
					"top_n":     map[string]any{"type": "integer", "description": "Maximum number of similar pairs to return, sorted by similarity descending (default 20)."},
				},
				"required": []string{},
			},
		},
		{
			Name:        "muninn_merge_entity",
			Description: "Merge entity_a into entity_b (canonical). Sets entity_a state to merged, relinks all engrams in the vault from entity_a to entity_b, and updates entity_b mention count. Use dry_run=true to preview the operation without writing.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":    vaultProp,
					"entity_a": map[string]any{"type": "string", "description": "The entity name to be merged away (becomes state=merged)."},
					"entity_b": map[string]any{"type": "string", "description": "The canonical entity name to keep."},
					"dry_run":  map[string]any{"type": "boolean", "description": "When true, report what would happen without writing any data (default false)."},
				},
				"required": []string{"entity_a", "entity_b"},
			},
		},
		// Enrichment replay
		{
			Name:        "muninn_replay_enrichment",
			Description: "Re-run the enrichment pipeline for memories in a vault that are missing specific digest stages (entities, relationships, classification, summary). Use this to retroactively enrich memories that were stored before an LLM provider was configured, or to fill in specific pipeline stages that were skipped. Supports dry_run=true to preview what would be processed without writing. The response includes processed (successfully enriched), skipped (already enriched or nothing to enrich), failed (enrichment or persistence errors), and remaining (not reached before context deadline/cancellation) counts.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"stages": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string", "enum": []string{"entities", "relationships", "classification", "summary"}},
						"description": "Defaults to the stages enabled on the server. Requesting a disabled stage returns an error. Only memories missing a requested stage are processed.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of memories to process in this call (default 50, max 200). Use multiple calls to process larger vaults incrementally.",
					},
					"dry_run": map[string]any{
						"type":        "boolean",
						"description": "When true, scan and count how many memories would be enriched without actually running enrichment. Use to gauge scope before committing (default false).",
					},
				},
				"required": []string{},
			},
		},
		// Provenance audit trail
		{
			Name:        "muninn_provenance",
			Description: "Returns the ordered audit trail for an engram — who wrote it, what changed, and why. Each entry has a timestamp, source, agent_id and operation; evolve entries also carry predecessor_id (the version this replaced), reason, and effective_at (when the change became true, as opposed to when it was written). Fields are omitted when the operation recorded none — an omitted field means unrecorded, not empty.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"id":    map[string]any{"type": "string", "description": "Engram ID (ULID)."},
				},
				"required": []string{"id"},
			},
		},
		// Entity timeline
		{
			Name:        "muninn_entity_timeline",
			Description: "Return a chronological view of when an entity first appeared in memory and how it has evolved. Shows all engrams mentioning the entity, sorted by creation time (oldest first).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":       vaultProp,
					"entity_name": map[string]any{"type": "string", "description": "The entity name to look up (e.g. 'PostgreSQL', 'Alice')"},
					"limit":       map[string]any{"type": "integer", "description": "Max timeline entries to return (1-50, default 10)"},
					"cursor":      map[string]any{"type": "string", "description": "Opaque signed keyset cursor from the previous page's `next_cursor`."},
					"max_bytes":   map[string]any{"type": "integer", "description": "Maximum serialized response bytes (default and ceiling: 16384)."},
				},
				"required": []string{"entity_name"},
			},
		},
		// Explicit feedback. The per-vault weight update it also records is a
		// pinned no-op (internal/scoring/deadloop_characterization_test.go) and
		// nothing outside internal/scoring reads those weights, so the
		// description states only the effect that exists.
		{
			Name: "muninn_feedback",
			Description: "Say which memories a recall returned were useful. Send once per recall, after you used its results: " +
				`{"vault":"<the vault you recalled in>","query_id":"<the recall's query_id>","engram_ids":["<ids that helped>"],"useful":true}. ` +
				"Every muninn_recall response carries this call ready to copy (feedback.call) — replace the placeholder with the ids that actually helped. " +
				"A label records that this memory helped (useful=true) or did not (useful=false) for THIS query; " +
				"labels are recorded for measurement and do not change ranking yet. useful=false changes nothing about the memory. " +
				"useful is required and must be a JSON boolean. " +
				"Re-sending the same labels is harmless (one label per query, memory and credential; the latest useful value wins). " +
				`Batch form, e.g. for a handoff drain: {"groups":[{"query_id":"…","engram_ids":["…"],"useful":true}],"source":"handoff"} — at most 50 groups, 20 ids per group, 200 ids per call; never pair an id with a recall that did not return it. ` +
				"The memory ids are engram_ids in both forms (ids is accepted as an alias; a single id may be a bare string). " +
				"Legacy form {\"engram_id\":\"…\",\"useful\":true} is still accepted but records no label. " +
				"A credential that can read the vault gets one result per id (recorded, repeat, or rejected with a reason and a hint, e.g. wrong_vault, not_in_recall, substituted); a write-only key gets {ok, received_groups, received_ids} whatever happened. muninn_status reports label counts. " +
				"A first useful=true label also counts as one access of the memory (access count and last-access time; under default ACT-R scoring that does not change ranking). Feedback never changes confidence.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":    vaultProp,
					"query_id": map[string]any{"type": "string", "description": "The query_id returned by the muninn_recall whose results you are labelling (also in its feedback block)"},
					"engram_ids": map[string]any{
						"type": "array", "items": map[string]any{"type": "string"}, "maxItems": feedbackMaxIDsPerGroup,
						"description": "Ids of memories that recall returned and that helped (useful:true) or did not (useful:false). ids is accepted as an alias; a single id may be a bare string",
					},
					"useful": map[string]any{"type": "boolean", "description": "Required. true = these memories helped; false = they were returned and did not help"},
					"groups": map[string]any{
						"type": "array", "maxItems": feedbackMaxGroups,
						"description": "Batch form: one group per recall. Send instead of query_id+engram_ids",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"query_id":   map[string]any{"type": "string"},
								"engram_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": feedbackMaxIDsPerGroup, "description": "Memory ids from that recall (ids is accepted as an alias)"},
								"useful":     map[string]any{"type": "boolean"},
							},
							"required": []string{"query_id", "engram_ids", "useful"},
						},
					},
					"source":    map[string]any{"type": "string", "enum": []string{FeedbackSourceDirect, FeedbackSourceHandoff}, "description": "direct (default) or handoff (a later drain posting on an agent's behalf)"},
					"engram_id": map[string]any{"type": "string", "description": "Legacy: a single memory id with no query_id — records no label"},
				},
				// useful is required in every form, but lives per group in the
				// batch form, so the server validates it rather than the schema.
				"required": []string{},
			},
		},
		// Entity aggregate view
		{
			Name:        "muninn_entity",
			Description: "Returns the full aggregate view for a named entity: metadata, engrams mentioning it, relationships, and co-occurring entities.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"name":  map[string]any{"type": "string", "description": "Entity name (case-insensitive)"},
					"limit": map[string]any{"type": "integer", "description": "Max engrams to include (default 20)"},
				},
				"required": []string{"name"},
			},
		},
		{
			Name:        "muninn_entities",
			Description: "Lists all known entities in a vault, sorted by mention count. Optionally filter by state (active, deprecated, merged, resolved).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"limit": map[string]any{"type": "integer", "description": "Max results (default 50)"},
					"state": map[string]any{"type": "string", "description": "Filter by state: active, deprecated, merged, resolved"},
				},
				"required": []string{},
			},
		},
		// Trust label
		{
			Name:        "muninn_trust",
			Description: "Set the trust level of an engram. Trust levels control how much confidence to place in a memory. Use 'verified' for human-confirmed facts, 'inferred' for AI-generated memories (default), 'external' for imported data, and 'untrusted' to flag unreliable memories. Untrusted memories can be excluded from recall by enabling ExcludeUntrusted in vault config. Set it on the CURRENT version: a memory that has been superseded (evolved) is refused with an error naming its current version, because a level set on a retired version would not reach the memory recall returns. Setting 'verified' requires a write or full credential.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "ULID of the engram to update — its current version; a superseded id is refused with the current one named.",
					},
					"trust": map[string]any{
						"type":        "string",
						"enum":        []string{"verified", "inferred", "external", "untrusted"},
						"description": "Trust level to assign",
					},
					"vault": map[string]any{
						"type":        "string",
						"description": "Vault containing the engram (default: \"default\")",
					},
				},
				"required": []string{"id", "trust"},
			},
		},
		// In-place retag: metadata only, no new version.
		{
			Name:        "muninn_update_tags",
			Description: "Replace an engram's full tag set IN PLACE. The ID, version lineage, and access history are preserved — unlike muninn_evolve, which mints a new ULID and archives the predecessor. This is the tool for mutable tag conventions such as due:<ISO-date> or status:<value>. The tags given REPLACE the existing set entirely; pass an empty array to clear all tags. To change content and tags together, call muninn_evolve first and then this tool on the new id. Normalization is lenient, not strict (identical rules to muninn_remember): a non-string entry, an empty string, or a tag longer than 128 BYTES is DROPPED rather than rejected, and a set longer than 50 tags is TRUNCATED to 50 — the response echoes the tag set that was actually stored, so diff it against what you sent if that matters. The limit is bytes, not glyphs: a 50-character CJK tag is 150 bytes and is silently dropped. A soft-deleted engram CAN be retagged: it stays out of keyword search while deleted, and muninn_restore makes it findable again by its current content and tags.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault": vaultProp,
					"id": map[string]any{
						"type":        "string",
						"description": "ULID of the engram to retag",
					},
					"tags": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "The complete replacement tag set. An empty array clears all tags. Over-long (>128 BYTES, not characters), empty, and non-string entries are dropped and the set is truncated to 50 — never rejected; the response echoes what was stored.",
					},
				},
				"required": []string{"id", "tags"},
			},
		},
		// THE PUSH: prospective memory — arm an intention on entity cues.
		{
			Name:        "muninn_intend",
			Description: "Arm a prospective intention: 'when <cue entity> comes up, surface <content>'. Stored as a goal memory and armed on one or more cue entities. It NEVER interrupts — it is delivered as a 'notices' field on a later muninn_recall/muninn_remember response whose results are actually about the cue entity (requires MUNINN_PROSPECTIVE=1 on the server). Cues must be specific: an entity mentioned by a large share of the vault is refused. valid_until only silences an expired intention; it never triggers delivery.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"vault":   vaultProp,
					"content": map[string]any{"type": "string", "description": "What to surface when a cue entity becomes focal (delivered verbatim in the notice)."},
					"cues": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Entity names to arm on (1-8). The intention fires when one of these entities is focal in a later call's results. Prefer rare, specific entities; ubiquitous ones are rejected.",
					},
					"valid_until": map[string]any{"type": "string", "description": "ISO 8601 expiry. A BOUND, not a trigger: after this instant the intention is silenced, never fired. Optional."},
					"one_shot":    map[string]any{"type": "boolean", "description": "When true (default) the intention disarms after its first delivery. Set false for a recurring prompt (re-fires once per session while armed)."},
					"importance":  map[string]any{"type": "number", "description": "Priority in [0,1]; ranks this notice against others when more than 2 are eligible (default: goal-type derived 0.6)."},
				},
				"required": []string{"content", "cues"},
			},
		},
		// RFC #597: privileged workflow-vault creation (recursion-guarded in dispatchToolCall).
		{
			Name:        "muninn_create_workflow_vault",
			Description: "Create a working vault and return its scoped capability secret once. Requires a full-mode mk_ key and MUNINN_AGENT_VAULT_CREATE. The working preset keeps memories for seven days and enables multi_user. After the capability expires, the server reclaims the empty vault unless an operator has taken it over or attached an API key.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":      map[string]any{"type": "string", "description": "A new name starting with 'wf-', 4 to 64 lowercase letters, digits, hyphens or underscores. Omit to generate wf- followed by eight hexadecimal digits."},
					"label":     map[string]any{"type": "string", "default": "agent-minted", "description": "Label stamped on the minted capability (for audit/listing)."},
					"ttl_hours": map[string]any{"type": "integer", "default": 168, "minimum": float64(1), "maximum": float64(168), "description": "Capability lifetime in hours (1-168; default 168 = 7d, matching the working preset retention). Sub-hour values floor to 1; values above 168 clamp to 168."},
				},
			},
		},
	}
}
