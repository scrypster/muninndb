package plugin

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

type benchmarkEmbedder struct {
	mockPlugin
	texts int
}

func (p *benchmarkEmbedder) Dimension() int    { return 384 }
func (p *benchmarkEmbedder) MaxBatchSize() int { return 8 }

func (p *benchmarkEmbedder) Embed(_ context.Context, texts []string) ([]float32, error) {
	out := make([]float32, len(texts)*p.Dimension())
	for i := range texts {
		out[i*p.Dimension()] = 1
		out[i*p.Dimension()+1+p.texts] = 1
		p.texts++
	}
	return out, nil
}

func BenchmarkRetroactivePass(b *testing.B) {
	for _, history := range []int{1024, 32768, 131072} {
		b.Run(fmt.Sprintf("history=%d", history), func(b *testing.B) {
			for _, stage := range []string{"embed", "enrich"} {
				b.Run(stage, func(b *testing.B) {
					b.StopTimer()
					for range b.N {
						benchmarkRetroactivePass(b, history, stage)
					}
				})
			}
		})
	}
}

func benchmarkRetroactivePass(b *testing.B, history int, stage string) {
	const pending = 64
	ctx := b.Context()
	store := v2bridge.New(v2test.New(b), policy.NewSystemClock())
	defer store.Close()
	ws := store.VaultPrefix("benchmark")
	created := time.Unix(1700000000, 0)
	for i := range history {
		var id ULID
		binary.BigEndian.PutUint64(id[8:], uint64(i+1))
		_, err := store.WriteEngram(ctx, ws, &Engram{ID: id, Concept: "queue", Content: "The queue writes to the database.", State: storage.StateActive, CreatedAt: created})
		if err != nil {
			b.Fatal(err)
		}
		if err := store.SetDigestFlag(ctx, ws, id, DigestEmbed|DigestEnrich); err != nil {
			b.Fatal(err)
		}
	}
	registry := hnsw.NewV2Registry(store, nil)
	defer registry.Close()
	items := make([]storage.EngramBatchItem, pending)
	for i := range items {
		var id ULID
		binary.BigEndian.PutUint64(id[8:], uint64(history+i+1))
		items[i] = storage.EngramBatchItem{WSPrefix: ws, Engram: &Engram{
			ID: id, Concept: fmt.Sprintf("service %d", i), Content: "The queue writes to the database.",
			CreatedAt: created,
		}}
	}
	ids, errs := store.WriteEngramBatch(ctx, items)
	for _, err := range errs {
		if err != nil {
			b.Fatal(err)
		}
	}

	embed := &benchmarkEmbedder{mockPlugin: mockPlugin{name: "embed", tier: TierEmbed}}
	enrich := &enrichMockForRetro{
		mockPlugin: mockPlugin{name: "enrich", tier: TierEnrich},
		enrichFunc: func(_ context.Context, eng *Engram) (*EnrichmentResult, error) {
			return &EnrichmentResult{
				Summary: eng.Concept, MemoryType: "fact",
				Entities:      []ExtractedEntity{{Name: "queue"}, {Name: "database"}},
				Relationships: []ExtractedRelation{{FromEntity: "queue", ToEntity: "database", RelType: "uses", Weight: 0.9}},
			}, nil
		},
	}
	adapter := NewStoreAdapter(store, registry)
	processor := NewRetroactiveProcessor(adapter, embed, DigestEmbed)
	if stage == "enrich" {
		processor = NewRetroactiveProcessor(adapter, enrich, DigestEnrich)
	}

	b.StartTimer()
	state := processor.processBatch(ctx)
	registry.WaitPersisted()
	b.StopTimer()

	stats := processor.Stats()
	if state != passComplete || stats.Total != pending || stats.Processed != pending || stats.Errors != 0 {
		b.Fatalf("pass state=%v stats=%+v", state, stats)
	}
	if stage == "embed" {
		if embed.texts != pending || registry.VaultVectors(ws) != pending {
			b.Fatalf("embedded %d texts, indexed %d vectors", embed.texts, registry.VaultVectors(ws))
		}
		links, err := store.GetAssociations(ctx, ws, ids, 5)
		if err != nil || len(links[ids[1]]) == 0 || links[ids[1]][0].TargetID != ids[0] {
			b.Fatalf("missing neighbor link between first two vectors: %v", err)
		}
	} else {
		var pairs int
		err := store.ScanEntityClusters(ctx, ws, 1, func(_, _ string, count int) error {
			pairs += count
			return nil
		})
		if err != nil || enrich.callCount != pending || pairs != pending {
			b.Fatalf("enriched %d, co-occurrences %d: %v", enrich.callCount, pairs, err)
		}
	}
	wantFlags := uint16(DigestEmbed)
	if stage == "enrich" {
		wantFlags = DigestEnrich | DigestSummarized | DigestClassified | DigestEntities | DigestRelationships
	}
	for i, id := range ids {
		flags, err := store.GetDigestFlags(ctx, ws, id)
		if err != nil || flags != wantFlags {
			b.Fatalf("row %d flags=%x: %v", i, flags, err)
		}
		if stage == "embed" {
			vec, err := store.GetEmbedding(ctx, ws, id)
			if err != nil || len(vec) != embed.Dimension() || vec[i+1] < 0.99 {
				b.Fatalf("row %d incorrect vector: %v", i, err)
			}
			continue
		}
		eng, err := store.GetEngramUncached(ctx, ws, id)
		if err != nil || eng.Summary != items[i].Engram.Concept {
			b.Fatalf("row %d incorrect digest, flags=%x: %v", i, flags, err)
		}
		var linked bool
		err = store.ScanEngramRelationships(ctx, ws, id, func(rel storage.RelationshipRecord) error {
			linked = rel.FromEntity == "queue" && rel.ToEntity == "database" && rel.RelType == "uses"
			return nil
		})
		if err != nil || !linked {
			b.Fatalf("row %d missing relationship: %v", i, err)
		}
	}
	b.ReportMetric(float64(stats.Processed), "rows/op")
	b.ReportMetric(float64(stats.Errors), "errors/op")
}

func BenchmarkRetroactiveBacklog(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("pending=%d", n), func(b *testing.B) {
			b.StopTimer()
			for range b.N {
				benchmarkRetroactiveBacklog(b, n)
			}
		})
	}
}

func benchmarkRetroactiveBacklog(b *testing.B, n int) {
	ctx := b.Context()
	store := v2bridge.New(v2test.New(b), policy.NewSystemClock())
	defer store.Close()
	ws := store.VaultPrefix("backlog")
	ids := seedPending(b, store, ws, 1, 1, n)
	enrich := &enrichMockForRetro{
		mockPlugin: mockPlugin{name: "enrich", tier: TierEnrich},
		enrichFunc: func(_ context.Context, e *Engram) (*EnrichmentResult, error) {
			return &EnrichmentResult{Summary: e.Concept, MemoryType: "fact"}, nil
		},
	}
	rp := NewRetroactiveProcessor(NewStoreAdapter(store, nil), enrich, DigestEnrich)

	b.StartTimer()
	for i := 0; i < n; i += maxBatchSize {
		rp.processBatch(ctx)
	}
	b.StopTimer()

	stats := rp.Stats()
	if stats.Errors != 0 || stats.Processed != int64(n) || stats.Total != int64(n) || enrich.callCount != n {
		b.Fatalf("provider calls=%d stats=%+v", enrich.callCount, stats)
	}
	for i, id := range ids {
		got, err := store.GetEngramUncached(ctx, ws, id)
		if err != nil || got.Summary != fmt.Sprintf("service %d", i) {
			b.Fatalf("row %d missing summary: %v", i, err)
		}
		flags, err := store.GetDigestFlags(ctx, ws, id)
		if err != nil || flags != DigestEnrich|DigestClassified|DigestSummarized {
			b.Fatalf("row %d flags=%x: %v", i, flags, err)
		}
	}
	b.ReportMetric(float64(stats.Processed), "rows/op")
	b.ReportMetric(float64(stats.Errors), "errors/op")
}

func seedPending(t testing.TB, store *v2bridge.Store, ws [8]byte, start, step, n int) []ULID {
	t.Helper()
	items := make([]storage.EngramBatchItem, n)
	for i := range items {
		var id ULID
		binary.BigEndian.PutUint64(id[8:], uint64(start+i*step))
		items[i] = storage.EngramBatchItem{WSPrefix: ws, Engram: &Engram{ID: id, CreatedAt: time.Unix(1700000000, 0), State: storage.StateActive, Concept: fmt.Sprintf("service %d", i), Content: strings.Repeat("The queue writes to the database. ", 24), Tags: []string{"queue", "database"}}}
	}
	ids, errs := store.WriteEngramBatch(t.Context(), items)
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	return ids
}
