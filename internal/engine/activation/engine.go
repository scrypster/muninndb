package activation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/scrypster/muninndb/internal/embedlane"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/rankorder"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/types"
)

// DefaultWeights for composite scoring.
type DefaultWeights struct {
	SemanticSimilarity float32
	FullTextRelevance  float32
	DecayFactor        float32
	HebbianBoost       float32
	AccessFrequency    float32
	Recency            float32
	// ACT-R mode: when true, the engine uses ACT-R base-level + Hebbian scoring
	// instead of the additive weighted sum. This is the recommended production default.
	// See computeACTR() for the formula (Anderson 1993).
	UseACTR      bool
	ACTRDecay    float32 // power-law exponent d (default 0.5)
	ACTRHebScale float32 // Hebbian amplifier inside softplus (default 4.0)
}

// Weights is an optional client override.
type Weights struct {
	SemanticSimilarity float32
	FullTextRelevance  float32
	// SemanticBaseline is the COG-26 anisotropy noise floor b for the query
	// embed model, resolved by the caller from the per-embedder registry
	// (internal/plugin/embed/baseline.go) or a per-vault plasticity override.
	// 0 (the zero value, and the default for direct/library callers who don't
	// set it) is the identity transform — semCal == raw cosine, unchanged
	// pre-COG-26 behavior. Only the root engine resolves and sets a nonzero
	// value for calibrated models.
	SemanticBaseline float32
	// SemanticFloorDisabled records that SemanticBaseline is 0 BECAUSE the
	// vault's operator explicitly set `semantic_floor: 0` (the documented way
	// to disable the COG-26 floor), not because the model has no calibrated
	// baseline. Set only by the root engine's baseline resolution; changes no
	// scoring math (b=0 is the identity transform either way) — it exists so
	// the relevance-band phase reports the true cause
	// (semantic_floor_disabled vs no_model_baseline, G6 refute of #773,
	// finding 3).
	SemanticFloorDisabled bool
	DecayFactor           float32
	HebbianBoost          float32
	AccessFrequency       float32
	Recency               float32
	// CGDN mode: set UseCGDN=true to enable Cognitive-Gated Divisive Normalization.
	UseCGDN   bool
	CGDNAlpha float32 // Ebbinghaus gate exponent (0 → default 1.5)
	CGDNBeta  float32 // Hebbian gate exponent (0 → default 0.5)
	CGDNPower float32 // divisive normalization power (0 → default 2.0)
	// ACT-R mode: set UseACTR=true to enable ACT-R base-level + Hebbian scoring.
	// This is the recommended mode: resolves decay-vs-Hebbian tension, deterministic,
	// total recall (no stored state mutation), grounded in 30+ years of cognitive science.
	UseACTR   bool
	ACTRDecay float32 // power-law decay exponent d (0 → default 0.5)
	// ACTRHebScale is the Hebbian amplifier inside softplus. It is a POINTER
	// because 0 is a MEANINGFUL value — "apply no cognitive boost at all" — and
	// the auth layer already admits it (`PlasticityConfig.ACTRHebScale` is a
	// *float64 clamped to [0, 50]). With a plain float32 the zero value was
	// indistinguishable from unset and was silently substituted with 4.0: an
	// operator who configured `actr_heb_scale: 0` got the default, in the hot
	// path, with no warning. That is principle #1 violated, and it made the
	// documented kill switch a no-op.
	//
	// nil = unset → DefaultACTRHebScale. Non-nil is honored exactly, including 0.
	// NOTE this scales BOTH hebbianBoost and transitionBoost (see computeACTR),
	// so 0 is "no cognitive boost", NOT "no Hebbian" — the per-mechanism
	// ablation is HebbianEnabled / PASEnabled (COG-32).
	ACTRHebScale *float32
	DisableACTR  bool // when true, force legacy weighted-sum scoring (overrides UseACTR)
	// RRF fusion mode: when true, use Phase 3 RRF scores directly as the scoring
	// basis in Phase 6, bypassing ACT-R/CGDN/weighted-sum recomputation.
	// Rank-based and scale-invariant (Cormack et al. 2009). Cognitive boosts
	// (Hebbian, PAS transition, confidence) are applied after fusion.
	UseRRFFusion bool
}

type resolvedWeights struct {
	SemanticSimilarity float64
	FullTextRelevance  float64
	// SemanticBaseline is COG-26's resolved b; see Weights.SemanticBaseline.
	SemanticBaseline float64
	// SemanticFloorDisabled — see Weights.SemanticFloorDisabled.
	SemanticFloorDisabled bool
	DecayFactor           float64
	HebbianBoost          float64
	AccessFrequency       float64
	Recency               float64

	// CGDN: Cognitive-Gated Divisive Normalization (Carandini & Heeger 2012).
	// When UseCGDN=true, replaces the additive weighted sum with:
	//   g(d) = Ebbinghaus^Alpha * max(Hebbian, ε)^Beta  [cognitive gate]
	//   a(d) = (w_vec*semantic + w_fts*fts) * g(d)       [gated content]
	//   R(d) = a(d)^Power / (σ^Power + Σ a(j)^Power)     [divisive normalization]
	// This replicates lateral inhibition in hippocampal retrieval networks where
	// PFC inhibitory control (the gate) suppresses contextually stale candidates
	// so that FTS/semantic signal cannot override temporal decay.
	UseCGDN   bool
	CGDNAlpha float64 // exponent on Ebbinghaus decay in the gate (default 1.5)
	CGDNBeta  float64 // exponent on Hebbian boost in the gate (default 0.5)
	CGDNPower float64 // exponent n in divisive normalization (default 2.0)

	// ACT-R: Adaptive Control of Thought-Rational scoring (Anderson, 1993).
	// When UseACTR=true, replaces the additive weighted sum with:
	//   B(M) = ln(n+1) - d * ln(max(ageDays,ageFloor) / (n+1))  [base-level activation]
	//   Score = ContentMatch × softplus(B(M) + scale×Hebbian) × Confidence
	//
	// This resolves the decay-vs-Hebbian tension: both are ADDITIVE inside softplus.
	// Fresh memories: high B(M) → high score; Old memories + Hebbian link: low B(M)
	// rescued by Hebbian → moderate score; Old memories no link: low B(M) → suppressed.
	// TOTAL RECALL: no background worker degrades stored state. Time is query-time only.
	UseACTR      bool
	ACTRDecay    float64 // power-law decay exponent d (default 0.5 per Anderson 1993)
	ACTRHebScale float64 // Hebbian scaling factor inside softplus (default 4.0)

	// RRF fusion: when UseRRFFusion=true, Phase 6 uses the Phase 3 RRF score
	// directly as the scoring basis. Cognitive boosts (Hebbian, transition,
	// confidence) are applied multiplicatively after fusion.
	// This is rank-based and scale-invariant — robust to score scale mismatches.
	UseRRFFusion bool
}

// Filter is a query filter applied in Phase 6.
type Filter struct {
	Field string
	Op    string
	Value interface{}
}

// ScoredID is a search result from an index.
type ScoredID struct {
	ID    storage.ULID
	Score float64
}

// ScoreComponents breaks down how a score was computed.
type ScoreComponents struct {
	SemanticSimilarity float64
	// SemanticSimilarityRaw is the uncalibrated cosine similarity — the value
	// SemanticSimilarity would be if no COG-26 baseline rescale were applied
	// (rescaleSemantic(vectorScore, 0) == vectorScore). This is the honesty
	// backstop the COG-26 design named but never wired up: an operator
	// debugging a wrongly-abstained match needs to see the raw cosine (e.g.
	// 0.59, a genuine signal) alongside the calibrated value that made it
	// abstain (e.g. 0.07), or the floor is unauditable. Always populated
	// alongside SemanticSimilarity at every site that sets it.
	SemanticSimilarityRaw float64
	// FullTextRelevance is an absolute, query-calibrated IDF-weighted coverage
	// score in [0,1] straight from fts.Index.Search (COG-24, issue #711) — the
	// fraction of the query's IDF mass this engram covers. It is NOT a
	// normalized raw BM25 score; corpus-absent query terms are charged the
	// corpus's maximum-rarity IDF, so a query with no real overlap scores low
	// here regardless of what else matched.
	FullTextRelevance float64
	// ContentMatch is the aboutness term the whole pipeline is built around:
	// w_sem*semCal + w_fts*ftsCoverage, in [0,1], BEFORE the ACT-R contextual
	// prior, before per-query normalization, and before Confidence. It is the
	// only reported number that answers "is this memory about the query" on an
	// absolute scale comparable across queries.
	//
	// It is reported because it is the quantity the relevance calibration is
	// actually stated on — COG-26 derived b=0.520 by putting the measured
	// out-of-domain noise ceiling at ContentMatch 0.095, just under a 0.1 gate.
	// Without this field a caller cannot check that claim, and cannot tell a
	// weak hit that recency promoted from a strong one.
	ContentMatch float64
	// ContentMatchFloored records that ContentMatch above is NOT this row's
	// measured aboutness: the COG-5 S1 tag-match floor replaced a lower measured
	// value because an explicit tag filter named this row. Set ONLY by
	// computeACTR (the one producer that applies the floor — computeComponents
	// applies no floor, so CGDN/weighted-sum rows never carry it, and the RRF
	// path builds its components literal without it). admissionOf reads it so
	// the filter_match classification tracks the REASON a row was admitted, not
	// where the floored arithmetic happens to land relative to the threshold —
	// tagMatchFloor (0.1) numerically equals the COG-6 ACT-R default gate, so a
	// fresh confidence-1.0 floored row lands EXACTLY ON that boundary (G6
	// refute of #773, finding 1). Never on the wire.
	ContentMatchFloored bool
	// AbsoluteScore is Raw before the per-query 1/maxRaw rescale, clamped to
	// [0,1] and multiplied by Confidence. Unlike Final it is not relative to
	// the rest of THIS query's candidate set, so it is comparable across
	// queries: 0.9 means the same thing on a good query and a garbage one,
	// which Final does not (the argmax of any saturated query is exactly 1.0).
	AbsoluteScore   float64
	DecayFactor     float64
	HebbianBoost    float64
	TransitionBoost float64
	// EntityBoost is the post-pipeline spread-activation evidence from the
	// entity boost phase (rarity-weighted, capped). Zero when the result shares
	// no rare entity with a seed. Under content-first order (COG-35) it is an
	// ANNOTATION — evidence that the row is associated with the matches — and
	// changes neither Score nor order except to break an exact content tie; an
	// injected row's Score is 0. On rrf/weighted_sum/CGDN it is still added to
	// Score, and an injected row's Score equals it (issue #569).
	EntityBoost     float64
	AccessFrequency float64
	Recency         float64
	Confidence      float64
	Raw             float64
	Final           float64
}

// AssocEntity is one rare named entity an entity-boost INJECTED row shares
// with injecting seeds — the evidence the COG-35 `associated` channel names.
// Weight is that entity's rarity-weighted contribution; Seeds are the seeds
// carrying it, in rank order.
type AssocEntity struct {
	Name   string
	Weight float64
	Seeds  []storage.ULID
}

// ScoredEngram is one activation result.
type ScoredEngram struct {
	// AssocEntities is set only on a row the entity boost INJECTED (it
	// matched nothing itself): the shared entities and the seeds they came
	// through, so the engine can say WHY the row is associated.
	AssocEntities []AssocEntity

	Engram      *storage.Engram
	Score       float64
	Components  ScoreComponents
	Why         string
	HopPath     []storage.ULID
	HopConcepts []string
	Dormant     bool

	// SupersededBy / CurrentVersion are set by the engine's supersedes-aware
	// recall phase (applySupersession) on a result that is superseded by a newer
	// active engram. SupersededBy is the immediate superseder; CurrentVersion is
	// the chain head (the fact to consult now). Both zero when not superseded.
	// They let recall surface "this is stale — current is X" without the caller
	// opting into annotations or making a second call.
	SupersededBy   storage.ULID
	CurrentVersion storage.ULID

	// VersionCluster / ClusterSize / NewestOfCluster / PossiblySupersededBy are
	// set by the heuristic currency phase (applyCurrency, engine_currency.go) —
	// an ADVISORY signal distinct from the authoritative SupersededBy above.
	// VersionCluster is a stable cluster key shared by all members of a detected
	// same-version cluster; ClusterSize is that cluster's member count;
	// NewestOfCluster marks the crown (newest non-future EffectiveValidFrom);
	// PossiblySupersededBy points an older member at the crown. All zero when
	// the result is not in a detected cluster. Unlike SupersededBy, these are
	// inferred, not asserted — see COG-25 (advisory-only, never authoritative).
	VersionCluster       string
	ClusterSize          int
	NewestOfCluster      bool
	PossiblySupersededBy storage.ULID

	// SubstitutedFor / SubstitutionBasis / ChainTruncated / HeadNotIndexedYet
	// are set by COG-28 version-head substitution (#763,
	// engine_version_head.go) on a row that was INJECTED because the query's
	// evidence reached a superseded predecessor of this engram's declared
	// chain rather than this engram itself.
	//
	// SubstitutedFor names that predecessor — the evidence source. It is zero
	// on a row that earned its own place at its own score. It is SET in two
	// cases: an injected head (this row's own wording did not clear the gate;
	// Components are the predecessor's measurements) and a raised head (this
	// row matched on its own but the predecessor matched harder; Score is the
	// predecessor's Final while Components remain this row's own). The Why
	// clause distinguishes the two.
	//
	// SubstitutionBasis is the predecessor's MEASURED evidence against this
	// query, and Components carries the same values. They are the real
	// measurements that admitted this row, never this engram's own aboutness —
	// which is why the attribution is mandatory rather than optional (design
	// §5.4). nil on non-substituted rows.
	//
	// ChainTruncated marks a walk that hit the chain walk limit (the vault's
	// retired count + supersessionMaxDepth, engine_supersession.go): the
	// injected row is the deepest node within the limit and may not be the
	// chain's true terminus. A chain of retired (evolve/consolidate)
	// intermediates cannot reach it; a chain through active nodes can. HeadNotIndexedYet marks an injected head with no stored
	// embedding — "not indexed yet" rather than "not relevant", the
	// loud-degradation doctrine applied to the fresh-evolve window.
	SubstitutedFor    storage.ULID
	SubstitutionBasis *ScoreComponents
	ChainTruncated    bool
	HeadNotIndexedYet bool

	// Admission records HOW this row entered the response — see the Admission
	// type in relevance.go. Set by Run's scoring paths; the ZERO VALUE
	// (AdmissionInjected) is what an engine-layer injector's fresh literal
	// gets, which is correct: those rows carry no phase-6 measurement.
	// Read by the #773 relevance-band phase. Never on the wire.
	Admission Admission

	// UnresolvedContradiction is set by COG-29 contradiction honesty (#764,
	// engine_contradiction.go) on a row joined to another memory by an
	// UNRESOLVED, DECLARED `contradicts` edge. It is ASSERTED — an agent said
	// these two disagree — and it means this row must not be read as the
	// answer without checking the annotation: its score is demoted 10% below
	// its earned value, and the response stays score-ordered. nil on every
	// row not in a live conflict.
	UnresolvedContradiction *ContradictionConflict
}

// ContradictionConflict is the per-row COG-29 payload: which memory this one
// is declared to contradict, and enough context for an agent to act on it
// without a second call.
type ContradictionConflict struct {
	// With is the partner's ULID; WithConcept its concept (empty when the
	// partner's concept could not be resolved — never guessed at).
	With        storage.ULID
	WithConcept string
	// Side is "asserted" when this row is the SOURCE of the contradicts edge
	// (this memory was declared to contradict the other) and "challenged"
	// when it is the target.
	Side string
	// DeclaredAt is when the edge was written. Zero means UNKNOWN (a legacy
	// edge with no stamp) and must be rendered as absent, never as an instant.
	DeclaredAt time.Time
	// PartnerInResults reports whether the partner is also in this response.
	// When false the partner was live and visible but did not match the query
	// — it is named, not injected: neither side of an unresolved conflict is
	// known to be right, so a conflict must never LIFT content into a result
	// set it did not earn.
	PartnerInResults bool
	// ClusterSize is the number of mutually-conflicting rows this row belongs
	// to (2 for an ordinary pair). ClusterTruncated marks a cluster larger
	// than the per-query cap, whose remaining members are not enumerated.
	ClusterSize      int
	ClusterTruncated bool
}

// EngramFilter is a post-retrieval predicate applied as the final activation step.
// Implemented by *query.Filter; any caller can implement this for custom filtering.
type EngramFilter interface {
	Match(*storage.Engram) bool
}

// ActivateRequest is the internal activation request form.
type ActivateRequest struct {
	VaultID          uint32
	VaultPrefix      [8]byte // if set, used directly instead of VaultID
	Context          []string
	Embedding        []float32
	Threshold        float64
	ThresholdSet     bool
	MaxResults       int
	HopDepth         int
	IncludeWhy       bool
	Weights          *Weights
	Filters          []Filter
	ReadOnly         bool         // when true, skip all write side-effects (observe mode)
	Profile          string       // traversal profile override: "default"|"causal"|"confirmatory"|"adversarial"|"structural"
	VaultDefault     string       // vault Plasticity default profile (set by engine.go, not by callers)
	StructuredFilter EngramFilter // applied as final post-retrieval predicate
	// CandidatesPerIndex overrides the per-index candidate pool size for phase2.
	// Zero means fall back to 30.
	CandidatesPerIndex int
	// DeferTruncation asks phase 6 to return EVERY row that cleared the gate
	// instead of cutting at MaxResults, because the caller cuts once, after its
	// own post-pipeline phases (internal/engine.activateCore). Honoured only on
	// a content-first response (COG-35): there a row's rank is a function of
	// its own content score, so the first N rows are the same whatever the cut
	// — but only if nothing downstream ever sees a list that was cut at
	// `limit` first. Before COG-35 phase 6 cut at `limit` and the entity boost
	// then lifted rows from inside that cut only, so a row past the cut was
	// re-entered as a content-less injection or not at all, and the first ten
	// rows of limit=100 differed from limit=10. rrf / weighted_sum / CGDN keep
	// the phase-6 cut (their boosted order is unchanged, deliberately). The
	// activation log still records only the first MaxResults rows.
	DeferTruncation bool
	// HebbianEnabled gates the PHASE 4 read-side Hebbian boost, symmetrically
	// with the way PASEnabled gates phase 4.5 (COG-32). Set by the engine from
	// the vault's resolved PlasticityConfig, which already gates Hebbian
	// LEARNING submission and association DECAY on the same flag. Before #779
	// the read side was unconditional, so a `scratchpad` vault
	// (hebbian_enabled:false, assoc_decay_factor:0) was scored by edges it
	// would never update and never decay.
	//
	// DIRECT activation callers (tests, cmd/bench, anything constructing an
	// ActivateRequest by hand) get the zero value, i.e. NO Hebbian boost. That
	// is deliberate: a bool that defaults to "on" cannot express "off", and the
	// pipeline's only production constructor (internal/engine.Activate) always
	// sets it — pinned by TestActivateRequest_WiresHebbianEnabledFromPlasticity.
	HebbianEnabled bool
	// PAS: Predictive Activation Signal — sequential transition tracking.
	PASEnabled       bool // when true, inject transition candidates in Phase 2
	PASMaxInjections int  // max transition candidates to inject (0 = default 5)
	// ExcludeUntrusted: when true, engrams with TrustUntrusted (0x04) are silently
	// excluded from activation results. Set by the engine from vault PlasticityConfig.
	ExcludeUntrusted bool
	// ExcludeTags: candidates carrying any of these tags are dropped from recall
	// RANKING (activation results) before scoring. Ranking-only — direct-id and
	// as_of-by-id reads bypass activation and are unaffected, and the engram
	// still counts toward the vault. Set by the engine from vault
	// PlasticityConfig (#713). An explicit per-request tags_all/tags_any naming
	// an excluded tag overrides the standing exclude for that request (caller
	// intent wins). nil/empty = no exclusion (identity: unchanged behavior).
	ExcludeTags []string
	// CallerOwner is the ownership-lease identity of the recall caller. Engrams
	// held by a live lease owned by someone else are hidden (work-queue checkout),
	// unless IncludeLeased is set. Empty means the caller owns no leases.
	CallerOwner string
	// IncludeLeased disables lease-based visibility filtering (admin/debugging).
	IncludeLeased bool
	// AsOf, when set, gates results by the full valid-time interval check
	// [ValidFrom, ValidUntil) at T ("what was true at T"). Nil = the default
	// gate: drop only engrams whose closed ValidUntil <= now; a future
	// ValidFrom is deliberately NOT hidden (hiding a just-stored future fact
	// until a clock ticks kills trust).
	AsOf *time.Time
	// IncludeInvalid disables the valid-time gate entirely (show history).
	IncludeInvalid bool
	// EmbedBudgetFraction bounds how much of the CALLER's remaining context
	// deadline phase1's embed call may consume, as a fraction in (0, 1].
	// Zero (the common case — direct callers never set this) uses
	// defaultEmbedBudgetFraction. This exists so a hung/slow embed backend
	// cannot consume the entire caller deadline and leave no time for the
	// BM25-only fallback (#658): the budget is a FRACTION of whatever
	// deadline the caller supplied, not a fixed duration, since a fixed
	// timeout tuned for one deployment's embedder latency would be wrong for
	// every other deployment's request budget. Ignored when ctx carries no
	// deadline at all (nothing to divide, and no fallback to protect).
	EmbedBudgetFraction float64
}

// Semantic-degradation reasons (ActivateResult.SemanticDegradedReason).
const (
	// DegradedEmbedTimeout: the query embed did not arrive within the embed
	// budget — the embedder's lane was busy (e.g. a backfill batch) or the
	// embedder was slow. A capacity condition, not a broken backend.
	DegradedEmbedTimeout = "embed_timeout"
	// DegradedEmbedUnavailable: the embed call failed outright (backend
	// unreachable, provider error).
	DegradedEmbedUnavailable = "embed_unavailable"
	// DegradedEmbedZeroVector: the embed call succeeded but returned an
	// empty/all-zero vector for a non-trivial query.
	DegradedEmbedZeroVector = "embed_zero_vector"
	// DegradedStoredEmbeddingRead: phase6's post-load read of stored
	// embeddings failed, so some candidates scored with vectorScore=0.
	DegradedStoredEmbeddingRead = "stored_embedding_read"
	DegradedDimMismatch         = "dim_mismatch"
)

const (
	defaultQueryEmbedTimeout   = 1500 * time.Millisecond
	defaultEmbedBudgetFraction = 0.25
	embedDeadlineReserve       = 50 * time.Millisecond
)

// PassesValidity is the valid-time recall gate (COG-19: default recall never
// returns an engram whose ValidUntil <= now). Validity is a HARD filter —
// cognition ranks only survivors. Shared by phase-6 scoring and the engine's
// final post-entity-boost gate so injected candidates cannot bypass it.
func PassesValidity(eng *storage.Engram, asOf *time.Time, includeInvalid bool, now time.Time) bool {
	if includeInvalid {
		return true
	}
	if asOf != nil {
		return eng.ValidAt(*asOf)
	}
	return !eng.IsExpired(now)
}

// ActivateResult is what the transport layer serializes and returns.
type ActivateResult struct {
	QueryID       string
	Activations   []ScoredEngram
	TotalFound    int
	LatencyMs     float64
	ProfileUsed   string        // resolved traversal profile name (e.g. "default", "causal")
	RestoredEdges []mbp.EdgeRef // edges lazily restored from archive during Phase 4.75
	// SemanticDegraded is true when the vector/semantic signal for this
	// activation could not be trusted -- embed backend unreachable, an
	// err==nil embed call returning an empty/all-zero vector for a
	// non-trivial query, or the phase6 post-load cosine fallback failing to
	// read stored embeddings. Recall still returns results (BM25/decay/
	// Hebbian survive), but callers should surface this to the user/agent
	// rather than silently trusting a zeroed vectorScore (principle #2).
	SemanticDegraded bool
	// SemanticDegradedReason names which semantic failure set SemanticDegraded
	// (the first one this activation hit): one of the Degraded* constants.
	// Empty iff SemanticDegraded is false.
	SemanticDegradedReason string

	// Abstained is true when the pipeline ran to completion and deliberately
	// returned nothing: candidates were retrieved and scored, and none cleared
	// the relevance bar. It is the difference between "I looked and nothing in
	// this vault is about your query" and "nothing happened" — which an empty
	// Activations slice alone cannot express. A caller that cannot tell those
	// apart cannot report an honest no-answer, and a confident irrelevant hit
	// becomes preferable to an empty list. Never set when Activations is
	// non-empty.
	Abstained bool
	// AbstainedReason names WHICH emptiness this is, so the caller can say
	// something true. Empty iff Abstained is false.
	AbstainedReason string

	// ShadowMatches are candidates that cleared the caller's relevance bar but
	// were refused by a currency predicate while carrying the declared
	// supersession signature (COG-28, #763). They are EVIDENCE, not results:
	// Activations is byte-identical whether this slice is empty or full. The
	// engine layer may resolve each to its declared chain head and inject that
	// head instead. Score-descending, ULID-tiebroken, capped at
	// shadowMatchCap; nil on every query that produced none, which is almost
	// all of them. See shadow.go.
	ShadowMatches []ShadowMatch

	// Calibration reports the scale this run's AbsoluteScores live on, resolved
	// at the ONE site that resolves weights (#773 D4/principle #6). The
	// engine-layer relevance-band phase reads it instead of re-resolving
	// weights and hoping the two agree. See RelevanceCalibration.
	Calibration RelevanceCalibration
}

// Abstention reasons. Distinct values, not free text, so surfaces can branch.
const (
	// AbstainNoCandidates: retrieval found nothing at all to score — an empty
	// vault, or every pool (vector, lexical, tag, traversal) came back empty.
	AbstainNoCandidates = "no_candidates"
	// AbstainBelowThreshold: candidates were scored and every one of them fell
	// below the caller's relevance threshold. This is the honest no-answer.
	AbstainBelowThreshold = "below_threshold"
	// AbstainFiltered: candidates cleared the relevance bar but were all
	// removed by a post-retrieval filter (structured filter, supersession,
	// visibility). Not a relevance judgment — a filtering one.
	AbstainFiltered = "filtered"
	// AbstainSupersededOnly: the query's only admission-worthy evidence landed
	// on stale members of a declared version chain, and no current version of
	// that chain is reachable for this caller — the successor was retracted,
	// the head itself expired with no successor, or every node above the match
	// is hidden from this caller. COG-28. This is the difference between an
	// honest-but-mute empty response and a sentence an agent can act on: "there
	// IS a version chain here, and it has no current member you can see."
	AbstainSupersededOnly = "superseded_only"
	// AbstainAmbiguousVersion: the query matched a stale member whose declared
	// chain FORKS (a node with more than one active superseder). Recall refuses
	// to choose a branch rather than guessing which is current. COG-28's named
	// exception — read the predecessor and resolve the fork.
	AbstainAmbiguousVersion = "ambiguous_version"
	// AbstainWeakOnly: the response was calibrated (a measured noise floor
	// exists) and EVERY row it would have returned was band `weak`. On real
	// agent traffic that shape is almost exclusively an unanswerable query
	// (measured on a production install: 1 weak row in 1,096 rows over 150
	// real queries, versus 141 weak rows over 60 made-up ones), so the rows
	// are withheld by default and counted (weak_available); include_weak, an
	// explicit threshold, explicit filters or mode "deep" return them.
	AbstainWeakOnly = "weak_only"
)

// ActivateResponseFrame is one streaming frame of results.
type ActivateResponseFrame struct {
	QueryID     string
	TotalFound  int
	LatencyMs   float64
	Activations []ScoredEngram
	Frame       int
	TotalFrames int
}

// ActivationStore is the storage interface required by the activation engine.
type ActivationStore interface {
	GetMetadata(ctx context.Context, wsPrefix [8]byte, ids []storage.ULID) ([]*storage.EngramMeta, error)
	GetEngrams(ctx context.Context, wsPrefix [8]byte, ids []storage.ULID) ([]*storage.Engram, error)
	// GetEmbedding reads the standalone embedding (0x18 key, ERF v2) for a single
	// engram. GetEngrams does NOT join this key (embeddings are large and the
	// join is a hot-path cost not every caller needs), so any post-load cosine
	// fixup that finds eng.Embedding empty must fall back to this — see
	// storage.PebbleStore.GetEmbedding and the identical fallback in
	// internal/consolidation/dedup.go and orient.go.
	GetEmbedding(ctx context.Context, wsPrefix [8]byte, id storage.ULID) ([]float32, error)
	// The returned slice is positionally aligned with ids; an id with no stored
	// embedding gets a nil/empty entry, never an error.
	GetEmbeddings(ctx context.Context, wsPrefix [8]byte, ids []storage.ULID) ([][]float32, error)
	// GetLeases batch-reads ownership leases, one per id in order (zero Lease for
	// unleased engrams). Used for work-queue recall visibility filtering.
	GetLeases(ctx context.Context, wsPrefix [8]byte, ids []storage.ULID) ([]storage.Lease, error)
	GetAssociations(ctx context.Context, wsPrefix [8]byte, ids []storage.ULID, maxPerNode int) (map[storage.ULID][]storage.Association, error)
	// GetRankingNeighbors is GetAssociations UNIONED with the reverse (0x04)
	// edges whose RelType is symmetric for ranking purposes — COG-31. It loses
	// edge direction by construction, so its ONLY legitimate consumers are the
	// recall ranking phases (phase4HebbianBoost, phase5Traverse). Never use it
	// where an edge's direction is written back or shown to a caller.
	//
	// Every returned slice is the CALLER's: it never aliases a store cache
	// entry's backing array, for any id, whether or not that id has inbound
	// edges. That is uniform across the whole union by construction — it is
	// NOT a property GetAssociations offers its own callers (#820).
	GetRankingNeighbors(ctx context.Context, wsPrefix [8]byte, ids []storage.ULID, maxPerNode int) (map[storage.ULID][]storage.Association, error)
	RecentActive(ctx context.Context, wsPrefix [8]byte, topK int) ([]storage.ULID, error)
	VaultPrefix(vault string) [8]byte
	// EngramLastAccessNs returns the nanosecond timestamp of the last cache access for id.
	// Returns 0 if not in cache; callers fall back to eng.LastAccess.
	//
	// PROCESS-LOCAL: any load resets it and a restart wipes it. Its only
	// scoring consumer is the weighted_sum/CGDN path (computeComponents —
	// honest-clock residual D2). ACT-R scoring cannot read it: computeACTR has
	// no parameter through which it could arrive.
	EngramLastAccessNs(wsPrefix [8]byte, id storage.ULID) int64
	// EngramIDsByCreatedRangeNewestFirst is the time-bounded candidate pool:
	// ids created in [since, until], NEWEST first, capped at limit (recall's
	// one tie rule at a cut — see internal/rankorder).
	EngramIDsByCreatedRangeNewestFirst(ctx context.Context, wsPrefix [8]byte, since, until time.Time, limit int) ([]storage.ULID, error)
	// ListByTagInRange returns engram IDs carrying tag, created within [since, until],
	// newest-first (see storage.PebbleStore.ListByTagInRange). Used for tag-scoped
	// candidate seeding so tag-filtered recall does not miss engrams absent from the
	// FTS/HNSW/decay pools.
	ListByTagInRange(ctx context.Context, wsPrefix [8]byte, tag string, since, until time.Time, limit int) ([]storage.ULID, error)
	// ListByTagsAllInRange returns engram IDs carrying EVERY tag, created within
	// [since, until], newest-first, via a K-way stream intersection so that limit
	// bounds the intersection OUTPUT and never truncates a per-tag input window
	// (see storage.PebbleStore.ListByTagsAllInRange). Used for tags_all seeding.
	ListByTagsAllInRange(ctx context.Context, wsPrefix [8]byte, tags []string, since, until time.Time, limit int) ([]storage.ULID, error)
	// ScanRawTagRange scans the S1 ordered raw-tag index (0x2B) for tagKey
	// within [lower, upper) — see storage.PebbleStore.ScanRawTagRange and
	// keys.RawTagRangeBound. Used to SEED candidates for tag_prefix filters
	// (e.g. due:<=today) so a bounded range query does not depend on the
	// engram already being a candidate from FTS/HNSW/decay/tags_all/tags_any.
	ScanRawTagRange(ctx context.Context, wsPrefix [8]byte, tagKey string, lower, upper []byte, limit int) ([]storage.ULID, error)
	// RestoreArchivedEdgesTransitive lazily restores archived edges for src and
	// its direct neighbors, returning the set of restored destination IDs.
	RestoreArchivedEdgesTransitive(ctx context.Context, wsPrefix [8]byte, src storage.ULID, maxDirect int, maxTransitive int) ([]storage.ULID, error)
	// ArchiveBloomMayContain returns true if src may have archived edges
	// (Bloom filter probabilistic check; false positives possible, no false negatives).
	ArchiveBloomMayContain(id [16]byte) bool
}

// FTSIndex is the full-text search interface.
type FTSIndex interface {
	Search(ctx context.Context, ws [8]byte, query string, topK int) ([]ScoredID, error)
}

// HNSWIndex is the vector search interface.
type HNSWIndex interface {
	Search(ctx context.Context, ws [8]byte, vec []float32, topK int) ([]ScoredID, error)
}

// RetiredSource is implemented by a store that maintains the per-vault set of
// RETIRED engrams (soft-deleted or archived — storage.PebbleStore, see
// storage/retired.go). Optional: a store without it gets the pre-retired-set
// behaviour, in which retired engrams compete for index slots until phase 6
// drops them.
type RetiredSource interface {
	RetiredIDs(ctx context.Context, ws [8]byte) (storage.RetiredView, error)
}

// LiveHNSWIndex is an HNSWIndex that can route through retired nodes without
// counting them as results, returning the nearest of them separately as
// shadows (hnsw.Index.SearchLive).
type LiveHNSWIndex interface {
	SearchLive(ctx context.Context, ws [8]byte, vec []float32, topK int, retired func([16]byte) bool, shadowBudget int) (live, shadows []ScoredID, err error)
}

// LiveFTSIndex is the FTSIndex counterpart (fts.Index.SearchLive).
type LiveFTSIndex interface {
	SearchLive(ctx context.Context, ws [8]byte, query string, topK int, retired func([16]byte) bool, shadowBudget int) (live, shadows []ScoredID, err error)
}

// Embedder converts text to a vector embedding.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([]float32, error)
	Tokenize(text string) []string
}

// PASTransitionStore reads transition targets for PAS candidate injection.
type PASTransitionStore interface {
	GetTopTransitions(ctx context.Context, ws [8]byte, srcID [16]byte, topK int) ([]storage.TransitionTarget, error)
}

type logItem struct {
	log         *vaultLog
	vaultID     uint32
	activations []ScoredEngram
}

// ActivationEngine is the main ACTIVATE pipeline orchestrator.
type ActivationEngine struct {
	store      ActivationStore
	fts        FTSIndex
	hnsw       HNSWIndex
	embedder   Embedder
	assocLog   *ActivationLog
	weights    DefaultWeights
	transStore PASTransitionStore // optional, nil = PAS disabled at engine level
	// logCh is a buffered channel for async activation log entries.
	// A single drainer goroutine owns all writes to assocLog, eliminating
	// Lock() contention against Phase 4's concurrent RLock() calls.
	logCh     chan logItem
	logDone   chan struct{}
	closeOnce sync.Once
	// logWG tracks in-flight logCh items (Add before enqueue, Done after
	// drainLog applies the entry to assocLog) so tests can await full log
	// visibility. See WaitLogIdle.
	logWG sync.WaitGroup
	// scoreClock, when set, replaces the wall clock at the two places scoring
	// reads it: phase 4's activation-log recency and phase 6's `now` (recency
	// and decay on weighted_sum and CGDN, validity windows). nil = time.Now.
	// Test-only. See SetScoreClockForTesting.
	scoreClock          func() time.Time
	queryEmbedTimeoutNs atomic.Int64
	queryBreakerMu      sync.RWMutex
	queryBreaker        *provider.QueryCircuitBreaker
}

// SetScoreClockForTesting pins the clock scoring reads. Production never calls
// it. It must be called before the engine serves its first Run, because the
// field is read without synchronisation. A golden-file test uses it so the
// time between writing fixtures and recalling them cannot move a score.
func (e *ActivationEngine) SetScoreClockForTesting(now func() time.Time) {
	e.scoreClock = now
}

// scoreNow is the clock scoring reads: the pinned test clock, or wall time.
func (e *ActivationEngine) scoreNow() time.Time {
	if e.scoreClock != nil {
		return e.scoreClock()
	}
	return time.Now()
}

// New creates a new ActivationEngine.
func New(store ActivationStore, fts FTSIndex, hnsw HNSWIndex, embedder Embedder) *ActivationEngine {
	// DefaultWeights are only used when resolveWeights gets req.Weights == nil (e.g. tests).
	// All production scoring goes through ACT-R; decay path is kept in code but not reachable.
	w := DefaultWeights{
		SemanticSimilarity: 0.35,
		FullTextRelevance:  0.25,
		DecayFactor:        0.20,
		HebbianBoost:       0.10,
		AccessFrequency:    0.05,
		Recency:            0.05,
	}
	// When HNSW is unavailable, semantic similarity is always 0.
	// Redistribute that 0.35 budget to active components so the score
	// range isn't compressed by 35% of dead weight.
	if hnsw == nil {
		scale := float32(1.0 / 0.65)
		w.SemanticSimilarity = 0
		w.FullTextRelevance = 0.25 * scale // ≈ 0.385
		w.DecayFactor = 0.20 * scale       // ≈ 0.308
		w.HebbianBoost = 0.10 * scale      // ≈ 0.154
		w.AccessFrequency = 0.05 * scale   // ≈ 0.077
		w.Recency = 0.05 * scale           // ≈ 0.077
	}
	var sup *provider.Manager
	if sp, ok := embedder.(interface{ ProviderManager() *provider.Manager }); ok {
		sup = sp.ProviderManager()
	}
	e := &ActivationEngine{
		store:        store,
		fts:          fts,
		hnsw:         hnsw,
		embedder:     embedder,
		assocLog:     &ActivationLog{},
		weights:      w,
		logCh:        make(chan logItem, 4096),
		logDone:      make(chan struct{}),
		queryBreaker: provider.NewQueryCircuitBreaker(provider.QueryBreakerConfig{Supervisor: sup}),
	}
	e.queryEmbedTimeoutNs.Store(int64(defaultQueryEmbedTimeout))
	go e.drainLog()
	return e
}

func (e *ActivationEngine) SetQueryEmbedTimeout(d time.Duration) {
	if d > 0 {
		e.queryEmbedTimeoutNs.Store(int64(d))
	}
}

func (e *ActivationEngine) QueryEmbedTimeout() time.Duration {
	if ns := e.queryEmbedTimeoutNs.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return defaultQueryEmbedTimeout
}

func (e *ActivationEngine) SetQueryCircuitBreaker(cb *provider.QueryCircuitBreaker) {
	e.queryBreakerMu.Lock()
	e.queryBreaker = cb
	e.queryBreakerMu.Unlock()
}

func (e *ActivationEngine) QueryCircuitBreaker() *provider.QueryCircuitBreaker {
	e.queryBreakerMu.RLock()
	cb := e.queryBreaker
	e.queryBreakerMu.RUnlock()
	return cb
}

// drainLog is the single goroutine that writes to assocLog.
// Serializes all activation log writes, eliminating Lock contention against
// Phase 4's concurrent RecentForVault RLock calls. Eventual consistency:
// the log may lag by ~1ms but Hebbian recency decays with τ=3600s (recencyTau) — irrelevant.
func (e *ActivationEngine) drainLog() {
	defer close(e.logDone)
	for item := range e.logCh {
		// Extract ids/scores in the drainer goroutine — off the hot path.
		ids := make([]storage.ULID, len(item.activations))
		scores := make([]float64, len(item.activations))
		for i, a := range item.activations {
			ids[i] = a.Engram.ID
			scores[i] = a.Score
		}
		item.log.record(LogEntry{
			VaultID:   item.vaultID,
			At:        time.Now(),
			EngramIDs: ids,
			Scores:    scores,
		})
		e.logWG.Done()
	}
}

// WaitLogIdle blocks until every activation-log entry submitted so far (via
// the logCh <- logItem send in Run()) has been applied to assocLog by
// drainLog. Test-only synchronization helper, mirroring autoassoc.Worker's
// WaitIdle pattern: production callers never await this — phase4HebbianBoost
// tolerates the drainer's eventual consistency by design (comment on
// drainLog: "the log may lag by ~1ms but Hebbian recency decays with τ=3600s
// (recencyTau) — irrelevant"). That assumption fails in a scripted back-to-back test harness
// (calls a few ms apart): under -race/CPU contention the drainer goroutine
// can still be applying call N's entry when call N+1 runs phase4HebbianBoost,
// so the same candidate nondeterministically scores with or without the
// Hebbian boost from a just-finished activation — flipping which of two
// near-tied candidates ranks first. Exported only because the caller
// (engine.Engine.waitWriteTimeIdle, itself unexported/test-only) lives in a
// different package — same visibility trade-off as autoassoc.Worker.WaitIdle.
func (e *ActivationEngine) WaitLogIdle() {
	e.logWG.Wait()
}

// ResetLog discards assocLog's recorded activation events for vaultID.
func (e *ActivationEngine) ResetLog(vaultID uint32) {
	e.assocLog.ResetVault(vaultID)
}

// SetTransitionStore sets the PAS transition store for candidate injection.
// Must be called before any activations. Pass nil to disable PAS at engine level.
func (e *ActivationEngine) SetTransitionStore(ts PASTransitionStore) {
	e.transStore = ts
}

// AssocLog returns the activation log for reading previous activations.
// Used by engine.go to determine previous activation results for transition recording.
func (e *ActivationEngine) AssocLog() *ActivationLog {
	return e.assocLog
}

// Close shuts down the async activation log drainer. Idempotent: safe to call
// multiple times (e.g. from both test cleanup and Engine.Stop).
func (e *ActivationEngine) Close() {
	e.closeOnce.Do(func() {
		close(e.logCh)
		<-e.logDone
	})
}

// CalcCandidatesPerIndex returns the per-index candidate pool size for phase2
// based on vault size. For small vaults (≤1000 items) returns N to scan
// everything — 1000 × 384 cosine comparisons is negligible.
// For larger vaults: clamp(sqrt(vaultSize), 30, 200).
// Called by engine.go before constructing ActivateRequest.
func CalcCandidatesPerIndex(vaultSize int64) int {
	if vaultSize <= 0 {
		return 30
	}
	if vaultSize <= 1000 {
		return int(vaultSize)
	}
	c := int(math.Sqrt(float64(vaultSize)))
	if c < 30 {
		return 30
	}
	if c > 200 {
		return 200
	}
	return c
}

const minFloor = float32(0.05)
const frameSize = 100

// Run executes the 6-phase ACTIVATE pipeline.
func (e *ActivationEngine) Run(ctx context.Context, req *ActivateRequest) (*ActivateResult, error) {
	var history *vaultLog
	if !req.ReadOnly {
		history = e.assocLog.getOrCreate(req.VaultID)
	}
	start := time.Now()

	if req.MaxResults <= 0 {
		req.MaxResults = 10
	}
	w := resolveWeights(req.Weights, e.weights)
	// A NEGATIVE threshold is an explicit diagnostic bypass: every gate compares
	// `score < req.Threshold`, so nothing is ever dropped and every candidate
	// gets a full score card. Explain depends on this — without it, the
	// below-bar engrams it exists to explain are gated out before they can be
	// scored, and their absence is indistinguishable from "never a candidate".
	if req.Threshold == 0 && !req.ThresholdSet {
		// RRF scores are rank-based, typically in [0, 0.05] -- far lower than ACT-R.
		if w.UseRRFFusion {
			req.Threshold = 0.001
		} else {
			req.Threshold = 0.05
		}
	}

	ws := req.VaultPrefix
	if ws == ([8]byte{}) {
		ws = e.vaultWorkspace(req.VaultID)
	}
	p1, sets, err := e.phase1And2(ctx, req, ws)
	if err != nil {
		return nil, err
	}

	// Phase 3: RRF fusion
	fused := phase3RRF(sets)

	// Phase 4: Hebbian boost (always sequential — fast, in-memory ring buffer read).
	// Gated on HebbianEnabled symmetrically with phase 4.5's PASEnabled (COG-32):
	// a vault that neither learns nor decays association weights must not be
	// scored by them either.
	if req.HebbianEnabled {
		e.phase4HebbianBoost(ctx, ws, req.VaultID, fused)
	}

	// Phase 4.5: PAS transition boost — applies to candidates already in the fused list.
	if req.PASEnabled {
		e.phase4_5TransitionBoost(ctx, ws, req.VaultID, fused)
	}

	// Phase 4.75: Lazy archive restore — check Bloom filter, restore dormant
	// edges. Gated on req.ReadOnly (the single resolved decision COG-11
	// establishes and #846 requires exactly one path compute) — a read must
	// not mutate learning state, and minting a live 0x03/0x04/0x14 row out of
	// an archived edge (plus the STO-12 stranded-row DELETE branch inside
	// RestoreArchivedEdgesTransitive) is exactly such a mutation. The restore
	// still happens — lazily, on the next NON-read-only Activate that
	// reaches the edge — which is the correct semantics; a read-only call
	// must simply not be the one that performs it.
	var restoredEdges []mbp.EdgeRef
	if !req.ReadOnly {
		restoredEdges = e.phase4_75ArchiveRestore(ctx, ws, fused)
	}

	// Resolve traversal profile for Phase 5 and for audit logging.
	// Always resolved so ProfileUsed is set on every activation, regardless of HopDepth.
	profileName, profile := resolveProfile(req)

	// Phase 5: BFS traversal — run sequentially after Phase 4.
	// Goroutine spawn overhead (~3-5µs) is not worth it for the common case where
	// the corpus has no associations (empty GetAssociations returns immediately from cache).
	// The early-exit in phase5Traverse handles the no-association case efficiently.
	var traversed []traversedCandidate
	if req.HopDepth > 0 {
		// Check deadline before starting BFS — skip traversal if already expired.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		traversed = e.phase5Traverse(ctx, req, ws, profile, fused)
	}

	// Phase 6: final scoring, filter, response
	result, err := e.phase6Score(ctx, req, ws, fused, traversed, p1)
	if err != nil {
		return nil, fmt.Errorf("activation phase6: %w", err)
	}

	result.LatencyMs = float64(time.Since(start).Microseconds()) / 1000.0
	result.ProfileUsed = profileName
	result.RestoredEdges = restoredEdges

	slog.Info("activation complete", "profile", profileName, "results", len(result.Activations), "elapsed_ms", result.LatencyMs)

	// The drainer extracts ids/scores off the critical path.
	// Non-blocking: drops if channel full (Hebbian recencyTau=3600s, 1ms lag is negligible).
	if !req.ReadOnly && len(result.Activations) > 0 {
		// The log records what phase 6 would have RETURNED: under
		// DeferTruncation the result carries every gated row, and logging all
		// of them would widen what the Hebbian and PAS read sides treat as
		// "recently activated" by a factor of the pool size.
		//
		// A COPY, not a sub-slice: the engine's post-pipeline phases re-sort
		// result.Activations IN PLACE (entity boost, currency) while the async
		// drainer may still be reading what it was handed. Before deferral that
		// sharing already existed for the entity boost's in-place sort; with
		// the whole gated list in one array it would be every recall's shape.
		n := len(result.Activations)
		if n > req.MaxResults {
			n = req.MaxResults
		}
		logged := append(make([]ScoredEngram, 0, n), result.Activations[:n]...)
		e.logWG.Add(1) // Add FIRST — visible to WaitLogIdle() (test-only); undone below on drop
		select {
		case e.logCh <- logItem{log: history, vaultID: req.VaultID, activations: logged}:
			// Yield to allow the drainer goroutine to process immediately.
			// Cost: ~1-5ns (no syscall). Ensures test consistency and reduces
			// drainer queue depth in production under bursty load.
			runtime.Gosched()
		default: // channel full — drop; eventual consistency accepted
			e.logWG.Done()
		}
	}

	return result, nil
}

func (e *ActivationEngine) vaultWorkspace(vaultID uint32) [8]byte {
	var ws [8]byte
	ws[0] = byte(vaultID >> 24)
	ws[1] = byte(vaultID >> 16)
	ws[2] = byte(vaultID >> 8)
	ws[3] = byte(vaultID)
	return ws
}

// phase1 embeds context and tokenizes query.
type phase1Result struct {
	embedding []float32
	tokens    []string
	queryStr  string
	// semanticDegraded is set whenever the semantic (vector) signal could not be
	// produced or trusted for this query -- embed backend unreachable, or an
	// err==nil embed call that returned an empty/all-zero vector for a
	// non-trivial query (normalized embedders such as bge-small never emit an
	// all-zero L2-normed vector for real text, so that shape is itself a silent
	// degradation, not a valid embedding). Threaded through to
	// ActivateResult.SemanticDegraded so callers get a loud signal instead of a
	// silently-zeroed vectorScore (principle #2, "degrade loudly-but-gracefully").
	semanticDegraded bool
	// semanticDegradedReason is the Degraded* constant for semanticDegraded.
	semanticDegradedReason string
}

// isZeroVector reports whether vec is empty or every component is exactly
// zero. A properly L2-normalized embedding (e.g. bge-small) can never be the
// zero vector for non-trivial input, so this shape signals a degraded/garbage
// embedding rather than a legitimate one.
func isZeroVector(vec []float32) bool {
	if len(vec) == 0 {
		return true
	}
	for _, v := range vec {
		if v != 0 {
			return false
		}
	}
	return true
}

func embedBudgetContext(ctx context.Context, queryTimeout time.Duration, fraction float64) (context.Context, context.CancelFunc, bool) {
	if queryTimeout <= 0 {
		queryTimeout = defaultQueryEmbedTimeout
	}
	if fraction <= 0 || fraction > 1 {
		fraction = defaultEmbedBudgetFraction
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		c, cancel := context.WithTimeout(ctx, queryTimeout)
		return c, cancel, true
	}
	remaining := time.Until(deadline)
	if remaining <= embedDeadlineReserve {
		return ctx, func() {}, false
	}
	budget := queryTimeout
	if fracBudget := time.Duration(float64(remaining) * fraction); fracBudget > 0 && fracBudget < budget {
		budget = fracBudget
	}
	if reserveBudget := remaining - embedDeadlineReserve; reserveBudget < budget {
		budget = reserveBudget
	}
	if budget <= 0 {
		return ctx, func() {}, false
	}
	c, cancel := context.WithTimeout(ctx, budget)
	return c, cancel, true
}

func (e *ActivationEngine) computeQueryEmbedding(embedCtx context.Context, req *ActivateRequest, result *phase1Result, finish func(error)) {
	vec, err := e.embedder.Embed(embedlane.WithQuery(embedCtx), req.Context)
	if err != nil {
		if errors.Is(err, provider.ErrZeroVector) {
			if finish != nil {
				finish(nil)
			}
			slog.Warn("activation: embed backend returned empty/zero vector for non-trivial query, degrading to BM25-only recall",
				"vault", req.VaultID, "query_len", len(result.queryStr))
			result.semanticDegraded = true
			result.semanticDegradedReason = DegradedEmbedZeroVector
			return
		}
		if finish != nil {
			finish(err)
		}
		result.semanticDegraded = true
		if errors.Is(err, context.DeadlineExceeded) || provider.IsTimeoutError(err) {
			result.semanticDegradedReason = DegradedEmbedTimeout
			slog.Warn("activation: query embed exceeded its budget (embedder busy or slow), degrading to BM25-only recall",
				"vault", req.VaultID, "error", err)
		} else {
			result.semanticDegradedReason = DegradedEmbedUnavailable
			slog.Warn("activation: embed backend unreachable, degrading to BM25-only recall",
				"vault", req.VaultID, "error", err)
		}
		return
	}
	if n := len(req.Context); n > 1 && len(vec) > 0 && len(vec)%n == 0 {
		vec = meanPoolEmbeddings(vec, n)
	}
	if strings.TrimSpace(result.queryStr) != "" && isZeroVector(vec) {
		if finish != nil {
			finish(nil)
		}
		slog.Warn("activation: embed backend returned empty/zero vector for non-trivial query, degrading to BM25-only recall",
			"vault", req.VaultID, "query_len", len(result.queryStr))
		result.semanticDegraded = true
		result.semanticDegradedReason = DegradedEmbedZeroVector
		return
	}
	if finish != nil {
		finish(nil)
	}
	result.embedding = vec
}

func (e *ActivationEngine) phase1(ctx context.Context, req *ActivateRequest) (*phase1Result, error) {
	result := &phase1Result{}
	result.queryStr = strings.Join(req.Context, " ")

	if e.embedder != nil {
		result.tokens = e.embedder.Tokenize(result.queryStr)
	}

	if len(req.Embedding) > 0 {
		result.embedding = req.Embedding
		return result, nil
	}

	if e.embedder != nil && !IsNoopEmbedder(e.embedder) && e.hnsw != nil {
		embedCtx, cancelEmbed, hasBudget := embedBudgetContext(ctx, e.QueryEmbedTimeout(), req.EmbedBudgetFraction)
		defer cancelEmbed()
		if !hasBudget {
			result.semanticDegraded = true
			result.semanticDegradedReason = DegradedEmbedTimeout
			slog.Warn("activation: remaining deadline inside embed reserve, skipping query embed and degrading to BM25-only recall",
				"vault", req.VaultID)
			return result, nil
		}
		var finish func(error)
		if cb := e.QueryCircuitBreaker(); cb != nil {
			var err error
			finish, err = cb.Allow()
			if err != nil {
				result.semanticDegraded = true
				var bo *provider.BreakerOpenError
				if errors.As(err, &bo) && bo.Timeout {
					result.semanticDegradedReason = DegradedEmbedTimeout
				} else {
					result.semanticDegradedReason = DegradedEmbedUnavailable
				}
				return result, nil
			}
		}
		e.computeQueryEmbedding(embedCtx, req, result, finish)
	}
	return result, nil
}

func (e *ActivationEngine) phase1And2(ctx context.Context, req *ActivateRequest, ws [8]byte) (*phase1Result, *candidateSets, error) {
	p1 := &phase1Result{
		queryStr: strings.Join(req.Context, " "),
	}
	if e.embedder != nil {
		p1.tokens = e.embedder.Tokenize(p1.queryStr)
	}

	if len(req.Embedding) > 0 {
		p1.embedding = req.Embedding
		sets, err := e.phase2(ctx, req, p1, ws)
		if err != nil {
			return nil, nil, fmt.Errorf("activation phase2: %w", err)
		}
		return p1, sets, nil
	}

	if e.hnsw == nil || IsNoopEmbedder(e.embedder) {
		sets, err := e.phase2(ctx, req, p1, ws)
		if err != nil {
			return nil, nil, fmt.Errorf("activation phase2: %w", err)
		}
		return p1, sets, nil
	}

	var sets candidateSets
	k := req.CandidatesPerIndex
	if k <= 0 {
		k = 30
	}
	isRetired, shadowBudget := e.retiredScope(ctx, req, ws)
	since, before, hasTimeBounds := extractTimeBounds(req.Filters)
	tagsAll, tagsAny, tagPrefix := extractTagFilters(req.Filters)
	hasTagFilters := len(tagsAll) > 0 || len(tagsAny) > 0 || len(tagPrefix) > 0
	tagSince := since
	if tagSince.IsZero() {
		tagSince = time.Unix(0, 0)
	}
	tagUntil := before
	if tagUntil.IsZero() {
		tagUntil = time.Now()
	}

	embedCtx, cancelEmbed, hasBudget := embedBudgetContext(ctx, e.QueryEmbedTimeout(), req.EmbedBudgetFraction)
	defer cancelEmbed()
	if !hasBudget {
		p1.semanticDegraded = true
		p1.semanticDegradedReason = DegradedEmbedTimeout
		slog.Warn("activation: remaining deadline inside embed reserve, skipping query embed and degrading to BM25-only recall",
			"vault", req.VaultID)
		sets, p2Err := e.phase2WithRetired(ctx, req, p1, ws, isRetired, shadowBudget)
		if p2Err != nil {
			return nil, nil, fmt.Errorf("activation phase2: %w", p2Err)
		}
		return p1, sets, nil
	}

	var finish func(error)
	if cb := e.QueryCircuitBreaker(); cb != nil {
		var err error
		finish, err = cb.Allow()
		if err != nil {
			p1.semanticDegraded = true
			var bo *provider.BreakerOpenError
			if errors.As(err, &bo) && bo.Timeout {
				p1.semanticDegradedReason = DegradedEmbedTimeout
			} else {
				p1.semanticDegradedReason = DegradedEmbedUnavailable
			}
			slog.Warn("activation: query embed fast-failed via circuit breaker, degrading to BM25-only recall",
				"vault", req.VaultID, "error", err)
			sets, p2Err := e.phase2WithRetired(ctx, req, p1, ws, isRetired, shadowBudget)
			if p2Err != nil {
				return nil, nil, fmt.Errorf("activation phase2: %w", p2Err)
			}
			return p1, sets, nil
		}
	}

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		if e.fts == nil {
			return nil
		}
		results, shadows, err := e.searchFTS(gctx, ws, p1.queryStr, k, isRetired, shadowBudget)
		if err != nil {
			slog.Warn("activation: fts search degraded", "vault", req.VaultID, "error", err)
			return nil
		}
		sets.fts = results
		sets.ftsShadow = shadows
		return nil
	})

	g.Go(func() error {
		e.computeQueryEmbedding(embedCtx, req, p1, finish)
		if len(p1.embedding) == 0 || p1.semanticDegraded {
			return nil
		}
		results, shadows, err := e.searchHNSW(gctx, ws, p1.embedding, k, isRetired, shadowBudget)
		if err != nil {
			var dimErr *types.DimMismatchError
			if errors.As(err, &dimErr) {
				p1.embedding = nil
				p1.semanticDegraded = true
				p1.semanticDegradedReason = DegradedDimMismatch
				slog.Warn("activation: query embedding dimension does not match vault vectors — recall degraded to BM25-only; run `muninn vault reembed` after changing embedding models",
					"vault", req.VaultID, "query_dim", dimErr.Got, "vault_dim", dimErr.Want)
			} else {
				slog.Warn("activation: hnsw search degraded", "vault", req.VaultID, "err", err)
			}
			return nil
		}
		sets.vector = results
		sets.vectorShadow = shadows
		return nil
	})

	g.Go(func() error {
		ids, err := e.store.RecentActive(gctx, ws, k)
		if err != nil {
			return nil
		}
		sets.decay = ids
		return nil
	})

	if hasTimeBounds {
		g.Go(func() error {
			beforeTS := before
			if beforeTS.IsZero() {
				beforeTS = time.Now()
			}
			ids, err := e.store.EngramIDsByCreatedRangeNewestFirst(gctx, ws, since, beforeTS, k*3)
			if err != nil {
				return nil
			}
			sets.time = ids
			return nil
		})
	}

	if hasTagFilters {
		g.Go(func() error {
			sets.tag = e.seedTagCandidates(gctx, ws, tagsAll, tagsAny, tagPrefix, tagSince, tagUntil, k*3)
			return nil
		})
	}

	if req.PASEnabled && e.transStore != nil {
		g.Go(func() error {
			sets.transition = e.getTransitionCandidates(gctx, ws, req.VaultID, req.PASMaxInjections)
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, nil, fmt.Errorf("activation phase2: %w", err)
	}
	return p1, &sets, nil
}

// meanPoolEmbeddings averages n equal-length vectors concatenated in flat
// (dim = len(flat)/n) and L2-normalizes the result into a single dim-sized
// query vector. Callers must ensure len(flat) is a positive multiple of n.
func meanPoolEmbeddings(flat []float32, n int) []float32 {
	dim := len(flat) / n
	pooled := make([]float32, dim)
	for p := 0; p < n; p++ {
		base := p * dim
		for i := 0; i < dim; i++ {
			pooled[i] += flat[base+i]
		}
	}
	var norm float64
	for i := range pooled {
		pooled[i] /= float32(n)
		norm += float64(pooled[i]) * float64(pooled[i])
	}
	if norm > 0 {
		inv := float32(1.0 / math.Sqrt(norm))
		for i := range pooled {
			pooled[i] *= inv
		}
	}
	return pooled
}

// phase2 retrieves candidates from FTS, HNSW, and decay pool in parallel.
type candidateSets struct {
	fts    []ScoredID
	vector []ScoredID
	// ftsShadow / vectorShadow are RETIRED hits, collected on a separate
	// budget (retiredScope) so they never take a live slot. They enter fusion
	// with their raw scores and NO rank contribution: evidence for COG-28's
	// shadow pass, never a seed for phase 4/5 and never a live candidate.
	ftsShadow    []ScoredID
	vectorShadow []ScoredID
	decay        []storage.ULID
	time         []storage.ULID // from time-bounded range scan when since/before filters present
	tag          []storage.ULID // from tag-index scan when tags_all/tags_any filters present
	transition   []storage.ULID // PAS: transition-predicted candidates from previous activation
}

// extractTimeBounds extracts since/before time bounds from filter list.
// Returns (since time.Time, before time.Time, hasTimeBounds bool).
// If a bound is not present, it defaults to zero value.
func extractTimeBounds(filters []Filter) (time.Time, time.Time, bool) {
	var since, before time.Time
	hasBounds := false

	for _, f := range filters {
		if f.Field == "created_after" {
			if t, ok := f.Value.(time.Time); ok {
				since = t
				hasBounds = true
			}
		} else if f.Field == "created_before" {
			if t, ok := f.Value.(time.Time); ok {
				before = t
				hasBounds = true
			}
		}
	}

	return since, before, hasBounds
}

// extractTagFilters extracts tags_all/tags_any tag lists, and raw tag_prefix
// (prefix, op, bound) triples, from the filter list. tags_all/tags_any values
// are coerced with asStringSlice; tag_prefix values are coerced with asPair —
// both match PassesMetaFilter's own interpretation of these fields.
func extractTagFilters(filters []Filter) (tagsAll, tagsAny []string, tagPrefix []tagPrefixFilter) {
	for _, f := range filters {
		switch f.Field {
		case "tags_all":
			tagsAll = append(tagsAll, asStringSlice(f.Value)...)
		case "tags_any":
			tagsAny = append(tagsAny, asStringSlice(f.Value)...)
		case "tag_prefix":
			if pb := asPair(f.Value); pb != nil {
				tagPrefix = append(tagPrefix, tagPrefixFilter{Prefix: pb[0], Op: f.Op, Bound: pb[1]})
			}
		}
	}
	return tagsAll, tagsAny, tagPrefix
}

// tagPrefixFilter is a decoded tag_prefix filter: engrams whose tag begins
// with Prefix (e.g. "due:") are compared, after stripping Prefix, against
// Bound per Op (lte/gte/lt/gt/eq) — see PassesMetaFilter's "tag_prefix" case,
// which this mirrors for candidate SEEDING via the S1 raw-tag-range index.
type tagPrefixFilter struct {
	Prefix string
	Op     string
	Bound  string
}

// seedTagCandidates queries the tag index for the requested tags and returns a
// deduped candidate set within [since, until], newest-first per tag.
//
//   - tags_all: a K-way stream intersection over the tag index
//     (ListByTagsAllInRange), so limit bounds the intersection OUTPUT and never
//     truncates a per-tag input window — a true positive is found even when every
//     per-tag newest-first window is full of single-tag decoys.
//   - tags_any: union of the per-tag newest-first scans (ListByTagInRange).
//   - both present: union of the tags_all intersection and the tags_any union.
//
// The tag index stores Hash(tag) (4-byte), so a seeded ID can be a hash-collision
// false positive; PassesMetaFilter in phase 6 remains the correctness gate.
//
// tagPrefix additionally seeds from the S1 ordered raw-tag-range index (0x2B):
// for each distinct Prefix among tagPrefix, every filter sharing that prefix is
// combined into a single bounded range scan (AND semantics — e.g. a gte and an
// lte filter on the same prefix narrow to one bounded range), unioned into the
// same seed set as tags_all/tags_any. This is what makes range-filtered recall
// (e.g. tag_filter{prefix:"due:", lte:today}) SEED candidates instead of only
// being checked post-hoc in phase 6's PassesMetaFilter.
func (e *ActivationEngine) seedTagCandidates(ctx context.Context, ws [8]byte, tagsAll, tagsAny []string, tagPrefix []tagPrefixFilter, since, until time.Time, limit int) []storage.ULID {
	seen := make(map[storage.ULID]struct{})
	var seed []storage.ULID
	add := func(ids []storage.ULID) {
		for _, id := range ids {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			seed = append(seed, id)
		}
	}

	if len(tagsAll) > 0 {
		// ListByTagsAllInRange collapses duplicate tags itself, so tagsAll needs no
		// dedupe here.
		if ids, err := e.store.ListByTagsAllInRange(ctx, ws, tagsAll, since, until, limit); err == nil {
			add(ids)
		}
	}

	// Dedupe tags_any so a repeated tag does not trigger a redundant index scan.
	seenTag := make(map[string]struct{}, len(tagsAny))
	for _, tag := range tagsAny {
		if _, ok := seenTag[tag]; ok {
			continue
		}
		seenTag[tag] = struct{}{}
		if ids, err := e.store.ListByTagInRange(ctx, ws, tag, since, until, limit); err == nil {
			add(ids)
		}
	}

	// Group tag_prefix filters by Prefix (e.g. "due:") so multiple filters on
	// the same prefix (gte + lte) combine into one bounded range scan instead
	// of two independent (and semantically wrong, if ORed) scans.
	if len(tagPrefix) > 0 {
		byPrefix := make(map[string][]tagPrefixFilter, len(tagPrefix))
		order := make([]string, 0, len(tagPrefix))
		for _, tpf := range tagPrefix {
			if _, ok := byPrefix[tpf.Prefix]; !ok {
				order = append(order, tpf.Prefix)
			}
			byPrefix[tpf.Prefix] = append(byPrefix[tpf.Prefix], tpf)
		}
		for _, prefix := range order {
			tagKey := strings.TrimSuffix(prefix, ":")
			if tagKey == "" {
				continue
			}
			tagKeyHash := keys.Hash(tagKey)
			var lower, upper []byte
			for i, tpf := range byPrefix[prefix] {
				lo, hi := keys.RawTagRangeBound(ws, tagKeyHash, tpf.Op, []byte(tpf.Bound))
				if i == 0 {
					lower, upper = lo, hi
				} else {
					lower, upper = keys.CombineRawTagRangeBounds(lower, upper, lo, hi)
				}
			}
			if ids, err := e.store.ScanRawTagRange(ctx, ws, tagKey, lower, upper, limit); err == nil {
				add(ids)
			}
		}
	}

	return seed
}

// retiredScope decides, once per recall, whether retired engrams are skipped
// at the index cut and how many of them may be kept as shadow evidence.
//
// Skipped only on a CURRENT-view recall: under as_of / include_invalid a
// superseded predecessor can be the right answer, so those paths keep every
// retired engram as an ordinary candidate (exactly the pre-retired-set
// behaviour). A vault with an empty retired set returns nil and the indexes are
// searched exactly as before — no new code path at all.
//
// The shadow budget is shadowMatchCap per index when the request can produce
// shadows at all (shadowsEnabled), else 0: COG-28 emits at most shadowMatchCap
// shadows per query, so keeping the nearest shadowMatchCap retired hits from
// each index is enough to feed it, and it is a bound that does not grow with
// the vault or the chain length.
func (e *ActivationEngine) retiredScope(ctx context.Context, req *ActivateRequest, ws [8]byte) (isRetired func([16]byte) bool, shadowBudget int) {
	if req.AsOf != nil || req.IncludeInvalid {
		return nil, 0
	}
	src, ok := e.store.(RetiredSource)
	if !ok {
		return nil, 0
	}
	view, err := src.RetiredIDs(ctx, ws)
	if err != nil {
		slog.Warn("activation: retired set unavailable — retired versions compete for candidate slots this recall", "vault", req.VaultID, "err", err)
		return nil, 0
	}
	if view.Len() == 0 {
		return nil, 0
	}
	if shadowsEnabled(req, resolveWeights(req.Weights, e.weights)) {
		shadowBudget = shadowMatchCap
	}
	return view.Contains, shadowBudget
}

// searchFTS / searchHNSW run the index search for phase 2, through the
// retired-aware variant when this recall skips retired engrams and the index
// supports it.
func (e *ActivationEngine) searchFTS(ctx context.Context, ws [8]byte, query string, k int, isRetired func([16]byte) bool, shadowBudget int) (live, shadows []ScoredID, err error) {
	if isRetired != nil {
		if lf, ok := e.fts.(LiveFTSIndex); ok {
			return lf.SearchLive(ctx, ws, query, k, isRetired, shadowBudget)
		}
	}
	live, err = e.fts.Search(ctx, ws, query, k)
	return live, nil, err
}

func (e *ActivationEngine) searchHNSW(ctx context.Context, ws [8]byte, vec []float32, k int, isRetired func([16]byte) bool, shadowBudget int) (live, shadows []ScoredID, err error) {
	if isRetired != nil {
		if lh, ok := e.hnsw.(LiveHNSWIndex); ok {
			return lh.SearchLive(ctx, ws, vec, k, isRetired, shadowBudget)
		}
	}
	live, err = e.hnsw.Search(ctx, ws, vec, k)
	return live, nil, err
}

func (e *ActivationEngine) phase2(ctx context.Context, req *ActivateRequest, p1 *phase1Result, ws [8]byte) (*candidateSets, error) {
	isRetired, shadowBudget := e.retiredScope(ctx, req, ws)
	return e.phase2WithRetired(ctx, req, p1, ws, isRetired, shadowBudget)
}

func (e *ActivationEngine) phase2WithRetired(ctx context.Context, req *ActivateRequest, p1 *phase1Result, ws [8]byte, isRetired func([16]byte) bool, shadowBudget int) (*candidateSets, error) {
	var sets candidateSets
	k := req.CandidatesPerIndex
	if k <= 0 {
		k = 30
	}

	// Extract time bounds from filters for Phase 3: time-bounded candidate injection.
	since, before, hasTimeBounds := extractTimeBounds(req.Filters)

	// Extract tag filters for tag-scoped candidate seeding. The tag scans reuse the
	// time window (zero since → epoch; zero before → now) so tag-filtered recall
	// combined with explicit time bounds respects both via the ULID-ordered index.
	tagsAll, tagsAny, tagPrefix := extractTagFilters(req.Filters)
	hasTagFilters := len(tagsAll) > 0 || len(tagsAny) > 0 || len(tagPrefix) > 0
	tagSince := since
	if tagSince.IsZero() {
		tagSince = time.Unix(0, 0)
	}
	tagUntil := before
	if tagUntil.IsZero() {
		tagUntil = time.Now()
	}

	// Fast path: when HNSW is nil, there is nothing to parallelize.
	// FTS and RecentActive are both in-memory with sub-10µs latency.
	// Eliminating the errgroup saves goroutine spawn + context derivation overhead
	// (~3-5µs per activation at 12+ concurrent goroutines).
	if e.hnsw == nil || len(p1.embedding) == 0 {
		if e.fts != nil {
			results, shadows, err := e.searchFTS(ctx, ws, p1.queryStr, k, isRetired, shadowBudget)
			if err != nil {
				slog.Warn("activation: fts search degraded", "vault", req.VaultID, "error", err)
			}
			sets.fts = results
			sets.ftsShadow = shadows
		}
		ids, _ := e.store.RecentActive(ctx, ws, k)
		sets.decay = ids

		// Phase 3: Time-bounded candidate injection
		if hasTimeBounds {
			if before.IsZero() {
				before = time.Now()
			}
			ids, _ := e.store.EngramIDsByCreatedRangeNewestFirst(ctx, ws, since, before, k*3)
			sets.time = ids
		}

		// Tag-scoped candidate seeding (fast path).
		if hasTagFilters {
			sets.tag = e.seedTagCandidates(ctx, ws, tagsAll, tagsAny, tagPrefix, tagSince, tagUntil, k*3)
		}

		// PAS: transition candidate retrieval (fast path)
		if req.PASEnabled && e.transStore != nil {
			sets.transition = e.getTransitionCandidates(ctx, ws, req.VaultID, req.PASMaxInjections)
		}

		return &sets, nil
	}

	// Full parallel path: FTS + HNSW + decay + time-bounded scan run concurrently.
	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		if e.fts == nil {
			return nil
		}
		results, shadows, err := e.searchFTS(gctx, ws, p1.queryStr, k, isRetired, shadowBudget)
		if err != nil {
			slog.Warn("activation: fts search degraded", "vault", req.VaultID, "error", err)
			// continue with empty FTS results
			return nil
		}
		sets.fts = results
		sets.ftsShadow = shadows
		return nil
	})

	g.Go(func() error {
		results, shadows, err := e.searchHNSW(gctx, ws, p1.embedding, k, isRetired, shadowBudget)
		if err != nil {
			var dimErr *types.DimMismatchError
			if errors.As(err, &dimErr) {
				p1.embedding = nil
				p1.semanticDegraded = true
				p1.semanticDegradedReason = DegradedDimMismatch
				// The active embedder's dimension does not match this vault's
				// existing vectors (#582). FTS results below still apply — same
				// degrade-not-abort contract as an unreachable embed backend (#578).
				slog.Warn("activation: query embedding dimension does not match vault vectors — recall degraded to BM25-only; run `muninn vault reembed` after changing embedding models",
					"vault", req.VaultID, "query_dim", dimErr.Got, "vault_dim", dimErr.Want)
			} else {
				slog.Warn("activation: hnsw search degraded", "vault", req.VaultID, "err", err)
			}
			return nil
		}
		sets.vector = results
		sets.vectorShadow = shadows
		return nil
	})

	g.Go(func() error {
		ids, err := e.store.RecentActive(gctx, ws, k)
		if err != nil {
			return nil
		}
		sets.decay = ids
		return nil
	})

	// Phase 3: Time-bounded candidate injection (parallel with other indices)
	if hasTimeBounds {
		g.Go(func() error {
			// Default before to now if not specified
			before_ts := before
			if before_ts.IsZero() {
				before_ts = time.Now()
			}
			ids, err := e.store.EngramIDsByCreatedRangeNewestFirst(gctx, ws, since, before_ts, k*3)
			if err != nil {
				return nil
			}
			sets.time = ids
			return nil
		})
	}

	// Tag-scoped candidate seeding (parallel with other indices)
	if hasTagFilters {
		g.Go(func() error {
			sets.tag = e.seedTagCandidates(gctx, ws, tagsAll, tagsAny, tagPrefix, tagSince, tagUntil, k*3)
			return nil
		})
	}

	// PAS: transition candidate retrieval (parallel with other indices)
	if req.PASEnabled && e.transStore != nil {
		g.Go(func() error {
			sets.transition = e.getTransitionCandidates(gctx, ws, req.VaultID, req.PASMaxInjections)
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}
	return &sets, nil
}

// fusedCandidate is a candidate after RRF fusion.
type fusedCandidate struct {
	id              storage.ULID
	rrfScore        float64
	ftsScore        float64
	vectorScore     float64
	inDecayPool     bool
	inTagPool       bool
	hebbianBoost    float64
	transitionBoost float64
}

const (
	rrfK_HNSW       = 40.0
	rrfK_FTS        = 60.0
	rrfK_Transition = 50.0 // PAS: between HNSW and FTS, strong but not dominant
	rrfK_Decay      = 120.0
	rrfK_Time       = 100.0 // time-bounded range scan; lower than decay to deprioritize vs semantic relevance
	rrfK_Tag        = 100.0 // tag-index scan; same tier as time — the post-filter is the correctness gate
)

// phase3RRF merges candidate lists via Reciprocal Rank Fusion.
// Uses index-into-slice instead of map-of-pointers to reduce heap allocations.
func phase3RRF(sets *candidateSets) []fusedCandidate {
	totalCap := len(sets.fts) + len(sets.vector) + len(sets.decay) + len(sets.time) + len(sets.tag) + len(sets.transition) + len(sets.ftsShadow) + len(sets.vectorShadow)
	result := make([]fusedCandidate, 0, totalCap)
	index := make(map[storage.ULID]int, totalCap)

	getOrCreate := func(id storage.ULID) *fusedCandidate {
		if idx, ok := index[id]; ok {
			return &result[idx]
		}
		idx := len(result)
		result = append(result, fusedCandidate{id: id})
		index[id] = idx
		return &result[idx]
	}

	for rank, s := range sets.fts {
		c := getOrCreate(s.ID)
		c.rrfScore += 1.0 / (rrfK_FTS + float64(rank+1))
		c.ftsScore = s.Score
	}

	for rank, s := range sets.vector {
		c := getOrCreate(s.ID)
		c.rrfScore += 1.0 / (rrfK_HNSW + float64(rank+1))
		c.vectorScore = s.Score
	}

	for rank, id := range sets.decay {
		c := getOrCreate(id)
		c.rrfScore += 1.0 / (rrfK_Decay + float64(rank+1))
		c.inDecayPool = true
	}

	// Phase 3: time-bounded candidate injection via RRF
	for rank, id := range sets.time {
		c := getOrCreate(id)
		c.rrfScore += 1.0 / (rrfK_Time + float64(rank+1))
	}

	// Tag-scoped candidate injection via RRF
	for rank, id := range sets.tag {
		c := getOrCreate(id)
		c.rrfScore += 1.0 / (rrfK_Tag + float64(rank+1))
		c.inTagPool = true
	}

	// PAS: transition-predicted candidate injection via RRF
	for rank, id := range sets.transition {
		c := getOrCreate(id)
		c.rrfScore += 1.0 / (rrfK_Transition + float64(rank+1))
	}

	// Retired hits (retiredScope): raw scores only, no rank contribution, so
	// they reach phase 6's COG-28 shadow pass with the same evidence they
	// carried before, but sort below every ranked candidate and never seed
	// the phase 4 boost or phase 5 traversal.
	for _, s := range sets.ftsShadow {
		c := getOrCreate(s.ID)
		if s.Score > c.ftsScore {
			c.ftsScore = s.Score
		}
	}
	for _, s := range sets.vectorShadow {
		c := getOrCreate(s.ID)
		if s.Score > c.vectorScore {
			c.vectorScore = s.Score
		}
	}

	// Exact rrf ties break newest-first (rankorder). This order is a cut:
	// phase 4 boosts only the first 50 and traversal seeds from the head, so an
	// arbitrary (map/insertion) order among equals would decide which tied
	// memories are learned from — and differently on every call.
	sort.Slice(result, func(i, j int) bool {
		if result[i].rrfScore != result[j].rrfScore {
			return result[i].rrfScore > result[j].rrfScore
		}
		return rankorder.Before(result[i].id, result[j].id)
	})
	return result
}

// phase4HebbianBoost applies Hebbian association boost to candidates.
// vaultID is used to scope the activation log to the current vault, preventing
// Hebbian boosts from other vaults from bleeding into this vault's results.
func (e *ActivationEngine) phase4HebbianBoost(ctx context.Context, ws [8]byte, vaultID uint32, candidates []fusedCandidate) {
	recent := e.assocLog.RecentForVault(vaultID, 50)
	if len(recent) == 0 {
		return
	}

	now := e.scoreNow().Unix()
	recentWeights := make(map[storage.ULID]float64, len(recent))
	// recencyTau is a decay TIME CONSTANT (τ), used as exp(-age/τ), not a
	// half-life (2^(-age/h)). The two differ by ln(2): the half-life this
	// τ actually implies is τ·ln(2) ≈ 2495s ≈ 41.6min, not 3600s/1h. Do not
	// rename this back to "halfLife" without also swapping the formula to
	// math.Exp2(-age/h) — internal/storage/association.go's DecayAssocWeights
	// is the worked example of the OTHER (genuine half-life) parameterization.
	const recencyTau = 3600.0
	for _, entry := range recent {
		age := float64(now - entry.At.Unix())
		if age < 0 { // clock skew: activation timestamped in the future
			age = 0
		}
		recencyW := math.Exp(-age / recencyTau)
		for _, id := range entry.EngramIDs {
			if w, ok := recentWeights[id]; !ok || recencyW > w {
				recentWeights[id] = recencyW
			}
		}
	}

	if len(recentWeights) == 0 {
		return
	}

	ids := make([]storage.ULID, len(candidates))
	for i, c := range candidates {
		ids[i] = c.id
	}

	// Cap to top-50 candidates to bound association work per activation cycle.
	if len(ids) > 50 {
		ids = ids[:50]
	}

	// COG-31: symmetric edges (co-activation, relates_to, contradicts) are
	// stored in ONE direction chosen by whichever writer got there first —
	// Hebbian writes older→newer, the neighbour worker writes newer→older.
	// A forward-only read therefore scored a co-activated pair at full
	// strength from one endpoint and ZERO from the other (#800).
	assocMap, err := e.store.GetRankingNeighbors(ctx, ws, ids, 20)
	if err != nil {
		// Degrade LOUDLY (principle #2) — the original bug here was a bare
		// `return` that deleted the entire Hebbian contribution with no log
		// line — and degrade UNIFORMLY: the whole signal is dropped, not half
		// of it.
		//
		// Falling back to GetAssociations was tried and rejected. It keeps the
		// forward half's absolute signal, and in exchange it reinstates exactly
		// the defect #800 fixed: two candidates carrying the same symmetric
		// edge to the same recent engram score w and 0 purely by which
		// orientation their writer picked, and hebbianBoost MULTIPLIES the
		// final score. Preserving some signal at the cost of a fabricated
		// ordering between equally-related candidates is the project's worst
		// failure class, not its second-best outcome — the same reason an
		// unreachable embed backend degrades to BM25-only rather than to a
		// half-applied vector score. Ranking here loses the Hebbian term and
		// stays internally consistent. Pinned by
		// TestHebbianBoost_UnionReadFailurePreservesSymmetricOrder.
		slog.Warn("activation: hebbian ranking-neighbor read failed, boost skipped for this recall",
			"vault", vaultID, "candidates", len(ids), "error", err)
		return
	}

	for i := range candidates {
		assocs := assocMap[candidates[i].id]
		var boost float64
		for _, a := range assocs {
			if rw, ok := recentWeights[a.TargetID]; ok {
				boost += float64(a.Weight) * rw
			}
		}
		if boost > 1.0 {
			boost = 1.0
		}
		candidates[i].hebbianBoost = boost
	}
}

// getTransitionCandidates retrieves PAS candidate IDs from the transition table.
// Looks at the most recent activation for this vault and finds transition targets
// for each result engram from that activation. Returns deduplicated IDs capped
// at maxInjections.
func (e *ActivationEngine) getTransitionCandidates(ctx context.Context, ws [8]byte, vaultID uint32, maxInjections int) []storage.ULID {
	if maxInjections <= 0 {
		maxInjections = 5
	}

	recent := e.assocLog.RecentForVault(vaultID, 1)
	if len(recent) == 0 {
		return nil
	}

	seen := make(map[storage.ULID]struct{})
	var candidates []storage.ULID

	for _, id := range recent[0].EngramIDs {
		targets, err := e.transStore.GetTopTransitions(ctx, ws, [16]byte(id), maxInjections)
		if err != nil {
			slog.Warn("PAS: transition candidate retrieval degraded", "error", err)
			continue
		}
		for _, t := range targets {
			tid := storage.ULID(t.ID)
			if _, dup := seen[tid]; dup {
				continue
			}
			seen[tid] = struct{}{}
			candidates = append(candidates, tid)
			if len(candidates) >= maxInjections {
				return candidates
			}
		}
	}
	return candidates
}

// phase4_5TransitionBoost applies PAS transition boost to candidates.
// For each candidate already in the fused list, checks if it's a transition target
// from the previous activation. If so, sets transitionBoost = normalized count.
func (e *ActivationEngine) phase4_5TransitionBoost(ctx context.Context, ws [8]byte, vaultID uint32, candidates []fusedCandidate) {
	if e.transStore == nil {
		return
	}

	recent := e.assocLog.RecentForVault(vaultID, 1)
	if len(recent) == 0 {
		return
	}

	// Collect all transition targets from each previous result engram.
	transTargets := make(map[storage.ULID]uint32)
	var globalMax uint32

	for _, id := range recent[0].EngramIDs {
		targets, err := e.transStore.GetTopTransitions(ctx, ws, [16]byte(id), 20)
		if err != nil {
			slog.Warn("phase4.5: transition store read degraded", "error", err)
			continue
		}
		for _, t := range targets {
			tid := storage.ULID(t.ID)
			if existing, ok := transTargets[tid]; ok {
				if t.Count > existing {
					transTargets[tid] = t.Count
				}
			} else {
				transTargets[tid] = t.Count
			}
			if t.Count > globalMax {
				globalMax = t.Count
			}
		}
	}

	if len(transTargets) == 0 || globalMax == 0 {
		return
	}

	for i := range candidates {
		if count, ok := transTargets[candidates[i].id]; ok {
			boost := float64(count) / float64(globalMax)
			if boost > 1.0 {
				boost = 1.0
			}
			candidates[i].transitionBoost = boost
		}
	}
}

// traversedCandidate is one node discovered via BFS.
type traversedCandidate struct {
	id         storage.ULID
	propagated float64
	hopPath    []storage.ULID
	// relType is the RelType of the edge this node was reached over — read out
	// of GetRankingNeighbors, which LOSES edge direction by construction
	// (COG-31). It is carried to scoringCandidate and today never read again,
	// which is what makes COG-31's "the traversed RelType is dropped before the
	// response is built" true. Anything that starts reading it is reading a
	// relation whose direction is unknown: a RelSupersedes here may mean this
	// node supersedes the previous hop or the reverse. Ranking on it is fine;
	// presenting it, or deriving a direction from it, is what COG-31 forbids.
	relType uint16
}

// resolveProfile implements the C-B-A traversal profile resolution chain:
//  1. Explicit per-request profile override (A) — if valid, use it.
//  2. Auto-inferred from context phrases (C) — if score >= 2, use inferred.
//  3. Vault Plasticity default (B) — if set, use it.
//  4. Hardcoded "default" profile.
//
// Returns both the resolved profile name and the profile pointer. Never returns nil.
func resolveProfile(req *ActivateRequest) (string, *TraversalProfile) {
	name := strings.ToLower(strings.TrimSpace(req.Profile))
	if name != "" && ValidProfileName(name) {
		return name, GetProfile(name)
	}
	inferredName := InferProfile(req.Context, req.VaultDefault)
	return inferredName, GetProfile(inferredName)
}

// phase4_75ArchiveRestore checks the Bloom filter for archived edges among
// the fused candidate IDs and lazily restores them before BFS traversal.
// False positives from the Bloom filter trigger a cheap storage scan that
// returns immediately when no archive keys are found; false negatives are
// impossible, so no archived edges are silently skipped.
// Returns the set of edges that were restored (src→dst pairs) for forwarding
// to the Cortex via CognitiveForwarder.
func (e *ActivationEngine) phase4_75ArchiveRestore(ctx context.Context, ws [8]byte, candidates []fusedCandidate) []mbp.EdgeRef {
	var restoredEdges []mbp.EdgeRef
	for _, c := range candidates {
		if !e.store.ArchiveBloomMayContain([16]byte(c.id)) {
			continue
		}
		// Restore top-10 direct + top-5 transitive neighbors.
		restored, err := e.store.RestoreArchivedEdgesTransitive(ctx, ws, c.id, 10, 5)
		if err != nil || len(restored) == 0 {
			continue
		}
		for _, dst := range restored {
			restoredEdges = append(restoredEdges, mbp.EdgeRef{
				Src: [16]byte(c.id),
				Dst: [16]byte(dst),
			})
		}
	}
	return restoredEdges
}

// phase5Traverse explores the association graph via level-by-level BFS from top candidates.
// Each BFS level issues a single batched GetAssociations call for all nodes at that depth,
// reducing Pebble iterator opens from O(nodes) to O(hops) — typically 2 calls instead of 200+.
func (e *ActivationEngine) phase5Traverse(
	ctx context.Context,
	req *ActivateRequest,
	ws [8]byte,
	profile *TraversalProfile,
	candidates []fusedCandidate,
) []traversedCandidate {
	if len(candidates) == 0 {
		return nil
	}

	// INERT — this phase has never emitted a candidate on a real corpus (#801).
	// minHopScore and the `baseScore: seed.rrfScore` seeding below both date to
	// the initial commit, where the fusion summed three lists and the best
	// conceivable hop scored 1/41+1/61+1/121 = 0.049048, x1.0 x0.7 = 0.034334
	// against a 0.05 gate: unreachable by construction. Today's unfiltered
	// ceiling is 1/41+1/61+1/121+1/51 = 0.0686559 (the time and tag lists only
	// populate under a filter), so a hop needs weight x boost >= 1.041 while
	// weight <= 1.0 and the default profile only dampens. Measured on a real
	// 3,458-engram production vault with 127,798 edges: 0 hops on 150/150
	// queries, and at a fully-open gate traversal is strictly dominated by
	// raising CandidatesPerIndex (0/150 wins at cap 2+, p < 1e-45, replicated
	// on a second vault). Do NOT "fix" the constant — no threshold formulation
	// is supported, and the reasoning, the discarded circular control and the
	// one open alternative (ACT-R-seeded traversal, with a pre-committed
	// acceptance rule) are in docs/internals/decision-record.md (#801).
	// Pinned by TestPhase5Traverse_InertAtTheMeasuredSeedCeiling.
	const (
		hopPenalty      = 0.7
		minHopScore     = 0.05
		maxBFSNodes     = 500
		maxEdgesPerNode = 10
		maxSeeds        = 20
	)

	seedCount := maxSeeds
	if seedCount > len(candidates) {
		seedCount = len(candidates)
	}

	seen := make(map[storage.ULID]bool, len(candidates)+maxBFSNodes)
	for _, c := range candidates {
		seen[c.id] = true
	}

	type levelItem struct {
		id        storage.ULID
		baseScore float64
		hopDepth  int
		hopPath   []storage.ULID
	}

	// Seed the first level from top candidates.
	currentLevel := make([]levelItem, 0, seedCount)
	for _, seed := range candidates[:seedCount] {
		currentLevel = append(currentLevel, levelItem{
			id:        seed.id,
			baseScore: seed.rrfScore,
			hopDepth:  0,
			hopPath:   []storage.ULID{seed.id},
		})
	}

	var discovered []traversedCandidate
	expanded := 0

	for len(currentLevel) > 0 && expanded < maxBFSNodes {
		// Check context deadline at the start of each BFS level.
		// Each level issues a Pebble batch read; on large vaults with 8-hop depth
		// this can loop many times — abort early if the caller timed out.
		select {
		case <-ctx.Done():
			slog.Warn("activation: bfs truncated by context deadline",
				"vault", req.VaultID, "expanded", expanded)
			return discovered
		default:
		}

		// Collect IDs eligible for expansion at this level.
		ids := make([]storage.ULID, 0, len(currentLevel))
		eligible := currentLevel[:0:len(currentLevel)]
		eligible = eligible[:0]
		for _, item := range currentLevel {
			if item.hopDepth < req.HopDepth {
				ids = append(ids, item.id)
				eligible = append(eligible, item)
			}
		}
		if len(ids) == 0 {
			break
		}

		// One batched Pebble call for the entire level.
		// COG-31: symmetric edges are reachable from either endpoint here, so
		// BFS no longer depends on which direction the writer happened to pick.
		// Directional relations (supersedes, depends_on, ...) stay forward-only
		// — with two deliberate exceptions, so a hop is "the profile allows
		// this relation" and NOT "this relation points this way": the
		// user-defined range (>=0x8000, admitted under principle #4) and legacy
		// blank-valued edges, which decode to relType 0 and are indistinguishable
		// from RelCoActivated (see RelCoActivated in storage/types.go). Both are
		// bounded to ranking and traversal; neither reaches a writer or a
		// direction-presenting surface.
		assocMap, err := e.store.GetRankingNeighbors(ctx, ws, ids, maxEdgesPerNode)
		if err != nil {
			slog.Warn("activation: bfs associations error, truncating traversal",
				"vault", req.VaultID, "hop", eligible[0].hopDepth, "error", err)
			break
		}

		// Fast exit: if no associations exist at this level, deeper levels won't either.
		// Avoids a second BFS round when the corpus has no Hebbian associations yet.
		hasAny := false
		for _, a := range assocMap {
			if len(a) > 0 {
				hasAny = true
				break
			}
		}
		if !hasAny {
			break
		}

		var nextLevel []levelItem
	outer:
		for _, curr := range eligible {
			for _, assoc := range assocMap[curr.id] {
				if seen[assoc.TargetID] {
					continue
				}

				// Profile filtering: skip edges excluded by the traversal profile.
				if !profile.AllowsEdge(assoc.RelType) {
					continue
				}

				boost := float64(profile.BoostFor(assoc.RelType))
				propagated := curr.baseScore * float64(assoc.Weight) * boost * math.Pow(hopPenalty, float64(curr.hopDepth+1))
				if propagated < minHopScore {
					// With per-type boost, weight order alone doesn't guarantee score order.
					// Use continue (not break) so a later low-weight/high-boost edge isn't skipped.
					continue
				}

				seen[assoc.TargetID] = true
				expanded++

				hopPath := make([]storage.ULID, len(curr.hopPath)+1)
				copy(hopPath, curr.hopPath)
				hopPath[len(curr.hopPath)] = assoc.TargetID

				discovered = append(discovered, traversedCandidate{
					id:         assoc.TargetID,
					propagated: propagated,
					hopPath:    hopPath,
					relType:    uint16(assoc.RelType),
				})

				if curr.hopDepth+1 < req.HopDepth {
					nextLevel = append(nextLevel, levelItem{
						id:        assoc.TargetID,
						baseScore: propagated,
						hopDepth:  curr.hopDepth + 1,
						hopPath:   hopPath,
					})
				}

				if expanded >= maxBFSNodes {
					break outer
				}
			}
		}
		currentLevel = nextLevel
	}
	return discovered
}

// scoringCandidate is one phase-6 candidate with the per-index evidence it
// accumulated in phases 2-5. Package-scoped (it was function-local until
// COG-28) so the shadow-match scorer in shadow.go can consume the same
// candidate records the live scoring paths do — the two must never diverge in
// what evidence they see.
type scoringCandidate struct {
	id              storage.ULID
	ftsScore        float64
	vectorScore     float64
	hebbianBoost    float64
	transitionBoost float64
	rrfScore        float64
	hopPath         []storage.ULID
	relType         uint16 // direction-LOST; write-only today — see traversedCandidate.relType
	isTraversed     bool   // true for BFS-only candidates; vectorScore is computed post-load
	inTagPool       bool   // true for tag-seeded candidates; vectorScore is computed post-load when zero
}

// phase6Score computes final scores, applies filters, and builds the result.
func (e *ActivationEngine) phase6Score(
	ctx context.Context,
	req *ActivateRequest,
	ws [8]byte,
	fused []fusedCandidate,
	traversed []traversedCandidate,
	p1 *phase1Result,
) (*ActivateResult, error) {

	w := resolveWeights(req.Weights, e.weights)
	// COG-35: on the ACT-R path rows are ordered by their absolute content
	// score and association evidence only breaks exact ties (content_first.go).
	contentFirst := ContentFirstOrder(req.Weights)

	// semanticDegraded accumulates any semantic-signal failure discovered
	// during scoring (post-load cosine fallback read errors), OR'd with
	// whatever phase1 already found (embed backend unreachable / zero
	// vector) so the final ActivateResult carries one loud, honest signal.
	semanticDegraded := p1.semanticDegraded
	semanticDegradedReason := p1.semanticDegradedReason
	if p1.semanticDegraded {
		redistributeDegradedWeights(&w)
	}

	// Guard: RRF and CGDN are mutually exclusive scoring paths.
	// If both are enabled, RRF takes precedence (checked first below).
	// Log the conflict so operators can fix their plasticity config.
	if w.UseRRFFusion && w.UseCGDN {
		slog.Warn("scoring: both RRF and CGDN enabled -- RRF takes precedence, CGDN ignored")
		w.UseCGDN = false
	}

	// Deduplicate: fused candidates take priority; traversed candidates are
	// only added if their ID has not already appeared in the fused set.
	// Fused candidates are already deduplicated by RRF, so no seen-check needed for them.
	all := make([]scoringCandidate, 0, len(fused)+len(traversed))
	for _, c := range fused {
		all = append(all, scoringCandidate{
			id:              c.id,
			ftsScore:        c.ftsScore,
			vectorScore:     c.vectorScore,
			hebbianBoost:    c.hebbianBoost,
			transitionBoost: c.transitionBoost,
			rrfScore:        c.rrfScore,
			inTagPool:       c.inTagPool,
		})
	}
	// Only run dedup if there are traversed candidates to merge.
	if len(traversed) > 0 {
		seen := make(map[storage.ULID]struct{}, len(fused))
		for _, c := range fused {
			seen[c.id] = struct{}{}
		}
		for _, t := range traversed {
			if _, dup := seen[t.id]; dup {
				continue
			}
			// Route the BFS propagated score to both rrfScore (for RRF mode) and
			// hebbianBoost (for ACT-R/CGDN spreading activation).
			// rrfScore must be non-zero: RRF final = rrfScore × (1 + hebbianBoost + ...)
			// so zero rrfScore silences traversed candidates in RRF mode at any threshold > 0.
			// vectorScore is computed after engrams are loaded.
			all = append(all, scoringCandidate{
				id:           t.id,
				rrfScore:     t.propagated,
				hebbianBoost: math.Min(t.propagated, 1.0),
				hopPath:      t.hopPath,
				relType:      t.relType,
				isTraversed:  true,
			})
		}
	}

	ids := make([]storage.ULID, len(all))
	for i, c := range all {
		ids[i] = c.id
	}

	// The L1 cache access time is read ONLY for the paths that still score
	// with it: weighted_sum and CGDN (computeComponents — honest-clock residual
	// D2: their age terms are additive, so there is no neutral value to pin
	// them to, and removing the clock alone would make their cliff permanent).
	// ACT-R does not read it (computeACTR has no parameter for it) and rrf
	// never did, so on those paths the map is never built: N fewer cache
	// lookups per recall, and no way for a process-local timestamp to reach
	// their scores. The trial-only legacy switch (cognitiontrial build) is the
	// one exception, so its control arm is the pre-honest-clock engine.
	//
	// When it IS read, it is read BEFORE GetEngrams: that load stamps the L1
	// cache (lastAccess = now), which would make every engram look "just
	// accessed". Cache-cold engrams return 0 and fall back to eng.LastAccess.
	var lastAccessNsByID map[storage.ULID]int64
	if !w.UseRRFFusion && (w.UseCGDN || !w.UseACTR || legacyACTRClock()) {
		lastAccessNsByID = make(map[storage.ULID]int64, len(all))
		for _, c := range all {
			if ns := e.store.EngramLastAccessNs(ws, c.id); ns != 0 {
				lastAccessNsByID[c.id] = ns
			}
		}
	}

	// Load full engrams for all candidates in one pass.
	// Previously this was two passes: GetMetadata (all candidates) + GetEngrams (scored subset).
	// Loading full engrams upfront eliminates the second pass entirely — engrams are already
	// in hand when building the activation result. The extra bytes per candidate (~2-8KB vs ~46B
	// for metadata-only) are worth eliminating an entire Pebble read round-trip.
	//
	// A ReadOnly call (the single resolved decision) suppresses the L1
	// cache recency stamp this load would otherwise apply to every
	// candidate it SCORES, not just ones it emits — a scoring pass is not a
	// user access. On ACT-R and rrf the stamp is now only an eviction hint;
	// on weighted_sum/CGDN, EngramLastAccessNs (above) still feeds recency
	// scoring in a LATER call. See storage.ContextWithNoAccessCacheStamp.
	getEngramsCtx := ctx
	if req.ReadOnly {
		getEngramsCtx = storage.ContextWithNoAccessCacheStamp(ctx)
	}
	allEngrams, err := e.store.GetEngrams(getEngramsCtx, ws, ids)
	if err != nil {
		return nil, fmt.Errorf("phase6 get engrams: %w", err)
	}

	// Ownership-lease work-queue visibility (#548): hide engrams checked out by a
	// live lease owned by someone other than the caller, mirroring how soft-deleted
	// engrams are excluded. Staleness is evaluated here against the server clock, so
	// an expired lease never hides anything. Skipped entirely when IncludeLeased is
	// set (admin/debug opt-out).
	leaseFilterNow := time.Now()
	var leaseByID map[storage.ULID]storage.Lease
	if !req.IncludeLeased {
		leases, err := e.store.GetLeases(ctx, ws, ids)
		if err != nil {
			return nil, fmt.Errorf("phase6 get leases: %w", err)
		}
		leaseByID = make(map[storage.ULID]storage.Lease, len(ids))
		for i, id := range ids {
			leaseByID[id] = leases[i]
		}
	}

	// Standing per-vault exclude-tags (#713): drop candidates carrying a
	// vault-excluded tag from recall RANKING. Ranking-only — the engram is
	// neither deleted nor hidden from direct-id/as_of-by-id reads, and still
	// counts toward the vault. An explicit per-request include (tags_all/tags_any
	// naming the tag) overrides the standing exclude, so a caller can always
	// reach an excluded tag on purpose. Built once here; nil when the request
	// carries no exclusions, so the default path is byte-identical to before.
	var excludeTagSet map[string]struct{}
	if len(req.ExcludeTags) > 0 {
		excludeTagSet = make(map[string]struct{}, len(req.ExcludeTags))
		for _, t := range req.ExcludeTags {
			excludeTagSet[t] = struct{}{}
		}
		// Explicit per-request tag includes override the standing exclude.
		reqAll, reqAny, _ := extractTagFilters(req.Filters)
		for _, t := range reqAll {
			delete(excludeTagSet, t)
		}
		for _, t := range reqAny {
			delete(excludeTagSet, t)
		}
	}

	// Filter out soft-deleted engrams (defense-in-depth; HNSW has no delete method).
	// Also filter untrusted engrams when ExcludeUntrusted is set in the request.
	//
	// The lifecycle cut is temporal-view aware (see PassesLifecycle): default
	// recall drops every soft-deleted engram exactly as before, while an
	// explicit historical query (as_of / include_invalid) still reaches a
	// SUPERSEDED predecessor — soft-delete + a closed ValidUntil — because
	// demoting a fact must not erase it. PassesValidity below then decides
	// whether it is nameable at the caller's instant.
	//
	// COG-28 (#763): a candidate refused HERE by the lifecycle cut while
	// carrying the declared-supersession signature (soft-deleted + a CLOSED
	// ValidUntil) is kept aside as a SHADOW, not discarded. It never becomes a
	// result — it is evidence the engine layer may resolve to the declared
	// chain head. The other four predicates below are NOT relaxed for shadows:
	// a candidate the caller may not see does not get to speak through a proxy,
	// so they are evaluated FIRST and a failure of any of them drops the
	// engram from both paths. The predicates are a pure conjunction, so moving
	// the lifecycle cut after them changes no admission decision.
	shadowsOn := shadowsEnabled(req, w)
	var lifecycleShadows []*storage.Engram
	var active []*storage.Engram
	for _, eng := range allEngrams {
		if eng == nil {
			continue
		}
		// Hard trust filter: skip engrams with TrustUntrusted (0x04) when requested.
		// TrustUnset (0x00) is intentionally passed through — it is the zero-value
		// backward-compat alias for TrustInferred, not an "unknown" or untrusted value.
		if req.ExcludeUntrusted && eng.Trust == storage.TrustUntrusted {
			continue
		}
		// Standing exclude-tags: drop candidates carrying a vault-excluded tag
		// from ranking (#713). See excludeTagSet construction above.
		if len(excludeTagSet) > 0 && engramHasExcludedTag(eng, excludeTagSet) {
			continue
		}
		// Work-queue checkout: hide engrams under a live foreign lease.
		if !req.IncludeLeased {
			if l := leaseByID[eng.ID]; l.Live(leaseFilterNow) && l.Owner != req.CallerOwner {
				continue
			}
		}
		if !PassesLifecycle(eng, req.AsOf, req.IncludeInvalid) {
			if shadowsOn && hasSupersessionSignature(eng, leaseFilterNow) {
				lifecycleShadows = append(lifecycleShadows, eng)
			}
			continue
		}
		active = append(active, eng)
	}
	allEngrams = active

	engramByID := make(map[storage.ULID]*storage.Engram, len(allEngrams))
	for _, eng := range allEngrams {
		if eng != nil {
			engramByID[eng.ID] = eng
		}
	}

	// COG-28 shadow lookup. nil (and never allocated) unless a lifecycle
	// refusal with the supersession signature actually occurred, so the default
	// path allocates nothing and every read below is a nil-map read. The
	// VALIDITY-refused half of the signature is added after `now` is taken
	// (those engrams passed the lifecycle cut, so they are already in
	// engramByID and need no second lookup path).
	var shadowEngrams map[storage.ULID]*storage.Engram
	if len(lifecycleShadows) > 0 {
		shadowEngrams = make(map[storage.ULID]*storage.Engram, len(lifecycleShadows))
		for _, eng := range lifecycleShadows {
			shadowEngrams[eng.ID] = eng
		}
	}
	// lookupEngram resolves an id to its loaded engram across BOTH the admitted
	// set and the shadow set. The post-load cosine backfill below must use it:
	// keying only off engramByID would leave an FTS-only shadow at
	// vectorScore == 0 forever, under-scoring the exact evidence COG-28 exists
	// to redirect.
	lookupEngram := func(id storage.ULID) *storage.Engram {
		if eng := engramByID[id]; eng != nil {
			return eng
		}
		return shadowEngrams[id]
	}

	// Compute vectorScore for candidates that entered the pipeline without an HNSW
	// score now that engrams are loaded. Three cases need this:
	//   - BFS-traversed candidates (never in the HNSW pool).
	//   - Tag-seeded candidates that appear in no other pool (vectorScore == 0):
	//     without this, ACT-R/CGDN/legacy contentMatch is zero and the tag hit is
	//     threshold-dropped one layer below the seeding fix (caveat 1 of #607).
	//   - FTS-only candidates (vectorScore == 0, ftsScore > 0): a lexical match that
	//     never ranked into the HNSW top-K otherwise keeps vectorScore=0 forever,
	//     silently dropping its entire semantic evidence term from the ACT-R blend
	//     even though the engram's embedding is right there once loaded (#714-A2).
	// A non-zero vectorScore from the HNSW pool is never overwritten.
	// ftsScore is left at zero: BM25 requires corpus-level IDF statistics unavailable here.
	if len(p1.embedding) > 0 && !p1.semanticDegraded {
		embeds := make([][]float32, len(all))
		var fallbackIdx []int
		var fallbackIDs []storage.ULID
		for i := range all {
			needsCosine := all[i].isTraversed || (all[i].vectorScore == 0 && (all[i].inTagPool || all[i].ftsScore > 0))
			if !needsCosine {
				continue
			}
			eng := lookupEngram(all[i].id)
			if eng == nil {
				continue
			}
			if len(eng.Embedding) > 0 {
				embeds[i] = eng.Embedding
				continue
			}
			fallbackIdx = append(fallbackIdx, i)
			fallbackIDs = append(fallbackIDs, eng.ID)
		}
		if len(fallbackIDs) > 0 {
			if loaded, err := e.store.GetEmbeddings(ctx, ws, fallbackIDs); err == nil {
				for j, idx := range fallbackIdx {
					if j < len(loaded) && len(loaded[j]) > 0 {
						embeds[idx] = loaded[j]
					}
				}
			} else {
				// Fallback read failed: these candidates stay at vectorScore=0
				// (SemanticSimilarity==0, never a crash), but that must never be
				// silent -- without this WARN + flag, a storage hiccup here looks
				// identical to "no semantic evidence exists", which is a
				// plausible-looking wrong answer (principle #2).
				slog.Warn("activation: phase6 post-load cosine fallback failed, candidates degraded to vectorScore=0",
					"vault", req.VaultID, "candidates", len(fallbackIDs), "error", err)
				semanticDegraded = true
				if semanticDegradedReason == "" {
					semanticDegradedReason = DegradedStoredEmbeddingRead
				}
			}
		}
		for i := range all {
			if embed := embeds[i]; len(embed) > 0 {
				all[i].vectorScore = float64(cosineSimilarity32(p1.embedding, embed))
			}
		}
	}

	type scoredItem struct {
		id         storage.ULID
		final      float64
		components ScoreComponents
		hopPath    []storage.ULID
		// admission: AdmissionScored when this row cleared the gate on its own
		// measured evidence, AdmissionTagFilter when it is below the bar and
		// only an explicit tag filter admitted it (COG-5 S1). Carried to
		// ScoredEngram for the #773 band phase; never on the wire.
		admission Admission
	}

	// sortScored is the final ranking on EVERY fusion path (rrf, CGDN, ACT-R,
	// weighted_sum): score descending, exact ties newest-first (rankorder —
	// the same rule the candidate cuts upstream used, so no layer can hide
	// what a later one would have ranked first). A total order on distinct
	// ids, so the result is independent of input order (#698).
	//
	// Under content-first order (COG-35, ACT-R only) `final` IS the absolute
	// content score, and an exact tie is broken by association evidence
	// before the newest-first rule — the same keys as ResultBefore, which the
	// engine's post-pipeline re-sorts use.
	sortScored := func(items []scoredItem) {
		sort.Slice(items, func(i, j int) bool {
			if items[i].final != items[j].final {
				return items[i].final > items[j].final
			}
			if contentFirst {
				ei, ej := AssociationEvidence(items[i].components), AssociationEvidence(items[j].components)
				if ei != ej {
					return ei > ej
				}
			}
			return rankorder.Before(items[i].id, items[j].id)
		})
	}

	now := e.scoreNow()
	scored := make([]scoredItem, 0, len(all))
	// COG-28: shadows produced by the OTHER declared-supersession signature —
	// a still-active record whose ValidUntil was closed (Link(supersedes) /
	// forget(not_true_since)). These pass the lifecycle cut and are refused by
	// PassesValidity inside each scoring path below, so they must be recognised
	// here, against the same `now` those paths use.
	if shadowsOn {
		for _, eng := range allEngrams {
			if eng.State != storage.StateActive || eng.ValidUntil.IsZero() {
				continue
			}
			if PassesValidity(eng, req.AsOf, req.IncludeInvalid, now) {
				continue
			}
			if shadowEngrams == nil {
				shadowEngrams = make(map[storage.ULID]*storage.Engram, 4)
			}
			shadowEngrams[eng.ID] = eng
		}
	}
	var shadowMatches []ShadowMatch

	// RRF fusion path: use Phase 3 RRF scores directly as the final score basis.
	// Rank-based and scale-invariant (Cormack et al. 2009). Cognitive boosts
	// (Hebbian, transition, confidence) are applied after fusion.
	if w.UseRRFFusion {
		for _, c := range all {
			eng := engramByID[c.id]
			if eng == nil || !PassesMetaFilter(eng, req.Filters) || !PassesValidity(eng, req.AsOf, req.IncludeInvalid, now) {
				continue
			}
			final := computeRRFScore(c.rrfScore, c.hebbianBoost, c.transitionBoost, eng)
			// A filter defines the candidate SET; the relevance threshold only
			// RANKS within it. An explicit tag-filter match (inTagPool, already
			// verified by PassesMetaFilter above) must never be dropped for
			// scoring below threshold — otherwise "due:<=today" reminders that
			// are content-unrelated to the query silently vanish. Non-tag
			// candidates are still thresholded normally.
			if final < req.Threshold && !c.inTagPool {
				continue
			}
			// Populate ScoreComponents for observability: report the individual
			// signal scores so callers can understand the composition even though
			// the final score is rank-based. c.ftsScore is already a calibrated,
			// absolute [0,1] coverage score post-#711 — no tanh normalization.
			// SemanticSimilarity reports COG-26's calibrated value for the same
			// reason: RRF's own ranking is rank-based (monotone in raw cosine,
			// so rescale never reorders it — see rescaleSemantic), but the
			// REPORTED value should read the same "how relevant" scale as every
			// other scoring mode.
			normalizedFTS := c.ftsScore
			scored = append(scored, scoredItem{
				id:    c.id,
				final: final,
				components: ScoreComponents{
					SemanticSimilarity:    rescaleSemantic(c.vectorScore, w.SemanticBaseline),
					SemanticSimilarityRaw: c.vectorScore,
					FullTextRelevance:     normalizedFTS,
					// The factors rrf APPLIED: none. Neutral values (1, 1, 0 —
					// AccessFrequency's zero value) say "no attenuation", where
					// the old zero values read as "fully decayed".
					DecayFactor:     1.0,
					Recency:         1.0,
					HebbianBoost:    c.hebbianBoost,
					TransitionBoost: c.transitionBoost,
					Confidence:      float64(eng.Confidence),
					Raw:             c.rrfScore * (1.0 + c.hebbianBoost + c.transitionBoost),
					Final:           final,
				},
				hopPath: c.hopPath,
				// floored=false: the RRF components literal above carries no
				// COG-5 floor — RRF honors inTagPool via its own pool boost.
				admission: admissionOf(final, req.Threshold, c.inTagPool, false),
			})
		}
		sortScored(scored)
		goto cgdnDone
	}

	// CGDN path: two-pass scoring with divisive normalization.
	// Pass 1 computes gated activations a(d) for all candidates; Pass 2 normalizes.
	// This replicates lateral inhibition in hippocampal retrieval: cognitive state
	// multiplicatively gates content relevance, then candidates compete via division.
	//
	// INERT at any positive threshold (#768). `computeComponents` below — the
	// component producer this path uses — never sets ScoreComponents.ContentMatch
	// (that field is only populated by computeACTR); it keeps its Go zero value,
	// 0.0. The gate a few lines down is
	//
	//	absolute := min(min(Raw, ContentMatch), 1.0) * Confidence
	//
	// so `absolute` is exactly 0.0 for every candidate on this path, and
	// `absolute < req.Threshold` drops every non-tag-pool row unless
	// req.Threshold <= 0. CGDN has never returned a live result in a passing
	// configuration for the life of the feature. Pinned by
	// TestPhase6Score_CGDN_InertAtAnyPositiveThreshold; its RED control is the
	// neighbouring TestPhase6Score_CGDNPath (threshold 0.0), which already
	// gets output — proving the pin is not vacuous: threshold 0 emits,
	// threshold > 0 does not, on the identical candidate.
	//
	// The live ratio `r = a(d)^n / denom` just below is NOT unbounded, contra
	// an earlier reading of this code (#768's second claim): the Pass-2 loop
	// only runs `if len(cgdnCands) > 0`, and in that branch `denom = sigma^n +
	// sum(a_i^n)` includes the candidate's own a(d)^n term in the sum, so
	// `denom >= a(d)^n` and `r <= 1` by construction for every live row. The
	// measured 8649.0 blowup came from the SHADOW pass below, over an EMPTY
	// live pool, which is why that pass clamps explicitly and the live pass
	// does not need to.
	//
	// Do NOT "fix" ContentMatch here as a standalone patch: #805 found the
	// Hebbian rescue floor (`epsilon` in computeGatedActivation) sitting 20x
	// above the steady-state Hebbian edge weight, so wiring ContentMatch alone
	// would surface a mechanism whose OWN floor still discards the entire live
	// Hebbian population. See docs/internals/decision-record.md (#768/#805)
	// before touching either constant.
	if w.UseCGDN {
		type cgdnItem struct {
			c interface {
				getBase() (storage.ULID, float64, float64, float64, []storage.ULID)
			}
			eng        *storage.Engram
			activation float64
			components ScoreComponents
			hopPath    []storage.ULID
		}

		// Pass 1: compute gated activations for all valid candidates.
		type cgdnCandidate struct {
			id         storage.ULID
			activation float64
			components ScoreComponents
			hopPath    []storage.ULID
			inTagPool  bool
		}
		cgdnCands := make([]cgdnCandidate, 0, len(all))
		for _, c := range all {
			eng := engramByID[c.id]
			if eng == nil || !PassesMetaFilter(eng, req.Filters) || !PassesValidity(eng, req.AsOf, req.IncludeInvalid, now) {
				continue
			}
			// Compute component scores (reuse existing helpers for decay, FTS normalization etc.)
			comp := computeComponents(c.vectorScore, c.ftsScore, c.hebbianBoost, eng, lastAccessNsByID[c.id], now, w)
			// Gated activation: content relevance × cognitive gate
			a := computeGatedActivation(comp.SemanticSimilarity, comp.FullTextRelevance, comp.DecayFactor, comp.HebbianBoost, w)
			reportCGDNApplied(&comp)
			cgdnCands = append(cgdnCands, cgdnCandidate{
				id: c.id, activation: a, components: comp, hopPath: c.hopPath, inTagPool: c.inTagPool,
			})
		}

		// σ and the divisive-normalization denominator are computed over the
		// LIVE candidates only — COG-28 shadows are structurally excluded (see
		// the ACT-R pass for the full rationale). With an empty live pool there
		// is no measured operating point, so σ falls back to the same 0.01 the
		// degenerate-median branch already uses.
		sigma := 0.01
		n := w.CGDNPower
		denom := math.Pow(sigma, n)
		if len(cgdnCands) > 0 {
			// Compute σ = median activation (self-calibrating operating point).
			acts := make([]float64, len(cgdnCands))
			for i, cc := range cgdnCands {
				acts[i] = cc.activation
			}
			sort.Float64s(acts)
			sigma = acts[len(acts)/2]
			if sigma <= 0 {
				sigma = 0.01
			}

			var denomSum float64
			for _, a := range acts {
				denomSum += math.Pow(a, n)
			}
			denom = math.Pow(sigma, n) + denomSum

			// Pass 2: compute R(d) = a(d)^n / denom, apply confidence, threshold.
			for _, cc := range cgdnCands {
				r := math.Pow(cc.activation, n) / denom
				final := r * cc.components.Confidence
				// Absolute, cross-query-comparable aboutness (see the gate below).
				//
				// ORDERING IS LOAD-BEARING (#773 R4): `absolute` reads
				// cc.components.Raw and MUST be computed BEFORE Raw is
				// overwritten with the CGDN ratio `r` five lines down. A
				// refactor that reorders those two statements silently
				// corrupts AbsoluteScore — and therefore the abstention gate
				// AND every relevance band — on this path.
				absolute := math.Min(math.Min(cc.components.Raw, cc.components.ContentMatch), 1.0) *
					cc.components.Confidence
				cc.components.AbsoluteScore = absolute
				// Tag-filter matches bypass the relevance threshold — the filter
				// defines the set (see the RRF path above for the full rationale).
				if absolute < req.Threshold && !cc.inTagPool {
					continue
				}
				cc.components.Raw = r
				cc.components.Final = final
				scored = append(scored, scoredItem{
					id: cc.id, final: final, components: cc.components, hopPath: cc.hopPath,
					// ContentMatchFloored is structurally false on this path —
					// computeComponents applies no COG-5 floor — passed through
					// so the two producers cannot drift apart silently.
					admission: admissionOf(absolute, req.Threshold, cc.inTagPool,
						cc.components.ContentMatchFloored),
				})
			}
		}

		// COG-28 shadow pass — same functions, same gate quantity, same
		// threshold; denominator taken from the live pool (never contributed to).
		shadowMatches = collectShadowMatches(all, shadowEngrams, req, func(c scoringCandidate, eng *storage.Engram) (float64, float64, ScoreComponents) {
			comp := computeComponents(c.vectorScore, c.ftsScore, c.hebbianBoost, eng, lastAccessNsByID[c.id], now, w)
			a := computeGatedActivation(comp.SemanticSimilarity, comp.FullTextRelevance, comp.DecayFactor, comp.HebbianBoost, w)
			reportCGDNApplied(&comp)
			absolute := math.Min(math.Min(comp.Raw, comp.ContentMatch), 1.0) * comp.Confidence
			// Clamped to 1.0: with an EMPTY live pool the denominator
			// degenerates to sigma^n over the 0.01 fallback, and an unclamped
			// shadow r explodes unbounded (8649.0 Final measured) — a number a
			// head would then be injected at. Unreachable today only because a
			// PRE-EXISTING CGDN defect keeps this exact shape from arising
			// through the pipeline (the live CGDN path is likewise unclamped;
			// that defect is deliberately NOT fixed here). The clamp makes the
			// trap unrepresentable rather than merely unvisited.
			r := math.Min(math.Pow(a, n)/denom, 1.0)
			final := r * comp.Confidence
			comp.AbsoluteScore = absolute
			comp.Raw = r
			comp.Final = final
			return final, absolute, comp
		})

		sortScored(scored)
		goto cgdnDone
	}

	// ACT-R path: two-pass with per-query normalization.
	// Pass 1 collects raw scores; for fresh engrams softplus(B(M)) exceeds the
	// median-activation denominator, so raw > 1.0. The old hard clamp at 1.0
	// collapsed all saturated scores to the same value, destroying ranking in
	// new vaults (issue #331). Pass 2 rescales by the query's max raw score
	// when saturation occurred. For mature vaults where max raw ≤ 1.0 the
	// scale factor is 1.0 — behaviour is identical to the old path.
	if w.UseACTR {
		type actrCandidate struct {
			id         storage.ULID
			components ScoreComponents
			hopPath    []storage.ULID
			inTagPool  bool
		}
		actrCands := make([]actrCandidate, 0, len(all))
		maxRaw := 0.0
		for _, c := range all {
			eng := engramByID[c.id]
			if eng == nil || !PassesMetaFilter(eng, req.Filters) || !PassesValidity(eng, req.AsOf, req.IncludeInvalid, now) {
				continue
			}
			components := scoreACTR(c.vectorScore, c.ftsScore, c.hebbianBoost, c.transitionBoost, eng, lastAccessNsByID[c.id], now, w, c.inTagPool)
			if components.Raw > maxRaw {
				maxRaw = components.Raw
			}
			actrCands = append(actrCands, actrCandidate{id: c.id, components: components, hopPath: c.hopPath, inTagPool: c.inTagPool})
		}
		// Rescale all raw scores by 1/maxRaw when any candidate saturated above 1.0.
		// This preserves the [0,1] contract and relative ranking without altering the
		// formula for mature vaults where scores already spread below 1.0.
		scale := 1.0
		if maxRaw > 1.0 {
			scale = 1.0 / maxRaw
		}
		for _, cc := range actrCands {
			raw := math.Min(cc.components.Raw*scale, 1.0)
			final := raw * cc.components.Confidence
			// THE ABSTENTION GATE IS MEASURABLY WRONG, AND THE FIX IS BLOCKED
			// ON A CONSTANT IN ANOTHER FILE. Read this before touching it.
			//
			// `final` is query-relative in two ways that make it unusable as a
			// relevance bar, and both are live defects:
			//
			//  1. THE ARGMAX EXEMPTION. scale = 1/maxRaw pins the top candidate
			//     to raw exactly 1.0, so its final is exactly its Confidence —
			//     which clears any threshold <= 1.0 unconditionally. Whenever
			//     any candidate saturates (the ACT-R prior reaches 3.24x at full
			//     Hebbian boost, so a memory co-activated moments ago routinely
			//     does), the best candidate of a GARBAGE query is exempt from
			//     abstention and is reported at ~1.0. That is where a query for
			//     a fact that was never stored comes back "confident".
			//  2. THE MIRROR IMAGE. The same rescale divides every OTHER
			//     candidate by maxRaw, so one hot neighbour pushes a genuine
			//     sub-max match below the bar. Same mechanism, opposite failure:
			//     answerable queries returning nothing.
			//
			// And the prior itself has no business in the bar: it spans ~0.03
			// (cold) to 3.24+ (Hebbian-hot), so gating `ContentMatch x prior`
			// holds a recently-touched memory to a relevance bar up to 32x lower
			// than an untouched one. Recency then substitutes for aboutness —
			// and COG-26's b=0.520, which was derived by placing the measured
			// noise ceiling at ContentMatch 0.095 just under a 0.1 gate, stops
			// being the floor production actually enforces.
			//
			// The fix is to gate on the ABSOLUTE evidence instead — ContentMatch,
			// attenuated by the prior only where the prior attenuates, never
			// amplified by it, never rescaled by what else happened to be in this
			// query's pool — times Confidence. (Since the honest clock, increment
			// 1, the ACT-R prior never attenuates: the base level is pinned at
			// bLevelCap, so for ACT-R this is exactly min(ContentMatch, 1) x
			// Confidence. Age no longer retires a memory; supersession and a
			// declared valid_until do.)
			// Ranking would be untouched: `final` still orders the results, so
			// Hebbian and PAS keep their full power to PROMOTE a relevant memory;
			// they just could not promote an irrelevant one past the bar.
			//
			// MEASURED (abstention_gate_measure_test.go, 18-engram synthetic
			// corpus, real bge-small, 12 answerable paraphrases / 16 nonsense
			// probes, both arms over an identical scored pool):
			//
			//	threshold 0.10   NDCG@5 0.5508 -> 0.6410   FPR 43.8% -> 6.2%
			//	(deterministic since the harness pinned its hot set and age; the
			//	earlier flaky runs understated the old gate's FPR as 12.5-31%)
			//	threshold 0.50   NDCG@5 0.2500 -> 0.0000   FPR  0.0% -> 0.0%
			//
			// At the ENGINE default (0.10, engine.go:2406 — the value COG-26's
			// b=0.520 was calibrated against) the absolute gate wins BOTH metrics
			// outright: better answerable recall AND half the false-positive rate,
			// with average false-positive depth falling 2.5 -> 1.0.
			//
			// At the SURFACE default it collapses to zero recall, and the reason
			// is the finding, not a flaw in the fix: ContentMatch is structurally
			// capped at w_sem (0.6) for a semantic-only match and w_fts (0.4) for
			// a lexical-only one, so NO honest absolute score reaches 0.5 without
			// near-verbatim wording (cos >= 0.9200). Recall at the 0.5 surface
			// default therefore works TODAY ONLY BECAUSE the max-rescale inflates
			// the argmax to 1.0 — the very same line that hands unanswerable
			// queries a confident hit. The confident-garbage and the
			// phrasing-sensitive misses are one mechanism, and 0.5 is survivable
			// only while that mechanism lies.
			//
			// This landed as a coupled change: (1) this gate -> `absolute`, and
			// (2) threshold ownership centralized in the ENGINE's fusion-aware
			// COG-6 coerce (ACT-R 0.1, weighted_sum 0.5, rrf 0.001) with the MCP
			// surface forwarding 0 like every other transport. Shipping (1)
			// against a 0.5 bar takes recall to near-zero; a 0.1 bar without (1)
			// leaves the argmax exemption intact. Pinned by TestAbstention_* in
			// this package. (An early draft edited rest/server.go:1772 as "the
			// REST recall default" — that line is SUBSCRIBE, a different
			// formula; REST /activate has no surface default.)
			//
			// ORDERING IS LOAD-BEARING (#773 R4): this reads the UNSCALED
			// cc.components.Raw and MUST stay above the `cc.components.Raw =
			// raw` assignment below. Reordering those two statements replaces
			// the absolute quantity with the per-query-rescaled one and
			// silently corrupts the abstention gate AND every relevance band.
			absolute := math.Min(math.Min(cc.components.Raw, cc.components.ContentMatch), 1.0) *
				cc.components.Confidence
			cc.components.AbsoluteScore = absolute
			// Tag-filter matches bypass the relevance threshold — the filter
			// defines the set (see the RRF path above for the full rationale).
			// GATE ON `absolute`, NOT `final`: `final` is divided by this query's
			// max, which pins the argmax to exactly its Confidence and so exempts
			// the best candidate of ANY query — including an unanswerable one —
			// from abstention. `final` still ORDERS the results.
			if absolute < req.Threshold && !cc.inTagPool {
				continue
			}
			// COG-35: under content-first order the score that orders the
			// rows IS the absolute content score. Raw keeps the boosted,
			// per-query-rescaled activation for the record (it is what the
			// Hebbian/PAS prior did to this row), but it no longer orders
			// anything: association evidence is reported in HebbianBoost /
			// TransitionBoost and breaks only exact ties (sortScored).
			if contentFirst {
				final = absolute
			}
			cc.components.Raw = raw
			cc.components.Final = final
			scored = append(scored, scoredItem{id: cc.id, final: final, components: cc.components, hopPath: cc.hopPath,
				admission: admissionOf(absolute, req.Threshold, cc.inTagPool,
					cc.components.ContentMatchFloored)})
		}
		// COG-28 shadow pass. Deliberately a SECOND pass over a disjoint
		// candidate set: `scale` above was computed from maxRaw over the LIVE
		// pool only, so a hot superseded predecessor structurally cannot
		// rescale the live result set (design §4.2 / risk 2 — the bad state is
		// unrepresentable, not merely avoided). The shadow's own final is then
		// computed USING that live scale, so an injected head lands on the same
		// scale as every other row. Same formula, same gate quantity
		// (AbsoluteScore), same req.Threshold as the live path two lines above.
		shadowMatches = collectShadowMatches(all, shadowEngrams, req, func(c scoringCandidate, eng *storage.Engram) (float64, float64, ScoreComponents) {
			// THE TAG-POOL BYPASS IS DELIBERATELY NOT APPLIED (shadow.go): a
			// shadow is evidence, not a returned row, so it must never be
			// admitted on the tagMatchFloor alone — pass inTagPool=false,
			// never c.inTagPool.
			comp := scoreACTR(c.vectorScore, c.ftsScore, c.hebbianBoost, c.transitionBoost, eng, lastAccessNsByID[c.id], now, w, false)
			absolute := math.Min(math.Min(comp.Raw, comp.ContentMatch), 1.0) * comp.Confidence
			raw := math.Min(comp.Raw*scale, 1.0)
			final := raw * comp.Confidence
			if contentFirst {
				// COG-35: an injected head lands at its predecessor's
				// CONTENT score, on the same scale as every other row.
				final = absolute
			}
			comp.AbsoluteScore = absolute
			comp.Raw = raw
			comp.Final = final
			return final, absolute, comp
		})
		sortScored(scored)
		goto cgdnDone
	}

	// Legacy weighted-sum path: used when neither CGDN nor ACT-R is active (DisableACTR=true).
	for _, c := range all {
		eng := engramByID[c.id]
		if eng == nil || !PassesMetaFilter(eng, req.Filters) || !PassesValidity(eng, req.AsOf, req.IncludeInvalid, now) {
			continue
		}
		components := computeComponents(c.vectorScore, c.ftsScore, c.hebbianBoost, eng, lastAccessNsByID[c.id], now, w)
		final := components.Final
		// Absolute score is reported here for parity, but this LEGACY
		// weighted-sum path (DisableACTR) is NOT gated on it: ContentMatch is the
		// ACT-R aboutness term, and this path does not compute a comparable
		// quantity — gating on it would silently change legacy scoring semantics.
		// Same reasoning as the RRF path above.
		components.AbsoluteScore = math.Min(math.Min(components.Raw, components.ContentMatch), 1.0) * components.Confidence
		// Tag-filter matches bypass the relevance threshold — the filter
		// defines the set (see the RRF path above for the full rationale).
		if final < req.Threshold && !c.inTagPool {
			continue
		}
		// ContentMatchFloored is structurally false here (computeComponents
		// applies no COG-5 floor); passed through, not hardcoded, so the
		// producers cannot drift apart silently.
		scored = append(scored, scoredItem{id: c.id, final: final, components: components, hopPath: c.hopPath,
			admission: admissionOf(final, req.Threshold, c.inTagPool,
				components.ContentMatchFloored)})
	}
	// COG-28 shadow pass, weighted_sum edition: this path gates on Final, so
	// shadows are gated on Final too — the same quantity, per design §4.2, so
	// explain and recall cannot disagree about what "would have cleared the
	// bar" means. There is no per-query normalization on this path, so there is
	// nothing for a shadow to leak into.
	shadowMatches = collectShadowMatches(all, shadowEngrams, req, func(c scoringCandidate, eng *storage.Engram) (float64, float64, ScoreComponents) {
		comp := computeComponents(c.vectorScore, c.ftsScore, c.hebbianBoost, eng, lastAccessNsByID[c.id], now, w)
		comp.AbsoluteScore = math.Min(math.Min(comp.Raw, comp.ContentMatch), 1.0) * comp.Confidence
		return comp.Final, comp.Final, comp
	})
	sortScored(scored)

cgdnDone:
	totalFound := len(scored)
	// COG-35: a content-first caller that cuts after its own post-pipeline
	// phases gets every gated row (see ActivateRequest.DeferTruncation).
	if len(scored) > req.MaxResults && !(req.DeferTruncation && contentFirst) {
		scored = scored[:req.MaxResults]
	}

	// Count of candidates that cleared the relevance gate, captured BEFORE the
	// structured filter so abstention can tell "nothing was relevant" from
	// "relevant things were filtered out" (see AbstainedReason below).
	clearedThreshold := len(scored)

	// Apply structured filter if provided (post-retrieval predicate).
	// This is applied AFTER RRF scoring and confidence checks, as the final step.
	if req.StructuredFilter != nil {
		filtered := make([]scoredItem, 0, len(scored))
		for _, s := range scored {
			eng := engramByID[s.id]
			if eng == nil {
				continue
			}
			if req.StructuredFilter.Match(eng) {
				filtered = append(filtered, s)
			}
		}
		scored = filtered
	}

	activations := make([]ScoredEngram, 0, len(scored))
	for _, s := range scored {
		eng := engramByID[s.id]
		if eng == nil {
			continue
		}
		// Build hopConcepts post-truncation: only for surviving items, saving
		// allocation for all candidates that were filtered or truncated away.
		var hopConcepts []string
		if len(s.hopPath) > 0 {
			hopConcepts = make([]string, 0, len(s.hopPath))
			for _, hopID := range s.hopPath {
				if hopEng := engramByID[hopID]; hopEng != nil {
					hopConcepts = append(hopConcepts, hopEng.Concept)
				}
			}
		}
		var why string
		if req.IncludeWhy {
			why = buildWhyOrdered(eng, s.components, s.hopPath, hopConcepts, p1.queryStr, w.UseACTR, contentFirst)
		}
		activations = append(activations, ScoredEngram{
			Engram:      eng,
			Score:       s.final,
			Components:  s.components,
			Why:         why,
			HopPath:     append([]storage.ULID(nil), s.hopPath...),
			HopConcepts: hopConcepts,
			Dormant:     !w.UseACTR && eng.Relevance <= minFloor*1.1,
			Admission:   s.admission,
		})
	}

	// Abstention: the pipeline ran and deliberately returned nothing. Naming
	// WHICH emptiness this is costs one branch and is the difference between a
	// caller that can say "nothing in this vault is about that" and one that
	// can only fall silent — the failure mode that makes a confident irrelevant
	// hit look preferable to an honest empty list.
	abstained, abstainReason := false, ""
	if len(activations) == 0 {
		abstained = true
		switch {
		case len(all) == 0:
			abstainReason = AbstainNoCandidates
		case clearedThreshold > 0:
			abstainReason = AbstainFiltered
		default:
			abstainReason = AbstainBelowThreshold
		}
	}

	return &ActivateResult{
		QueryID:                newQueryID(),
		Activations:            activations,
		TotalFound:             totalFound,
		SemanticDegraded:       semanticDegraded,
		SemanticDegradedReason: semanticDegradedReason,
		Abstained:              abstained,
		AbstainedReason:        abstainReason,
		ShadowMatches:          shadowMatches,
		Calibration:            relevanceCalibration(w),
	}, nil
}

// relevanceCalibration reports the scale this run's AbsoluteScores live on
// (#773). Reads the RESOLVED weights — the single site that decided which
// scoring math actually ran — so the engine-layer band phase can never band
// against a mode or a ceiling the run did not use.
func relevanceCalibration(w resolvedWeights) RelevanceCalibration {
	mode := FusionACTR
	switch {
	case w.UseRRFFusion:
		// Resolved above: rrf wins over cgdn when both are set.
		mode = FusionRRF
	case w.UseCGDN:
		mode = FusionCGDN
	case !w.UseACTR:
		mode = FusionWeightedSum
	}
	return RelevanceCalibration{
		// The structural maximum an honest ContentMatch can reach:
		// w_sem*semCal + w_fts*ftsCoverage with both channels saturated.
		ContentCeiling:             w.SemanticSimilarity + w.FullTextRelevance,
		FusionMode:                 mode,
		SemanticBaseline:           w.SemanticBaseline,
		BaselineExplicitlyDisabled: w.SemanticFloorDisabled,
	}
}

// computeComponents calculates all scoring components for a candidate engram.
// Accepts *storage.Engram directly — avoids a separate GetMetadata call in phase6.
// lastAccessNs is the nanosecond timestamp of last cache access (0 if not cached).
//
// NOTE (#768): the returned ScoreComponents does NOT set ContentMatch — that
// field is only populated by computeACTR. computeComponents is the producer
// used by both the legacy weighted-sum path AND the CGDN path; weighted-sum
// never reads ContentMatch, so this was harmless there, but CGDN's abstention
// gate does read it (`min(Raw, ContentMatch)`), which makes CGDN inert at any
// positive threshold. See the INERT comment at the CGDN branch in phase6Score.
func computeComponents(vectorScore, ftsScore, hebbianBoost float64, eng *storage.Engram, lastAccessNs int64, now time.Time, w resolvedWeights) ScoreComponents {
	const accessFreqSaturation = 100.0
	const recencyHalfLifeDays = 7.0

	accessFreq := math.Log1p(float64(eng.AccessCount)) / math.Log1p(accessFreqSaturation)
	if accessFreq > 1.0 {
		accessFreq = 1.0
	}

	// Use cache lastAccess if available (reflects actual recall time); else use persisted eng.LastAccess.
	var lastAccess time.Time
	if lastAccessNs > 0 {
		lastAccess = time.Unix(0, lastAccessNs)
	} else {
		lastAccess = eng.LastAccess
	}
	// Treat an unset LastAccess (zero time, or the pre-2000 ERF overflow
	// sentinel) as "just now" — an engram that has never been accessed, exactly
	// as computeACTR does. Without this, a zero LastAccess gives daysSince ~=
	// 740,000: recency 0 and decayFactor pinned at its 0.05 floor, which on a
	// weighted_sum vault scored an otherwise-perfect row 0.42 against COG-6's 0.5
	// default threshold — a silently-EMPTY recall (#810). This guard is
	// independent of the write-side and ERF-side fixes in #810: it defends
	// records already at rest and any future writer, and on its own it fully
	// covers the scoring half of the repair.
	if storage.IsUnsetTimestamp(lastAccess) {
		lastAccess = now
	}
	daysSince := now.Sub(lastAccess).Hours() / 24.0
	// Clamp clock skew: a future LastAccess (NTP step, or a cache timestamp
	// ahead of wall clock) yields a negative daysSince, which would push recency
	// and the decay factor above 1.0. Treat it as "just accessed".
	if daysSince < 0 {
		daysSince = 0
	}
	recency := math.Exp(-daysSince * math.Log(2) / recencyHalfLifeDays)

	decayFactor := math.Max(0.05, math.Exp(-daysSince/float64(eng.Stability)))

	// ftsScore is ALREADY a calibrated, absolute [0,1] coverage score (see
	// fts.Index.Search and COG-24) — no further normalization needed. Before
	// #711 this applied math.Tanh() to squash raw unbounded BM25 into [0,1];
	// that saturated by x≈3 (real BM25 magnitudes ran 2-40), making a single
	// common-word match indistinguishable from a genuine multi-term match.
	normalizedFTS := ftsScore

	// COG-26: rescale raw cosine by the embed model's measured anisotropy
	// noise baseline before it feeds the weighted sum — see rescaleSemantic.
	// Reported SemanticSimilarity below is ALSO the calibrated value (not raw
	// cosine): mirrors #711/COG-24's FullTextRelevance, which reports an
	// absolute calibrated coverage score rather than raw BM25 — a caller
	// reading score_components should see "how relevant", not a raw distance
	// metric whose 0.50 might mean noise for one embed model and strong
	// signal for another.
	semCal := rescaleSemantic(vectorScore, w.SemanticBaseline)

	raw := w.SemanticSimilarity*semCal +
		w.FullTextRelevance*normalizedFTS +
		w.DecayFactor*decayFactor +
		w.HebbianBoost*hebbianBoost +
		w.AccessFrequency*accessFreq +
		w.Recency*recency

	if raw > 1.0 {
		raw = 1.0
	}
	if raw < 0.0 {
		raw = 0.0
	}

	conf := float64(eng.Confidence)

	return ScoreComponents{
		SemanticSimilarity:    semCal,
		SemanticSimilarityRaw: vectorScore,
		FullTextRelevance:     normalizedFTS, // normalized [0,1), not raw BM25
		DecayFactor:           decayFactor,
		HebbianBoost:          hebbianBoost,
		AccessFrequency:       accessFreq,
		Recency:               recency,
		Confidence:            conf,
		Raw:                   raw,
		Final:                 raw * conf,
	}
}

// reportCGDNApplied makes a CGDN score card report what CGDN APPLIED: its gate
// multiplies in the decay factor (computeGatedActivation) but never recency or
// access frequency, so those report the neutral 1 and 0.
func reportCGDNApplied(c *ScoreComponents) {
	c.Recency = 1.0
	c.AccessFrequency = 0
}

// actrDenominator is the precomputed normalization denominator used in computeACTR.
// It equals 1 + softplus(0) = 1 + ln(1 + exp(0)) = 1 + ln(2) ≈ 1.6931471805599453.
// Precomputing this constant avoids recomputing softplus(0) on every engram scored.
const actrDenominator = 1.6931471805599453

// rescaleSemantic applies the COG-26 baseline-calibrated relevance transform
// to a raw cosine similarity:
//
//	semCal = max(0, (cos - b) / (1 - b))
//
// b is the embed model's measured anisotropy noise baseline (resolved
// upstream from the per-embedder registry, internal/plugin/embed/baseline.go,
// or a per-vault plasticity override — never guessed here). b<=0 is the
// identity transform: unresolved/unregistered models and direct/library
// callers who never set Weights.SemanticBaseline see unchanged pre-COG-26
// behavior. This mirrors internal/plugin/embed.Rescale exactly; duplicated
// (not imported) to avoid a package cycle — embed already imports
// engine/activation for its Embedder adapter.
func rescaleSemantic(cos, b float64) float64 {
	if b <= 0 || b >= 1 {
		return cos
	}
	v := (cos - b) / (1 - b)
	if v < 0 {
		return 0
	}
	return v
}

// tagMatchFloor is the minimum content-match value granted to candidates that
// matched an explicit tag filter (inTagPool=true), under ACT-R scoring (COG-5
// amendment for S1). Rationale for 0.1: genuine content matches (semantic
// cosine similarity or normalized FTS relevance) typically land in the
// 0.5-0.9 range for anything a human would call "relevant" — 0.1 sits well
// below that band, so a real content match always outranks a floored
// tag-only hit. It is comfortably above zero so that, combined with a
// non-trivial base-level/confidence, an explicit tag-filter match survives
// the default activation threshold (0.3) instead of being silently dropped.
const tagMatchFloor = 0.1

// softplus computes ln(1 + exp(x)), mapping (-inf,+inf) to (0,+inf).
// Used as the activation function in ACT-R scoring: ensures the contextual prior
// is always positive and smoothly transitions from near-zero to near-linear.
// Numerically stable: for large positive x, softplus(x) ≈ x; for large negative x, ≈ exp(x).
func softplus(x float64) float64 {
	if x > 20 {
		return x // avoid overflow: softplus(x) ≈ x for large x
	}
	return math.Log1p(math.Exp(x))
}

// cosineSimilarity32 computes cosine similarity between two float32 vectors.
// Returns 0 for empty or mismatched-length inputs.
// Uses the same unrolled 4-wide dot product as the HNSW index for consistency.
func cosineSimilarity32(a, b []float32) float32 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float32
	i := 0
	for ; i+3 < len(a); i += 4 {
		dot += a[i]*b[i] + a[i+1]*b[i+1] + a[i+2]*b[i+2] + a[i+3]*b[i+3]
		na += a[i]*a[i] + a[i+1]*a[i+1] + a[i+2]*a[i+2] + a[i+3]*a[i+3]
		nb += b[i]*b[i] + b[i+1]*b[i+1] + b[i+2]*b[i+2] + b[i+3]*b[i+3]
	}
	for ; i < len(a); i++ {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (float32(math.Sqrt(float64(na))) * float32(math.Sqrt(float64(nb))))
}

// bLevelCap is the ACT-R base-level's saturation value: the unique B at which
// softplus(B) = actrDenominator, i.e. where the base level alone leaves
// raw = contentMatch (a prior of exactly 1). ln(e^1.693 - 1) ~= 1.489.
var bLevelCap = math.Log(math.Exp(actrDenominator) - 1)

// computeACTR computes the ACT-R scoring components for a candidate engram.
//
//	Score = ContentMatch x softplus(B + scale x (Hebbian + transition)) / actrDenominator x Confidence
//	B     = bLevelCap, for every engram (honest clock, increment 1)
//
// THE BASE LEVEL IS NEUTRAL AND CONSTANT. softplus(bLevelCap)/actrDenominator
// = 1 exactly, so with no association boost Raw = ContentMatch and the gate's
// absolute score is min(ContentMatch, 1) x Confidence. Age, access count, the
// persisted LastAccess and the L1 cache clock are NOT inputs: this function has
// no parameter through which the cache timestamp could arrive (principle #3 —
// the hidden clock is unrepresentable here, not merely ignored). Before this,
// B decayed with time since the last L1-cache stamp — which any load reset and
// a restart wiped — so the same persisted memory was rank 1 in a warm process
// and gated out in a cold one (a 400-day exact match came back empty).
//
// What is given up, stated plainly: when two undeclared versions of a fact
// both match a query, the one phrased closer to the query ranks first even if
// it is older. Exact ties go to the newer (rankorder). A bounded per-vault
// salience term (age + earned use) is increment 2; it may raise the prior
// above neutral for RANKING only — the gate's min(Raw, ContentMatch) already
// keeps it from admitting a weaker match — and may never lower it.
//
// ContentMatch gates the score: zero relevance = zero score. Hebbian and PAS
// boosts still multiply the prior above 1 (up to ~3.24x at full boost) and so
// still promote a relevant memory in RANKING; they cannot lift it past the gate.
//
// Reported components carry the values scoring APPLIED: DecayFactor and
// Recency are the neutral 1.0 (no attenuation was applied), AccessFrequency is
// 0 (access history contributes nothing). A computed-but-unapplied factor —
// e.g. a 0.05 decay on a row whose applied multiplier was 1 — would tell
// muninn_explain's reader the opposite of what happened.
func computeACTR(vectorScore, ftsScore, hebbianBoost, transitionBoost float64, eng *storage.Engram,
	now time.Time, w resolvedWeights, inTagPool bool) ScoreComponents {
	contentMatch, semCal, contentMatchFloored := actrContentMatch(vectorScore, ftsScore, w, inTagPool)
	raw := actrRaw(contentMatch, bLevelCap, hebbianBoost, transitionBoost, w)
	conf := float64(eng.Confidence)
	return ScoreComponents{
		SemanticSimilarity:    semCal,
		SemanticSimilarityRaw: vectorScore,
		FullTextRelevance:     ftsScore,
		ContentMatch:          contentMatch,
		ContentMatchFloored:   contentMatchFloored,
		DecayFactor:           1.0, // applied: no age attenuation
		HebbianBoost:          hebbianBoost,
		TransitionBoost:       transitionBoost,
		AccessFrequency:       0,   // applied: access history is not an ACT-R input
		Recency:               1.0, // applied: no recency attenuation
		Confidence:            conf,
		Raw:                   raw,
		Final:                 raw * conf,
	}
}

// actrContentMatch is the ACT-R aboutness term, shared by computeACTR and the
// trial-only legacy scorer so the two arms differ ONLY in the base level.
func actrContentMatch(vectorScore, ftsScore float64, w resolvedWeights, inTagPool bool) (contentMatch, semCal float64, floored bool) {
	// ftsScore is already a calibrated, absolute [0,1] coverage score (see
	// fts.Index.Search, COG-24) — no tanh normalization needed post-#711.
	// semCal is COG-26's baseline-rescaled cosine (rescaleSemantic):
	// near-baseline cosine (anisotropy noise, bge-small ~0.45-0.60)
	// contributes ~0 to contentMatch instead of clearing the gate on noise.
	semCal = rescaleSemantic(vectorScore, w.SemanticBaseline)
	contentMatch = w.SemanticSimilarity*semCal + w.FullTextRelevance*ftsScore

	// COG-5 amendment (S1): candidates that matched an explicit tag filter
	// (inTagPool) receive a content-match floor so an explicit filter match
	// surfaces regardless of semantic/lexical overlap with the query. Without
	// this, a content-unrelated tag hit scores contentMatch=0 and is dropped
	// by the gate even though the user explicitly asked for it via
	// tags_all/tags_any/tag_prefix. tagMatchFloor (0.1) is well below typical
	// genuine content-match scores (0.5-0.9), so a real semantic/lexical match
	// always outranks a floored tag-only hit — the floor only rescues
	// candidates that would otherwise score exactly zero. RRF scoring already
	// honors inTagPool via its own pool boost. See invariants.md COG-5.
	if inTagPool && contentMatch < tagMatchFloor {
		contentMatch = tagMatchFloor
		floored = true
	}
	return contentMatch, semCal, floored
}

// actrRaw applies the ACT-R contextual prior to a content match.
//
// Total activation = base level + scaled Hebbian + scaled transition boost.
// ACTRHebScale (default 4.0) scales both contextual signals. softplus maps it
// to (0, +inf); dividing by actrDenominator = 1 + softplus(0) makes a neutral
// prior exactly 1. The upper bound is enforced after per-query normalization
// in phase 6 — not here — so the caller sees true relative magnitudes.
func actrRaw(contentMatch, baseLevel, hebbianBoost, transitionBoost float64, w resolvedWeights) float64 {
	totalActivation := baseLevel + w.ACTRHebScale*hebbianBoost + w.ACTRHebScale*transitionBoost
	raw := contentMatch * softplus(totalActivation) / actrDenominator
	if raw < 0.0 {
		raw = 0.0
	}
	return raw
}

// scoreACTR is phase 6's ACT-R entry point. In every shipped build
// legacyACTRClock() is the constant false and this is computeACTR, with the
// cache timestamp discarded HERE, before scoring is reached. Only the
// cognitiontrial build can route to the pre-honest-clock scorer (the A/B
// control arm).
func scoreACTR(vectorScore, ftsScore, hebbianBoost, transitionBoost float64, eng *storage.Engram,
	lastAccessNs int64, now time.Time, w resolvedWeights, inTagPool bool) ScoreComponents {
	if legacyACTRClock() {
		return legacyComputeACTR(vectorScore, ftsScore, hebbianBoost, transitionBoost, eng, lastAccessNs, now, w, inTagPool)
	}
	return computeACTR(vectorScore, ftsScore, hebbianBoost, transitionBoost, eng, now, w, inTagPool)
}

// computeRRFScore computes the final score for a candidate using the Phase 3
// RRF score directly as the scoring basis (Cormack et al. 2009).
//
// Unlike ACT-R/CGDN/weighted-sum which recompute scores from individual signal
// components, RRF fusion uses the rank-based score from Phase 3 and applies
// cognitive modifiers after fusion:
//
//	raw = rrfScore × (1 + hebbianBoost + transitionBoost)
//	final = raw × confidence
//
// This is scale-invariant: documents with the same ranks but different raw score
// magnitudes produce the same RRF score. Robust to score scale mismatches between
// BM25 (unbounded), HNSW cosine similarity [0,1], and graph traversal scores.
//
// Parameters match fusedCandidate fields so the function works with both
// fusedCandidate (Phase 3 output) and scoringCandidate (Phase 6 local type).
func computeRRFScore(rrfScore, hebbianBoost, transitionBoost float64, eng *storage.Engram) float64 {
	// Cognitive boost: Hebbian and transition boosts amplify the RRF score.
	// The (1 + boost) formulation ensures zero boost = no change, and positive
	// boosts provide multiplicative amplification proportional to association strength.
	cognitiveMultiplier := 1.0 + hebbianBoost + transitionBoost
	raw := rrfScore * cognitiveMultiplier
	conf := float64(eng.Confidence)
	return raw * conf
}

// computeGatedActivation computes the raw gated activation a(d) for CGDN.
//
// Formula (Hebbian-Rescue CGDN):
//
//	rescue(d) = max(0, hebbianBoost - ε) * λ
//	g(d)      = clamp(decayFactor^α + rescue(d), 0, 1)
//	a(d)      = (w_semantic*vectorScore + w_fts*normalizedFTS) * g(d)
//
// The Hebbian rescue term (additive, not multiplicative) is the key.
// Multiplicative gating `decay × hebbian` suppresses Hebbian-linked old memories
// because decay dominates. The additive rescue replicates hippocampal CA3 pattern
// completion where Hebbian activation partially RESTORES decayed memories:
//
//	Fresh, no Hebbian link:  g ≈ 0.85^1.5 + 0 ≈ 0.78  (high gate — surfaces)
//	Stale, no Hebbian link:  g ≈ 0.05^1.5 + 0 ≈ 0.01  (near-zero — suppressed)
//	Stale, Hebbian link 0.5: g ≈ 0.05^1.5 + 0.5*λ ≈ 0.01 + 0.40 = 0.41 (rescued!)
//	Stale, no Hebbian link:  g ≈ 0.05^1.5 + 0 ≈ 0.01  (still suppressed)
//
// This creates a 41x advantage for the Hebbian-linked stale vs unlinked stale,
// replicating retrieval-induced forgetting counteraction (Anderson & Bjork 1994)
// and memory reconsolidation (Nader et al. 2000) — in THEORY. In practice this
// whole path is INERT (#768, see the block comment at the CGDN branch above),
// so the illustration in the doc comment above never executes on a real
// candidate. Recorded anyway (#805) because epsilon is wrong on its own terms
// even if CGDN becomes live: it is a write-time constant compared against a
// quantity that decays. Association edge weights are clamped to
// `peakWeight * 0.05` in steady state (internal/storage/association.go), and a
// census of two production vault clones found the entire live Hebbian
// population (`RelCoActivated`) sitting at a p50 of 0.0005 — 20x BELOW
// epsilon. `hebbianBoost` here is a weight of that same shape, so
// `hebbianBoost - epsilon` is negative for essentially every live edge and
// `rescue` floors to 0: the Hebbian-rescue mechanism this function exists to
// provide would be a no-op even after #768 is repaired. Do not "fix" epsilon
// in isolation — see docs/internals/decision-record.md (#768/#805) for why
// this is folded into the same disposition rather than tuned separately.
func computeGatedActivation(vectorScore, normalizedFTS, decayFactor, hebbianBoost float64, w resolvedWeights) float64 {
	const (
		epsilon      = 0.01 // INERT floor (#805) — 20x above steady-state Hebbian weight; see doc comment above
		rescueLambda = 0.8  // Hebbian rescue strength — how much Hebbian can restore decay
	)
	rescue := math.Max(0, hebbianBoost-epsilon) * rescueLambda
	gate := math.Pow(decayFactor, w.CGDNAlpha) + rescue
	if gate > 1.0 {
		gate = 1.0
	}
	contentRelevance := w.SemanticSimilarity*vectorScore + w.FullTextRelevance*normalizedFTS
	return contentRelevance * gate
}

// PassesMetaFilter evaluates filter predicates against a full engram.
// Accepts *storage.Engram directly — avoids a separate GetMetadata call in phase6.
func PassesMetaFilter(eng *storage.Engram, filters []Filter) bool {
	for _, f := range filters {
		switch f.Field {
		case "state":
			if s, ok := f.Value.(storage.LifecycleState); ok {
				switch f.Op {
				case "eq":
					if eng.State != s {
						return false
					}
				case "neq":
					if eng.State == s {
						return false
					}
				}
			}
		case "created_after":
			if t, ok := f.Value.(time.Time); ok {
				inclusive := f.Op == ">=" || f.Op == "gte"
				if eng.CreatedAt.Before(t) || (!inclusive && eng.CreatedAt.Equal(t)) {
					return false
				}
			}
		case "created_before":
			if t, ok := f.Value.(time.Time); ok {
				inclusive := f.Op == "<=" || f.Op == "lte"
				if eng.CreatedAt.After(t) || (!inclusive && eng.CreatedAt.Equal(t)) {
					return false
				}
			}
		case "tags_all":
			// All listed tags must be present on the engram (AND).
			if want := asStringSlice(f.Value); len(want) > 0 {
				set := tagSet(eng.Tags)
				for _, w := range want {
					if _, ok := set[w]; !ok {
						return false
					}
				}
			}
		case "tags_any":
			// At least one listed tag must be present (OR).
			if want := asStringSlice(f.Value); len(want) > 0 {
				set := tagSet(eng.Tags)
				matched := false
				for _, w := range want {
					if _, ok := set[w]; ok {
						matched = true
						break
					}
				}
				if !matched {
					return false
				}
			}
		case "tag_prefix":
			// Value is [prefix, bound]; for each engram tag beginning with
			// prefix, compare the remainder lexically against bound per Op
			// (lte/gte/lt/gt/eq). Matches if ANY such tag satisfies the bound.
			// String comparison suffices for ISO dates and other sortable
			// key:value tag conventions.
			if pb := asPair(f.Value); pb != nil {
				prefix, bound := pb[0], pb[1]
				matched := false
				for _, tag := range eng.Tags {
					if !strings.HasPrefix(tag, prefix) {
						continue
					}
					v := tag[len(prefix):]
					switch f.Op {
					case "lte":
						matched = v <= bound
					case "gte":
						matched = v >= bound
					case "lt":
						matched = v < bound
					case "gt":
						matched = v > bound
					case "eq", "":
						matched = v == bound
					}
					if matched {
						break
					}
				}
				if !matched {
					return false
				}
			}
		}
	}
	return true
}

// engramHasExcludedTag reports whether the engram carries any tag in
// excludeSet. Used by the phase-6 exclude-tags drop (#713).
func engramHasExcludedTag(eng *storage.Engram, excludeSet map[string]struct{}) bool {
	for _, t := range eng.Tags {
		if _, ok := excludeSet[t]; ok {
			return true
		}
	}
	return false
}

// tagSet builds a lookup set from an engram's tags.
func tagSet(tags []string) map[string]struct{} {
	set := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		set[t] = struct{}{}
	}
	return set
}

// asStringSlice coerces a filter Value to []string, accepting both the
// in-process []string and a msgpack-decoded []interface{} of strings.
func asStringSlice(v interface{}) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []interface{}:
		out := make([]string, 0, len(s))
		for _, e := range s {
			if str, ok := e.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

// asPair coerces a tag_prefix Value to a [prefix, bound] pair, accepting the
// in-process [2]string and a msgpack-decoded []interface{}/[]string of two.
func asPair(v interface{}) *[2]string {
	switch p := v.(type) {
	case [2]string:
		return &p
	case []string:
		if len(p) == 2 {
			return &[2]string{p[0], p[1]}
		}
	case []interface{}:
		if len(p) == 2 {
			a, ok1 := p[0].(string)
			b, ok2 := p[1].(string)
			if ok1 && ok2 {
				return &[2]string{a, b}
			}
		}
	}
	return nil
}

// DefaultACTRHebScale is the production default Hebbian amplifier inside
// softplus (see computeACTR). Exported so tests that reason about the prior's
// documented ceiling (softplus(bLevelCap + scale)/actrDenominator ≈ 3.24x)
// read the value resolveWeights actually applies instead of hardcoding 4.0 —
// a silent edit here must move those tests with it.
const DefaultACTRHebScale = 4.0

func resolveWeights(req *Weights, def DefaultWeights) resolvedWeights {
	if req == nil {
		// No weights provided (e.g. tests): use ACT-R with defaults. Decay path is not reachable for now.
		return resolvedWeights{
			SemanticSimilarity: float64(def.SemanticSimilarity),
			FullTextRelevance:  float64(def.FullTextRelevance),
			DecayFactor:        float64(def.DecayFactor),
			HebbianBoost:       float64(def.HebbianBoost),
			AccessFrequency:    float64(def.AccessFrequency),
			Recency:            float64(def.Recency),
			UseACTR:            true, // default path always uses ACT-R
			ACTRDecay:          0.5,
			ACTRHebScale:       DefaultACTRHebScale,
		}
	}
	rw := resolvedWeights{
		SemanticSimilarity:    float64(req.SemanticSimilarity),
		FullTextRelevance:     float64(req.FullTextRelevance),
		SemanticBaseline:      float64(req.SemanticBaseline),
		SemanticFloorDisabled: req.SemanticFloorDisabled,
		DecayFactor:           float64(req.DecayFactor),
		HebbianBoost:          float64(req.HebbianBoost),
		AccessFrequency:       float64(req.AccessFrequency),
		Recency:               float64(req.Recency),
		UseCGDN:               req.UseCGDN,
		UseACTR:               !req.DisableACTR,
		UseRRFFusion:          req.UseRRFFusion,
	}
	// Apply CGDN defaults when enabled.
	if req.UseCGDN {
		rw.CGDNAlpha = 1.5
		if req.CGDNAlpha > 0 {
			rw.CGDNAlpha = float64(req.CGDNAlpha)
		}
		rw.CGDNBeta = 0.5
		if req.CGDNBeta > 0 {
			rw.CGDNBeta = float64(req.CGDNBeta)
		}
		rw.CGDNPower = 2.0
		if req.CGDNPower > 0 {
			rw.CGDNPower = float64(req.CGDNPower)
		}
	}
	// ACT-R params (defaults applied; only used when UseACTR=true).
	rw.ACTRDecay = 0.5
	if req.ACTRDecay > 0 {
		rw.ACTRDecay = float64(req.ACTRDecay)
	}
	// nil = unset (take the default); non-nil is honored EXACTLY, including 0.
	// A `> 0` guard here would silently substitute the default for a configured
	// zero — principle #1 in the hot path. See the field comment on
	// Weights.ACTRHebScale.
	rw.ACTRHebScale = DefaultACTRHebScale
	if req.ACTRHebScale != nil {
		rw.ACTRHebScale = float64(*req.ACTRHebScale)
	}
	return rw
}

func redistributeDegradedWeights(w *resolvedWeights) {
	if w.UseRRFFusion || w.FullTextRelevance <= 0 || w.SemanticSimilarity <= 0 {
		return
	}
	w.FullTextRelevance += w.SemanticSimilarity
	w.SemanticSimilarity = 0
}

func buildWhy(eng *storage.Engram, c ScoreComponents, hopPath []storage.ULID, hopConcepts []string, queryStr string, useACTR bool) string {
	return buildWhyOrdered(eng, c, hopPath, hopConcepts, queryStr, useACTR, false)
}

// buildWhyOrdered is buildWhy aware of COG-35. Under content-first order an
// association signal is never named as the reason a row RANKED (it did not
// move it); it is stated as what it is — evidence the row is associated with
// recently activated memories.
func buildWhyOrdered(eng *storage.Engram, c ScoreComponents, hopPath []storage.ULID, hopConcepts []string, queryStr string, useACTR, contentFirst bool) string {
	var parts []string

	// Candidate dominant signals, in a FIXED order so a tie resolves the
	// same way every call (a map's random iteration order made the "why" of
	// an identical recall vary). Decay is a candidate only off ACT-R: ACT-R
	// applies no age term (computeACTR reports the neutral 1.0), so naming it
	// as the reason a row ranked would be false.
	type signal struct {
		name string
		val  float64
	}
	signals := []signal{{"semantic", c.SemanticSimilarity}, {"fts", c.FullTextRelevance}}
	if !useACTR {
		signals = append(signals, signal{"decay", c.DecayFactor})
	}
	if !contentFirst {
		signals = append(signals, signal{"hebbian", c.HebbianBoost})
	}
	best := ""
	bestVal := 0.0
	for _, sg := range signals {
		if sg.val > bestVal {
			bestVal = sg.val
			best = sg.name
		}
	}

	switch best {
	case "semantic":
		parts = append(parts, fmt.Sprintf("high semantic similarity (%.0f%%) to context", c.SemanticSimilarity*100))
	case "fts":
		q := queryStr
		if len(q) > 40 {
			q = q[:40] + "..."
		}
		parts = append(parts, fmt.Sprintf("strong full-text match (%.0f%%) to \"%s\"", c.FullTextRelevance*100, q))
	case "decay":
		parts = append(parts, "frequently accessed recently, high decay relevance")
	case "hebbian":
		parts = append(parts, "strongly associated with recently activated engrams")
	}

	if contentFirst && (c.HebbianBoost > 0 || c.TransitionBoost > 0) {
		parts = append(parts, "associated with recently activated memories (association evidence; does not change order)")
	}

	if len(hopPath) > 1 {
		if len(hopConcepts) > 0 {
			// Build: "reached via: [concept A] → [concept B]"
			hops := make([]string, len(hopConcepts))
			for i, concept := range hopConcepts {
				hops[i] = "[" + concept + "]"
			}
			parts = append(parts, "reached via: "+strings.Join(hops, " → "))
		} else {
			parts = append(parts, fmt.Sprintf("reached via %d association hop(s)", len(hopPath)-1))
		}
	}

	if c.Confidence < 0.5 {
		parts = append(parts, fmt.Sprintf("confidence is low (%.0f%%)", c.Confidence*100))
	}

	if !useACTR && eng.Relevance <= minFloor*1.1 {
		parts = append(parts, "dormant (low decay relevance)")
	}

	return strings.Join(parts, "; ")
}

// queryIDSeq is a process-wide monotonic counter for query IDs.
// Replaces crypto/rand — the result is used for tracing only, not security.
var queryIDSeq atomic.Uint64

func newQueryID() string {
	return fmt.Sprintf("q-%016x", queryIDSeq.Add(1))
}

// Stream sends result frames to the provided send function.
func (e *ActivationEngine) Stream(
	ctx context.Context,
	result *ActivateResult,
	send func(frame *ActivateResponseFrame) error,
) error {
	activations := result.Activations
	totalFrames := (len(activations) + frameSize - 1) / frameSize
	if totalFrames == 0 {
		totalFrames = 1
	}

	for frame := 0; frame < totalFrames; frame++ {
		lo := frame * frameSize
		hi := lo + frameSize
		if hi > len(activations) {
			hi = len(activations)
		}

		f := &ActivateResponseFrame{
			QueryID:     result.QueryID,
			TotalFound:  result.TotalFound,
			LatencyMs:   result.LatencyMs,
			Activations: activations[lo:hi],
			Frame:       frame + 1,
			TotalFrames: totalFrames,
		}

		if err := send(f); err != nil {
			return fmt.Errorf("stream frame %d: %w", frame, err)
		}
	}
	return nil
}
