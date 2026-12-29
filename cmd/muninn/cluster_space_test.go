package main

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

type clusterSpaceClient struct{ dim atomic.Int32 }

func (c *clusterSpaceClient) Dimension() int                { return int(c.dim.Load()) }
func (c *clusterSpaceClient) Now() time.Time                { return time.Unix(1800000000, 0) }
func (c *clusterSpaceClient) Tokenize(text string) []string { return strings.Fields(text) }
func (c *clusterSpaceClient) Embed(_ context.Context, texts []string) ([]float32, error) {
	d := c.Dimension()
	out := make([]float32, d*len(texts))
	for i := range texts {
		out[i*d] = 1
	}
	return out, nil
}

func TestReplicatedSpaceSwitch(t *testing.T) {
	for _, tc := range []struct{ n, dim, next int }{{1, 2, 3}, {100, 2, 3}, {651, 2560, 2560}} {
		t.Run(fmt.Sprint(tc.n), func(t *testing.T) {
			ctx := t.Context()
			client := new(clusterSpaceClient)
			client.dim.Store(int32(tc.dim))
			pair := v2test.NewReplicas(t)
			var replica, primary *v2bridge.Store
			var index *hnsw.Registry
			open := func(follower bool) *engine.Engine {
				db := pair.Leader
				if follower {
					db = pair.Follower
				}
				store := v2bridge.New(db, pair.Clock)
				reg := hnsw.NewV2Registry(store, nil)
				ft := fts.NewV2Index(store)
				spec := spaces.SpaceSpec{Provider: "test", EndpointID: "test", Model: "orchard", Dim: tc.dim, Revision: "1", Pooling: "cls", Truncation: "256", Normalization: "l2", Quantization: "float32"}
				e := engine.NewEngine(engine.EngineConfig{
					Store: store, AuthStore: auth.NewV2Store(db, pair.Clock), HNSWRegistry: reg, FTSIndex: ft, Embedder: client,
					ReplicaProbe:     func() bool { return follower },
					ActivationEngine: activation.New(store, activation.NewFTSAdapter(ft), activation.NewHNSWAdapter(reg), client),
					Spaces:           &engine.SpaceConfig{Clock: client, Spec: spec, Dimension: client.Dimension, Passage: client, CalibrationDisabled: true},
				})
				t.Cleanup(func() { e.Stop(); require.NoError(t, store.Close()) })
				if follower {
					replica = store
					index = reg
				} else {
					primary = store
				}
				return e
			}
			leader, follower := open(false), open(true)
			const name = "library"
			ws := replica.ResolveVaultPrefix(name)
			require.NoError(t, leader.RegisterVaultName(name))
			require.Eventually(t, func() bool { s, err := leader.VaultSpaceStatus(ctx, name); return err == nil && s.Active != nil }, time.Second, time.Millisecond)
			vec := make([]float32, tc.dim)
			vec[0] = 1
			_, err := leader.Write(ctx, &mbp.WriteRequest{Vault: name, Concept: "orchard", Content: "pear tree 0", Embedding: vec})
			require.NoError(t, err)
			leader.WaitWriteTimeIdle()
			for start := 1; start < tc.n; start += 128 {
				batch := primary.NewBatch()
				for i := start; i < min(tc.n, start+128); i++ {
					eng := &storage.Engram{Concept: "orchard", Content: fmt.Sprintf("pear tree %d", i), Embedding: vec, CallerVector: true}
					require.NoError(t, batch.WriteEngram(ctx, ws, eng))
				}
				require.NoError(t, batch.Commit())
			}
			syncReplica := func(want int) {
				maxSize := 0
				pair.Sync(t, func(entry codec.ReplicationEntry) {
					payload, err := codec.EncodeReplicationEntry(entry)
					require.NoError(t, err)
					maxSize = max(maxSize, len(payload))
					require.Less(t, len(payload), mbp.MaxPayloadSize)
					dim, err := replica.VaultEmbedDimOnDisk(ws)
					require.NoError(t, err)
					if dim > 0 {
						status, err := follower.VaultSpaceStatus(ctx, name)
						require.NoError(t, err)
						require.NotNil(t, status.Active)
						require.Equal(t, dim, status.Active.RawDim)
					}
				})
				t.Logf("largest frame payload %d bytes", maxSize)
				res, err := follower.Activate(ctx, &mbp.ActivateRequest{Vault: name, Context: []string{"pear tree"}, ReadOnly: true, IncludeWeak: true})
				require.NoError(t, err)
				require.False(t, res.SemanticDegraded, res.SemanticDegradedReason)
				require.NotEmpty(t, res.Activations)
				require.Equal(t, want, index.VaultEmbedDim(ws))
				require.Equal(t, tc.n, index.VaultVectors(ws))

			}
			syncReplica(tc.dim)
			client.dim.Store(int32(tc.next))
			job, err := leader.StartReembedVault(ctx, name, "orchard")
			require.NoError(t, err)
			require.Eventually(t, func() bool { return job.GetStatus() != vaultjob.StatusRunning }, 60*time.Second, 10*time.Millisecond)
			require.Empty(t, job.GetErr())
			syncReplica(tc.next)
			client.dim.Store(int32(tc.dim))
			_, err = leader.RollbackVaultSpace(ctx, name)
			require.NoError(t, err)
			syncReplica(tc.dim)
			index.ResetVault(ws)
			require.Zero(t, index.CachedVaultDim(ws))
		})
	}
}
