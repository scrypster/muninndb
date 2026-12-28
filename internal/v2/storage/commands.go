package storage

import (
	"bytes"
	"crypto/sha256"
	"sort"
	"strings"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func (s *Store) executeCommand(scratch *cmdScratch, grant policy.Grant, req Prepared, nowNs int64, incarnations map[[16]byte][16]byte) (any, error) {
	if err := grant.Allows(req.requiredOpClass(), nowNs); err != nil {
		return nil, err
	}
	if s.grantVerifier != nil {
		if err := s.grantVerifier(grant, nowNs); err != nil {
			return nil, err
		}
	}
	if req.preparedKind() == cmdCreateVault {
		return s.execCreateVault(scratch, grant, req.(*PreparedCreateVault))
	}

	incID, ok := incarnations[grant.VaultID()]
	if !ok {
		return nil, ErrVaultNotFound
	}
	var zeroID [16]byte
	if grant.Incarnation() != zeroID && grant.Incarnation() != incID {
		return nil, ErrIncarnationMismatch
	}
	scope := prefix.Scope{
		DatasetID:     grant.DatasetID(),
		VaultID:       grant.VaultID(),
		IncarnationID: incID,
	}

	switch cmd := req.(type) {
	case *PreparedRemember:
		return s.execRemember(scratch, scope, cmd, nowNs)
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
		return s.execResolveFork(scratch, scope, cmd, nowNs)
	case *PreparedApplyEnrichment:
		return s.execApplyEnrichment(scratch, scope, cmd, nowNs)
	case *PreparedPutVector:
		return s.execPutVector(scratch, scope, cmd)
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

func (s *Store) execCreateVault(scratch *cmdScratch, grant policy.Grant, cmd *PreparedCreateVault) (CreateVaultResult, error) {
	byNameKey := prefix.GlobalVaultByNameKey(grant.DatasetID(), cmd.Name)
	if _, found, err := scratch.Get(byNameKey); err != nil {
		return CreateVaultResult{}, err
	} else if found {
		return CreateVaultResult{}, ErrVaultExists
	}

	reg := codec.VaultRegistration{
		VaultID:       cmd.VaultID,
		IncarnationID: cmd.IncarnationID,
		Rev:           1,
		Name:          cmd.Name,
	}
	encReg, err := codec.EncodeVaultRegistration(reg)
	if err != nil {
		return CreateVaultResult{}, err
	}
	scratch.Set(byNameKey, encReg)
	scratch.Set(prefix.GlobalVaultNameByIDKey(grant.DatasetID(), cmd.VaultID), encReg)

	scope := prefix.Scope{
		DatasetID:     grant.DatasetID(),
		VaultID:       cmd.VaultID,
		IncarnationID: cmd.IncarnationID,
	}
	encStats, err := codec.EncodeVaultStats(codec.VaultStats{FTSVersion: 1})
	if err != nil {
		return CreateVaultResult{}, err
	}
	scratch.Set(prefix.VaultStatsKey(scope), encStats)
	scratch.newIncarnations[cmd.VaultID] = cmd.IncarnationID
	scratch.vaultNames[cmd.Name] = cmd.VaultID

	return CreateVaultResult{
		Name:          cmd.Name,
		VaultID:       cmd.VaultID,
		IncarnationID: cmd.IncarnationID,
	}, nil
}

func (s *Store) execRemember(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedRemember, nowNs int64) (RememberResult, error) {
	if cmd.HasOpID {
		recRaw, found, err := scratch.Get(prefix.IdempotencyReceiptKey(scope, cmd.OpIDHash))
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

	if cmd.HasUpsertKey {
		ownerRaw, found, err := scratch.Get(prefix.UpsertOwnerKey(scope, cmd.UpsertKeyHash))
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
						sameContent = string(b.Content) == cmd.Content && existing.Concept == cmd.Concept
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
				oldTags := existing.Tags
				existing.Concept = cmd.Concept
				existing.Tags = cloneStrings(cmd.Tags)
				existing.Summary = cmd.Summary
				existing.KeyPoints = cloneStrings(cmd.KeyPoints)
				existing.TypeLabel = cmd.TypeLabel
				existing.Trust = cmd.Trust
				existing.Confidence = cmd.Confidence
				existing.RecordRev++
				existing.BodyRev++
				existing.InputRev++
				existing.SetUpdatedAt(nowNs)
				if err := writeHeaderScratch(scratch, scope, existing); err != nil {
					return RememberResult{}, err
				}
				scratch.Set(prefix.BodyV2Key(scope, existing.ID), cmd.EncodedBody)
				updateTagIndexesScratch(scratch, scope, existing.ID, oldTags, existing.Tags)
				if err := applyFTSUpsert(scratch, scope, existing.ID, cmd.FTSLedger); err != nil {
					return RememberResult{}, err
				}
				if err := writeReceiptIfNeeded(scratch, scope, cmd, existing.ID, nowNs); err != nil {
					return RememberResult{}, err
				}
				return RememberResult{
					ID:            existing.ID,
					RecordRev:     existing.RecordRev,
					BodyRev:       existing.BodyRev,
					UpsertUpdated: true,
					LineageID:     existing.LineageID,
				}, nil
			}
		}
	}

	if cmd.DedupByContent {
		ownerRaw, found, err := scratch.Get(prefix.ContentOwnerKey(scope, cmd.ContentHash))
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

	if _, exists, err := readHeaderScratch(scratch, scope, cmd.ID); err != nil {
		return RememberResult{}, err
	} else if exists {
		return RememberResult{}, ErrConflict
	}

	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return RememberResult{}, err
	}
	ordinal := stats.NextOrdinal
	stats.NextOrdinal++
	stats.Total++

	createdNs := nowNs
	if cmd.CreatedAtNs != nil {
		createdNs = *cmd.CreatedAtNs
	}

	hdr := &codec.HeaderV2{
		ID:             cmd.ID,
		RecordRev:      1,
		BodyRev:        1,
		InputRev:       1,
		DenseOrdinal:   ordinal,
		State:          codec.StateActive,
		Ownership:      codec.OwnershipIndependent,
		Trust:          cmd.Trust,
		MemoryType:     cmd.MemoryType,
		Classification: cmd.Classification,
		Confidence:     cmd.Confidence,
		Stability:      cmd.Stability,
		Importance:     cmd.Importance,
		Concept:        cmd.Concept,
		CreatedBy:      cmd.CreatedBy,
		Tags:           cloneStrings(cmd.Tags),
		Summary:        cmd.Summary,
		KeyPoints:      cloneStrings(cmd.KeyPoints),
		TypeLabel:      cmd.TypeLabel,
	}
	hdr.SetCreatedAt(createdNs)
	hdr.SetUpdatedAt(nowNs)
	if cmd.ValidFromNs != nil {
		hdr.SetValidFrom(*cmd.ValidFromNs)
	}
	if cmd.ValidUntilNs != nil {
		hdr.SetValidUntil(*cmd.ValidUntilNs)
	}
	if cmd.HasUpsertKey {
		hdr.Ownership = codec.OwnershipUpsert
		hdr.HasOwnerHash = true
		hdr.OwnerHash = cmd.UpsertKeyHash
	} else if cmd.DedupByContent {
		hdr.Ownership = codec.OwnershipContent
		hdr.HasOwnerHash = true
		hdr.OwnerHash = cmd.ContentHash
	}

	var supersedeAssocs []InlineAssocInput
	var normalAssocs []InlineAssocInput
	for _, a := range cmd.Associations {
		if a.RelType == codec.RelSupersedes {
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
		gate := buildGate(cmd.ViewPolicy, lr, nowNs)
		for _, a := range supersedeAssocs {
			plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
				Kind:            codec.SupersedeKindInline,
				SuccessorID:     hdr.ID,
				SuccessorHeader: hdr,
				PredecessorIDs:  [][16]byte{a.TargetID},
				DeclaredAtNs:    nowNs,
				Reason:          a.Reason,
				NewLineageID:    cmd.NewLineageID,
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
				Weight:           defaultFloat32(a.Weight, 1.0),
				Confidence:       defaultFloat32(a.Confidence, 1.0),
				PeakWeight:       defaultFloat32(a.Weight, 1.0),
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
	scratch.Set(prefix.BodyV2Key(scope, hdr.ID), cmd.EncodedBody)

	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return RememberResult{}, err
	}
	encOrd, err := codec.EncodeDenseOrdinal(ordinal)
	if err != nil {
		return RememberResult{}, err
	}
	scratch.Set(prefix.DenseOrdinalKey(scope, hdr.ID), encOrd)

	marker := codec.EncodeMarker()
	scratch.Set(prefix.StateIdxKey(scope, byte(hdr.State), hdr.ID), marker)
	scratch.Set(prefix.CreatedIdxKey(scope, createdNs, hdr.ID), marker)
	if hdr.CreatedBy != "" {
		scratch.Set(prefix.CreatorIdxKey(scope, hdr.CreatedBy, hdr.ID), marker)
	}
	updateTagIndexesScratch(scratch, scope, hdr.ID, nil, hdr.Tags)

	if cmd.DedupByContent {
		encPtr, err := codec.EncodeOwnerPointer(codec.OwnerPointer{OwnerID: hdr.ID})
		if err != nil {
			return RememberResult{}, err
		}
		scratch.Set(prefix.ContentOwnerKey(scope, cmd.ContentHash), encPtr)
	}
	if cmd.HasUpsertKey {
		encPtr, err := codec.EncodeOwnerPointer(codec.OwnerPointer{OwnerID: hdr.ID})
		if err != nil {
			return RememberResult{}, err
		}
		scratch.Set(prefix.UpsertOwnerKey(scope, cmd.UpsertKeyHash), encPtr)
	}
	if err := writeReceiptIfNeeded(scratch, scope, cmd, hdr.ID, nowNs); err != nil {
		return RememberResult{}, err
	}

	if err := applyFTSUpsert(scratch, scope, hdr.ID, cmd.FTSLedger); err != nil {
		return RememberResult{}, err
	}

	if len(cmd.Entities) > 0 {
		if err := addEntitiesScratch(scratch, scope, hdr.ID, createdNs, nowNs, cmd.Entities); err != nil {
			return RememberResult{}, err
		}
	}
	if len(cmd.Relationships) > 0 {
		if err := addRelationshipsScratch(scratch, scope, hdr.ID, nowNs, cmd.Relationships); err != nil {
			return RememberResult{}, err
		}
	}
	for _, a := range normalAssocs {
		if err := writeAssocScratch(scratch, scope, hdr.ID, a.TargetID, codec.AssocEdge{
			RelType:          a.RelType,
			Weight:           defaultFloat32(a.Weight, 1.0),
			Confidence:       defaultFloat32(a.Confidence, 1.0),
			PeakWeight:       defaultFloat32(a.Weight, 1.0),
			TimePresenceMask: codec.AssocTimeCreated,
			CreatedAtNs:      nowNs,
		}); err != nil {
			return RememberResult{}, err
		}
	}
	if cmd.HasVector {
		vec := cmd.Vector
		vec.InputRev = hdr.InputRev
		vec.VectorSeq = s.nextVectorSeq()
		if err := writeVectorScratch(scratch, scope, cmd.SpaceID, hdr.ID, vec); err != nil {
			return RememberResult{}, err
		}
	}

	return RememberResult{
		ID:        hdr.ID,
		RecordRev: hdr.RecordRev,
		BodyRev:   hdr.BodyRev,
		LineageID: hdr.LineageID,
	}, nil
}

func (s *Store) execUpdateTags(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedUpdateTags, nowNs int64) (UpdateTagsResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.ID)
	if err != nil {
		return UpdateTagsResult{}, err
	}
	if !found {
		return UpdateTagsResult{}, ErrNotFound
	}
	oldTags := hdr.Tags
	hdr.Tags = cloneStrings(cmd.Tags)
	hdr.RecordRev++
	hdr.SetUpdatedAt(nowNs)
	if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
		return UpdateTagsResult{}, err
	}
	updateTagIndexesScratch(scratch, scope, hdr.ID, oldTags, hdr.Tags)

	isPlainTrash := hdr.State == codec.StateSoftDeleted && !hdr.CarriesSupersessionSignature()
	if !isPlainTrash {
		bodyRaw, foundBody, err := scratch.Get(prefix.BodyV2Key(scope, hdr.ID))
		if err != nil {
			return UpdateTagsResult{}, err
		}
		var content string
		if foundBody {
			b, err := codec.DecodeBodyV2(bodyRaw)
			if err != nil {
				return UpdateTagsResult{}, err
			}
			content = string(b.Content)
		}
		ledger := BuildDocLedger(FTSDocument{
			Concept:   hdr.Concept,
			CreatedBy: hdr.CreatedBy,
			Content:   content,
			Tags:      hdr.Tags,
		})
		if err := applyFTSUpsert(scratch, scope, hdr.ID, ledger); err != nil {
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
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.ID)
	if err != nil {
		return SoftDeleteResult{}, err
	}
	if !found {
		return SoftDeleteResult{}, ErrNotFound
	}
	wasRetired := hdr.State.IsRetired()
	oldState := hdr.State
	hdr.State = codec.StateSoftDeleted
	hdr.SetDeletedAt(nowNs)
	if cmd.NotTrueSince != nil {
		hdr.SetValidUntil(*cmd.NotTrueSince)
	}
	hdr.RecordRev++
	hdr.SetUpdatedAt(nowNs)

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

	if err := syncLineagePathHeaderScratch(scratch, scope, hdr); err != nil {
		return SoftDeleteResult{}, err
	}

	return SoftDeleteResult{
		ID:        hdr.ID,
		RecordRev: hdr.RecordRev,
	}, nil
}

func (s *Store) execRestore(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedRestore, nowNs int64) (RestoreResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.ID)
	if err != nil {
		return RestoreResult{}, err
	}
	if !found {
		return RestoreResult{}, ErrNotFound
	}
	if hdr.State != codec.StateSoftDeleted {
		return RestoreResult{}, ErrInvalidRequest
	}
	hdr.State = codec.StateActive
	hdr.ClearDeletedAt()
	hdr.ClearValidUntil()
	hdr.RecordRev++
	hdr.SetUpdatedAt(nowNs)

	if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
		return RestoreResult{}, err
	}
	scratch.Delete(prefix.StateIdxKey(scope, byte(codec.StateSoftDeleted), hdr.ID))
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

	if _, hasLedger, err := readFTSDocLedgerScratch(scratch, scope, hdr.ID); err != nil {
		return RestoreResult{}, err
	} else if !hasLedger {
		bodyRaw, foundBody, err := scratch.Get(prefix.BodyV2Key(scope, hdr.ID))
		if err != nil {
			return RestoreResult{}, err
		}
		var content string
		if foundBody {
			b, err := codec.DecodeBodyV2(bodyRaw)
			if err != nil {
				return RestoreResult{}, err
			}
			content = string(b.Content)
		}
		ledger := BuildDocLedger(FTSDocument{
			Concept:   hdr.Concept,
			CreatedBy: hdr.CreatedBy,
			Content:   content,
			Tags:      hdr.Tags,
		})
		if err := applyFTSUpsert(scratch, scope, hdr.ID, ledger); err != nil {
			return RestoreResult{}, err
		}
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
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.ID)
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
	if err := removeVectorsForHardDeleteScratch(scratch, scope, hdr.ID, s.nextVectorSeq); err != nil {
		return HardDeleteResult{}, err
	}

	return HardDeleteResult{ID: hdr.ID, Deleted: true}, nil
}

func (s *Store) execEvolve(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedEvolve, nowNs int64) (EvolveResult, error) {
	predHdr, found, err := readHeaderScratch(scratch, scope, cmd.TargetID)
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
	if cmd.CreatedAtNs != nil {
		createdNs = *cmd.CreatedAtNs
	}
	concept := cmd.NewConcept
	if concept == "" {
		concept = predHdr.Concept
	}
	tags := cloneStrings(predHdr.Tags)
	if cmd.ReplaceTags {
		tags = cloneStrings(cmd.NewTags)
	}
	trust := predHdr.Trust
	if trust == codec.TrustUnset {
		trust = codec.TrustInferred
	}

	succHdr := &codec.HeaderV2{
		ID:             cmd.SuccessorID,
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
	gate := buildGate(cmd.ViewPolicy, lr, nowNs)
	plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindEvolve,
		SuccessorID:     succHdr.ID,
		SuccessorHeader: succHdr,
		PredecessorIDs:  [][16]byte{cmd.TargetID},
		ExpectedHeadID:  cmd.ExpectedHeadID,
		ExpectedRev:     cmd.ExpectedRev,
		DeclaredAtNs:    nowNs,
		Reason:          cmd.Reason,
		NewLineageID:    cmd.NewLineageID,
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
	scratch.Set(prefix.BodyV2Key(scope, succHdr.ID), cmd.EncodedBody)

	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return EvolveResult{}, err
	}
	encOrd, err := codec.EncodeDenseOrdinal(ordinal)
	if err != nil {
		return EvolveResult{}, err
	}
	scratch.Set(prefix.DenseOrdinalKey(scope, succHdr.ID), encOrd)

	marker := codec.EncodeMarker()
	scratch.Set(prefix.StateIdxKey(scope, byte(succHdr.State), succHdr.ID), marker)
	scratch.Set(prefix.CreatedIdxKey(scope, createdNs, succHdr.ID), marker)
	if succHdr.CreatedBy != "" {
		scratch.Set(prefix.CreatorIdxKey(scope, succHdr.CreatedBy, succHdr.ID), marker)
	}
	updateTagIndexesScratch(scratch, scope, succHdr.ID, nil, succHdr.Tags)

	ledger := BuildDocLedger(FTSDocument{
		Concept:   succHdr.Concept,
		CreatedBy: succHdr.CreatedBy,
		Content:   cmd.NewContent,
		Tags:      succHdr.Tags,
	})
	if err := applyFTSUpsert(scratch, scope, succHdr.ID, ledger); err != nil {
		return EvolveResult{}, err
	}

	if err := writeAssocScratch(scratch, scope, succHdr.ID, cmd.TargetID, codec.AssocEdge{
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
	if cmd.ReplaceEntities {
		entities = cmd.NewEntities
	} else {
		existingMentions, err := listMentionsScratch(scratch, scope, cmd.TargetID)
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
		PredecessorID: cmd.TargetID,
		SuccessorID:   succHdr.ID,
		LineageID:     plan.LineageID,
		HeadRev:       headRev,
	}, nil
}

func (s *Store) execConsolidate(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedConsolidate, nowNs int64) (ConsolidateResult, error) {
	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return ConsolidateResult{}, err
	}
	ordinal := stats.NextOrdinal
	stats.NextOrdinal++
	stats.Total++

	mergedHdr := &codec.HeaderV2{
		ID:           cmd.MergedID,
		RecordRev:    1,
		BodyRev:      1,
		InputRev:     1,
		DenseOrdinal: ordinal,
		State:        codec.StateActive,
		Ownership:    codec.OwnershipIndependent,
		Trust:        codec.TrustInferred,
		Confidence:   1.0,
		Concept:      cmd.Concept,
		Tags:         cloneStrings(cmd.Tags),
	}
	mergedHdr.SetCreatedAt(nowNs)
	mergedHdr.SetUpdatedAt(nowNs)

	lr := &scratchLineageReader{scratch: scratch, scope: scope}
	gate := buildGate(cmd.ViewPolicy, lr, nowNs)
	plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
		Kind:            codec.SupersedeKindConsolidate,
		SuccessorID:     mergedHdr.ID,
		SuccessorHeader: mergedHdr,
		PredecessorIDs:  cmd.SourceIDs,
		DeclaredAtNs:    nowNs,
		Reason:          cmd.Reason,
		NewLineageID:    cmd.NewLineageID,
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
	scratch.Set(prefix.BodyV2Key(scope, mergedHdr.ID), cmd.EncodedBody)

	if err := writeVaultStatsScratch(scratch, scope, stats); err != nil {
		return ConsolidateResult{}, err
	}
	encOrd, err := codec.EncodeDenseOrdinal(ordinal)
	if err != nil {
		return ConsolidateResult{}, err
	}
	scratch.Set(prefix.DenseOrdinalKey(scope, mergedHdr.ID), encOrd)

	marker := codec.EncodeMarker()
	scratch.Set(prefix.StateIdxKey(scope, byte(mergedHdr.State), mergedHdr.ID), marker)
	scratch.Set(prefix.CreatedIdxKey(scope, nowNs, mergedHdr.ID), marker)
	updateTagIndexesScratch(scratch, scope, mergedHdr.ID, nil, mergedHdr.Tags)

	if err := applyFTSUpsert(scratch, scope, mergedHdr.ID, cmd.FTSLedger); err != nil {
		return ConsolidateResult{}, err
	}

	for _, src := range cmd.SourceIDs {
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
		SourceIDs: append([][16]byte(nil), cmd.SourceIDs...),
		MergedID:  mergedHdr.ID,
		LineageID: plan.LineageID,
		HeadRev:   headRev,
	}, nil
}

func (s *Store) execLink(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedLink, nowNs int64) (LinkResult, error) {
	if _, found, err := readHeaderScratch(scratch, scope, cmd.SourceID); err != nil {
		return LinkResult{}, err
	} else if !found {
		return LinkResult{}, ErrDanglingEndpoint
	}
	if _, found, err := readHeaderScratch(scratch, scope, cmd.TargetID); err != nil {
		return LinkResult{}, err
	} else if !found {
		return LinkResult{}, ErrDanglingEndpoint
	}

	var lineageID [16]byte
	var noOp bool
	if cmd.RelType == codec.RelSupersedes {
		stats, err := readVaultStatsScratch(scratch, scope)
		if err != nil {
			return LinkResult{}, err
		}
		lr := &scratchLineageReader{scratch: scratch, scope: scope}
		gate := buildGate(cmd.ViewPolicy, lr, nowNs)
		plan, err := lineage.Declare(lr, gate, lineage.DeclareRequest{
			Kind:           codec.SupersedeKindLink,
			SuccessorID:    cmd.SourceID,
			PredecessorIDs: [][16]byte{cmd.TargetID},
			DeclaredAtNs:   nowNs,
			Reason:         cmd.Reason,
			NewLineageID:   cmd.NewLineageID,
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

	if err := writeAssocScratch(scratch, scope, cmd.SourceID, cmd.TargetID, codec.AssocEdge{
		RelType:          cmd.RelType,
		Weight:           cmd.Weight,
		Confidence:       cmd.Confidence,
		PeakWeight:       cmd.Weight,
		TimePresenceMask: codec.AssocTimeCreated,
		CreatedAtNs:      nowNs,
	}); err != nil {
		return LinkResult{}, err
	}

	return LinkResult{
		SourceID:  cmd.SourceID,
		TargetID:  cmd.TargetID,
		RelType:   cmd.RelType,
		LineageID: lineageID,
		NoOp:      noOp,
	}, nil
}

func (s *Store) execResolveFork(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedResolveFork, nowNs int64) (ResolveForkResult, error) {
	stats, err := readVaultStatsScratch(scratch, scope)
	if err != nil {
		return ResolveForkResult{}, err
	}
	lr := &scratchLineageReader{scratch: scratch, scope: scope}
	req := cmd.Request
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
	var headRev uint64
	if len(plan.PutHeads) > 0 {
		headRev = plan.PutHeads[0].HeadRev
	}
	return ResolveForkResult{
		LineageID: plan.LineageID,
		HeadRev:   headRev,
	}, nil
}

func (s *Store) execApplyEnrichment(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedApplyEnrichment, nowNs int64) (ApplyEnrichmentResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.ID)
	if err != nil {
		return ApplyEnrichmentResult{}, err
	}
	if !found || hdr.State.IsRetired() {
		return ApplyEnrichmentResult{
			ID:      cmd.ID,
			Applied: false,
			Outcome: "superseded_deleted",
		}, nil
	}
	if cmd.ExpectedInputRev != nil && hdr.InputRev != *cmd.ExpectedInputRev {
		return ApplyEnrichmentResult{}, ErrConflict
	}
	if cmd.ExpectedUpdatedAtNs != nil && (!hdr.HasUpdatedAt() || hdr.UpdatedAtNs != *cmd.ExpectedUpdatedAtNs) {
		return ApplyEnrichmentResult{}, ErrConflict
	}

	digestKey := prefix.DigestStateKey(scope, cmd.ID, cmd.Stage, cmd.SpaceID)
	var prevStageRev uint64
	if raw, ok, err := scratch.Get(digestKey); err != nil {
		return ApplyEnrichmentResult{}, err
	} else if ok {
		ds, err := codec.DecodeDigestState(raw)
		if err != nil {
			return ApplyEnrichmentResult{}, err
		}
		prevStageRev = ds.StageRev
	}
	if cmd.ExpectedStageRev != nil && prevStageRev != *cmd.ExpectedStageRev {
		return ApplyEnrichmentResult{}, ErrConflict
	}

	oldTags := hdr.Tags
	tagsChanged := false
	if cmd.Summary != nil {
		hdr.Summary = *cmd.Summary
	}
	if cmd.HasKeyPoints {
		hdr.KeyPoints = cloneStrings(cmd.KeyPoints)
	}
	if cmd.HasTags {
		hdr.Tags = cloneStrings(cmd.Tags)
		tagsChanged = true
	}
	if cmd.MemoryType != nil {
		hdr.MemoryType = *cmd.MemoryType
	}
	if cmd.TypeLabel != nil {
		hdr.TypeLabel = *cmd.TypeLabel
	}
	hdr.RecordRev++
	hdr.SetUpdatedAt(nowNs)

	if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
		return ApplyEnrichmentResult{}, err
	}

	nextStageRev := prevStageRev + 1
	encDigest, err := codec.EncodeDigestState(codec.DigestState{
		Stage:       cmd.Stage,
		InputRev:    hdr.InputRev,
		StageRev:    nextStageRev,
		Status:      1,
		UpdatedAtNs: nowNs,
		ProviderGen: cmd.ProviderGen,
	})
	if err != nil {
		return ApplyEnrichmentResult{}, err
	}
	scratch.Set(digestKey, encDigest)

	if tagsChanged {
		updateTagIndexesScratch(scratch, scope, hdr.ID, oldTags, hdr.Tags)
		bodyRaw, foundBody, err := scratch.Get(prefix.BodyV2Key(scope, hdr.ID))
		if err != nil {
			return ApplyEnrichmentResult{}, err
		}
		var content string
		if foundBody {
			b, err := codec.DecodeBodyV2(bodyRaw)
			if err != nil {
				return ApplyEnrichmentResult{}, err
			}
			content = string(b.Content)
		}
		ledger := BuildDocLedger(FTSDocument{
			Concept:   hdr.Concept,
			CreatedBy: hdr.CreatedBy,
			Content:   content,
			Tags:      hdr.Tags,
		})
		if err := applyFTSUpsert(scratch, scope, hdr.ID, ledger); err != nil {
			return ApplyEnrichmentResult{}, err
		}
	}

	if len(cmd.Entities) > 0 {
		createdNs := nowNs
		if hdr.HasCreatedAt() {
			createdNs = hdr.CreatedAtNs
		}
		if err := addEntitiesScratch(scratch, scope, hdr.ID, createdNs, nowNs, cmd.Entities); err != nil {
			return ApplyEnrichmentResult{}, err
		}
	}
	if len(cmd.Relationships) > 0 {
		if err := addRelationshipsScratch(scratch, scope, hdr.ID, nowNs, cmd.Relationships); err != nil {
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

func (s *Store) execPutVector(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedPutVector) (PutVectorResult, error) {
	hdr, found, err := readHeaderScratch(scratch, scope, cmd.ID)
	if err != nil {
		return PutVectorResult{}, err
	}
	if !found {
		return PutVectorResult{}, ErrNotFound
	}
	if cmd.Vector.Origin == codec.VectorOriginGenerated {
		if raw, exists, err := scratch.Get(prefix.VectorKey(scope, cmd.SpaceID, cmd.ID)); err != nil {
			return PutVectorResult{}, err
		} else if exists {
			existing, err := codec.DecodeVector(raw)
			if err != nil {
				return PutVectorResult{}, err
			}
			if existing.Origin == codec.VectorOriginCaller {
				return PutVectorResult{}, ErrCallerVectorProtected
			}
		}
	}
	vec := cmd.Vector
	vec.InputRev = hdr.InputRev
	vec.VectorSeq = s.nextVectorSeq()
	if err := writeVectorScratch(scratch, scope, cmd.SpaceID, cmd.ID, vec); err != nil {
		return PutVectorResult{}, err
	}
	return PutVectorResult{
		ID:        cmd.ID,
		SpaceID:   cmd.SpaceID,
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

	ranges := prefix.VaultClearRanges(scope)
	for _, rng := range ranges {
		scratch.DeleteRange(rng.Lower, rng.Upper)
	}
	scratch.clearedScopes[scope] = true

	reg.IncarnationID = cmd.NewIncarnationID
	reg.Rev++
	encReg, err := codec.EncodeVaultRegistration(reg)
	if err != nil {
		return ClearVaultResult{}, err
	}
	scratch.Set(prefix.GlobalVaultByNameKey(scope.DatasetID, reg.Name), encReg)
	scratch.Set(byIDKey, encReg)
	scratch.newIncarnations[scope.VaultID] = cmd.NewIncarnationID

	newScope := prefix.Scope{
		DatasetID:     scope.DatasetID,
		VaultID:       scope.VaultID,
		IncarnationID: cmd.NewIncarnationID,
	}
	encStats, err := codec.EncodeVaultStats(codec.VaultStats{FTSVersion: 1})
	if err != nil {
		return ClearVaultResult{}, err
	}
	scratch.Set(prefix.VaultStatsKey(newScope), encStats)

	return ClearVaultResult{
		VaultID:          scope.VaultID,
		OldIncarnationID: scope.IncarnationID,
		NewIncarnationID: cmd.NewIncarnationID,
	}, nil
}

func (s *Store) execSetLease(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedSetLease) (struct{}, error) {
	if _, found, err := readHeaderScratch(scratch, scope, cmd.ID); err != nil {
		return struct{}{}, err
	} else if !found {
		return struct{}{}, ErrNotFound
	}
	enc, err := codec.EncodeAdvisoryLease(cmd.Lease)
	if err != nil {
		return struct{}{}, err
	}
	scratch.Set(prefix.AdvisoryLeaseKey(scope, cmd.ID), enc)
	return struct{}{}, nil
}

func (s *Store) execClearLease(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedClearLease) (struct{}, error) {
	scratch.Delete(prefix.AdvisoryLeaseKey(scope, cmd.ID))
	return struct{}{}, nil
}

func (s *Store) execSeedLegacyConflict(scratch *cmdScratch, scope prefix.Scope, cmd *PreparedSeedLegacyConflict, nowNs int64) (ResolveForkResult, error) {
	parentsByNode := make(map[[16]byte][][16]byte)
	for _, d := range cmd.Decls {
		d.LineageID = cmd.LineageID
		enc, err := codec.EncodeSupersedeDecl(d)
		if err != nil {
			return ResolveForkResult{}, err
		}
		scratch.Set(prefix.SupersedeDeclKey(scope, d.PredID, d.SuccID), enc)
		parentsByNode[d.SuccID] = append(parentsByNode[d.SuccID], d.PredID)
	}

	for i, mid := range cmd.MemberOrder {
		hdr, found, err := readHeaderScratch(scratch, scope, mid)
		if err != nil {
			return ResolveForkResult{}, err
		}
		if !found {
			return ResolveForkResult{}, ErrNotFound
		}
		hdr.LineageID = cmd.LineageID
		hdr.RecordRev++
		if err := writeHeaderScratch(scratch, scope, hdr); err != nil {
			return ResolveForkResult{}, err
		}
		encMem, err := codec.EncodeLineageMember(codec.LineageMember{
			LineageID: cmd.LineageID,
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
		scratch.Set(prefix.LineagePathKey(scope, cmd.LineageID, uint64(i), mid), encPath)
	}

	encHead, err := codec.EncodeLineageHead(codec.LineageHead{
		LineageID:     cmd.LineageID,
		CanonicalHead: cmd.Conflict.ForkPointID,
		HeadRev:       1,
		State:         codec.LineageStateConflicted,
		MemberCount:   uint64(len(cmd.MemberOrder)),
		NextOrder:     uint64(len(cmd.MemberOrder)),
	})
	if err != nil {
		return ResolveForkResult{}, err
	}
	scratch.Set(prefix.LineageHeadKey(scope, cmd.LineageID), encHead)

	conflict := cmd.Conflict
	conflict.Rev = 1
	if conflict.DetectedAtNs == 0 {
		conflict.DetectedAtNs = nowNs
	}
	encConf, err := codec.EncodeLineageConflict(conflict)
	if err != nil {
		return ResolveForkResult{}, err
	}
	scratch.Set(prefix.LineageConflictKey(scope, cmd.LineageID), encConf)

	return ResolveForkResult{LineageID: cmd.LineageID, HeadRev: 1}, nil
}

func buildGate(vp *lineage.ViewPolicy, leases lineage.LeaseLookup, nowNs int64) *lineage.VisibilityGate {
	var pol lineage.ViewPolicy
	if vp != nil {
		pol = *vp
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
		hdr.RecordRev++
		hdr.SetUpdatedAt(nowNs)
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

func readHeaderScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte) (*codec.HeaderV2, bool, error) {
	raw, found, err := scratch.Get(prefix.HeaderV2Key(scope, id))
	if err != nil || !found {
		return nil, found, err
	}
	h, err := codec.DecodeHeaderV2(raw)
	return h, true, err
}

func writeHeaderScratch(scratch *cmdScratch, scope prefix.Scope, hdr *codec.HeaderV2) error {
	enc, err := codec.EncodeHeaderV2(hdr)
	if err != nil {
		return err
	}
	scratch.Set(prefix.HeaderV2Key(scope, hdr.ID), enc)
	return nil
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
	if !cmd.HasOpID {
		return nil
	}
	rec := codec.IdempotencyReceipt{
		EngramID:    id,
		CreatedAtNs: nowNs,
	}
	if cmd.OpTTLNs > 0 {
		rec.HasExpiry = true
		rec.ExpiresAtNs = nowNs + cmd.OpTTLNs
	}
	enc, err := codec.EncodeIdempotencyReceipt(rec)
	if err != nil {
		return err
	}
	scratch.Set(prefix.IdempotencyReceiptKey(scope, cmd.OpIDHash), enc)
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

func writeVectorScratch(scratch *cmdScratch, scope prefix.Scope, spaceID [32]byte, id [16]byte, vec codec.Vector) error {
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
	return nil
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
			rec.MentionCount++
			rec.LastSeenNs = nowNs
			if e.EntityType != "" && rec.EntityType == "" {
				rec.EntityType = e.EntityType
			}
			if e.Confidence > rec.Confidence {
				rec.Confidence = e.Confidence
			}
		} else {
			rec = codec.EntityRecord{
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
		rec := codec.RelationshipRecord{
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
		relHash := sha256.Sum256([]byte(r.From + "\x00" + r.Predicate + "\x00" + r.To))
		scratch.Set(prefix.RelEntityRevKey(scope, r.From, id, relHash), marker)
		scratch.Set(prefix.RelEntityRevKey(scope, r.To, id, relHash), marker)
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
			relHash := sha256.Sum256([]byte(rec.From + "\x00" + rec.Predicate + "\x00" + rec.To))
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
	return nil
}

func removeVectorsForHardDeleteScratch(scratch *cmdScratch, scope prefix.Scope, id [16]byte, nextSeq func() uint64) error {
	rng := prefix.VaultKindRange(prefix.VaultAuthoritative, scope, prefix.KindAuthVector)
	kvs, err := scratch.ScanRange(rng.Lower, rng.Upper)
	if err != nil {
		return err
	}
	for _, kv := range kvs {
		_, spaceID, vecID, err := prefix.ParseVectorKey(kv.Key)
		if err != nil || vecID != id {
			continue
		}
		scratch.Delete(kv.Key)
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
