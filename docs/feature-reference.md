# MuninnDB Feature Reference

Personal reference doc — everything MuninnDB does in one place.

---

## What Is It

A cognitive memory database for AI agents. Stores memories ("engrams"), retrieves them using a neuroscience-inspired pipeline, and learns relationships between them automatically. Multi-tenant, multi-protocol, clusterable.

---

## Transport Protocols (4 ways to talk to it)

| Protocol | Port | Use Case |
|----------|------|----------|
| **REST/HTTP** | `:8740` (default) | Standard JSON API, SSE subscriptions, admin UI |
| **gRPC** | `:8745` (default) | High-performance binary protocol, server-streaming Activate, bidirectional Subscribe |
| **MBP** (MuninnDB Binary Protocol) | `:8748` (default) | Custom MessagePack-over-TCP framing with zstd compression, designed for persistent agent connections |
| **MCP** (Model Context Protocol) | `127.0.0.1:8750` (default, localhost only) | JSON-RPC 2.0 over HTTP — designed for LLM tool use (Claude, GPT, etc.) |

### SSE Push (Server-Sent Events)
- `GET /api/subscribe` opens a long-lived SSE connection over REST
- gRPC has bidirectional streaming `Subscribe` RPC
- MBP does not deliver push events: a `SUBSCRIBE` over MBP is refused with an error that names the two above
- REST and gRPC deliver real-time `ActivationPush` events

### Push Trigger Types
- `new_write` — a new engram was written that matches your subscription context
- `threshold_crossed` — a cognitive value (Hebbian weight, confidence) crossed your delta threshold
- `contradiction_detected` — two memories were found to contradict each other

---

## Core Operations

### 1. Writing Memories (Engrams)

**REST:** `POST /api/engrams` (single) · `POST /api/engrams/batch` (bulk)  
**gRPC:** `Write(WriteRequest)` · `BatchWrite(BatchWriteRequest)`  
**MCP:** `muninn_remember` (single) · `muninn_remember_batch` (bulk, max 50)

A memory consists of:
- **concept** — short label (max 512 bytes), required
- **content** — the actual information (max 16KB), required
- **tags** — topic tags for auto-association
- **type** — memory type (built-in enum name or free-form label)
- **type_label** — free-form label (e.g. "architectural_decision", "coding_pattern")
- **confidence** — 0.0–1.0 (default 1.0)
- **stability** — temporal scoring resistance in days (used in score reporting)
- **created_at** — custom timestamp (see below)
- **embedding** — pre-computed vector (optional, system can compute it)
- **associations** — initial links to other engrams
- **idempotent_id** — dedup key for safe retries
- **summary** — caller-provided one-line summary (skips background summarization)
- **entities** — caller-provided entity list (skips background entity extraction)
- **relationships** — caller-provided links to existing memories

#### Can you write historical memories?
**Yes.** Pass `created_at` with a past ISO 8601 timestamp. The ULID is still generated with current time (for ordering), but the engram's `CreatedAt` field stores the historical date. This affects temporal scoring — a memory from 2 years ago will score differently than one from today. Use case: seeding an agent's memory with historical knowledge.

#### Can you write future memories?
**Yes.** Pass `created_at` with a future timestamp. Use case: recording planned events, scheduled tasks, or anticipated deadlines. ACT-R temporal scoring will give them high activation until that time passes and access frequency determines their ongoing weight.

### What happens on write (automatically):
1. Persisted to Pebble (durable immediately)
2. Indexed in BM25 FTS (async, ~100ms lag)
3. Indexed in HNSW vector index (if embedding exists)
4. Contradiction detection (async) — checks for conflicting memories
5. Bayesian confidence update (if contradiction found)
6. Novelty detection (async) — finds near-duplicate memories, creates `refines` links
7. Auto-association — finds memories with overlapping tags, creates `relates_to` links
8. Semantic neighbor linking — finds vector-similar memories via HNSW, creates links
9. Coherence counters updated (orphan ratio, etc.)
10. Trigger system notified (pushes to subscribers)
11. PAS transition recorded (if enabled, records sequential patterns)
12. Memory type auto-classified (12 types — see Memory Types below)
13. Inline enrichment stored (if caller provided summary, entities, or relationships)

---

### 2. Retrieving Memories (ACTIVATE Pipeline)

**REST:** `POST /api/activate`  
**gRPC:** `Activate(ActivateRequest)` (server-streaming)  
**MCP:** `muninn_recall`

The ACTIVATE pipeline has **6 phases**:

| Phase | Name | What It Does |
|-------|------|-------------|
| **Phase 1** | Embed + Tokenize | Embeds the query context into a vector, tokenizes for FTS |
| **Phase 2** | Parallel Candidate Retrieval | Runs FTS (BM25), HNSW (vector), and decay pool in parallel. Also fetches PAS transition candidates and time-bounded candidates |
| **Phase 3** | RRF Fusion | Reciprocal Rank Fusion merges all candidate lists into a unified scored set |
| **Phase 4** | Hebbian Boost | Boosts candidates that were co-activated with previous results (learned associations) |
| **Phase 4.5** | PAS Transition Boost | Boosts candidates that sequentially followed previous activations (predictive) |
| **Phase 5** | BFS Traversal | Walks the association graph from top candidates, discovering related memories up to N hops deep. **Currently inert:** its hop threshold has been above the mechanism's own score ceiling since the initial commit, so on real corpora it discovers nothing (measured, #801 — see `docs/internals/decision-record.md`). The association graph reaches your results through Phase 4, not through hops. |
| **Phase 6** | Final Scoring + Filter | Applies the selected scorer and filters, ranks candidates, then limits the results |

#### Scoring Models
- **ACT-R** (default) orders results by `min(ContentMatch, 1) × Confidence` (COG-35). The diagnostic `raw` value includes a contextual prior that does not determine the order. Age and access history leave the score unchanged.
- **Weighted sum** multiplies the weighted combination of signals by confidence. An explicit `semantic` request without custom weights uses this scorer unless the vault uses RRF.
- **Reciprocal rank fusion (RRF)** combines list ranks, applies association boosts, and multiplies by confidence.
- **CGDN** (Cognitive-Gated Divisive Normalization) — experimental, and **currently inert at any positive activation threshold**: its component producer never sets the field the abstention gate reads, so `absolute` is 0.0 for every non-tag-pool candidate and every threshold above zero drops the whole result set (measured, #768 — see `docs/internals/decision-record.md`). Requires `experimental_cgdn: true` in vault plasticity config

#### Score Components
- Semantic Similarity (cosine similarity adjusted for the semantic noise floor)
- Full-Text Relevance (query coverage from the BM25 index)
- Decay Factor (temporal, ACT-R power-law)
- Hebbian Boost (co-activation strength) — association evidence; on ACT-R it breaks exact ties only
- Transition Boost (PAS sequential prediction) — association evidence; on ACT-R it breaks exact ties only
- Entity Boost (rare shared named entities) — association evidence; on ACT-R it breaks exact ties only and orders injected rows
- Access Frequency
- Recency

#### Traversal Profiles (for Phase 5 BFS)

*Phase 5 emits no candidates on real corpora today (#801), so a profile choice currently has no observable effect on recall. Documented as configured, not as effective.*

- **default** — balanced, contradiction edges dampened
- **causal** — follow cause/effect/dependency chains
- **confirmatory** — find supporting evidence, contradiction edges excluded
- **adversarial** — surface conflicts and contradictions
- **structural** — follow project/person/hierarchy edges
- Auto-inferred from query context if not specified

#### Recall Modes (MCP shortcuts)
- `semantic` — emphasizes vector similarity and still [applies confidence before the result limit](#how-confidence-affects-recall) (preset threshold 0.3)
- `recent` — alias of `balanced`: engine-default scoring and threshold. Like any mode passed on a request, it replaces (ignores) the vault's default recall mode. It declares session-orientation intent only (on MCP it attaches the unresolved-contradiction readout); it does not list recent memories or favour recency beyond the default ranking. For topic-free orientation use `muninn_where_left_off` (single-user) or `tags_any` with your per-user tag (shared vault)
- `balanced` — engine defaults
- `deep` — lowest threshold (0.1), 4 hops (hop count has no effect today, #801)

#### Recall thresholds

Omit `threshold` to use the mode preset or the vault's scoring default.
ACT-R uses 0.1, weighted sum uses 0.5, and reciprocal rank fusion (RRF) uses 0.001.
RRF ignores preset thresholds because its rank scores are smaller.

| Request | Meaning of `threshold: 0` |
|---|---|
| MCP `muninn_recall` | Accept scores down to and including zero. This overrides the preset and includes weak results. |
| REST `POST /api/activate`, gRPC `Activate`, MBP `ACTIVATE` | Use the same default as omission. Existing clients send zero for an unset threshold. |

For example, `{"query":"harbor navigation","mode":"recent","threshold":0,"read_only":true}` can return candidates with no content match.
The score cutoff does not change which candidates the indexes retrieve, the vault's semantic calibration, visibility rules, filters, or the result limit.
Use `include_weak: true` on MCP, REST, or MBP to see weak matches while keeping the default cutoff.

#### How confidence affects recall

Confidence measures belief in a stored fact. It affects both the score cutoff and which matches fit within `max_results` (MCP `limit`). Even a query that repeats the exact text can miss a low-confidence memory. `read_only: true` suppresses learning and leaves scoring unchanged.

When you explicitly request `mode: "semantic"` without custom weights on a non-RRF vault, the score is
`(0.8 × semantic_similarity + 0.2 × full_text_relevance) × confidence`.
In the REST response, `score_components.semantic_similarity` accounts for the semantic noise floor and `semantic_similarity_raw` gives the original cosine.

For example, a perfect match at confidence 0.5 scores 0.5. A nearby match with semantic similarity 0.97, full-text relevance 1 and confidence 0.9 scores 0.8784. Both clear the preset threshold of 0.3. With a limit of one, only the nearby match returns.

Lowering the threshold can admit more candidates. Raise the limit to see more candidates that already cleared it, or read a known ID directly. To correct a stored confidence value, use [gRPC AdjustConfidence](#bayesian-confidence).

#### Filtering

`POST /api/activate` returns up to 20 matches by default, plus any required contradiction partners. Set `max_results` to change the limit. Use `since` and `before` with RFC 3339 timestamps to select a creation window that includes the start and excludes the end. Use `as_of` to select the facts valid at a particular instant.

The `filters` array accepts `created_after`, `created_before`, `tags_all`, `tags_any`, `tag_prefix` and `state`. Unknown request keys and invalid filter values return HTTP 400. A read-only audit can use `GET /api/engrams/{id}?read_only=true` without changing access counts, recency or feedback.

---

### 3. Associating Memories (Links)

**REST:** `POST /api/link`  
**gRPC:** `Link(LinkRequest)`  
**MCP:** `muninn_link`

#### Relationship Types (16 built-in)
| Type | Description |
|------|-------------|
| `supports` | Evidence or backing |
| `contradicts` | Conflicts with or refutes |
| `depends_on` | Requires the other to be understood |
| `supersedes` | Replaces or updates (other is outdated) |
| `relates_to` | General association (safe default) |
| `is_part_of` | Component or section of the other |
| `causes` | Cause or contributing factor |
| `preceded_by` | Chronologically follows the other |
| `followed_by` | Chronologically precedes the other |
| `created_by_person` | Authored by the person |
| `belongs_to_project` | Belongs to a project/context |
| `references` | Cites or links to |
| `implements` | Concrete realization (e.g. code for a spec) |
| `blocks` | Obstacle preventing progress |
| `resolves` | Solution or fix |
| `refines` | Near-duplicate refinement |
| `user_defined` | Custom (0x8000+) |

#### How associations are created
1. **Manually** — via `Link` / `muninn_link` with explicit source, target, relation, weight
2. **On write** — auto-association finds memories with overlapping tags
3. **On write** — semantic neighbor worker finds vector-similar memories via HNSW
4. **On write** — novelty detector finds near-duplicates, creates `refines` links
5. **On contradiction** — contradiction detector creates `contradicts` links
6. **During consolidation** — transitive inference (A→B, B→C ⇒ A→C)

#### How associations are strengthened
- **Hebbian learning** (automatic) — when two memories are co-activated in the same query, their association weight increases. "Neurons that fire together wire together." Managed by the HebbianWorker background goroutine
- **Manual weight update** — set weight 0.0–1.0 when creating a link
- **Consolidation** — transitive inference can create and strengthen edges

---

### 4. Bulk Insert

**REST:** `POST /api/engrams/batch`  
**gRPC:** `BatchWrite(BatchWriteRequest)`  
**MCP:** `muninn_remember_batch`

- Maximum 50 memories per batch
- Per-item error reporting (partial failure: successful items are kept)
- Counts as 1 rate-limit event, not N
- All async workers (FTS, novelty, auto-assoc, PAS) process all items
- More efficient than looping — fewer round-trips, better throughput

---

### 5. Other Core Operations

| Operation | REST | gRPC | MCP |
|-----------|------|------|-----|
| Read a single memory by ID | `GET /api/engrams/{id}` | `Read()` | `muninn_read` |
| Soft-delete (recoverable) | `DELETE /api/engrams/{id}` | `Forget()` | `muninn_forget` |
| Hard-delete (permanent) | `DELETE /api/engrams/{id}?hard=true` | `Forget(hard=true)` | — |
| Restore soft-deleted | — | — | `muninn_restore` |
| List deleted (recovery window) | — | — | `muninn_list_deleted` |
| Evolve (update + archive old) | — | — | `muninn_evolve` |
| Consolidate (merge N into 1) | — | — | `muninn_consolidate` |
| Record a decision | — | — | `muninn_decide` |
| Change lifecycle state | — | — | `muninn_state` |
| Traverse graph (BFS) | — | — | `muninn_traverse` |
| Explain score breakdown | — | — | `muninn_explain` |
| Retry enrichment | — | — | `muninn_retry_enrich` |
| Get usage guide | — | — | `muninn_guide` |
| Get session activity | `GET /api/session` | — | `muninn_session` |
| Get activity counts | `GET /api/activity-counts?days=N&until=YYYY-MM-DD&tz=IANA` | — | — |
| Get contradictions | — | — | `muninn_contradictions` |
| Stats + coherence | `GET /api/stats` | `Stat()` | `muninn_status` |
| List engrams | `GET /api/engrams` | — | — |
| Get engram links | `GET /api/engrams/{id}/links` | — | — |
| List vaults | `GET /api/vaults` | — | — |
| Subscribe (SSE) | `GET /api/subscribe` | `Subscribe()` (bidi stream) | — |
| Health check | `GET /api/health` | — | — |
| Readiness probe | `GET /api/ready` | — | — |
| Worker stats | `GET /api/workers` | — | — |

`GET /api/workers` returns the three configured background-worker slots
(`hebbian`, `contradict`, and `confidence`). Each retains the existing numeric
`state` and telemetry counters for compatibility and also includes an additive
symbolic `status` (`active`, `idle`, `dormant`, `stopped`, `disabled`, or
`unknown`) plus `enabled`. Numeric `state: 0` can mean active or disabled, so
clients must check `enabled` first and use `status` for lifecycle state. Dormant
workers are enabled and wake when qualifying work arrives. ACT-R temporal
scoring is query-time and is not a worker entry.

---

## Cognitive Features (what makes it "think")

### Hebbian Learning
Co-activated memories have their association weights strengthened automatically. Background `HebbianWorker` processes co-activation events from an in-memory ring buffer (`ActivationLog`).

### ACT-R Scoring
The default scoring. A memory's score is its content match × confidence, and results are ordered by it ("content-first", COG-35). Association evidence — rare named entities shared with the top matches, learned Hebbian co-activation, PAS transitions — is still learned, still reported per row (`entity_boost`, `hebbian_boost`, `transition_boost`) and still injects associated memories the query did not match (with score 0, after every matched row), but it no longer changes the order except to break an exact content tie — and with a real embedder matched rows practically never tie exactly (0 in 27,000 adjacent top-10 pairs measured), so on embedder vaults it does not change their order at all; ties occur on keyword-only vaults. A row's score equals its absolute score except where a declared contradiction (0.9x demotion) or declared supersession (head raised to its chain's best score, superseded row 0.01 below it) moved it. The first N results do not depend on `limit`. The ACT-R base level is neutral for every memory. **Guaranteed:** age and access history do not change whether a memory is found, its absolute score or its relevance band, and neither does cache state, uptime or a restart — a freshly restarted server finds exactly what a long-running one does — and matched results with different content scores keep their order across other recalls and restarts. **Not guaranteed:** the order of memories whose content scores are EXACTLY equal: that tie is broken by association evidence, and the Hebbian/PAS halves read an in-memory activation log that a restart clears (a known residual, pinned by `TestContentFirst_KnownResidual_TieOrderReadsTheInMemoryLog`). Remaining ties go to the newer memory. `scoring_fusion: rrf` and `weighted_sum` keep association boosts in their score. `actr_decay` is accepted but currently inert (it WARNs once per vault); it is reserved for a planned earned-use salience term. Memories retire through `valid_until`, `muninn_evolve`/`muninn_forget`, `retention_days` or `max_engrams` — not age. `scoring_fusion: weighted_sum` keeps additive recency/decay terms.

### Bayesian Confidence

Detected and declared contradictions can lower confidence. Recalling a memory or marking it useful leaves confidence unchanged.

To adjust an existing memory in place, call [`muninn.v1.MuninnDB/AdjustConfidence`](../proto/muninn/v1/service.proto) over gRPC with a full-mode API key in `x-api-key` metadata. REST and MCP have no equivalent operation. For a simple adjustment, supply the vault and the memory's ID and omit `contradicted_by_id`.

```json
{
  "vault": "charts",
  "engram_id": "01ARZ3NDEKTSV4RRFFQ69G5FAV",
  "delta": 0.25,
  "reason": "verified chart"
}
```

The server adds the signed `delta` and clamps the result to [0, 1]. Starting at 0.5, this request returns `new_confidence` of 0.75 and preserves the ID and creation time. Repeating it raises confidence to 1.0, so check the stored value before retrying an uncertain call.

### Contradiction Detection
Background `ContradictWorker` analyzes new writes for semantic conflicts with existing memories. When detected:
- Creates `contradicts` association
- Reduces confidence of both memories
- Fires `contradiction_detected` trigger event

### Predictive Activation Signal (PAS)
Sequential activation tracking: records which memories appeared in activation N and then activation N+1 for the same vault. Builds a transition probability table.
- **TransitionWorker** — background goroutine processes transition events
- **Tiered storage** — hot tier (in-memory `sync.Map`) with periodic flush to Pebble (warm tier)
- **Retrieval integration** — Phase 4.5 boosts candidates predicted by transition patterns; Phase 2 can inject transition-predicted candidates
- **Configurable per vault** — `predictive_activation` (bool), `pas_max_injections` (0–10)

### Novelty Detection
Write-time near-duplicate detection using Jaccard similarity. When a near-duplicate is found:
- Creates a `refines` relationship
- Does NOT block the write (async, off hot path)

### Coherence Tracking
Per-vault metrics tracking memory graph health:
- Orphan ratio (memories with no associations)
- Contradiction density
- Duplication pressure
- Temporal variance
- Overall coherence score

---

## Consolidation (Background Maintenance)

Runs every 6 hours (configurable). 5-phase pipeline per vault:

| Phase | Name | What It Does |
|-------|------|-------------|
| 1 | Activation Replay | Replays recent activation patterns to reinforce Hebbian weights |
| 2 | Semantic Dedup | Finds near-duplicate memories, merges them (max 100 per run) |
| 3 | Schema Promotion | Promotes frequently-referenced concepts to schema nodes |
| 4 | Decay Acceleration | *(Disabled)* — ACT-R handles temporal scoring at query time |
| 5 | Transitive Inference | Infers new edges: if A→B and B→C, create A→C (max 1000 per run) |

---

## Lifecycle States

Memories have a state machine:

`planning` → `active` → `paused` / `blocked` → `completed` / `cancelled` → `archived`

Soft deletion hides a memory from recall. You can restore it while it remains in the vault. Soft deletion sets no recovery deadline. Permanent deletion and vault retention can still remove the memory.

Default on write: `active`

---

## Memory Types (12 built-in + free-form labels)

Auto-classified by the enrichment pipeline, or set explicitly by the caller.

| Type | Enum | Description |
|------|------|-------------|
| `fact` | 0 | Factual information, data points |
| `decision` | 1 | Choices made with rationale |
| `observation` | 2 | Something noticed, insights |
| `preference` | 3 | Opinions, personal choices |
| `issue` | 4 | Bugs, problems, defects |
| `task` | 5 | Action items, to-dos |
| `procedure` | 6 | How-to, workflows, processes |
| `event` | 7 | Something that happened, temporal |
| `goal` | 8 | Objectives, targets, intentions |
| `constraint` | 9 | Rules, limitations, requirements |
| `identity` | 10 | About a person, role, entity |
| `reference` | 11 | Documentation, specifications |

In addition to the enum, each memory can have a free-form **TypeLabel** (e.g. `architectural_decision`, `coding_pattern`, `meeting_note`). The enum provides structured filtering; the label provides specificity. Both are set automatically by the enrichment pipeline or provided by the caller at write time.

Backward compatible: `bugfix` is accepted as an alias for `issue`.

---

## Multi-Tenancy (Vaults)

- Every operation is scoped to a **vault** (namespace)
- Default vault: `"default"`
- Each vault has its own workspace prefix (8-byte key prefix in Pebble)
- Vaults are isolated: memories, associations, indexes, coherence, PAS transitions

### Per-Vault Plasticity Config
Every cognitive behavior is tunable per vault:

| Setting | Default | Range | Description |
|---------|---------|-------|-------------|
| `preset` | `"default"` | default/reference/scratchpad/knowledge-graph/working | Base behavior template |
| `hebbian_enabled` | true | bool | Hebbian co-activation learning. Governs the WHOLE loop (COG-32): weight updates, association decay, **and** the read-side phase-4 boost during recall. `false` means recall is never scored by association weights. |
| `temporal_enabled` | true | bool | Accepted and stored, but no runtime path reads it — changing it has no effect (temporal decay is not switched by this flag) |
| `auto_link_neighbors` | true | bool | Accepted and stored, but no runtime path reads it — changing it has no effect |
| `hop_depth` | 2 | 0–8 | BFS traversal depth. Accepted and stored, but Phase 5 emits nothing on real corpora (#801), so this value does not currently change any recall result |
| `semantic_weight` | 0.6 | 0–1 | Vector similarity weight |
| `fts_weight` | 0.3 | 0–1 | BM25 full-text weight |
| `relevance_floor` | 0.05 | 0–1 | Accepted and stored, but no runtime path reads it — changing it has no effect |
| `temporal_halflife` | 30 | days | Accepted and stored, but no runtime path reads it — changing it has no effect |
| `traversal_profile` | auto | string | Default traversal profile |
| `actr_decay` | 0.5 | 0.01–2.0 | ACT-R power-law exponent — currently inert in recall scoring (WARNs once per vault when set) |
| `actr_heb_scale` | 4.0 | 0–50 | Hebbian amplifier in ACT-R |
| `experimental_cgdn` | false | bool | Enable experimental CGDN scorer. Accepted and stored, but the scorer is inert at any positive activation threshold (#768), so on the surface default (0.5) it returns nothing — see below |
| `predictive_activation` | true | bool | Enable PAS |
| `pas_max_injections` | 5 | 0–10 | Max PAS candidates to inject |
| `behavior_mode` | `"autonomous"` | autonomous/prompted/selective/custom | How the AI should use memory (see below) |
| `behavior_instructions` | `""` | string | Custom instructions for "custom" mode |
| `multi_user` | false | bool | Vault is shared by multiple users/agents: guide + recall hints steer clients to per-user scoped recall; `muninn_where_left_off`/`muninn_session` are flagged vault-global (admin/audit) |
| `inline_enrichment` | `"caller_preferred"` | caller_only/caller_preferred/background_only/disabled | How inline vs background enrichment interact (see below) |
| `enrichment_enabled` | true | bool | Kill switch for all enrichment on this vault |
| `max_engrams` | 0 (unlimited) | int | Auto-prune when exceeded |
| `retention_days` | 0 (unlimited) | float | Auto-prune older than N days |

### Presets
- **default** — balanced, all features on, autonomous behavior
- **reference** — long-term knowledge, strong Hebbian, autonomous behavior
- **scratchpad** — no Hebbian, PAS off, selective behavior (no recency bias in recall: pair with `retention_days` or `valid_until` for short-lived notes)
- **working** — default cognition (Hebbian + PAS on) with 7-day auto-eviction and selective behavior; for shared workflow scratch vaults, pair with `multi_user` (RFC #597)
- **knowledge-graph** — deep traversal (4 hops — inert today, #801), strong Hebbian (8.0 scale), autonomous behavior

### Behavior Modes (How the AI Uses Memory)

Configurable per vault. Controls what the `muninn_guide` tool tells AI agents about when and how to use memory.

| Mode | Description |
|------|-------------|
| **autonomous** (recommended) | AI remembers proactively — decisions, preferences, errors, context. Recalls before every task. |
| **prompted** | AI only stores memories when the user explicitly asks. Recalls only when asked. |
| **selective** | Auto-remembers decisions and errors. Other memories only when asked. |
| **custom** | Free-form `behavior_instructions` text injected into the guide verbatim. |

Set during `muninn init` (wizard step), via web UI, or via REST admin API (`PUT /api/admin/vault/{name}/plasticity`).

---

## MCP Guide (AI Onboarding)

When an AI agent first connects via MCP, it can call `muninn_guide` to receive vault-aware usage instructions. The guide includes:

- **Memory strategy** based on the vault's behavior mode
- **Available tools** with "when to use" guidance
- **Vault configuration summary** (which features are enabled)
- **Quick-start tips** for effective memory use

This is what makes MuninnDB plug-and-play — the AI doesn't need pre-configured instructions about how to use memory. It asks the database, and the database tells it.

The guide also teaches **atomic memory writing** — each memory should capture one concept, one decision, or one fact. This produces sharper embeddings, better associations, and more accurate contradiction detection.

---

## Inline Enrichment (Caller-Side)

The calling LLM already has full conversation context when it decides to remember something. Rather than running a separate background LLM to guess at entities, summaries, and types, MuninnDB lets the caller provide this data directly at write time.

### Optional fields on `muninn_remember` / `muninn_remember_batch`:
- **summary** — one-line summary (skips background summarization)
- **entities** — `[{"name": "PostgreSQL", "type": "database"}]` (skips entity extraction)
- **relationships** — `[{"target_id": "01ABC...", "relation": "depends_on", "weight": 0.9}]`.
  On a write that creates a memory, a `supersedes` relationship is a declaration, not only an
  edge: it does what `muninn_link(relation="supersedes")` does — the target is retired from
  present-tense recall, atomically with the write — and the write is refused (nothing stored)
  if the target is missing, forgotten, or already has a successor (the error names the current
  version), or if the credential is append-mode.
- **type** / **type_label** — memory classification

### Inline Enrichment Modes (per vault)

| Mode | Behavior |
|------|----------|
| **caller_preferred** (default) | Use caller-provided fields; run background enrichment only for missing fields |
| **caller_only** | Trust the caller entirely; skip background enrichment when caller provides data |
| **background_only** | Ignore caller enrichment fields; always run background pipeline (legacy) |
| **disabled** | No enrichment at all |

### Why this matters
- **Better quality** — the calling LLM has the conversation context the background LLM doesn't
- **Zero extra cost** — no additional LLM API calls
- **Zero latency** — enrichment happens inline with the write
- **Graceful degradation** — if the AI provides nothing, background enrichment still works

---

## Background Enrichment Pipeline

When the enrich plugin is active, a modular 4-stage pipeline runs asynchronously after writes:

| Stage | What It Does | Config Flag |
|-------|-------------|-------------|
| **Summarization** | Generates a concise summary | `enrich_summary` |
| **Entity Extraction** | Extracts people, tools, projects, etc. | `enrich_entities` |
| **Relationship Detection** | Detects typed relationships between entities | `enrich_relationships` |
| **Classification** | Maps content to one of 12 memory types + free-form label | `enrich_classification` |

### Enrichment Modes

| Mode | LLM Calls | What It Produces |
|------|-----------|-----------------|
| **full** (default) | All 4 stages | Summary, entities, relationships, classification |
| **light** | 1 stage only | Summary + key points (minimal cost) |

Set `enrich_mode` and the stage flags in `plugin_config.json`. They also apply when `MUNINN_ENRICH_URL` sets the provider. The startup log lists the enabled stages. Light mode permits only summarization. An explicit `false` disables a stage even in light mode. Relationship detection requires entity extraction in the same run. The pipeline skips stages when the caller already supplied their data.

A `PUT /api/admin/plugin-config` preserves omitted settings and applies stage changes to the next enrichment. Restart the server to change providers. Enabling a stage does not repeat completed background work. Replay defaults to enabled stages. External agents can still request candidates for any stage.

---

## Authentication

- **API Keys** — Bearer token per vault, created via admin API
- **Admin Sessions** — session cookie for admin endpoints
- **Vault visibility** — fail-closed by default (require key unless explicitly public)
- **Cluster auth** — separate auth for inter-node communication

---

## Admin Operations

All via `POST/GET/PUT/DELETE /api/admin/*` (require admin session):

- API key management (create, list, revoke)
- Vault config (set visibility, plasticity)
- Change admin password
- Vault lifecycle: delete, clear, clone, merge, export, import, reindex FTS
- Plugin management (list, configure, embed status)
- Online backup (Pebble checkpoint)
- Consolidation trigger (`POST /api/consolidation/run`)

---

## Clustering

### Architecture: Cortex/Lobe Model
- **Cortex** — leader node, handles writes, runs cognitive workers
- **Lobe** — follower node, handles reads, streams WAL from Cortex
- **Sentinel** — monitors cluster health
- **Observer** — read-only node

### Capabilities
- Leader election with quorum
- WAL streaming replication (MOL — MuninnDB Operation Log)
- Automatic failover (`POST /api/admin/cluster/failover`)
- Node add/remove
- TLS certificate rotation
- Cognitive consistency checking across nodes
- Cognitive effect forwarding (Lobe → Cortex)

### Cluster Admin Endpoints
- Enable/disable cluster mode
- Add/remove nodes
- Test node connectivity
- View cluster events (SSE)
- Regenerate cluster token
- Update cluster settings

---

## Storage Engine

### Pebble (LSM key-value store)
- RocksDB-compatible, written in Go (by CockroachDB)
- L1 in-memory cache for hot engrams (LRU, vault-scoped)
- Batch iterator optimization for multi-get (sorted forward seeks)

### ERF v2 (Engram Record Format)
- Binary format with separate key prefixes:
  - `0x01` — content key
  - `0x02` — metadata key (100-byte fixed, for fast reads without content)
  - `0x18` — embedding key (separated to avoid loading large vectors unnecessarily)
  - `0x19` — TypeLabel tagged extension field (free-form memory type label)

### WAL/MOL (Write-Ahead Log)
- MuninnDB Operation Log for crash recovery
- Numerical sequence sorting for correct replay order
- Used for replication streaming in cluster mode

### Indexes
- **HNSW** — per-vault vector similarity index (Hierarchical Navigable Small World graph)
- **BM25 FTS** — full-text search with TF-IDF scoring
- **Adjacency graph** — in-memory association graph for Hebbian lookups

---

## Plugin System

### Embedding Plugins (8 providers)
- **Local** (bundled, default) — offline, no API key, no setup required
- **Ollama** — self-hosted LLM embedding
- **OpenAI** — OpenAI embedding API
- **Voyage** — Voyage AI embedding
- **Cohere** — Cohere embed-v3/v4, multilingual
- **Google** — Gemini text-embedding-004
- **Jina** — Jina embeddings-v3, code + multilingual
- **Mistral** — Mistral embed
- Supports 384, 768, 1536 dimensions

### Enrichment Plugins
- **Ollama** — self-hosted LLM enrichment
- **OpenAI** — OpenAI enrichment
- **Anthropic** — Claude-based enrichment
- 4-stage pipeline per engram: entity extraction, relationship extraction, classification, summarization
- Retroactive processor for backfilling existing memories
- Health checking with automatic unhealthy detection
- Modular: each stage can be individually enabled/disabled

---

## Observability

- Prometheus metrics endpoint
- Structured logging (slog)
- Per-request tracing with request IDs
- Worker stats endpoint (`GET /api/workers`)
- Coherence scores in stats response
- Rate limiting (global + per-IP, configurable via env vars)

---

## Web UI

Built-in admin web UI served at the REST port root. Provides visual management of vaults, memories, and configuration.

---

## MCP Tool Summary (35 tools)

For quick reference, these are the MCP tools available to AI agents:

1. `muninn_remember` — store a memory
2. `muninn_remember_batch` — store multiple memories at once (max 50)
3. `muninn_recall` — semantic search with modes and profiles. Pass the text as `query` (one string) or `context` (array of phrases, or a bare string); at least one is required, and both together are combined (MCP only — REST/MBP still take `context`)
4. `muninn_read` — fetch by ID
5. `muninn_forget` — soft-delete
6. `muninn_link` — create/strengthen association
7. `muninn_contradictions` — check for contradictions
8. `muninn_status` — memory count plus a derived `health`: `good` only when the embedder is up (or not yet exercised) and no cognitive worker is erroring/stopped, else `degraded` with `health_reasons`; also `embedder.state`, per-worker state and last-run age, `embeddings_pending` during a backfill, and `enrichment_mode`
9. `muninn_guide` — get vault-aware usage instructions (call on first connect)
10. `muninn_evolve` — update a memory (archive old version)
11. `muninn_consolidate` — merge N memories into 1
12. `muninn_session` — recent activity since a timestamp: live writes newest first (paged via `limit`/`offset`, with `total`, `returned`, `truncated`; forgotten/superseded memories excluded) and `activations`, the count of recalls with at least one result in the window (recall records are kept 90 days)
13. `muninn_decide` — record a decision with rationale
14. `muninn_restore` — recover a soft-deleted memory
15. `muninn_traverse` — BFS graph exploration
16. `muninn_explain` — score breakdown for debugging
17. `muninn_state` — change lifecycle state
18. `muninn_list_deleted` — list recoverable deletions
19. `muninn_retry_enrich` — re-queue for plugin enrichment
20. `muninn_remember_tree` — write an entire nested hierarchy as linked engrams; returns root_id and node_map. See [docs/hierarchical-memory.md](hierarchical-memory.md)
21. `muninn_recall_tree` — retrieve the complete, ordered hierarchy rooted at a given engram ID. See [docs/hierarchical-memory.md](hierarchical-memory.md)
22. `muninn_add_child` — append or insert a single child node into an existing tree without resending the whole structure. See [docs/hierarchical-memory.md](hierarchical-memory.md)
23. `muninn_entities` — list all entities in a vault sorted by mention count; optional state filter (active, deprecated, merged, resolved). See [docs/entity-graph.md](entity-graph.md)
24. `muninn_entity` — full aggregate view of one named entity: metadata, engrams mentioning it, relationships, and co-occurring entities. See [docs/entity-graph.md](entity-graph.md)
25. `muninn_entity_clusters` — co-occurrence cluster discovery; returns entity pairs that frequently appear together, sorted by count. See [docs/entity-graph.md](entity-graph.md)
26. `muninn_entity_state` — set the lifecycle state of a named entity (active, deprecated, merged, resolved); use merged_into when state=merged. See [docs/entity-graph.md](entity-graph.md)
27. `muninn_entity_timeline` — chronological view of an entity's evolution: all engrams mentioning it sorted oldest-first. See [docs/entity-graph.md](entity-graph.md)
28. `muninn_find_by_entity` — fast reverse-index lookup returning all memories that mention a given entity; O(matches). See [docs/entity-graph.md](entity-graph.md)
29. `muninn_similar_entities` — trigram duplicate detection; returns pairs of entity names above a similarity threshold (default 0.85). See [docs/entity-graph.md](entity-graph.md)
30. `muninn_merge_entity` — merge entity_a into canonical entity_b: relinks all engrams, marks entity_a as merged; supports dry_run. See [docs/entity-graph.md](entity-graph.md)
31. `muninn_export_graph` — export the entity relationship graph as JSON-LD (default) or GraphML for visualisation or external analysis. See [docs/entity-graph.md](entity-graph.md)
32. `muninn_feedback` — explicit feedback on a retrieved engram. `useful=true` counts as an access (access count and last-access time, as a read by id would); `useful=false` currently has no effect. It does not change recall ranking weights or confidence: the per-vault weight update it also records is a mathematical no-op that nothing outside `internal/scoring` reads (pinned by `internal/scoring/deadloop_characterization_test.go`).
33. `muninn_provenance` — full audit trail for an engram: who wrote it, what changed, and why. Implementation: internal/provenance/
34. `muninn_replay_enrichment` — re-run the enrichment pipeline delta on one or more engrams that are missing specific stages (entities, relationships, classification, summary); supports dry_run
35. `muninn_where_left_off` — most recently accessed memories for session context; uses the 0x22 LastAccess index for O(limit) performance regardless of vault size
