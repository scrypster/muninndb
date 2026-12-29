package plugin

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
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
	db, err := storage.OpenPebble(b.TempDir(), storage.DefaultOptions())
	if err != nil {
		b.Fatal(err)
	}
	ws := keys.VaultPrefix("benchmark")
	created := time.Unix(1700000000, 0)
	batch := db.NewBatch()
	for i := range history {
		eng := erf.Engram{Concept: "queue", Content: "The queue writes to the database.", State: uint8(storage.StateActive), CreatedAt: created}
		binary.BigEndian.PutUint64(eng.ID[8:], uint64(i+1))
		record, err := erf.EncodeV2(&eng)
		if err != nil {
			b.Fatal(err)
		}
		if err := batch.Set(keys.EngramKey(ws, eng.ID), record, nil); err != nil {
			b.Fatal(err)
		}
		if err := batch.Set(keys.DigestFlagsKey(eng.ID), []byte{DigestEmbed | DigestEnrich, 0}, nil); err != nil {
			b.Fatal(err)
		}
	}
	if err := batch.Commit(nil); err != nil {
		b.Fatal(err)
	}
	batch.Close()
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 10000})
	defer store.Close()
	registry := hnsw.NewRegistry(db)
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
	store.DrainProvenance()
	store.FlushCounters()
	if err := db.Flush(); err != nil {
		b.Fatal(err)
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
	db, err := storage.OpenPebble(b.TempDir(), storage.DefaultOptions())
	if err != nil {
		b.Fatal(err)
	}
	store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 10000})
	defer store.Close()
	ws := keys.VaultPrefix("backlog")
	ids := seedPending(b, db, ws, 1, 1, n)
	if err := db.Flush(); err != nil {
		b.Fatal(err)
	}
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

func seedPending(t testing.TB, db *pebble.DB, ws [8]byte, start, step, n int) []ULID {
	t.Helper()
	eng := erf.Engram{
		CreatedAt: time.Unix(1700000000, 0), State: uint8(storage.StateActive),
		Content: strings.Repeat("The queue writes to the database. ", 24), Tags: []string{"queue", "database"},
	}
	batch := db.NewBatch()
	defer batch.Close()
	ids := make([]ULID, n)
	for i := range ids {
		binary.BigEndian.PutUint64(ids[i][8:], uint64(start+i*step))
		eng.ID = ids[i]
		eng.Concept = fmt.Sprintf("service %d", i)
		raw, err := erf.EncodeV2(&eng)
		if err != nil {
			t.Fatal(err)
		}
		if err := batch.Set(keys.EngramKey(ws, eng.ID), raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Commit(nil); err != nil {
		t.Fatal(err)
	}
	return ids
}
