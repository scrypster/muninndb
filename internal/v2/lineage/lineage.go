package lineage

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/scrypster/muninndb/internal/v2/codec"
)

var (
	ErrEvolveTargetSuperseded = errors.New("lineage: target is already superseded")
	ErrSelfReference          = errors.New("lineage: self-supersession is forbidden")
	ErrCycleDetected          = errors.New("lineage: supersession cycle detected")
	ErrLineageConflicted      = errors.New("lineage: lineage is conflicted")
	ErrTargetNotFound         = errors.New("lineage: target memory not found")
	ErrTargetRetired          = errors.New("lineage: target memory is retired")
	ErrRevisionMismatch       = errors.New("lineage: revision or head mismatch")
	ErrInvalidAction          = errors.New("lineage: invalid resolve fork action")
	ErrMissingRetireConsent   = errors.New("lineage: retire_other requires explicit consent for all unchosen branches")
	ErrInvalidRequest         = errors.New("lineage: invalid declaration request")
	ErrIdentityConflict       = errors.New("lineage: successor identity already exists or is hard-deleted")
)

type SupersededError struct {
	TargetID   [16]byte
	HeadID     [16]byte
	HeadNamed  bool
	Conflicted bool
	Reason     string
}

func (e *SupersededError) Error() string {
	if e.Conflicted {
		return fmt.Sprintf("memory %s belongs to a conflicted lineage and cannot be superseded until resolved", formatID(e.TargetID))
	}
	if e.HeadNamed {
		return fmt.Sprintf("memory %s is already superseded; current head is %s", formatID(e.TargetID), formatID(e.HeadID))
	}
	return fmt.Sprintf("memory %s is already superseded", formatID(e.TargetID))
}

func (e *SupersededError) Unwrap() []error {
	if e.Conflicted {
		return []error{ErrEvolveTargetSuperseded, ErrLineageConflicted}
	}
	return []error{ErrEvolveTargetSuperseded}
}

func formatID(id [16]byte) string {
	return hex.EncodeToString(id[:])
}

type LeaseLookup interface {
	GetLease(id [16]byte) (codec.AdvisoryLease, bool, error)
}

type ViewPolicy struct {
	NowNs            int64
	AsOfNs           *int64
	IncludeInvalid   bool
	ExcludeUntrusted bool
	IncludeLeased    bool
	CallerOwner      string
	MetaFilter       func(*codec.HeaderV2) bool
	StructuredFilter func(*codec.HeaderV2) bool
}

type VisibilityGate struct {
	Policy ViewPolicy
	Leases LeaseLookup
}

func NewVisibilityGate(policy ViewPolicy, leases LeaseLookup) *VisibilityGate {
	if policy.AsOfNs != nil {
		asOf := *policy.AsOfNs
		policy.AsOfNs = &asOf
	}
	return &VisibilityGate{Policy: policy, Leases: leases}
}

func (g *VisibilityGate) ViewFuture(h *codec.HeaderV2) bool {
	if g == nil || h == nil || g.Policy.AsOfNs == nil || g.Policy.IncludeInvalid {
		return false
	}
	from, ok := h.EffectiveValidFromNs()
	if !ok {
		return false
	}
	return from > *g.Policy.AsOfNs
}

func (g *VisibilityGate) PassesLifecycle(h *codec.HeaderV2, includeInvalid bool) bool {
	if h == nil {
		return false
	}
	switch h.State {
	case codec.StateArchived:
		return false
	case codec.StateSoftDeleted:
		return (g.Policy.AsOfNs != nil || includeInvalid) && h.CarriesSupersessionSignature()
	default:
		return true
	}
}

func (g *VisibilityGate) Nameable(h *codec.HeaderV2) bool {
	return g.nameable(h, false)
}

func (g *VisibilityGate) NameableAsLineage(h *codec.HeaderV2) bool {
	return g.nameable(h, true)
}

func (g *VisibilityGate) nameable(h *codec.HeaderV2, asLineage bool) bool {
	if g == nil || h == nil || g.ViewFuture(h) {
		return false
	}
	includeInvalid := g.Policy.IncludeInvalid || asLineage
	if !g.PassesLifecycle(h, includeInvalid) {
		return false
	}
	if g.Policy.MetaFilter != nil && !g.Policy.MetaFilter(h) {
		return false
	}
	if g.Policy.ExcludeUntrusted && h.Trust == codec.TrustUntrusted {
		return false
	}
	if g.Policy.StructuredFilter != nil && !g.Policy.StructuredFilter(h) {
		return false
	}
	if !g.Policy.IncludeLeased && g.Leases != nil {
		lease, found, err := g.Leases.GetLease(h.ID)
		if err != nil {
			return false
		}
		if found && lease.Live(g.Policy.NowNs) && lease.Owner != g.Policy.CallerOwner {
			return false
		}
	}
	return true
}

func (g *VisibilityGate) ValidForView(h *codec.HeaderV2) bool {
	if g == nil || h == nil {
		return false
	}
	if g.Policy.IncludeInvalid {
		return true
	}
	if g.Policy.AsOfNs != nil {
		return h.ValidAt(*g.Policy.AsOfNs)
	}
	return !h.IsExpired(g.Policy.NowNs)
}

func (g *VisibilityGate) Admits(h *codec.HeaderV2) bool {
	return g.Nameable(h) && g.ValidForView(h)
}

type PathRecord struct {
	LineageID [16]byte
	Order     uint64
	MemberID  [16]byte
	Path      codec.LineagePath
}

type PathKey struct {
	LineageID [16]byte
	Order     uint64
	MemberID  [16]byte
}

type DeclKey struct {
	PredID [16]byte
	SuccID [16]byte
}

type StoreReader interface {
	LeaseLookup
	GetHeader(id [16]byte) (*codec.HeaderV2, bool, error)
	IsHardDeleted(id [16]byte) (bool, error)
	GetLineageMember(id [16]byte) (*codec.LineageMember, bool, error)
	GetLineageHead(lineageID [16]byte) (*codec.LineageHead, bool, error)
	GetLineageConflict(lineageID [16]byte) (*codec.LineageConflict, bool, error)
	GetSupersedeDecl(predID, succID [16]byte) (*codec.SupersedeDecl, bool, error)
	ListSupersedeDeclsByPred(predID [16]byte) ([]codec.SupersedeDecl, error)
	ListSupersedeDeclsByLineage(lineageID [16]byte) ([]codec.SupersedeDecl, error)
	GetLineagePathEntry(lineageID [16]byte, order uint64, memberID [16]byte) (*codec.LineagePath, bool, error)
	ScanLineagePath(lineageID [16]byte) ([]PathRecord, error)
}

type HeaderPatch struct {
	ID              [16]byte
	SetLineageID    bool
	LineageID       [16]byte
	SoftDelete      bool
	DeletedAtNs     int64
	StampValidUntil bool
	ValidUntilNs    int64
}

type Plan struct {
	NoOp           bool
	LineageID      [16]byte
	PutHeads       []codec.LineageHead
	DeleteHeads    [][16]byte
	PutMembers     []MemberWrite
	DeleteMembers  [][16]byte
	PutDecls       []codec.SupersedeDecl
	DeleteDecls    []DeclKey
	PutPaths       []PathRecord
	DeletePaths    []PathKey
	DeleteConflict *[16]byte
	Cycles         [][16]byte
	HeaderPatches  []HeaderPatch
}

type MemberWrite struct {
	MemberID [16]byte
	Member   codec.LineageMember
}

type DeclareRequest struct {
	Kind            codec.SupersedeKind
	SuccessorID     [16]byte
	SuccessorHeader *codec.HeaderV2
	PredecessorIDs  [][16]byte
	ExpectedHeadID  *[16]byte
	ExpectedRev     *uint64
	DeclaredAtNs    int64
	Reason          string
	NewLineageID    [16]byte
}

func Declare(r StoreReader, gate *VisibilityGate, req DeclareRequest) (Plan, error) {
	var zeroID [16]byte
	if req.SuccessorID == zeroID || len(req.PredecessorIDs) == 0 {
		return Plan{}, ErrInvalidRequest
	}
	if req.Kind != codec.SupersedeKindConsolidate && len(req.PredecessorIDs) != 1 {
		return Plan{}, ErrInvalidRequest
	}
	seenPreds := make(map[[16]byte]struct{}, len(req.PredecessorIDs))
	for _, pred := range req.PredecessorIDs {
		if pred == zeroID {
			return Plan{}, ErrInvalidRequest
		}
		if pred == req.SuccessorID {
			return Plan{}, ErrSelfReference
		}
		if _, dup := seenPreds[pred]; dup {
			return Plan{}, ErrInvalidRequest
		}
		seenPreds[pred] = struct{}{}
	}

	if hardDeleted, err := r.IsHardDeleted(req.SuccessorID); err != nil {
		return Plan{}, err
	} else if hardDeleted {
		return Plan{}, ErrIdentityConflict
	}

	var succHeader *codec.HeaderV2
	if req.SuccessorHeader != nil {
		if _, exists, err := r.GetHeader(req.SuccessorID); err != nil {
			return Plan{}, err
		} else if exists {
			return Plan{}, ErrIdentityConflict
		}
		succHeader = req.SuccessorHeader
	} else {
		h, found, err := r.GetHeader(req.SuccessorID)
		if err != nil {
			return Plan{}, err
		}
		if !found {
			return Plan{}, ErrTargetNotFound
		}
		if h.State.IsRetired() {
			return Plan{}, ErrTargetRetired
		}
		succHeader = h
	}

	succMember, succInLineage, err := r.GetLineageMember(req.SuccessorID)
	if err != nil {
		return Plan{}, err
	}
	var succHead *codec.LineageHead
	if succInLineage {
		sh, found, err := r.GetLineageHead(succMember.LineageID)
		if err != nil {
			return Plan{}, err
		}
		if found {
			succHead = sh
			if sh.State == codec.LineageStateConflicted {
				return Plan{}, &SupersededError{TargetID: req.SuccessorID, Conflicted: true}
			}
			if sh.CanonicalHead != req.SuccessorID {
				return Plan{}, buildStaleError(r, gate, req.SuccessorID, sh)
			}
		}
	}

	predHeaders := make(map[[16]byte]*codec.HeaderV2, len(req.PredecessorIDs))
	predMembers := make(map[[16]byte]*codec.LineageMember, len(req.PredecessorIDs))
	predHeads := make(map[[16]byte]*codec.LineageHead)

	for _, pred := range req.PredecessorIDs {
		if hardDeleted, err := r.IsHardDeleted(pred); err != nil {
			return Plan{}, err
		} else if hardDeleted {
			return Plan{}, ErrTargetNotFound
		}
		if req.Kind == codec.SupersedeKindLink {
			if existing, ok, err := r.GetSupersedeDecl(pred, req.SuccessorID); err != nil {
				return Plan{}, err
			} else if ok && existing != nil {
				return Plan{NoOp: true, LineageID: existing.LineageID}, nil
			}
		}
		ph, found, err := r.GetHeader(pred)
		if err != nil {
			return Plan{}, err
		}
		if !found {
			return Plan{}, ErrTargetNotFound
		}
		predHeaders[pred] = ph

		pm, hasMember, err := r.GetLineageMember(pred)
		if err != nil {
			return Plan{}, err
		}
		if hasMember {
			head, ok, err := r.GetLineageHead(pm.LineageID)
			if err != nil {
				return Plan{}, err
			}
			if !ok {
				return Plan{}, ErrInvalidRequest
			}
			if head.State == codec.LineageStateConflicted {
				return Plan{}, &SupersededError{TargetID: pred, Conflicted: true}
			}
			if req.ExpectedRev != nil && head.HeadRev != *req.ExpectedRev {
				return Plan{}, ErrRevisionMismatch
			}
			if req.ExpectedHeadID != nil && head.CanonicalHead != *req.ExpectedHeadID {
				return Plan{}, ErrRevisionMismatch
			}
			if head.CanonicalHead != pred {
				return Plan{}, buildStaleError(r, gate, pred, head)
			}
			if ph.State.IsRetired() {
				return Plan{}, ErrTargetRetired
			}
			if succInLineage && succMember.LineageID == pm.LineageID {
				return Plan{}, ErrCycleDetected
			}
			predMembers[pred] = pm
			predHeads[pm.LineageID] = head
		} else {
			if ph.State.IsRetired() {
				return Plan{}, ErrTargetRetired
			}
			if req.ExpectedHeadID != nil && *req.ExpectedHeadID != pred {
				return Plan{}, ErrRevisionMismatch
			}
			if req.ExpectedRev != nil && *req.ExpectedRev != 0 {
				return Plan{}, ErrRevisionMismatch
			}
		}
	}

	targetLineageID := zeroID
	var baseHead *codec.LineageHead
	if succHead != nil {
		targetLineageID = succHead.LineageID
		baseHead = succHead
	} else {
		for _, pred := range req.PredecessorIDs {
			if pm, ok := predMembers[pred]; ok {
				targetLineageID = pm.LineageID
				baseHead = predHeads[pm.LineageID]
				break
			}
		}
	}
	if targetLineageID == zeroID {
		if req.NewLineageID == zeroID {
			return Plan{}, ErrInvalidRequest
		}
		if err := ensureFreshLineageID(r, req.NewLineageID); err != nil {
			return Plan{}, err
		}
		targetLineageID = req.NewLineageID
	}

	plan := Plan{LineageID: targetLineageID}
	var nextOrder uint64
	var memberCount uint64
	var headRev uint64
	if baseHead != nil {
		nextOrder = baseHead.NextOrder
		memberCount = baseHead.MemberCount
		headRev = baseHead.HeadRev
	}

	absorbedLineages := make(map[[16]byte]*codec.LineageHead)
	for lid, lh := range predHeads {
		if lid != targetLineageID {
			absorbedLineages[lid] = lh
		}
	}

	predOrder := make(map[[16]byte]uint64, len(req.PredecessorIDs))
	predParents := make(map[[16]byte][][16]byte, len(req.PredecessorIDs))

	if len(absorbedLineages) > 0 {
		lids := make([][16]byte, 0, len(absorbedLineages))
		for lid := range absorbedLineages {
			lids = append(lids, lid)
		}
		sort.Slice(lids, func(i, j int) bool {
			return bytes.Compare(lids[i][:], lids[j][:]) < 0
		})
		for _, lid := range lids {
			paths, err := r.ScanLineagePath(lid)
			if err != nil {
				return Plan{}, err
			}
			for _, rec := range paths {
				plan.DeletePaths = append(plan.DeletePaths, PathKey{
					LineageID: lid,
					Order:     rec.Order,
					MemberID:  rec.MemberID,
				})
				newOrd := nextOrder
				nextOrder++
				memberCount++
				predOrder[rec.MemberID] = newOrd
				predParents[rec.MemberID] = rec.Path.ParentIDs
				plan.PutMembers = append(plan.PutMembers, MemberWrite{
					MemberID: rec.MemberID,
					Member: codec.LineageMember{
						LineageID: targetLineageID,
						Order:     newOrd,
						MemberRev: headRev + 1,
					},
				})
				plan.PutPaths = append(plan.PutPaths, PathRecord{
					LineageID: targetLineageID,
					Order:     newOrd,
					MemberID:  rec.MemberID,
					Path:      rec.Path,
				})
				if _, isPred := predHeaders[rec.MemberID]; !isPred {
					plan.HeaderPatches = append(plan.HeaderPatches, HeaderPatch{
						ID:           rec.MemberID,
						SetLineageID: true,
						LineageID:    targetLineageID,
					})
				}
			}
			decls, err := r.ListSupersedeDeclsByLineage(lid)
			if err != nil {
				return Plan{}, err
			}
			for _, d := range decls {
				d.LineageID = targetLineageID
				plan.PutDecls = append(plan.PutDecls, d)
			}
			plan.DeleteHeads = append(plan.DeleteHeads, lid)
		}
	}

	if baseHead != nil {
		for _, pred := range req.PredecessorIDs {
			pm, ok := predMembers[pred]
			if !ok || pm.LineageID != targetLineageID {
				continue
			}
			predOrder[pred] = pm.Order
			entry, found, err := r.GetLineagePathEntry(targetLineageID, pm.Order, pred)
			if err != nil {
				return Plan{}, err
			}
			if found && entry != nil {
				predParents[pred] = entry.ParentIDs
			}
		}
	}

	for _, pred := range req.PredecessorIDs {
		ph := predHeaders[pred]
		newState := ph.State
		if req.Kind == codec.SupersedeKindEvolve || req.Kind == codec.SupersedeKindConsolidate {
			newState = codec.StateSoftDeleted
		}
		hasValidUntil := ph.HasValidUntil()
		validUntilNs := ph.ValidUntilNs
		stampValidUntil := false
		if !hasValidUntil {
			hasValidUntil = true
			validUntilNs = req.DeclaredAtNs
			stampValidUntil = true
		}

		ord, hasOrd := predOrder[pred]
		if !hasOrd {
			ord = nextOrder
			nextOrder++
			memberCount++
			plan.PutMembers = append(plan.PutMembers, MemberWrite{
				MemberID: pred,
				Member: codec.LineageMember{
					LineageID: targetLineageID,
					Order:     ord,
					MemberRev: headRev + 1,
				},
			})
		}

		fromNs, hasFrom := ph.EffectiveValidFromNs()
		plan.PutPaths = append(plan.PutPaths, PathRecord{
			LineageID: targetLineageID,
			Order:     ord,
			MemberID:  pred,
			Path: codec.LineagePath{
				ParentIDs:     predParents[pred],
				HasValidFrom:  hasFrom,
				ValidFromNs:   fromNs,
				HasValidUntil: hasValidUntil,
				ValidUntilNs:  validUntilNs,
				State:         newState,
			},
		})

		patch := HeaderPatch{
			ID:              pred,
			SetLineageID:    true,
			LineageID:       targetLineageID,
			StampValidUntil: stampValidUntil,
			ValidUntilNs:    validUntilNs,
		}
		if req.Kind == codec.SupersedeKindEvolve || req.Kind == codec.SupersedeKindConsolidate {
			patch.SoftDelete = true
			patch.DeletedAtNs = req.DeclaredAtNs
		}
		plan.HeaderPatches = append(plan.HeaderPatches, patch)

		plan.PutDecls = append(plan.PutDecls, codec.SupersedeDecl{
			PredID:       pred,
			SuccID:       req.SuccessorID,
			LineageID:    targetLineageID,
			Kind:         req.Kind,
			DeclaredAtNs: req.DeclaredAtNs,
			Reason:       req.Reason,
		})
	}

	var succOrder uint64
	var existingSuccParents [][16]byte
	if succInLineage && succMember.LineageID == targetLineageID {
		succOrder = succMember.Order
		entry, found, err := r.GetLineagePathEntry(targetLineageID, succOrder, req.SuccessorID)
		if err != nil {
			return Plan{}, err
		}
		if found && entry != nil {
			existingSuccParents = entry.ParentIDs
		}
		plan.DeletePaths = append(plan.DeletePaths, PathKey{
			LineageID: targetLineageID,
			Order:     succOrder,
			MemberID:  req.SuccessorID,
		})
		succOrder = nextOrder
		nextOrder++
	} else {
		succOrder = nextOrder
		nextOrder++
		memberCount++
	}

	parents := make([][16]byte, 0, len(existingSuccParents)+len(req.PredecessorIDs))
	parents = append(parents, existingSuccParents...)
	parents = append(parents, req.PredecessorIDs...)
	sortIDs(parents)

	plan.PutMembers = append(plan.PutMembers, MemberWrite{
		MemberID: req.SuccessorID,
		Member: codec.LineageMember{
			LineageID: targetLineageID,
			Order:     succOrder,
			MemberRev: headRev + 1,
		},
	})

	succFrom, succHasFrom := succHeader.EffectiveValidFromNs()
	plan.PutPaths = append(plan.PutPaths, PathRecord{
		LineageID: targetLineageID,
		Order:     succOrder,
		MemberID:  req.SuccessorID,
		Path: codec.LineagePath{
			ParentIDs:     parents,
			HasValidFrom:  succHasFrom,
			ValidFromNs:   succFrom,
			HasValidUntil: succHeader.HasValidUntil(),
			ValidUntilNs:  succHeader.ValidUntilNs,
			State:         succHeader.State,
		},
	})

	if req.SuccessorHeader == nil {
		plan.HeaderPatches = append(plan.HeaderPatches, HeaderPatch{
			ID:           req.SuccessorID,
			SetLineageID: true,
			LineageID:    targetLineageID,
		})
	}

	plan.PutHeads = append(plan.PutHeads, codec.LineageHead{
		LineageID:     targetLineageID,
		CanonicalHead: req.SuccessorID,
		HeadRev:       headRev + 1,
		State:         codec.LineageStateClean,
		MemberCount:   memberCount,
		NextOrder:     nextOrder,
	})

	return plan, nil
}

func buildStaleError(r StoreReader, gate *VisibilityGate, target [16]byte, head *codec.LineageHead) error {
	se := &SupersededError{TargetID: target}
	if gate == nil {
		return se
	}
	hh, found, err := r.GetHeader(head.CanonicalHead)
	if err != nil || !found {
		return se
	}
	if gate.Nameable(hh) {
		se.HeadID = head.CanonicalHead
		se.HeadNamed = true
	}
	return se
}

type ResolveStatus uint8

const (
	ResolveStandalone  ResolveStatus = 1
	ResolveDirect      ResolveStatus = 2
	ResolveSubstituted ResolveStatus = 3
	ResolveAbstained   ResolveStatus = 4
)

type Resolution struct {
	Status          ResolveStatus
	ResolvedID      [16]byte
	ResolvedHeader  *codec.HeaderV2
	SubstitutedFor  [16]byte
	AbstainedReason string
	LineageReads    int
}

func Resolve(r StoreReader, gate *VisibilityGate, startID [16]byte) (Resolution, error) {
	startHeader, found, err := r.GetHeader(startID)
	if err != nil {
		return Resolution{}, err
	}
	if !found {
		return Resolution{Status: ResolveAbstained, AbstainedReason: "not_found"}, nil
	}

	var zeroID [16]byte
	if startHeader.LineageID == zeroID {
		if gate.Admits(startHeader) {
			return Resolution{
				Status:         ResolveStandalone,
				ResolvedID:     startID,
				ResolvedHeader: startHeader,
			}, nil
		}
		return Resolution{Status: ResolveAbstained, AbstainedReason: "not_admissible"}, nil
	}

	reads := 1
	head, found, err := r.GetLineageHead(startHeader.LineageID)
	if err != nil {
		return Resolution{}, err
	}
	if !found {
		if gate.Admits(startHeader) {
			return Resolution{
				Status:         ResolveDirect,
				ResolvedID:     startID,
				ResolvedHeader: startHeader,
				LineageReads:   reads,
			}, nil
		}
		return Resolution{Status: ResolveAbstained, AbstainedReason: "not_admissible", LineageReads: reads}, nil
	}

	if head.State == codec.LineageStateConflicted {
		reads++
		conflict, _, err := r.GetLineageConflict(startHeader.LineageID)
		if err != nil {
			return Resolution{}, err
		}
		reads++
		outgoing, err := r.ListSupersedeDeclsByPred(startID)
		if err != nil {
			return Resolution{}, err
		}
		if len(outgoing) == 0 && (conflict == nil || conflict.Kind != codec.ConflictCycle) && gate.Admits(startHeader) {
			return Resolution{
				Status:         ResolveDirect,
				ResolvedID:     startID,
				ResolvedHeader: startHeader,
				LineageReads:   reads,
			}, nil
		}
		return Resolution{
			Status:          ResolveAbstained,
			AbstainedReason: "ambiguous_version",
			LineageReads:    reads,
		}, nil
	}

	if gate.Policy.AsOfNs == nil && !gate.Policy.IncludeInvalid {
		reads++
		headHeader, ok, err := r.GetHeader(head.CanonicalHead)
		if err != nil {
			return Resolution{}, err
		}
		if ok && gate.Admits(headHeader) {
			if head.CanonicalHead == startID {
				return Resolution{
					Status:         ResolveDirect,
					ResolvedID:     startID,
					ResolvedHeader: headHeader,
					LineageReads:   reads,
				}, nil
			}
			res := Resolution{
				Status:         ResolveSubstituted,
				ResolvedID:     head.CanonicalHead,
				ResolvedHeader: headHeader,
				LineageReads:   reads,
			}
			if gate.NameableAsLineage(startHeader) {
				res.SubstitutedFor = startID
			}
			return res, nil
		}
	}

	reads++
	paths, err := r.ScanLineagePath(startHeader.LineageID)
	if err != nil {
		return Resolution{}, err
	}

	reachable := make(map[[16]byte]bool, len(paths))
	var bestHeader *codec.HeaderV2
	var bestID [16]byte
	bestFound := false

	for _, rec := range paths {
		if rec.MemberID == startID {
			reachable[startID] = true
		} else {
			if isRetractedPath(rec.Path) {
				continue
			}
			isReachable := false
			for _, p := range rec.Path.ParentIDs {
				if reachable[p] {
					isReachable = true
					break
				}
			}
			if !isReachable {
				continue
			}
			reachable[rec.MemberID] = true
		}

		if rec.Path.State == codec.StateArchived {
			continue
		}
		if gate.Policy.AsOfNs != nil && !gate.Policy.IncludeInvalid && rec.Path.HasValidFrom && rec.Path.ValidFromNs > *gate.Policy.AsOfNs {
			continue
		}

		var h *codec.HeaderV2
		if rec.MemberID == startID {
			h = startHeader
		} else {
			reads++
			loaded, ok, err := r.GetHeader(rec.MemberID)
			if err != nil {
				return Resolution{}, err
			}
			if !ok {
				continue
			}
			h = loaded
		}
		if gate.Nameable(h) && gate.ValidForView(h) {
			bestHeader = h
			bestID = rec.MemberID
			bestFound = true
		}
	}

	if !bestFound {
		reason := "no_admissible_version"
		if startHeader.CarriesSupersessionSignature() || startHeader.State == codec.StateSoftDeleted {
			reason = "superseded_only"
		}
		return Resolution{
			Status:          ResolveAbstained,
			AbstainedReason: reason,
			LineageReads:    reads,
		}, nil
	}

	if bestID == startID {
		return Resolution{
			Status:         ResolveDirect,
			ResolvedID:     bestID,
			ResolvedHeader: bestHeader,
			LineageReads:   reads,
		}, nil
	}

	res := Resolution{
		Status:         ResolveSubstituted,
		ResolvedID:     bestID,
		ResolvedHeader: bestHeader,
		LineageReads:   reads,
	}
	if gate.NameableAsLineage(startHeader) {
		res.SubstitutedFor = startID
	}
	return res, nil
}

func isRetractedPath(p codec.LineagePath) bool {
	if p.State == codec.StateArchived {
		return true
	}
	return p.State == codec.StateSoftDeleted && !p.HasValidUntil
}

type ResolveForkAction string

const (
	ResolveForkUnlink      ResolveForkAction = "unlink"
	ResolveForkRetireOther ResolveForkAction = "retire_other"
)

type ResolveForkRequest struct {
	LineageID       [16]byte
	ExpectedRev     uint64
	Action          ResolveForkAction
	WithdrawDecls   []DeclKey
	KeepBranchID    [16]byte
	RetireBranchIDs [][16]byte
	ResolvedAtNs    int64
	NewLineageIDs   [][16]byte
}

func ResolveFork(r StoreReader, req ResolveForkRequest) (Plan, error) {
	var zeroID [16]byte
	if req.LineageID == zeroID {
		return Plan{}, ErrInvalidRequest
	}
	head, found, err := r.GetLineageHead(req.LineageID)
	if err != nil {
		return Plan{}, err
	}
	if !found {
		return Plan{}, ErrTargetNotFound
	}
	if head.State != codec.LineageStateConflicted {
		return Plan{}, ErrInvalidRequest
	}
	if head.HeadRev != req.ExpectedRev {
		return Plan{}, ErrRevisionMismatch
	}
	conflict, found, err := r.GetLineageConflict(req.LineageID)
	if err != nil {
		return Plan{}, err
	}
	if !found {
		return Plan{}, ErrInvalidRequest
	}

	allDecls, err := r.ListSupersedeDeclsByLineage(req.LineageID)
	if err != nil {
		return Plan{}, err
	}
	oldPaths, err := r.ScanLineagePath(req.LineageID)
	if err != nil {
		return Plan{}, err
	}

	switch req.Action {
	case ResolveForkUnlink:
		return planResolveForkUnlink(r, head, allDecls, oldPaths, req)
	case ResolveForkRetireOther:
		return planResolveForkRetireOther(r, head, conflict, allDecls, oldPaths, req)
	default:
		return Plan{}, ErrInvalidAction
	}
}

func planResolveForkUnlink(
	r StoreReader,
	head *codec.LineageHead,
	allDecls []codec.SupersedeDecl,
	oldPaths []PathRecord,
	req ResolveForkRequest,
) (Plan, error) {
	if len(req.WithdrawDecls) == 0 {
		return Plan{}, ErrInvalidRequest
	}
	withdrawSet := make(map[DeclKey]bool, len(req.WithdrawDecls))
	for _, d := range req.WithdrawDecls {
		withdrawSet[d] = true
	}

	existingDeclSet := make(map[DeclKey]codec.SupersedeDecl, len(allDecls))
	var remainingDecls []codec.SupersedeDecl
	for _, d := range allDecls {
		dk := DeclKey{PredID: d.PredID, SuccID: d.SuccID}
		existingDeclSet[dk] = d
		if !withdrawSet[dk] {
			remainingDecls = append(remainingDecls, d)
		}
	}
	for dk := range withdrawSet {
		if _, ok := existingDeclSet[dk]; !ok {
			return Plan{}, ErrTargetNotFound
		}
	}

	memberSet := collectMembers(oldPaths, allDecls)
	plan, err := rebuildCleanComponents(r, req.LineageID, head.HeadRev, memberSet, remainingDecls, oldPaths, req.NewLineageIDs)
	if err != nil {
		return Plan{}, err
	}
	for dk := range withdrawSet {
		plan.DeleteDecls = append(plan.DeleteDecls, dk)
	}
	sortDeclKeys(plan.DeleteDecls)
	lid := req.LineageID
	plan.DeleteConflict = &lid
	return plan, nil
}

func planResolveForkRetireOther(
	r StoreReader,
	head *codec.LineageHead,
	conflict *codec.LineageConflict,
	allDecls []codec.SupersedeDecl,
	oldPaths []PathRecord,
	req ResolveForkRequest,
) (Plan, error) {
	var zeroID [16]byte
	if req.KeepBranchID == zeroID || len(req.RetireBranchIDs) == 0 {
		return Plan{}, ErrMissingRetireConsent
	}

	memberSet := collectMembers(oldPaths, allDecls)
	eligibleRivals := make(map[[16]byte]bool, len(conflict.BranchIDs))
	keepKnown := false
	for _, b := range conflict.BranchIDs {
		if !memberSet[b] {
			return Plan{}, ErrInvalidRequest
		}
		if b == req.KeepBranchID {
			keepKnown = true
			continue
		}
		eligibleRivals[b] = true
	}
	if !keepKnown || len(eligibleRivals) == 0 {
		return Plan{}, ErrInvalidRequest
	}

	retireConsent := make(map[[16]byte]bool, len(req.RetireBranchIDs))
	for _, id := range req.RetireBranchIDs {
		if id == zeroID || id == req.KeepBranchID || !eligibleRivals[id] || retireConsent[id] {
			return Plan{}, ErrInvalidRequest
		}
		retireConsent[id] = true
	}
	for b := range eligibleRivals {
		if !retireConsent[b] {
			return Plan{}, ErrMissingRetireConsent
		}
	}

	fwd := make(map[[16]byte][][16]byte)
	rev := make(map[[16]byte][][16]byte)
	for _, d := range allDecls {
		fwd[d.PredID] = append(fwd[d.PredID], d.SuccID)
		rev[d.SuccID] = append(rev[d.SuccID], d.PredID)
	}

	keepProtected := map[[16]byte]bool{req.KeepBranchID: true}
	ancQ := [][16]byte{req.KeepBranchID}
	for len(ancQ) > 0 {
		cur := ancQ[0]
		ancQ = ancQ[1:]
		for _, p := range rev[cur] {
			if !keepProtected[p] {
				keepProtected[p] = true
				ancQ = append(ancQ, p)
			}
		}
	}

	retiredSet := make(map[[16]byte]bool)
	queue := make([][16]byte, 0, len(req.RetireBranchIDs))
	for id := range retireConsent {
		if keepProtected[id] {
			return Plan{}, ErrInvalidRequest
		}
		retiredSet[id] = true
		queue = append(queue, id)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range fwd[cur] {
			if !memberSet[nxt] || keepProtected[nxt] || retiredSet[nxt] {
				continue
			}
			retiredSet[nxt] = true
			queue = append(queue, nxt)
		}
	}

	var remainingDecls []codec.SupersedeDecl
	var deleteDecls []DeclKey
	for _, d := range allDecls {
		if retiredSet[d.SuccID] || retiredSet[d.PredID] {
			deleteDecls = append(deleteDecls, DeclKey{PredID: d.PredID, SuccID: d.SuccID})
		} else {
			remainingDecls = append(remainingDecls, d)
		}
	}

	keptMembers := make(map[[16]byte]bool, len(memberSet))
	for id := range memberSet {
		if !retiredSet[id] {
			keptMembers[id] = true
		}
	}

	plan, err := rebuildCleanComponents(r, req.LineageID, head.HeadRev, keptMembers, remainingDecls, oldPaths, req.NewLineageIDs)
	if err != nil {
		return Plan{}, err
	}
	plan.DeleteDecls = append(plan.DeleteDecls, deleteDecls...)
	sortDeclKeys(plan.DeleteDecls)

	retiredIDs := make([][16]byte, 0, len(retiredSet))
	for id := range retiredSet {
		retiredIDs = append(retiredIDs, id)
	}
	sortIDs(retiredIDs)
	for _, id := range retiredIDs {
		plan.DeleteMembers = append(plan.DeleteMembers, id)
		h, ok, err := r.GetHeader(id)
		if err != nil {
			return Plan{}, err
		}
		stampValidUntil := true
		validUntilNs := req.ResolvedAtNs
		if ok && h.HasValidUntil() {
			stampValidUntil = false
			validUntilNs = h.ValidUntilNs
		}
		plan.HeaderPatches = append(plan.HeaderPatches, HeaderPatch{
			ID:              id,
			SetLineageID:    true,
			LineageID:       zeroID,
			SoftDelete:      true,
			DeletedAtNs:     req.ResolvedAtNs,
			StampValidUntil: stampValidUntil,
			ValidUntilNs:    validUntilNs,
		})
	}

	lid := req.LineageID
	plan.DeleteConflict = &lid
	return plan, nil
}

func collectMembers(oldPaths []PathRecord, decls []codec.SupersedeDecl) map[[16]byte]bool {
	members := make(map[[16]byte]bool, len(oldPaths)+len(decls))
	for _, rec := range oldPaths {
		members[rec.MemberID] = true
	}
	for _, d := range decls {
		members[d.PredID] = true
		members[d.SuccID] = true
	}
	return members
}

func rebuildCleanComponents(
	r StoreReader,
	origLineageID [16]byte,
	origHeadRev uint64,
	members map[[16]byte]bool,
	decls []codec.SupersedeDecl,
	oldPaths []PathRecord,
	extraLineageIDs [][16]byte,
) (Plan, error) {
	var zeroID [16]byte
	fwd := make(map[[16]byte][][16]byte)
	rev := make(map[[16]byte][][16]byte)
	undir := make(map[[16]byte][][16]byte)

	for _, d := range decls {
		fwd[d.PredID] = append(fwd[d.PredID], d.SuccID)
		rev[d.SuccID] = append(rev[d.SuccID], d.PredID)
		undir[d.PredID] = append(undir[d.PredID], d.SuccID)
		undir[d.SuccID] = append(undir[d.SuccID], d.PredID)
	}

	for _, succs := range fwd {
		if len(succs) > 1 {
			return Plan{}, ErrLineageConflicted
		}
	}

	allMemberIDs := make([][16]byte, 0, len(members))
	for id := range members {
		allMemberIDs = append(allMemberIDs, id)
	}
	sortIDs(allMemberIDs)

	visited := make(map[[16]byte]bool, len(allMemberIDs))
	var components [][][16]byte
	for _, start := range allMemberIDs {
		if visited[start] {
			continue
		}
		var comp [][16]byte
		q := [][16]byte{start}
		visited[start] = true
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			comp = append(comp, cur)
			for _, nb := range undir[cur] {
				if !visited[nb] && members[nb] {
					visited[nb] = true
					q = append(q, nb)
				}
			}
		}
		sortIDs(comp)
		components = append(components, comp)
	}

	plan := Plan{LineageID: origLineageID}
	for _, rec := range oldPaths {
		plan.DeletePaths = append(plan.DeletePaths, PathKey{
			LineageID: rec.LineageID,
			Order:     rec.Order,
			MemberID:  rec.MemberID,
		})
	}

	origUsed := false
	extraIdx := 0
	usedIDs := map[[16]byte]bool{origLineageID: true}

	for _, comp := range components {
		if len(comp) == 1 {
			only := comp[0]
			plan.DeleteMembers = append(plan.DeleteMembers, only)
			plan.HeaderPatches = append(plan.HeaderPatches, HeaderPatch{
				ID:           only,
				SetLineageID: true,
				LineageID:    zeroID,
			})
			continue
		}

		ordered, sink, err := topoSortComponent(comp, fwd, rev)
		cycle := errors.Is(err, ErrCycleDetected)
		if cycle {
			ordered = comp
			sink = comp[0]
		} else if err != nil {
			return Plan{}, err
		}

		var lid [16]byte
		if !origUsed {
			lid = origLineageID
			origUsed = true
		} else {
			if extraIdx >= len(extraLineageIDs) || extraLineageIDs[extraIdx] == zeroID {
				return Plan{}, ErrInvalidRequest
			}
			lid = extraLineageIDs[extraIdx]
			extraIdx++
			if usedIDs[lid] {
				return Plan{}, ErrIdentityConflict
			}
			if err := ensureFreshLineageID(r, lid); err != nil {
				return Plan{}, err
			}
			usedIDs[lid] = true
		}

		compSet := make(map[[16]byte]bool, len(ordered))
		for i, id := range ordered {
			compSet[id] = true
			plan.PutMembers = append(plan.PutMembers, MemberWrite{
				MemberID: id,
				Member: codec.LineageMember{
					LineageID: lid,
					Order:     uint64(i),
					MemberRev: origHeadRev + 1,
				},
			})
			h, ok, err := r.GetHeader(id)
			if err != nil {
				return Plan{}, err
			}
			if !ok {
				return Plan{}, ErrTargetNotFound
			}
			fromNs, hasFrom := h.EffectiveValidFromNs()
			parents := rev[id]
			sortIDs(parents)
			plan.PutPaths = append(plan.PutPaths, PathRecord{
				LineageID: lid,
				Order:     uint64(i),
				MemberID:  id,
				Path: codec.LineagePath{
					ParentIDs:     parents,
					HasValidFrom:  hasFrom,
					ValidFromNs:   fromNs,
					HasValidUntil: h.HasValidUntil(),
					ValidUntilNs:  h.ValidUntilNs,
					State:         h.State,
				},
			})
			plan.HeaderPatches = append(plan.HeaderPatches, HeaderPatch{
				ID:           id,
				SetLineageID: true,
				LineageID:    lid,
			})
		}

		for _, d := range decls {
			if compSet[d.PredID] && compSet[d.SuccID] {
				d.LineageID = lid
				plan.PutDecls = append(plan.PutDecls, d)
			}
		}

		state := codec.LineageStateClean
		if cycle {
			state = codec.LineageStateConflicted
			plan.Cycles = append(plan.Cycles, lid)
		}
		plan.PutHeads = append(plan.PutHeads, codec.LineageHead{
			LineageID: lid, CanonicalHead: sink,
			HeadRev: origHeadRev + 1, State: state,
			MemberCount: uint64(len(ordered)),
			NextOrder:   uint64(len(ordered)),
		})
	}

	if !origUsed {
		plan.DeleteHeads = append(plan.DeleteHeads, origLineageID)
	}
	return plan, nil
}

func topoSortComponent(comp [][16]byte, fwd, rev map[[16]byte][][16]byte) ([][16]byte, [16]byte, error) {
	inDeg := make(map[[16]byte]int, len(comp))
	var sinks [][16]byte
	for _, id := range comp {
		inDeg[id] = len(rev[id])
		if len(fwd[id]) == 0 {
			sinks = append(sinks, id)
		}
	}
	if len(sinks) == 0 {
		return nil, [16]byte{}, ErrCycleDetected
	}
	if len(sinks) != 1 {
		return nil, [16]byte{}, ErrLineageConflicted
	}

	var ready [][16]byte
	for _, id := range comp {
		if inDeg[id] == 0 {
			ready = append(ready, id)
		}
	}
	sortIDs(ready)

	ordered := make([][16]byte, 0, len(comp))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		ordered = append(ordered, cur)
		for _, nxt := range fwd[cur] {
			inDeg[nxt]--
			if inDeg[nxt] == 0 {
				ready = append(ready, nxt)
				sortIDs(ready)
			}
		}
	}
	if len(ordered) != len(comp) {
		return nil, [16]byte{}, ErrCycleDetected
	}
	return ordered, sinks[0], nil
}

func sortIDs(ids [][16]byte) {
	sort.Slice(ids, func(i, j int) bool {
		return bytes.Compare(ids[i][:], ids[j][:]) < 0
	})
}

func ensureFreshLineageID(r StoreReader, lineageID [16]byte) error {
	if head, exists, err := r.GetLineageHead(lineageID); err != nil {
		return err
	} else if exists && head != nil {
		return ErrIdentityConflict
	}
	if conflict, exists, err := r.GetLineageConflict(lineageID); err != nil {
		return err
	} else if exists && conflict != nil {
		return ErrIdentityConflict
	}
	if paths, err := r.ScanLineagePath(lineageID); err != nil {
		return err
	} else if len(paths) > 0 {
		return ErrIdentityConflict
	}
	return nil
}

func sortDeclKeys(keys []DeclKey) {
	sort.Slice(keys, func(i, j int) bool {
		if c := bytes.Compare(keys[i].PredID[:], keys[j].PredID[:]); c != 0 {
			return c < 0
		}
		return bytes.Compare(keys[i].SuccID[:], keys[j].SuccID[:]) < 0
	})
}
