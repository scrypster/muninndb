package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

const DigestEntitiesFlag = 0x08

type ManualEnrichmentWrite struct {
	Summary          string
	KeyPoints        []string
	MemoryType       string
	TypeLabel        string
	Entities         []EntityRecord
	Relationships    []RelationshipRecord
	Source           string
	StageFlags       uint16
	BumpStages       uint16
	ExplicitEntities bool
}

type EntityStage struct {
	Records  []EntityRecord
	Source   string
	Explicit bool
}

func (ps *PebbleStore) ApplyEntityStage(ctx context.Context, ws [8]byte, id ULID, stage EntityStage) error {
	unlock := ps.LockEngram(id)
	defer unlock()
	return ps.ApplyEntityStageLocked(ctx, ws, id, stage)
}

func (ps *PebbleStore) ApplyEntityStageLocked(ctx context.Context, ws [8]byte, id ULID, stage EntityStage) error {
	rawBytes, err := ps.readEngramBytes(ws, id)
	if err != nil {
		return err
	}
	erfEng, err := erf.Decode(rawBytes)
	if err != nil {
		return fmt.Errorf("decode engram: %w", err)
	}
	eng := fromERFEngram(erfEng)
	flags, revs, err := ps.getDigestStateRaw(ws, id)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return fmt.Errorf("read entity stage flags: %w", err)
	}
	if flags&DigestEntitiesFlag != 0 && !stage.Explicit {
		return nil
	}

	records := make(map[[8]byte]EntityRecord, len(stage.Records))
	for _, record := range stage.Records {
		hash := keys.EntityNameHash(record.Name)
		if prev, found := records[hash]; !found || record.Confidence > prev.Confidence {
			records[hash] = record
		}
	}
	hashes := slices.SortedFunc(maps.Keys(records), func(a, b [8]byte) int { return bytes.Compare(a[:], b[:]) })

	var entities, pairs stripeSet
	for i, h := range hashes {
		if err := ctx.Err(); err != nil {
			return err
		}
		entities.add(keys.EntityKey(ws, h))
		for _, other := range hashes[:i] {
			pairs.add(keys.CoOccurrenceKey(ws, other, h))
		}
	}
	unlockEntities := entities.lock(&ps.entityLocks)
	defer unlockEntities()
	unlockPairs := pairs.lock(&ps.coOccurrenceLocks)
	defer unlockPairs()

	now := time.Now()
	if !now.After(eng.UpdatedAt) {
		now = eng.UpdatedAt.Add(time.Nanosecond)
	}
	if err := erf.PatchUpdatedAt(rawBytes, now); err != nil {
		return fmt.Errorf("patch engram updated_at: %w", err)
	}
	erfBytes := rawBytes

	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(keys.EngramKey(ws, [16]byte(id)), erfBytes, nil); err != nil {
		return fmt.Errorf("set engram: %w", err)
	}
	metaSlice := erfBytes
	if len(metaSlice) > erf.MetaKeySize {
		metaSlice = metaSlice[:erf.MetaKeySize]
	}
	if err := batch.Set(keys.MetaKey(ws, [16]byte(id)), metaSlice, nil); err != nil {
		return fmt.Errorf("set engram meta: %w", err)
	}

	linked := make([]bool, len(hashes))
	for i, h := range hashes {
		record := records[h]
		link, err := Get(ps.db, keys.EntityEngramLinkKey(ws, id, h))
		if err != nil {
			return fmt.Errorf("read entity link: %w", err)
		}
		linked[i] = link != nil
		update := entityUpdate{source: stage.Source, linked: linked[i], explicit: stage.Explicit}
		if err := ps.writeEntityRecord(ctx, batch, ws, record, update); err != nil {
			return fmt.Errorf("upsert entity %q: %w", record.Name, err)
		}
		if !linked[i] || (stage.Explicit && string(link) != record.Name) {
			if err := writeEntityEngramLink(batch, ws, id, record.Name); err != nil {
				return err
			}
		}
		for j, other := range hashes[:i] {
			newPair := !linked[i] || !linked[j]
			if err := ps.writeCoOccurrence(batch, keys.CoOccurrenceKey(ws, other, h), records[other].Name, record.Name, newPair); err != nil {
				return fmt.Errorf("increment entity co-occurrence: %w", err)
			}
		}
	}
	revs.Entities++
	if err := ps.writeVaultDigestState(batch, ws, id, flags|DigestEntitiesFlag, revs); err != nil {
		return fmt.Errorf("set entity stage flags: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return fmt.Errorf("commit entity stage: %w", err)
	}
	ps.replicateBatch(batch)
	return nil
}

func (ps *PebbleStore) ApplyManualEnrichment(ctx context.Context, ws [8]byte, id ULID, w ManualEnrichmentWrite) (*Engram, uint16, DigestStageRevs, error) {
	unlock := ps.LockEngram(id)
	defer unlock()
	return ps.ApplyManualEnrichmentLocked(ctx, ws, id, w)
}

func (ps *PebbleStore) ApplyManualEnrichmentLocked(ctx context.Context, ws [8]byte, id ULID, w ManualEnrichmentWrite) (*Engram, uint16, DigestStageRevs, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, DigestStageRevs{}, err
	}
	rawBytes, err := ps.readEngramBytes(ws, id)
	if err != nil {
		return nil, 0, DigestStageRevs{}, fmt.Errorf("get engram: %w", err)
	}
	erfEng, err := erf.Decode(rawBytes)
	if err != nil {
		return nil, 0, DigestStageRevs{}, fmt.Errorf("get engram: decode engram: %w", err)
	}
	eng := fromERFEngram(erfEng)
	flags, revs, flagsErr := ps.getDigestStateRaw(ws, [16]byte(id))
	if flagsErr != nil {
		if !errors.Is(flagsErr, pebble.ErrNotFound) {
			return nil, 0, DigestStageRevs{}, fmt.Errorf("read digest flags: %w", flagsErr)
		}
		flags = 0
		revs = DigestStageRevs{}
	}
	testRMWPoint("ApplyManualEnrichment:afterRead", ws, id)

	source := w.Source
	if source == "" {
		source = "mcp_agent"
	}

	records := make(map[[8]byte]EntityRecord, len(w.Entities))
	for _, record := range w.Entities {
		hash := keys.EntityNameHash(record.Name)
		if prev, found := records[hash]; !found || record.Confidence > prev.Confidence {
			records[hash] = record
		}
	}
	hashes := slices.SortedFunc(maps.Keys(records), func(a, b [8]byte) int { return bytes.Compare(a[:], b[:]) })

	var entities, pairs stripeSet
	for i, h := range hashes {
		if err := ctx.Err(); err != nil {
			return nil, 0, DigestStageRevs{}, err
		}
		entities.add(keys.EntityKey(ws, h))
		for _, other := range hashes[:i] {
			pairs.add(keys.CoOccurrenceKey(ws, other, h))
		}
	}
	unlockEntities := entities.lock(&ps.entityLocks)
	defer unlockEntities()
	unlockPairs := pairs.lock(&ps.coOccurrenceLocks)
	defer unlockPairs()

	digestFieldsChanged := false
	if w.Summary != "" {
		eng.Summary = w.Summary
		digestFieldsChanged = true
	}
	if len(w.KeyPoints) > 0 {
		eng.KeyPoints = append([]string(nil), w.KeyPoints...)
		digestFieldsChanged = true
	}
	if w.MemoryType != "" {
		if mt, ok := ParseMemoryType(w.MemoryType); ok {
			eng.MemoryType = mt
			digestFieldsChanged = true
		}
	}
	if w.TypeLabel != "" {
		eng.TypeLabel = w.TypeLabel
		digestFieldsChanged = true
	}
	now := time.Now()
	if !now.After(eng.UpdatedAt) {
		now = eng.UpdatedAt.Add(time.Nanosecond)
	}
	eng.UpdatedAt = now

	var erfBytes []byte
	if digestFieldsChanged {
		erfBytes, err = encodeRecordPreservingInline(eng, rawBytes)
		if err != nil {
			return nil, 0, DigestStageRevs{}, fmt.Errorf("encode engram: %w", err)
		}
	} else {
		if err := erf.PatchUpdatedAt(rawBytes, now); err != nil {
			return nil, 0, DigestStageRevs{}, fmt.Errorf("patch engram updated_at: %w", err)
		}
		erfBytes = rawBytes
	}

	batch := ps.db.NewBatch()
	defer batch.Close()

	if err := batch.Set(keys.EngramKey(ws, [16]byte(id)), erfBytes, nil); err != nil {
		return nil, 0, DigestStageRevs{}, fmt.Errorf("set engram: %w", err)
	}
	metaSlice := erfBytes
	if len(metaSlice) > erf.MetaKeySize {
		metaSlice = metaSlice[:erf.MetaKeySize]
	}
	if err := batch.Set(keys.MetaKey(ws, [16]byte(id)), metaSlice, nil); err != nil {
		return nil, 0, DigestStageRevs{}, fmt.Errorf("set engram meta: %w", err)
	}

	linked := make([]bool, len(hashes))
	for i, h := range hashes {
		record := records[h]
		link, err := Get(ps.db, keys.EntityEngramLinkKey(ws, id, h))
		if err != nil {
			return nil, 0, DigestStageRevs{}, fmt.Errorf("read entity link: %w", err)
		}
		linked[i] = link != nil
		update := entityUpdate{source: source, linked: linked[i], explicit: w.ExplicitEntities}
		if err := ps.writeEntityRecord(ctx, batch, ws, record, update); err != nil {
			return nil, 0, DigestStageRevs{}, fmt.Errorf("upsert entity %q: %w", record.Name, err)
		}
		if !linked[i] || (w.ExplicitEntities && string(link) != record.Name) {
			if err := writeEntityEngramLink(batch, ws, id, record.Name); err != nil {
				return nil, 0, DigestStageRevs{}, err
			}
		}
		for j, other := range hashes[:i] {
			newPair := !linked[i] || !linked[j]
			if err := ps.writeCoOccurrence(batch, keys.CoOccurrenceKey(ws, other, h), records[other].Name, record.Name, newPair); err != nil {
				return nil, 0, DigestStageRevs{}, fmt.Errorf("increment entity co-occurrence: %w", err)
			}
		}
	}

	for _, rel := range w.Relationships {
		if rel.Source == "" {
			rel.Source = source
		}
		if err := ps.writeRelationshipRecord(batch, ws, [16]byte(id), rel); err != nil {
			return nil, 0, DigestStageRevs{}, fmt.Errorf("upsert relationship %q: %w", rel.RelType, err)
		}
	}

	flags |= w.StageFlags
	if w.BumpStages&digestEntitiesFlag != 0 {
		revs.Entities++
	}
	if w.BumpStages&digestRelationshipsFlag != 0 {
		revs.Relationships++
	}
	if w.BumpStages&digestClassifiedFlag != 0 {
		revs.Classification++
	}
	if w.BumpStages&digestSummarizedFlag != 0 {
		revs.Summary++
	}
	if err := ps.writeVaultDigestState(batch, ws, [16]byte(id), flags, revs); err != nil {
		return nil, 0, DigestStageRevs{}, fmt.Errorf("set digest state: %w", err)
	}

	testRMWPoint("ApplyManualEnrichment:beforeCommit", ws, id)
	if err := ctx.Err(); err != nil {
		return nil, 0, DigestStageRevs{}, err
	}
	if err := ps.commitBatch(batch, pebble.NoSync); err != nil {
		return nil, 0, DigestStageRevs{}, fmt.Errorf("commit enrichment: %w", err)
	}
	ps.replicateBatch(batch)
	return eng, flags, revs, nil
}
