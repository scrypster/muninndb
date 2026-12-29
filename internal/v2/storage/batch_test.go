package storage

import (
	"errors"
	"testing"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/stretchr/testify/require"
)

func TestBatchAdmissionAndScope(t *testing.T) {
	e := newTestEnv(t)
	a, err := PrepareRemember(RememberInput{Concept: "first", Content: "record"}, e.clock)
	require.NoError(t, err)
	local, err := PrepareDeleteHNSWImage([32]byte{1})
	require.NoError(t, err)
	health, err := PrepareDeleteProviderHealth([32]byte{1})
	require.NoError(t, err)
	child, err := PrepareBatch(a)
	require.NoError(t, err)
	for _, cmds := range [][]Prepared{nil, {nil}, {(*PreparedRemember)(nil)}, {child}, {PrepareClearVault(e.clock)}, {a, local}, {health, a}, {local, a}} {
		_, err = PrepareBatch(cmds...)
		require.ErrorIs(t, err, ErrInvalidRequest)
	}
	admin, err := PrepareBatch(a, PrepareDeleteVaultConfig())
	require.NoError(t, err)
	_, err = e.store.Submit(t.Context(), e.full, admin)
	require.True(t, errors.Is(err, policy.ErrPermissionDenied))
	_, err = e.store.Submit(t.Context(), e.read, child)
	require.Error(t, err)
	v := domainPin(t, e.store, e.read)
	stats, err := v.Stats()
	require.NoError(t, err)
	require.Zero(t, stats.Total)
	oversized := make([]Prepared, DefaultMaxSingleCommandBytes/int(a.estimatedBytes())+1)
	for i := range oversized {
		oversized[i] = a
	}
	_, err = PrepareBatch(oversized...)
	require.ErrorIs(t, err, ErrTooLarge)
}

func TestBatchStagedAssociationCollision(t *testing.T) {
	e := newTestEnv(t)
	a, err := PrepareRemember(RememberInput{Concept: "first", Content: "record"}, e.clock)
	require.NoError(t, err)
	b, err := PrepareRemember(RememberInput{Concept: "second", Content: "record"}, e.clock)
	require.NoError(t, err)
	link, err := PrepareLink(LinkInput{SourceID: a.id, TargetID: b.id, RelType: codec.RelSupports, Weight: .8}, e.clock)
	require.NoError(t, err)
	updates, err := PrepareUpdateAssocWeights([]AssocWeightUpdate{{AssociationKey: AssociationKey{Src: a.id, Dst: b.id, RelType: codec.RelCoActivated}, Weight: .8}})
	require.NoError(t, err)
	c := domainSubmit(t, e.store, e.full)(PrepareBatch(a, b, link, updates))
	result := c.Result.([]any)[3].(AssocUpdateResult)
	require.Equal(t, []int{0}, result.CollisionSkips)
	v := domainPin(t, e.store, e.read)
	rows, err := v.Relations().GetForward(a.id, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, codec.RelSupports, rows[0].Edge.RelType)
}

func TestSupersessionImportRequiresClock(t *testing.T) {
	a := AssocRecord{SourceID: [16]byte{1}, TargetID: [16]byte{2}}
	a.Edge.RelType = codec.RelSupersedes
	_, err := PrepareImportAssociation(a, nil)
	require.ErrorIs(t, err, ErrInvalidRequest)
}
