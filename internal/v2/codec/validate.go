package codec

import "github.com/scrypster/muninndb/internal/v2/prefix"

func ValidateKeyAndEnvelope(key, value []byte) error {
	if len(key)+len(value) > MaxSingleRowBytes {
		return ErrPayloadTooLarge
	}
	if len(key) > 0 {
		switch key[0] {
		case prefix.ProviderHealth:
			if _, err := prefix.ParseProviderHealthKey(key); err != nil {
				return err
			}
			return validateDomain(key, value)
		case prefix.VaultLocalAccelerator:
			if len(key) > 49 && key[49] == prefix.KindAccelHNSWGraphChunk {
				_, space, gen, _, err := prefix.ParseHNSWGraphChunkKey(key)
				if err != nil || space == [32]byte{} || gen == 0 {
					return prefix.ErrInvalidKey
				}
				_, err = DecodeHNSWGraphChunk(value)
				return err
			}
			if _, _, err := prefix.ParseHNSWManifestKey(key); err != nil {
				return err
			}
			return validateDomain(key, value)
		}
	}
	return ValidateSnapshotKeyAndEnvelope(key, value)
}
func ValidateSnapshotKeyAndEnvelope(key, value []byte) error {
	if len(key)+len(value) > MaxSingleRowBytes {
		return ErrPayloadTooLarge
	}
	if err := prefix.ValidateSnapshotKey(key); err != nil {
		return err
	}
	return validateTypedEnvelope(key, value)
}

func ValidateReplicatedKeyAndEnvelope(key, value []byte) error {
	if len(key)+len(value) > MaxSingleRowBytes {
		return ErrPayloadTooLarge
	}
	if err := prefix.ValidateReplicatedKey(key); err != nil {
		return err
	}
	return validateTypedEnvelope(key, value)
}

func validateTypedEnvelope(key, value []byte) error {
	switch key[0] {
	case prefix.Replication:
		if len(key) == 2 && key[1] == prefix.KindReplMeta {
			_, err := DecodeReplicationMeta(value)
			return err
		}
		return prefix.ErrInvalidTopLevel
	case prefix.DatasetGlobal:
		return validateGlobalValue(key, value)
	case prefix.VaultAuthoritative:
		return validateAuthValue(key, value)
	case prefix.VaultDerivedIndex:
		return validateIdxValue(key, value)
	case prefix.VaultPrivateState:
		return validatePrivValue(key, value)
	default:
		return prefix.ErrInvalidTopLevel
	}
}

func validateGlobalValue(key, value []byte) error {
	switch key[1] {
	case prefix.KindGlobalVaultByName:
		_, name, err := prefix.ParseGlobalVaultByNameKey(key)
		if err != nil {
			return err
		}
		reg, err := DecodeVaultRegistration(value)
		if err != nil {
			return err
		}
		if reg.Name != name {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindGlobalVaultNameByID:
		_, vid, err := prefix.ParseGlobalVaultNameByIDKey(key)
		if err != nil {
			return err
		}
		reg, err := DecodeVaultRegistration(value)
		if err != nil {
			return err
		}
		if reg.VaultID != [16]byte(vid) {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindGlobalAdminUser, prefix.KindGlobalAPIKey, prefix.KindGlobalCapability, prefix.KindGlobalAPIKeyVaultIdx, prefix.KindGlobalCapabilityVaultIdx, prefix.KindGlobalVaultConfig, prefix.KindGlobalBulkStagingJob:
		return validateDomain(key, value)
	case prefix.KindGlobalLegacyTruncatedVerifier, prefix.KindGlobalLegacyOpReceiptLocator, prefix.KindGlobalSealedLegacyArchive:
		_, err := DecodeImportedFields(key, value)
		return err
	default:
		return ErrPrefixKindMismatch
	}
}

func validateAuthValue(key, value []byte) error {
	switch key[49] {
	case prefix.KindAuthHeaderV2:
		_, id, err := prefix.ParseHeaderV2Key(key)
		if err != nil {
			return err
		}
		h, err := DecodeHeaderV2(value)
		if err != nil {
			return err
		}
		if h.ID != [16]byte(id) {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthBodyV2:
		_, err := DecodeBodyV2(value)
		return err
	case prefix.KindAuthHardDeleteFence:
		_, err := DecodeHardDeleteFence(value)
		return err
	case prefix.KindAuthContentOwner, prefix.KindAuthUpsertOwner:
		_, err := DecodeOwnerPointer(value)
		return err
	case prefix.KindAuthDigestState:
		_, _, stage, _, err := prefix.ParseDigestStateKey(key)
		if err != nil {
			return err
		}
		ds, err := DecodeDigestState(value)
		if err != nil {
			return err
		}
		if ds.Stage != stage {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthProvenance:
		_, err := DecodeProvenance(value)
		return err
	case prefix.KindAuthAssocEdge:
		_, _, relType, _, err := prefix.ParseAssocEdgeKey(key)
		if err != nil {
			return err
		}
		edge, err := DecodeAssocEdge(value)
		if err != nil {
			return err
		}
		if uint16(edge.RelType) != relType {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthArchiveAssoc:
		_, _, relType, _, err := prefix.ParseArchiveAssocKey(key)
		if err != nil {
			return err
		}
		edge, err := DecodeAssocEdge(value)
		if err != nil {
			return err
		}
		if uint16(edge.RelType) != relType {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthLineageMember:
		_, err := DecodeLineageMember(value)
		return err
	case prefix.KindAuthLineageHead:
		_, lid, err := prefix.ParseLineageHeadKey(key)
		if err != nil {
			return err
		}
		head, err := DecodeLineageHead(value)
		if err != nil {
			return err
		}
		if head.LineageID != [16]byte(lid) {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthSupersedeDecl:
		_, pred, succ, err := prefix.ParseSupersedeDeclKey(key)
		if err != nil {
			return err
		}
		d, err := DecodeSupersedeDecl(value)
		if err != nil {
			return err
		}
		if d.PredID != [16]byte(pred) || d.SuccID != [16]byte(succ) {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthLineageConflict:
		_, lid, err := prefix.ParseLineageConflictKey(key)
		if err != nil {
			return err
		}
		c, err := DecodeLineageConflict(value)
		if err != nil {
			return err
		}
		if c.LineageID != [16]byte(lid) {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthEntity:
		_, name, err := prefix.ParseEntityKey(key)
		if err != nil {
			return err
		}
		rec, err := DecodeEntityRecord(value)
		if err != nil {
			return err
		}
		if rec.Name != name {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthEntityMention:
		if _, _, ent, err := prefix.ParseEntityMentionKey(key); err != nil || ent == "" {
			return prefix.ErrInvalidKey
		}
		return DecodeMarker(value)
	case prefix.KindAuthRelationship:
		_, _, from, pred, to, err := prefix.ParseRelationshipKey(key)
		if err != nil {
			return err
		}
		rec, err := DecodeRelationshipRecord(value)
		if err != nil {
			return err
		}
		if rec.From != from || rec.Predicate != pred || rec.To != to {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthCoOccurrence:
		if _, a, b, err := prefix.ParseCoOccurrenceKey(key); err != nil || a == "" || b == "" || !(a < b) {
			return prefix.ErrInvalidKey
		}
		_, err := DecodeCoOccurrence(value)
		return err
	case prefix.KindAuthSpaceSpec:
		_, spaceID, err := prefix.ParseSpaceSpecKey(key)
		if err != nil {
			return err
		}
		spec, err := DecodeSpaceSpec(value)
		if err != nil {
			return err
		}
		if !spec.IsDimensionStub() && spec.SpaceID() != [32]byte(spaceID) {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthVector:
		_, err := DecodeVector(value)
		return err
	case prefix.KindAuthActiveSpacePtr:
		ptr, err := DecodeActiveSpacePtr(value)
		if err != nil {
			return err
		}
		if !ptr.Valid() && ptr != (ActiveSpacePtr{Epoch: 1}) {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindAuthContradiction, prefix.KindAuthPASTransition, prefix.KindAuthOrdinal, prefix.KindAuthEpisode, prefix.KindAuthEpisodeFrame, prefix.KindAuthCoherence, prefix.KindAuthVaultWeights:
		return validateDomain(key, value)
	default:
		return ErrPrefixKindMismatch
	}
}

func validateIdxValue(key, value []byte) error {
	switch key[49] {
	case prefix.KindIdxVaultStats:
		_, err := DecodeVaultStats(value)
		return err
	case prefix.KindIdxState, prefix.KindIdxCreated, prefix.KindIdxTagExact,
		prefix.KindIdxRawTagRange, prefix.KindIdxCreator, prefix.KindIdxRelevanceBucket,
		prefix.KindIdxLastAccess, prefix.KindIdxEntityTimelineRev, prefix.KindIdxRelEntityRev,
		prefix.KindIdxFTSTrigram:
		return DecodeMarker(value)
	case prefix.KindIdxDenseOrdinal:
		_, err := DecodeDenseOrdinal(value)
		return err
	case prefix.KindIdxRetiredBitmapPage:
		_, err := DecodeRetiredBitmapPage(value)
		return err
	case prefix.KindIdxAssocFwdSorted:
		_, _, comp, relType, _, err := prefix.ParseAssocFwdSortedKey(key)
		if err != nil {
			return err
		}
		edge, err := DecodeAssocEdge(value)
		if err != nil {
			return err
		}
		if uint16(edge.RelType) != relType || prefix.WeightComplement(edge.Weight) != comp {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindIdxAssocRevSorted:
		_, _, comp, relType, _, err := prefix.ParseAssocRevSortedKey(key)
		if err != nil {
			return err
		}
		edge, err := DecodeAssocEdge(value)
		if err != nil {
			return err
		}
		if uint16(edge.RelType) != relType || prefix.WeightComplement(edge.Weight) != comp {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindIdxLineagePath:
		_, err := DecodeLineagePath(value)
		return err
	case prefix.KindIdxFTSDocLedger:
		_, err := DecodeFTSDocLedger(value)
		return err
	case prefix.KindIdxFTSPosting:
		_, _, field, _, err := prefix.ParseFTSPostingKey(key)
		if err != nil {
			return err
		}
		p, err := DecodeFTSPosting(value)
		if err != nil {
			return err
		}
		if p.Field != field {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindIdxFTSTermDF:
		_, err := DecodeFTSTermDF(value)
		return err
	case prefix.KindIdxFTSStats:
		_, err := DecodeFTSStats(value)
		return err
	case prefix.KindIdxChangedVectorDelta:
		d, err := DecodeChangedVectorDelta(value)
		if err != nil {
			return err
		}
		if d.Op != VectorDeltaUpsert && d.Op != VectorDeltaDelete {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindIdxOrderedVectorDelta:
		op, err := DecodeOrderedVectorDelta(value)
		if err != nil {
			return err
		}
		if op != VectorDeltaUpsert && op != VectorDeltaDelete {
			return ErrMalformedPayload
		}
		return nil
	default:
		return ErrPrefixKindMismatch
	}
}

func validatePrivValue(key, value []byte) error {
	switch key[49] {
	case prefix.KindPrivIdempotencyReceipt:
		_, err := DecodeIdempotencyReceipt(value)
		return err
	case prefix.KindPrivAdvisoryLease:
		_, err := DecodeAdvisoryLease(value)
		return err
	case prefix.KindPrivWorkJob:
		_, id, stage, spaceID, inputRev, err := prefix.ParseWorkJobKey(key)
		if err != nil {
			return err
		}
		job, err := DecodeWorkJob(value)
		if err != nil {
			return err
		}
		if job.EngramID != [16]byte(id) || job.Stage != stage || job.SpaceID != [32]byte(spaceID) || job.InputRev != inputRev {
			return ErrMalformedPayload
		}
		return nil
	case prefix.KindPrivWorkDueIdx:
		return DecodeMarker(value)
	case prefix.KindPrivSpaceObligation, prefix.KindPrivSpaceTransitionCursor, prefix.KindPrivCalibrationSnapshot:
		return validatePrivateSpaceValue(key, value)
	case prefix.KindPrivDreamState, prefix.KindPrivRecallEvent, prefix.KindPrivRecallReadOnlyHeader, prefix.KindPrivRecallLabel, prefix.KindPrivRecallDayMarker, prefix.KindPrivProspectiveIntent, prefix.KindPrivPendingEffectBundle:
		return validateDomain(key, value)
	default:
		return ErrPrefixKindMismatch
	}
}
