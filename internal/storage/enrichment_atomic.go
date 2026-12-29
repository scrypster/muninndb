package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

const (
	DigestEmbedFlag         uint16 = 0x02
	DigestEnrichFlag        uint16 = digestEnrichFlag
	DigestRelationshipsFlag uint16 = digestRelationshipsFlag
	AllEnrichmentStageFlags uint16 = digestEnrichmentStageMask
)

var (
	ErrSupersededDeleted  = errors.New("enrichment superseded or engram deleted")
	ErrEnrichmentConflict = errors.New("enrichment conflict")
)

type EnrichmentBundle struct {
	ApplyDigest       bool
	ApplySummary      bool
	ApplyClassify     bool
	Summary           string
	KeyPoints         []string
	MemoryType        string
	TypeLabel         string
	ApplyEntities     bool
	Entities          []EntityRecord
	ApplyRelations    bool
	Relationships     []RelationshipRecord
	Source            string
	Explicit          bool
	RequireLive       bool
	ExpectedInputHash [32]byte
	ExpectedUpdatedAt time.Time
	ExtraDigestFlags  uint16
	FailedStageFlags  uint16
}

type EnrichmentApplyOutcome struct {
	StageRevs            DigestStageRevs
	AppliedStages        uint16
	AppliedRelationships int
	SkippedRelationships int
	UpdatedAt            time.Time
	DigestFlags          uint16
}

type EmbeddingAutoLink struct {
	TargetID ULID
	Weight   float32
}

func EnrichmentTargetLive(eng *Engram, now time.Time) bool {
	return eng != nil && eng.State != StateSoftDeleted && eng.State != StateArchived &&
		(eng.ValidUntil.IsZero() || eng.ValidUntil.After(now))
}

func EnrichmentInputHash(eng *Engram) [32]byte {
	if eng == nil {
		return [32]byte{}
	}
	h := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(eng.Concept)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(eng.Concept))
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(eng.Content)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(eng.Content))
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func (ps *PebbleStore) commitReplicatedBatch(batch *pebble.Batch) error {
	if ps.repLogCommit != nil {
		return ps.repLogCommit(batch, func() error { return ps.commitBatch(batch, pebble.Sync) })
	}
	if ps.repLogAppend != nil {
		return fmt.Errorf("replicated enrichment requires RepLogCommit to commit atomically")
	}
	return ps.commitBatch(batch, pebble.NoSync)
}

func (ps *PebbleStore) ApplyEnrichmentAtomic(ctx context.Context, ws [8]byte, id ULID, bundle EnrichmentBundle) error {
	_, err := ps.ApplyEnrichmentAtomicWithOutcome(ctx, ws, id, bundle)
	return err
}

func (ps *PebbleStore) ApplyEnrichmentAtomicWithOutcome(ctx context.Context, ws [8]byte, id ULID, bundle EnrichmentBundle) (EnrichmentApplyOutcome, error) {
	unlock := ps.LockEngram(id)
	defer unlock()

	return ps.ApplyEnrichmentAtomicLocked(ctx, ws, id, bundle)
}

func (ps *PebbleStore) ApplyEnrichmentAtomicLocked(ctx context.Context, ws [8]byte, id ULID, bundle EnrichmentBundle) (EnrichmentApplyOutcome, error) {
	if err := ctx.Err(); err != nil {
		return EnrichmentApplyOutcome{}, err
	}
	raw, err := ps.readEngramBytes(ws, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) && bundle.RequireLive {
			return EnrichmentApplyOutcome{}, ErrSupersededDeleted
		}
		return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: get engram: %w", err)
	}

	record, err := erf.Decode(raw)
	if err != nil {
		return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: decode engram: %w", err)
	}
	eng := fromERFEngram(record)
	now := ps.now()
	if bundle.RequireLive {
		if !EnrichmentTargetLive(eng, now) {
			return EnrichmentApplyOutcome{}, ErrSupersededDeleted
		}
		if bundle.ExpectedInputHash != ([32]byte{}) && EnrichmentInputHash(eng) != bundle.ExpectedInputHash {
			return EnrichmentApplyOutcome{}, ErrSupersededDeleted
		}
	}
	if !bundle.ExpectedUpdatedAt.IsZero() && !eng.UpdatedAt.UTC().Equal(bundle.ExpectedUpdatedAt.UTC()) {
		return EnrichmentApplyOutcome{}, fmt.Errorf("%w: engram updated at %s, expected %s",
			ErrEnrichmentConflict,
			eng.UpdatedAt.UTC().Format(time.RFC3339Nano),
			bundle.ExpectedUpdatedAt.UTC().Format(time.RFC3339Nano))
	}

	flags, revs, err := ps.getDigestStateRaw(ws, id)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: read digest flags: %w", err)
	}

	testRMWPoint("ApplyManualEnrichment:afterRead", ws, id)
	writeEntities := bundle.ApplyEntities && (bundle.Explicit || flags&DigestEntitiesFlag == 0)
	writeRelations := bundle.ApplyRelations && (bundle.Explicit || (flags&DigestRelationshipsFlag == 0 && (writeEntities || flags&DigestEntitiesFlag != 0)))
	wantSummary := bundle.ApplySummary || (bundle.ApplyDigest && (bundle.Summary != "" || len(bundle.KeyPoints) > 0))
	wantClassify := bundle.ApplyClassify || (bundle.ApplyDigest && (bundle.MemoryType != "" || bundle.TypeLabel != ""))
	writeSummary := wantSummary && (bundle.Explicit || (flags&digestSummarizedFlag == 0 && eng.Summary == "" && len(eng.KeyPoints) == 0))
	writeClassify := wantClassify && (bundle.Explicit || (flags&digestClassifiedFlag == 0 && eng.MemoryType == TypeFact && eng.TypeLabel == ""))

	var hashes [][8]byte
	var records map[[8]byte]EntityRecord
	if writeEntities {
		records = make(map[[8]byte]EntityRecord, len(bundle.Entities))
		for _, record := range bundle.Entities {
			hash := keys.EntityNameHash(record.Name)
			if prev, found := records[hash]; !found || record.Confidence > prev.Confidence {
				records[hash] = record
			}
		}
		hashes = slices.SortedFunc(maps.Keys(records), func(a, b [8]byte) int { return bytes.Compare(a[:], b[:]) })

		var entitySet, pairSet stripeSet
		for i, h := range hashes {
			entitySet.add(keys.EntityKey(ws, h))
			for _, other := range hashes[:i] {
				pairSet.add(keys.CoOccurrenceKey(ws, other, h))
			}
		}
		unlockEntities := entitySet.lock(&ps.entityLocks)
		defer unlockEntities()
		unlockPairs := pairSet.lock(&ps.coOccurrenceLocks)
		defer unlockPairs()
	}

	var acceptedEntities map[[8]byte]string
	if writeRelations {
		acceptedEntities = make(map[[8]byte]string)
		accept := func(name string) error {
			acceptedEntities[keys.EntityNameHash(name)] = name
			return nil
		}
		if err := ps.ScanEngramEntities(ctx, ws, id, accept); err != nil {
			return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: scan committed entities: %w", err)
		}
		if bundle.Explicit && !writeEntities && len(acceptedEntities) == 0 && flags&DigestEntitiesFlag == 0 && revs.Entities == 0 {
			if err := ps.scanPendingEvolveEntities(ctx, ws, id, accept); err != nil {
				return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: scan pending evolve entities: %w", err)
			}
		}
		if writeEntities {
			for _, h := range hashes {
				acceptedEntities[h] = records[h].Name
			}
		}
	}

	batch := ps.db.NewBatch()
	defer batch.Close()

	var completedStages uint16
	if writeSummary || writeClassify {
		if writeSummary {
			if bundle.Summary != "" {
				eng.Summary = bundle.Summary
			}
			if len(bundle.KeyPoints) > 0 {
				eng.KeyPoints = append([]string(nil), bundle.KeyPoints...)
			}
			flags |= digestSummarizedFlag
			completedStages |= digestSummarizedFlag
		}
		if writeClassify {
			if bundle.MemoryType != "" {
				if mt, ok := ParseMemoryType(bundle.MemoryType); ok {
					eng.MemoryType = mt
				}
			}
			if bundle.TypeLabel != "" {
				eng.TypeLabel = bundle.TypeLabel
			}
			flags |= digestClassifiedFlag
			completedStages |= digestClassifiedFlag
		}
	}

	if writeEntities {
		linked := make([]bool, len(hashes))
		for i, h := range hashes {
			record := records[h]
			link, err := Get(ps.db, keys.EntityEngramLinkKey(ws, id, h))
			if err != nil {
				return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: read entity link: %w", err)
			}
			linked[i] = link != nil
			update := entityUpdate{source: bundle.Source, linked: linked[i], explicit: bundle.Explicit}
			if err := ps.writeEntityRecord(ctx, batch, ws, record, update); err != nil {
				return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: upsert entity %q: %w", record.Name, err)
			}
			if !linked[i] || (bundle.Explicit && string(link) != record.Name) {
				if err := writeEntityEngramLink(batch, ws, id, record.Name); err != nil {
					return EnrichmentApplyOutcome{}, err
				}
			}
			for j, other := range hashes[:i] {
				newPair := !linked[i] || !linked[j]
				if err := ps.writeCoOccurrence(batch, keys.CoOccurrenceKey(ws, other, h), records[other].Name, record.Name, newPair); err != nil {
					return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: increment co-occurrence: %w", err)
				}
			}
		}
		flags |= DigestEntitiesFlag
		completedStages |= DigestEntitiesFlag
	}

	appliedRels := 0
	skippedRels := 0
	if writeRelations {
		for _, rel := range bundle.Relationships {
			fromCanon, okFrom := acceptedEntities[keys.EntityNameHash(rel.FromEntity)]
			toCanon, okTo := acceptedEntities[keys.EntityNameHash(rel.ToEntity)]
			if !okFrom || !okTo {
				skippedRels++
				continue
			}
			rel.FromEntity = fromCanon
			rel.ToEntity = toCanon
			rel.Source = bundle.Source
			if err := ps.writeRelationshipRecord(batch, ws, id, rel); err != nil {
				return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: relationship %q->%q (%s): %w", rel.FromEntity, rel.ToEntity, rel.RelType, err)
			}
			appliedRels++
		}
		if len(bundle.Relationships) == 0 || appliedRels > 0 {
			flags |= DigestRelationshipsFlag
			completedStages |= DigestRelationshipsFlag
		}
	}

	flags |= bundle.ExtraDigestFlags & digestVaultScopedMask
	completedStages |= bundle.ExtraDigestFlags & AllEnrichmentStageFlags
	for _, bit := range []uint16{DigestEntitiesFlag, DigestRelationshipsFlag, digestClassifiedFlag, digestSummarizedFlag} {
		if completedStages&bit != 0 {
			if err := batch.Delete(keys.DigestFailureKey(ws, id, bit), nil); err != nil {
				return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: clear stage failure: %w", err)
			}
		}
	}
	if bundle.FailedStageFlags != 0 {
		inputHash := EnrichmentInputHash(eng)
		for _, bit := range []uint16{DigestEmbedFlag, DigestEntitiesFlag, DigestRelationshipsFlag, digestClassifiedFlag, digestSummarizedFlag} {
			if bundle.FailedStageFlags&bit != 0 && completedStages&bit == 0 {
				if err := batch.Set(keys.DigestFailureKey(ws, id, bit), inputHash[:], nil); err != nil {
					return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: set stage failure 0x%x: %w", bit, err)
				}
			}
		}
	}
	if completedStages != 0 || (bundle.Explicit && writeRelations) {
		if !now.After(eng.UpdatedAt) {
			now = eng.UpdatedAt.Add(time.Nanosecond)
		}
		eng.UpdatedAt = now
		if writeSummary || writeClassify {
			raw, err = encodeRecordPreservingInline(eng, raw)
		} else {
			err = erf.PatchUpdatedAt(raw, now)
		}
		if err != nil {
			return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: encode engram: %w", err)
		}
		if err := batch.Set(keys.EngramKey(ws, id), raw, nil); err != nil {
			return EnrichmentApplyOutcome{}, err
		}
		if err := batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(raw), nil); err != nil {
			return EnrichmentApplyOutcome{}, err
		}
	}
	if completedStages&DigestEntitiesFlag != 0 {
		revs.Entities++
	}
	if completedStages&DigestRelationshipsFlag != 0 {
		revs.Relationships++
	}
	if completedStages&digestClassifiedFlag != 0 {
		revs.Classification++
	}
	if completedStages&digestSummarizedFlag != 0 {
		revs.Summary++
	}
	if completedStages != 0 || flags&DigestEnrichFlag != 0 {
		flags &^= legacyDigestEnrichFailed
	} else if bundle.FailedStageFlags&AllEnrichmentStageFlags == AllEnrichmentStageFlags {
		flags |= legacyDigestEnrichFailed
	}
	if err := ps.writeVaultDigestState(batch, ws, id, flags, revs); err != nil {
		return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: set digest state: %w", err)
	}

	testRMWPoint("ApplyEnrichmentAtomic", ws, id)
	testRMWPoint("ApplyManualEnrichment:beforeCommit", ws, id)
	if err := ctx.Err(); err != nil {
		return EnrichmentApplyOutcome{}, err
	}
	if err := ps.commitReplicatedBatch(batch); err != nil {
		return EnrichmentApplyOutcome{}, fmt.Errorf("ApplyEnrichmentAtomic: commit: %w", err)
	}
	return EnrichmentApplyOutcome{
		StageRevs:            revs,
		AppliedStages:        completedStages,
		AppliedRelationships: appliedRels,
		SkippedRelationships: skippedRels,
		UpdatedAt:            eng.UpdatedAt,
		DigestFlags:          flags,
	}, nil
}

const digestFailureValueLen = sha256.Size

func matchesDigestFailureRevision(val []byte, inputHash [32]byte) bool {
	return len(val) == digestFailureValueLen && bytes.Equal(val, inputHash[:])
}

func (ps *PebbleStore) MarkDigestStageFailed(ctx context.Context, ws [8]byte, id ULID, stageMask uint16, expectedInputHash [32]byte, expectedUpdatedAt time.Time) error {
	if stageMask == 0 {
		return nil
	}
	unlock := ps.LockEngram(id)
	defer unlock()

	eng, err := ps.GetEngramUncached(context.WithoutCancel(ctx), ws, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrSupersededDeleted
		}
		return fmt.Errorf("MarkDigestStageFailed: get engram: %w", err)
	}
	now := ps.now()
	if eng.State == StateSoftDeleted || eng.State == StateArchived {
		return ErrSupersededDeleted
	}
	if stageMask&DigestEmbedFlag == 0 && !eng.ValidUntil.IsZero() && !eng.ValidUntil.After(now) {
		return ErrSupersededDeleted
	}
	inputHash := EnrichmentInputHash(eng)
	if expectedInputHash != ([32]byte{}) && inputHash != expectedInputHash {
		return ErrSupersededDeleted
	}
	if !expectedUpdatedAt.IsZero() && !eng.UpdatedAt.UTC().Equal(expectedUpdatedAt.UTC()) {
		return ErrSupersededDeleted
	}

	batch := ps.db.NewBatch()
	defer batch.Close()
	for _, bit := range []uint16{DigestEmbedFlag, DigestEntitiesFlag, DigestRelationshipsFlag, digestClassifiedFlag, digestSummarizedFlag} {
		if stageMask&bit != 0 {
			if err := batch.Set(keys.DigestFailureKey(ws, id, bit), inputHash[:], nil); err != nil {
				return fmt.Errorf("MarkDigestStageFailed: set stage 0x%x: %w", bit, err)
			}
		}
	}
	if err := ps.commitReplicatedBatch(batch); err != nil {
		return fmt.Errorf("MarkDigestStageFailed: commit: %w", err)
	}
	return nil
}

func (ps *PebbleStore) FailedStagesForEngram(ctx context.Context, ws [8]byte, eng *Engram) (uint16, error) {
	if eng == nil {
		return 0, nil
	}
	return ps.failedStagesForEngramRaw(ctx, ws, eng.ID, EnrichmentInputHash(eng))
}

func (ps *PebbleStore) failedStagesForEngramRaw(ctx context.Context, ws [8]byte, id ULID, inputHash [32]byte) (uint16, error) {
	pfx := keys.DigestFailureEngramPrefix(ws, [16]byte(id))
	iter, err := ps.db.NewIter(&pebble.IterOptions{
		LowerBound: pfx,
		UpperBound: keys.PrefixUpperBound(pfx),
	})
	if err != nil {
		return 0, fmt.Errorf("FailedStagesForEngram: iter: %w", err)
	}
	defer iter.Close()

	var failed uint16
	for valid := iter.First(); valid; valid = iter.Next() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		k := iter.Key()
		if len(k) != 27 {
			continue
		}
		stage := uint16(k[25])<<8 | uint16(k[26])
		if matchesDigestFailureRevision(iter.Value(), inputHash) {
			failed |= stage
		}
	}
	return failed, iter.Error()
}

func (ps *PebbleStore) SetDigestFlagIfLive(ctx context.Context, ws [8]byte, id ULID, flag uint16, expectedInputHash [32]byte) error {
	unlock := ps.LockEngram(id)
	defer unlock()

	eng, err := ps.GetEngramUncached(context.WithoutCancel(ctx), ws, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrSupersededDeleted
		}
		return fmt.Errorf("SetDigestFlagIfLive: get engram: %w", err)
	}
	now := ps.now()
	if eng.State == StateSoftDeleted || eng.State == StateArchived {
		return ErrSupersededDeleted
	}
	if flag&DigestEmbedFlag == 0 && !eng.ValidUntil.IsZero() && !eng.ValidUntil.After(now) {
		return ErrSupersededDeleted
	}
	if expectedInputHash != ([32]byte{}) && EnrichmentInputHash(eng) != expectedInputHash {
		return ErrSupersededDeleted
	}

	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := ps.queueDigestFlags(batch, ws, id, flag); err != nil {
		return err
	}
	if batch.Count() == 0 {
		return nil
	}
	testRMWPoint("SetDigestFlagIfLive", ws, id)
	if err := ps.commitReplicatedBatch(batch); err != nil {
		return fmt.Errorf("SetDigestFlagIfLive: commit: %w", err)
	}
	return nil
}

func (ps *PebbleStore) ApplyEmbeddingAtomic(ctx context.Context, ws [8]byte, id ULID, vec []float32, flag uint16, expectedInputHash [32]byte, autoLinks []EmbeddingAutoLink) (bool, error) {
	return ps.applyEmbeddingAtomic(ctx, ws, id, vec, flag, expectedInputHash, autoLinks, nil)
}

func (ps *PebbleStore) RepairSpaceEmbedding(ctx context.Context, ws [8]byte, id ULID, vec []float32, hash [32]byte, searchable func(*Engram) bool) (bool, error) {
	return ps.applyEmbeddingAtomic(ctx, ws, id, vec, 0, hash, nil, searchable)
}

func (ps *PebbleStore) applyEmbeddingAtomic(ctx context.Context, ws [8]byte, id ULID, vec []float32, flag uint16, expectedInputHash [32]byte, autoLinks []EmbeddingAutoLink, repair func(*Engram) bool) (bool, error) {
	if len(vec) == 0 {
		return false, errors.New("apply embedding: empty vector")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	dimension := ps.holdEmbeddingDim(ws)
	defer dimension.release()
	if err := dimension.check(len(vec)); err != nil {
		return false, err
	}

	unlock := ps.LockEngram(id)
	defer unlock()

	validLinks := make([]EmbeddingAutoLink, 0, len(autoLinks))
	seenTargets := make(map[ULID]struct{}, len(autoLinks))
	var pairSet stripeSet
	for _, link := range autoLinks {
		if link.TargetID == id || link.Weight <= 0 {
			continue
		}
		if _, dup := seenTargets[link.TargetID]; dup {
			continue
		}
		seenTargets[link.TargetID] = struct{}{}
		validLinks = append(validLinks, link)
		pairSet.add(assocPairLockKey(ws, id, link.TargetID))
	}
	if len(pairSet.indices) > 0 {
		unlockPairs := pairSet.lock(&ps.assocGuardLocks)
		defer unlockPairs()
	}

	eng, err := ps.GetEngramUncached(context.WithoutCancel(ctx), ws, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, ErrSupersededDeleted
		}
		return false, fmt.Errorf("ApplyEmbeddingAtomic: get engram: %w", err)
	}
	if repair != nil {
		if !repair(eng) || len(eng.Embedding) > 0 {
			return false, ErrSupersededDeleted
		}
	} else if eng.State == StateSoftDeleted || eng.State == StateArchived {
		return false, ErrSupersededDeleted
	}
	if expectedInputHash != ([32]byte{}) && EnrichmentInputHash(eng) != expectedInputHash {
		return false, ErrSupersededDeleted
	}

	previous, err := ps.pointGet(keys.DigestFlagsKey(id))
	if err != nil {
		return false, fmt.Errorf("ApplyEmbeddingAtomic: read digest flags: %w", err)
	}
	prevFlags := decodeDigestFlags(previous)
	if flag != 0 && prevFlags&flag != 0 {
		return false, nil
	}

	engKey := keys.EngramKey(ws, id)
	raw, err := ps.pointGet(engKey)
	if err != nil {
		return false, fmt.Errorf("ApplyEmbeddingAtomic: read raw engram: %w", err)
	}
	if raw == nil {
		return false, ErrSupersededDeleted
	}
	if err := erf.CheckID(id, raw); err != nil {
		return false, err
	}
	if err := erf.CheckHeader(raw); err != nil {
		return false, err
	}
	if !erf.VerifyCRC32(raw) {
		return false, errors.New("invalid engram checksum")
	}
	if err := erf.PatchEmbedDim(raw, uint8(DimFromLen(len(vec)))); err != nil {
		return false, err
	}

	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(keys.EmbeddingKey(ws, id), erf.EncodeQuantizedEmbedding(vec), nil); err != nil {
		return false, err
	}
	if err := batch.Set(keys.HNSWNodeKey(ws, id, 0xFF), encodeHNSWVector(vec), nil); err != nil {
		return false, err
	}
	if err := batch.Set(engKey, raw, nil); err != nil {
		return false, err
	}
	if err := batch.Set(keys.MetaKey(ws, id), erf.MetaKeySlice(raw), nil); err != nil {
		return false, err
	}
	if err := batch.Set(keys.DigestFlagsKey(id), encodeDigestFlags(prevFlags|(flag&^digestVaultScopedMask)), nil); err != nil {
		return false, err
	}
	if err := batch.Delete(keys.DigestFailureKey(ws, id, DigestEmbedFlag), nil); err != nil {
		return false, err
	}
	for _, link := range validLinks {
		if !ps.engramExists(ws, [16]byte(link.TargetID)) {
			continue
		}
		if err := checkRelTypeCollision(ps.db, ws, [16]byte(id), link.Weight, [16]byte(link.TargetID), RelRelatesTo); err != nil {
			continue
		}
		assoc := Association{
			TargetID:          link.TargetID,
			RelType:           RelRelatesTo,
			Weight:            link.Weight,
			PeakWeight:        link.Weight,
			CoActivationCount: 1,
		}
		queueAssociation(batch, ws, id, link.TargetID, &assoc)
	}

	testRMWPoint("ApplyEmbeddingAtomic", ws, id)

	if err := ps.commitReplicatedBatch(batch); err != nil {
		return false, fmt.Errorf("ApplyEmbeddingAtomic: commit: %w", err)
	}
	if ps.repLogCommit == nil {
		if err := ps.syncWAL(); err != nil {
			return false, fmt.Errorf("ApplyEmbeddingAtomic: sync: %w", err)
		}
	}
	return true, nil
}

func encodeHNSWVector(vec []float32) []byte {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.BigEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func MissingEnrichmentStagesForScan(eng *Engram, flags uint16) uint16 {
	missing := AllEnrichmentStageFlags
	if eng.Summary != "" {
		missing &^= digestSummarizedFlag
	}
	if eng.MemoryType != TypeFact || eng.TypeLabel != "" {
		missing &^= digestClassifiedFlag
	}
	return missing &^ flags
}
