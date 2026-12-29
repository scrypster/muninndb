package releasegate

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/stretchr/testify/require"
)

type vault struct {
	store              *storage.Store
	clock              *policy.ManualClock
	admin, write, read policy.Grant
}

func newVault(t testing.TB, opts storage.Options) *vault {
	t.Helper()
	clock := policy.NewManualClock(time.Unix(1700000000, 0).UnixNano())
	opts.Clock = clock
	s, err := storage.Open(opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	spec := policy.GrantSpec{Principal: "owner", Mode: policy.ModeAdmin, DatasetID: s.DatasetID(), OpClass: policy.OpAdmin}
	admin, err := policy.IssueGrant(spec)
	require.NoError(t, err)
	create, err := storage.PrepareCreateVault("sample", clock)
	require.NoError(t, err)
	commit, err := s.Submit(t.Context(), admin, create)
	require.NoError(t, err)
	result := commit.Result.(storage.CreateVaultResult)
	spec.VaultID, spec.Incarnation = result.VaultID, result.IncarnationID
	admin, err = policy.IssueGrant(spec)
	require.NoError(t, err)
	spec.Mode, spec.OpClass = policy.ModeFull, policy.OpMutate
	write, err := policy.IssueGrant(spec)
	require.NoError(t, err)
	spec.Mode, spec.OpClass, spec.ReadOnly = policy.ModeObserve, policy.OpRead, true
	read, err := policy.IssueGrant(spec)
	require.NoError(t, err)
	return &vault{s, clock, admin, write, read}
}

func memoryVault(t *testing.T) *vault {
	return newVault(t, storage.Options{Path: "db", FS: vfs.NewMem(), GroupCommitDelay: -1})
}

func (v *vault) submit(t testing.TB, cmd storage.Prepared) storage.Commit {
	t.Helper()
	c, err := v.store.Submit(t.Context(), v.write, cmd)
	require.NoError(t, err)
	return c
}

func (v *vault) remember(t testing.TB, in storage.RememberInput) [16]byte {
	t.Helper()
	cmd, err := storage.PrepareRemember(in, v.clock)
	require.NoError(t, err)
	return v.submit(t, cmd).Result.(storage.RememberResult).ID
}

func (v *vault) pin(t testing.TB) storage.View {
	t.Helper()
	view, err := v.store.Pin(t.Context(), v.read)
	require.NoError(t, err)
	return view
}

func TestGate_Issue06_V2SingleWriterAtomicityAndNoMOL(t *testing.T) {
	t.Run("no legacy memory operation log", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "../storage")
		cmd.Env = append(os.Environ(), "GOWORK=off")
		out, err := cmd.Output()
		require.NoError(t, err)
		require.NotContains(t, strings.Fields(string(out)), "github.com/scrypster/muninndb/internal/wal")
	})
	t.Run("retired page boundary", func(t *testing.T) {
		for _, ordinal := range []uint64{4095, 4096} {
			page, bit := codec.RetiredPageAndBit(ordinal)
			if ordinal == 4095 {
				require.Equal(t, uint64(0), page)
				require.Equal(t, uint16(4095), bit)
			} else {
				require.Equal(t, uint64(1), page)
				require.Zero(t, bit)
			}
			var bits codec.RetiredBitmapPage
			bits.Set(bit)
			encoded, err := codec.EncodeRetiredBitmapPage(bits)
			require.NoError(t, err)
			restored, err := codec.DecodeRetiredBitmapPage(encoded)
			require.NoError(t, err)
			require.True(t, restored.Test(bit))
			require.Equal(t, 1, restored.Count())
		}
	})
	t.Run("synced publication survives loss of unsynced writes", func(t *testing.T) {
		fs := vfs.NewStrictMem()
		opts := storage.Options{Path: "db", FS: fs, GroupCommitDelay: -1}
		v := newVault(t, opts)
		root, err := fs.OpenDir("/")
		require.NoError(t, err)
		require.NoError(t, root.Sync())
		require.NoError(t, root.Close())
		before := v.pin(t)
		id := v.remember(t, storage.RememberInput{Concept: "harbour", Content: "quartzite"})
		checkIndex(t, before, nil, 0)
		require.NoError(t, before.Close())
		fs.SetIgnoreSyncs(true)
		require.NoError(t, v.store.Close())
		fs.ResetToSyncedState()
		fs.SetIgnoreSyncs(false)
		opts.Clock = v.clock
		s, err := storage.Open(opts)
		require.NoError(t, err)
		defer s.Close()
		view, err := s.Pin(t.Context(), v.read)
		require.NoError(t, err)
		defer view.Close()
		checkIndex(t, view, [][16]byte{id}, 0)
		body, ok, err := view.Memories().GetBody(id)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "quartzite", body)
	})
	t.Run("concurrent writes and retirement across bitmap words", func(t *testing.T) {
		v := newVault(t, storage.Options{Path: "db", FS: vfs.NewMem()})
		const n = 130
		rows := make([][16]byte, n)
		var wg sync.WaitGroup
		for worker := range 32 {
			wg.Go(func() {
				for i := worker; i < n; i += 32 {
					cmd, err := storage.PrepareRemember(storage.RememberInput{Concept: fmt.Sprintf("rock%d", i), Content: "quartzite"}, v.clock)
					if err != nil {
						t.Error(err)
						return
					}
					c, err := v.store.Submit(t.Context(), v.write, cmd)
					if err != nil {
						t.Error(err)
						return
					}
					rows[i] = c.Result.(storage.RememberResult).ID
				}
			})
		}
		wg.Wait()
		if t.Failed() {
			return
		}
		initial := v.pin(t)
		defer initial.Close()
		ordered := make([][16]byte, n)
		for _, id := range rows {
			hdr, found, err := initial.Memories().GetHeader(id)
			require.NoError(t, err)
			require.True(t, found)
			require.Less(t, hdr.DenseOrdinal, uint64(n))
			require.Zero(t, ordered[hdr.DenseOrdinal])
			ordered[hdr.DenseOrdinal] = id
		}
		retired := map[[16]byte]bool{}
		for _, i := range []int{0, 63, 64, 65, 127, 128, 129} {
			id := ordered[i]
			cmd, err := storage.PrepareSoftDelete(id, nil)
			require.NoError(t, err)
			v.submit(t, cmd)
			retired[id] = true
		}
		restored := ordered[64]
		restore, err := storage.PrepareRestore(restored)
		require.NoError(t, err)
		v.submit(t, restore)
		delete(retired, restored)
		view := v.pin(t)
		defer view.Close()
		var live [][16]byte
		for _, id := range rows {
			got, err := view.Memories().IsRetired(id)
			require.NoError(t, err)
			require.Equal(t, retired[id], got, "%x", id)
			if !retired[id] {
				live = append(live, id)
			}
		}
		checkIndex(t, initial, rows, 0)
		checkIndex(t, view, live, len(retired))
	})
}

func checkIndex(t *testing.T, view storage.View, live [][16]byte, retired int) {
	t.Helper()
	stats, err := view.Stats()
	require.NoError(t, err)
	require.Equal(t, uint64(len(live)+retired), stats.Total)
	require.Equal(t, uint64(retired), stats.Retired)
	fts, err := view.Keywords().Stats()
	require.NoError(t, err)
	require.Equal(t, uint64(len(live)), fts.TotalDocs)
	hits, err := view.Keywords().Search("quartzite", len(live)+retired+1)
	require.NoError(t, err)
	require.Len(t, hits, len(live))
	want := make(map[[16]byte]bool, len(live))
	for _, id := range live {
		want[id] = true
	}
	for _, hit := range hits {
		require.True(t, want[hit.ID], "unexpected or duplicate posting %x", hit.ID)
		delete(want, hit.ID)
	}
	require.Empty(t, want)
}

func TestGate_Issue10_LineageUnlimitedDepthAndResolveFork(t *testing.T) {
	t.Parallel()
	v := memoryVault(t)
	root := v.remember(t, storage.RememberInput{Concept: "initial", Content: "edition zero"})
	head := root
	for i := 1; i <= 250; i++ {
		v.clock.Advance(time.Millisecond)
		cmd, err := storage.PrepareEvolve(storage.EvolveInput{TargetID: head, NewConcept: "revision", NewContent: fmt.Sprintf("edition %d", i)}, v.clock)
		require.NoError(t, err)
		head = v.submit(t, cmd).Result.(storage.EvolveResult).SuccessorID
	}
	policy := lineage.ViewPolicy{NowNs: v.clock.NowUnixNano(), CallerOwner: "reader"}
	gate := lineage.NewVisibilityGate(policy, nil)
	view := v.pin(t)
	res, err := view.Lineage().Resolve(gate, root)
	require.NoError(t, view.Close())
	require.NoError(t, err)
	require.Equal(t, lineage.ResolveSubstituted, res.Status)
	require.Equal(t, head, res.ResolvedID)
	require.LessOrEqual(t, int(res.LineageReads), 2)
	lease, err := storage.PrepareSetLease(head, codec.AdvisoryLease{Owner: "another", HeartbeatNs: policy.NowNs, TTLNs: int64(time.Minute)})
	require.NoError(t, err)
	v.submit(t, lease)
	hidden := v.pin(t)
	defer hidden.Close()
	restricted := lineage.NewVisibilityGate(policy, hidden.Memories())
	invisible, err := hidden.Lineage().Resolve(restricted, root)
	require.NoError(t, err)
	require.Equal(t, lineage.ResolveAbstained, invisible.Status)
	require.Zero(t, invisible.ResolvedID)
	require.Nil(t, invisible.ResolvedHeader)
	stale, err := storage.PrepareEvolve(storage.EvolveInput{TargetID: root, NewConcept: "stale", NewContent: "stale edit", ViewPolicy: &policy}, v.clock)
	require.NoError(t, err)
	_, err = v.store.Submit(t.Context(), v.write, stale)
	var redacted *lineage.SupersededError
	require.ErrorAs(t, err, &redacted)
	require.False(t, redacted.HeadNamed)
	require.Zero(t, redacted.HeadID)

	for _, action := range []lineage.ResolveForkAction{lineage.ResolveForkUnlink, lineage.ResolveForkRetireOther} {
		t.Run(string(action), func(t *testing.T) {
			var ids [3][16]byte
			for i := range ids {
				ids[i] = v.remember(t, storage.RememberInput{Concept: string(action), Content: fmt.Sprintf("branch %d", i)})
			}
			root, keep, other := ids[0], ids[1], ids[2]
			lid := storage.NewULIDAt(v.clock.NowUnixNano())
			seed, err := storage.PrepareSeedLegacyConflict(lid, codec.LineageConflict{
				Kind: codec.ConflictMultiSuccessorFork, ForkPointID: root, BranchIDs: ids[1:],
			}, []codec.SupersedeDecl{
				{PredID: root, SuccID: keep, Kind: codec.SupersedeKindEvolve},
				{PredID: root, SuccID: other, Kind: codec.SupersedeKindEvolve},
			}, ids[:])
			require.NoError(t, err)
			_, err = v.store.Submit(t.Context(), v.admin, seed)
			require.NoError(t, err)
			fork := v.pin(t)
			defer fork.Close()
			ambiguous, err := fork.Lineage().Resolve(gate, root)
			require.NoError(t, err)
			require.Equal(t, lineage.ResolveAbstained, ambiguous.Status)
			require.Equal(t, "ambiguous_version", ambiguous.AbstainedReason)
			req := lineage.ResolveForkRequest{LineageID: lid, ExpectedRev: 1, Action: action}
			if action == lineage.ResolveForkUnlink {
				req.WithdrawDecls = []lineage.DeclKey{{PredID: root, SuccID: other}}
			} else {
				req.KeepBranchID = keep
				req.RetireBranchIDs = [][16]byte{other}
			}
			resolve, err := storage.PrepareResolveFork(req, v.clock)
			require.NoError(t, err)
			v.submit(t, resolve)
			fixed := v.pin(t)
			defer fixed.Close()
			current, err := fixed.Lineage().Resolve(gate, root)
			require.NoError(t, err)
			require.Equal(t, lineage.ResolveSubstituted, current.Status)
			require.Equal(t, keep, current.ResolvedID)
			retired, err := fixed.Memories().IsRetired(other)
			require.NoError(t, err)
			require.Equal(t, action == lineage.ResolveForkRetireOther, retired)
		})
	}
}

func atomicEnrichment(t *testing.T) {
	v := memoryVault(t)
	id := v.remember(t, storage.RememberInput{Concept: "rock", Content: "quartzite"})
	before := v.pin(t)
	defer before.Close()
	h, found, err := before.Memories().GetHeader(id)
	require.NoError(t, err)
	require.True(t, found)
	input := storage.EnrichmentInput{ID: id, Stage: 1, ExpectedUpdatedAtNs: new(h.UpdatedAtNs - 1), Entities: []storage.InlineEntityInput{{Name: "mineral"}}}
	stale, err := storage.PrepareApplyEnrichment(input)
	require.NoError(t, err)
	_, err = v.store.Submit(t.Context(), v.write, stale)
	require.ErrorIs(t, err, storage.ErrConflict)
	rejected := v.pin(t)
	defer rejected.Close()
	input.ExpectedUpdatedAtNs = &h.UpdatedAtNs
	good, err := storage.PrepareApplyEnrichment(input)
	require.NoError(t, err)
	require.True(t, v.submit(t, good).Result.(storage.ApplyEnrichmentResult).Applied)
	accepted := v.pin(t)
	defer accepted.Close()
	for _, view := range []storage.View{before, rejected, accepted} {
		_, entity, err := view.Entities().GetEntity("mineral")
		require.NoError(t, err)
		_, digest, err := view.Memories().GetDigestState(id, 1, [32]byte{})
		require.NoError(t, err)
		require.Equal(t, view == accepted, entity)
		require.Equal(t, view == accepted, digest)
	}
	late, err := storage.PrepareApplyEnrichment(storage.EnrichmentInput{ID: id, Stage: 2, Entities: []storage.InlineEntityInput{{Name: "orphan"}}})
	require.NoError(t, err)
	del, err := storage.PrepareSoftDelete(id, nil)
	require.NoError(t, err)
	v.submit(t, del)
	outcome := v.submit(t, late).Result.(storage.ApplyEnrichmentResult)
	require.False(t, outcome.Applied)
	require.Equal(t, "superseded_deleted", outcome.Outcome)
	after := v.pin(t)
	defer after.Close()
	_, found, err = after.Entities().GetEntity("orphan")
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = after.Memories().GetDigestState(id, 2, [32]byte{})
	require.NoError(t, err)
	require.False(t, found)
}
