package releasegate

import (
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/require"
)

const samplesPerBatch = 200

type latencies []time.Duration

func (l latencies) report(b *testing.B, name string) {
	b.Helper()
	require.NotEmpty(b, l)
	slices.Sort(l)
	b.ReportMetric(float64(len(l)), name+"-N")
	for _, p := range []int{50, 95, 99, 100} {
		rank := (len(l)*p + 99) / 100
		b.ReportMetric(float64(l[rank-1])/float64(time.Millisecond), fmt.Sprintf("%s-p%d-ms", name, p))
	}
}

func (l latencies) reportSLA(b *testing.B, name string, limit time.Duration) {
	b.Helper()
	l.report(b, name)
	firstMiss, _ := slices.BinarySearch(l, limit)
	b.ReportMetric(float64(len(l)-firstMiss), name+"-misses")
}

func BenchmarkV2SyncedWriteACK(b *testing.B) {
	v := newVault(b, storage.Options{Path: b.TempDir()})
	writes := make(latencies, 0, samplesPerBatch)
	ctx := b.Context()
	var sequence uint64
	for b.Loop() {
		for i := range samplesPerBatch {
			input := storage.RememberInput{Concept: "quartzite", Content: fmt.Sprintf("quarry shipment %d", sequence)}
			start := time.Now()
			cmd, err := storage.PrepareRemember(input, v.clock)
			if err != nil {
				b.Fatal(err)
			}
			commit, err := v.store.Submit(ctx, v.write, cmd)
			writes = append(writes, time.Since(start))
			if err != nil || commit.Seq <= sequence {
				b.Fatalf("write %d, seq %d, error %v", i, commit.Seq, err)
			}
			sequence = commit.Seq
		}
	}
	writes.report(b, "ack")
}

func BenchmarkV2HealthyRecall(b *testing.B) {
	v := newVault(b, storage.Options{Path: b.TempDir(), GroupCommitDelay: -1})
	data := vectors(samplesPerBatch, 384)
	space := (codec.SpaceSpec{Provider: "local", Model: "sample", Dim: 384}).SpaceID()
	queries := make([]string, samplesPerBatch)
	for i := range queries {
		queries[i] = fmt.Sprintf("quartzite%04d", i)
		id := vectorID(i)
		v.remember(b, storage.RememberInput{ID: id, Concept: queries[i], Content: "quarry shipment", SpaceID: space, Embedding: data.Vectors[id]})
	}
	durations := make(latencies, 0, samplesPerBatch)
	for b.Loop() {
		for i, query := range queries {
			id := vectorID(i)
			start := time.Now()
			view, err := v.store.Pin(b.Context(), v.read)
			if err != nil {
				b.Fatal(err)
			}
			lexical, lexErr := view.Keywords().Search(query, 10)
			semantic, _, vecErr := view.Vectors().ExactSearch(space, data.Vectors[id], 10, 0, true)
			closeErr := view.Close()
			durations = append(durations, time.Since(start))
			if lexErr != nil || vecErr != nil || closeErr != nil {
				b.Fatalf("recall %d: %v %v %v", i, lexErr, vecErr, closeErr)
			}
			if len(lexical) == 0 || lexical[0].ID != id || len(semantic) != 10 || semantic[0].ID != id {
				b.Fatalf("unexpected top result for %s", query)
			}
		}
	}
	durations.report(b, "recall")
}

func discardBenchmarkLogs(b *testing.B) {
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(logger) })
}

func BenchmarkShutdown200SSEStreams(b *testing.B) {
	discardBenchmarkLogs(b)
	shutdown := make(latencies, 0, samplesPerBatch)
	for b.Loop() {
		for range samplesPerBatch {
			shutdown = append(shutdown, shutdownStreams(b))
		}
	}
	shutdown.reportSLA(b, "shutdown", time.Second)
}

func BenchmarkQueryEmbedFailover(b *testing.B) {
	discardBenchmarkLogs(b)
	o := newOutage(b)
	var first, open latencies
	for b.Loop() {
		cold, warm := o.failover(b, b.Context())
		first = append(first, cold)
		open = append(open, warm)
	}
	first.reportSLA(b, "first", 300*time.Millisecond)
	open.reportSLA(b, "open", 5*time.Millisecond)
}

func BenchmarkHNSW651x2560ExactAndRebuild(b *testing.B) {
	data := vectors(651, 2560)
	ws := [8]byte{}
	b.Run("Exact", func(b *testing.B) {
		reg, _, ws := newIndex(b, data)
		exact := make(latencies, 0, samplesPerBatch)
		for b.Loop() {
			for i := range samplesPerBatch {
				id := vectorID(i)
				start := time.Now()
				hits, _, stats, err := reg.SearchLive(b.Context(), ws, data.Vectors[id], 10, nil, 0)
				exact = append(exact, time.Since(start))
				if err != nil || !stats.ExactScan || stats.Distances != len(data.Vectors) || len(hits) != 10 || hits[0].ID != id {
					b.Fatalf("exact query %d: %+v %v", i, stats, err)
				}
			}
		}
		exact.report(b, "exact")
	})
	b.Run("ForcedBuild", func(b *testing.B) {
		var builds latencies
		for b.Loop() {
			start := time.Now()
			image, err := hnsw.Build(b.Context(), data, hnsw.Params{Space: ws, ForceGraphForTest: true})
			builds = append(builds, time.Since(start))
			require.NoError(b, err)
			hits, _, stats, err := image.SearchLive(b.Context(), data.Vectors[vectorID(0)], 10, 0, nil, 0)
			image.Close()
			require.NoError(b, err)
			require.False(b, stats.ExactScan)
			require.Len(b, hits, 10)
			require.Equal(b, vectorID(0), hits[0].ID)
		}
		builds.report(b, "build")
	})
	b.Run("LiveRebuild1100x2560", benchmarkLiveRebuild)
}

func benchmarkLiveRebuild(b *testing.B) {
	data := vectors(1100, 2560)
	reg, _, ws := newIndex(b, data)
	checkPacked := func() {
		b.Helper()
		id := vectorID(0)
		hits, _, stats, err := reg.SearchLive(b.Context(), ws, data.Vectors[id], 10, nil, 0)
		require.NoError(b, err)
		require.False(b, stats.ExactScan)
		require.Len(b, hits, 10)
		require.Equal(b, id, hits[0].ID)
	}
	checkPacked()
	var rebuilds, searches, writes latencies
	const updatedIDs = 32
	updated := make([][]float32, updatedIDs)
	for i := range updated {
		updated[i] = slices.Clone(data.Vectors[vectorID(i+1)])
	}
	type outcome struct {
		elapsed time.Duration
		err     error
	}
	for b.Loop() {
		done := make(chan outcome, 1)
		go func() {
			start := time.Now()
			err := reg.RebuildVault(ws)
			done <- outcome{time.Since(start), err}
		}()
		before := len(writes)
	traffic:
		for i := 0; ; i++ {
			select {
			case result := <-done:
				require.NoError(b, result.err)
				rebuilds = append(rebuilds, result.elapsed)
				break traffic
			default:
			}
			id := vectorID(updatedIDs + 1 + i%(len(data.Vectors)-updatedIDs-1))
			queryStart := time.Now()
			hits, _, stats, err := reg.SearchLive(b.Context(), ws, data.Vectors[id], 10, nil, 0)
			searches = append(searches, time.Since(queryStart))
			if err != nil || stats.ExactScan || len(hits) != 10 || hits[0].ID != id {
				b.Fatalf("concurrent query %d: %+v %v", i, stats, err)
			}
			slot := i % updatedIDs
			update := vectorID(slot + 1)
			for j := range updated[slot] {
				updated[slot][j] = -updated[slot][j]
			}
			writeStart := time.Now()
			err = reg.Insert(b.Context(), ws, update, updated[slot])
			writes = append(writes, time.Since(writeStart))
			if err != nil {
				b.Fatal(err)
			}
		}
		status := reg.RebuildStatus(ws)
		require.NotNil(b, status)
		require.Equal(b, "complete", status.State, status.Error)
		require.Equal(b, len(data.Vectors), status.Done)
		require.Greater(b, len(writes), before)
		for i, query := range updated {
			hits, err := reg.Search(b.Context(), ws, query, 1)
			require.NoError(b, err)
			require.Len(b, hits, 1)
			require.Equal(b, vectorID(i+1), hits[0].ID)
		}
		checkPacked()
	}
	require.NoError(b, reg.RebuildVault(ws))
	reg.ResetVault(ws)
	checkPacked()
	require.Nil(b, reg.RebuildStatus(ws))
	rebuilds.report(b, "rebuild")
	searches.report(b, "search")
	writes.report(b, "write")
}
