package releasegate

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/stretchr/testify/require"
)

type spaceData struct {
	vectors map[string]spaces.Vector
	work    map[string]spaces.SpaceObligation
	frozen  time.Time
	ready   bool
}

type spaceBatch struct {
	now      time.Time
	state    spaces.State
	revision uint64
	records  map[string]uint64
	data     map[spaces.SpaceID]*spaceData
}

func (b *spaceBatch) Now() time.Time          { return b.now }
func (b *spaceBatch) Vault() string           { return "sample" }
func (b *spaceBatch) State() spaces.State     { return b.state }
func (b *spaceBatch) SetState(s spaces.State) { b.state = s }
func (b *spaceBatch) SearchRevision() uint64  { return b.revision }
func (b *spaceBatch) SearchableAfter(cursor string, limit int) ([]string, error) {
	var ids []string
	for id := range b.records {
		if id > cursor {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids[:min(len(ids), limit)], nil
}
func (b *spaceBatch) SearchableRevision(id string) (uint64, bool) {
	rev, ok := b.records[id]
	return rev, ok
}
func (b *spaceBatch) PutSpec(id spaces.SpaceID, _ spaces.SpaceSpec) {
	b.data[id] = &spaceData{vectors: make(map[string]spaces.Vector), work: make(map[string]spaces.SpaceObligation)}
}
func (b *spaceBatch) Vector(s spaces.SpaceID, id string) (spaces.Vector, bool) {
	v, ok := b.data[s].vectors[id]
	return v, ok
}
func (b *spaceBatch) PutVector(s spaces.SpaceID, id string, v spaces.Vector) {
	b.data[s].vectors[id] = v
	b.revision++
}
func (b *spaceBatch) PutObligation(job spaces.SpaceObligation) {
	b.data[job.SpaceID].work[job.ID] = job
}
func (b *spaceBatch) ClearObligation(s spaces.SpaceID, id string) { delete(b.data[s].work, id) }
func (b *spaceBatch) ClearObligations(s spaces.SpaceID)           { clear(b.data[s].work) }
func (b *spaceBatch) Remaining(s spaces.SpaceID) uint64           { return uint64(len(b.data[s].work)) }
func (b *spaceBatch) IndexReady(s spaces.SpaceID) bool            { return b.data[s].ready }
func (b *spaceBatch) Freeze(s spaces.SpaceID, until time.Time)    { b.data[s].frozen = until }
func (b *spaceBatch) FrozenUntil(s spaces.SpaceID) (time.Time, bool) {
	d := b.data[s]
	if d == nil {
		return time.Time{}, false
	}
	return d.frozen, !d.frozen.IsZero()
}
func (b *spaceBatch) Thaw(s spaces.SpaceID)             { b.data[s].frozen = time.Time{} }
func (b *spaceBatch) DeleteSpaceRange(s spaces.SpaceID) { delete(b.data, s) }

func TestGate_Issue11_MultiSpaceZeroOutageSwitchAndRollback(t *testing.T) {
	spec := spaces.SpaceSpec{
		Provider: "local", EndpointID: "local", Model: "small", Revision: "1", Dim: 384,
		Pooling: "mean", Truncation: "right", Normalization: "unit", Quantization: "float32",
	}
	oldID, err := spec.ID()
	require.NoError(t, err)
	old := spaces.Space{ID: oldID, Dim: 384}
	b := &spaceBatch{
		now: time.Unix(1700000000, 0), state: spaces.State{Active: old, Desired: old, Enumerated: true},
		records: make(map[string]uint64), data: make(map[spaces.SpaceID]*spaceData),
	}
	b.PutSpec(oldID, spec)
	b.data[oldID].ready = true
	m, err := spaces.NewTransitionManager(b, time.Hour)
	require.NoError(t, err)
	write := func(id string) {
		b.revision++
		b.records[id]++
		m.OnWrite(b, id)
	}
	complete := func(id string) {
		space := b.state.Desired
		vector := make([]float32, space.Dim)
		vector[space.Dim-1] = 1
		ok, err := m.Complete(b, b.data[space.ID].work[id], vector)
		require.NoError(t, err)
		require.True(t, ok, id)
	}
	write("original")
	complete("original")
	spec.Model, spec.Dim = "large", 2560
	next, err := spec.ID()
	require.NoError(t, err)
	require.NoError(t, m.Begin(b, spec))
	require.NoError(t, m.Enumerate(b))
	complete("original")
	stale, err := spaces.Verify(b)
	require.NoError(t, err)
	b.data[next].ready = true
	for i := range 200 {
		id := fmt.Sprintf("incoming-%03d", i)
		write(id)
		complete(id)
		require.Equal(t, old, b.state.Route(oldID, true).Space)
	}
	require.ErrorIs(t, m.Cutover(b, stale), spaces.ErrNotReady)
	require.Equal(t, old, b.state.Active)
	proof, err := spaces.Verify(b)
	require.NoError(t, err)
	require.NoError(t, m.Cutover(b, proof))
	require.Equal(t, spaces.Space{ID: next, Dim: 2560}, b.state.Route(next, true).Space)
	require.Equal(t, b.state.Active, b.state.Desired)
	require.Len(t, b.data[next].vectors, 201)
	b.now = b.now.Add(time.Hour - time.Nanosecond)
	require.NoError(t, m.Rollback(b))
	require.Equal(t, old, b.state.Route(oldID, true).Space)
	require.NoError(t, m.Enumerate(b))
	require.Equal(t, uint64(200), b.Remaining(oldID))
	for id := range b.data[oldID].work {
		complete(id)
	}
	require.Len(t, b.data[oldID].vectors, 201)
}
