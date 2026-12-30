package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/scrypster/muninndb/internal/v2/spaces"
)

type SpaceDescription struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	EndpointID    string `json:"endpoint_id"`
	Model         string `json:"model"`
	Revision      string `json:"revision"`
	RawDim        int    `json:"raw_dim"`
	Pooling       string `json:"pooling"`
	QueryPrefix   string `json:"query_prefix"`
	PassagePrefix string `json:"passage_prefix"`
	Truncation    string `json:"truncation"`
	Normalized    bool   `json:"normalized"`
	Metric        string `json:"metric"`
	Quantization  string `json:"quantization"`
	Chunking      string `json:"chunking_version"`
}

type SpaceStatus struct {
	Vault            string            `json:"vault"`
	Active           *SpaceDescription `json:"active"`
	Shadow           *SpaceDescription `json:"shadow,omitempty"`
	Previous         *SpaceDescription `json:"previous,omitempty"`
	Total            int               `json:"total"`
	Completed        int               `json:"completed"`
	RollbackEligible bool              `json:"rollback_eligible"`
	RollbackUntil    *time.Time        `json:"rollback_until,omitempty"`
	Legacy           bool              `json:"legacy_unattributed"`
	Calibration      string            `json:"calibration"`
	Basis            string            `json:"calibration_basis"`
}

func (m spaceManifest) describe(id spaces.SpaceID) *SpaceDescription {
	spec, ok := m.Specs[id]
	if !ok {
		return nil
	}
	return &SpaceDescription{
		ID:            fmt.Sprintf("%x", id),
		Provider:      spec.Provider,
		EndpointID:    spec.EndpointID,
		Model:         spec.Model,
		Revision:      spec.Revision,
		RawDim:        spec.Dim,
		Pooling:       spec.Pooling,
		QueryPrefix:   spec.QueryPrefix,
		PassagePrefix: spec.PassagePrefix,
		Truncation:    spec.Truncation,
		Normalized:    spec.Normalization == "l2",
		Metric:        "cosine",
		Quantization:  spec.Quantization,
		Chunking:      "concept-content-v1",
	}
}

func (e *Engine) VaultSpaceStatus(ctx context.Context, name string) (SpaceStatus, error) {
	if err := ctx.Err(); err != nil {
		return SpaceStatus{}, err
	}
	ws, release, err := e.vaults.Begin(name)
	if err != nil {
		return SpaceStatus{}, err
	}
	defer release()
	if !e.store.VaultNameExists(name) {
		return SpaceStatus{}, ErrVaultNotFound
	}
	out := SpaceStatus{Vault: name, Calibration: "unavailable", Basis: "no_model_baseline"}
	s := e.semantic
	if s == nil {
		dim, err := e.store.VaultEmbedDimOnDisk(ws)
		out.Legacy = dim > 0
		return out, err
	}
	m, err := s.manifest(ws)
	if err != nil {
		return out, err
	}
	out.Active = m.describe(m.State.Active.ID)
	out.Previous = m.describe(m.State.Previous.ID)
	out.Legacy = m.Legacy
	if m.State.Active != m.State.Desired {
		out.Shadow = m.describe(m.State.Desired.ID)
		out.Total = m.Total
		out.Completed = m.Completed
	}
	if until, ok := m.Frozen[m.State.Previous.ID]; ok && out.Previous != nil {
		out.RollbackUntil = &until
		out.RollbackEligible = out.Shadow == nil && s.cfg.Clock.Now().Before(until)
	}
	if out.Active != nil {
		floor := s.floor(name, ws, m, e.ResolveVaultPlasticity(name))
		out.Calibration = string(floor.Status)
		out.Basis = string(floor.Basis)
	}
	return out, nil
}

func (e *Engine) RollbackVaultSpace(ctx context.Context, name string) (SpaceStatus, error) {
	if err := e.refuseWrite(ctx); err != nil {
		return SpaceStatus{}, err
	}
	if !e.beginVaultOp() {
		return SpaceStatus{}, context.Canceled
	}
	defer e.endVaultOp()
	ws, release, err := e.vaults.Begin(name)
	if err != nil {
		return SpaceStatus{}, err
	}
	defer release()
	if !e.store.VaultNameExists(name) {
		return SpaceStatus{}, ErrVaultNotFound
	}
	if e.semantic == nil {
		return SpaceStatus{}, spaces.ErrNoRollback
	}
	unlock, err := e.lockVaultForJob(name)
	if err != nil {
		return SpaceStatus{}, err
	}
	defer unlock()
	s := e.semantic
	m, err := s.manifest(ws)
	if err != nil {
		return SpaceStatus{}, err
	}
	if m.State.Active != m.State.Desired {
		return SpaceStatus{}, spaces.ErrTransition
	}
	if until, ok := m.Frozen[m.State.Previous.ID]; m.State.Previous.ID == (spaces.SpaceID{}) || !ok || !s.cfg.Clock.Now().Before(until) {
		return SpaceStatus{}, spaces.ErrNoRollback
	}
	b := newSpaceBatch(name, ws, m)
	if err := s.scan(ctx, b); err != nil {
		return SpaceStatus{}, err
	}
	if err := s.readVectors(ctx, b, m.State.Previous.ID); err != nil {
		return SpaceStatus{}, err
	}
	if err := s.activate(ctx, b, true); err != nil {
		return SpaceStatus{}, err
	}
	s.activated(b)
	return e.VaultSpaceStatus(ctx, name)
}
