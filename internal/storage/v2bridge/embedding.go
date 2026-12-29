package v2bridge

import (
	"context"
	"errors"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) ApplyEmbeddingAtomic(ctx context.Context, ws [8]byte, k id, vec []float32, flag uint16, hash [32]byte, links []storage.EmbeddingAutoLink) (bool, error) {
	ok, err := s.applyVector(ctx, ws, k, vec, flag, hash, links, nil)
	if errors.Is(err, storage.ErrNotFound) {
		return false, storage.ErrSupersededDeleted
	}
	return ok, err
}

func (s *Store) RepairSpaceEmbedding(ctx context.Context, ws [8]byte, k id, vec []float32, hash [32]byte, searchable func(*storage.Engram) bool) (bool, error) {
	ok, err := s.applyVector(ctx, ws, k, vec, embedFlag, hash, nil, searchable)
	if errors.Is(err, storage.ErrNotFound) {
		return false, storage.ErrSupersededDeleted
	}
	return ok, err
}

func (s *Store) UpdateEmbedding(ctx context.Context, ws [8]byte, k id, vec []float32) error {
	return s.UpdateExistingEmbedding(ctx, ws, k, vec)
}

func (s *Store) UpdateExistingEmbedding(ctx context.Context, ws [8]byte, k id, vec []float32) error {
	ok, err := s.applyVector(ctx, ws, k, vec, embedFlag, [32]byte{}, nil, nil)
	if err == nil && !ok {
		return storage.ErrSupersededDeleted
	}
	return err
}

func (s *Store) applyVector(ctx context.Context, ws [8]byte, k id, vec []float32, flag uint16, hash [32]byte, links []storage.EmbeddingAutoLink, eligible func(*storage.Engram) bool) (bool, error) {
	unlock := s.LockEngram(k)
	defer unlock()
	v, err := s.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return false, storage.ErrNotFound
	}
	if err != nil {
		return false, err
	}
	defer v.Close()
	e, err := readEngram(v, k)
	if err != nil {
		return false, err
	}
	if e == nil {
		return false, storage.ErrNotFound
	}
	ptr, _, err := v.ActiveSpacePtr()
	if err != nil {
		return false, err
	}
	if ptr.HasServing {
		spec, found, err := v.Vectors().GetSpaceSpec(ptr.ServingSpaceID)
		if err != nil {
			return false, err
		}
		if !found {
			return false, v2.ErrNotFound
		}
		if err := types.CheckDim(int(spec.Dim), len(vec)); err != nil {
			return false, err
		}
	}
	if eligible == nil {
		eligible = func(e *storage.Engram) bool { return storage.EnrichmentTargetLive(e, s.now()) }
	}
	if !eligible(e) || e.CallerVector || hash != [32]byte{} && storage.EnrichmentInputHash(e) != hash {
		return false, nil
	}
	space, commands, err := prepareServing(ptr, len(vec))
	if err != nil {
		return false, err
	}
	h, _, err := v.Memories().GetHeader(k)
	if err != nil {
		return false, err
	}
	vector, err := v2.PreparePutVector(k, space, codec.Vector{Origin: codec.VectorOriginGenerated, Codec: codec.VectorCodecRawFloat32, InputRev: h.InputRev, Dim: uint16(len(vec)), Float32: vec}, v2.PriorityMaintenance)
	if err != nil {
		return false, err
	}
	marker, err := v2.PrepareDigestUpdate(v2.DigestUpdate{ID: k, InputRev: h.InputRev, Applied: flag})
	if err != nil {
		return false, err
	}
	commands = append(commands, vector, marker)
	for _, link := range links {
		p, err := v2.PrepareLink(v2.LinkInput{SourceID: k, TargetID: link.TargetID, RelType: codec.RelRelatesTo, Weight: link.Weight}, s.clock)
		if err != nil {
			return false, err
		}
		commands = append(commands, p)
	}
	batch, err := v2.PrepareBatch(commands...)
	if err != nil {
		return false, err
	}
	_, err = s.SubmitPinned(ctx, v.Stamp(), batch)
	if errors.Is(err, v2.ErrCallerVectorProtected) || errors.Is(err, v2.ErrConflict) {
		return false, nil
	}
	return err == nil, err
}
