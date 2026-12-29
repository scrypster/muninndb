package spaces

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

type ledger struct {
	state      State
	now        time.Time
	revision   uint64
	searchable map[string]uint64
	vectors    map[SpaceID]map[string]Vector
	work       map[SpaceID]map[string]SpaceObligation
	frozen     map[SpaceID]time.Time
	ready      map[SpaceID]bool
}

func (l *ledger) Now() time.Time         { return l.now }
func (l *ledger) Vault() string          { return "a" }
func (l *ledger) State() State           { return l.state }
func (l *ledger) SetState(s State)       { l.state = s }
func (l *ledger) SearchRevision() uint64 { return l.revision }
func (l *ledger) SearchableAfter(cursor string, limit int) ([]string, error) {
	var ids []string
	for id := range l.searchable {
		if id > cursor {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids[:min(limit, len(ids))], nil
}
func (l *ledger) SearchableRevision(id string) (uint64, bool) {
	rev, ok := l.searchable[id]
	return rev, ok
}
func (l *ledger) Vector(s SpaceID, id string) (Vector, bool) { v, ok := l.vectors[s][id]; return v, ok }
func (l *ledger) PutSpec(s SpaceID, _ SpaceSpec) {
	l.vectors[s] = make(map[string]Vector)
	l.work[s] = make(map[string]SpaceObligation)
}
func (l *ledger) PutVector(s SpaceID, id string, v Vector) { l.vectors[s][id] = v; l.revision++ }
func (l *ledger) PutObligation(o SpaceObligation)          { l.work[o.SpaceID][o.ID] = o }
func (l *ledger) ClearObligation(s SpaceID, id string)     { delete(l.work[s], id) }
func (l *ledger) ClearObligations(s SpaceID)               { clear(l.work[s]) }
func (l *ledger) Remaining(s SpaceID) uint64               { return uint64(len(l.work[s])) }
func (l *ledger) IndexReady(s SpaceID) bool                { return l.ready[s] }
func (l *ledger) Freeze(s SpaceID, until time.Time)        { l.frozen[s] = until }
func (l *ledger) FrozenUntil(s SpaceID) (time.Time, bool)  { until, ok := l.frozen[s]; return until, ok }
func (l *ledger) Thaw(s SpaceID)                           { delete(l.frozen, s) }
func (l *ledger) DeleteSpaceRange(s SpaceID) {
	delete(l.frozen, s)
	delete(l.vectors, s)
	delete(l.ready, s)
	delete(l.work, s)
}

func steady(t *testing.T, grace time.Duration) (*TransitionManager, *ledger) {
	t.Helper()
	old := spec()
	old.Revision = "original"
	id, err := old.ID()
	if err != nil {
		t.Fatal(err)
	}
	active := Space{id, old.Dim}
	l := &ledger{
		now: time.Unix(1, 0), state: State{Active: active, Desired: active, Enumerated: true},
		searchable: make(map[string]uint64), vectors: make(map[SpaceID]map[string]Vector),
		work: make(map[SpaceID]map[string]SpaceObligation), frozen: make(map[SpaceID]time.Time),
		ready: map[SpaceID]bool{id: true},
	}
	l.PutSpec(id, old)
	l.PutSpec(SpaceID{}, SpaceSpec{})
	m, err := NewTransitionManager(l, grace)
	if err != nil {
		t.Fatal(err)
	}
	return m, l
}

func transition(t *testing.T, grace time.Duration) (*TransitionManager, *ledger) {
	t.Helper()
	m, l := steady(t, grace)
	if err := m.Begin(l, spec()); err != nil {
		t.Fatal(err)
	}
	return m, l
}

func (l *ledger) finish(t *testing.T, m *TransitionManager) Verification {
	t.Helper()
	for _, job := range l.work[l.state.Desired.ID] {
		if ok, err := m.Complete(l, job, []float32{3, 4}); !ok || err != nil {
			t.Fatalf("completion %+v %v", job, err)
		}
	}
	proof, err := Verify(l)
	if err != nil {
		t.Fatal(err)
	}
	return proof
}

func TestShadowEnumerationAndConditionalCompletion(t *testing.T) {
	m, l := transition(t, 0)
	old, next := l.state.Active.ID, l.state.Desired.ID
	for i := range 1000 {
		l.searchable[fmt.Sprintf("superseded-%04d", i)] = 1
	}
	l.searchable["head"] = 1
	l.PutVector(old, "head", Vector{Caller, 1, []float32{1, 2}})
	l.PutVector(next, "head", Vector{Caller, 1, []float32{2, 1}})
	if err := m.Enumerate(l); err != nil {
		t.Fatal(err)
	}
	if l.state.Enumerated || l.state.Cursor == "" {
		t.Fatal("expected resumable cursor")
	}
	if _, err := Verify(l); err != ErrNotReady {
		t.Fatal("incomplete enumeration verified")
	}
	l.searchable["added-behind-cursor"] = 1
	m.OnWrite(l, "added-behind-cursor")
	for !l.state.Enumerated {
		if err := m.Enumerate(l); err != nil {
			t.Fatal(err)
		}
	}
	if l.Remaining(next) != 1001 || l.Remaining(old) != 0 {
		t.Fatalf("work %d", l.Remaining(next))
	}
	jobs := l.work[next]
	late := jobs["superseded-0001"]
	l.PutVector(next, late.ID, Vector{Caller, 1, []float32{6, 8}})
	if ok, err := m.Complete(l, late, []float32{3, 4}); ok || err != nil {
		t.Fatalf("overwrote caller %v", err)
	}
	if v := l.vectors[next][late.ID]; v.Origin != Caller || !slices.Equal(v.Values, []float32{6, 8}) {
		t.Fatalf("caller changed %+v", v)
	}
	stale := jobs["superseded-0002"]
	l.searchable[stale.ID]++
	m.OnWrite(l, stale.ID)
	if ok, err := m.Complete(l, stale, []float32{1, 0}); ok || err != nil || jobs[stale.ID].InputRev != 2 {
		t.Fatal("stale result consumed a new obligation")
	}
	deleted := jobs["superseded-0003"]
	delete(l.searchable, deleted.ID)
	m.OnWrite(l, deleted.ID)
	if ok, err := m.Complete(l, deleted, []float32{1, 0}); ok || err != nil {
		t.Fatal("resurrected a deleted vector")
	}
	if ok, err := m.Complete(l, jobs[stale.ID], []float32{0, 0}); ok || err == nil {
		t.Fatal("invalid vector consumed work")
	}
	if _, err := Verify(l); err != ErrNotReady {
		t.Fatal("missing vectors verified")
	}
	proof := l.finish(t, m)
	if err := m.Cutover(l, proof); err != ErrNotReady {
		t.Fatal("activated before index ready")
	}
	l.ready[next] = true
	l.searchable["new"] = 1
	m.OnWrite(l, "new")
	if err := m.Cutover(l, proof); err != ErrNotReady {
		t.Fatal("activated with work left")
	}
	fresh := l.finish(t, m)
	if err := m.Cutover(l, proof); err != ErrNotReady {
		t.Fatal("stale verification accepted")
	}
	if err := m.Cutover(l, fresh); err != nil || l.state.Active.ID != next {
		t.Fatalf("activation failed %v", err)
	}
	if l.vectors[old]["head"].Origin != Caller || l.vectors[next]["head"].Origin != Caller {
		t.Fatal("caller changed during cutover")
	}
}

func TestLegacyVectorsStayUnattributed(t *testing.T) {
	m, l := transition(t, 0)
	l.searchable["legacy"] = 1
	values := []float32{1, 2}
	if err := m.ImportLegacy(l, "legacy", 1, values); err != nil {
		t.Fatal(err)
	}
	if err := m.Enumerate(l); err != nil {
		t.Fatal(err)
	}
	if l.Remaining(l.state.Desired.ID) != 1 {
		t.Fatal("matching width skipped backfill")
	}
	values[0] = 3
	if ok, err := m.Complete(l, l.work[l.state.Desired.ID]["legacy"], values); !ok || err != nil {
		t.Fatalf("completion failed: %v", err)
	}
	values[0] = 4
	legacy := l.vectors[SpaceID{}]["legacy"]
	fresh := l.vectors[l.state.Desired.ID]["legacy"]
	if legacy.Origin != LegacyUnattributed || !slices.Equal(legacy.Values, []float32{1, 2}) || fresh.Origin != Generated || !slices.Equal(fresh.Values, []float32{3, 2}) {
		t.Fatalf("legacy %+v, fresh %+v", legacy, fresh)
	}
}

func TestRoutingRollbackAndGrace(t *testing.T) {
	m, l := transition(t, 0)
	old, next := l.state.Active.ID, l.state.Desired.ID
	if r := l.state.Route(old, true); r.Space.ID != old || r.SemanticDegradedReason != "" {
		t.Fatal(r)
	}
	for _, r := range []Route{l.state.Route(old, false), l.state.Route(next, true)} {
		if r.Space.ID != (SpaceID{}) || r.SemanticDegradedReason != "space_reembedding" {
			t.Fatal(r)
		}
	}
	if err := m.Enumerate(l); err != nil {
		t.Fatal(err)
	}
	l.ready[next] = true
	if err := m.Cutover(l, l.finish(t, m)); err != nil {
		t.Fatal(err)
	}
	for _, r := range []Route{l.state.Route(next, false), l.state.Route(old, true)} {
		if r != (Route{SemanticDegradedReason: "space_client_unavailable"}) {
			t.Errorf("steady route: %+v", r)
		}
	}
	if r := (State{}).Route(SpaceID{}, true); r != (Route{SemanticDegradedReason: "space_unconfigured"}) {
		t.Errorf("unconfigured route: %+v", r)
	}
	l.searchable["during-grace"] = 1
	m.OnWrite(l, "during-grace")
	if l.Remaining(old) != 0 {
		t.Fatal("previous space was not frozen")
	}
	l.now = l.now.Add(24*time.Hour - time.Nanosecond)
	if m.Reclaim(l, old) {
		t.Fatal("reclaimed before deadline")
	}
	if err := m.Rollback(l); err != nil || l.state.Active.ID != old {
		t.Fatalf("rollback %v", err)
	}
	if err := m.Enumerate(l); err != nil || l.Remaining(old) != 1 {
		t.Fatal("missed write during rollback")
	}
	l.now = l.now.Add(24 * time.Hour)
	if err := m.Rollback(l); err != ErrNoRollback {
		t.Fatal("rollback at expiry")
	}
	if m.Reclaim(l, old) || !m.Reclaim(l, next) || m.Reclaim(l, next) || l.vectors[old] == nil || l.vectors[next] != nil {
		t.Fatal("unsafe reclamation")
	}
}

func TestConfiguredGrace(t *testing.T) {
	m, l := transition(t, time.Minute)
	old := l.state.Active.ID
	l.ready[l.state.Desired.ID] = true
	if err := m.Enumerate(l); err != nil {
		t.Fatal(err)
	}
	if err := m.Cutover(l, l.finish(t, m)); err != nil {
		t.Fatal(err)
	}
	l.now = l.now.Add(time.Minute)
	if !m.Reclaim(l, old) || l.state.Previous.ID != (SpaceID{}) {
		t.Fatal("configured grace ignored")
	}
}

func TestOutdatedCallerVectorRequiresCallerRefresh(t *testing.T) {
	m, l := transition(t, 0)
	next := l.state.Desired.ID
	l.searchable["edited"] = 2
	l.PutVector(next, "edited", Vector{Caller, 1, []float32{6, 8}})
	if err := m.Enumerate(l); err != nil {
		t.Fatal(err)
	}
	job := l.work[next]["edited"]
	if !job.AwaitCaller {
		t.Fatal("caller vector scheduled for automatic overwrite")
	}
	if ok, err := m.Complete(l, job, []float32{1, 2}); ok || err != nil {
		t.Fatal("stale caller vector replaced")
	}
	if _, err := Verify(l); err != ErrNotReady {
		t.Fatal("stale caller vector verified")
	}
	l.PutVector(next, "edited", Vector{Caller, 2, []float32{8, 6}})
	m.OnWrite(l, "edited")
	if l.Remaining(next) != 0 {
		t.Fatal("caller refresh did not satisfy obligation")
	}
}

func TestRollbackRebuildsOnlyLiveObligations(t *testing.T) {
	m, l := steady(t, 0)
	old := l.state.Active.ID
	for _, id := range []string{"deleted", "live"} {
		l.searchable[id] = 1
		m.OnWrite(l, id)
	}
	if l.Remaining(old) != 2 {
		t.Fatal("missing pending work before transition")
	}
	if err := m.Begin(l, spec()); err != nil {
		t.Fatal(err)
	}
	if err := m.Enumerate(l); err != nil {
		t.Fatal(err)
	}
	l.ready[l.state.Desired.ID] = true
	if err := m.Cutover(l, l.finish(t, m)); err != nil {
		t.Fatal(err)
	}
	delete(l.searchable, "deleted")
	m.OnWrite(l, "deleted")
	if err := m.Rollback(l); err != nil {
		t.Fatal(err)
	}
	if err := m.Enumerate(l); err != nil {
		t.Fatal(err)
	}
	if l.Remaining(old) != 1 || l.work[old]["live"].Epoch != l.state.Epoch {
		t.Fatalf("unexpected rollback work: %+v", l.work[old])
	}
	if ok, err := m.Complete(l, l.work[old]["live"], []float32{3, 4}); !ok || err != nil || l.Remaining(old) != 0 {
		t.Fatalf("rollback did not drain: %v, %+v", err, l.work[old])
	}
}

func TestCompleteClearsOnlyLocalDeadWork(t *testing.T) {
	m, l := transition(t, 0)
	next := l.state.Desired.ID
	l.searchable["deleted"] = 1
	m.OnWrite(l, "deleted")
	job := l.work[next]["deleted"]
	delete(l.searchable, job.ID)
	foreign := job
	foreign.Vault = "other"
	if ok, err := m.Complete(l, foreign, nil); ok || err != nil || l.Remaining(next) != 1 {
		t.Fatal("foreign completion consumed local work")
	}
	if ok, err := m.Complete(l, job, nil); ok || err != nil || l.Remaining(next) != 0 {
		t.Fatal("dead obligation retained")
	}
}

func TestAbortRestoresActiveAndPreservesRollback(t *testing.T) {
	m, l := transition(t, 0)
	l.searchable["kept"] = 1
	previous, active := l.state.Active, l.state.Desired
	l.PutVector(previous.ID, "kept", Vector{Caller, 1, []float32{1, 2}})
	if err := m.Enumerate(l); err != nil {
		t.Fatal(err)
	}
	l.ready[active.ID] = true
	if err := m.Cutover(l, l.finish(t, m)); err != nil {
		t.Fatal(err)
	}
	l.searchable["deleted"] = 1
	m.OnWrite(l, "deleted")
	b := spec()
	b.Revision = "blocked"
	if err := m.Begin(l, b); err != nil {
		t.Fatal(err)
	}
	blocked := l.state.Desired.ID
	delete(l.searchable, "deleted")
	m.OnWrite(l, "deleted")
	l.searchable["edited"] = 2
	l.PutVector(blocked, "edited", Vector{Caller, 1, []float32{3, 4}})
	if err := m.Enumerate(l); err != nil || !l.work[blocked]["edited"].AwaitCaller {
		t.Fatalf("expected caller refresh: %v", err)
	}
	stale := l.work[blocked]["kept"]
	c := spec()
	c.Revision = "replacement"
	if err := m.Begin(l, c); err != ErrTransition {
		t.Fatal("retargeted without explicit abort")
	}
	if err := m.Abort(l); err != nil {
		t.Fatal(err)
	}
	if l.state.Active != active || l.state.Desired != active || l.state.Previous != previous || l.state.Cursor != "" || l.state.Epoch <= stale.Epoch {
		t.Fatalf("unexpected state after abort: %+v", l.state)
	}
	if l.Remaining(blocked) != 0 || l.vectors[blocked] != nil || l.vectors[active.ID]["kept"].Origin != Generated || l.vectors[previous.ID]["kept"].Origin != Caller {
		t.Fatal("abort failed to isolate abandoned space")
	}
	if _, frozen := l.FrozenUntil(previous.ID); !frozen {
		t.Fatal("lost rollback grace")
	}
	if err := m.Enumerate(l); err != nil || l.Remaining(active.ID) != 1 || l.work[active.ID]["edited"].InputRev != 2 {
		t.Fatalf("missed writes during transition: %v, %+v", err, l.work[active.ID])
	}
	if err := m.Abort(l); err != ErrTransition {
		t.Fatal("aborted steady state")
	}
	if err := m.Begin(l, c); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.Complete(l, stale, []float32{1, 2}); ok || err != nil {
		t.Fatal("accepted abandoned completion")
	}
}

func TestAbortInitialSpaceFencesRepeatedAttempt(t *testing.T) {
	m, l := steady(t, 0)
	l.state = State{}
	l.searchable["head"] = 1
	if err := m.Begin(l, spec()); err != nil {
		t.Fatal(err)
	}
	m.OnWrite(l, "head")
	job := l.work[l.state.Desired.ID]["head"]
	if err := m.Abort(l); err != nil || l.state.Active != (Space{}) || l.state.Desired != (Space{}) || l.Remaining(job.SpaceID) != 0 {
		t.Fatalf("initial abort: %v, %+v", err, l.state)
	}
	next := spec()
	next.Revision = "replacement"
	if err := m.Begin(l, next); err != nil {
		t.Fatal(err)
	}
	if err := m.Abort(l); err != nil {
		t.Fatal(err)
	}
	if err := m.Begin(l, spec()); err != nil {
		t.Fatal(err)
	}
	m.OnWrite(l, "head")
	if ok, err := m.Complete(l, job, []float32{3, 4}); ok || err != nil || l.Remaining(job.SpaceID) != 1 {
		t.Fatal("stale epoch consumed replacement work")
	}
}
