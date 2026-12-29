package v2bridge

import (
	"context"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) Remember(ctx context.Context, ws [8]byte, in v2.RememberInput) (v2.RememberResult, error) {
	p, err := v2.PrepareRemember(in, s.clock)
	return submit[v2.RememberResult](s, ctx, ws, p, err)
}

func (s *Store) Evolve(ctx context.Context, ws [8]byte, in v2.EvolveInput) (v2.EvolveResult, error) {
	p, err := v2.PrepareEvolve(in, s.clock)
	return submit[v2.EvolveResult](s, ctx, ws, p, err)
}

func (s *Store) Consolidate(ctx context.Context, ws [8]byte, in v2.ConsolidateInput) (v2.ConsolidateResult, error) {
	p, err := v2.PrepareConsolidate(in, s.clock)
	return submit[v2.ConsolidateResult](s, ctx, ws, p, err)
}

func (s *Store) Link(ctx context.Context, ws [8]byte, in v2.LinkInput) (v2.LinkResult, error) {
	p, err := v2.PrepareLink(in, s.clock)
	return submit[v2.LinkResult](s, ctx, ws, p, err)
}

func (s *Store) ApplyEnrichment(ctx context.Context, ws [8]byte, in v2.EnrichmentInput) (v2.ApplyEnrichmentResult, error) {
	p, err := v2.PrepareApplyEnrichment(in)
	return submit[v2.ApplyEnrichmentResult](s, ctx, ws, p, err)
}

func (s *Store) ClaimEnrichment(ctx context.Context, ws [8]byte, in v2.ClaimEnrichmentInput) (v2.ClaimEnrichmentResult, error) {
	p, err := v2.PrepareClaimEnrichment(in)
	return submit[v2.ClaimEnrichmentResult](s, ctx, ws, p, err)
}

func (s *Store) StampValidUntil(ctx context.Context, ws [8]byte, key id, until time.Time, onlyIfOpen bool) (bool, error) {
	p, err := v2.PrepareStampValidUntil(key, nanos(until), onlyIfOpen)
	return submit[bool](s, ctx, ws, p, err)
}

func (s *Store) FlagContradiction(ctx context.Context, ws [8]byte, a, b id) (bool, error) {
	p, err := v2.PrepareFlagContradiction(a, b)
	return submit[bool](s, ctx, ws, p, err)
}

func (s *Store) ResolveContradiction(ctx context.Context, ws [8]byte, a, b id) error {
	p, err := v2.PrepareDeleteContradiction(a, b)
	return s.write(ctx, ws, p, err)
}

func (s *Store) WriteOrdinal(ctx context.Context, ws [8]byte, parent, child id, ordinal int32) error {
	p, err := v2.PreparePutOrdinal(codec.Ordinal{ParentID: parent, ChildID: child, Ordinal: ordinal})
	return s.write(ctx, ws, p, err)
}

func (b *StoreBatch) WriteOrdinal(ctx context.Context, ws [8]byte, parent, child id, ordinal int32) error {
	p, err := v2.PreparePutOrdinal(codec.Ordinal{ParentID: parent, ChildID: child, Ordinal: ordinal})
	return b.add(ctx, ws, p, err)
}

func (s *Store) DeleteOrdinal(ctx context.Context, ws [8]byte, parent, child id) error {
	p, err := v2.PrepareDeleteOrdinal(parent, child)
	return s.write(ctx, ws, p, err)
}

func (s *Store) WriteEntityEngramLink(ctx context.Context, ws [8]byte, key id, name string) error {
	p, err := v2.PrepareLinkEntity(key, v2.InlineEntityInput{Name: name})
	return s.write(ctx, ws, p, err)
}

func (b *StoreBatch) WriteEntityEngramLink(ctx context.Context, ws [8]byte, key id, name string) error {
	p, err := v2.PrepareLinkEntity(key, v2.InlineEntityInput{Name: name})
	return b.add(ctx, ws, p, err)
}

func (s *Store) DeleteEntityEngramLink(ctx context.Context, ws [8]byte, key id, name string) error {
	p, err := v2.PrepareUnlinkEntity(key, name)
	return s.write(ctx, ws, p, err)
}

func (s *Store) UpsertRelationshipRecord(ctx context.Context, ws [8]byte, key id, r storage.RelationshipRecord) error {
	p, err := v2.PrepareUpsertRelationship(key, relationship(r))
	return s.write(ctx, ws, p, err)
}

func (b *StoreBatch) WriteRelationshipRecord(ctx context.Context, ws [8]byte, key id, r storage.RelationshipRecord) error {
	p, err := v2.PrepareUpsertRelationship(key, relationship(r))
	return b.add(ctx, ws, p, err)
}

func (s *Store) RelinkRelationshipEntity(ctx context.Context, ws [8]byte, from, to string) error {
	p, err := v2.PrepareRelinkRelationships(from, to)
	return s.write(ctx, ws, p, err)
}

func (s *Store) IncrementEntityCoOccurrence(ctx context.Context, ws [8]byte, a, b string) error {
	p, err := v2.PrepareIncrementCoOccurrence(a, b)
	return s.write(ctx, ws, p, err)
}

func (s *Store) WriteLastAccessEntry(ctx context.Context, ws [8]byte, key id, prevMillis, newMillis int64) error {
	p, err := v2.PrepareLastAccessEntry(key, time.UnixMilli(newMillis).UnixNano(), false)
	return s.write(ctx, ws, p, err)
}

func (s *Store) DeleteLastAccessEntry(ctx context.Context, ws [8]byte, key id, millis int64) error {
	p, err := v2.PrepareLastAccessEntry(key, time.UnixMilli(millis).UnixNano(), true)
	return s.write(ctx, ws, p, err)
}

func (s *Store) TouchAccess(ctx context.Context, ws [8]byte, key id) error {
	p, err := v2.PrepareTouchAccess(key, s.clock.NowUnixNano(), 1)
	return s.write(ctx, ws, p, err)
}

func (s *Store) UpdateTags(ctx context.Context, ws [8]byte, key id, tags []string) error {
	p, err := v2.PrepareUpdateTags(key, tags)
	return s.write(ctx, ws, p, err)
}

func (s *Store) SoftDelete(ctx context.Context, ws [8]byte, key id) error {
	p, err := v2.PrepareSoftDelete(key, nil)
	return s.write(ctx, ws, p, err)
}

func (s *Store) Restore(ctx context.Context, ws [8]byte, key id) error {
	p, err := v2.PrepareRestore(key)
	return s.write(ctx, ws, p, err)
}

func (s *Store) DeleteAssociation(ctx context.Context, ws [8]byte, key v2.AssociationKey) error {
	p, err := v2.PrepareDeleteAssociation(key)
	return s.write(ctx, ws, p, err)
}

func (s *Store) SetLease(ctx context.Context, ws [8]byte, key id, lease codec.AdvisoryLease) error {
	p, err := v2.PrepareSetLease(key, lease)
	return s.write(ctx, ws, p, err)
}

func (s *Store) ClearLease(ctx context.Context, ws [8]byte, key id) error {
	p, err := v2.PrepareClearLease(key)
	return s.write(ctx, ws, p, err)
}

func (s *Store) PutVaultWeights(ctx context.Context, ws [8]byte, weights codec.VaultWeights) error {
	p, err := v2.PreparePutVaultWeights(weights)
	return s.write(ctx, ws, p, err)
}

func (s *Store) PutDreamState(ctx context.Context, ws [8]byte, state codec.DreamState) error {
	p, err := v2.PreparePutDreamState(state)
	return s.write(ctx, ws, p, err)
}

func (s *Store) PutRecallEvent(ctx context.Context, ws [8]byte, event v2.RecallEventInput) error {
	p, err := v2.PreparePutRecallEvent(event)
	return s.write(ctx, ws, p, err)
}

func (s *Store) PutProspectiveIntent(ctx context.Context, ws [8]byte, intent codec.ProspectiveIntent) error {
	p, err := v2.PreparePutProspectiveIntent(intent)
	return s.write(ctx, ws, p, err)
}

func (s *Store) DeleteProspectiveIntent(ctx context.Context, ws [8]byte, cue string, key id) error {
	p, err := v2.PrepareDeleteProspectiveIntent(cue, key)
	return s.write(ctx, ws, p, err)
}

func (s *Store) RegisterSpace(ctx context.Context, ws [8]byte, spec codec.SpaceSpec) (v2.RegisterSpaceResult, error) {
	p, err := v2.PrepareRegisterSpace(spec)
	return submit[v2.RegisterSpaceResult](s, ctx, ws, p, err)
}

func (s *Store) PutVector(ctx context.Context, ws [8]byte, key id, space [32]byte, vec codec.Vector) (v2.PutVectorResult, error) {
	p, err := v2.PreparePutVector(key, space, vec, v2.PriorityInteractive)
	return submit[v2.PutVectorResult](s, ctx, ws, p, err)
}

func (s *Store) SetActiveSpacePtr(ctx context.Context, ws [8]byte, ptr codec.ActiveSpacePtr, expected uint64) error {
	p, err := v2.PrepareSetActiveSpacePtr(ptr, expected)
	return s.write(ctx, ws, p, err)
}

func (s *Store) SetSpaceTransitionCursor(ctx context.Context, ws [8]byte, space [32]byte, cursor *v2.SpaceTransitionCursor) error {
	p, err := v2.PrepareSetSpaceTransitionCursor(space, cursor)
	return s.write(ctx, ws, p, err)
}

func (s *Store) SetSpaceObligation(ctx context.Context, ws [8]byte, space [32]byte, key id, job *v2.SpaceObligation) error {
	p, err := v2.PrepareSetSpaceObligation(space, key, job)
	return s.write(ctx, ws, p, err)
}

func (s *Store) SaveCalibrationSnapshot(ctx context.Context, ws [8]byte, space [32]byte, snapshot calibration.Snapshot) error {
	p, err := v2.PrepareSaveCalibrationSnapshot(space, snapshot)
	return s.write(ctx, ws, p, err)
}
