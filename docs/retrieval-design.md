# MuninnDB Retrieval Design

## What Gets Returned (and Why It Matters)

MuninnDB doesn't return a single memory. It returns a **ranked list** — typically the top 3-5 memories that are most relevant to your query right now. This is intentional.

A single note is rarely the full picture. The note you wrote last week about Redis caching is most relevant, but the note from three months ago explaining *why* you chose Redis over Memcached provides supporting context. Both belong in the response.

---

## How the Score Works

The default ACT-R scorer orders matches by `min(ContentMatch, 1) × Confidence`. Content match combines calibrated vector similarity with full-text coverage. Age and access history leave that score unchanged. The contextual prior in `score_components.raw` is diagnostic. Association evidence can introduce related memories and break exact score ties.

Confidence affects which matches clear the score threshold and which fit within the result limit. This also applies when you explicitly request `semantic` mode. See [how confidence affects recall](feature-reference.md#how-confidence-affects-recall) for a numerical example and the adjustment API.

---

## Retrieval Modes

Pass `mode` on a recall request to select a [recall preset](feature-reference.md#recall-modes-mcp-shortcuts).

- User asks "what was my decision about the auth system?" → `balanced`, k=3
- User asks "summarize everything you know about distributed systems" → `semantic`, k=10
- User asks "what have I been thinking about lately?" → `muninn_where_left_off` (single-user) or a recall filtered by the user's own tag (`recent` does not rank by recency)

---

## Recommended `k` Values

| Use Case | k | Rationale |
|----------|---|-----------|
| Single-turn AI response augmentation | 3 | Enough context, doesn't blow context window |
| Building a response about a complex topic | 5 | First result + supporting cluster |
| Broader survey of a domain | 10 | Inspect more candidates with `semantic` mode |
| "What am I working on?" | 3 | Scope the query to your project or user tag |

**Default recommendation: k=3, mode=balanced.**

This is the sweet spot for AI memory injection. The top result is the primary memory; positions 2-3 provide context and supporting detail. Position 4+ is usually diminishing returns for a focused question.

---

## Needle in the Haystack

These measurements used an earlier scorer with a temporal advantage. They do not describe current ACT-R ordering.

- **d2 NDCG@10 = 0.56** — with a paraphrased query (different words, same concept), the right note typically lands in the top 5. No keyword match required.
- **Disambiguation win rate = 80-100%** — when multiple notes match a query, the recently-accessed one surfaces above the stale one 8-10 times out of 10.
- **Temporal lift avg delta = +11.2 rank positions** — the cognitive advantage of a fresh note over a stale semantic twin is substantial, not marginal.

---

## Choosing the Result Limit

Use `max_results` on [ActivateRequest](../internal/transport/mbp/types.go) or `limit` on MCP `muninn_recall`. A wider result set can help when you plan to sort the returned rows by vector similarity yourself. It cannot recover a candidate that missed the [score threshold](feature-reference.md#recall-thresholds) or fell outside the indexes' candidate sets.

---

**See also:** [Architecture](architecture.md) · [Cognitive Primitives](cognitive-primitives.md) · [Feature Reference](feature-reference.md)
