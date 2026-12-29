package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
	"github.com/stretchr/testify/require"
)

type promotionEmbedder struct {
	plugin.EmbedPlugin
	called atomic.Bool
}

func (*promotionEmbedder) Name() string      { return "fixture-embed" }
func (*promotionEmbedder) Dimension() int    { return 2 }
func (*promotionEmbedder) MaxBatchSize() int { return 1 }
func (p *promotionEmbedder) Embed(context.Context, []string) ([]float32, error) {
	p.called.Store(true)
	return []float32{1, 0}, nil
}

type promotionEnricher struct {
	plugin.EnrichPlugin
	called atomic.Bool
}

func (*promotionEnricher) Name() string { return "fixture-enrich" }
func (p *promotionEnricher) Enrich(context.Context, *plugin.Engram, plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	p.called.Store(true)
	return &plugin.EnrichmentResult{Summary: "tree"}, nil
}

func TestDaemonCognitionPromotion(t *testing.T) {
	clock := policy.NewManualClock(1700000000000000000)
	session, err := upgrade.EnsureV2(t.TempDir(), upgrade.Options{Target: upgrade.NewTarget(), AppliedAt: time.Unix(0, clock.NowUnixNano())})
	require.NoError(t, err)
	defer session.Close()
	opts, err := session.StorageOptions(clock)
	require.NoError(t, err)
	db, err := v2.Open(opts)
	require.NoError(t, err)
	store := v2bridge.New(db, clock)
	defer store.Close()
	ws := store.VaultPrefix("sample")
	_, err = store.WriteEngram(t.Context(), ws, &storage.Engram{Concept: "pear", Content: "orchard notes"})
	require.NoError(t, err)
	graph := hnsw.NewV2Registry(store, hnsw.NewMemoryBudget(1<<20))
	defer graph.Close()
	adapter := plugin.NewStoreAdapter(store, graph)
	embed, enrich := &promotionEmbedder{}, &promotionEnricher{}
	d := daemonCognition{engine: &engine.Engine{}, store: store, processors: []*plugin.RetroactiveProcessor{
		plugin.NewRetroactiveProcessor(adapter, embed, plugin.DigestEmbed),
		plugin.NewRetroactiveProcessor(adapter, enrich, plugin.DigestEnrich),
	}}
	var follower atomic.Bool
	follower.Store(true)
	for _, processor := range d.processors {
		processor.SetReplicaProbe(follower.Load)
		processor.Start(t.Context())
		defer processor.Stop()
		require.Eventually(t, func() bool { return processor.Stats().Status == "follower" }, time.Second, time.Millisecond)
	}
	defer d.setLeader(false)
	require.False(t, embed.called.Load() || enrich.called.Load())
	follower.Store(false)
	d.setLeader(true)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for _, processor := range d.processors {
		require.NoError(t, processor.WaitIdle(ctx))
	}
	require.True(t, embed.called.Load())
	require.True(t, enrich.called.Load())
	for range 200 {
		follower.Store(true)
		d.setLeader(false)
		require.False(t, d.engine.WorkerStats().Hebbian.Enabled)
		follower.Store(false)
		d.setLeader(true)
		require.True(t, d.engine.WorkerStats().Hebbian.Enabled)
	}
}
