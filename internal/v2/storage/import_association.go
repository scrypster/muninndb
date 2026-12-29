package storage

import (
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type importedAssociation struct {
	AssocRecord
	lineageID [16]byte
}

func PrepareImportAssociation(a AssocRecord, clock policy.Clock) (Prepared, error) {
	if a.SourceID == [16]byte{} || a.TargetID == [16]byte{} || !unitScore(a.Edge.Weight) || !unitScore(a.Edge.PeakWeight) || !unitScore(a.Edge.Confidence) {
		return nil, ErrInvalidRequest
	}
	in := importedAssociation{AssocRecord: a}
	if a.Edge.RelType == codec.RelSupersedes {
		if clock == nil {
			return nil, ErrInvalidRequest
		}
		in.lineageID = NewULIDAt(clock.NowUnixNano())
	}
	return newMutation(cmdDomain, in, 0, importAssociation), nil
}

func importAssociation(w *cmdScratch, s prefix.Scope, now int64, a importedAssociation) (any, error) {
	for _, key := range [][16]byte{a.SourceID, a.TargetID} {
		if _, found, err := readHeaderScratch(w, s, key); err != nil {
			return nil, err
		} else if !found {
			return nil, ErrDanglingEndpoint
		}
	}
	if a.Edge.RelType == codec.RelSupersedes {
		if err := importSupersession(w, s, now, a); err != nil {
			return nil, err
		}
	}
	return nil, writeAssocScratch(w, s, a.SourceID, a.TargetID, a.Edge)
}

type historicalLineage struct{ *scratchLineageReader }

func (r historicalLineage) GetHeader(id [16]byte) (*codec.HeaderV2, bool, error) {
	h, found, err := r.scratchLineageReader.GetHeader(id)
	if err == nil && found && h.State.IsRetired() {
		h.State = codec.StateActive
	}
	return h, found, err
}

func importSupersession(w *cmdScratch, s prefix.Scope, now int64, a importedAssociation) error {
	reader := historicalLineage{&scratchLineageReader{scratch: w, scope: s}}
	plan, err := lineage.Declare(reader, nil, lineage.DeclareRequest{
		Kind: codec.SupersedeKindLink, SuccessorID: a.SourceID, PredecessorIDs: [][16]byte{a.TargetID}, NewLineageID: a.lineageID, DeclaredAtNs: a.Edge.CreatedAtNs,
	})
	if err != nil || plan.NoOp {
		return err
	}
	for i := range plan.HeaderPatches {
		plan.HeaderPatches[i].StampValidUntil = false
	}
	for i := range plan.PutPaths {
		row := &plan.PutPaths[i]
		h, ok, err := readHeaderScratch(w, s, row.MemberID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrDanglingEndpoint
		}
		row.Path.State = h.State
		row.Path.HasValidUntil = h.HasValidUntil()
		row.Path.ValidUntilNs = h.ValidUntilNs
	}
	stats, err := readVaultStatsScratch(w, s)
	if err != nil {
		return err
	}
	return applyLineagePlanScratch(w, s, &stats, plan, now)
}
