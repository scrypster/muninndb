package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/vmihailenco/msgpack/v5"
)

type VaultRepairGuard struct {
	Owner       string
	Incarnation string
}

func (ps *PebbleStore) VaultRepairGuard(ws [8]byte) (VaultRepairGuard, error) {
	ownerBytes, err := Get(ps.db, keys.VaultMetaKey(ws))
	if err != nil {
		return VaultRepairGuard{}, fmt.Errorf("vault repair guard: meta: %w", err)
	}
	incBytes, err := Get(ps.db, keys.VaultIncarnationKey(ws))
	if err != nil {
		return VaultRepairGuard{}, fmt.Errorf("vault repair guard: incarnation: %w", err)
	}
	return VaultRepairGuard{
		Owner:       string(ownerBytes),
		Incarnation: string(incBytes),
	}, nil
}

func (ps *PebbleStore) commitRepairBatch(batch *pebble.Batch, opts *pebble.WriteOptions) error {
	commit := func() error {
		return ps.commitBatch(batch, opts)
	}
	if ps.repLogCommit != nil {
		return ps.repLogCommit(batch, commit)
	}
	if err := commit(); err != nil {
		return err
	}
	ps.replicateBatch(batch)
	return nil
}

// GetEvolveRepairMark reads the per-vault evolve entity-link repair watermark
// (0x2B). Returns 0 if the vault has never completed a clean repair pass.
func (ps *PebbleStore) GetEvolveRepairMark(ctx context.Context, ws [8]byte) (uint8, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	val, closer, err := ps.db.Get(keys.EvolveRepairMarkKey(ws))
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return 0, nil
		}
		return 0, fmt.Errorf("get evolve repair mark: %w", err)
	}
	defer closer.Close()
	if len(val) == 0 {
		return 0, nil
	}
	return val[0], nil
}

// SetEvolveRepairMark records that a repair pass at the given version
// completed cleanly over the vault, so later boots can skip the full
// soft-deleted scan.
func (ps *PebbleStore) SetEvolveRepairMark(ctx context.Context, ws [8]byte, version uint8) error {
	ps.applierMu.Lock()
	defer ps.applierMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(keys.EvolveRepairMarkKey(ws), []byte{version}, nil); err != nil {
		return err
	}
	return ps.commitRepairBatch(batch, pebble.NoSync)
}

func (ps *PebbleStore) SetEvolveRepairMarkIfUnchanged(ctx context.Context, ws [8]byte, version uint8, expected VaultRepairGuard) (bool, error) {
	ps.applierMu.Lock()
	defer ps.applierMu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cur, err := ps.VaultRepairGuard(ws)
	if err != nil {
		return false, err
	}
	if cur != expected {
		return false, nil
	}
	batch := ps.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(keys.EvolveRepairMarkKey(ws), []byte{version}, nil); err != nil {
		return false, err
	}
	if err := ps.commitRepairBatch(batch, pebble.NoSync); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteEvolveRepairMark removes the 0x2B watermark for ws, so the next boot's
// startup pass re-scans the vault instead of trusting a prior clean pass.
//
// #761: this is the operator escape hatch for the rollback residual both
// repair watermarks document — a pre-fix binary run after the mark is written
// can accrue new damage the mark then masks, and the only recovery on record
// was bumping the repair-version constant (a recompile) or `ClearVault`
// (which drops the vault's data too). Deleting the mark is neither: both
// repairs are idempotent by design (re-running one that already succeeded is
// a no-op scan), so this is safe to call on a vault that does not need it.
// Deleting a key that is already absent is itself a no-op (Pebble Delete on a
// missing key does not error).
func (ps *PebbleStore) DeleteEvolveRepairMark(ctx context.Context, ws [8]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ps.db.Delete(keys.EvolveRepairMarkKey(ws), pebble.NoSync)
}

// RepairEvolveEntityCarry atomically writes the full carried entity set for a
// supersede-successor stripped by the pre-fix Evolve path (#622): all 0x20/0x23
// link keys, all 0x21/0x26 relationship keys, the 0x1F entity mention counts,
// the 0x24 co-occurrence counts, and the digest flag, in ONE Pebble batch. A
// successor is repaired completely or not at all — a kill mid-repair can never
// strand a partial link set that the "has any link" skip test would then treat
// as intact forever.
//
// Lock order: applierMu -> casLocks.For(succID) -> entityLocks (sorted stripes)
// -> coOccurrenceLocks (sorted stripes) -> repLogCommit. Initial staging runs
// unlocked so repair never acquires applierMu while holding a writer stripe;
// commitStagedRepairCarry then takes applierMu before the stripes, re-validates
// the live vault guard, 0x01 record, links, relationships and digest state,
// stages the 0x1F/0x24 ledger updates, and commits atomically. When cluster
// replication is configured, commits route through repLogCommit /
// replicateBatch so the leader's repair — including 0x1F and 0x24 ledger counts
// — replicates atomically in causal order and replays idempotently.
//
// Returns false if the successor no longer exists, the vault changed, or the
// successor already has links (all re-checked under lock) — nothing was written.
func (ps *PebbleStore) RepairEvolveEntityCarry(ctx context.Context, ws [8]byte, succID ULID, entityNames []string, rels []RelationshipRecord, digestFlag uint16) (bool, error) {
	entities := dedupeRepairEntities(entityNames)
	if len(entities) == 0 {
		return false, nil
	}

	staged, ok, err := ps.stageRepairEvolveCarry(ctx, ws, succID, entities, rels, digestFlag)
	if err != nil || !ok {
		return false, err
	}
	defer func() {
		if staged.batch != nil {
			staged.batch.Close()
		}
	}()

	testRMWPoint("RepairEvolveEntityCarry:beforeCommit", ws, succID)

	return ps.commitStagedRepairCarry(ctx, ws, succID, entities, rels, digestFlag, &staged)
}

func (ps *PebbleStore) scanPendingEvolveEntities(ctx context.Context, ws [8]byte, successor ULID, visit func(string) error) error {
	edges, err := ps.GetAssociationsFiltered(ctx, ws, []ULID{successor}, 2, map[RelType]struct{}{RelSupersedes: {}})
	if err != nil {
		return err
	}
	if len(edges[successor]) != 1 {
		return nil
	}
	predecessor := edges[successor][0].TargetID
	eng, err := ps.GetEngramUncached(ctx, ws, predecessor)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if eng.State != StateSoftDeleted {
		return nil
	}
	return ps.ScanEngramEntities(ctx, ws, predecessor, visit)
}

type repairEntity struct {
	name string
	hash [8]byte
}

type repairCoOccurrencePair struct {
	key    []byte
	canonA string
	canonB string
}

func dedupeRepairEntities(entityNames []string) []repairEntity {
	if len(entityNames) == 0 {
		return nil
	}
	seen := make(map[[8]byte]struct{}, len(entityNames))
	out := make([]repairEntity, 0, len(entityNames))
	for _, name := range entityNames {
		if name == "" {
			continue
		}
		hash := keys.EntityNameHash(name)
		if _, dup := seen[hash]; dup {
			continue
		}
		seen[hash] = struct{}{}
		out = append(out, repairEntity{name: name, hash: hash})
	}
	return out
}

type stagedRepairCarry struct {
	batch         *pebble.Batch
	guard         VaultRepairGuard
	origRawBytes  []byte
	rawFlags      uint16
	revs          DigestStageRevs
	writeRels     bool
	nextUpdatedAt time.Time
}

func (ps *PebbleStore) stageRepairEvolveCarry(ctx context.Context, ws [8]byte, succID ULID, entities []repairEntity, rels []RelationshipRecord, digestFlag uint16) (stagedRepairCarry, bool, error) {
	guard, err := ps.VaultRepairGuard(ws)
	if err != nil {
		return stagedRepairCarry{}, false, fmt.Errorf("repair evolve carry: vault guard: %w", err)
	}

	rawBytes, err := ps.readEngramBytes(ws, succID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return stagedRepairCarry{}, false, nil
		}
		return stagedRepairCarry{}, false, fmt.Errorf("repair evolve carry: re-read successor: %w", err)
	}
	origRawBytes := append([]byte(nil), rawBytes...)
	curEng, err := erf.Decode(rawBytes)
	if err != nil {
		return stagedRepairCarry{}, false, fmt.Errorf("repair evolve carry: decode successor: %w", err)
	}
	hasLinks, err := ps.hasAnyKeyWithPrefix(ctx, keys.EntityEngramLinkPrefix(ws, [16]byte(succID)))
	if err != nil {
		return stagedRepairCarry{}, false, fmt.Errorf("repair evolve carry: re-check links: %w", err)
	}
	if hasLinks {
		return stagedRepairCarry{}, false, nil
	}

	raw, revs, err := ps.getDigestStateRaw(ws, [16]byte(succID))
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return stagedRepairCarry{}, false, fmt.Errorf("repair evolve carry: read digest flags: %w", err)
	}
	if raw&digestEntitiesFlag != 0 || revs.Entities > 0 {
		return stagedRepairCarry{}, false, nil
	}

	writeRels := len(rels) > 0 && raw&digestRelationshipsFlag == 0 && revs.Relationships == 0
	if writeRels {
		hasExistingRels, err := ps.hasAnyKeyWithPrefix(ctx, keys.RelationshipEngramPrefix(ws, [16]byte(succID)))
		if err != nil {
			return stagedRepairCarry{}, false, fmt.Errorf("repair evolve carry: re-check relationships: %w", err)
		}
		if hasExistingRels {
			writeRels = false
		}
	}

	batch, nextUpdatedAt, err := ps.buildRepairCarryBatch(ws, succID, curEng, rawBytes, entities, rels, digestFlag, raw, revs, writeRels)
	if err != nil {
		return stagedRepairCarry{}, false, err
	}
	return stagedRepairCarry{
		batch:         batch,
		guard:         guard,
		origRawBytes:  origRawBytes,
		rawFlags:      raw,
		revs:          revs,
		writeRels:     writeRels,
		nextUpdatedAt: nextUpdatedAt,
	}, true, nil
}

func (ps *PebbleStore) buildRepairCarryBatch(ws [8]byte, succID ULID, curEng *erf.Engram, rawBytes []byte, entities []repairEntity, rels []RelationshipRecord, digestFlag uint16, raw uint16, revs DigestStageRevs, writeRels bool) (*pebble.Batch, time.Time, error) {
	nextUpdatedAt := deterministicRepairUpdatedAt(curEng)
	if err := erf.PatchUpdatedAt(rawBytes, nextUpdatedAt); err != nil {
		return nil, time.Time{}, fmt.Errorf("repair evolve carry: patch updated_at: %w", err)
	}

	batch := ps.db.NewBatch()
	if err := batch.Set(keys.EngramKey(ws, succID), rawBytes, nil); err != nil {
		batch.Close()
		return nil, time.Time{}, fmt.Errorf("repair evolve carry: set engram: %w", err)
	}
	if err := batch.Set(keys.MetaKey(ws, succID), erf.MetaKeySlice(rawBytes), nil); err != nil {
		batch.Close()
		return nil, time.Time{}, fmt.Errorf("repair evolve carry: set meta: %w", err)
	}
	for _, ent := range entities {
		if err := writeEntityEngramLink(batch, ws, succID, ent.name); err != nil {
			batch.Close()
			return nil, time.Time{}, err
		}
	}
	if writeRels {
		relUpdatedAt := nextUpdatedAt.UnixNano()
		for _, rec := range rels {
			if err := ps.writeRelationshipRecordAt(batch, ws, [16]byte(succID), rec, relUpdatedAt); err != nil {
				batch.Close()
				return nil, time.Time{}, err
			}
		}
	}
	nextFlags := raw | (digestFlag & digestEntitiesFlag) | digestEntitiesFlag
	revs.Entities++
	if writeRels {
		if digestFlag&digestRelationshipsFlag != 0 && hasSubstantiveRelationship(rels) {
			nextFlags |= digestRelationshipsFlag
		}
		revs.Relationships++
	}
	if err := ps.writeVaultDigestState(batch, ws, [16]byte(succID), nextFlags, revs); err != nil {
		batch.Close()
		return nil, time.Time{}, fmt.Errorf("repair evolve carry: set digest flag: %w", err)
	}
	return batch, nextUpdatedAt, nil
}

func (ps *PebbleStore) appendRepairLedgerUpdates(ctx context.Context, batch *pebble.Batch, ws [8]byte, succID ULID, entities []repairEntity, coPairs []repairCoOccurrencePair, nextUpdatedAt time.Time) error {
	updatedAtNs := nextUpdatedAt.UnixNano()
	for _, ent := range entities {
		existing, err := ps.GetEntityRecord(ctx, ws, ent.name)
		if err != nil {
			if errors.Is(err, ErrCorruptEntityRecord) {
				slog.Warn("storage: repair evolve carry: skipping corrupt entity record", "entity", ent.name, "engram", succID.String(), "err", err)
				continue
			}
			return fmt.Errorf("repair evolve carry: read entity %q: %w", ent.name, err)
		}
		if existing == nil {
			continue
		}
		existing.MentionCount++
		if existing.UpdatedAt < updatedAtNs {
			existing.UpdatedAt = updatedAtNs
		}
		val, err := msgpack.Marshal(existing)
		if err != nil {
			return fmt.Errorf("repair evolve carry: marshal entity %q: %w", ent.name, err)
		}
		if err := batch.Set(keys.EntityKey(ws, ent.hash), val, nil); err != nil {
			return fmt.Errorf("repair evolve carry: set entity %q: %w", ent.name, err)
		}
	}

	for _, pair := range coPairs {
		if err := ctx.Err(); err != nil {
			return err
		}
		existing, err := Get(ps.db, pair.key)
		if err != nil {
			return fmt.Errorf("repair evolve carry: read co-occurrence: %w", err)
		}
		var rec coOccurrenceRecord
		if existing != nil {
			if err := msgpack.Unmarshal(existing, &rec); err != nil {
				slog.Warn("storage: repair evolve carry: skipping corrupt co-occurrence record", "a", pair.canonA, "b", pair.canonB, "engram", succID.String(), "err", err)
				continue
			}
		} else {
			rec.NameA = pair.canonA
			rec.NameB = pair.canonB
		}
		rec.Count++
		val, err := msgpack.Marshal(rec)
		if err != nil {
			return fmt.Errorf("repair evolve carry: marshal co-occurrence: %w", err)
		}
		if err := batch.Set(pair.key, val, nil); err != nil {
			return fmt.Errorf("repair evolve carry: set co-occurrence: %w", err)
		}
	}
	return nil
}

func (ps *PebbleStore) commitStagedRepairCarry(ctx context.Context, ws [8]byte, succID ULID, entities []repairEntity, rels []RelationshipRecord, digestFlag uint16, staged *stagedRepairCarry) (bool, error) {
	var entityStripes, pairStripes stripeSet
	for _, ent := range entities {
		entityStripes.add(keys.EntityKey(ws, ent.hash))
	}
	const maxCoOccurrenceEntities = 50
	coEntities := entities
	if len(coEntities) > maxCoOccurrenceEntities {
		coEntities = coEntities[:maxCoOccurrenceEntities]
	}
	coPairs := make([]repairCoOccurrencePair, 0, len(coEntities)*(len(coEntities)-1)/2)
	for i := 0; i < len(coEntities); i++ {
		for j := i + 1; j < len(coEntities); j++ {
			key, canonA, canonB := coOccurrenceKey(ws, coEntities[i].name, coEntities[j].name)
			pairStripes.add(key)
			coPairs = append(coPairs, repairCoOccurrencePair{
				key:    key,
				canonA: canonA,
				canonB: canonB,
			})
		}
	}

	ps.applierMu.Lock()
	defer ps.applierMu.Unlock()

	mu := ps.casLocks.For(succID[:])
	mu.Lock()
	defer mu.Unlock()

	unlockEntities := entityStripes.lock(&ps.entityLocks)
	defer unlockEntities()
	unlockPairs := pairStripes.lock(&ps.coOccurrenceLocks)
	defer unlockPairs()

	if err := ctx.Err(); err != nil {
		return false, err
	}
	curGuard, err := ps.VaultRepairGuard(ws)
	if err != nil {
		return false, fmt.Errorf("repair evolve carry: re-check vault guard: %w", err)
	}
	if curGuard != staged.guard {
		return false, nil
	}

	afterRaw, err := ps.readEngramBytes(ws, succID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("repair evolve carry: re-read successor: %w", err)
	}
	hasLinks, err := ps.hasAnyKeyWithPrefix(ctx, keys.EntityEngramLinkPrefix(ws, [16]byte(succID)))
	if err != nil {
		return false, fmt.Errorf("repair evolve carry: re-check links: %w", err)
	}
	if hasLinks {
		return false, nil
	}

	afterFlags, afterRevs, err := ps.getDigestStateRaw(ws, [16]byte(succID))
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return false, fmt.Errorf("repair evolve carry: read digest flags: %w", err)
	}
	if afterFlags&digestEntitiesFlag != 0 || afterRevs.Entities > 0 {
		return false, nil
	}

	afterWriteRels := len(rels) > 0 && afterFlags&digestRelationshipsFlag == 0 && afterRevs.Relationships == 0
	if afterWriteRels {
		hasExistingRels, err := ps.hasAnyKeyWithPrefix(ctx, keys.RelationshipEngramPrefix(ws, [16]byte(succID)))
		if err != nil {
			return false, fmt.Errorf("repair evolve carry: re-check relationships: %w", err)
		}
		if hasExistingRels {
			afterWriteRels = false
		}
	}

	if !bytes.Equal(afterRaw, staged.origRawBytes) || afterFlags != staged.rawFlags || afterRevs != staged.revs || afterWriteRels != staged.writeRels {
		curEng, err := erf.Decode(afterRaw)
		if err != nil {
			return false, fmt.Errorf("repair evolve carry: decode successor: %w", err)
		}
		rebuilt, nextUpdatedAt, err := ps.buildRepairCarryBatch(ws, succID, curEng, afterRaw, entities, rels, digestFlag, afterFlags, afterRevs, afterWriteRels)
		if err != nil {
			return false, err
		}
		staged.batch.Close()
		staged.batch = rebuilt
		staged.nextUpdatedAt = nextUpdatedAt
	}

	if err := ps.appendRepairLedgerUpdates(ctx, staged.batch, ws, succID, entities, coPairs, staged.nextUpdatedAt); err != nil {
		return false, err
	}

	testRMWPoint("RepairEvolveEntityCarry:beforeCommitLocked", ws, succID)

	if err := ps.commitRepairBatch(staged.batch, pebble.NoSync); err != nil {
		return false, fmt.Errorf("repair evolve carry: commit: %w", err)
	}
	return true, nil
}

func (ps *PebbleStore) hasAnyKeyWithPrefix(ctx context.Context, pfx []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	rawIter, err := PrefixIterator(ps.db, pfx)
	if err != nil {
		return false, err
	}
	iter := ps.scanIter(pfx, rawIter)
	found := iter.First()
	iterErr := iter.Error()
	closeErr := iter.Close()
	if err := errors.Join(iterErr, closeErr); err != nil {
		return false, err
	}
	return found, nil
}

func deterministicRepairUpdatedAt(eng *erf.Engram) time.Time {
	if !eng.UpdatedAt.IsZero() {
		return eng.UpdatedAt.Add(time.Nanosecond)
	}
	if !eng.CreatedAt.IsZero() {
		return eng.CreatedAt.Add(time.Nanosecond)
	}
	return time.Unix(0, 1).UTC()
}

func hasSubstantiveRelationship(rels []RelationshipRecord) bool {
	for _, rec := range rels {
		if rec.RelType != "co_occurs_with" {
			return true
		}
	}
	return false
}
