package v2bridge

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) VaultNameExists(name string) bool {
	_, _, ok := s.backend.LookupVault(name)
	return ok
}

func (s *Store) VaultIncarnation(name string) string {
	_, inc, ok := s.backend.LookupVault(name)
	if !ok {
		return ""
	}
	return hex.EncodeToString(inc[:])
}

func (s *Store) activeSpec(ws [8]byte) (codec.SpaceSpec, error) {
	v, err := s.Pin(context.Background(), ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return codec.SpaceSpec{}, nil
	}
	if err != nil {
		return codec.SpaceSpec{}, err
	}
	defer v.Close()
	ptr, ok, err := v.ActiveSpacePtr()
	if err != nil || !ok || !ptr.HasServing {
		return codec.SpaceSpec{}, err
	}
	spec, ok, err := v.Vectors().GetSpaceSpec(ptr.ServingSpaceID)
	if err == nil && !ok {
		return codec.SpaceSpec{}, v2.ErrNotFound
	}
	return spec, err
}

func (s *Store) GetEmbedModel(ws [8]byte) (string, error) {
	spec, err := s.activeSpec(ws)
	return spec.Model, err
}

func (s *Store) VaultEmbedDimOnDisk(ws [8]byte) (int, error) {
	spec, err := s.activeSpec(ws)
	return int(spec.Dim), err
}

func (s *Store) CheckEmbeddingDim(ws [8]byte, cached, size int) error {
	if cached > 0 {
		return types.CheckDim(cached, size)
	}
	dim, err := s.VaultEmbedDimOnDisk(ws)
	if err != nil {
		return err
	}
	return types.CheckDim(dim, size)
}

func (s *Store) ListDeleted(ctx context.Context, ws [8]byte, limit int) ([]storage.DeletedEngram, error) {
	if limit <= 0 {
		return nil, nil
	}
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	keys, err := v.Memories().ListByState(codec.StateSoftDeleted)
	if err != nil {
		return nil, err
	}
	var rows []storage.DeletedEngram
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, ok, err := v.Memories().GetHeader(key)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		at := timestamp(h.DeletedAtNs, h.HasDeletedAt())
		if !h.HasDeletedAt() {
			at = timestamp(h.UpdatedAtNs, h.HasUpdatedAt())
		}
		rows = append(rows, storage.DeletedEngram{ID: key, DeletedAt: at, Concept: h.Concept, Tags: h.Tags})
	}
	slices.SortFunc(rows, func(a, b storage.DeletedEngram) int {
		if order := b.DeletedAt.Compare(a.DeletedAt); order != 0 {
			return order
		}
		return storage.CompareULIDs(b.ID, a.ID)
	})
	return take(rows, limit), nil
}

func (s *Store) ScanEngramsByState(ctx context.Context, ws [8]byte, state storage.LifecycleState, fn func(id) error) error {
	keys, err := s.ListByState(ctx, ws, state, 0)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(key); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ScanEngramRelationshipsStrict(ctx context.Context, ws [8]byte, key id, fn func(storage.RelationshipRecord) error) error {
	return s.ScanEngramRelationships(ctx, ws, key, fn)
}

func (s *Store) HasContradictionMarkers(ctx context.Context, ws [8]byte) (bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return false, emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.ListContradictions(1)
	return len(rows) > 0, err
}
