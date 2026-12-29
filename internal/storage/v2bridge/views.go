package v2bridge

import (
	"context"

	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) ActiveSpacePtr(ctx context.Context, ws [8]byte) (codec.ActiveSpacePtr, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.ActiveSpacePtr{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.ActiveSpacePtr()
}

func (s *Store) SpaceTransitionCursor(ctx context.Context, ws [8]byte, space [32]byte) (v2.SpaceTransitionCursor, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return v2.SpaceTransitionCursor{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.SpaceTransitionCursor(space)
}

func (s *Store) SpaceSpec(ctx context.Context, ws [8]byte, space [32]byte) (codec.SpaceSpec, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.SpaceSpec{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.Vectors().GetSpaceSpec(space)
}

func (s *Store) GetVector(ctx context.Context, ws [8]byte, space [32]byte, key id) (codec.Vector, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.Vector{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.Vectors().GetVector(space, key)
}

func (s *Store) CalibrationSnapshot(ctx context.Context, ws [8]byte, space [32]byte) (calibration.Snapshot, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return calibration.Snapshot{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.CalibrationSnapshot(space)
}

func (s *Store) GetSpaceObligation(ctx context.Context, ws [8]byte, space [32]byte, key id) (v2.SpaceObligation, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return v2.SpaceObligation{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.GetSpaceObligation(space, key)
}

func (s *Store) ListSpaceObligations(ctx context.Context, ws [8]byte, space [32]byte) ([]v2.SpaceObligation, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return v.ListSpaceObligations(space)
}

func (s *Store) GetVaultWeights(ctx context.Context, ws [8]byte) (codec.VaultWeights, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.VaultWeights{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.GetVaultWeights()
}

func (s *Store) GetDreamState(ctx context.Context, ws [8]byte) (codec.DreamState, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.DreamState{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.GetDreamState()
}

func (s *Store) GetRecallLabel(ctx context.Context, ws [8]byte, event, key id, cred [8]byte) (codec.RecallLabel, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.RecallLabel{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.GetRecallLabel(event, key, cred)
}

func (s *Store) GetRecallDayMarker(ctx context.Context, ws [8]byte, day, key id, cred [8]byte) (codec.RecallDayMarker, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.RecallDayMarker{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.GetRecallDayMarker(day, key, cred)
}

func (s *Store) GetRecallReadOnlyHeader(ctx context.Context, ws [8]byte, event id) (codec.RecallReadOnlyHeader, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.RecallReadOnlyHeader{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.GetRecallReadOnlyHeader(event)
}

func (s *Store) listRecallEvents(ctx context.Context, ws [8]byte, limit int) ([]codec.RecallEvent, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return v.ListRecallEvents(limit)
}

func (s *Store) ListProspectiveIntents(ctx context.Context, ws [8]byte, limit int) ([]codec.ProspectiveIntent, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return v.ListProspectiveIntents(limit)
}

func (s *Store) ListProvenance(ctx context.Context, ws [8]byte, key id) ([]codec.ProvenanceRecord, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return v.Memories().ListProvenance(key)
}

func (s *Store) DigestStage(ctx context.Context, ws [8]byte, key id, stage uint8, space [32]byte) (codec.DigestState, bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.DigestState{}, false, emptyVaultError(err)
	}
	defer v.Close()
	return v.Memories().GetDigestState(key, stage, space)
}

func (s *Store) GetEntityClusters(ctx context.Context, ws [8]byte, minCount, limit int) ([]v2.EntityCluster, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.GetEntityClusters(minCount, limit)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if err := resolveNames(v, &rows[i].EntityA, &rows[i].EntityB); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func (s *Store) GetRelationshipsForEntity(ctx context.Context, ws [8]byte, hash [8]byte, limit int) ([]codec.RelationshipRecord, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.GetRelationshipsForEntity(hash, limit)
	if err != nil {
		return nil, err
	}
	return rows, resolveRelationships(v, rows)
}

func (s *Store) EntityTimeline(ctx context.Context, ws [8]byte, hash [8]byte, limit int, after int64, key id) ([]v2.EntityTimelineEntry, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return v.EntityTimeline(hash, limit, after, key)
}
