package storage_test

import (
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/require"
)

func TestBridgeRuntime(t *testing.T) {
	ctx := t.Context()
	clock := policy.NewManualClock(1700000000000000000)
	cfg := runtime.Config{Storage: v2.Options{Clock: clock, DatasetID: [16]byte{1}, HistoryID: [16]byte{2}, FS: vfs.NewMem(), Path: "primary", InMemoryStaging: true, GroupCommitDelay: time.Nanosecond}, GraphBudget: hnsw.NewMemoryBudget(64 << 20)}
	backend, err := runtime.Open(ctx, cfg)
	require.NoError(t, err)
	s := v2bridge.New(backend, clock)
	defer func() { require.NoError(t, s.Close()) }()
	ws := s.VaultPrefix("sample")
	key, err := s.WriteEngram(ctx, ws, &storage.Engram{Concept: "orchard", Content: "pear"})
	require.NoError(t, err)
	hits, err := fts.NewV2Index(s).Search(ctx, ws, "pear", 1)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, [16]byte(key), hits[0].ID)
}
