package spaces

import (
	"errors"
	"slices"
	"time"
)

type Origin uint8

const (
	LegacyUnattributed Origin = iota
	Caller
	Generated
)

type Vector struct {
	Origin   Origin
	InputRev uint64
	Values   []float32
}

type SpaceObligation struct {
	Vault       string
	SpaceID     SpaceID
	ID          string
	InputRev    uint64
	Epoch       uint64
	AwaitCaller bool
}

type Space struct {
	ID  SpaceID
	Dim int
}

type State struct {
	Active     Space
	Desired    Space
	Previous   Space
	Epoch      uint64
	Cursor     string
	Enumerated bool
}

type View interface {
	Vault() string
	State() State
	SearchRevision() uint64
	SearchableAfter(cursor string, limit int) ([]string, error)
	SearchableRevision(id string) (uint64, bool)
	Vector(SpaceID, string) (Vector, bool)
}

type Batch interface {
	View
	SetState(State)
	PutSpec(SpaceID, SpaceSpec)
	PutVector(SpaceID, string, Vector)
	PutObligation(SpaceObligation)
	ClearObligation(SpaceID, string)
	ClearObligations(SpaceID)
	Remaining(SpaceID) uint64
	IndexReady(SpaceID) bool
	Freeze(SpaceID, time.Time)
	FrozenUntil(SpaceID) (time.Time, bool)
	Thaw(SpaceID)
	DeleteSpaceRange(SpaceID)
}

type Clock interface{ Now() time.Time }

type TransitionManager struct {
	clock Clock
	grace time.Duration
}

func NewTransitionManager(clock Clock, grace time.Duration) (*TransitionManager, error) {
	if clock == nil || grace < 0 {
		return nil, errors.New("space transitions require a clock and nonnegative grace")
	}
	if grace == 0 {
		grace = 24 * time.Hour
	}
	return &TransitionManager{clock, grace}, nil
}

var (
	ErrNotReady   = errors.New("space verification or index incomplete")
	ErrFrozen     = errors.New("space retained for rollback")
	ErrNoRollback = errors.New("no previous space within rollback window")
	ErrTransition = errors.New("operation conflicts with current space transition state")
)

func (m *TransitionManager) Begin(tx Batch, spec SpaceSpec) error {
	id, err := spec.ID()
	if err != nil {
		return err
	}
	s := tx.State()
	if s.Desired.ID == id {
		return nil
	}
	if s.Active != s.Desired {
		return ErrTransition
	}
	if _, frozen := tx.FrozenUntil(id); frozen {
		return ErrFrozen
	}
	tx.PutSpec(id, spec)
	s.Desired = Space{id, spec.Dim}
	s.Epoch++
	s.Cursor = ""
	s.Enumerated = false
	tx.SetState(s)
	return nil
}

func (m *TransitionManager) Abort(tx Batch) error {
	s := tx.State()
	if s.Active == s.Desired {
		return ErrTransition
	}
	abandoned := s.Desired.ID
	if abandoned != (SpaceID{}) && abandoned != s.Active.ID && abandoned != s.Previous.ID {
		tx.DeleteSpaceRange(abandoned)
	}
	s.Desired = s.Active
	s.Epoch++
	s.Cursor = ""
	s.Enumerated = false
	if s.Active.ID != (SpaceID{}) {
		tx.ClearObligations(s.Active.ID)
	}
	tx.SetState(s)
	return nil
}

func (vector Vector) current(space Space, rev uint64) bool {
	return (vector.Origin == Caller || vector.Origin == Generated) && vector.InputRev == rev && ValidateVector(space.Dim, vector.Values) == nil
}

func (m *TransitionManager) ImportLegacy(tx Batch, id string, rev uint64, values []float32) error {
	if err := ValidateVector(len(values), values); err != nil {
		return err
	}
	if _, exists := tx.Vector(SpaceID{}, id); !exists {
		tx.PutVector(SpaceID{}, id, Vector{LegacyUnattributed, rev, slices.Clone(values)})
	}
	m.OnWrite(tx, id)
	return nil
}

func (m *TransitionManager) OnWrite(tx Batch, id string) {
	s := tx.State()
	if s.Desired.ID == (SpaceID{}) {
		return
	}
	rev, ok := tx.SearchableRevision(id)
	vector, exists := tx.Vector(s.Desired.ID, id)
	if !ok || (exists && vector.current(s.Desired, rev)) {
		tx.ClearObligation(s.Desired.ID, id)
		return
	}
	tx.PutObligation(SpaceObligation{
		Vault: tx.Vault(), SpaceID: s.Desired.ID, ID: id, InputRev: rev, Epoch: s.Epoch,
		AwaitCaller: exists && vector.Origin == Caller,
	})
}

const pageSize = 256

func (m *TransitionManager) Enumerate(tx Batch) error {
	s := tx.State()
	if s.Enumerated || s.Desired.ID == (SpaceID{}) {
		return nil
	}
	ids, err := tx.SearchableAfter(s.Cursor, pageSize)
	if err != nil {
		return err
	}
	for _, id := range ids {
		m.OnWrite(tx, id)
		s.Cursor = id
	}
	s.Enumerated = len(ids) < pageSize
	tx.SetState(s)
	return nil
}

func (m *TransitionManager) Complete(tx Batch, job SpaceObligation, values []float32) (bool, error) {
	s := tx.State()
	if job.Vault != tx.Vault() || job.SpaceID != s.Desired.ID {
		return false, nil
	}
	rev, live := tx.SearchableRevision(job.ID)
	if !live {
		tx.ClearObligation(job.SpaceID, job.ID)
		return false, nil
	}
	if job.AwaitCaller || rev != job.InputRev || job.Epoch != s.Epoch {
		return false, nil
	}
	if v, ok := tx.Vector(job.SpaceID, job.ID); ok && (v.Origin == Caller || v.current(s.Desired, rev)) {
		m.OnWrite(tx, job.ID)
		return false, nil
	}
	if err := ValidateVector(s.Desired.Dim, values); err != nil {
		return false, err
	}
	tx.PutVector(job.SpaceID, job.ID, Vector{Generated, rev, slices.Clone(values)})
	tx.ClearObligation(job.SpaceID, job.ID)
	return true, nil
}

type Verification struct {
	vault    string
	target   Space
	epoch    uint64
	revision uint64
}

func Verify(v View) (Verification, error) {
	s := v.State()
	if !s.Enumerated || s.Active == s.Desired {
		return Verification{}, ErrNotReady
	}
	revision := v.SearchRevision()
	cursor := ""
	for {
		ids, err := v.SearchableAfter(cursor, pageSize)
		if err != nil {
			return Verification{}, err
		}
		for _, id := range ids {
			rev, live := v.SearchableRevision(id)
			vector, ok := v.Vector(s.Desired.ID, id)
			if !live || !ok || !vector.current(s.Desired, rev) {
				return Verification{}, ErrNotReady
			}
			cursor = id
		}
		if len(ids) < pageSize {
			break
		}
	}
	return Verification{v.Vault(), s.Desired, s.Epoch, revision}, nil
}

func (m *TransitionManager) Cutover(tx Batch, proof Verification) error {
	s := tx.State()
	expected := Verification{tx.Vault(), s.Desired, s.Epoch, tx.SearchRevision()}
	if !s.Enumerated || s.Active == s.Desired || proof != expected ||
		tx.Remaining(s.Desired.ID) != 0 || !tx.IndexReady(s.Desired.ID) {
		return ErrNotReady
	}
	m.activate(tx, s, s.Desired)
	return nil
}

func (m *TransitionManager) activate(tx Batch, s State, next Space) {
	if s.Active.ID != (SpaceID{}) {
		tx.Freeze(s.Active.ID, m.clock.Now().Add(m.grace))
	}
	s.Previous = s.Active
	s.Active = next
	s.Desired = next
	s.Cursor = ""
	s.Epoch++
	tx.SetState(s)
}

func (m *TransitionManager) Rollback(tx Batch) error {
	s := tx.State()
	if s.Active != s.Desired {
		return ErrTransition
	}
	until, ok := tx.FrozenUntil(s.Previous.ID)
	if !ok || !m.clock.Now().Before(until) {
		return ErrNoRollback
	}
	if !tx.IndexReady(s.Previous.ID) {
		return ErrNotReady
	}
	tx.Thaw(s.Previous.ID)
	tx.ClearObligations(s.Previous.ID)
	s.Enumerated = false
	m.activate(tx, s, s.Previous)
	return nil
}

func (m *TransitionManager) Reclaim(tx Batch, id SpaceID) bool {
	s := tx.State()
	until, ok := tx.FrozenUntil(id)
	if !ok || id == s.Active.ID || id == s.Desired.ID || m.clock.Now().Before(until) {
		return false
	}
	if id == s.Previous.ID {
		s.Previous = Space{}
		tx.SetState(s)
	}
	tx.DeleteSpaceRange(id)
	return true
}

type Route struct {
	Space                  Space
	SemanticDegradedReason string
}

func (s State) Route(queryClient SpaceID, permitted bool) Route {
	if permitted && queryClient == s.Active.ID && queryClient != (SpaceID{}) {
		return Route{Space: s.Active}
	}
	if s.Active != s.Desired {
		return Route{SemanticDegradedReason: "space_reembedding"}
	}
	if s.Active.ID == (SpaceID{}) {
		return Route{SemanticDegradedReason: "space_unconfigured"}
	}
	return Route{SemanticDegradedReason: "space_client_unavailable"}
}
