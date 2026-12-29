//go:build localassets

package activation_test

import (
	"cmp"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/require"
)

func TestMeasureEngineRecall(t *testing.T) {
	embedder, svc := realBGEEmbedder(t)
	ctx := t.Context()
	now := time.Unix(1768000000, 0).UTC()
	vectors := make([][]float32, len(rqCorpus))
	for i, row := range rqCorpus {
		vec, err := svc.Embed(ctx, []string{row.concept + " " + row.content})
		require.NoError(t, err)
		vectors[i] = vec
	}
	type measurements struct{ defaultHits, allHits, neighbors float64 }
	measure := func(store storage.EngineStore, idx *fts.Index, reg *hnsw.Registry) measurements {
		defer func() { require.NoError(t, store.Close()) }()

		const vault = "corpus"
		ws := store.VaultPrefix(vault)
		require.NoError(t, store.WriteVaultName(ws, vault))
		if bridge, ok := store.(*v2bridge.Store); ok {
			spec := codec.SpaceSpec{Provider: "local", Model: "bge-small-en-v1.5", Dim: uint16(len(vectors[0]))}
			_, err := bridge.RegisterSpace(ctx, ws, spec)
			require.NoError(t, err)
			require.NoError(t, bridge.SetActiveSpacePtr(ctx, ws, codec.ActiveSpacePtr{ServingSpaceID: spec.SpaceID(), HasServing: true, Epoch: 1}, 0))
		}
		for i, row := range rqCorpus {
			e := &storage.Engram{ID: rqDeterministicULID(now, i), Concept: row.concept, Content: row.content, State: storage.StateActive, Confidence: 1, Stability: 30, CreatedAt: now, Embedding: vectors[i], CallerVector: true}
			k, err := store.WriteEngram(ctx, ws, e)
			require.NoError(t, err)
			require.NoError(t, idx.IndexEngram(ws, k, e.Concept, "", e.Content, nil))
			require.NoError(t, reg.Insert(ctx, ws, k, e.Embedding))
		}
		act := activation.New(store, activation.NewFTSAdapter(idx), activation.NewHNSWAdapter(reg), embedder)
		act.SetScoreClockForTesting(func() time.Time { return now.Add(rqFixedAge) })
		eng := engine.NewEngine(engine.EngineConfig{Store: store, FTSIndex: idx, HNSWRegistry: reg, ActivationEngine: act, Embedder: embedder, EmbedModelName: "bge-small-en-v1.5"})
		defer eng.Stop()
		var result measurements
		for _, q := range rqAnswerable {
			query, err := embedder.Embed(ctx, []string{q.query})
			require.NoError(t, err)
			exact := make([]hnsw.ScoredID, len(vectors))
			for i, vec := range vectors {
				exact[i] = hnsw.ScoredID{ID: rqDeterministicULID(now, i), Score: cosine64(query, vec)}
			}
			slices.SortFunc(exact, func(a, b hnsw.ScoredID) int { return cmp.Compare(b.Score, a.Score) })
			neighbors, err := reg.Search(ctx, ws, query, 10)
			require.NoError(t, err)
			for _, hit := range neighbors {
				if slices.ContainsFunc(exact[:10], func(row hnsw.ScoredID) bool { return row.ID == hit.ID }) {
					result.neighbors++
				}
			}
			for _, weak := range []bool{false, true} {
				resp, err := eng.Activate(ctx, &mbp.ActivateRequest{Vault: vault, Context: []string{q.query}, MaxResults: 10, ReadOnly: true, IncludeWeak: weak})
				require.NoError(t, err)
				require.False(t, resp.SemanticDegraded, resp.SemanticDegradedReason)
				for _, hit := range resp.Activations[:min(10, len(resp.Activations))] {
					if hit.Concept == q.gold {
						if weak {
							result.allHits++
						} else {
							result.defaultHits++
						}
						break
					}
				}
			}
		}
		n := float64(len(rqAnswerable))
		return measurements{result.defaultHits / n, result.allHits / n, result.neighbors / (10 * n)}
	}
	db, err := storage.OpenPebble(t.TempDir(), storage.DefaultOptions())
	require.NoError(t, err)
	baseline := measure(storage.NewPebbleStore(db, storage.PebbleStoreConfig{}), fts.New(db), hnsw.NewRegistry(db))
	clock := policy.NewManualClock(now.Add(rqFixedAge).UnixNano())
	budget := hnsw.NewMemoryBudget(64 << 20)
	runtime, err := rt.Open(ctx, rt.Config{Storage: v2.Options{Path: t.TempDir(), FS: vfs.Default, Clock: clock}, GraphBudget: budget})
	require.NoError(t, err)
	bridge := v2bridge.New(runtime, clock)
	actual := measure(bridge, fts.NewV2Index(bridge), hnsw.NewV2Registry(bridge, budget))
	compare := func(name string, before, after float64) {
		t.Logf("%s on %d queries, v1 %.4f, v2 %.4f, delta %+.2f pp", name, len(rqAnswerable), before, after, 100*(after-before))
		require.GreaterOrEqual(t, after, before-0.01)
	}
	compare("Engine top-10 gold hit rate (default)", baseline.defaultHits, actual.defaultHits)
	compare("Engine top-10 gold hit rate (include weak)", baseline.allHits, actual.allHits)
	compare("Vector Recall@10 vs exact", baseline.neighbors, actual.neighbors)
	require.GreaterOrEqual(t, actual.allHits, 0.95)
	require.GreaterOrEqual(t, actual.neighbors, 0.95)
}
