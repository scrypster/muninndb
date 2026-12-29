package storage

import (
	"bytes"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/oklog/ulid/v2"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func checkCommandGrant(grant policy.Grant, req Prepared, nowNs int64) error {
	if err := grant.Allows(req.requiredOpClass(), nowNs); err != nil {
		return err
	}
	switch cmd := req.(type) {
	case *PreparedCreateVault:
		if cmd.initial != nil {
			return checkCommandGrant(grant, cmd.initial, nowNs)
		}
	case *PreparedBatch:
		for _, child := range cmd.commands {
			if err := checkCommandGrant(grant, child, nowNs); err != nil {
				return err
			}
		}
	case *PreparedRemember:
		if grant.Mode() == policy.ModeAppend && cmd.trust == codec.TrustVerified {
			return policy.ErrPermissionDenied
		}
	case *PreparedResolveFork:
		if grant.Mode() != policy.ModeFull && grant.Mode() != policy.ModeAdmin {
			return policy.ErrPermissionDenied
		}
	}
	return nil
}

func (s *Store) executeCommand(scratch *cmdScratch, grant policy.Grant, req Prepared, nowNs int64, logicalDatasetID, physicalDatasetID [16]byte, incarnations map[[16]byte][16]byte) (any, error) {
	if err := checkCommandGrant(grant, req, nowNs); err != nil {
		return nil, err
	}
	if s.grantVerifier != nil {
		if err := s.grantVerifier(grant, nowNs); err != nil {
			return nil, err
		}
	}
	if grant.DatasetID() != logicalDatasetID {
		return nil, policy.ErrPermissionDenied
	}
	return s.dispatchCommand(scratch, grant, req, nowNs, logicalDatasetID, physicalDatasetID, incarnations)
}
func (s *Store) dispatchCommand(scratch *cmdScratch, grant policy.Grant, req Prepared, nowNs int64, logicalDatasetID, physicalDatasetID [16]byte, incarnations map[[16]byte][16]byte) (any, error) {
	if batch, ok := req.(*PreparedBatch); ok {
		results := make([]any, 0, len(batch.commands))
		for _, child := range batch.commands {
			result, err := s.dispatchCommand(scratch, grant, child, nowNs, logicalDatasetID, physicalDatasetID, incarnations)
			if err != nil {
				return nil, err
			}
			results = append(results, result)
		}
		return results, nil
	}
	if req.preparedKind() == cmdCreateVault {
		return s.execCreateVault(scratch, grant, physicalDatasetID, req.(*PreparedCreateVault), nowNs)
	}

	if datasetCommand(req.preparedKind()) && grant.VaultID() == [16]byte{} {
		return req.(domainMutation).execute(scratch, prefix.Scope{DatasetID: physicalDatasetID}, nowNs)
	}
	incID, ok := incarnations[grant.VaultID()]
	if !ok {
		return nil, ErrVaultNotFound
	}
	var zeroID [16]byte
	if grant.Incarnation() == zeroID || grant.Incarnation() != incID {
		return nil, ErrIncarnationMismatch
	}
	scope := prefix.Scope{
		DatasetID:     physicalDatasetID,
		VaultID:       grant.VaultID(),
		IncarnationID: incID,
	}

	if localCommand(req.preparedKind()) {
		scope.DatasetID = logicalDatasetID
	}
	return s.executeVaultCommand(scratch, grant, scope, req, nowNs)
}

func (s *Store) executeVaultCommand(scratch *cmdScratch, grant policy.Grant, scope prefix.Scope, req Prepared, nowNs int64) (any, error) {
	switch cmd := req.(type) {
	case *PreparedRemember:
		return s.execRemember(scratch, grant, scope, cmd, nowNs)
	case domainMutation:
		return cmd.execute(scratch, scope, nowNs)
	case *PreparedUpdateTags:
		return s.execUpdateTags(scratch, scope, cmd, nowNs)
	case *PreparedSoftDelete:
		return s.execSoftDelete(scratch, scope, cmd, nowNs)
	case *PreparedRestore:
		return s.execRestore(scratch, scope, cmd, nowNs)
	case *PreparedHardDelete:
		return s.execHardDelete(scratch, scope, cmd, nowNs)
	case *PreparedEvolve:
		return s.execEvolve(scratch, scope, cmd, nowNs)
	case *PreparedConsolidate:
		return s.execConsolidate(scratch, scope, cmd, nowNs)
	case *PreparedLink:
		return s.execLink(scratch, scope, cmd, nowNs)
	case *PreparedResolveFork:
		return s.execResolveFork(scratch, grant, scope, cmd, nowNs)
	case *PreparedApplyEnrichment:
		return s.execApplyEnrichment(scratch, scope, cmd, nowNs)
	case *PreparedClaimEnrichment:
		return s.execClaimEnrichment(scratch, scope, cmd, nowNs)
	case *PreparedPutVector:
		return s.execPutVector(scratch, scope, cmd)
	case *PreparedSpaceUpdate:
		for _, change := range cmd.changes {
			if _, err := s.executeVaultCommand(scratch, grant, scope, change, nowNs); err != nil {
				return nil, err
			}
		}
		return nil, nil
	case *PreparedSetActiveSpacePtr:
		return nil, setActiveSpace(scratch, scope, cmd)
	case *PreparedSetSpaceTransitionCursor:
		return nil, setPrivate(scratch, cursorKey(scope, cmd.space), cmd.encoded)
	case *PreparedSetSpaceObligation:
		return nil, setPrivate(scratch, prefix.SpaceObligationKey(scope, cmd.space, cmd.id), cmd.encoded)
	case *PreparedSaveCalibrationSnapshot:
		return nil, saveCalibration(scratch, scope, cmd)
	case *PreparedRegisterSpace:
		return s.execRegisterSpace(scratch, scope, cmd)
	case *PreparedClearVault:
		return s.execClearVault(scratch, scope, cmd)
	case *PreparedSetLease:
		return s.execSetLease(scratch, scope, cmd)
	case *PreparedClearLease:
		return s.execClearLease(scratch, scope, cmd)
	case *PreparedSeedLegacyConflict:
		return s.execSeedLegacyConflict(scratch, scope, cmd, nowNs)
	default:
		return nil, ErrInvalidRequest
	}
}

func (s *Store) execCreateVault(scratch *cmdScratch, grant policy.Grant, physicalDatasetID [16]byte, cmd *PreparedCreateVault, nowNs int64) (CreateVaultResult, error) {
	byIDKey := prefix.GlobalVaultNameByIDKey(physicalDatasetID, cmd.vaultID)
	if _, found, err := scratch.Get(byIDKey); err != nil {
		return CreateVaultResult{}, err
	} else if found {
		return CreateVaultResult{}, ErrVaultExists
	}
	byNameKey := prefix.GlobalVaultByNameKey(physicalDatasetID, cmd.name)
	if existing, found, err := scratchRow(scratch, byNameKey, codec.DecodeVaultRegistration); err != nil {
		return CreateVaultResult{}, err
	} else if found {
		if !existing.AuthOnly || existing.ReservedBy != [16]byte{} || cmd.authOnly || cmd.initial != nil {
			return CreateVaultResult{}, ErrVaultExists
		}
		err := promoteVault(scratch, physicalDatasetID, existing)
		return CreateVaultResult{Name: existing.Name, VaultID: existing.VaultID, IncarnationID: existing.IncarnationID}, err
	}
	reg := codec.VaultRegistration{AuthOnly: cmd.authOnly,
		VaultID:       cmd.vaultID,
		IncarnationID: cmd.incarnationID,
		Rev:           1,
		Name:          cmd.name,
	}
	encReg, err := codec.EncodeVaultRegistration(reg)
	if err != nil {
		return CreateVaultResult{}, err
	}
	scratch.Set(byNameKey, encReg)
	scratch.Set(byIDKey, encReg)

	scope := prefix.Scope{
		DatasetID:     physicalDatasetID,
		VaultID:       cmd.vaultID,
		IncarnationID: cmd.incarnationID,
	}
	encStats, err := codec.EncodeVaultStats(codec.VaultStats{FTSVersion: 1})
	if err != nil {
		return CreateVaultResult{}, err
	}
	scratch.Set(prefix.VaultStatsKey(scope), encStats)
	var results []any
	if cmd.initial != nil {
		for _, change := range cmd.initial.commands {
			result, err := s.executeVaultCommand(scratch, grant, scope, change, nowNs)
			if err != nil {
				return CreateVaultResult{}, err
			}
			results = append(results, result)
		}
	}
	scratch.newIncarnations[cmd.vaultID] = cmd.incarnationID
	scratch.vaultNames[cmd.name] = cmd.vaultID

	return CreateVaultResult{
		Initial:       results,
		Name:          cmd.name,
		VaultID:       cmd.vaultID,
		IncarnationID: cmd.incarnationID,
	}, nil
}

func (s *Store) execRemember(scratch *cmdScratch, grant policy.Grant, scope prefix.Scope, cmd *PreparedRemember, nowNs int64) (RememberResult, error) {
	if cmd.editRev != 0 {
		return s.editInput(scratch, scope, cmd, nowNs)
	}
	if grant.Mode() == policy.ModeAppend && cmd.trust == codec.TrustVerified {
		return RememberResult{}, policy.ErrPermissionDenied
	}
	if cmd.hasUpsertKey && cmd.dedupByContent {
		return RememberResult{}, ErrInvalidRequest
	}

	if cmd.hasOpID {
		recRaw, found, err := scratch.Get(prefix.IdempotencyReceiptKey(scope, cmd.opIDHash))
		if err != nil {
			return RememberResult{}, err
		}
		if found {
			rec, err := codec.DecodeIdempotencyReceipt(recRaw)
			if err != nil {
				return RememberResult{}, err
			}
			if !rec.HasExpiry || nowNs < rec.ExpiresAtNs {
				var recRev, bodyRev uint64
				var lid [16]byte
				if hdr, ok, err := readHeaderScratch(scratch, scope, rec.EngramID); err == nil && ok {
					recRev = hdr.RecordRev
					bodyRev = hdr.BodyRev
					lid = hdr.LineageID
				}
				return RememberResult{
					ID:         rec.EngramID,
					RecordRev:  recRev,
					BodyRev:    bodyRev,
					Idempotent: true,
					LineageID:  lid,
				}, nil
			}
		}
	}

	if cmd.hasUpsertKey {
		ownerRaw, found, err := scratch.Get(prefix.UpsertOwnerKey(scope, cmd.upsertKeyHash))
		if err != nil {
			return RememberResult{}, err
		}
		if found {
			ptr, err := codec.DecodeOwnerPointer(ownerRaw)
			if err != nil {
				return RememberResult{}, err
			}
			existing, ok, err := readHeaderScratch(scratch, scope, ptr.OwnerID)
			if err != nil {
				return RememberResult{}, err
			}
			if ok && !existing.State.IsRetired() {
				bodyRaw, bodyFound, err := scratch.Get(prefix.BodyV2Key(scope, ptr.OwnerID))
				if err != nil {
					return RememberResult{}, err
				}
				sameContent := false
				if bodyFound {
					if b, err := codec.DecodeBodyV2(bodyRaw); err == nil {
						sameContent = string(b.Content) == cmd.content && existing.Concept == cmd.concept
					}
				}
				if sameContent {
					if err := writeReceiptIfNeeded(scratch, scope, cmd, ptr.OwnerID, nowNs); err != nil {
						return RememberResult{}, err
					}
					return RememberResult{
						ID:        ptr.OwnerID,
						RecordRev: existing.RecordRev,
						BodyRev:   existing.BodyRev,
						LineageID: existing.LineageID,
					}, nil
				}
				return s.execUpsertSupersede(scratch, scope, existing, cmd, nowNs)
			}
		}
	}

	if cmd.dedupByContent {
		ownerRaw, found, err := scratch.Get(prefix.ContentOwnerKey(scope, cmd.contentHash))
		if err != nil {
			return RememberResult{}, err
		}
		if found {
			ptr, err := codec.DecodeOwnerPointer(ownerRaw)
			if err != nil {
				return RememberResult{}, err
			}
			existing, ok, err := readHeaderScratch(scratch, scope, ptr.OwnerID)
			if err != nil {
				return RememberResult{}, err
			}
			if ok && !existing.State.IsRetired() && !existing.IsExpired(nowNs) && (cmd.initial == nil || cmd.initial.Provenance.Event != "evolve") {
				if err := writeReceiptIfNeeded(scratch, scope, cmd, existing.ID, nowNs); err != nil {
					return RememberResult{}, err
				}
				return RememberResult{
					ID:               existing.ID,
					RecordRev:        existing.RecordRev,
					BodyRev:          existing.BodyRev,
					DuplicateContent: true,
					LineageID:        existing.LineageID,
				}, nil
			}
		}
	}

	if cmd.initial != nil && cmd.initial.Provenance.Event == "create" && len(cmd.associations) > 0 && (grant.Mode() == policy.ModeFull || grant.Mode() == policy.ModeAdmin) {
		existing, found, err := readHeaderScratch(scratch, scope, cmd.id)
		if err != nil {
			return RememberResult{}, err
		}
		if found {
			body, ok, err := scratchRow(scratch, prefix.BodyV2Key(scope, cmd.id), codec.DecodeBodyV2)
			if err != nil {
				return RememberResult{}, err
			}
			if !ok || existing.State.IsRetired() || existing.IsExpired(nowNs) || !cmd.matchesAssociationSource(existing) || string(body.Content) != cmd.content {
				return RememberResult{}, ErrConflict
			}
			for _, a := range cmd.associations {
				if a.RelType == codec.RelSupersedes {
					return RememberResult{}, ErrConflict
				}
				if _, ok, err := readHeaderScratch(scratch, scope, a.TargetID); err != nil {
					return RememberResult{}, err
				} else if !ok {
					return RememberResult{}, ErrDanglingEndpoint
				}
			}
			err = writeInlineAssociations(scratch, scope, cmd.id, cmd.associations, nowNs)
			return RememberResult{ID: cmd.id, RecordRev: existing.RecordRev, BodyRev: existing.BodyRev, LineageID: existing.LineageID}, err
		}
	}
	if err := checkFreshIdentityScratch(scratch, scope, cmd.id); err != nil {
		return RememberResult{}, err
	}

	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return RememberResult{}, err
	}
	if stats.Total == 0 {
		reg, err := registration(scratch, scope)
		if err != nil {
			return RememberResult{}, err
		}
		if err := promoteVault(scratch, scope.DatasetID, reg); err != nil {
			return RememberResult{}, err
		}
	}
	ordinal := stats.NextOrdinal
	stats.NextOrdinal++
	stats.Total++

	createdNs := nowNs
	if cmd.hasCreatedAt {
		createdNs = cmd.createdAtNs
	}

	trust := cmd.recordTrust()
	confidence := normalizeConfidence(cmd.confidence)

	hdr := &codec.HeaderV2{
		ID:             cmd.id,
		RecordRev:      1,
		BodyRev:        1,
		InputRev:       1,
		DenseOrdinal:   ordinal,
		State:          codec.StateActive,
		Ownership:      codec.OwnershipIndependent,
		Trust:          trust,
		MemoryType:     cmd.memoryType,
		Classification: cmd.classification,
		Confidence:     confidence,
		Stability:      cmd.stability,
		Importance:     cmd.importance,
		Concept:        cmd.concept,
		CreatedBy:      cmd.createdBy,
		Tags:           cloneStrings(cmd.tags),
		Summary:        cmd.summary,
		KeyPoints:      cloneStrings(cmd.keyPoints),
		TypeLabel:      cmd.typeLabel,
	}
	hdr.SetCreatedAt(createdNs)
	hdr.SetUpdatedAt(nowNs)
	if meta := cmd.initial; meta != nil {
		hdr.SetUpdatedAt(meta.UpdatedAtNs)
		hdr.SetLastAccess(meta.LastAccessNs)
		hdr.AccessCount = meta.AccessCount
		hdr.Relevance = meta.Relevance
	}
	if cmd.hasValidFrom {
		hdr.SetValidFrom(cmd.validFromNs)
	}
	if cmd.hasValidUntil {
		hdr.SetValidUntil(cmd.validUntilNs)
	}
	if cmd.hasUpsertKey {
		hdr.Ownership = codec.OwnershipUpsert
		hdr.HasOwnerHash = true
		hdr.OwnerHash = cmd.upsertKeyHash
	} else if cmd.dedupByContent {
		hdr.Ownership = codec.OwnershipContent
		hdr.HasOwnerHash = true
		hdr.OwnerHash = cmd.contentHash
	}

	var supersedeAssocs []InlineAssocInput
	var normalAssocs []InlineAssocInput
	for _, a := range cmd.associations {
		if a.RelType == codec.RelSupersedes && cmd.initial == nil {
			supersedeAssocs = append(supersedeAssocs, a)
		} else {
			normalAssocs = append(normalAssocs, a)
		}
	}

	for _, a := range normalAssocs {
		if _, found, err := readHeaderScratch(scratch, scope, a.TargetID); err != nil {
			return RememberResult{}, err
		} else if !found {
			return RememberResult{}, ErrDanglingEndpoint
		}
	}

	if len(supersedeAssocs) > 0 {
		lr := &scratchLineageReader{scratch: scratch, scope: scope}
		gate := buildGate(cmd.viewPolicy, lr, nowNs)
		for _, a := range supersedeAssocs {
			plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
				Kind:            codec.SupersedeKindInline,
				SuccessorID:     hdr.ID,
				SuccessorHeader: hdr,
				PredecessorIDs:  [][16]byte{a.TargetID},
				DeclaredAtNs:    nowNs,
				Reason:          a.Reason,
				NewLineageID:    cmd.newLineageID,
			})
			if err != nil {
				return RememberResult{}, err
			}
			hdr.LineageID = plan.LineageID
			if err := applyLineagePlanScratch(scratch, scope, &stats, plan, nowNs); err != nil {
				return RememberResult{}, err
			}
			if err := writeAssocScratch(scratch, scope, hdr.ID, a.TargetID, codec.AssocEdge{
				RelType:          codec.RelSupersedes,
				Weight:           a.Weight,
				Confidence:       defaultFloat32(a.Confidence, 1.0),
				PeakWeight:       a.Weight,
				TimePresenceMask: codec.AssocTimeCreated,
				CreatedAtNs:      nowNs,
			}); err != nil {
				return RememberResult{}, err
			}
		}
	}

	if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
		return RememberResult{}, err
	}
	scratch.Set(prefix.BodyV2Key(scope, hdr.ID), cmd.encodedBody)

	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return RememberResult{}, err
	}
	if err := indexMemoryHeaderScratch(scratch, scope, hdr); err != nil {
		return RememberResult{}, err
	}

	if cmd.dedupByContent {
		encPtr, err := codec.EncodeOwnerPointer(codec.OwnerPointer{OwnerID: hdr.ID})
		if err != nil {
			return RememberResult{}, err
		}
		scratch.Set(prefix.ContentOwnerKey(scope, cmd.contentHash), encPtr)
	}
	if cmd.hasUpsertKey {
		encPtr, err := codec.EncodeOwnerPointer(codec.OwnerPointer{OwnerID: hdr.ID})
		if err != nil {
			return RememberResult{}, err
		}
		scratch.Set(prefix.UpsertOwnerKey(scope, cmd.upsertKeyHash), encPtr)
	}
	if err := writeReceiptIfNeeded(scratch, scope, cmd, hdr.ID, nowNs); err != nil {
		return RememberResult{}, err
	}

	if err := applyFTSUpsert(scratch, scope, hdr.ID, cmd.ftsLedger); err != nil {
		return RememberResult{}, err
	}

	if len(cmd.entities) > 0 {
		if err := addEntitiesScratch(scratch, scope, hdr.ID, createdNs, nowNs, cmd.entities); err != nil {
			return RememberResult{}, err
		}
	}
	if len(cmd.relationships) > 0 {
		if err := addRelationshipsScratch(scratch, scope, hdr.ID, nowNs, cmd.relationships); err != nil {
			return RememberResult{}, err
		}
	}
	if err := writeInlineAssociations(scratch, scope, hdr.ID, normalAssocs, nowNs); err != nil {
		return RememberResult{}, err
	}
	if cmd.hasVector {
		vec := cmd.vector
		vec.InputRev = hdr.InputRev
		vec.VectorSeq = s.nextVectorSeq()
		if err := writeVectorScratch(scratch, scope, cmd.spaceID, hdr.ID, vec); err != nil {
			return RememberResult{}, err
		}
	}

	if meta := cmd.initial; meta != nil {
		for _, stage := range meta.Stages {
			stage.InputRev = hdr.InputRev
			raw, err := codec.EncodeDigestState(stage)
			if err != nil {
				return RememberResult{}, err
			}
			scratch.Set(prefix.DigestStateKey(scope, hdr.ID, stage.Stage, [32]byte{}), raw)
		}
		row := meta.Provenance
		row.RecordedAtNs = nowNs
		row.LineageID = hdr.LineageID
		if err := appendProvenance(scratch, scope, hdr.ID, row); err != nil {
			return RememberResult{}, err
		}
		if meta.State != hdr.State {
			if _, err := updateMeta(scratch, scope, meta.UpdatedAtNs, MetaUpdate{ID: hdr.ID, State: &meta.State}); err != nil {
				return RememberResult{}, err
			}
			hdr.RecordRev++
		}
	}
	return RememberResult{
		ID:        hdr.ID,
		RecordRev: hdr.RecordRev,
		BodyRev:   hdr.BodyRev,
		LineageID: hdr.LineageID,
	}, nil
}

func (s *Store) execUpsertSupersede(scratch *cmdScratch, scope prefix.Scope, existing *codec.HeaderV2, cmd *PreparedRemember, nowNs int64) (RememberResult, error) {
	if err := checkFreshIdentityScratch(scratch, scope, cmd.id); err != nil {
		return RememberResult{}, err
	}

	var normalAssocs []InlineAssocInput
	for _, a := range cmd.associations {
		if a.RelType == codec.RelSupersedes {
			return RememberResult{}, ErrInvalidRequest
		}
		if _, found, err := readHeaderScratch(scratch, scope, a.TargetID); err != nil {
			return RememberResult{}, err
		} else if !found {
			return RememberResult{}, ErrDanglingEndpoint
		}
		normalAssocs = append(normalAssocs, a)
	}

	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return RememberResult{}, err
	}
	ordinal := stats.NextOrdinal
	stats.NextOrdinal++
	stats.Total++

	createdNs := nowNs
	if cmd.hasCreatedAt {
		createdNs = cmd.createdAtNs
	}

	trust := cmd.trust
	if trust == codec.TrustUnset {
		trust = existing.Trust
	}
	if trust == codec.TrustUnset {
		trust = codec.TrustInferred
	}
	confidence := normalizeConfidence(cmd.confidence)
	importance := cmd.importance
	if importance == 0 {
		importance = existing.Importance
	}
	stability := cmd.stability
	if stability == 0 {
		stability = existing.Stability
	}
	memType := cmd.memoryType
	if memType == 0 {
		memType = existing.MemoryType
	}
	classification := cmd.classification
	if classification == 0 {
		classification = existing.Classification
	}
	createdBy := cmd.createdBy
	if createdBy == "" {
		createdBy = existing.CreatedBy
	}
	typeLabel := cmd.typeLabel
	if typeLabel == "" {
		typeLabel = existing.TypeLabel
	}
	tags := cloneStrings(cmd.tags)
	if !cmd.hasTags {
		tags = cloneStrings(existing.Tags)
	}

	succHdr := &codec.HeaderV2{
		ID:             cmd.id,
		RecordRev:      1,
		BodyRev:        1,
		InputRev:       1,
		DenseOrdinal:   ordinal,
		State:          codec.StateActive,
		Ownership:      codec.OwnershipUpsert,
		HasOwnerHash:   true,
		OwnerHash:      cmd.upsertKeyHash,
		Trust:          trust,
		MemoryType:     memType,
		Classification: classification,
		Confidence:     confidence,
		Stability:      stability,
		Importance:     importance,
		Concept:        cmd.concept,
		CreatedBy:      createdBy,
		Tags:           tags,
		Summary:        cmd.summary,
		KeyPoints:      cloneStrings(cmd.keyPoints),
		TypeLabel:      typeLabel,
	}
	succHdr.SetCreatedAt(createdNs)
	succHdr.SetUpdatedAt(nowNs)
	if cmd.hasValidFrom {
		succHdr.SetValidFrom(cmd.validFromNs)
	}
	if cmd.hasValidUntil {
		succHdr.SetValidUntil(cmd.validUntilNs)
	}

	lr := &scratchLineageReader{scratch: scratch, scope: scope}
	gate := buildGate(cmd.viewPolicy, lr, nowNs)
	plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     succHdr.ID,
		SuccessorHeader: succHdr,
		PredecessorIDs:  [][16]byte{existing.ID},
		DeclaredAtNs:    nowNs,
		NewLineageID:    cmd.newLineageID,
	})
	if err != nil {
		return RememberResult{}, err
	}
	succHdr.LineageID = plan.LineageID

	if err := applyLineagePlanScratch(scratch, scope, &stats, plan, nowNs); err != nil {
		return RememberResult{}, err
	}
	if prevAfter, ok, err := readHeaderScratch(scratch, scope, existing.ID); err != nil {
		return RememberResult{}, err
	} else if ok {
		prevAfter.Ownership = codec.OwnershipFormer
		if err := writeHeaderScratch(scratch, scope, prevAfter); err != nil {
			return RememberResult{}, err
		}
	}

	if err := writeHeaderScratch(scratch, scope, succHdr); err != nil {
		return RememberResult{}, err
	}
	scratch.Set(prefix.BodyV2Key(scope, succHdr.ID), cmd.encodedBody)

	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return RememberResult{}, err
	}
	if err := indexMemoryHeaderScratch(scratch, scope, succHdr); err != nil {
		return RememberResult{}, err
	}

	encPtr, err := codec.EncodeOwnerPointer(codec.OwnerPointer{OwnerID: succHdr.ID})
	if err != nil {
		return RememberResult{}, err
	}
	scratch.Set(prefix.UpsertOwnerKey(scope, cmd.upsertKeyHash), encPtr)
	if err := writeReceiptIfNeeded(scratch, scope, cmd, succHdr.ID, nowNs); err != nil {
		return RememberResult{}, err
	}

	ledger := cmd.ftsLedger
	if !cmd.hasTags && len(succHdr.Tags) > 0 || createdBy != cmd.createdBy {
		ledger = BuildDocLedger(FTSDocument{
			Concept:   succHdr.Concept,
			CreatedBy: succHdr.CreatedBy,
			Content:   cmd.content,
			Tags:      succHdr.Tags,
		})
	}
	if err := applyFTSUpsert(scratch, scope, succHdr.ID, ledger); err != nil {
		return RememberResult{}, err
	}

	if err := writeAssocScratch(scratch, scope, succHdr.ID, existing.ID, codec.AssocEdge{
		RelType:          codec.RelSupersedes,
		Weight:           1.0,
		Confidence:       1.0,
		PeakWeight:       1.0,
		TimePresenceMask: codec.AssocTimeCreated,
		CreatedAtNs:      nowNs,
	}); err != nil {
		return RememberResult{}, err
	}

	if len(cmd.entities) > 0 {
		if err := addEntitiesScratch(scratch, scope, succHdr.ID, createdNs, nowNs, cmd.entities); err != nil {
			return RememberResult{}, err
		}
	}
	if len(cmd.relationships) > 0 {
		if err := addRelationshipsScratch(scratch, scope, succHdr.ID, nowNs, cmd.relationships); err != nil {
			return RememberResult{}, err
		}
	}
	if err := writeInlineAssociations(scratch, scope, succHdr.ID, normalAssocs, nowNs); err != nil {
		return RememberResult{}, err
	}
	if cmd.hasVector {
		vec := cmd.vector
		vec.InputRev = succHdr.InputRev
		vec.VectorSeq = s.nextVectorSeq()
		if err := writeVectorScratch(scratch, scope, cmd.spaceID, succHdr.ID, vec); err != nil {
			return RememberResult{}, err
		}
	}

	return RememberResult{
		ID:            succHdr.ID,
		RecordRev:     succHdr.RecordRev,
		BodyRev:       succHdr.BodyRev,
		UpsertUpdated: true,
		LineageID:     succHdr.LineageID,
	}, nil
}

func eligibleForFTS(h *codec.HeaderV2) bool {
	return h.State != codec.StateSoftDeleted || h.CarriesSupersessionSignature()
}

func rebuildFTSScratch(w *cmdScratch, scope prefix.Scope, h *codec.HeaderV2) error {
	body, _, err := scratchRow(w, prefix.BodyV2Key(scope, h.ID), codec.DecodeBodyV2)
	if err != nil {
		return err
	}
	ledger := BuildDocLedger(FTSDocument{Concept: h.Concept, CreatedBy: h.CreatedBy, Content: string(body.Content), Tags: h.Tags})
	return applyFTSUpsert(w, scope, h.ID, ledger)
}

func reconcileFTSScratch(w *cmdScratch, scope prefix.Scope, h *codec.HeaderV2, wasEligible bool) error {
	if eligibleForFTS(h) == wasEligible {
		return nil
	}
	if wasEligible {
		return applyFTSDelete(w, scope, h.ID)
	}
	return rebuildFTSScratch(w, scope, h)
}

func (s *Store) execUpdateTags(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedUpdateTags, nowNs int64) (UpdateTagsResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.id)
	if err != nil {
		return UpdateTagsResult{}, err
	}
	if !found {
		return UpdateTagsResult{}, ErrNotFound
	}
	oldTags := hdr.Tags
	hdr.Tags = cloneStrings(cmd.tags)
	hdr.RecordRev++
	hdr.SetUpdatedAt(nowNs)
	if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
		return UpdateTagsResult{}, err
	}
	updateTagIndexesScratch(scratch, scope, hdr.ID, oldTags, hdr.Tags)
	if err := invalidateWorkJobFieldsForEngramScratch(scratch, scope, hdr.ID, codec.EnrichFieldTags); err != nil {
		return UpdateTagsResult{}, err
	}

	if eligibleForFTS(hdr) {
		if err := rebuildFTSScratch(scratch, scope, hdr); err != nil {
			return UpdateTagsResult{}, err
		}
	}

	return UpdateTagsResult{
		ID:        hdr.ID,
		RecordRev: hdr.RecordRev,
		BodyRev:   hdr.BodyRev,
	}, nil
}

func (s *Store) execSoftDelete(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedSoftDelete, nowNs int64) (SoftDeleteResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.id)
	if err != nil {
		return SoftDeleteResult{}, err
	}
	if !found {
		return SoftDeleteResult{}, ErrNotFound
	}
	if cmd.hasNotTrueSince {
		wasEligible := eligibleForFTS(hdr)
		hdr.SetValidUntil(cmd.notTrueSince)
		if err := reconcileFTSScratch(scratch, scope, hdr, wasEligible); err != nil {
			return SoftDeleteResult{}, err
		}
		hdr.RecordRev++
		hdr.SetUpdatedAt(nowNs)
		if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
			return SoftDeleteResult{}, err
		}
		if err := syncLineagePathHeaderScratch(scratch, scope, hdr); err != nil {
			return SoftDeleteResult{}, err
		}
		return SoftDeleteResult{
			ID:        hdr.ID,
			RecordRev: hdr.RecordRev,
		}, nil
	}

	if hdr.State == codec.StateSoftDeleted {
		return SoftDeleteResult{ID: hdr.ID, RecordRev: hdr.RecordRev}, nil
	}
	hdr.SetUpdatedAt(nowNs)
	return softDeleteHeader(scratch, scope, hdr, nowNs)
}

func softDeleteHeader(scratch *cmdScratch, scope prefix.Scope, hdr *codec.HeaderV2, nowNs int64) (SoftDeleteResult, error) {
	wasRetired := hdr.State.IsRetired()
	oldState := hdr.State
	hdr.State = codec.StateSoftDeleted
	hdr.SetDeletedAt(nowNs)
	hdr.RecordRev++

	if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
		return SoftDeleteResult{}, err
	}
	if oldState != codec.StateSoftDeleted {
		scratch.Delete(prefix.StateIdxKey(scope, byte(oldState), hdr.ID))
		scratch.Set(prefix.StateIdxKey(scope, byte(codec.StateSoftDeleted), hdr.ID), codec.EncodeMarker())
	}

	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return SoftDeleteResult{}, err
	}
	if !wasRetired {
		stats.Retired++
		if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
			return SoftDeleteResult{}, err
		}
		if err := setRetiredBitScratch(scratch, scope, hdr.DenseOrdinal, true); err != nil {
			return SoftDeleteResult{}, err
		}
	}

	if !hdr.CarriesSupersessionSignature() {
		if err := applyFTSDelete(scratch, scope, hdr.ID); err != nil {
			return SoftDeleteResult{}, err
		}
	}

	if err := retireWorkJobsForEngramScratch(scratch, scope, hdr.ID, nowNs, true); err != nil {
		return SoftDeleteResult{}, err
	}

	if err := syncLineagePathHeaderScratch(scratch, scope, hdr); err != nil {
		return SoftDeleteResult{}, err
	}

	return SoftDeleteResult{
		ID:        hdr.ID,
		RecordRev: hdr.RecordRev,
	}, nil
}

func (s *Store) execRestore(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedRestore, nowNs int64) (RestoreResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.id)
	if err != nil {
		return RestoreResult{}, err
	}
	if !found {
		return RestoreResult{}, ErrNotFound
	}
	if !hdr.State.IsRetired() && !hdr.HasValidUntil() {
		return RestoreResult{}, ErrInvalidRequest
	}
	wasEligible := eligibleForFTS(hdr)
	oldState := hdr.State
	restoreState := oldState == codec.StateSoftDeleted || oldState == codec.StateArchived && !hdr.HasValidUntil()
	if restoreState {
		hdr.State = codec.StateActive
		hdr.ClearDeletedAt()
	}
	hdr.ClearValidUntil()
	hdr.RecordRev++
	hdr.SetUpdatedAt(nowNs)

	if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
		return RestoreResult{}, err
	}
	if restoreState {
		scratch.Delete(prefix.StateIdxKey(scope, byte(oldState), hdr.ID))
		scratch.Set(prefix.StateIdxKey(scope, byte(codec.StateActive), hdr.ID), codec.EncodeMarker())

		stats, err := readVaultStatsScratch(scratch, scope)
		if err != nil {
			return RestoreResult{}, err
		}
		if stats.Retired > 0 {
			stats.Retired--
		}
		if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
			return RestoreResult{}, err
		}
		if err := setRetiredBitScratch(scratch, scope, hdr.DenseOrdinal, false); err != nil {
			return RestoreResult{}, err
		}
	}
	if err := reconcileFTSScratch(scratch, scope, hdr, wasEligible); err != nil {
		return RestoreResult{}, err
	}

	if err := syncLineagePathHeaderScratch(scratch, scope, hdr); err != nil {
		return RestoreResult{}, err
	}

	return RestoreResult{
		ID:        hdr.ID,
		RecordRev: hdr.RecordRev,
	}, nil
}

func (s *Store) execHardDelete(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedHardDelete, nowNs int64) (HardDeleteResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.id)
	if err != nil {
		return HardDeleteResult{}, err
	}
	if !found {
		return HardDeleteResult{}, ErrNotFound
	}

	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return HardDeleteResult{}, err
	}
	if stats.Total > 0 {
		stats.Total--
	}
	if hdr.State.IsRetired() {
		if stats.Retired > 0 {
			stats.Retired--
		}
		if err := setRetiredBitScratch(scratch, scope, hdr.DenseOrdinal, false); err != nil {
			return HardDeleteResult{}, err
		}
	}
	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return HardDeleteResult{}, err
	}

	scratch.Delete(prefix.HeaderV2Key(scope, hdr.ID))
	if err := updateSpaceObligation(scratch, scope, hdr.ID); err != nil {
		return HardDeleteResult{}, err
	}
	scratch.Delete(prefix.BodyV2Key(scope, hdr.ID))
	fenceEnc, err := codec.EncodeHardDeleteFence(codec.HardDeleteFence{
		DeletedAtNs: nowNs,
		FinalRev:    hdr.RecordRev,
	})
	if err != nil {
		return HardDeleteResult{}, err
	}
	scratch.Set(prefix.HardDeleteFenceKey(scope, hdr.ID), fenceEnc)

	if hdr.HasOwnerHash {
		switch hdr.Ownership {
		case codec.OwnershipContent:
			deleteOwnerIfMatchesScratch(scratch, prefix.ContentOwnerKey(scope, hdr.OwnerHash), hdr.ID)
		case codec.OwnershipUpsert:
			deleteOwnerIfMatchesScratch(scratch, prefix.UpsertOwnerKey(scope, hdr.OwnerHash), hdr.ID)
		}
	}

	scratch.Delete(prefix.StateIdxKey(scope, byte(hdr.State), hdr.ID))
	if hdr.HasCreatedAt() {
		scratch.Delete(prefix.CreatedIdxKey(scope, hdr.CreatedAtNs, hdr.ID))
	}
	if hdr.CreatedBy != "" {
		scratch.Delete(prefix.CreatorIdxKey(scope, hdr.CreatedBy, hdr.ID))
	}
	updateTagIndexesScratch(scratch, scope, hdr.ID, hdr.Tags, nil)
	scratch.Delete(relevanceKey(scope, hdr))
	if hdr.HasLastAccess() {
		scratch.Delete(prefix.LastAccessIdxKey(scope, hdr.LastAccessNs, hdr.ID))
	}
	ordinals := prefix.VaultKindRange(prefix.VaultAuthoritative, scope, prefix.KindAuthOrdinal)
	rows, err := scratch.ScanRange(ordinals.Lower, ordinals.Upper)
	if err != nil {
		return HardDeleteResult{}, err
	}
	for _, row := range rows {
		_, parent, child, err := prefix.ParsePairKey(row.Key)
		if err != nil {
			return HardDeleteResult{}, err
		}
		if parent == hdr.ID || child == hdr.ID {
			scratch.Delete(row.Key)
		}
	}
	scratch.Delete(prefix.DenseOrdinalKey(scope, hdr.ID))
	scratch.Delete(prefix.AdvisoryLeaseKey(scope, hdr.ID))

	if err := applyFTSDelete(scratch, scope, hdr.ID); err != nil {
		return HardDeleteResult{}, err
	}

	if err := removeEntitiesForHardDeleteScratch(scratch, scope, hdr); err != nil {
		return HardDeleteResult{}, err
	}
	if err := removeRelationshipsForHardDeleteScratch(scratch, scope, hdr.ID); err != nil {
		return HardDeleteResult{}, err
	}
	if err := cascadeAssociationsForHardDeleteScratch(scratch, scope, hdr.ID); err != nil {
		return HardDeleteResult{}, err
	}
	if err := removeDigestStatesForHardDeleteScratch(scratch, scope, hdr.ID); err != nil {
		return HardDeleteResult{}, err
	}
	if err := retireWorkJobsForEngramScratch(scratch, scope, hdr.ID, nowNs, false); err != nil {
		return HardDeleteResult{}, err
	}
	if err := removeVectorsForHardDeleteScratch(scratch, scope, hdr.ID, s.nextVectorSeq); err != nil {
		return HardDeleteResult{}, err
	}

	return HardDeleteResult{ID: hdr.ID, Deleted: true}, nil
}

func (s *Store) execEvolve(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedEvolve, nowNs int64) (EvolveResult, error) {
	if err := checkFreshIdentityScratch(scratch, scope, cmd.successorID); err != nil {
		return EvolveResult{}, err
	}
	predHdr, found, err := readHeaderScratch(scratch, scope, cmd.targetID)
	if err != nil {
		return EvolveResult{}, err
	}
	if !found {
		return EvolveResult{}, lineage.ErrTargetNotFound
	}

	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return EvolveResult{}, err
	}
	ordinal := stats.NextOrdinal
	stats.NextOrdinal++
	stats.Total++

	createdNs := nowNs
	if cmd.hasCreatedAt {
		createdNs = cmd.createdAtNs
	}
	concept := cmd.newConcept
	if concept == "" {
		concept = predHdr.Concept
	}
	tags := cloneStrings(predHdr.Tags)
	if cmd.replaceTags {
		tags = cloneStrings(cmd.newTags)
	}
	trust := predHdr.Trust
	if trust == codec.TrustUnset {
		trust = codec.TrustInferred
	}

	succHdr := &codec.HeaderV2{
		ID:             cmd.successorID,
		RecordRev:      1,
		BodyRev:        1,
		InputRev:       1,
		DenseOrdinal:   ordinal,
		State:          codec.StateActive,
		Ownership:      codec.OwnershipIndependent,
		Trust:          trust,
		MemoryType:     predHdr.MemoryType,
		Classification: predHdr.Classification,
		Confidence:     1.0,
		Stability:      predHdr.Stability,
		Importance:     predHdr.Importance,
		Concept:        concept,
		CreatedBy:      predHdr.CreatedBy,
		Tags:           tags,
		TypeLabel:      predHdr.TypeLabel,
	}
	succHdr.SetCreatedAt(createdNs)
	succHdr.SetUpdatedAt(nowNs)

	lr := &scratchLineageReader{scratch: scratch, scope: scope}
	gate := buildGate(cmd.viewPolicy, lr, nowNs)
	var expHead *[16]byte
	if cmd.hasExpectedHead {
		h := cmd.expectedHeadID
		expHead = &h
	}
	var expRev *uint64
	if cmd.hasExpectedRev {
		r := cmd.expectedRev
		expRev = &r
	}
	plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     succHdr.ID,
		SuccessorHeader: succHdr,
		PredecessorIDs:  [][16]byte{cmd.targetID},
		ExpectedHeadID:  expHead,
		ExpectedRev:     expRev,
		DeclaredAtNs:    nowNs,
		Reason:          cmd.reason,
		NewLineageID:    cmd.newLineageID,
	})
	if err != nil {
		return EvolveResult{}, err
	}
	succHdr.LineageID = plan.LineageID

	if err := applyLineagePlanScratch(scratch, scope, &stats, plan, nowNs); err != nil {
		return EvolveResult{}, err
	}
	if err := writeHeaderScratch(scratch, scope, succHdr); err != nil {
		return EvolveResult{}, err
	}
	scratch.Set(prefix.BodyV2Key(scope, succHdr.ID), cmd.encodedBody)

	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return EvolveResult{}, err
	}
	if err := indexMemoryHeaderScratch(scratch, scope, succHdr); err != nil {
		return EvolveResult{}, err
	}

	ledger := BuildDocLedger(FTSDocument{
		Concept:   succHdr.Concept,
		CreatedBy: succHdr.CreatedBy,
		Content:   cmd.newContent,
		Tags:      succHdr.Tags,
	})
	if err := applyFTSUpsert(scratch, scope, succHdr.ID, ledger); err != nil {
		return EvolveResult{}, err
	}

	if err := writeAssocScratch(scratch, scope, succHdr.ID, cmd.targetID, codec.AssocEdge{
		RelType:          codec.RelSupersedes,
		Weight:           1.0,
		Confidence:       1.0,
		PeakWeight:       1.0,
		TimePresenceMask: codec.AssocTimeCreated,
		CreatedAtNs:      nowNs,
	}); err != nil {
		return EvolveResult{}, err
	}

	var entities []InlineEntityInput
	if cmd.replaceEntities {
		entities = cmd.newEntities
	} else {
		existingMentions, err := listMentionsScratch(scratch, scope, cmd.targetID)
		if err != nil {
			return EvolveResult{}, err
		}
		for _, name := range existingMentions {
			entities = append(entities, InlineEntityInput{Name: name, Confidence: 1.0})
		}
	}
	if len(entities) > 0 {
		if err := addEntitiesScratch(scratch, scope, succHdr.ID, createdNs, nowNs, entities); err != nil {
			return EvolveResult{}, err
		}
	}

	var headRev uint64
	if len(plan.PutHeads) > 0 {
		headRev = plan.PutHeads[0].HeadRev
	}
	return EvolveResult{
		PredecessorID: cmd.targetID,
		SuccessorID:   succHdr.ID,
		LineageID:     plan.LineageID,
		HeadRev:       headRev,
	}, nil
}

func (s *Store) execConsolidate(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedConsolidate, nowNs int64) (ConsolidateResult, error) {
	if err := checkFreshIdentityScratch(scratch, scope, cmd.mergedID); err != nil {
		return ConsolidateResult{}, err
	}
	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return ConsolidateResult{}, err
	}
	ordinal := stats.NextOrdinal
	stats.NextOrdinal++
	stats.Total++

	mergedHdr := &codec.HeaderV2{
		ID:           cmd.mergedID,
		RecordRev:    1,
		BodyRev:      1,
		InputRev:     1,
		DenseOrdinal: ordinal,
		State:        codec.StateActive,
		Ownership:    codec.OwnershipIndependent,
		Trust:        codec.TrustInferred,
		Confidence:   1.0,
		Concept:      cmd.concept,
		Tags:         cloneStrings(cmd.tags),
	}
	mergedHdr.SetCreatedAt(nowNs)
	mergedHdr.SetUpdatedAt(nowNs)

	lr := &scratchLineageReader{scratch: scratch, scope: scope}
	gate := buildGate(cmd.viewPolicy, lr, nowNs)
	plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindConsolidate,
		SuccessorID:     mergedHdr.ID,
		SuccessorHeader: mergedHdr,
		PredecessorIDs:  cmd.sourceIDs,
		DeclaredAtNs:    nowNs,
		Reason:          cmd.reason,
		NewLineageID:    cmd.newLineageID,
	})
	if err != nil {
		return ConsolidateResult{}, err
	}
	mergedHdr.LineageID = plan.LineageID

	if err := applyLineagePlanScratch(scratch, scope, &stats, plan, nowNs); err != nil {
		return ConsolidateResult{}, err
	}
	if err := writeHeaderScratch(scratch, scope, mergedHdr); err != nil {
		return ConsolidateResult{}, err
	}
	scratch.Set(prefix.BodyV2Key(scope, mergedHdr.ID), cmd.encodedBody)

	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return ConsolidateResult{}, err
	}
	if err := indexMemoryHeaderScratch(scratch, scope, mergedHdr); err != nil {
		return ConsolidateResult{}, err
	}

	if err := applyFTSUpsert(scratch, scope, mergedHdr.ID, cmd.ftsLedger); err != nil {
		return ConsolidateResult{}, err
	}

	for _, src := range cmd.sourceIDs {
		if err := writeAssocScratch(scratch, scope, mergedHdr.ID, src, codec.AssocEdge{
			RelType:          codec.RelSupersedes,
			Weight:           1.0,
			Confidence:       1.0,
			PeakWeight:       1.0,
			TimePresenceMask: codec.AssocTimeCreated,
			CreatedAtNs:      nowNs,
		}); err != nil {
			return ConsolidateResult{}, err
		}
	}

	var headRev uint64
	if len(plan.PutHeads) > 0 {
		headRev = plan.PutHeads[0].HeadRev
	}
	return ConsolidateResult{
		SourceIDs: append([][16]byte(nil), cmd.sourceIDs...),
		MergedID:  mergedHdr.ID,
		LineageID: plan.LineageID,
		HeadRev:   headRev,
	}, nil
}

func (s *Store) execLink(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedLink, nowNs int64) (LinkResult, error) {
	if _, found, err := readHeaderScratch(scratch, scope, cmd.sourceID); err != nil {
		return LinkResult{}, err
	} else if !found {
		return LinkResult{}, ErrDanglingEndpoint
	}
	if _, found, err := readHeaderScratch(scratch, scope, cmd.targetID); err != nil {
		return LinkResult{}, err
	} else if !found {
		return LinkResult{}, ErrDanglingEndpoint
	}

	edge := codec.AssocEdge{RelType: cmd.relType, Weight: cmd.weight, Confidence: cmd.confidence, PeakWeight: cmd.weight, TimePresenceMask: codec.AssocTimeCreated, CreatedAtNs: nowNs}
	if cmd.edge != nil {
		edge = *cmd.edge
		if err := checkAssociationSlot(scratch, scope, cmd.sourceID, cmd.targetID, edge); err != nil {
			return LinkResult{}, err
		}
	}
	var lineageID [16]byte
	var noOp bool
	if cmd.relType == codec.RelSupersedes {
		stats, err := readVaultStatsScratch(scratch, scope)
		if err != nil {
			return LinkResult{}, err
		}
		lr := &scratchLineageReader{scratch: scratch, scope: scope}
		gate := buildGate(cmd.viewPolicy, lr, nowNs)
		declaredAt := nowNs
		if cmd.effectiveAtNs != nil {
			declaredAt = *cmd.effectiveAtNs
		}
		plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
			Kind:           codec.SupersedeKindLink,
			SuccessorID:    cmd.sourceID,
			PredecessorIDs: [][16]byte{cmd.targetID},
			DeclaredAtNs:   declaredAt,
			Reason:         cmd.reason,
			NewLineageID:   cmd.newLineageID,
		})
		if err != nil {
			return LinkResult{}, err
		}
		lineageID = plan.LineageID
		noOp = plan.NoOp
		if !plan.NoOp {
			if err := applyLineagePlanScratch(scratch, scope, &stats, plan, nowNs); err != nil {
				return LinkResult{}, err
			}
			if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
				return LinkResult{}, err
			}
		}
	}

	if err := writeAssocScratch(scratch, scope, cmd.sourceID, cmd.targetID, edge); err != nil {
		return LinkResult{}, err
	}

	return LinkResult{
		SourceID:  cmd.sourceID,
		TargetID:  cmd.targetID,
		RelType:   cmd.relType,
		LineageID: lineageID,
		NoOp:      noOp,
	}, nil
}

func (s *Store) execResolveFork(scratch *cmdScratch, grant policy.Grant, scope prefix.Scope, cmd *PreparedResolveFork, nowNs int64) (ResolveForkResult, error) {
	if grant.Mode() != policy.ModeFull && grant.Mode() != policy.ModeAdmin {
		return ResolveForkResult{}, policy.ErrPermissionDenied
	}
	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return ResolveForkResult{}, err
	}
	lr := &scratchLineageReader{scratch: scratch, scope: scope}
	req := cmd.request
	if req.ResolvedAtNs == 0 {
		req.ResolvedAtNs = nowNs
	}
	plan, err := lineage.ResolveFork(lr, req)
	if err != nil {
		return ResolveForkResult{}, err
	}
	if err := applyLineagePlanScratch(scratch, scope, &stats, plan, nowNs); err != nil {
		return ResolveForkResult{}, err
	}
	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return ResolveForkResult{}, err
	}

	for _, dk := range plan.DeleteDecls {
		if req.Action == lineage.ResolveForkRetireOther && !slices.Contains(req.RetireBranchIDs, dk.SuccID) {
			continue
		}
		if err := deleteAssocScratch(scratch, scope, dk.SuccID, codec.RelSupersedes, dk.PredID); err != nil {
			return ResolveForkResult{}, err
		}
		prov := codec.ProvenanceRecord{
			Event:        "fork_decl_withdrawn",
			LineageID:    req.LineageID,
			PredID:       dk.PredID,
			SuccID:       dk.SuccID,
			Actor:        grant.Principal(),
			RecordedAtNs: nowNs,
			Detail:       string(req.Action),
		}
		if err := appendProvenance(scratch, scope, dk.PredID, prov); err != nil {
			return ResolveForkResult{}, err
		}
		if dk.SuccID != dk.PredID {
			if err := appendProvenance(scratch, scope, dk.SuccID, prov); err != nil {
				return ResolveForkResult{}, err
			}
			note := string(req.Action) + " at " + ulid.ULID(dk.PredID).String() + ", kept " + ulid.ULID(req.KeepBranchID).String()
			if err := appendProvenance(scratch, scope, dk.SuccID, codec.ProvenanceRecord{Event: "resolve-fork", Detail: note, RecordedAtNs: nowNs, LineageID: req.LineageID, Actor: grant.Principal()}); err != nil {
				return ResolveForkResult{}, err
			}
		}
	}

	var headRev uint64
	if len(plan.PutHeads) > 0 {
		headRev = plan.PutHeads[0].HeadRev
	}
	return ResolveForkResult{
		LineageID: plan.LineageID,
		HeadRev:   headRev,
	}, nil
}

func (s *Store) execClaimEnrichment(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedClaimEnrichment, nowNs int64) (ClaimEnrichmentResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.id)
	if err != nil {
		return ClaimEnrichmentResult{}, err
	}
	if !found {
		return ClaimEnrichmentResult{}, ErrNotFound
	}
	if hdr.State.IsRetired() {
		return ClaimEnrichmentResult{}, ErrConflict
	}
	if cmd.hasExpectedInputRev && hdr.InputRev != cmd.expectedInputRev {
		return ClaimEnrichmentResult{}, ErrConflict
	}
	if s.roleFence.Role != RoleStandalone {
		if cmd.expectedTerm == 0 || cmd.expectedTerm != s.roleFence.Term {
			return ClaimEnrichmentResult{}, ErrConflict
		}
	} else if cmd.expectedTerm != 0 && cmd.expectedTerm != s.roleFence.Term {
		return ClaimEnrichmentResult{}, ErrConflict
	}

	jobKey := prefix.WorkJobKey(scope, cmd.id, cmd.stage, cmd.spaceID, hdr.InputRev)
	var prevDueKey []byte
	if raw, ok, err := scratch.Get(jobKey); err != nil {
		return ClaimEnrichmentResult{}, err
	} else if ok {
		prevJob, err := codec.DecodeWorkJob(raw)
		if err != nil {
			return ClaimEnrichmentResult{}, err
		}
		if cmd.providerGen < prevJob.ProviderGen {
			return ClaimEnrichmentResult{}, ErrConflict
		}
		if cmd.expectedTerm < prevJob.LeaderTerm {
			return ClaimEnrichmentResult{}, ErrConflict
		}
		if cmd.providerGen == prevJob.ProviderGen && cmd.expectedTerm == prevJob.LeaderTerm {
			if cmd.claimToken == prevJob.ClaimToken {
				return ClaimEnrichmentResult{
					ID:          cmd.id,
					Stage:       cmd.stage,
					InputRev:    hdr.InputRev,
					ClaimToken:  prevJob.ClaimToken,
					ProviderGen: prevJob.ProviderGen,
					LeaderTerm:  prevJob.LeaderTerm,
				}, nil
			}
			return ClaimEnrichmentResult{}, ErrConflict
		}
		if cmd.claimToken == prevJob.ClaimToken {
			return ClaimEnrichmentResult{}, ErrConflict
		}
		prevDueKey = prefix.WorkDueIdxKey(scope, prevJob.DueAtNs, prevJob.Stage, prevJob.SpaceID, prevJob.EngramID, prevJob.InputRev)
	}

	digestKey := prefix.DigestStateKey(scope, cmd.id, cmd.stage, cmd.spaceID)
	if raw, ok, err := scratch.Get(digestKey); err != nil {
		return ClaimEnrichmentResult{}, err
	} else if ok {
		prevDS, err := codec.DecodeDigestState(raw)
		if err != nil {
			return ClaimEnrichmentResult{}, err
		}
		if digestStateRejectsClaim(prevDS, hdr.InputRev, cmd.providerGen, cmd.expectedTerm, cmd.claimToken) {
			return ClaimEnrichmentResult{}, ErrConflict
		}
	}

	dueAtNs := cmd.dueAtNs
	if dueAtNs == 0 {
		dueAtNs = nowNs
	}
	job := codec.WorkJob{
		Stage:       cmd.stage,
		SpaceID:     cmd.spaceID,
		EngramID:    cmd.id,
		InputRev:    hdr.InputRev,
		ClaimToken:  cmd.claimToken,
		ProviderGen: cmd.providerGen,
		LeaderTerm:  cmd.expectedTerm,
		ClaimedAtNs: nowNs,
		DueAtNs:     dueAtNs,
	}
	enc, err := codec.EncodeWorkJob(job)
	if err != nil {
		return ClaimEnrichmentResult{}, err
	}
	if prevDueKey != nil {
		scratch.Delete(prevDueKey)
	}
	scratch.Set(jobKey, enc)
	scratch.Set(prefix.WorkDueIdxKey(scope, job.DueAtNs, job.Stage, job.SpaceID, job.EngramID, job.InputRev), codec.EncodeMarker())
	return ClaimEnrichmentResult{
		ID:          cmd.id,
		Stage:       cmd.stage,
		InputRev:    hdr.InputRev,
		ClaimToken:  cmd.claimToken,
		ProviderGen: cmd.providerGen,
		LeaderTerm:  cmd.expectedTerm,
	}, nil
}

func (s *Store) execApplyEnrichment(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedApplyEnrichment, nowNs int64) (ApplyEnrichmentResult, error) {
	hasWorkerMeta := cmd.providerGen > 0 || cmd.claimToken != "" || cmd.expectedTerm > 0
	if !cmd.isWorker && hasWorkerMeta {
		return ApplyEnrichmentResult{}, ErrInvalidRequest
	}

	hdr, found, err := readHeaderScratch(scratch, scope, cmd.id)
	if err != nil {
		return ApplyEnrichmentResult{}, err
	}
	if !found || hdr.State.IsRetired() {
		return ApplyEnrichmentResult{
			ID:      cmd.id,
			Applied: false,
			Outcome: "superseded_deleted",
		}, nil
	}
	if cmd.hasExpectedInputRev && hdr.InputRev != cmd.expectedInputRev {
		return ApplyEnrichmentResult{}, ErrConflict
	}
	if cmd.hasExpectedUpdatedAtNs && (!hdr.HasUpdatedAt() || hdr.UpdatedAtNs != cmd.expectedUpdatedAtNs) {
		return ApplyEnrichmentResult{}, ErrConflict
	}

	digestKey := prefix.DigestStateKey(scope, cmd.id, cmd.stage, cmd.spaceID)
	var prevDS codec.DigestState
	var prevDSFound bool
	if raw, ok, err := scratch.Get(digestKey); err != nil {
		return ApplyEnrichmentResult{}, err
	} else if ok {
		prevDS, err = codec.DecodeDigestState(raw)
		if err != nil {
			return ApplyEnrichmentResult{}, err
		}
		prevDSFound = true
	}
	if cmd.hasExpectedStageRev && prevDS.StageRev != cmd.expectedStageRev {
		return ApplyEnrichmentResult{}, ErrConflict
	}

	jobKey := prefix.WorkJobKey(scope, cmd.id, cmd.stage, cmd.spaceID, hdr.InputRev)
	var activeJob codec.WorkJob
	var hasJob bool
	if raw, ok, err := scratch.Get(jobKey); err != nil {
		return ApplyEnrichmentResult{}, err
	} else if ok {
		activeJob, err = codec.DecodeWorkJob(raw)
		if err != nil {
			return ApplyEnrichmentResult{}, err
		}
		hasJob = true
	}

	editedFields := cmd.editedFieldMask()

	if cmd.isWorker {
		if !cmd.hasExpectedInputRev {
			return ApplyEnrichmentResult{}, ErrInvalidRequest
		}
		if cmd.providerGen == 0 || cmd.claimToken == "" {
			return ApplyEnrichmentResult{}, ErrInvalidRequest
		}
		if s.roleFence.Role != RoleStandalone {
			if cmd.expectedTerm == 0 || cmd.expectedTerm != s.roleFence.Term {
				return ApplyEnrichmentResult{}, ErrConflict
			}
		} else if cmd.expectedTerm != 0 && cmd.expectedTerm != s.roleFence.Term {
			return ApplyEnrichmentResult{}, ErrConflict
		}
		if !hasJob {
			return ApplyEnrichmentResult{}, ErrConflict
		}
		if activeJob.ClaimToken != cmd.claimToken || activeJob.ProviderGen != cmd.providerGen || activeJob.LeaderTerm != cmd.expectedTerm {
			return ApplyEnrichmentResult{}, ErrConflict
		}
		if activeJob.InvalidatedFields&editedFields != 0 {
			return ApplyEnrichmentResult{}, ErrConflict
		}
		if prevDSFound {
			if prevDS.Status == codec.DigestStatusApplied && prevDS.InputRev == hdr.InputRev {
				if cmd.providerGen < prevDS.ProviderGen {
					return ApplyEnrichmentResult{}, ErrConflict
				}
				if prevDS.LeaderTerm > 0 && cmd.expectedTerm < prevDS.LeaderTerm {
					return ApplyEnrichmentResult{}, ErrConflict
				}
			}
			if prevDS.FencedInputRev == hdr.InputRev {
				if cmd.providerGen < prevDS.FencedProviderGen {
					return ApplyEnrichmentResult{}, ErrConflict
				}
				if prevDS.FencedLeaderTerm > 0 && cmd.expectedTerm < prevDS.FencedLeaderTerm {
					return ApplyEnrichmentResult{}, ErrConflict
				}
			}
		}
	}

	oldTags := hdr.Tags
	tagsChanged := false
	if cmd.hasSummary {
		hdr.Summary = cmd.summary
	}
	if cmd.hasKeyPoints {
		hdr.KeyPoints = cloneStrings(cmd.keyPoints)
	}
	if cmd.hasTags {
		hdr.Tags = cloneStrings(cmd.tags)
		tagsChanged = true
	}
	if cmd.hasMemoryType {
		hdr.MemoryType = cmd.memoryType
	}
	if cmd.hasTypeLabel {
		hdr.TypeLabel = cmd.typeLabel
	}
	hdr.RecordRev++
	hdr.SetUpdatedAt(nowNs)

	if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
		return ApplyEnrichmentResult{}, err
	}

	nextStageRev := prevDS.StageRev + 1
	providerGen := cmd.providerGen
	leaderTerm := cmd.expectedTerm
	claimToken := cmd.claimToken
	if !cmd.isWorker && prevDSFound && prevDS.Status == codec.DigestStatusApplied && prevDS.InputRev == hdr.InputRev {
		providerGen = prevDS.ProviderGen
		leaderTerm = prevDS.LeaderTerm
		claimToken = prevDS.ClaimToken
	}
	nextDS := codec.DigestState{
		Stage:       cmd.stage,
		InputRev:    hdr.InputRev,
		StageRev:    nextStageRev,
		Status:      codec.DigestStatusApplied,
		UpdatedAtNs: nowNs,
		ProviderGen: providerGen,
		ClaimToken:  claimToken,
		LeaderTerm:  leaderTerm,
	}
	if prevDSFound && prevDS.FencedInputRev >= hdr.InputRev {
		nextDS.FencedInputRev = prevDS.FencedInputRev
		nextDS.FencedProviderGen = prevDS.FencedProviderGen
		nextDS.FencedLeaderTerm = prevDS.FencedLeaderTerm
		nextDS.FencedClaimToken = prevDS.FencedClaimToken
	}
	encDigest, err := codec.EncodeDigestState(nextDS)
	if err != nil {
		return ApplyEnrichmentResult{}, err
	}
	scratch.Set(digestKey, encDigest)
	if cmd.isWorker {
		if err := retireWorkJobsForEngramStageSpaceScratch(scratch, scope, cmd.id, cmd.stage, cmd.spaceID, nowNs, false); err != nil {
			return ApplyEnrichmentResult{}, err
		}
	} else {
		if err := retireWorkJobsForEngramStageScratch(scratch, scope, cmd.id, cmd.stage, nowNs, true); err != nil {
			return ApplyEnrichmentResult{}, err
		}
	}
	if editedFields != 0 {
		if err := invalidateWorkJobFieldsForEngramScratch(scratch, scope, cmd.id, editedFields); err != nil {
			return ApplyEnrichmentResult{}, err
		}
	}

	if tagsChanged {
		updateTagIndexesScratch(scratch, scope, hdr.ID, oldTags, hdr.Tags)
		if err := rebuildFTSScratch(scratch, scope, hdr); err != nil {
			return ApplyEnrichmentResult{}, err
		}
	}

	if len(cmd.entities) > 0 {
		createdNs := nowNs
		if hdr.HasCreatedAt() {
			createdNs = hdr.CreatedAtNs
		}
		if err := addEntitiesScratch(scratch, scope, hdr.ID, createdNs, nowNs, cmd.entities); err != nil {
			return ApplyEnrichmentResult{}, err
		}
	}
	if len(cmd.relationships) > 0 {
		if err := addRelationshipsScratch(scratch, scope, hdr.ID, nowNs, cmd.relationships); err != nil {
			return ApplyEnrichmentResult{}, err
		}
	}

	return ApplyEnrichmentResult{
		ID:       hdr.ID,
		Applied:  true,
		Outcome:  "applied",
		StageRev: nextStageRev,
	}, nil
}

func (s *Store) execRegisterSpace(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedRegisterSpace) (RegisterSpaceResult, error) {
	if cmd.spec.Dim == 0 || cmd.spaceID != cmd.spec.SpaceID() {
		return RegisterSpaceResult{}, ErrInvalidRequest
	}
	specKey := prefix.SpaceSpecKey(scope, cmd.spaceID)
	if raw, found, err := scratch.Get(specKey); err != nil {
		return RegisterSpaceResult{}, err
	} else if found {
		existing, err := codec.DecodeSpaceSpec(raw)
		if err != nil {
			return RegisterSpaceResult{}, err
		}
		if existing.Dim != cmd.spec.Dim {
			return RegisterSpaceResult{}, ErrDimensionMismatch
		}
		if existing == cmd.spec {
			return RegisterSpaceResult{SpaceID: cmd.spaceID, Dim: existing.Dim}, nil
		}
		if !existing.IsDimensionStub() {
			return RegisterSpaceResult{}, ErrConflict
		}
	}
	enc, err := codec.EncodeSpaceSpec(cmd.spec)
	if err != nil {
		return RegisterSpaceResult{}, err
	}
	scratch.Set(specKey, enc)
	return RegisterSpaceResult{SpaceID: cmd.spaceID, Dim: cmd.spec.Dim}, nil
}

func (s *Store) execPutVector(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedPutVector) (PutVectorResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.id)
	if err != nil {
		return PutVectorResult{}, err
	}
	if !found {
		return PutVectorResult{}, ErrNotFound
	}
	if cmd.vector.Origin == codec.VectorOriginGenerated {
		if cmd.vector.InputRev == 0 || cmd.vector.InputRev != hdr.InputRev {
			return PutVectorResult{}, ErrConflict
		}
		if raw, exists, err := scratch.Get(prefix.VectorKey(scope, cmd.spaceID, cmd.id)); err != nil {
			return PutVectorResult{}, err
		} else if exists {
			existing, err := codec.DecodeVector(raw)
			if err != nil {
				return PutVectorResult{}, err
			}
			if existing.Origin == codec.VectorOriginCaller && existing.InputRev == hdr.InputRev {
				return PutVectorResult{}, ErrCallerVectorProtected
			}
		}
	} else if cmd.vector.InputRev != 0 && cmd.vector.InputRev != hdr.InputRev {
		return PutVectorResult{}, ErrConflict
	}
	vec := cmd.vector
	vec.InputRev = hdr.InputRev
	vec.VectorSeq = s.nextVectorSeq()
	if err := writeVectorScratch(scratch, scope, cmd.spaceID, cmd.id, vec); err != nil {
		return PutVectorResult{}, err
	}
	return PutVectorResult{
		ID:        cmd.id,
		SpaceID:   cmd.spaceID,
		VectorSeq: vec.VectorSeq,
	}, nil
}

func (s *Store) execClearVault(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedClearVault) (ClearVaultResult, error) {
	byIDKey := prefix.GlobalVaultNameByIDKey(scope.DatasetID, scope.VaultID)
	raw, found, err := scratch.Get(byIDKey)
	if err != nil {
		return ClearVaultResult{}, err
	}
	if !found {
		return ClearVaultResult{}, ErrVaultNotFound
	}
	reg, err := codec.DecodeVaultRegistration(raw)
	if err != nil {
		return ClearVaultResult{}, err
	}

	clearScope(scratch, scope)

	reg.IncarnationID = cmd.newIncarnationID
	reg.Rev++
	encReg, err := codec.EncodeVaultRegistration(reg)
	if err != nil {
		return ClearVaultResult{}, err
	}
	scratch.Set(prefix.GlobalVaultByNameKey(scope.DatasetID, reg.Name), encReg)
	scratch.Set(byIDKey, encReg)
	scratch.newIncarnations[scope.VaultID] = cmd.newIncarnationID

	newScope := prefix.Scope{
		DatasetID:     scope.DatasetID,
		VaultID:       scope.VaultID,
		IncarnationID: cmd.newIncarnationID,
	}
	encStats, err := codec.EncodeVaultStats(codec.VaultStats{FTSVersion: 1})
	if err != nil {
		return ClearVaultResult{}, err
	}
	scratch.Set(prefix.VaultStatsKey(newScope), encStats)

	return ClearVaultResult{
		VaultID:          scope.VaultID,
		OldIncarnationID: scope.IncarnationID,
		NewIncarnationID: cmd.newIncarnationID,
	}, nil
}

func (s *Store) execSetLease(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedSetLease) (struct{}, error) {
	if _, found, err := readHeaderScratch(scratch, scope, cmd.id); err != nil {
		return struct{}{}, err
	} else if !found {
		return struct{}{}, ErrNotFound
	}
	enc, err := codec.EncodeAdvisoryLease(cmd.lease)
	if err != nil {
		return struct{}{}, err
	}
	scratch.Set(prefix.AdvisoryLeaseKey(scope, cmd.id), enc)
	return struct{}{}, nil
}

func (s *Store) execClearLease(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedClearLease) (struct{}, error) {
	scratch.Delete(prefix.AdvisoryLeaseKey(scope, cmd.id))
	return struct{}{}, nil
}

func (s *Store) execSeedLegacyConflict(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedSeedLegacyConflict, nowNs int64) (ResolveForkResult, error) {
	var zeroID [16]byte
	if cmd.lineageID == zeroID || len(cmd.decls) == 0 || len(cmd.memberOrder) == 0 {
		return ResolveForkResult{}, ErrInvalidRequest
	}
	if _, exists, err := scratch.Get(prefix.LineageHeadKey(scope, cmd.lineageID)); err != nil {
		return ResolveForkResult{}, err
	} else if exists {
		return ResolveForkResult{}, ErrConflict
	}
	if _, exists, err := scratch.Get(prefix.LineageConflictKey(scope, cmd.lineageID)); err != nil {
		return ResolveForkResult{}, err
	} else if exists {
		return ResolveForkResult{}, ErrConflict
	}

	memberHeaders := make(map[[16]byte]*codec.HeaderV2, len(cmd.memberOrder))
	for _, mid := range cmd.memberOrder {
		if mid == zeroID {
			return ResolveForkResult{}, ErrInvalidRequest
		}
		if _, dup := memberHeaders[mid]; dup {
			return ResolveForkResult{}, ErrInvalidRequest
		}
		hdr, found, err := readHeaderScratch(scratch, scope, mid)
		if err != nil {
			return ResolveForkResult{}, err
		}
		if !found {
			return ResolveForkResult{}, ErrNotFound
		}
		if hdr.LineageID != zeroID && hdr.LineageID != cmd.lineageID {
			return ResolveForkResult{}, ErrConflict
		}
		memberHeaders[mid] = hdr
	}

	for _, d := range cmd.decls {
		if d.PredID == zeroID || d.SuccID == zeroID || d.PredID == d.SuccID {
			return ResolveForkResult{}, ErrInvalidRequest
		}
		if _, ok := memberHeaders[d.PredID]; !ok {
			return ResolveForkResult{}, ErrDanglingEndpoint
		}
		if _, ok := memberHeaders[d.SuccID]; !ok {
			return ResolveForkResult{}, ErrDanglingEndpoint
		}
	}
	if cmd.conflict.ForkPointID != zeroID {
		if _, ok := memberHeaders[cmd.conflict.ForkPointID]; !ok {
			return ResolveForkResult{}, ErrDanglingEndpoint
		}
	}
	for _, bid := range cmd.conflict.BranchIDs {
		if _, ok := memberHeaders[bid]; !ok {
			return ResolveForkResult{}, ErrDanglingEndpoint
		}
	}

	parentsByNode := make(map[[16]byte][][16]byte)
	for _, d := range cmd.decls {
		d.LineageID = cmd.lineageID
		enc, err := codec.EncodeSupersedeDecl(d)
		if err != nil {
			return ResolveForkResult{}, err
		}
		scratch.Set(prefix.SupersedeDeclKey(scope, d.PredID, d.SuccID), enc)
		if err := writeAssocScratch(scratch, scope, d.SuccID, d.PredID, codec.AssocEdge{
			RelType:          codec.RelSupersedes,
			Weight:           1.0,
			Confidence:       1.0,
			PeakWeight:       1.0,
			TimePresenceMask: codec.AssocTimeCreated,
			CreatedAtNs:      nowNs,
		}); err != nil {
			return ResolveForkResult{}, err
		}
		parentsByNode[d.SuccID] = append(parentsByNode[d.SuccID], d.PredID)
	}

	for i, mid := range cmd.memberOrder {
		hdr := memberHeaders[mid]
		hdr.LineageID = cmd.lineageID
		hdr.RecordRev++
		if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
			return ResolveForkResult{}, err
		}
		encMem, err := codec.EncodeLineageMember(codec.LineageMember{
			LineageID: cmd.lineageID,
			Order:     uint64(i),
			MemberRev: 1,
		})
		if err != nil {
			return ResolveForkResult{}, err
		}
		scratch.Set(prefix.LineageMemberKey(scope, mid), encMem)
		fromNs, hasFrom := hdr.EffectiveValidFromNs()
		encPath, err := codec.EncodeLineagePath(codec.LineagePath{
			ParentIDs:     parentsByNode[mid],
			HasValidFrom:  hasFrom,
			ValidFromNs:   fromNs,
			HasValidUntil: hdr.HasValidUntil(),
			ValidUntilNs:  hdr.ValidUntilNs,
			State:         hdr.State,
		})
		if err != nil {
			return ResolveForkResult{}, err
		}
		scratch.Set(prefix.LineagePathKey(scope, cmd.lineageID, uint64(i), mid), encPath)
	}

	encHead, err := codec.EncodeLineageHead(codec.LineageHead{
		LineageID:     cmd.lineageID,
		CanonicalHead: cmd.conflict.ForkPointID,
		HeadRev:       1,
		State:         codec.LineageStateConflicted,
		MemberCount:   uint64(len(cmd.memberOrder)),
		NextOrder:     uint64(len(cmd.memberOrder)),
	})
	if err != nil {
		return ResolveForkResult{}, err
	}
	scratch.Set(prefix.LineageHeadKey(scope, cmd.lineageID), encHead)

	conflict := cmd.conflict
	conflict.Rev = 1
	if conflict.DetectedAtNs == 0 {
		conflict.DetectedAtNs = nowNs
	}
	encConf, err := codec.EncodeLineageConflict(conflict)
	if err != nil {
		return ResolveForkResult{}, err
	}
	scratch.Set(prefix.LineageConflictKey(scope, cmd.lineageID), encConf)

	return ResolveForkResult{LineageID: cmd.lineageID, HeadRev: 1}, nil
}

func buildGate(fvp frozenViewPolicy, leases lineage.LeaseLookup, nowNs int64) *lineage.VisibilityGate {
	var pol lineage.ViewPolicy
	if fvp.present {
		pol.NowNs = fvp.nowNs
		if fvp.hasAsOf {
			asOf := fvp.asOfNs
			pol.AsOfNs = &asOf
		}
		pol.IncludeInvalid = fvp.includeInvalid
		pol.ExcludeUntrusted = fvp.excludeUntrusted
		pol.IncludeLeased = fvp.includeLeased
		pol.CallerOwner = fvp.callerOwner
	}
	if pol.NowNs == 0 {
		pol.NowNs = nowNs
	}
	return lineage.NewVisibilityGate(pol, leases)
}

func applyLineagePlanScratch(scratch *cmdScratch, scope prefix.Scope, stats *codec.VaultStats, plan lineage.Plan, nowNs int64) error {
	for _, dk := range plan.DeleteDecls {
		scratch.Delete(prefix.SupersedeDeclKey(scope, dk.PredID, dk.SuccID))
	}
	for _, pk := range plan.DeletePaths {
		scratch.Delete(prefix.LineagePathKey(scope, pk.LineageID, pk.Order, pk.MemberID))
	}
	for _, mid := range plan.DeleteMembers {
		scratch.Delete(prefix.LineageMemberKey(scope, mid))
	}
	for _, lid := range plan.DeleteHeads {
		scratch.Delete(prefix.LineageHeadKey(scope, lid))
	}
	if plan.DeleteConflict != nil {
		scratch.Delete(prefix.LineageConflictKey(scope, *plan.DeleteConflict))
	}

	for _, patch := range plan.HeaderPatches {
		hdr, found, err := readHeaderScratch(scratch, scope, patch.ID)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		wasRetired := hdr.State.IsRetired()
		oldState := hdr.State
		wasEligible := eligibleForFTS(hdr)
		if patch.SetLineageID {
			hdr.LineageID = patch.LineageID
		}
		if patch.StampValidUntil && !hdr.HasValidUntil() {
			hdr.SetValidUntil(patch.ValidUntilNs)
		}
		if patch.SoftDelete {
			hdr.State = codec.StateSoftDeleted
			hdr.SetDeletedAt(patch.DeletedAtNs)
		}
		if err := reconcileFTSScratch(scratch, scope, hdr, wasEligible); err != nil {
			return err
		}
		hdr.RecordRev++
		if patch.SoftDelete {
			hdr.SetUpdatedAt(nowNs)
		}
		if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
			return err
		}
		if oldState != hdr.State {
			scratch.Delete(prefix.StateIdxKey(scope, byte(oldState), hdr.ID))
			scratch.Set(prefix.StateIdxKey(scope, byte(hdr.State), hdr.ID), codec.EncodeMarker())
		}
		if !wasRetired && hdr.State.IsRetired() {
			stats.Retired++
			if err := setRetiredBitScratch(scratch, scope, hdr.DenseOrdinal, true); err != nil {
				return err
			}
		}
		if patch.SoftDelete {
			if err := retireWorkJobsForEngramScratch(scratch, scope, hdr.ID, nowNs, true); err != nil {
				return err
			}
		}
	}

	for _, d := range plan.PutDecls {
		enc, err := codec.EncodeSupersedeDecl(d)
		if err != nil {
			return err
		}
		scratch.Set(prefix.SupersedeDeclKey(scope, d.PredID, d.SuccID), enc)
	}
	for _, m := range plan.PutMembers {
		enc, err := codec.EncodeLineageMember(m.Member)
		if err != nil {
			return err
		}
		scratch.Set(prefix.LineageMemberKey(scope, m.MemberID), enc)
	}
	for _, p := range plan.PutPaths {
		enc, err := codec.EncodeLineagePath(p.Path)
		if err != nil {
			return err
		}
		scratch.Set(prefix.LineagePathKey(scope, p.LineageID, p.Order, p.MemberID), enc)
	}
	for _, h := range plan.PutHeads {
		if slices.Contains(plan.Cycles, h.LineageID) {
			raw, err := codec.EncodeLineageConflict(codec.LineageConflict{LineageID: h.LineageID, Kind: codec.ConflictCycle, Rev: h.HeadRev, ForkPointID: h.CanonicalHead, DetectedAtNs: nowNs})
			if err != nil {
				return err
			}
			scratch.Set(prefix.LineageConflictKey(scope, h.LineageID), raw)
		}
		enc, err := codec.EncodeLineageHead(h)
		if err != nil {
			return err
		}
		scratch.Set(prefix.LineageHeadKey(scope, h.LineageID), enc)
	}
	return nil
}

func syncLineagePathHeaderScratch(scratch *cmdScratch, scope prefix.Scope, hdr *codec.HeaderV2) error {
	var zeroID [16]byte
	if hdr.LineageID == zeroID {
		return nil
	}
	rawMem, found, err := scratch.Get(prefix.LineageMemberKey(scope, hdr.ID))
	if err != nil || !found {
		return err
	}
	mem, err := codec.DecodeLineageMember(rawMem)
	if err != nil {
		return err
	}
	pathKey := prefix.LineagePathKey(scope, mem.LineageID, mem.Order, hdr.ID)
	rawPath, ok, err := scratch.Get(pathKey)
	if err != nil || !ok {
		return err
	}
	p, err := codec.DecodeLineagePath(rawPath)
	if err != nil {
		return err
	}
	fromNs, hasFrom := hdr.EffectiveValidFromNs()
	p.HasValidFrom = hasFrom
	p.ValidFromNs = fromNs
	p.HasValidUntil = hdr.HasValidUntil()
	p.ValidUntilNs = hdr.ValidUntilNs
	p.State = hdr.State
	enc, err := codec.EncodeLineagePath(p)
	if err != nil {
		return err
	}
	scratch.Set(pathKey, enc)
	return nil
}

func checkFreshIdentityScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte) error {
	if _, fenced, err := scratch.Get(prefix.HardDeleteFenceKey(scope, id)); err != nil {
		return err
	} else if fenced {
		return ErrConflict
	}
	if _, exists, err := readHeaderScratch(scratch, scope, id); err != nil {
		return err
	} else if exists {
		return ErrConflict
	}
	return nil
}

func readHeaderScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte) (*codec.HeaderV2, bool, error) {
	raw, found, err := scratch.Get(prefix.HeaderV2Key(scope, id))
	if err != nil || !found {
		return nil, found, err
	}
	h, err := codec.DecodeHeaderV2(raw)
	return h, true, err
}

func relevanceKey(s prefix.Scope, h *codec.HeaderV2) []byte {
	bucket := 9 - min(9, max(0, int(float64(h.Relevance)*10)))
	return prefix.RelevanceBucketIdxKey(s, byte(bucket), h.ID)
}

func indexMemoryHeaderScratch(scratch *cmdScratch, s prefix.Scope, h *codec.HeaderV2) error {
	ord, err := codec.EncodeDenseOrdinal(h.DenseOrdinal)
	if err != nil {
		return err
	}
	scratch.Set(prefix.DenseOrdinalKey(s, h.ID), ord)
	marker := codec.EncodeMarker()
	scratch.Set(prefix.StateIdxKey(s, byte(h.State), h.ID), marker)
	if h.HasCreatedAt() {
		scratch.Set(prefix.CreatedIdxKey(s, h.CreatedAtNs, h.ID), marker)
	}
	if h.HasLastAccess() {
		scratch.Set(prefix.LastAccessIdxKey(s, h.LastAccessNs, h.ID), marker)
	}
	if h.CreatedBy != "" {
		scratch.Set(prefix.CreatorIdxKey(s, h.CreatedBy, h.ID), marker)
	}
	scratch.Set(relevanceKey(s, h), marker)
	updateTagIndexesScratch(scratch, s, h.ID, nil, h.Tags)
	return nil
}

func writeHeaderScratch(scratch *cmdScratch, scope prefix.Scope, hdr *codec.HeaderV2) error {
	enc, err := codec.EncodeHeaderV2(hdr)
	if err != nil {
		return err
	}
	scratch.Set(prefix.HeaderV2Key(scope, hdr.ID), enc)
	return updateSpaceObligation(scratch, scope, hdr.ID)
}

func readVaultStatsScratch(scratch *cmdScratch, scope prefix.Scope) (codec.VaultStats, error) {
	raw, found, err := scratch.Get(prefix.VaultStatsKey(scope))
	if err != nil {
		return codec.VaultStats{}, err
	}
	if !found {
		return codec.VaultStats{FTSVersion: 1}, nil
	}
	return codec.DecodeVaultStats(raw)
}

func writeVaultStatsScratch(scratch *cmdScratch, scope prefix.Scope, stats codec.VaultStats) error {
	enc, err := codec.EncodeVaultStats(stats)
	if err != nil {
		return err
	}
	scratch.Set(prefix.VaultStatsKey(scope), enc)
	return nil
}

func setRetiredBitScratch(scratch *cmdScratch, scope prefix.Scope, ordinal uint64, retired bool) error {
	pageIdx, bit := codec.RetiredPageAndBit(ordinal)
	key := prefix.RetiredBitmapPageKey(scope, pageIdx)
	var page codec.RetiredBitmapPage
	raw, found, err := scratch.Get(key)
	if err != nil {
		return err
	}
	if found {
		page, err = codec.DecodeRetiredBitmapPage(raw)
		if err != nil {
			return err
		}
	}
	if retired {
		page.Set(bit)
	} else {
		page.Clear(bit)
	}
	rpk := retiredPageKey{Scope: scope, Page: pageIdx}
	if page.IsEmpty() {
		scratch.Delete(key)
		scratch.dirtyRetiredPages[rpk] = nil
		return nil
	}
	enc, err := codec.EncodeRetiredBitmapPage(page)
	if err != nil {
		return err
	}
	scratch.Set(key, enc)
	cp := page
	scratch.dirtyRetiredPages[rpk] = &cp
	return nil
}

func writeReceiptIfNeeded(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedRemember, id [16]byte, nowNs int64) error {
	if !cmd.hasOpID {
		return nil
	}
	rec := codec.IdempotencyReceipt{
		EngramID:    id,
		CreatedAtNs: nowNs,
	}
	if cmd.opTTLNs > 0 {
		rec.HasExpiry = true
		if nowNs > math.MaxInt64-cmd.opTTLNs {
			rec.ExpiresAtNs = math.MaxInt64
		} else {
			rec.ExpiresAtNs = nowNs + cmd.opTTLNs
		}
	}
	enc, err := codec.EncodeIdempotencyReceipt(rec)
	if err != nil {
		return err
	}
	scratch.Set(prefix.IdempotencyReceiptKey(scope, cmd.opIDHash), enc)
	return nil
}

func updateTagIndexesScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, oldTags, newTags []string) {
	oldSet := make(map[string]struct{}, len(oldTags))
	for _, t := range oldTags {
		oldSet[t] = struct{}{}
	}
	newSet := make(map[string]struct{}, len(newTags))
	for _, t := range newTags {
		newSet[t] = struct{}{}
	}
	marker := codec.EncodeMarker()
	for t := range oldSet {
		if _, ok := newSet[t]; ok {
			continue
		}
		scratch.Delete(prefix.TagExactIdxKey(scope, t, id))
		if k, v, ok := splitKVTag(t); ok {
			scratch.Delete(prefix.RawTagRangeIdxKey(scope, k, v, id))
		}
	}
	for t := range newSet {
		if _, ok := oldSet[t]; ok {
			continue
		}
		scratch.Set(prefix.TagExactIdxKey(scope, t, id), marker)
		if k, v, ok := splitKVTag(t); ok {
			scratch.Set(prefix.RawTagRangeIdxKey(scope, k, v, id), marker)
		}
	}
}

func splitKVTag(tag string) (string, string, bool) {
	idx := strings.IndexByte(tag, ':')
	if idx <= 0 {
		return "", "", false
	}
	return tag[:idx], tag[idx+1:], true
}

func writeAssocScratch(scratch *cmdScratch, scope prefix.Scope, src, dst [16]byte, edge codec.AssocEdge) error {
	authKey := prefix.AssocEdgeKey(scope, src, uint16(edge.RelType), dst)
	if oldRaw, found, err := scratch.Get(authKey); err != nil {
		return err
	} else if found {
		oldEdge, err := codec.DecodeAssocEdge(oldRaw)
		if err != nil {
			return err
		}
		scratch.Delete(prefix.AssocFwdSortedKey(scope, src, oldEdge.Weight, uint16(oldEdge.RelType), dst))
		scratch.Delete(prefix.AssocRevSortedKey(scope, dst, oldEdge.Weight, uint16(oldEdge.RelType), src))
	}
	enc, err := codec.EncodeAssocEdge(edge)
	if err != nil {
		return err
	}
	scratch.Set(authKey, enc)
	scratch.Set(prefix.AssocFwdSortedKey(scope, src, edge.Weight, uint16(edge.RelType), dst), enc)
	scratch.Set(prefix.AssocRevSortedKey(scope, dst, edge.Weight, uint16(edge.RelType), src), enc)
	return nil
}

func deleteAssocScratch(scratch *cmdScratch, scope prefix.Scope, src [16]byte, relType codec.RelType, dst [16]byte) error {
	authKey := prefix.AssocEdgeKey(scope, src, uint16(relType), dst)
	oldRaw, found, err := scratch.Get(authKey)
	if err != nil || !found {
		return err
	}
	oldEdge, err := codec.DecodeAssocEdge(oldRaw)
	if err != nil {
		return err
	}
	scratch.Delete(authKey)
	scratch.Delete(prefix.AssocFwdSortedKey(scope, src, oldEdge.Weight, uint16(oldEdge.RelType), dst))
	scratch.Delete(prefix.AssocRevSortedKey(scope, dst, oldEdge.Weight, uint16(oldEdge.RelType), src))
	return nil
}

func writeVectorScratch(scratch *cmdScratch, scope prefix.Scope, spaceID [32]byte, id [16]byte, vec codec.Vector) error {
	specKey := prefix.SpaceSpecKey(scope, spaceID)
	if rawSpec, found, err := scratch.Get(specKey); err != nil {
		return err
	} else if found {
		spec, err := codec.DecodeSpaceSpec(rawSpec)
		if err != nil {
			return err
		}
		if spec.Dim != vec.Dim {
			return ErrDimensionMismatch
		}
	} else {
		encSpec, err := codec.EncodeSpaceSpec(codec.SpaceSpec{Dim: vec.Dim})
		if err != nil {
			return err
		}
		scratch.Set(specKey, encSpec)
	}
	encVec, err := codec.EncodeVector(vec)
	if err != nil {
		return err
	}
	scratch.Set(prefix.VectorKey(scope, spaceID, id), encVec)
	encDelta, err := codec.EncodeChangedVectorDelta(codec.ChangedVectorDelta{
		VectorSeq: vec.VectorSeq,
		Op:        codec.VectorDeltaUpsert,
	})
	if err != nil {
		return err
	}
	scratch.Set(prefix.ChangedVectorDeltaKey(scope, spaceID, id), encDelta)
	encOrd, err := codec.EncodeOrderedVectorDelta(codec.VectorDeltaUpsert)
	if err != nil {
		return err
	}
	scratch.Set(prefix.OrderedVectorDeltaKey(scope, spaceID, vec.VectorSeq, id), encOrd)
	return updateSpaceObligation(scratch, scope, id)
}

func listMentionsScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte) ([]string, error) {
	lo := prefix.EntityMentionEngramPrefix(scope, id)
	kvs, err := scratch.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(kvs))
	for _, kv := range kvs {
		_, _, name, err := prefix.ParseEntityMentionKey(kv.Key)
		if err != nil {
			continue
		}
		out = append(out, name)
	}
	return out, nil
}

func addEntitiesScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, createdNs, nowNs int64, entities []InlineEntityInput) error {
	existingList, err := listMentionsScratch(scratch, scope, id)
	if err != nil {
		return err
	}
	existingSet := make(map[string]bool, len(existingList))
	for _, name := range existingList {
		existingSet[name] = true
	}

	marker := codec.EncodeMarker()
	var newlyAdded []string
	for _, e := range entities {
		if existingSet[e.Name] {
			if e.Explicit {
				if _, err := upsertEntity(scratch, scope, nowNs, e); err != nil {
					return err
				}
			}
			continue
		}
		existingSet[e.Name] = true
		newlyAdded = append(newlyAdded, e.Name)

		scratch.Set(prefix.EntityMentionKey(scope, id, e.Name), marker)
		scratch.Set(prefix.EntityTimelineRevKey(scope, e.Name, createdNs, id), marker)

		entKey := prefix.EntityKey(scope, e.Name)
		var rec codec.EntityRecord
		raw, found, err := scratch.Get(entKey)
		if err != nil {
			return err
		}
		if found {
			rec, err = codec.DecodeEntityRecord(raw)
			if err != nil {
				return err
			}
			if !e.referenceOnly {
				rec.MentionCount++
			}
			rec.LastSeenNs = nowNs
			if e.Explicit || rec.DisplayName == "" {
				if e.displayName != "" {
					rec.DisplayName = e.displayName
				}
			}
			if e.Source != "" && (e.Explicit || rec.Source == "") {
				rec.Source = e.Source
			}
			if e.EntityType != "" && (e.Explicit || rec.EntityType == "") {
				rec.EntityType = e.EntityType
			}
			if e.Confidence > rec.Confidence {
				rec.Confidence = e.Confidence
			}
		} else {
			rec = codec.EntityRecord{DisplayName: e.displayName, State: e.State, Source: e.Source, MergedInto: e.MergedInto,
				Name:         e.Name,
				EntityType:   e.EntityType,
				Confidence:   defaultFloat32(e.Confidence, 1.0),
				MentionCount: 1,
				FirstSeenNs:  nowNs,
				LastSeenNs:   nowNs,
			}
		}
		enc, err := codec.EncodeEntityRecord(rec)
		if err != nil {
			return err
		}
		scratch.Set(entKey, enc)
	}

	if len(newlyAdded) == 0 {
		return nil
	}
	sort.Strings(newlyAdded)
	for i, a := range newlyAdded {
		for _, prev := range existingList {
			if err := incrementCoOccurrenceScratch(scratch, scope, a, prev, nowNs); err != nil {
				return err
			}
		}
		for j := i + 1; j < len(newlyAdded); j++ {
			if err := incrementCoOccurrenceScratch(scratch, scope, a, newlyAdded[j], nowNs); err != nil {
				return err
			}
		}
	}
	return nil
}

func incrementCoOccurrenceScratch(scratch *cmdScratch, scope prefix.Scope, a, b string, nowNs int64) error {
	if a == b {
		return nil
	}
	key := prefix.CoOccurrenceKey(scope, a, b)
	var co codec.CoOccurrence
	raw, found, err := scratch.Get(key)
	if err != nil {
		return err
	}
	if found {
		co, err = codec.DecodeCoOccurrence(raw)
		if err != nil {
			return err
		}
		co.Count++
		co.LastSeenNs = nowNs
	} else {
		co = codec.CoOccurrence{Count: 1, FirstSeenNs: nowNs, LastSeenNs: nowNs}
	}
	enc, err := codec.EncodeCoOccurrence(co)
	if err != nil {
		return err
	}
	scratch.Set(key, enc)
	return nil
}

func decrementCoOccurrenceScratch(scratch *cmdScratch, scope prefix.Scope, a, b string) error {
	if a == b {
		return nil
	}
	key := prefix.CoOccurrenceKey(scope, a, b)
	raw, found, err := scratch.Get(key)
	if err != nil || !found {
		return err
	}
	co, err := codec.DecodeCoOccurrence(raw)
	if err != nil {
		return err
	}
	if co.Count <= 1 {
		scratch.Delete(key)
		return nil
	}
	co.Count--
	enc, err := codec.EncodeCoOccurrence(co)
	if err != nil {
		return err
	}
	scratch.Set(key, enc)
	return nil
}

func addRelationshipsScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, nowNs int64, rels []InlineRelationshipInput) error {
	marker := codec.EncodeMarker()
	for _, r := range rels {
		rec := codec.RelationshipRecord{Source: r.Source,
			From:        r.From,
			Predicate:   r.Predicate,
			To:          r.To,
			Confidence:  defaultFloat32(r.Confidence, 1.0),
			CreatedAtNs: nowNs,
		}
		enc, err := codec.EncodeRelationshipRecord(rec)
		if err != nil {
			return err
		}
		relKey := prefix.RelationshipKey(scope, id, r.From, r.Predicate, r.To)
		scratch.Set(relKey, enc)
		relHash := hashLengthDelimited(r.From, r.Predicate, r.To)
		scratch.Set(prefix.RelEntityRevKey(scope, r.From, id, relHash), marker)
		scratch.Set(prefix.RelEntityRevKey(scope, r.To, id, relHash), marker)
	}
	return nil
}

func removeMentionScratch(scratch *cmdScratch, scope prefix.Scope, hdr *codec.HeaderV2, name string) error {
	scratch.Delete(prefix.EntityMentionKey(scope, hdr.ID, name))
	if hdr.HasCreatedAt() {
		scratch.Delete(prefix.EntityTimelineRevKey(scope, name, hdr.CreatedAtNs, hdr.ID))
	}
	entKey := prefix.EntityKey(scope, name)
	raw, found, err := scratch.Get(entKey)
	if err != nil {
		return err
	}
	if found {
		rec, err := codec.DecodeEntityRecord(raw)
		if err != nil {
			return err
		}
		if rec.MentionCount <= 1 {
			scratch.Delete(entKey)
		} else {
			rec.MentionCount--
			enc, err := codec.EncodeEntityRecord(rec)
			if err != nil {
				return err
			}
			scratch.Set(entKey, enc)
		}
	}
	return nil
}

func removeEntitiesForHardDeleteScratch(scratch *cmdScratch, scope prefix.Scope, hdr *codec.HeaderV2) error {
	mentions, err := listMentionsScratch(scratch, scope, hdr.ID)
	if err != nil {
		return err
	}
	sort.Strings(mentions)
	for _, name := range mentions {
		if err := removeMentionScratch(scratch, scope, hdr, name); err != nil {
			return err
		}
	}
	for i := 0; i < len(mentions); i++ {
		for j := i + 1; j < len(mentions); j++ {
			if err := decrementCoOccurrenceScratch(scratch, scope, mentions[i], mentions[j]); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeRelationshipsForHardDeleteScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte) error {
	lo := prefix.RelationshipEngramPrefix(scope, id)
	kvs, err := scratch.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return err
	}
	for _, kv := range kvs {
		rec, err := codec.DecodeRelationshipRecord(kv.Value)
		if err == nil {
			relHash := hashLengthDelimited(rec.From, rec.Predicate, rec.To)
			scratch.Delete(prefix.RelEntityRevKey(scope, rec.From, id, relHash))
			scratch.Delete(prefix.RelEntityRevKey(scope, rec.To, id, relHash))
		}
		scratch.Delete(kv.Key)
	}
	return nil
}

func cascadeAssociationsForHardDeleteScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte) error {
	fwdLo := prefix.AssocEdgeSrcPrefix(scope, id)
	fwdKVs, err := scratch.ScanRange(fwdLo, prefix.PrefixUpperBound(fwdLo))
	if err != nil {
		return err
	}
	for _, kv := range fwdKVs {
		_, src, relType, dst, err := prefix.ParseAssocEdgeKey(kv.Key)
		if err != nil {
			continue
		}
		edge, err := codec.DecodeAssocEdge(kv.Value)
		if err == nil {
			scratch.Delete(prefix.AssocFwdSortedKey(scope, src, edge.Weight, relType, dst))
			scratch.Delete(prefix.AssocRevSortedKey(scope, dst, edge.Weight, relType, src))
		}
		scratch.Delete(kv.Key)
	}

	revLo := prefix.AssocRevSortedPrefix(scope, id)
	revKVs, err := scratch.ScanRange(revLo, prefix.PrefixUpperBound(revLo))
	if err != nil {
		return err
	}
	for _, kv := range revKVs {
		_, dst, _, relType, src, err := prefix.ParseAssocRevSortedKey(kv.Key)
		if err != nil {
			continue
		}
		edge, err := codec.DecodeAssocEdge(kv.Value)
		if err == nil {
			scratch.Delete(prefix.AssocFwdSortedKey(scope, src, edge.Weight, relType, dst))
		}
		scratch.Delete(prefix.AssocEdgeKey(scope, src, relType, dst))
		scratch.Delete(kv.Key)
	}
	return deleteArchivedAssociationsScratch(scratch, scope, id)
}

func removeDigestStatesForHardDeleteScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte) error {
	lo := prefix.DigestStateEngramPrefix(scope, id)
	kvs, err := scratch.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return err
	}
	for _, kv := range kvs {
		scratch.Delete(kv.Key)
	}
	return nil
}

func retireWorkJobsForEngramScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, nowNs int64, recordFence bool) error {
	lo := prefix.WorkJobEngramPrefix(scope, id)
	return retireWorkJobsInRangeScratch(scratch, scope, lo, prefix.PrefixUpperBound(lo), nowNs, recordFence)
}

func retireWorkJobsForEngramStageScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, stage uint8, nowNs int64, recordFence bool) error {
	lo := prefix.WorkJobEngramStagePrefix(scope, id, stage)
	return retireWorkJobsInRangeScratch(scratch, scope, lo, prefix.PrefixUpperBound(lo), nowNs, recordFence)
}

func retireWorkJobsForEngramStageSpaceScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, stage uint8, spaceID [32]byte, nowNs int64, recordFence bool) error {
	lo := prefix.WorkJobEngramStageSpacePrefix(scope, id, stage, spaceID)
	return retireWorkJobsInRangeScratch(scratch, scope, lo, prefix.PrefixUpperBound(lo), nowNs, recordFence)
}

func retireWorkJobsInRangeScratch(scratch *cmdScratch, scope prefix.Scope, lo, hi []byte, nowNs int64, recordFence bool) error {
	kvs, err := scratch.ScanRange(lo, hi)
	if err != nil {
		return err
	}
	for _, kv := range kvs {
		job, err := codec.DecodeWorkJob(kv.Value)
		if err != nil {
			return err
		}
		if recordFence {
			if err := recordRetiredClaimFenceScratch(scratch, scope, job, nowNs); err != nil {
				return err
			}
		}
		scratch.Delete(prefix.WorkDueIdxKey(scope, job.DueAtNs, job.Stage, job.SpaceID, job.EngramID, job.InputRev))
		scratch.Delete(kv.Key)
	}
	return nil
}

func digestStateRejectsClaim(prevDS codec.DigestState, inputRev, providerGen, expectedTerm uint64, claimToken string) bool {
	if prevDS.Status == codec.DigestStatusApplied && prevDS.InputRev == inputRev {
		if prevDS.ClaimToken != "" && claimToken == prevDS.ClaimToken {
			return true
		}
		if providerGen < prevDS.ProviderGen {
			return true
		}
		if prevDS.LeaderTerm > 0 && expectedTerm < prevDS.LeaderTerm {
			return true
		}
		if prevDS.ProviderGen > 0 && providerGen == prevDS.ProviderGen && expectedTerm <= prevDS.LeaderTerm {
			return true
		}
	}
	if prevDS.FencedInputRev == inputRev {
		if prevDS.FencedClaimToken != "" && claimToken == prevDS.FencedClaimToken {
			return true
		}
		if providerGen < prevDS.FencedProviderGen {
			return true
		}
		if prevDS.FencedLeaderTerm > 0 && expectedTerm < prevDS.FencedLeaderTerm {
			return true
		}
		if prevDS.FencedProviderGen > 0 && providerGen == prevDS.FencedProviderGen && expectedTerm <= prevDS.FencedLeaderTerm {
			return true
		}
	}
	return false
}

func recordRetiredClaimFenceScratch(scratch *cmdScratch, scope prefix.Scope, job codec.WorkJob, _ int64) error {
	digestKey := prefix.DigestStateKey(scope, job.EngramID, job.Stage, job.SpaceID)
	var ds codec.DigestState
	var found bool
	if raw, ok, err := scratch.Get(digestKey); err != nil {
		return err
	} else if ok {
		ds, err = codec.DecodeDigestState(raw)
		if err != nil {
			return err
		}
		found = true
	}
	if !found {
		ds = codec.DigestState{
			Stage:             job.Stage,
			Status:            codec.DigestStatusRetired,
			FencedInputRev:    job.InputRev,
			FencedProviderGen: job.ProviderGen,
			FencedLeaderTerm:  job.LeaderTerm,
			FencedClaimToken:  job.ClaimToken,
		}
	} else if ds.FencedInputRev < job.InputRev {
		ds.FencedInputRev = job.InputRev
		ds.FencedProviderGen = job.ProviderGen
		ds.FencedLeaderTerm = job.LeaderTerm
		ds.FencedClaimToken = job.ClaimToken
	} else if ds.FencedInputRev == job.InputRev {
		if job.ProviderGen > ds.FencedProviderGen {
			ds.FencedProviderGen = job.ProviderGen
		}
		if job.LeaderTerm > ds.FencedLeaderTerm {
			ds.FencedLeaderTerm = job.LeaderTerm
		}
		if job.ClaimToken != "" {
			ds.FencedClaimToken = job.ClaimToken
		}
	} else {
		return nil
	}
	enc, err := codec.EncodeDigestState(ds)
	if err != nil {
		return err
	}
	scratch.Set(digestKey, enc)
	return nil
}

func invalidateWorkJobFieldsForEngramScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, fields uint16) error {
	if fields == 0 {
		return nil
	}
	lo := prefix.WorkJobEngramPrefix(scope, id)
	kvs, err := scratch.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return err
	}
	for _, kv := range kvs {
		job, err := codec.DecodeWorkJob(kv.Value)
		if err != nil {
			return err
		}
		if job.InvalidatedFields&fields == fields {
			continue
		}
		job.InvalidatedFields |= fields
		enc, err := codec.EncodeWorkJob(job)
		if err != nil {
			return err
		}
		scratch.Set(kv.Key, enc)
	}
	return nil
}

func normalizeConfidence(c float32) float32 {
	f := float64(c)
	if math.IsNaN(f) || math.IsInf(f, 0) || c <= 0 {
		return 1.0
	}
	if c > 1.0 {
		return 1.0
	}
	return c
}

func removeVectorsForHardDeleteScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, nextSeq func() uint64) error {
	rng := prefix.VaultKindRange(prefix.VaultAuthoritative, scope, prefix.KindAuthSpaceSpec)
	spaces, err := scratch.ScanRange(rng.Lower, rng.Upper)
	if err != nil {
		return err
	}
	for _, kv := range spaces {
		_, spaceID, err := prefix.ParseSpaceSpecKey(kv.Key)
		if err != nil {
			continue
		}
		vecKey := prefix.VectorKey(scope, spaceID, id)
		if _, found, err := scratch.Get(vecKey); err != nil {
			return err
		} else if !found {
			continue
		}
		scratch.Delete(vecKey)
		seq := nextSeq()
		encDelta, err := codec.EncodeChangedVectorDelta(codec.ChangedVectorDelta{
			VectorSeq: seq,
			Op:        codec.VectorDeltaDelete,
		})
		if err != nil {
			return err
		}
		scratch.Set(prefix.ChangedVectorDeltaKey(scope, spaceID, id), encDelta)
		encOrd, err := codec.EncodeOrderedVectorDelta(codec.VectorDeltaDelete)
		if err != nil {
			return err
		}
		scratch.Set(prefix.OrderedVectorDeltaKey(scope, spaceID, seq, id), encOrd)
	}
	return nil
}

func deleteOwnerIfMatchesScratch(scratch *cmdScratch, key []byte, id [16]byte) {
	raw, found, err := scratch.Get(key)
	if err != nil || !found {
		return
	}
	ptr, err := codec.DecodeOwnerPointer(raw)
	if err != nil {
		return
	}
	if bytes.Equal(ptr.OwnerID[:], id[:]) {
		scratch.Delete(key)
	}
}

func defaultFloat32(v, fallback float32) float32 {
	if v == 0 {
		return fallback
	}
	return v
}

func (cmd *PreparedRemember) recordTrust() codec.TrustLevel {
	if cmd.trust == codec.TrustUnset {
		return codec.TrustInferred
	}
	return cmd.trust
}

func (cmd *PreparedRemember) matchesAssociationSource(h *codec.HeaderV2) bool {
	return !cmd.hasVector && !cmd.hasUpsertKey && !cmd.hasOpID && len(cmd.entities) == 0 && len(cmd.relationships) == 0 &&
		cmd.concept == h.Concept && cmd.createdBy == h.CreatedBy && cmd.summary == h.Summary &&
		cmd.memoryType == h.MemoryType && cmd.typeLabel == h.TypeLabel && cmd.recordTrust() == h.Trust && cmd.classification == h.Classification &&
		normalizeConfidence(cmd.confidence) == h.Confidence && cmd.stability == h.Stability && cmd.importance == h.Importance &&
		cmd.validFromNs == h.ValidFromNs && cmd.validUntilNs == h.ValidUntilNs &&
		cmd.initial.State == h.State && cmd.initial.Relevance == h.Relevance && cmd.initial.AccessCount == h.AccessCount &&
		slices.Equal(cmd.tags, h.Tags) && slices.Equal(cmd.keyPoints, h.KeyPoints)
}

func writeInlineAssociations(scratch *cmdScratch, scope prefix.Scope, src [16]byte, normalAssocs []InlineAssocInput, nowNs int64) error {
	for _, a := range normalAssocs {
		createdAt := nowNs
		if a.CreatedAtNs != 0 {
			createdAt = a.CreatedAtNs
		}
		edge := codec.AssocEdge{
			RelType:          a.RelType,
			Weight:           a.Weight,
			PeakWeight:       a.Weight,
			Confidence:       defaultFloat32(a.Confidence, 1.0),
			TimePresenceMask: codec.AssocTimeCreated,
			CreatedAtNs:      createdAt,
		}
		if err := checkAssociationSlot(scratch, scope, src, a.TargetID, edge); err != nil {
			return err
		}
		if err := writeAssocScratch(scratch, scope, src, a.TargetID, edge); err != nil {
			return err
		}
	}

	return nil
}
