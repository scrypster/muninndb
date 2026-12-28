package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

const DigestEntitiesFlag = 0x08

type EntityStage struct {
	Records  []EntityRecord
	Source   string
	Explicit bool
}

func (ps *PebbleStore) ApplyEntityStage(ctx context.Context, ws [8]byte, id ULID, stage EntityStage) error {
	unlock := ps.LockEngram(id)
	defer unlock()
	if err := ps.RequireEngram(ws, id); err != nil {
		return err
	}
	flags, err := ps.getDigestFlagsRaw(id)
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

	batch := ps.db.NewBatch()
	defer batch.Close()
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
	if err := batch.Set(keys.DigestFlagsKey(id), encodeDigestFlags(flags|DigestEntitiesFlag), nil); err != nil {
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
