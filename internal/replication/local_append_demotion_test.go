package replication

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func newDemotionCommitTestHarness(t *testing.T) (*ClusterCoordinator, *ReplicationLog, *pebble.DB) {
	t.Helper()
	db, err := pebble.Open("demotion-commit-test", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatalf("open pebble: %v", err)
	}

	repLog := NewReplicationLog(db)
	applier := NewApplier(db)
	epochStore, err := NewEpochStore(db)
	if err != nil {
		t.Fatalf("NewEpochStore: %v", err)
	}
	cfg := &config.ClusterConfig{
		NodeID:   "cortex-1",
		BindAddr: "127.0.0.1:0",
		Role:     "primary",
	}
	coord := NewClusterCoordinator(cfg, repLog, applier, epochStore)
	if err := coord.takeLeaderRole(1); err != nil {
		t.Fatalf("takeLeaderRole: %v", err)
	}
	return coord, repLog, db
}

func TestLocalCommitFunc_DemotionRaceSerializedForZeroCallAndEmbedding(t *testing.T) {
	t.Run("in-flight commit blocks demotion until commit finishes", func(t *testing.T) {
		coord, repLog, db := newDemotionCommitTestHarness(t)
		defer db.Close()
		commitFn := LocalCommitFunc(coord, repLog)

		inCommit := make(chan struct{})
		releaseCommit := make(chan struct{})
		demoteDone := make(chan struct{})

		b1 := db.NewBatch()
		defer b1.Close()
		if err := b1.Set([]byte("k1"), []byte("v1"), nil); err != nil {
			t.Fatal(err)
		}

		commitErrCh := make(chan error, 1)
		go func() {
			commitErrCh <- commitFn(b1, func() error {
				close(inCommit)
				<-releaseCommit
				if coord.IsFollower() {
					return errors.New("node became follower while commit was still executing")
				}
				return b1.Commit(pebble.Sync)
			})
		}()

		<-inCommit
		go func() {
			coord.handleDemotion(causeClaim)
			close(demoteDone)
		}()

		select {
		case <-demoteDone:
			t.Fatal("handleDemotion completed while LocalCommitFunc was still committing")
		case <-time.After(30 * time.Millisecond):
		}
		if coord.Role() != RolePrimary {
			t.Fatalf("role switched to %v before in-flight commit finished", coord.Role())
		}

		close(releaseCommit)
		if err := <-commitErrCh; err != nil {
			t.Fatalf("in-flight commit failed: %v", err)
		}
		select {
		case <-demoteDone:
		case <-time.After(2 * time.Second):
			t.Fatal("handleDemotion did not complete after commit finished")
		}
		if coord.Role() != RoleReplica {
			t.Fatalf("role after demotion = %v, want RoleReplica", coord.Role())
		}
		seqAfterFirst := repLog.CurrentSeq()
		if seqAfterFirst != 1 {
			t.Fatalf("log seq after leader commit = %d, want 1", seqAfterFirst)
		}

		b2 := db.NewBatch()
		defer b2.Close()
		if err := b2.Set([]byte("k2"), []byte("v2"), nil); err != nil {
			t.Fatal(err)
		}
		if err := commitFn(b2, func() error { return b2.Commit(pebble.Sync) }); !errors.Is(err, mbp.ErrNotLeader) {
			t.Fatalf("commit after demotion err = %v, want ErrNotLeader", err)
		}
		if _, closer, err := db.Get([]byte("k2")); !errors.Is(err, pebble.ErrNotFound) {
			if closer != nil {
				_ = closer.Close()
			}
			t.Fatalf("demoted node committed key k2: err=%v", err)
		}
		if got := repLog.CurrentSeq(); got != seqAfterFirst {
			t.Fatalf("demoted node appended log entry: seq=%d, want %d", got, seqAfterFirst)
		}
	})

	t.Run("demotion at commit boundary rejects SetDigestFlagIfLive with zero writes and zero log entries", func(t *testing.T) {
		coord, repLog, db := newDemotionCommitTestHarness(t)
		realCommit := LocalCommitFunc(coord, repLog)

		var demoteNext atomic.Bool
		store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{
			CacheSize: 64,
			RepLogCommit: func(batch *pebble.Batch, commit func() error) error {
				if demoteNext.CompareAndSwap(true, false) {
					coord.handleDemotion(causeClaim)
				}
				return realCommit(batch, commit)
			},
		})
		defer store.Close()

		ctx := context.Background()
		ws := store.ResolveVaultPrefix("demote-zero-call-vault")
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "zero-call",
			Content: "already done",
			Summary: "done",
		})
		if err != nil {
			t.Fatal(err)
		}
		eng, err := store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}

		demoteNext.Store(true)
		err = store.SetDigestFlagIfLive(ctx, ws, id, storage.DigestEnrichFlag, storage.EnrichmentInputHash(eng))
		if !errors.Is(err, mbp.ErrNotLeader) {
			t.Fatalf("SetDigestFlagIfLive after demotion err = %v, want ErrNotLeader", err)
		}
		if flags, fErr := store.GetDigestFlags(ctx, ws, id); !errors.Is(fErr, pebble.ErrNotFound) && flags != 0 {
			t.Fatalf("SetDigestFlagIfLive mutated digest flags after demotion: flags=%#x err=%v", flags, fErr)
		}
		if seq := repLog.CurrentSeq(); seq != 0 {
			t.Fatalf("SetDigestFlagIfLive appended log entry after demotion: seq=%d, want 0", seq)
		}
	})

	t.Run("demotion at commit boundary rejects ApplyEmbeddingAtomic with zero writes and zero log entries", func(t *testing.T) {
		coord, repLog, db := newDemotionCommitTestHarness(t)
		realCommit := LocalCommitFunc(coord, repLog)

		var demoteNext atomic.Bool
		store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{
			CacheSize: 64,
			RepLogCommit: func(batch *pebble.Batch, commit func() error) error {
				if demoteNext.CompareAndSwap(true, false) {
					coord.handleDemotion(causeClaim)
				}
				return realCommit(batch, commit)
			},
		})
		defer store.Close()

		ctx := context.Background()
		ws := store.ResolveVaultPrefix("demote-embed-vault")
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{
			State:   storage.StateActive,
			Concept: "embed-race",
			Content: "pending vector",
		})
		if err != nil {
			t.Fatal(err)
		}
		eng, err := store.GetEngramUncached(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}

		demoteNext.Store(true)
		applied, err := store.ApplyEmbeddingAtomic(ctx, ws, id, []float32{0.5, 0.5, 0.5, 0.5}, storage.DigestEmbedFlag, storage.EnrichmentInputHash(eng), nil)
		if applied || !errors.Is(err, mbp.ErrNotLeader) {
			t.Fatalf("ApplyEmbeddingAtomic after demotion = (applied=%v, err=%v), want (false, ErrNotLeader)", applied, err)
		}
		if vec, vErr := store.GetEmbedding(ctx, ws, id); vErr == nil && len(vec) > 0 {
			t.Fatalf("ApplyEmbeddingAtomic leaked vector after demotion: %v", vec)
		}
		if _, closer, hErr := db.Get(keys.HNSWNodeKey(ws, id, 0xFF)); !errors.Is(hErr, pebble.ErrNotFound) {
			if closer != nil {
				_ = closer.Close()
			}
			t.Fatalf("ApplyEmbeddingAtomic leaked 0x07 HNSW vector after demotion: err=%v", hErr)
		}
		if flags, fErr := store.GetDigestFlags(ctx, ws, id); !errors.Is(fErr, pebble.ErrNotFound) && flags != 0 {
			t.Fatalf("ApplyEmbeddingAtomic leaked digest flags after demotion: flags=%#x err=%v", flags, fErr)
		}
		if seq := repLog.CurrentSeq(); seq != 0 {
			t.Fatalf("ApplyEmbeddingAtomic appended log entry after demotion: seq=%d, want 0", seq)
		}
	})
}
