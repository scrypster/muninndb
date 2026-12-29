package storage_test

import (
	"encoding/binary"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	v1 "github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
	"github.com/stretchr/testify/require"
)

type importedVault struct {
	t     *testing.T
	dir   string
	opt   upgrade.Options
	db    *storage.Store
	grant policy.Grant
}

func openImportedVault(t *testing.T, state codec.LifecycleState) importedVault {
	t.Helper()
	a, b := [16]byte{1}, [16]byte{2}
	stamp := time.Unix(1700000000, 0).UTC()
	dir := t.TempDir()
	legacy, err := pebble.Open(filepath.Join(dir, "pebble"), &pebble.Options{})
	require.NoError(t, err)
	set := func(k, v []byte) { require.NoError(t, legacy.Set(k, v, nil)) }
	set([]byte("\xffmig_ver"), binary.BigEndian.AppendUint64(nil, 7))
	set([]byte("\x2f\x02schema_version"), binary.BigEndian.AppendUint64(nil, 2))
	ws := keys.VaultPrefix("example")
	set(keys.VaultMetaKey(ws), []byte("example"))
	for _, e := range []erf.Engram{
		{ID: a, State: uint8(state), Concept: "orchard", Content: "unicorn", CreatedBy: "gardener", Tags: []string{"fruit"}, CreatedAt: stamp, UpdatedAt: stamp},
		{ID: b, State: uint8(codec.StateActive), Concept: "other", Content: "pear", CreatedAt: stamp, UpdatedAt: stamp},
	} {
		raw, err := erf.EncodeV2(&e)
		require.NoError(t, err)
		set(keys.EngramKey(ws, e.ID), raw)
	}
	id := [32]byte{1}
	set(append([]byte{v1.ProviderHealth}, id[:]...), []byte(`{"generation":12}`))
	raw := make([]byte, 26)
	binary.BigEndian.PutUint16(raw, uint16(codec.RelSupports))
	binary.BigEndian.PutUint32(raw[2:], math.Float32bits(1))
	binary.BigEndian.PutUint64(raw[6:], uint64(stamp.UnixNano()))
	binary.BigEndian.PutUint32(raw[22:], 10)
	set(keys.AssocFwdKey(ws, a, .8, b), raw)
	require.NoError(t, legacy.Close())

	opt := upgrade.Options{Target: upgrade.NewTarget(), AppliedAt: stamp}
	session, err := upgrade.EnsureV2(dir, opt)
	require.NoError(t, err)
	require.NoError(t, session.Close())
	clock := policy.NewManualClock(stamp.Add(time.Hour).UnixNano())
	db, err := storage.Open(storage.Options{Path: filepath.Join(dir, "pebble-v2"), Clock: clock, GroupCommitDelay: -1})
	require.NoError(t, err)
	vid, inc, ok := db.LookupVault("example")
	require.True(t, ok)
	g, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeAdmin, OpClass: policy.OpAdmin, DatasetID: db.DatasetID(), VaultID: vid, Incarnation: inc})
	require.NoError(t, err)
	return importedVault{t, dir, opt, db, g}
}

func (v importedVault) submit(p storage.Prepared, err error) {
	v.t.Helper()
	require.NoError(v.t, err)
	_, err = v.db.Submit(v.t.Context(), v.grant, p)
	require.NoError(v.t, err)
}

func (v importedVault) pin() storage.View {
	v.t.Helper()
	view, err := v.db.Pin(v.t.Context(), v.grant)
	require.NoError(v.t, err)
	return view
}

func (v importedVault) checkTrial() {
	v.t.Helper()
	require.NoError(v.t, v.db.Close())
	plan, err := upgrade.PreflightUpdate(v.dir, v.opt.Target)
	require.NoError(v.t, err)
	update := upgrade.Update{ID: "mutation", FromBinary: "v2", TargetBinary: "v2.1"}
	require.NoError(v.t, upgrade.RunTrial(v.dir, update, v.opt, plan.Workspace, v.opt.Target.CheckIndexes))
}

func TestImportedDomainMutations(t *testing.T) {
	a, b := [16]byte{1}, [16]byte{2}
	t.Run("provider", func(t *testing.T) {
		v := openImportedVault(t, codec.StateActive)
		v.submit(storage.PrepareSetProviderHealth(codec.ProviderHealth{BackendID: [32]byte{9}, State: 2, StatusCode: 429}))
		v.checkTrial()

		db, err := pebble.Open(filepath.Join(v.dir, "pebble-v2"), &pebble.Options{ReadOnly: true})
		require.NoError(t, err)
		defer db.Close()
		batch := db.NewIndexedBatch()
		defer batch.Close()
		key := prefix.ProviderHealthKey([32]byte{9})
		raw, err := codec.EncodeImportedFields(key, []byte("invalid"))
		require.NoError(t, err)
		require.NoError(t, batch.Set(key, raw, nil))
		require.ErrorIs(t, v.opt.Target.CheckIndexes(v.dir, batch), codec.ErrMalformedPayload)
	})
	for _, tc := range []struct {
		name     string
		from, to codec.LifecycleState
	}{
		{"archive", codec.StateActive, codec.StateArchived},
		{"unarchive", codec.StateArchived, codec.StateActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := openImportedVault(t, tc.from)
			if tc.from == codec.StateActive {
				v.submit(storage.PreparePutWorkJob(codec.WorkJob{Stage: 1, EngramID: a, InputRev: 1, DueAtNs: 2}))
				view := v.pin()
				jobs, err := view.ListWorkJobs(1000, 10)
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				require.NoError(t, view.Close())
				v.submit(storage.PrepareUpdateMeta(storage.MetaUpdate{ID: a, State: &tc.to}))
			}
			v.submit(storage.PrepareUpdateTags(a, []string{"harvest"}))
			if tc.to == codec.StateActive {
				v.submit(storage.PrepareUpdateMeta(storage.MetaUpdate{ID: a, State: &tc.to}))
			}
			view := v.pin()
			jobs, err := view.ListWorkJobs(1000, 10)
			require.NoError(t, err)
			require.Empty(t, jobs)
			for _, term := range []string{"unicorn", "orchard", "gardener", "harvest", "fruit"} {
				hits, err := view.Keywords().Search(term, 10)
				require.NoError(t, err)
				if tc.to == codec.StateActive && term != "fruit" {
					require.Len(t, hits, 1, term)
					require.Equal(t, a, hits[0].ID)
				} else {
					require.Empty(t, hits, term)
				}
			}
			require.NoError(t, view.Close())
			v.checkTrial()
		})
	}
	t.Run("decay", func(t *testing.T) {
		v := openImportedVault(t, codec.StateActive)
		for i := 1; i <= 3; i++ {
			v.submit(storage.PrepareDecayAssocWeights(storage.AssocDecay{HalfLife: time.Hour}))
			view := v.pin()
			edge, ok, err := view.Relations().GetEdge(a, codec.RelSupports, b)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, float32(.4), edge.Weight, "pass %d", i)
			require.Equal(t, float32(.8), edge.PeakWeight, "pass %d", i)
			require.NoError(t, view.Close())
		}
		v.checkTrial()
	})
	t.Run("archive edge", func(t *testing.T) {
		v := openImportedVault(t, codec.StateActive)
		v.submit(storage.PrepareDecayAssocWeights(storage.AssocDecay{HalfLife: time.Hour, MinWeight: .5, ArchiveThreshold: 1}))
		view := v.pin()
		rows, err := view.ExportAuthoritative(t.Context())
		require.NoError(t, err)
		var peaks []float32
		for _, row := range rows {
			if row.Key[49] == prefix.KindAuthArchiveAssoc {
				edge, err := codec.DecodeAssocEdge(row.Value)
				require.NoError(t, err)
				peaks = append(peaks, edge.PeakWeight)
			}
		}
		require.Equal(t, []float32{.8}, peaks)
		require.NoError(t, view.Close())
		v.checkTrial()
	})
}
