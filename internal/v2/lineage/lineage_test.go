package lineage_test

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"sort"
	"strings"
	"testing"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
)

type memLineageStore struct {
	headers     map[[16]byte]*codec.HeaderV2
	hardDeleted map[[16]byte]bool
	members     map[[16]byte]codec.LineageMember
	heads       map[[16]byte]codec.LineageHead
	conflicts   map[[16]byte]codec.LineageConflict
	decls       map[lineage.DeclKey]codec.SupersedeDecl
	paths       map[lineage.PathKey]codec.LineagePath
	leases      map[[16]byte]codec.AdvisoryLease
	leaseErr    error
}

func newMemLineageStore() *memLineageStore {
	return &memLineageStore{
		headers:     make(map[[16]byte]*codec.HeaderV2),
		hardDeleted: make(map[[16]byte]bool),
		members:     make(map[[16]byte]codec.LineageMember),
		heads:       make(map[[16]byte]codec.LineageHead),
		conflicts:   make(map[[16]byte]codec.LineageConflict),
		decls:       make(map[lineage.DeclKey]codec.SupersedeDecl),
		paths:       make(map[lineage.PathKey]codec.LineagePath),
		leases:      make(map[[16]byte]codec.AdvisoryLease),
	}
}

func makeID(n uint64) [16]byte {
	var id [16]byte
	binary.BigEndian.PutUint64(id[8:], n)
	return id
}

func newHeader(id [16]byte, createdNs int64) *codec.HeaderV2 {
	h := &codec.HeaderV2{
		ID:         id,
		RecordRev:  1,
		BodyRev:    1,
		InputRev:   1,
		State:      codec.StateActive,
		Trust:      codec.TrustInferred,
		Confidence: 1.0,
	}
	h.SetCreatedAt(createdNs)
	return h
}

func (m *memLineageStore) addHeader(id [16]byte, createdNs int64) *codec.HeaderV2 {
	h := newHeader(id, createdNs)
	m.headers[id] = h
	return h
}

func (m *memLineageStore) applyPlan(plan lineage.Plan) {
	for _, dk := range plan.DeleteDecls {
		delete(m.decls, dk)
	}
	for _, pk := range plan.DeletePaths {
		delete(m.paths, pk)
	}
	for _, mid := range plan.DeleteMembers {
		delete(m.members, mid)
	}
	for _, lid := range plan.DeleteHeads {
		delete(m.heads, lid)
	}
	if plan.DeleteConflict != nil {
		delete(m.conflicts, *plan.DeleteConflict)
	}
	for _, patch := range plan.HeaderPatches {
		h := m.headers[patch.ID]
		if h == nil {
			continue
		}
		cp := h.Clone()
		if patch.SetLineageID {
			cp.LineageID = patch.LineageID
		}
		if patch.StampValidUntil && !cp.HasValidUntil() {
			cp.SetValidUntil(patch.ValidUntilNs)
		}
		if patch.SoftDelete {
			cp.State = codec.StateSoftDeleted
			cp.SetDeletedAt(patch.DeletedAtNs)
		}
		m.headers[patch.ID] = cp
	}
	for _, d := range plan.PutDecls {
		m.decls[lineage.DeclKey{PredID: d.PredID, SuccID: d.SuccID}] = d
	}
	for _, mw := range plan.PutMembers {
		m.members[mw.MemberID] = mw.Member
	}
	for _, pr := range plan.PutPaths {
		m.paths[lineage.PathKey{LineageID: pr.LineageID, Order: pr.Order, MemberID: pr.MemberID}] = pr.Path
	}
	for _, h := range plan.PutHeads {
		m.heads[h.LineageID] = h
	}
}

func (m *memLineageStore) GetLease(id [16]byte) (codec.AdvisoryLease, bool, error) {
	if m.leaseErr != nil {
		return codec.AdvisoryLease{}, false, m.leaseErr
	}
	l, ok := m.leases[id]
	return l, ok, nil
}

func (m *memLineageStore) GetHeader(id [16]byte) (*codec.HeaderV2, bool, error) {
	h, ok := m.headers[id]
	return h, ok, nil
}

func (m *memLineageStore) IsHardDeleted(id [16]byte) (bool, error) {
	return m.hardDeleted[id], nil
}

func (m *memLineageStore) GetLineageMember(id [16]byte) (*codec.LineageMember, bool, error) {
	v, ok := m.members[id]
	if !ok {
		return nil, false, nil
	}
	return &v, true, nil
}

func (m *memLineageStore) GetLineageHead(lid [16]byte) (*codec.LineageHead, bool, error) {
	v, ok := m.heads[lid]
	if !ok {
		return nil, false, nil
	}
	return &v, true, nil
}

func (m *memLineageStore) GetLineageConflict(lid [16]byte) (*codec.LineageConflict, bool, error) {
	v, ok := m.conflicts[lid]
	if !ok {
		return nil, false, nil
	}
	return &v, true, nil
}

func (m *memLineageStore) GetSupersedeDecl(pred, succ [16]byte) (*codec.SupersedeDecl, bool, error) {
	v, ok := m.decls[lineage.DeclKey{PredID: pred, SuccID: succ}]
	if !ok {
		return nil, false, nil
	}
	return &v, true, nil
}

func (m *memLineageStore) ListSupersedeDeclsByPred(pred [16]byte) ([]codec.SupersedeDecl, error) {
	var out []codec.SupersedeDecl
	for k, v := range m.decls {
		if k.PredID == pred {
			out = append(out, v)
		}
	}
	return out, nil
}

func (m *memLineageStore) ListSupersedeDeclsByLineage(lid [16]byte) ([]codec.SupersedeDecl, error) {
	var out []codec.SupersedeDecl
	for _, v := range m.decls {
		if v.LineageID == lid {
			out = append(out, v)
		}
	}
	return out, nil
}

func (m *memLineageStore) GetLineagePathEntry(lid [16]byte, order uint64, mid [16]byte) (*codec.LineagePath, bool, error) {
	p, ok := m.paths[lineage.PathKey{LineageID: lid, Order: order, MemberID: mid}]
	if !ok {
		return nil, false, nil
	}
	return &p, true, nil
}

func (m *memLineageStore) ScanLineagePath(lid [16]byte) ([]lineage.PathRecord, error) {
	var out []lineage.PathRecord
	for k, v := range m.paths {
		if k.LineageID == lid {
			out = append(out, lineage.PathRecord{
				LineageID: k.LineageID,
				Order:     k.Order,
				MemberID:  k.MemberID,
				Path:      v,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Order < out[j].Order
	})
	return out, nil
}

func TestDeepChainO1ResolutionStaleRejectAndHiddenHead548(t *testing.T) {
	st := newMemLineageStore()
	const depth = 1050
	lid := makeID(999999)

	st.addHeader(makeID(1), 1000)
	for i := uint64(2); i <= depth; i++ {
		ts := int64(i * 1000)
		succ := newHeader(makeID(i), ts)
		gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: ts}, st)
		plan, err := lineage.Declare(st, gate, lineage.DeclareRequest{
			Kind:            codec.SupersedeKindEvolve,
			SuccessorID:     succ.ID,
			SuccessorHeader: succ,
			PredecessorIDs:  [][16]byte{makeID(i - 1)},
			DeclaredAtNs:    ts,
			NewLineageID:    lid,
		})
		if err != nil {
			t.Fatalf("Declare at depth %d failed: %v", i, err)
		}
		succ.LineageID = plan.LineageID
		st.headers[succ.ID] = succ
		st.applyPlan(plan)
	}

	now := int64((depth + 10) * 1000)
	defaultGate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: now}, st)
	res, err := lineage.Resolve(st, defaultGate, makeID(1))
	if err != nil {
		t.Fatalf("Resolve(v1): %v", err)
	}
	if res.Status != lineage.ResolveSubstituted || res.ResolvedID != makeID(depth) {
		t.Fatalf("expected ResolveSubstituted to %x, got status=%d id=%x", makeID(depth), res.Status, res.ResolvedID)
	}
	if res.SubstitutedFor != makeID(1) {
		t.Fatalf("expected SubstitutedFor=%x, got %x", makeID(1), res.SubstitutedFor)
	}
	if res.LineageReads > 2 {
		t.Fatalf("expected O(1) current resolution (<=2 lineage reads), got %d", res.LineageReads)
	}

	newCand := newHeader(makeID(depth+1), now)
	_, err = lineage.Declare(st, defaultGate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     newCand.ID,
		SuccessorHeader: newCand,
		PredecessorIDs:  [][16]byte{makeID(1)},
		DeclaredAtNs:    now,
		NewLineageID:    lid,
	})
	var supErr *lineage.SupersededError
	if !errors.As(err, &supErr) || !errors.Is(err, lineage.ErrEvolveTargetSuperseded) {
		t.Fatalf("expected SupersededError, got %v", err)
	}
	if !supErr.HeadNamed || supErr.HeadID != makeID(depth) {
		t.Fatalf("expected visible head %x named, got named=%v id=%x", makeID(depth), supErr.HeadNamed, supErr.HeadID)
	}

	st.leases[makeID(depth)] = codec.AdvisoryLease{
		Owner:       "other-worker",
		HeartbeatNs: now - 100,
		TTLNs:       math.MaxInt64,
	}
	callerGate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: now, CallerOwner: "me"}, st)
	_, err = lineage.Declare(st, callerGate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     newCand.ID,
		SuccessorHeader: newCand,
		PredecessorIDs:  [][16]byte{makeID(500)},
		DeclaredAtNs:    now,
		NewLineageID:    lid,
	})
	if !errors.As(err, &supErr) {
		t.Fatalf("expected SupersededError for leased head, got %v", err)
	}
	headID := makeID(depth)
	headHex := hex.EncodeToString(headID[:])
	if supErr.HeadNamed || supErr.HeadID != ([16]byte{}) || strings.Contains(supErr.Error(), headHex) {
		t.Fatalf("#548 violation: hidden head leaked in error: %+v (%s)", supErr, supErr.Error())
	}

	hiddenRes, err := lineage.Resolve(st, callerGate, makeID(1))
	if err != nil {
		t.Fatalf("Resolve with leased head: %v", err)
	}
	if hiddenRes.Status != lineage.ResolveAbstained {
		t.Fatalf("expected whole abstention when only head is valid and leased (COG-22), got status=%d id=%x", hiddenRes.Status, hiddenRes.ResolvedID)
	}

	asOf := int64(500*1000 + 500)
	asOfGate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: now, AsOfNs: &asOf, CallerOwner: "me"}, st)
	asOfRes, err := lineage.Resolve(st, asOfGate, makeID(1))
	if err != nil {
		t.Fatalf("Resolve as_of: %v", err)
	}
	if asOfRes.Status != lineage.ResolveSubstituted || asOfRes.ResolvedID != makeID(500) {
		t.Fatalf("as_of expected version 500, got status=%d id=%x", asOfRes.Status, asOfRes.ResolvedID)
	}

	st.leaseErr = errors.New("disk read fault")
	if callerGate.Nameable(st.headers[makeID(10)]) {
		t.Fatalf("VisibilityGate must fail closed on lease lookup error")
	}
	if callerGate.NameableAsLineage(st.headers[makeID(10)]) {
		t.Fatalf("NameableAsLineage must fail closed on lease lookup error")
	}
	st.leaseErr = nil
}

func TestSelfRefCycleAndConsolidate(t *testing.T) {
	st := newMemLineageStore()
	h1 := st.addHeader(makeID(1), 100)
	h2 := st.addHeader(makeID(2), 200)
	h3 := st.addHeader(makeID(3), 300)
	gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: 400}, st)

	if _, err := lineage.Declare(st, gate, lineage.DeclareRequest{
		Kind:           codec.SupersedeKindLink,
		SuccessorID:    h1.ID,
		PredecessorIDs: [][16]byte{h1.ID},
		DeclaredAtNs:   400,
		NewLineageID:   makeID(100),
	}); !errors.Is(err, lineage.ErrSelfReference) {
		t.Fatalf("expected ErrSelfReference, got %v", err)
	}

	p1, err := lineage.Declare(st, gate, lineage.DeclareRequest{
		Kind:           codec.SupersedeKindLink,
		SuccessorID:    h2.ID,
		PredecessorIDs: [][16]byte{h1.ID},
		DeclaredAtNs:   250,
		NewLineageID:   makeID(100),
	})
	if err != nil {
		t.Fatalf("Declare link 1->2: %v", err)
	}
	st.applyPlan(p1)

	if _, err := lineage.Declare(st, gate, lineage.DeclareRequest{
		Kind:           codec.SupersedeKindLink,
		SuccessorID:    h1.ID,
		PredecessorIDs: [][16]byte{h2.ID},
		DeclaredAtNs:   350,
		NewLineageID:   makeID(100),
	}); !errors.Is(err, lineage.ErrEvolveTargetSuperseded) && !errors.Is(err, lineage.ErrCycleDetected) {
		t.Fatalf("expected cycle or superseded rejection, got %v", err)
	}

	merged := newHeader(makeID(4), 400)
	pJoin, err := lineage.Declare(st, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindConsolidate,
		SuccessorID:     merged.ID,
		SuccessorHeader: merged,
		PredecessorIDs:  [][16]byte{h2.ID, h3.ID},
		DeclaredAtNs:    400,
		NewLineageID:    makeID(200),
	})
	if err != nil {
		t.Fatalf("Consolidate join: %v", err)
	}
	merged.LineageID = pJoin.LineageID
	st.headers[merged.ID] = merged
	st.applyPlan(pJoin)

	existingSucc := newHeader(h3.ID, 500)
	if _, err := lineage.Declare(st, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     h3.ID,
		SuccessorHeader: existingSucc,
		PredecessorIDs:  [][16]byte{merged.ID},
		DeclaredAtNs:    500,
		NewLineageID:    makeID(201),
	}); !errors.Is(err, lineage.ErrIdentityConflict) {
		t.Fatalf("P1-8: Declare with existing SuccessorID must fail ErrIdentityConflict, got %v", err)
	}
	deletedID := makeID(77)
	st.hardDeleted[deletedID] = true
	if _, err := lineage.Declare(st, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     deletedID,
		SuccessorHeader: newHeader(deletedID, 500),
		PredecessorIDs:  [][16]byte{merged.ID},
		DeclaredAtNs:    500,
		NewLineageID:    makeID(202),
	}); !errors.Is(err, lineage.ErrIdentityConflict) {
		t.Fatalf("P1-8: Declare with hard-deleted SuccessorID must fail ErrIdentityConflict, got %v", err)
	}

	for _, start := range [][16]byte{h1.ID, h2.ID, h3.ID} {
		res, err := lineage.Resolve(st, gate, start)
		if err != nil {
			t.Fatalf("Resolve(%x): %v", start, err)
		}
		if res.Status != lineage.ResolveSubstituted || res.ResolvedID != merged.ID {
			t.Fatalf("expected %x to resolve to merged %x, got status=%d id=%x", start, merged.ID, res.Status, res.ResolvedID)
		}
	}
}

func TestLegacyForkCOG28NonGuessingAndResolveFork(t *testing.T) {
	buildFork := func() (*memLineageStore, [16]byte, [16]byte, [16]byte, [16]byte) {
		st := newMemLineageStore()
		lid := makeID(500)
		a := st.addHeader(makeID(1), 100)
		b := st.addHeader(makeID(2), 200)
		c := st.addHeader(makeID(3), 300)
		a.LineageID, b.LineageID, c.LineageID = lid, lid, lid
		a.SetValidUntil(200)
		a.State = codec.StateSoftDeleted

		st.heads[lid] = codec.LineageHead{
			LineageID:     lid,
			CanonicalHead: a.ID,
			HeadRev:       1,
			State:         codec.LineageStateConflicted,
			MemberCount:   3,
			NextOrder:     3,
		}
		st.conflicts[lid] = codec.LineageConflict{
			LineageID:    lid,
			Kind:         codec.ConflictMultiSuccessorFork,
			ForkPointID:  a.ID,
			BranchIDs:    [][16]byte{b.ID, c.ID},
			DetectedAtNs: 350,
			Rev:          1,
		}
		st.members[a.ID] = codec.LineageMember{LineageID: lid, Order: 0, MemberRev: 1}
		st.members[b.ID] = codec.LineageMember{LineageID: lid, Order: 1, MemberRev: 1}
		st.members[c.ID] = codec.LineageMember{LineageID: lid, Order: 2, MemberRev: 1}
		st.decls[lineage.DeclKey{PredID: a.ID, SuccID: b.ID}] = codec.SupersedeDecl{PredID: a.ID, SuccID: b.ID, LineageID: lid, Kind: codec.SupersedeKindEvolve}
		st.decls[lineage.DeclKey{PredID: a.ID, SuccID: c.ID}] = codec.SupersedeDecl{PredID: a.ID, SuccID: c.ID, LineageID: lid, Kind: codec.SupersedeKindEvolve}
		st.paths[lineage.PathKey{LineageID: lid, Order: 0, MemberID: a.ID}] = codec.LineagePath{HasValidFrom: true, ValidFromNs: 100, HasValidUntil: true, ValidUntilNs: 200, State: codec.StateSoftDeleted}
		st.paths[lineage.PathKey{LineageID: lid, Order: 1, MemberID: b.ID}] = codec.LineagePath{ParentIDs: [][16]byte{a.ID}, HasValidFrom: true, ValidFromNs: 200, State: codec.StateActive}
		st.paths[lineage.PathKey{LineageID: lid, Order: 2, MemberID: c.ID}] = codec.LineagePath{ParentIDs: [][16]byte{a.ID}, HasValidFrom: true, ValidFromNs: 300, State: codec.StateActive}
		return st, lid, a.ID, b.ID, c.ID
	}

	st, lid, aID, bID, cID := buildFork()
	gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: 400}, st)

	resA, err := lineage.Resolve(st, gate, aID)
	if err != nil {
		t.Fatalf("Resolve(A): %v", err)
	}
	if resA.Status != lineage.ResolveAbstained || resA.AbstainedReason != "ambiguous_version" {
		t.Fatalf("COG-28 violation: forked ancestor must abstain ambiguous_version, got status=%d reason=%q", resA.Status, resA.AbstainedReason)
	}
	resB, err := lineage.Resolve(st, gate, bID)
	if err != nil || resB.Status != lineage.ResolveDirect || resB.ResolvedID != bID {
		t.Fatalf("independent branch B must stay retrievable, got %+v (%v)", resB, err)
	}
	resC, err := lineage.Resolve(st, gate, cID)
	if err != nil || resC.Status != lineage.ResolveDirect || resC.ResolvedID != cID {
		t.Fatalf("independent branch C must stay retrievable, got %+v (%v)", resC, err)
	}

	planUnlink, err := lineage.ResolveFork(st, lineage.ResolveForkRequest{
		LineageID:     lid,
		ExpectedRev:   1,
		Action:        lineage.ResolveForkUnlink,
		WithdrawDecls: []lineage.DeclKey{{PredID: aID, SuccID: cID}},
		ResolvedAtNs:  450,
	})
	if err != nil {
		t.Fatalf("ResolveFork unlink: %v", err)
	}
	st.applyPlan(planUnlink)

	resAAfter, err := lineage.Resolve(st, gate, aID)
	if err != nil || resAAfter.Status != lineage.ResolveSubstituted || resAAfter.ResolvedID != bID {
		t.Fatalf("after unlink, A must resolve to B, got %+v (%v)", resAAfter, err)
	}
	if st.headers[cID].LineageID != ([16]byte{}) {
		t.Fatalf("unlinked C should become standalone, got lineage %x", st.headers[cID].LineageID)
	}

	st2, lid2, a2, b2, c2 := buildFork()
	unrelatedX := st2.addHeader(makeID(999), 150)
	if _, err := lineage.ResolveFork(st2, lineage.ResolveForkRequest{
		LineageID:    lid2,
		ExpectedRev:  1,
		Action:       lineage.ResolveForkRetireOther,
		KeepBranchID: b2,
		ResolvedAtNs: 500,
	}); !errors.Is(err, lineage.ErrMissingRetireConsent) {
		t.Fatalf("retire_other without explicit consent must fail ErrMissingRetireConsent, got %v", err)
	}
	if _, err := lineage.ResolveFork(st2, lineage.ResolveForkRequest{
		LineageID:       lid2,
		ExpectedRev:     1,
		Action:          lineage.ResolveForkRetireOther,
		KeepBranchID:    b2,
		RetireBranchIDs: [][16]byte{c2, unrelatedX.ID},
		ResolvedAtNs:    500,
	}); !errors.Is(err, lineage.ErrInvalidRequest) {
		t.Fatalf("P1-10: retire_other with unrelated extra ID must fail ErrInvalidRequest, got %v", err)
	}
	if _, err := lineage.ResolveFork(st2, lineage.ResolveForkRequest{
		LineageID:       lid2,
		ExpectedRev:     1,
		Action:          lineage.ResolveForkRetireOther,
		KeepBranchID:    b2,
		RetireBranchIDs: [][16]byte{c2, a2},
		ResolvedAtNs:    500,
	}); !errors.Is(err, lineage.ErrInvalidRequest) {
		t.Fatalf("P1-10: retire_other naming fork point must fail ErrInvalidRequest, got %v", err)
	}

	planRetire, err := lineage.ResolveFork(st2, lineage.ResolveForkRequest{
		LineageID:       lid2,
		ExpectedRev:     1,
		Action:          lineage.ResolveForkRetireOther,
		KeepBranchID:    b2,
		RetireBranchIDs: [][16]byte{c2},
		ResolvedAtNs:    500,
	})
	if err != nil {
		t.Fatalf("ResolveFork retire_other: %v", err)
	}
	st2.applyPlan(planRetire)

	if st2.headers[c2].State != codec.StateSoftDeleted || !st2.headers[c2].HasValidUntil() {
		t.Fatalf("retired branch C must be soft-deleted with closed ValidUntil")
	}
	gate2 := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: 600}, st2)
	resA2, err := lineage.Resolve(st2, gate2, a2)
	if err != nil || resA2.Status != lineage.ResolveSubstituted || resA2.ResolvedID != b2 {
		t.Fatalf("after retire_other, A must resolve to kept B, got %+v (%v)", resA2, err)
	}
}

func TestFreshLineageIDCheckedCentrallyInDeclareAndResolveFork(t *testing.T) {
	st := newMemLineageStore()
	gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: 1000}, st)

	lid := makeID(700)
	a := st.addHeader(makeID(1), 100)
	b := newHeader(makeID(2), 200)
	p1, err := lineage.Declare(st, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     b.ID,
		SuccessorHeader: b,
		PredecessorIDs:  [][16]byte{a.ID},
		DeclaredAtNs:    200,
		NewLineageID:    lid,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.LineageID = p1.LineageID
	st.headers[b.ID] = b
	st.applyPlan(p1)

	x := st.addHeader(makeID(10), 300)
	y := newHeader(makeID(11), 400)
	if _, err := lineage.Declare(st, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     y.ID,
		SuccessorHeader: y,
		PredecessorIDs:  [][16]byte{x.ID},
		DeclaredAtNs:    400,
		NewLineageID:    lid,
	}); !errors.Is(err, lineage.ErrIdentityConflict) {
		t.Fatalf("P1-8: Declare reusing existing lineage ID must fail ErrIdentityConflict, got %v", err)
	}
	resA, err := lineage.Resolve(st, gate, a.ID)
	if err != nil || resA.Status != lineage.ResolveSubstituted || resA.ResolvedID != b.ID {
		t.Fatalf("existing lineage L corrupted after rejected Declare: %+v (%v)", resA, err)
	}

	forkLID := makeID(800)
	fA := st.addHeader(makeID(20), 100)
	fB := st.addHeader(makeID(21), 200)
	fC := st.addHeader(makeID(22), 300)
	fD := st.addHeader(makeID(23), 400)
	fA.LineageID, fB.LineageID, fC.LineageID, fD.LineageID = forkLID, forkLID, forkLID, forkLID
	st.heads[forkLID] = codec.LineageHead{LineageID: forkLID, CanonicalHead: fA.ID, HeadRev: 1, State: codec.LineageStateConflicted, MemberCount: 4, NextOrder: 4}
	st.conflicts[forkLID] = codec.LineageConflict{LineageID: forkLID, Kind: codec.ConflictMultiSuccessorFork, ForkPointID: fA.ID, BranchIDs: [][16]byte{fB.ID, fC.ID}, Rev: 1}
	st.members[fA.ID] = codec.LineageMember{LineageID: forkLID, Order: 0, MemberRev: 1}
	st.members[fB.ID] = codec.LineageMember{LineageID: forkLID, Order: 1, MemberRev: 1}
	st.members[fC.ID] = codec.LineageMember{LineageID: forkLID, Order: 2, MemberRev: 1}
	st.members[fD.ID] = codec.LineageMember{LineageID: forkLID, Order: 3, MemberRev: 1}
	st.decls[lineage.DeclKey{PredID: fA.ID, SuccID: fB.ID}] = codec.SupersedeDecl{PredID: fA.ID, SuccID: fB.ID, LineageID: forkLID, Kind: codec.SupersedeKindEvolve}
	st.decls[lineage.DeclKey{PredID: fA.ID, SuccID: fC.ID}] = codec.SupersedeDecl{PredID: fA.ID, SuccID: fC.ID, LineageID: forkLID, Kind: codec.SupersedeKindEvolve}
	st.decls[lineage.DeclKey{PredID: fC.ID, SuccID: fD.ID}] = codec.SupersedeDecl{PredID: fC.ID, SuccID: fD.ID, LineageID: forkLID, Kind: codec.SupersedeKindEvolve}
	st.paths[lineage.PathKey{LineageID: forkLID, Order: 0, MemberID: fA.ID}] = codec.LineagePath{HasValidFrom: true, ValidFromNs: 100, State: codec.StateActive}
	st.paths[lineage.PathKey{LineageID: forkLID, Order: 1, MemberID: fB.ID}] = codec.LineagePath{ParentIDs: [][16]byte{fA.ID}, HasValidFrom: true, ValidFromNs: 200, State: codec.StateActive}
	st.paths[lineage.PathKey{LineageID: forkLID, Order: 2, MemberID: fC.ID}] = codec.LineagePath{ParentIDs: [][16]byte{fA.ID}, HasValidFrom: true, ValidFromNs: 300, State: codec.StateActive}
	st.paths[lineage.PathKey{LineageID: forkLID, Order: 3, MemberID: fD.ID}] = codec.LineagePath{ParentIDs: [][16]byte{fC.ID}, HasValidFrom: true, ValidFromNs: 400, State: codec.StateActive}

	if _, err := lineage.ResolveFork(st, lineage.ResolveForkRequest{
		LineageID:     forkLID,
		ExpectedRev:   1,
		Action:        lineage.ResolveForkUnlink,
		WithdrawDecls: []lineage.DeclKey{{PredID: fA.ID, SuccID: fC.ID}},
		NewLineageIDs: [][16]byte{lid},
	}); !errors.Is(err, lineage.ErrIdentityConflict) {
		t.Fatalf("P1-8: ResolveFork reusing existing lineage ID in NewLineageIDs must fail ErrIdentityConflict, got %v", err)
	}
}
