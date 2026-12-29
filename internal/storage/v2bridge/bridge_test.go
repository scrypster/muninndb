package v2bridge_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/scoring"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fixture struct {
	*v2bridge.Store
	db    *v2.Store
	ws    [8]byte
	dir   string
	clock *policy.ManualClock
}

func open(t *testing.T, dir string) *fixture {
	t.Helper()
	clock := policy.NewManualClock(time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC).UnixNano())
	session, err := upgrade.EnsureV2(dir, upgrade.Options{Target: upgrade.NewTarget(), AppliedAt: time.Unix(0, clock.NowUnixNano())})
	require.NoError(t, err)
	require.NoError(t, session.Close())
	db, err := v2.Open(v2.Options{Path: filepath.Join(dir, "pebble-v2"), Clock: clock, GroupCommitDelay: -1})
	require.NoError(t, err)
	s := v2bridge.New(db, clock)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return &fixture{s, db, s.VaultPrefix("sample"), dir, clock}
}

func (f *fixture) write(t *testing.T, concept string, vec ...float32) storage.ULID {
	t.Helper()
	key, err := f.WriteEngram(t.Context(), f.ws, &storage.Engram{Concept: concept, Content: "text for " + concept, CreatedBy: "writer", Tags: []string{"fruit:apple"}, Embedding: vec, CallerVector: len(vec) > 0})
	require.NoError(t, err)
	return key
}

func (f *fixture) check(t *testing.T) {
	t.Helper()
	require.NoError(t, f.Close())
	target := upgrade.NewTarget()
	plan, err := upgrade.PreflightUpdate(f.dir, target)
	require.NoError(t, err)
	opt := upgrade.Options{Target: target, AppliedAt: time.Unix(0, f.clock.NowUnixNano())}
	require.NoError(t, upgrade.RunTrial(f.dir, upgrade.Update{ID: "bridge", FromBinary: "v2", TargetBinary: "v2.1"}, opt, plan.Workspace, target.CheckIndexes))
}

func TestLifecycleAndIndexes(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	idx := fts.NewV2Index(f.Store)
	key := f.write(t, "orchard")
	check := func(total, retired, docs uint64) {
		t.Helper()
		stats, err := f.VaultStats(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, total, stats.Total)
		require.Equal(t, retired, stats.Retired)
		keywords, err := idx.V2Stats(ctx, ws)
		require.NoError(t, err)
		require.Equal(t, docs, keywords.TotalDocs)
	}
	check(1, 0, 1)
	v, err := f.Pin(ctx, ws)
	require.NoError(t, err)
	require.NoError(t, f.UpdateTags(ctx, ws, key, []string{"fruit:pear", "ripe"}))
	old, err := v.ListByTag("fruit:apple", 0)
	require.NoError(t, err)
	require.Equal(t, [][16]byte{key}, old)
	require.NoError(t, v.Close())
	list, err := f.ListByTagsAllInRange(ctx, ws, []string{"fruit:pear", "ripe"}, time.Time{}, time.Time{}, 1)
	require.NoError(t, err)
	require.Equal(t, []storage.ULID{key}, list)
	hits, err := idx.Search(ctx, ws, "ripe", 1)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, [16]byte(key), hits[0].ID)
	require.NoError(t, f.SoftDelete(ctx, ws, key))
	check(1, 1, 0)
	require.NoError(t, f.Restore(ctx, ws, key))
	check(1, 0, 1)
	e, err := f.GetEngram(ctx, ws, key)
	require.NoError(t, err)
	require.Equal(t, "orchard", e.Concept)
	_, err = f.DeleteEngram(ctx, ws, key)
	require.NoError(t, err)
	check(0, 0, 0)
	_, err = f.GetEngram(ctx, ws, key)
	require.ErrorIs(t, err, storage.ErrNotFound)
	f.check(t)
}

func TestAtomicBatchAndVaultIncarnation(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	a := f.write(t, "initial")
	b := f.NewBatch()
	e := &storage.Engram{Concept: "pending", Content: "rollback"}
	require.NoError(t, b.WriteEngram(ctx, ws, e))
	require.NoError(t, b.WriteAssociation(ctx, ws, e.ID, storage.ULID{99}, &storage.Association{RelType: storage.RelSupports, Weight: .8}))
	require.ErrorIs(t, b.Commit(), v2.ErrDanglingEndpoint)
	require.Equal(t, int64(1), f.GetVaultCount(ctx, ws))
	_, err := f.GetEngram(ctx, ws, e.ID)
	require.ErrorIs(t, err, storage.ErrNotFound)
	old, err := f.GetEngram(ctx, ws, a)
	require.NoError(t, err)
	f.clock.Advance(time.Hour)
	b = f.NewBatch()
	until := time.Unix(0, f.clock.NowUnixNano()).UTC()
	require.NoError(t, b.StampValidUntil(ctx, ws, a, until, true))
	require.NoError(t, b.StampValidUntil(ctx, ws, a, until.Add(time.Hour), true))
	require.NoError(t, b.Commit())
	stamped, err := f.GetEngram(ctx, ws, a)
	require.NoError(t, err)
	require.Equal(t, until, stamped.ValidUntil)
	require.Equal(t, old.UpdatedAt, stamped.UpdatedAt)
	require.Equal(t, old.State, stamped.State)
	b = f.NewBatch()
	require.NoError(t, b.WriteEngram(ctx, ws, e))
	n, err := f.ClearVault(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.ErrorIs(t, b.Commit(), v2.ErrIncarnationMismatch)
	require.Zero(t, f.GetVaultCount(ctx, ws))
	k := f.write(t, "renamed")
	require.NoError(t, f.RenameVault(ctx, "sample", "newname"))
	require.NoError(t, f.Close())
	next := open(t, f.dir)
	e, err = next.GetEngram(ctx, keys.VaultPrefix("newname"), k)
	require.NoError(t, err)
	require.Equal(t, "renamed", e.Concept)
	n, err = next.DeleteVault(ctx, "newname")
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	names, err := next.ListVaultNames()
	require.NoError(t, err)
	require.Empty(t, names)
	next.check(t)
}

func TestConcurrentRegistrationAndReceipts(t *testing.T) {
	f := open(t, t.TempDir())
	ctx := t.Context()
	const parallel = 32
	var wg sync.WaitGroup
	var results [parallel]v2.RememberResult
	var errs [parallel]error
	for i := range parallel {
		wg.Go(func() {
			results[i], errs[i] = f.Remember(ctx, f.VaultPrefix("sample"), v2.RememberInput{Concept: "shared", Content: "value", OpID: "one-operation"})
		})
	}
	wg.Wait()
	for i := range parallel {
		require.NoError(t, errs[i])
		require.Equal(t, results[0].ID, results[i].ID)
	}
	require.Equal(t, int64(1), f.GetVaultCount(ctx, f.ws))
	key := storage.ULID(results[0].ID)
	rec, err := f.CheckIdempotency(ctx, "one-operation")
	require.NoError(t, err)
	require.Equal(t, key.String(), rec.EngramID)
	require.NoError(t, f.WriteIdempotency(ctx, "second", key.String()))
	rec, err = f.CheckIdempotency(ctx, "second")
	require.NoError(t, err)
	require.Equal(t, key.String(), rec.EngramID)
	for _, upsert := range []bool{false, true} {
		in := v2.RememberInput{Concept: "same", Content: "value", DedupByContent: !upsert}
		if upsert {
			in.UpsertKey = "fixed"
		}
		first, err := f.Remember(ctx, f.ws, in)
		require.NoError(t, err)
		if upsert {
			in.Content = "new"
		}
		second, err := f.Remember(ctx, f.ws, in)
		require.NoError(t, err)
		if upsert {
			require.True(t, second.UpsertUpdated)
			require.NotEqual(t, first.ID, second.ID)
		} else {
			require.True(t, second.DuplicateContent)
			require.Equal(t, first.ID, second.ID)
		}
	}
}

func TestLineage(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	root := f.write(t, "first")
	cur := [16]byte(root)
	for i := range 100 {
		f.clock.Advance(time.Second)
		next, err := f.Evolve(ctx, ws, v2.EvolveInput{TargetID: cur, NewConcept: "revision", NewContent: fmt.Sprint(i)})
		require.NoError(t, err)
		cur = next.SuccessorID
	}
	v, err := f.Pin(ctx, ws)
	require.NoError(t, err)
	resolution, err := v.Lineage().Resolve(lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: f.clock.NowUnixNano()}, nil), root)
	require.NoError(t, err)
	require.Equal(t, cur, resolution.ResolvedID)
	require.NoError(t, v.Close())
	another := f.write(t, "another")
	merged, err := f.Consolidate(ctx, ws, v2.ConsolidateInput{SourceIDs: [][16]byte{cur, another}, Concept: "summary", Content: "merged"})
	require.NoError(t, err)
	e, err := f.GetEngram(ctx, ws, merged.MergedID)
	require.NoError(t, err)
	require.Equal(t, "merged", e.Content)
	for _, retire := range []bool{false, true} {
		a, b, c := f.write(t, "fork"), f.write(t, "left"), f.write(t, "right")
		seed, err := v2.PrepareSeedLegacyConflict(v2.NewULIDAt(f.clock.NowUnixNano()), codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, ForkPointID: a, BranchIDs: [][16]byte{b, c}}, []codec.SupersedeDecl{{PredID: a, SuccID: b, Kind: codec.SupersedeKindEvolve}, {PredID: a, SuccID: c, Kind: codec.SupersedeKindEvolve}}, [][16]byte{a, b, c})
		require.NoError(t, err)
		vid, inc, _ := f.db.LookupVault("sample")
		g, err := policy.IssueGrant(policy.GrantSpec{DatasetID: f.db.DatasetID(), VaultID: vid, Incarnation: inc, Mode: policy.ModeAdmin, OpClass: policy.OpAdmin})
		require.NoError(t, err)
		_, err = f.db.Submit(ctx, g, seed)
		require.NoError(t, err)
		require.NoError(t, f.ResolveFork(ctx, ws, storage.ForkResolution{Root: a, Keep: b, Rivals: []storage.ULID{c}, Retire: retire}))
		successors, err := f.SupersedersOf(ctx, ws, a)
		require.NoError(t, err)
		require.Equal(t, []storage.ULID{b}, successors)
		rival, err := f.GetEngram(ctx, ws, c)
		require.NoError(t, err)
		require.Equal(t, retire, codec.LifecycleState(rival.State).IsRetired())
	}
	f.check(t)
}

func TestGraphAndPrivateState(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	a, b, c := f.write(t, "orange"), f.write(t, "pear"), f.write(t, "lime")
	require.NoError(t, f.WriteAssociation(ctx, ws, a, b, &storage.Association{RelType: storage.RelSupports, Weight: .8, Confidence: 1}))
	err := f.UpdateAssocWeightBatch(ctx, []storage.AssocWeightUpdate{{WS: ws, Src: a, Dst: b, Weight: .8}, {WS: ws, Src: a, Dst: c, Weight: .8, CountDelta: 3}})
	var skip *storage.AssocBatchSkipError
	require.ErrorAs(t, err, &skip)
	require.Equal(t, []int{0}, skip.CollisionSkips())
	f.clock.Advance(time.Hour)
	for range 2 {
		_, err = f.DecayAssocWeights(ctx, ws, time.Hour, .05, 0)
		require.NoError(t, err)
		w, err := f.GetAssocWeight(ctx, ws, a, c)
		require.NoError(t, err)
		require.InDelta(t, .4, w, .0001)
	}
	f.clock.Advance(9 * time.Hour)
	n, err := f.DecayAssocWeights(ctx, ws, time.Hour, .05, .1)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	revived, err := f.RestoreArchivedEdgesTransitive(ctx, ws, a, 5, 1)
	require.NoError(t, err)
	require.Equal(t, []storage.ULID{c}, revived)
	require.NoError(t, f.UpsertRelationshipRecord(ctx, ws, a, storage.RelationshipRecord{FromEntity: "pear", RelType: "is", ToEntity: "fruit", Weight: .8}))
	require.NoError(t, f.WriteEntityEngramLink(ctx, ws, b, "fruit"))
	timeline, err := f.EntityTimeline(ctx, ws, prefix.EntityNameHash("fruit"), 0, 0, storage.ULID{})
	require.NoError(t, err)
	require.Len(t, timeline, 2)
	require.Less(t, storage.CompareULIDs(timeline[0].ID, timeline[1].ID), 0)
	clusters, err := f.GetEntityClusters(ctx, ws, 1, 0)
	require.NoError(t, err)
	require.Len(t, clusters, 1)
	require.NoError(t, f.RelinkEntityEngramLink(ctx, ws, a, "pear", "plum"))
	require.NoError(t, f.RelinkRelationshipEntity(ctx, ws, "pear", "plum"))
	rels, err := f.GetRelationshipsForEntity(ctx, ws, prefix.EntityNameHash("plum"), 0)
	require.NoError(t, err)
	require.Len(t, rels, 1)
	require.Equal(t, "fruit", rels[0].To)
	require.NoError(t, f.TouchAccess(ctx, ws, a))
	require.NoError(t, f.UpdateRelevance(ctx, ws, a, .75, 10))
	e, err := f.GetEngram(ctx, ws, a)
	require.NoError(t, err)
	require.Equal(t, uint32(1), e.AccessCount)
	require.Equal(t, float32(.75), e.Relevance)
	for _, first := range []bool{true, false} {
		added, err := f.FlagContradiction(ctx, ws, b, a)
		require.NoError(t, err)
		require.Equal(t, first, added)
	}
	require.NoError(t, f.ResolveContradiction(ctx, ws, a, b))
	require.NoError(t, f.WriteOrdinal(ctx, ws, a, b, 3))
	ordinal, ok, err := f.ReadOrdinal(ctx, ws, a, b)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int32(3), ordinal)
	require.NoError(t, f.DeleteOrdinal(ctx, ws, a, b))
	_, ok, err = f.ReadOrdinal(ctx, ws, a, b)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, f.SetTransitionBatch(ctx, []storage.TransitionSet{{WS: ws, Src: a, Dst: b, Count: 4}}))
	targets, err := f.GetTopTransitions(ctx, ws, a, 2)
	require.NoError(t, err)
	require.Equal(t, []storage.TransitionTarget{{ID: b, Count: 4}}, targets)
	require.NoError(t, f.WriteCoherence(ws, [7]int64{9}))
	coherence, ok, err := f.ReadCoherence(ws)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(9), coherence[0])
	require.NoError(t, f.PutVaultWeights(ctx, ws, codec.VaultWeights{UpdateCount: 15}))
	weights, ok, err := f.GetVaultWeights(ctx, ws)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(15), weights.UpdateCount)
	require.NoError(t, f.PutDreamState(ctx, ws, codec.DreamState{EngramsAtDream: 3}))
	dream, ok, err := f.GetDreamState(ctx, ws)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(3), dream.EngramsAtDream)
	require.NoError(t, f.PutRecallEvent(ctx, ws, v2.RecallEventInput{Event: &codec.RecallEvent{ID: c, Context: []string{"fruit"}}, ReadOnlyHeader: &codec.RecallReadOnlyHeader{EventID: c, At: 1}, Label: &codec.RecallLabel{EventID: c, EngramID: a, Polarity: 1}, DayMarker: &codec.RecallDayMarker{DayID: b, EngramID: a, Posts: 2}}))
	label, ok, err := f.GetRecallLabel(ctx, ws, c, a, [8]byte{})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint8(1), label.Polarity)
	require.NoError(t, f.PutProspectiveIntent(ctx, ws, codec.ProspectiveIntent{ID: a, Cue: "orchard"}))
	intents, err := f.ListProspectiveIntents(ctx, ws, 0)
	require.NoError(t, err)
	require.Len(t, intents, 1)
	require.NoError(t, f.SetLease(ctx, ws, a, codec.AdvisoryLease{Owner: "holder", HeartbeatNs: f.clock.NowUnixNano(), TTLNs: int64(time.Minute)}))
	lease, err := f.GetLease(ctx, ws, a)
	require.NoError(t, err)
	require.Equal(t, int64(60), lease.TTLSeconds)
	f.check(t)
}

type embedder struct{ fail bool }

func (e embedder) Embed(context.Context, []string) ([]float32, error) {
	if e.fail {
		return nil, errors.New("provider offline")
	}
	return []float32{1, 0}, nil
}

func (embedder) Tokenize(text string) []string { return fts.Tokenize(text) }

func TestActivationAndServingSpaceRestart(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	a, err := f.RegisterSpace(ctx, ws, codec.SpaceSpec{Provider: "local", Model: "primary", Dim: 2})
	require.NoError(t, err)
	b, err := f.RegisterSpace(ctx, ws, codec.SpaceSpec{Provider: "local", Model: "secondary", Dim: 2})
	require.NoError(t, err)
	serve := func(space [32]byte, prev uint64) {
		require.NoError(t, f.SetActiveSpacePtr(ctx, ws, codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: space, Epoch: prev + 1}, prev))
	}
	serve(a.SpaceID, 0)
	semantic := f.write(t, "citrus", 1, 0)
	lexical := f.write(t, "saffron", 0, 1)
	reg := hnsw.NewV2Registry(f.Store, nil)
	require.NoError(t, reg.RebuildVault(ws))
	idx := fts.NewV2Index(f.Store)
	for _, fail := range []bool{false, true} {
		engine := activation.New(f.Store, activation.NewFTSAdapter(idx), activation.NewHNSWAdapter(reg), embedder{fail})
		engine.SetScoreClockForTesting(func() time.Time { return time.Unix(0, f.clock.NowUnixNano()) })
		result, err := engine.Run(ctx, &activation.ActivateRequest{VaultPrefix: ws, Context: []string{"saffron"}, Threshold: .10, MaxResults: 2, ReadOnly: true, Weights: &activation.Weights{SemanticSimilarity: .6, FullTextRelevance: .4, UseACTR: true}})
		engine.Close()
		require.NoError(t, err)
		require.NotEmpty(t, result.Activations)
		want := semantic
		if fail {
			want = lexical
			require.NotEmpty(t, result.SemanticDegradedReason)
		}
		require.Equal(t, fail, result.SemanticDegraded)
		require.Equal(t, want, result.Activations[0].Engram.ID)
	}
	_, err = f.PutVector(ctx, ws, lexical, b.SpaceID, codec.Vector{Dim: 2, Origin: codec.VectorOriginCaller, Codec: codec.VectorCodecRawFloat32, Float32: []float32{1, 0}})
	require.NoError(t, err)
	search := func(want storage.ULID) {
		t.Helper()
		hits, err := reg.Search(ctx, ws, []float32{1, 0}, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, [16]byte(want), hits[0].ID)
	}
	serve(b.SpaceID, 1)
	search(lexical)
	serve(a.SpaceID, 2)
	search(semantic)
	reg.Close()
	require.NoError(t, f.Close())
	next := open(t, f.dir)
	v, err := next.Pin(ctx, ws)
	require.NoError(t, err)
	manifest, ok, err := v.LoadHNSWManifest(a.SpaceID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint32(2), manifest.Count)
	chunk, ok, err := v.LoadHNSWChunk(a.SpaceID, manifest.Generation, 0)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEmpty(t, chunk)
	require.NoError(t, v.Close())
	reg = hnsw.NewV2Registry(next.Store, nil)
	search(semantic)
	reg.Close()
	require.Zero(t, reg.ResidentBytes())
	next.check(t)
}

func TestPackedGeneration(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	reg, err := f.RegisterSpace(ctx, ws, codec.SpaceSpec{Provider: "local", Model: "primary", Dim: 2})
	require.NoError(t, err)
	require.NoError(t, f.SetActiveSpacePtr(ctx, ws, codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: reg.SpaceID, Epoch: 1}, 0))
	const count = 1025
	var first storage.ULID
	for i := 0; i < count; {
		b := f.NewBatch()
		for range min(64, count-i) {
			e := &storage.Engram{Concept: fmt.Sprintf("record%d", i), Content: "graph", Embedding: []float32{1, float32(i) / 100}, CallerVector: true}
			require.NoError(t, b.WriteEngram(ctx, ws, e))
			if i == 0 {
				first = e.ID
			}
			i++
		}
		require.NoError(t, b.Commit())
	}
	index := hnsw.NewV2Registry(f.Store, nil)
	require.NoError(t, index.RebuildVault(ws))
	require.Equal(t, count, index.VaultVectors(ws))
	require.NotNil(t, index.RebuildStatus(ws))
	index.Close()
	require.ErrorIs(t, index.Insert(ctx, ws, first, []float32{0, 1}), v2.ErrStoreClosed)
	require.NoError(t, f.Close())
	next := open(t, f.dir)
	index = hnsw.NewV2Registry(next.Store, nil)
	search := func() storage.ULID {
		t.Helper()
		hits, err := index.Search(ctx, ws, []float32{1, 0}, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		return hits[0].ID
	}
	require.Equal(t, first, search())
	require.Nil(t, index.RebuildStatus(ws))
	require.NoError(t, next.TouchAccess(ctx, ws, first))
	require.Equal(t, first, search())
	require.Nil(t, index.RebuildStatus(ws))
	require.NoError(t, next.SoftDelete(ctx, ws, first))
	require.NotEqual(t, first, search())
	require.NoError(t, next.Restore(ctx, ws, first))
	require.Equal(t, first, search())
	index.Close()
	require.Zero(t, index.ResidentBytes())
	next.check(t)
}

func TestConcurrentLeaseAndConfidence(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	a, b := f.write(t, "first"), f.write(t, "second")
	require.NoError(t, f.ArmIntention(ctx, ws, a, []string{"Pear", "Orange"}, false))
	const workers = 32
	var outcomes [workers]storage.CASOutcome
	var errs [workers]error
	var group sync.WaitGroup
	for i := range workers {
		group.Go(func() {
			lease := storage.Lease{Owner: fmt.Sprint(i), TTLSeconds: 10, Heartbeat: f.clock.NowUnixNano()}
			outcomes[i], errs[i] = f.CompareAndSet(ctx, ws, a, storage.CASCondition{Lease: &storage.Lease{}}, storage.CASMutation{Lease: &lease})
			if errs[i] == nil {
				_, _, errs[i] = f.UpdateConfidenceWithContradiction(ctx, ws, a, -1.0/64, b, true)
			}
			if errs[i] == nil {
				errs[i] = f.MarkIntentionFired(ctx, ws, a, []string{"pear", "orange"}, false)
			}
		})
	}
	group.Wait()
	lease, err := f.GetLease(ctx, ws, a)
	require.NoError(t, err)
	wins := 0
	for i, out := range outcomes {
		require.NoError(t, errs[i])
		require.Equal(t, lease, out.Lease)
		if out.Applied {
			wins++
		}
	}
	require.Equal(t, 1, wins)
	got, err := f.GetConfidence(ctx, ws, a)
	require.NoError(t, err)
	require.Equal(t, float32(.5), got)
	pairs, err := f.GetContradictions(ctx, ws)
	require.NoError(t, err)
	require.Len(t, pairs, 1)
	armed, err := f.ScanArmedForEntity(ctx, ws, "PEAR")
	require.NoError(t, err)
	require.Len(t, armed, 1)
	require.Equal(t, uint32(workers), armed[0].FiredCount)
	require.NoError(t, f.MarkIntentionFired(ctx, ws, a, armed[0].Cues, true))
	ok, err := f.IsIntentionArmedOnCue(ctx, ws, "orange", a)
	require.NoError(t, err)
	require.False(t, ok)
	f.check(t)
}

func TestRecallPurposeAndClear(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	a, b := f.write(t, "apple"), f.write(t, "pear")
	original := &storage.RecallEvent{Context: []string{"orchard"}, SurfacedAt: f.clock.NowUnixNano(), Entries: []storage.RecallSurfacedEntry{{ID: a.String(), Score: .8}}}
	require.NoError(t, f.WriteRecallEvent(ctx, ws, b, original))
	_, err := f.GetRecallEvent(ctx, ws, b, storage.RecallEventPurpose("unknown"))
	require.Error(t, err)
	event, err := f.GetRecallEvent(ctx, ws, b, storage.RecallPurposeLabel)
	require.NoError(t, err)
	require.Equal(t, original, event)
	require.True(t, f.RecallEventExists(ws, b))
	count, err := f.CountRecallEventsSince(ctx, ws, time.Unix(0, f.clock.NowUnixNano()))
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.NoError(t, f.SoftDelete(ctx, ws, a))
	deleted, err := f.ListDeleted(ctx, ws, 1)
	require.NoError(t, err)
	require.Len(t, deleted, 1)
	require.Equal(t, a, deleted[0].ID)
	cache := f.TransitionCache()
	cache.Incr(ws, a, b)
	before := f.VaultIncarnation("sample")
	_, err = f.ClearVault(ctx, ws)
	require.NoError(t, err)
	require.NotEqual(t, before, f.VaultIncarnation("sample"))
	require.NoError(t, cache.Flush(ctx))
	transitions, err := f.GetTopTransitions(ctx, ws, a, 1)
	require.NoError(t, err)
	require.Empty(t, transitions)
	require.False(t, f.RecallEventExists(ws, b))
	f.check(t)
}

func TestSessionPaging(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	start := time.Unix(0, f.clock.NowUnixNano())
	b := f.NewBatch()
	var ids []storage.ULID
	for i := range 53 {
		key := storage.ULID(v2.NewULIDAt(start.Add(time.Duration(i) * time.Millisecond).UnixNano()))
		e := &storage.Engram{ID: key, Concept: fmt.Sprint(i), Content: "session", CreatedAt: start.Add(time.Duration(53-i) * time.Millisecond)}
		require.NoError(t, b.WriteEngram(ctx, ws, e))
		ids = append(ids, key)
	}
	require.NoError(t, b.Commit())
	require.NoError(t, f.SoftDelete(ctx, ws, ids[30]))
	page, n, err := f.LiveEngramsCreatedSinceNewestFirst(ctx, ws, start, nil, 0, 0)
	require.NoError(t, err)
	require.Equal(t, 52, n)
	require.Len(t, page, 50)
	require.Equal(t, ids[52], page[0].ID)
	require.Equal(t, ids[2], page[49].ID)
	next, n, err := f.LiveEngramsCreatedSinceNewestFirst(ctx, ws, start, &page[49].ID, 0, 50)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Len(t, next, 2)
	require.Equal(t, ids[1], next[0].ID)
	require.Equal(t, ids[0], next[1].ID)
}

type beforeSubmitBackend struct {
	v2bridge.Backend
	before func()
}

func (b beforeSubmitBackend) Submit(ctx context.Context, g policy.Grant, p v2.Prepared) (v2.Commit, error) {
	b.before()
	return b.Backend.Submit(ctx, g, p)
}

func TestRetireForkWithDescendants(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	root, keep, rival, child := f.write(t, "fork"), f.write(t, "keep"), f.write(t, "rival"), f.write(t, "child")
	decls := []codec.SupersedeDecl{{PredID: root, SuccID: keep, Kind: codec.SupersedeKindEvolve}, {PredID: root, SuccID: rival, Kind: codec.SupersedeKindEvolve}, {PredID: rival, SuccID: child, Kind: codec.SupersedeKindEvolve}}
	seed, err := v2.PrepareSeedLegacyConflict(v2.NewULIDAt(f.clock.NowUnixNano()), codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, ForkPointID: root, BranchIDs: [][16]byte{keep, rival}}, decls, [][16]byte{root, keep, rival, child})
	require.NoError(t, err)
	vid, inc, _ := f.db.LookupVault("sample")
	grant, err := policy.IssueGrant(policy.GrantSpec{DatasetID: f.db.DatasetID(), VaultID: vid, Incarnation: inc, Mode: policy.ModeAdmin, OpClass: policy.OpAdmin})
	require.NoError(t, err)
	_, err = f.db.Submit(ctx, grant, seed)
	require.NoError(t, err)
	req := storage.ForkResolution{Root: root, Keep: keep, Rivals: []storage.ULID{rival}, Retire: true}
	require.ErrorIs(t, f.ResolveFork(ctx, ws, req), storage.ErrForkChanged)
	req.Rivals = append(req.Rivals, child)
	stale := v2bridge.New(beforeSubmitBackend{f.db, func() { require.NoError(t, f.ResolveFork(ctx, ws, req)) }}, f.clock)
	stale.VaultPrefix("sample")
	require.ErrorIs(t, stale.ResolveFork(ctx, ws, req), storage.ErrForkChanged)
	for _, key := range req.Rivals {
		e, err := f.GetEngram(ctx, ws, key)
		require.NoError(t, err)
		require.Equal(t, storage.StateSoftDeleted, e.State)
	}
	f.check(t)
}

func TestEngineFeedbackAndIndexMaintenance(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	key := f.write(t, "orchard")
	require.NoError(t, f.DeleteVaultNameOnly(ctx, "sample", ws))
	require.True(t, f.VaultNameExists("sample"))
	count, err := f.RebuildFTS(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	hits, err := fts.NewV2Index(f.Store).Search(ctx, ws, "orchard", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, [16]byte(key), hits[0].ID)
	now := time.Unix(0, f.clock.NowUnixNano())
	day := now.Unix() / 86400
	cred := [8]byte{1}
	for i := range 200 {
		_, first, bump, err := f.UpsertRecallDayMarker(ctx, ws, day, key, cred, now.UnixMilli()+int64(i), true, storage.DayMarkerPost{Positive: i%2 == 0})
		require.NoError(t, err)
		require.Equal(t, i == 0, first)
		require.Equal(t, i == 0, bump)
		f.RecordFeedback(ctx, ws, scoring.FeedbackSignal{EngramID: key, Timestamp: now.Add(time.Duration(i) * time.Second), Accessed: true})
	}
	weights, ok, err := f.GetVaultWeights(ctx, ws)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 1, weights.UpdateCount)
	markers := 0
	require.NoError(t, f.ScanRecallDayMarkers(ctx, ws, day, day, func(id storage.ULID, c [8]byte, m *storage.RecallDayMarker) error {
		markers++
		require.Equal(t, key, id)
		require.Equal(t, cred, c)
		require.EqualValues(t, 200, m.Posts)
		require.EqualValues(t, 100, m.Positive)
		require.EqualValues(t, 100, m.Negative)
		return nil
	}))
	require.Equal(t, 1, markers)
	f.check(t)
}

func TestEngineEnrichmentAndPending(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	key := f.write(t, "orchard")
	e, err := f.GetEngram(ctx, ws, key)
	require.NoError(t, err)
	hash := storage.EnrichmentInputHash(e)
	applied, err := f.ApplyEmbeddingAtomic(ctx, ws, key, []float32{0, 1}, 2, hash, nil)
	require.NoError(t, err)
	require.True(t, applied)
	result, err := f.ApplyEnrichmentAtomicWithOutcome(ctx, ws, key, storage.EnrichmentBundle{RequireLive: true, ExpectedInputHash: hash, ApplySummary: true, Summary: "fruit trees"})
	require.NoError(t, err)
	require.EqualValues(t, 0x42, result.DigestFlags)
	e, err = f.GetEngram(ctx, ws, key)
	require.NoError(t, err)
	require.Equal(t, "fruit trees", e.Summary)
	require.Equal(t, []float32{0, 1}, e.Embedding)
	require.False(t, e.CallerVector)
	next := f.write(t, "blossom")
	work, err := f.PendingEngrams(ctx, 2, 10)
	require.NoError(t, err)
	require.Len(t, work.Ranges, 1)
	it := f.OpenPending(ctx, work.Ranges[0])
	require.True(t, it.Next())
	require.Equal(t, next, it.Engram().ID)
	require.False(t, it.Next())
	require.NoError(t, it.Close())
	f.check(t)
}

func TestMergeDuplicateTagsAndArchive(t *testing.T) {
	f := open(t, t.TempDir())
	ctx := t.Context()
	survivor := f.write(t, "tree")
	duplicate := f.write(t, "orchard")
	require.NoError(t, f.UpdateTags(ctx, f.ws, duplicate, []string{"fruit:apple", "ripe"}))
	cluster := storage.DuplicateCluster{Survivor: survivor, Duplicates: []storage.ULID{survivor, duplicate, duplicate}}
	unlock := f.LockDuplicateCluster(cluster)
	merge, err := f.MergeDuplicatesLocked(ctx, f.ws, cluster)
	unlock()
	require.NoError(t, err)
	require.Equal(t, 1, merge.Archived)
	require.NotNil(t, merge.Tags)
	require.Equal(t, []string{"fruit:apple"}, merge.Tags.PreviousTags)
	require.Equal(t, []string{"fruit:apple", "ripe"}, merge.Tags.Engram.Tags)
	got, err := f.GetEngram(ctx, f.ws, survivor)
	require.NoError(t, err)
	require.Equal(t, merge.Tags.Engram.Tags, got.Tags)
	archived, err := f.GetEngram(ctx, f.ws, duplicate)
	require.NoError(t, err)
	require.Equal(t, storage.StateArchived, archived.State)
	f.check(t)
}

func TestUncommittedVectors(t *testing.T) {
	f := open(t, t.TempDir())
	ctx := t.Context()
	batch := f.NewBatch()
	require.NoError(t, batch.WriteEngram(ctx, f.ws, &storage.Engram{Concept: "orchard", Content: "pear", Embedding: []float32{1, 0}}))
	batch.Discard()
	assert.False(t, f.VaultNameExists("sample"))
	missing := f.VaultPrefix("absent")
	assert.ErrorIs(t, f.UpdateExistingEmbedding(ctx, missing, storage.NewULID(), []float32{0, 1}), storage.ErrNotFound)
	assert.False(t, f.VaultNameExists("absent"))
	bad := f.NewBatch()
	require.NoError(t, bad.WriteEngram(ctx, f.VaultPrefix("rejected"), &storage.Engram{Concept: "orchard", Content: "pear", Embedding: []float32{1, 0}, Associations: []storage.Association{{TargetID: storage.NewULID(), RelType: storage.RelSupports, Weight: .5}}}))
	require.ErrorIs(t, bad.Commit(), storage.ErrDanglingEndpoint)
	assert.False(t, f.VaultNameExists("rejected"))
	f.write(t, "apple", 1, 0)
	key := f.write(t, "pear")
	assert.ErrorIs(t, f.UpdateExistingEmbedding(ctx, f.ws, storage.NewULID(), []float32{1, 0}), storage.ErrNotFound)
	applied, err := f.ApplyEmbeddingAtomic(ctx, f.ws, key, []float32{1, 0, 0}, 2, [32]byte{}, nil)
	assert.False(t, applied)
	var mismatch *types.DimMismatchError
	if assert.ErrorAs(t, err, &mismatch) {
		assert.Equal(t, types.DimMismatchError{Want: 2, Got: 3}, *mismatch)
	}
	names, err := f.ListVaultNames()
	require.NoError(t, err)
	assert.Equal(t, []string{"sample"}, names)
	f.check(t)
}

func TestRelinkOneShot(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	key := f.write(t, "migration")
	require.NoError(t, f.ArmIntention(ctx, ws, key, []string{"Postgres", "Migration-Plan"}, true))
	require.NoError(t, f.RelinkProspectiveIntent(ctx, ws, "Postgres", "PostgreSQL"))
	old, err := f.ScanArmedForEntity(ctx, ws, "postgres")
	require.NoError(t, err)
	assert.Empty(t, old)
	moved, err := f.ScanArmedForEntity(ctx, ws, "postgresql")
	require.NoError(t, err)
	assert.Len(t, moved, 1)
	sibling, err := f.ScanArmedForEntity(ctx, ws, "migration-plan")
	require.NoError(t, err)
	require.Len(t, sibling, 1)
	assert.Equal(t, []string{"PostgreSQL", "Migration-Plan"}, sibling[0].Cues)
	require.NoError(t, f.MarkIntentionFired(ctx, ws, key, sibling[0].Cues, true))
	remaining, err := f.ListProspectiveIntents(ctx, ws, 0)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestResetEmbeddingStages(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	failed := f.write(t, "failed")
	both := f.write(t, "both")
	require.NoError(t, f.SetDigestFlag(ctx, ws, failed, 0x80))
	require.NoError(t, f.SetDigestFlag(ctx, ws, both, 0x82))
	n, err := f.ResetEmbeddings(ctx, ws)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	work, err := f.PendingEngrams(ctx, 0x82, 10)
	require.NoError(t, err)
	require.EqualValues(t, 2, work.Total)
}

func TestArchiveWithoutActivation(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	a, b := f.write(t, "apple"), f.write(t, "pear")
	edge := codec.AssocEdge{RelType: codec.RelCoActivated, Weight: .1, PeakWeight: .1, CoActivationCount: 2, TimePresenceMask: codec.AssocTimeCreated, CreatedAtNs: f.clock.NowUnixNano()}
	cmd, err := v2.PrepareImportAssociation(v2.AssocRecord{SourceID: a, TargetID: b, Edge: edge}, f.clock)
	require.NoError(t, err)
	_, err = f.Submit(ctx, ws, cmd)
	require.NoError(t, err)
	f.clock.Advance(48 * time.Hour)
	archived, err := f.DecayAssocWeights(ctx, ws, time.Hour, .05, .05)
	require.NoError(t, err)
	require.Equal(t, 1, archived)
	n, err := f.GCArchivedEdges(ctx, ws)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestRequireLiveAtCommit(t *testing.T) {
	for _, change := range []string{"retire", "expire", "delete", "edit"} {
		t.Run(change, func(t *testing.T) {
			f := open(t, t.TempDir())
			ctx, ws := t.Context(), f.ws
			key, err := f.WriteEngram(ctx, ws, &storage.Engram{Concept: "tree", Content: "apple", ValidUntil: time.Unix(0, f.clock.NowUnixNano()).Add(time.Hour)})
			require.NoError(t, err)
			stale := v2bridge.New(beforeSubmitBackend{f.db, func() {
				switch change {
				case "retire":
					require.NoError(t, f.SoftDelete(ctx, ws, key))
				case "expire":
					f.clock.Advance(time.Hour)
				case "delete":
					_, err := f.DeleteEngram(ctx, ws, key)
					require.NoError(t, err)
				case "edit":
					require.NoError(t, f.UpdateTags(ctx, ws, key, []string{"fruit"}))
				}
			}}, f.clock)
			stale.VaultPrefix("sample")
			_, err = stale.ApplyEnrichmentAtomicWithOutcome(ctx, ws, key, storage.EnrichmentBundle{RequireLive: true, ApplySummary: true, Summary: "fruit tree"})
			if change == "edit" {
				require.ErrorIs(t, err, storage.ErrEnrichmentConflict)
			} else {
				require.ErrorIs(t, err, storage.ErrSupersededDeleted)
			}
		})
	}
}

func TestReclaimImportedLegacySpace(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	key := f.write(t, "pear", 1, 0)
	legacy, err := f.RegisterSpace(ctx, ws, codec.SpaceSpec{Provider: "legacy", Model: "SpaceVector", Dim: 2})
	require.NoError(t, err)
	_, err = f.PutVector(ctx, ws, key, legacy.SpaceID, codec.Vector{Origin: codec.VectorOriginLegacyUnattributed, Codec: codec.VectorCodecRawFloat32, Dim: 2, Float32: []float32{0, 1}})
	require.NoError(t, err)
	m, err := f.LoadManifest(ws)
	require.NoError(t, err)
	now := time.Unix(0, f.clock.NowUnixNano())
	m.Frozen[spaces.SpaceID{}] = now.Add(time.Hour)
	m.Frozen[m.State.Active.ID] = now.Add(24 * time.Hour)
	m.State.Previous = m.State.Active
	next := spaces.EmbeddedSpec(3)
	sid, err := next.ID()
	require.NoError(t, err)
	m.Specs[sid] = next
	m.State.Active = spaces.Space{ID: sid, Dim: 3}
	m.State.Desired = m.State.Active
	require.NoError(t, f.SaveManifest(ctx, ws, m))
	m, err = f.LoadManifest(ws)
	require.NoError(t, err)
	require.True(t, m.Frozen[spaces.SpaceID{}].Equal(now.Add(time.Hour)))
	f.clock.Advance(time.Hour)
	delete(m.Frozen, spaces.SpaceID{})
	err = f.SaveManifest(ctx, ws, m, spaces.SpaceID{})
	require.NoError(t, err)
	_, ok, err := f.SpaceSpec(ctx, ws, legacy.SpaceID)
	require.NoError(t, err)
	require.False(t, ok)
	f.check(t)
}

func TestRepairSpaceEmbeddingAfterHardDelete(t *testing.T) {
	f := open(t, t.TempDir())
	key := f.write(t, "pear", 1, 0)
	_, err := f.DeleteEngram(t.Context(), f.ws, key)
	require.NoError(t, err)
	applied, err := f.RepairSpaceEmbedding(t.Context(), f.ws, key, []float32{1, 0}, [32]byte{}, nil)
	require.ErrorIs(t, err, storage.ErrSupersededDeleted)
	require.False(t, applied)
}

func TestResolveForkReplicatesResidualCycle(t *testing.T) {
	ctx := t.Context()
	clock := policy.NewManualClock(1700000000000000000)
	initial := open(t, t.TempDir())
	dataset, history := initial.db.DatasetID(), initial.db.HistoryID()
	dir := filepath.Join(initial.dir, "pebble-v2")
	require.NoError(t, initial.Close())
	until := clock.MonotonicNano() + int64(time.Hour)
	node := func(role v2.RoleKind, path string) *v2.Store {
		return v2test.Open(t, v2.Options{Path: path, Clock: clock, DatasetID: dataset, HistoryID: history, InitialRole: v2.RoleFence{
			Role: role, LeaderID: "leader", Term: 1, HistoryID: history, LeaseValidUntilNs: until, LeaseCheck: func(int64) bool { return true },
		}})
	}
	leader := node(v2.RoleLeader, t.TempDir())
	follower := node(v2.RoleFollower, dir)
	s := v2bridge.New(leader, clock)
	f := fixture{Store: s, ws: s.VaultPrefix("sample")}
	root, keep, rival, child := f.write(t, "fork"), f.write(t, "keep"), f.write(t, "rival"), f.write(t, "child")
	v2test.SeedConflict(t, leader, "sample", root, [2][16]byte{root, keep}, [2][16]byte{root, rival}, [2][16]byte{rival, child}, [2][16]byte{child, rival})
	require.NoError(t, f.ResolveFork(ctx, f.ws, storage.ForkResolution{Root: root, Keep: keep, Rivals: []storage.ULID{rival}}))
	peer, err := policy.IssuePeerGrant("leader", 1, history, until)
	require.NoError(t, err)
	meta, err := leader.ReplicationMeta()
	require.NoError(t, err)
	for seq := uint64(1); seq <= meta.HeadSeq; seq++ {
		entry, ok, err := leader.ReplicationEntry(seq)
		require.NoError(t, err)
		require.True(t, ok)
		_, err = follower.Apply(ctx, peer, entry)
		require.NoError(t, err, "sequence %d of %d", seq, meta.HeadSeq)
	}
	view, err := v2bridge.New(follower, clock).Pin(ctx, f.ws)
	require.NoError(t, err)
	member, ok, err := view.Lineage().GetMember(rival)
	require.NoError(t, err)
	require.True(t, ok)
	conflict, ok, err := view.Lineage().GetConflict(member.LineageID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, codec.ConflictCycle, conflict.Kind)
	require.Equal(t, member.LineageID, conflict.LineageID)
	require.NoError(t, view.Close())
	require.NoError(t, follower.Close())
	db, err := pebble.Open(dir, &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, upgrade.NewTarget().CheckIndexes(t.TempDir(), db))
}

func TestEditInputInvalidatesPreviousAndServingVectors(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	key := f.write(t, "original")
	for i, model := range []string{"previous", "current"} {
		reg, err := f.RegisterSpace(ctx, ws, codec.SpaceSpec{Provider: "local", Model: model, Dim: 2})
		require.NoError(t, err)
		require.NoError(t, f.SetActiveSpacePtr(ctx, ws, codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: reg.SpaceID, Epoch: uint64(i + 1)}, uint64(i)))
		_, err = f.PutVector(ctx, ws, key, reg.SpaceID, codec.Vector{InputRev: 1, Dim: 2, Origin: codec.VectorOriginGenerated, Codec: codec.VectorCodecRawFloat32, Float32: []float32{1, 0}})
		require.NoError(t, err)
	}
	require.NoError(t, f.EditInput(ctx, ws, &storage.Engram{ID: key, Concept: "after", Content: "edited content"}))
	f.check(t)
}

func TestBatchAccessCache(t *testing.T) {
	ctx := t.Context()
	clock := policy.NewManualClock(1700000000000000000)
	db := v2test.Open(t, v2.Options{Path: t.TempDir(), Clock: clock, BodyCacheCapacity: 4})
	s := v2bridge.New(db, clock)
	f := fixture{Store: s, ws: s.VaultPrefix("sample")}
	var ids []storage.ULID
	for i := range 8 {
		ids = append(ids, f.write(t, fmt.Sprint(i)))
	}
	warm, cold := ids[:4], ids[4:]
	clock.Advance(time.Second)
	_, err := f.GetEngrams(ctx, f.ws, warm)
	require.NoError(t, err)
	for _, id := range warm {
		assert.Equal(t, clock.NowUnixNano(), f.EngramLastAccessNs(f.ws, id))
		_, err = f.GetEngram(ctx, f.ws, id)
		require.NoError(t, err)
	}
	snap, closer, err := f.ReadSnapshot(ctx, f.ws)
	require.NoError(t, err)
	defer closer.Close()
	for _, base := range []context.Context{snap, ctx} {
		_, err = f.GetEngrams(storage.ContextWithNoAccessCacheStamp(base), f.ws, cold)
		require.NoError(t, err)
		for _, id := range warm {
			assert.Equal(t, clock.NowUnixNano(), f.EngramLastAccessNs(f.ws, id))
		}
	}
}

func TestNormalizedInlineWeights(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	target := f.write(t, "target")
	_, err := f.WriteEngram(ctx, ws, &storage.Engram{Concept: "conflicting", Content: "text", Associations: []storage.Association{{TargetID: target, RelType: storage.RelSupports}, {TargetID: target, RelType: storage.RelContradicts, Weight: 1}}})
	assert.ErrorIs(t, err, storage.ErrAssocRelTypeCollision)
	src, err := f.WriteEngram(ctx, ws, &storage.Engram{Concept: "bounded", Content: "text", Associations: []storage.Association{{TargetID: target, RelType: storage.RelSupports, Weight: 2}}})
	require.NoError(t, err)
	weight, err := f.GetAssocWeight(ctx, ws, src, target)
	require.NoError(t, err)
	require.Equal(t, float32(1), weight)
}

func TestPairLearningPreservesSupersession(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	a, b := f.write(t, "before"), f.write(t, "after")
	require.NoError(t, f.WriteAssociation(ctx, ws, b, a, &storage.Association{RelType: storage.RelSupersedes, Weight: 1}))
	require.NoError(t, f.UpdateAssocWeightBatch(ctx, []storage.AssocWeightUpdate{{WS: ws, Src: b, Dst: a, Weight: .4, CountDelta: 1}}))
	v, err := f.Pin(ctx, ws)
	require.NoError(t, err)
	defer v.Close()
	for rel, w := range map[codec.RelType]float32{codec.RelSupersedes: 1, codec.RelCoActivated: .4} {
		edge, ok, err := v.Relations().GetEdge(b, rel, a)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, w, edge.Weight)
	}
}

func TestEntitySourceSurvivesPartialUpdate(t *testing.T) {
	f := open(t, t.TempDir())
	rec := storage.EntityRecord{Name: "Pear", Type: "fruit"}
	for _, source := range []string{"enrichment", ""} {
		require.NoError(t, f.UpsertEntityRecord(t.Context(), f.ws, rec, source))
	}
	got, err := f.GetEntityRecord(t.Context(), f.ws, rec.Name)
	require.NoError(t, err)
	require.Equal(t, "enrichment", got.Source)
}

func TestBatchCommitsAndIsolatesConflictingRecords(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	makeItem := func(concept string) storage.EngramBatchItem {
		return storage.EngramBatchItem{WSPrefix: ws, Engram: &storage.Engram{Concept: concept, Content: "batch"}}
	}
	seq := func() uint64 {
		v, err := f.Pin(ctx, ws)
		require.NoError(t, err)
		defer v.Close()
		return v.Stamp().Seq
	}
	f.write(t, "existing")
	before := seq()
	items := []storage.EngramBatchItem{makeItem("one"), makeItem("two")}
	ids, errs := f.WriteEngramBatch(ctx, items)
	require.NoError(t, errors.Join(errs...))
	assert.Equal(t, before+1, seq())
	items = []storage.EngramBatchItem{makeItem("three"), makeItem("conflict"), makeItem("four")}
	items[1].Engram.ID = ids[0]
	ids, errs = f.WriteEngramBatch(ctx, items)
	require.ErrorIs(t, errs[1], v2.ErrConflict)
	require.Zero(t, ids[1])
	for _, i := range []int{0, 2} {
		require.NoError(t, errs[i])
		e, err := f.GetEngram(ctx, ws, ids[i])
		require.NoError(t, err)
		require.Equal(t, items[i].Engram.Concept, e.Concept)
	}
}

func TestV2GraphSurvivesOverlayAndEvictionDuringSearch(t *testing.T) {
	f := open(t, t.TempDir())
	ctx, ws := t.Context(), f.ws
	a, b := f.write(t, "first", 1, 0), f.write(t, "second", 0, 1)
	reg := hnsw.NewV2Registry(f.Store, nil)
	defer reg.Close()
	require.NoError(t, reg.RebuildVault(ws))
	reg.ResetVault(ws)
	q := []float32{1, 0}
	search := func(want ...storage.ULID) {
		t.Helper()
		hits, err := reg.Search(ctx, ws, q, 10)
		require.NoError(t, err)
		require.Len(t, hits, len(want))
		for i, k := range want {
			require.Equal(t, [16]byte(k), hits[i].ID)
		}
	}
	search(a, b)
	require.NoError(t, f.WriteAssociation(ctx, ws, a, b, &storage.Association{RelType: storage.RelContradicts, Weight: .6}))
	search(a, b)
	require.Nil(t, reg.RebuildStatus(ws))
	c := f.write(t, "third", .6, .8)
	ptr, ok, err := f.ActiveSpacePtr(ctx, ws)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = f.PutVector(ctx, ws, a, ptr.ServingSpaceID, codec.Vector{Dim: 2, InputRev: 1, Origin: codec.VectorOriginCaller, Codec: codec.VectorCodecRawFloat32, Float32: []float32{-1, 0}})
	require.NoError(t, err)
	search(c, b, a)
	_, err = f.DeleteEngram(ctx, ws, b)
	require.NoError(t, err)
	search(c, a)
	require.Equal(t, 2, reg.VaultVectors(ws))
	require.Nil(t, reg.RebuildStatus(ws))
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		var once sync.Once
		hits, _, _, err := reg.SearchLive(ctx, ws, q, 2, func([16]byte) bool {
			once.Do(func() { close(entered); <-release })
			return false
		}, 0)
		if err == nil && (len(hits) != 2 || hits[0].ID != c || hits[1].ID != a) {
			err = fmt.Errorf("pinned results %v", hits)
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("search ended before visiting a vector: %v", err)
	case <-time.After(5 * time.Second):
		close(release)
		<-done
		t.Fatal("search did not start")
	}
	evicted := make(chan struct{})
	go func() { reg.ResetVault(ws); close(evicted) }()
	select {
	case <-evicted:
		assert.Positive(t, reg.ResidentBytes())
	case <-time.After(5 * time.Second):
		t.Error("eviction blocked on a reader")
	}
	close(release)
	require.NoError(t, <-done)
	<-evicted
	require.Zero(t, reg.ResidentBytes())
}
