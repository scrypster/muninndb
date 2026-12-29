package storage

import (
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func TestDomainMemoryIndexesAndTimeline(t *testing.T) {
	e := newTestEnv(t)
	submit := domainSubmit(t, e.store, e.full)
	a, b, c := [16]byte{1}, [16]byte{2}, [16]byte{3}
	submit(PrepareUpsertEntity(InlineEntityInput{Name: "Subject", EntityType: "topic", Confidence: .7}))
	at := e.clock.NowUnixNano()
	for _, id := range [][16]byte{b, a, c} {
		submit(PrepareRemember(RememberInput{ID: id, Concept: "test", Content: "data", CreatedBy: "writer", CreatedAtNs: &at, Tags: []string{"fruit:apple", "red"}}, e.clock))
		submit(PrepareLinkEntity(id, InlineEntityInput{Name: "subject"}))
	}
	submit(PrepareUpsertRelationship(a, InlineRelationshipInput{From: "subject", Predicate: "uses", To: "tool", Confidence: .9}))
	submit(PrepareLinkEntity(a, InlineEntityInput{Name: "tool"}))
	pinned := domainPin(t, e.store, e.read)
	hash := prefix.EntityNameHash("Subject")
	if entity, ok, err := pinned.GetEntity(hash); err != nil || !ok || entity.MentionCount != 3 || entity.EntityType != "topic" {
		t.Fatal(entity, err)
	}
	if entities, err := pinned.ListEntities(2); err != nil || len(entities) != 2 {
		t.Fatal(entities, err)
	}
	if rows, err := pinned.EntityTimeline(hash, 1, 0, [16]byte{}); err != nil || len(rows) != 1 || rows[0].ID != a {
		t.Fatal(rows, err)
	}
	if rows, err := pinned.EntityTimeline(hash, 2, at, a); err != nil || len(rows) != 2 || rows[0].ID != b || rows[1].ID != c {
		t.Fatal(rows, err)
	}
	if rows, err := pinned.GetEntityClusters(1, 1); err != nil || len(rows) != 1 || rows[0].Count != 1 || rows[0].EntityB != "tool" {
		t.Fatal(rows, err)
	}
	if rows, err := pinned.GetRelationshipsForEntity(hash, 1); err != nil || len(rows) != 1 || rows[0].Predicate != "uses" {
		t.Fatal(rows, err)
	}
	if rows, err := pinned.ListByState(codec.StateActive, 1, a); err != nil || !slices.Equal(rows, [][16]byte{b}) {
		t.Fatal(rows, err)
	}
	if rows, err := pinned.ListByTag("red", 2); err != nil || !slices.Equal(rows, [][16]byte{a, b}) {
		t.Fatal(rows, err)
	}
	if rows, err := pinned.ListByCreator("writer", 2); err != nil || !slices.Equal(rows, [][16]byte{a, b}) {
		t.Fatal(rows, err)
	}
	if rows, err := pinned.ListByRawTagRange("fruit:app", 1); err != nil || !slices.Equal(rows, [][16]byte{a}) {
		t.Fatal(rows, err)
	}
	if rows, err := pinned.ListByCreatedDesc(1, b); err != nil || !slices.Equal(rows, [][16]byte{a}) {
		t.Fatal(rows, err)
	}
	submit(PrepareTouchAccess(b, at+10, math.MaxUint32))
	submit(PrepareTouchAccess(b, at+1, 1))
	trust, confidence, stability, relevance := codec.TrustVerified, float32(.75), float32(6), float32(.98)
	update, err := PrepareUpdateMeta(MetaUpdate{ID: b, Confidence: &confidence, Trust: &trust, Relevance: &relevance, Stability: &stability})
	relevance = 0
	submit(update, err)
	archived, soft, active := codec.StateArchived, codec.StateSoftDeleted, codec.StateActive
	submit(PrepareUpdateMeta(MetaUpdate{ID: a, State: &archived}))
	submit(PrepareUpdateMeta(MetaUpdate{ID: c, State: &soft}))
	v := domainPin(t, e.store, e.read)
	if rows, err := v.ListByCreatedDesc(2, [16]byte{}); err != nil || !slices.Equal(rows, [][16]byte{b, a}) {
		t.Fatal(rows, err)
	}
	if rows, err := v.EntityTimeline(hash, 10, 0, [16]byte{}); err != nil || len(rows) != 1 || rows[0].ID != b {
		t.Fatal(rows, err)
	}
	if rows, err := v.GetRelationshipsForEntity(hash, 1); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if rows, err := v.RecentActive(3); err != nil || !slices.Equal(rows, [][16]byte{b}) {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListByState(codec.StateArchived, 1, [16]byte{}); err != nil || !slices.Equal(rows, [][16]byte{a}) {
		t.Fatal(rows, err)
	}
	if stats, err := v.Stats(); err != nil || stats.Retired != 2 || stats.Total != 3 {
		t.Fatal(stats, err)
	}
	if retired, err := v.Memories().IsRetired(a); err != nil || !retired {
		t.Fatal(retired, err)
	}
	if h, ok, err := v.Memories().GetHeader(b); err != nil || !ok || h.AccessCount != math.MaxUint32 || h.LastAccessNs != at+10 || h.Confidence != confidence || h.Trust != trust || h.Stability != stability || h.Relevance != .98 || h.InputRev != 1 || h.BodyRev != 1 {
		t.Fatal(h, err)
	}
	if h, ok, err := pinned.Memories().GetHeader(b); err != nil || !ok || h.AccessCount != 0 {
		t.Fatal(h, err)
	}
	undo, err := PrepareUpdateMeta(MetaUpdate{ID: c, State: &active})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.store.Submit(t.Context(), e.full, undo); !errors.Is(err, ErrRestoreRequired) {
		t.Fatal(err)
	}
	submit(PrepareRestore(c))
	submit(PrepareUpdateMeta(MetaUpdate{ID: a, State: &active}))
	live := domainPin(t, e.store, e.full)
	if rows, err := live.EntityTimeline(hash, 3, 0, [16]byte{}); err != nil || len(rows) != 3 || rows[0].ID != a {
		t.Fatal(rows, err)
	}
	if stats, err := live.Stats(); err != nil || stats.Retired != 0 {
		t.Fatal(stats, err)
	}
	if rows, err := live.RecentActive(3); err != nil || !slices.Equal(rows, [][16]byte{b, c, a}) {
		t.Fatal(rows, err)
	}
}

func TestDomainAssociationUpdatesAndDecay(t *testing.T) {
	e := newTestEnv(t)
	submit := domainSubmit(t, e.store, e.full)
	a, b, c := [16]byte{1}, [16]byte{2}, [16]byte{3}
	for _, id := range [][16]byte{a, b, c} {
		submit(PrepareRemember(RememberInput{ID: id, Concept: "test", Content: "data"}, e.clock))
	}
	submit(PrepareLink(LinkInput{SourceID: a, TargetID: b, RelType: codec.RelSupports, Weight: 1}, e.clock))
	key := AssociationKey{Src: a, Dst: b}
	other := AssociationKey{Src: a, Dst: c}
	updates := []AssocWeightUpdate{
		{AssociationKey: key, Weight: .5, CountDelta: 1},
		{AssociationKey: key, Weight: 1, CountDelta: 3},
		{AssociationKey: key, Weight: .8, CountDelta: 4},
		{AssociationKey: other, Weight: .4, CountDelta: 100},
	}
	res := submit(PrepareUpdateAssocWeights(updates)).Result.(AssocUpdateResult)
	if !slices.Equal(res.CollisionSkips, []int{1}) || res.Updated != 3 {
		t.Fatal(res)
	}
	v := domainPin(t, e.store, e.read)
	if rows, err := v.GetAssociations([][16]byte{a}, 2); err != nil || len(rows[a]) != 2 || rows[a][0].Edge.RelType != codec.RelSupports || rows[a][1].Edge.Weight != .8 || rows[a][1].Edge.CoActivationCount != 5 {
		t.Fatal(rows, err)
	}
	if rows, err := v.GetReverseAssociations(b, 10); err != nil || len(rows) != 2 || rows[1].Edge.Weight != .8 {
		t.Fatal(rows, err)
	}
	decay := AssocDecay{HalfLife: time.Hour, MinWeight: .04}
	e.clock.Advance(time.Hour)
	first := submit(PrepareDecayAssocWeights(decay))
	idle := submit(PrepareDecayAssocWeights(decay))
	halfway := domainPin(t, e.store, e.full)
	if idle.Seq != first.Seq || halfway.Stamp().Seq != first.Seq || idle.Result.(AssocDecayResult) != (AssocDecayResult{}) {
		t.Fatalf("empty decay advanced sequence or changed edges: first=%+v idle=%+v stamp=%+v", first, idle, halfway.Stamp())
	}
	if rows, err := halfway.GetReverseAssociations(b, 10); err != nil || len(rows) != 2 || rows[1].Edge.Weight != .4 {
		t.Fatal(rows, err)
	}
	e.clock.Advance(9 * time.Hour)
	decay.ArchiveThreshold = 10
	decay.Limit = 1
	archived := 0
	for n := 0; n < 4; n++ {
		result := submit(PrepareDecayAssocWeights(decay)).Result.(AssocDecayResult)
		archived += result.Archived
		if result.Next == (AssociationKey{}) {
			break
		}
		decay.After = result.Next
	}
	if archived != 1 {
		t.Fatal(archived)
	}
	final := domainPin(t, e.store, e.full)
	if rows, err := final.GetReverseAssociations(c, 10); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if edge, ok, err := final.Relations().GetEdge(a, codec.RelCoActivated, b); err != nil || !ok || math.Abs(float64(edge.Weight)-.04) > 1e-6 {
		t.Fatal(edge, err)
	}
	reverse := AssociationKey{Src: c, Dst: a, RelType: codec.RelCoActivated}
	checkArchives(t, final, other, reverse)
	submit(PrepareUpdateAssocWeights([]AssocWeightUpdate{{AssociationKey: reverse, Weight: .4, CountDelta: 1}}))
	revived := domainPin(t, e.store, e.full)
	checkArchives(t, revived)
	if edge, ok, err := revived.Relations().GetEdge(c, codec.RelCoActivated, a); err != nil || !ok || edge.CoActivationCount != 101 {
		t.Error(edge, ok, err)
	}
	submit(PrepareDeleteAssociation(key))
	if rows, err := domainPin(t, e.store, e.full).GetReverseAssociations(b, 10); err != nil || len(rows) != 1 || rows[0].Edge.RelType != codec.RelSupports {
		t.Fatal(rows, err)
	}
}

func checkArchives(t *testing.T, v View, want ...AssociationKey) {
	t.Helper()
	rows, err := v.ExportAuthoritative(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var got []AssociationKey
	for _, row := range rows {
		if row.Key[49] != prefix.KindAuthArchiveAssoc {
			continue
		}
		_, src, rel, dst, err := prefix.ParseArchiveAssocKey(row.Key)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, AssociationKey{src, dst, codec.RelType(rel)})
	}
	if !slices.Equal(got, want) {
		t.Errorf("archives %v, want %v", got, want)
	}
}

func TestArchiveAssociationDeletion(t *testing.T) {
	for _, hardDelete := range []bool{true, false} {
		e := newTestEnv(t)
		submit := domainSubmit(t, e.store, e.full)
		a, b, c := [16]byte{1}, [16]byte{2}, [16]byte{3}
		for _, id := range [][16]byte{a, b, c} {
			submit(PrepareRemember(RememberInput{ID: id, Concept: "test", Content: "data"}, e.clock))
		}
		forward, reverse := AssociationKey{a, b, codec.RelCoActivated}, AssociationKey{b, a, codec.RelCoActivated}
		incoming := AssociationKey{c, a, codec.RelSupports}
		submit(PrepareLink(LinkInput{SourceID: c, TargetID: a, RelType: codec.RelSupports, Weight: .8}, e.clock))
		submit(PrepareUpdateAssocWeights([]AssocWeightUpdate{{AssociationKey: forward, Weight: .8, CountDelta: 10}, {AssociationKey: incoming, Weight: .8, CountDelta: 10}}))
		e.clock.Advance(time.Hour)
		submit(PrepareDecayAssocWeights(AssocDecay{HalfLife: time.Hour, MinWeight: .5, ArchiveThreshold: 1}))
		checkArchives(t, domainPin(t, e.store, e.full), forward, reverse, incoming)
		if hardDelete {
			submit(PrepareHardDelete(a))
			checkArchives(t, domainPin(t, e.store, e.full))
		} else {
			submit(PrepareDeleteAssociation(reverse))
			checkArchives(t, domainPin(t, e.store, e.full), incoming)
		}
	}
}

func TestAssociationEndpointExistence(t *testing.T) {
	e := newTestEnv(t)
	submit := domainSubmit(t, e.store, e.full)
	a, b, c := [16]byte{1}, [16]byte{2}, [16]byte{3}
	for _, id := range [][16]byte{a, b, c} {
		submit(PrepareRemember(RememberInput{ID: id, Concept: "test", Content: "data"}, e.clock))
	}
	submit(PrepareLink(LinkInput{SourceID: a, TargetID: b, RelType: codec.RelSupports, Weight: .8}, e.clock))
	archived, soft := codec.StateArchived, codec.StateSoftDeleted
	submit(PrepareUpdateMeta(MetaUpdate{ID: b, State: &archived}))
	submit(PrepareUpdateMeta(MetaUpdate{ID: a, State: &soft}))
	submit(PrepareHardDelete(c))
	result := submit(PrepareUpdateAssocWeights([]AssocWeightUpdate{
		{AssociationKey: AssociationKey{a, b, codec.RelSupports}, Weight: .6},
		{AssociationKey: AssociationKey{a, c, codec.RelSupports}, Weight: .6},
	})).Result.(AssocUpdateResult)
	if result.Updated != 1 || !slices.Equal(result.MissingEndpoints, []int{1}) {
		t.Error(result)
	}
	if edge, ok, err := domainPin(t, e.store, e.full).Relations().GetEdge(a, codec.RelSupports, b); err != nil || !ok || edge.Weight != .6 {
		t.Fatal(edge, ok, err)
	}
}

func TestArchivedKeywordHistory(t *testing.T) {
	e := newTestEnv(t)
	submit := domainSubmit(t, e.store, e.full)
	id := [16]byte{1}
	submit(PrepareRemember(RememberInput{ID: id, Concept: "orchard", Content: "unicorn"}, e.clock))
	archived := codec.StateArchived
	submit(PrepareUpdateMeta(MetaUpdate{ID: id, State: &archived}))
	at := e.clock.NowUnixNano()
	submit(PrepareSoftDelete(id, &at))
	if rows, err := domainPin(t, e.store, e.read).Keywords().Search("unicorn", 10); err != nil || len(rows) != 1 || rows[0].ID != id {
		t.Fatal(rows, err)
	}
	submit(PrepareRestore(id))
	if rows, err := domainPin(t, e.store, e.read).Keywords().Search("unicorn", 10); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}

func TestDecayBelowWriteEpsilon(t *testing.T) {
	e := newTestEnv(t)
	submit := domainSubmit(t, e.store, e.full)
	a, b, c := [16]byte{1}, [16]byte{2}, [16]byte{3}
	for _, id := range [][16]byte{a, b, c} {
		submit(PrepareRemember(RememberInput{ID: id, Concept: "test", Content: "data"}, e.clock))
	}
	archive := AssociationKey{Src: a, Dst: b, RelType: codec.RelCoActivated}
	clamp := AssociationKey{Src: a, Dst: c, RelType: codec.RelCoActivated}
	submit(PrepareUpdateAssocWeights([]AssocWeightUpdate{
		{AssociationKey: archive, Weight: .0008, CountDelta: 100},
		{AssociationKey: clamp, Weight: .0008, CountDelta: 1},
	}))
	e.clock.Advance(1000 * time.Hour)
	decay := AssocDecay{HalfLife: time.Hour, MinWeight: .05, ArchiveThreshold: .0001}
	got := submit(PrepareDecayAssocWeights(decay)).Result.(AssocDecayResult)
	if got.Archived != 1 || got.Updated != 1 {
		t.Fatal(got)
	}
	v := domainPin(t, e.store, e.read)
	checkArchives(t, v, archive, AssociationKey{Src: b, Dst: a, RelType: codec.RelCoActivated})
	edge, ok, err := v.Relations().GetEdge(a, codec.RelCoActivated, c)
	if err != nil || !ok || edge.Weight != float32(.0008)*float32(.05) {
		t.Fatal(edge, ok, err)
	}
}

func TestRememberRejectsNonFiniteInlineWeights(t *testing.T) {
	for _, weight := range []float64{math.Inf(1), math.Inf(-1), math.NaN()} {
		_, err := PrepareRemember(RememberInput{
			ID: [16]byte{1}, Concept: "test", Content: "data",
			Associations: []InlineAssocInput{{TargetID: [16]byte{2}, RelType: codec.RelSupports, Weight: float32(weight)}},
		}, nil)
		if !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("weight %v: %v", weight, err)
		}
	}
}
