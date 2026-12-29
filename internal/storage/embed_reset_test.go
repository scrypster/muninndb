package storage

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/stretchr/testify/require"
)

func TestClearEmbedFlagsForVault_CancellationAndRetry(t *testing.T) {
	ps := memStore(t)
	ctx := t.Context()
	ws := ps.VaultPrefix("mountains")
	const embedded = 0x02
	vec := make([]float32, 384)
	vec[0] = 1
	items := make([]EngramBatchItem, 2501)
	for i := range items {
		items[i] = EngramBatchItem{WSPrefix: ws, Engram: &Engram{
			Concept: "summit", Content: "rocky trail", EmbedDim: Embed384, Embedding: vec,
		}}
	}
	ids, errs := ps.WriteEngramBatch(ctx, items)
	for i, err := range errs {
		require.NoError(t, err)
		require.NoError(t, ps.SetDigestFlag(ctx, ws, ids[i], embedded))
	}

	canceled, stop := context.WithCancel(ctx)
	stop()
	n, err := ps.ClearEmbedFlagsForVault(canceled, ws)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, n)
	got, err := ps.GetEmbedding(ctx, ws, ids[0])
	require.NoError(t, err)
	require.Len(t, got, len(vec))

	partial, cancel := context.WithCancel(ctx)
	defer cancel()
	ps.repLogAppend = func(_ uint8, _, _ []byte) error {
		cancel()
		return nil
	}
	n, err = ps.ClearEmbedFlagsForVault(partial, ws)
	require.ErrorIs(t, err, context.Canceled)
	require.Positive(t, n)
	require.Less(t, n, int64(len(ids)))
	var cleared int64
	for _, id := range ids {
		flags, err := ps.GetDigestFlags(ctx, ws, id)
		require.NoError(t, err)
		got, err := ps.GetEmbedding(ctx, ws, id)
		require.NoError(t, err)
		eng, err := ps.GetEngram(ctx, ws, id)
		require.NoError(t, err)
		if flags == 0 {
			cleared++
			require.Empty(t, got)
			require.Equal(t, EmbedNone, eng.EmbedDim)
		} else {
			require.Equal(t, uint16(embedded), flags)
			require.Len(t, got, len(vec))
			require.Equal(t, Embed384, eng.EmbedDim)
		}
	}
	require.Equal(t, cleared, n)
	remaining, err := ps.ClearEmbedFlagsForVault(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, int64(len(ids)), cleared+remaining)
	dim, err := ps.VaultEmbedDimOnDisk(ws)
	require.NoError(t, err)
	require.Zero(t, dim)
}

func TestClearEmbedFlagsForVault_ConcurrentEditsSurvive(t *testing.T) {
	ps := memStore(t)
	ctx := t.Context()
	ws := ps.VaultPrefix("trail")
	id := writeRMWFixture(t, ps, ws, "pass")
	require.NoError(t, ps.UpdateEmbedding(ctx, ws, id, []float32{1, 2, 3}))
	const embedded, summarized = 0x02, 0x40
	require.NoError(t, ps.SetDigestFlag(ctx, ws, id, embedded))
	il := interleaver{ps: ps}
	var flagErr, forgetErr error
	defer il.hook(t, "ClearEmbedFlagsForVault", id, func() {
		flagErr = ps.SetDigestFlag(ctx, ws, id, summarized)
		forgetErr = ps.SoftDelete(ctx, ws, id)
	})()
	n, err := ps.ClearEmbedFlagsForVault(ctx, ws)
	il.wait(t)
	require.NoError(t, err)
	require.NoError(t, flagErr)
	require.NoError(t, forgetErr)
	require.Equal(t, int64(1), n)
	flags, err := ps.GetDigestFlags(ctx, ws, id)
	require.NoError(t, err)
	require.Equal(t, uint16(summarized), flags)
	assertLifecycle(t, ps, ws, id, StateSoftDeleted)
}

func TestEmbeddingReset_ReplicasAndCaches(t *testing.T) {
	ps := memStore(t)
	ctx := t.Context()
	sink := new(replSink)
	ps.repLogAppend = sink.append
	ws := [8]byte{6: 1, 7: 0xff}
	other := [8]byte{6: 2}
	vec := []float32{1, 2, 3}
	id := writeRMWFixture(t, ps, ws, "trailhead")
	require.NoError(t, ps.UpdateEmbedding(ctx, ws, id, vec))
	beforeOrphan, snapshot := ps.NewSnapshotContext(ctx)
	defer snapshot.Close()
	orphan := NewULID()
	require.NoError(t, ps.UpdateEmbedding(ctx, ws, orphan, vec))
	neighbor := writeRMWFixture(t, ps, other, "ridge")
	require.NoError(t, ps.UpdateEmbedding(ctx, other, neighbor, vec))
	node := keys.HNSWNodeKey(ws, id, 0)
	otherNode := keys.HNSWNodeKey(other, neighbor, 0)
	seed := ps.db.NewBatch()
	defer seed.Close()
	require.NoError(t, seed.Set(keys.DigestFlagsKey(id), []byte{0xC2}, nil))
	require.NoError(t, seed.Set(node, []byte{0, 0}, nil))
	require.NoError(t, seed.Set(otherNode, []byte{0, 0}, nil))
	require.NoError(t, ps.commitVaultBatch(seed))
	require.NoError(t, ps.SetEmbedModel(ws, "original"))
	require.NoError(t, ps.SetEmbedModel(other, "neighbor"))
	eng, err := ps.GetEngram(ctx, ws, id)
	require.NoError(t, err)
	require.NotZero(t, eng.EmbedDim)
	meta, err := ps.GetMetadata(ctx, ws, []ULID{id})
	require.NoError(t, err)
	require.Equal(t, eng.EmbedDim, meta[0].EmbedDim)

	require.NoError(t, ps.ClearHNSWForVault(ws))
	n, err := ps.ClearEmbedFlagsForVault(beforeOrphan, ws)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.NoError(t, ps.SetEmbedModel(ws, ""))
	before := sink.len()
	n, err = ps.ClearEmbedFlagsForVault(ctx, ws)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Equal(t, before, sink.len())

	follower := newFreshStore(t, sink.applyToFollower(t))
	for _, store := range []*PebbleStore{ps, follower} {
		meta, err := store.GetMetadata(ctx, ws, []ULID{id})
		require.NoError(t, err)
		require.Equal(t, EmbedNone, meta[0].EmbedDim)
		eng, err := store.GetEngram(ctx, ws, id)
		require.NoError(t, err)
		require.Equal(t, EmbedNone, eng.EmbedDim)
		flags, err := store.GetDigestFlags(ctx, ws, id)
		require.NoError(t, err)
		require.Equal(t, uint16(0x140), flags)
		_, err = store.GetDigestFlags(ctx, ws, orphan)
		require.ErrorIs(t, err, pebble.ErrNotFound)
		dim, err := store.VaultEmbedDimOnDisk(ws)
		require.NoError(t, err)
		require.Zero(t, dim)
		model, err := store.GetEmbedModel(ws)
		require.NoError(t, err)
		require.Empty(t, model)
		require.Zero(t, countHNSWKeys(t, store, ws))
		require.Equal(t, 1, countHNSWKeys(t, store, other))
		model, err = store.GetEmbedModel(other)
		require.NoError(t, err)
		require.Equal(t, "neighbor", model)
		dim, err = store.VaultEmbedDimOnDisk(other)
		require.NoError(t, err)
		require.Equal(t, len(vec), dim)
	}
}

func TestClearEmbedFlagsForVault_InlineEmbeddingWithoutEmbedFlag(t *testing.T) {
	ps := memStore(t)
	ctx := t.Context()
	ws := ps.VaultPrefix("routes")
	id := NewULID()
	raw, err := erf.Encode(&erf.Engram{
		ID: id, Concept: "trail", Summary: "steep climb", EmbedDim: uint8(Embed384),
		Embedding: make([]float32, 384), Associations: []erf.Association{{TargetID: NewULID()}},
	})
	require.NoError(t, err)
	require.NoError(t, ps.db.Set(keys.EngramKey(ws, id), raw, pebble.NoSync))
	require.NoError(t, ps.db.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(raw), pebble.NoSync))
	require.NoError(t, ps.db.Set(keys.DigestFlagsKey(id), encodeDigestFlags(0x40), pebble.NoSync))
	eng, err := ps.GetEngram(ctx, ws, id)
	require.NoError(t, err)
	require.Len(t, eng.Embedding, 384)
	n, err := ps.ClearEmbedFlagsForVault(ctx, ws)
	require.NoError(t, err)
	require.Zero(t, n)
	got, err := ps.GetEngram(ctx, ws, id)
	require.NoError(t, err)
	require.Empty(t, got.Embedding)
	require.Equal(t, EmbedNone, got.EmbedDim)
	require.Equal(t, eng.Associations, got.Associations)
	require.Equal(t, eng.Summary, got.Summary)
}

func TestClearEmbedFlagsForVault_ScanError(t *testing.T) {
	ps := memStore(t)
	ctx := t.Context()
	ws := ps.VaultPrefix("routes")
	id := writeRMWFixture(t, ps, ws, "trail")
	require.NoError(t, ps.UpdateEmbedding(ctx, ws, id, []float32{1, 2, 3}))
	ps.iterFault = func(p []byte, it scanIterator) scanIterator {
		if p[0] == prefix.Embedding {
			return &truncatingIter{scanIterator: it}
		}
		return it
	}
	_, err := ps.VaultEmbedDimOnDisk(ws)
	require.ErrorIs(t, err, errInjectedScan)
	_, err = ps.ClearEmbedFlagsForVault(ctx, ws)
	require.ErrorIs(t, err, errInjectedScan)
}

func TestScopedDigestState_MasksNonEnrichmentBitsOnReadAndWrite(t *testing.T) {
	ps := memStore(t)
	ctx := t.Context()
	ws := ps.VaultPrefix("mask-embed")
	id := writeRMWFixture(t, ps, ws, "trail")

	corrupt := make([]byte, digestStateEncodedLen)
	corrupt[0] = byte(digestSummarizedFlag | 0x02)
	require.NoError(t, ps.db.Set(keys.EnrichmentStageRevKey(ws, id), corrupt, pebble.NoSync))
	require.NoError(t, ps.db.Set(keys.DigestFlagsKey(id), encodeDigestFlags(0), pebble.NoSync))

	flags, revs, err := ps.GetDigestState(ctx, ws, id)
	require.NoError(t, err)
	require.Zero(t, flags&0x02, "0x32 read must mask out non-enrichment DigestEmbed bit")
	require.Equal(t, digestSummarizedFlag, flags)
	require.Equal(t, uint64(1), revs.Summary)

	require.NoError(t, ps.UpdateDigest(ctx, ws, id, "rewritten summary", nil, "", ""))
	flags, revs, err = ps.GetDigestState(ctx, ws, id)
	require.NoError(t, err)
	require.Zero(t, flags&0x02)
	require.Equal(t, digestSummarizedFlag, flags)
	require.Equal(t, uint64(2), revs.Summary)

	rawScoped, closer, err := ps.db.Get(keys.EnrichmentStageRevKey(ws, id))
	require.NoError(t, err)
	scopedBits := decodeDigestFlags(rawScoped)
	_ = closer.Close()
	require.Zero(t, scopedBits&^digestVaultScopedMask, "0x32 write must mask out all non-enrichment bits")
}
