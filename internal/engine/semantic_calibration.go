package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/activation"
	embedpkg "github.com/scrypster/muninndb/internal/plugin/embed"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/spaces"
)

type SpaceConfig struct {
	DB        *pebble.DB
	Clock     spaces.Clock
	Grace     time.Duration
	Spec      spaces.SpaceSpec
	Dimension func() int
	Passage   interface {
		Embed(context.Context, []string) ([]float32, error)
	}
	Bundled             bool
	CalibrationDisabled bool
}

type semanticEngine struct {
	native      nativeSpaces
	persistence spacePersistence
	engine      *Engine
	cfg         SpaceConfig
	manager     *provider.Manager
	transitions *spaces.TransitionManager
	coordinator *calibration.Coordinator
	vaults      sync.Map
}

type semanticVault struct {
	gate          sync.RWMutex
	calibrationMu sync.Mutex
	revision      atomic.Uint64
	sampleRev     atomic.Uint64
	initMu        sync.Mutex
	running       atomic.Bool
	pending       atomic.Pointer[string]
	probes        sync.Map
	unavailable   atomic.Bool
}

func (s *semanticEngine) vault(ws [8]byte) *semanticVault {
	value, _ := s.vaults.LoadOrStore(ws, new(semanticVault))
	return value.(*semanticVault)
}

func newSemanticEngine(e *Engine, cfg SpaceConfig) (*semanticEngine, error) {
	native, _ := e.store.(nativeSpaces)
	legacy, _ := e.store.(legacySpaces)
	if (native == nil && (legacy == nil || cfg.DB == nil)) || cfg.Passage == nil || activation.IsNoopEmbedder(e.embedder) {
		return nil, errors.New("embedding spaces require storage and both embedding clients")
	}
	tm, err := spaces.NewTransitionManager(cfg.Clock, cfg.Grace)
	if err != nil {
		return nil, err
	}
	s := &semanticEngine{
		engine: e, cfg: cfg, transitions: tm,
		native: native, persistence: pebbleSpaces{cfg.DB, legacy},
	}
	if p, ok := e.embedder.(interface{ ProviderManager() *provider.Manager }); ok {
		s.manager = p.ProviderManager()
	}
	if cfg.Spec.Dim != 0 || cfg.Dimension == nil {
		if _, err := cfg.Spec.ID(); err != nil {
			return nil, err
		}
	}
	entries, err := embedpkg.AnisotropyCorpus()
	if err != nil {
		return nil, err
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	for _, row := range entries {
		if err := enc.Encode(row); err != nil {
			return nil, err
		}
	}
	corpus, err := calibration.LoadCorpus(&data)
	if err != nil {
		return nil, err
	}
	lane := calibration.StandaloneBackground
	if e.writeGate.Load() != nil {
		lane = calibration.CortexBackground
	}
	s.coordinator, err = calibration.NewCoordinator(lane, s, s, corpus)
	return s, err
}

func (s *semanticEngine) configured() (spaces.SpaceSpec, spaces.SpaceID, error) {
	spec := s.cfg.Spec
	if s.cfg.Dimension != nil {
		spec.Dim = s.cfg.Dimension()
	}
	id, err := spec.ID()
	return spec, id, err
}

func (s *semanticEngine) generation() uint64 {
	if s.manager != nil {
		return s.manager.ConfigGeneration()
	}
	return 1
}

func (s *semanticEngine) AwaitPermit(ctx context.Context, p calibration.Profile, gen uint64) error {
	if s.manager != nil {
		if err := s.manager.WaitUntilReady(ctx); err != nil {
			return err
		}
	}
	return s.checkProvider(ctx, p, gen)
}

func (s *semanticEngine) checkProvider(ctx context.Context, p calibration.Profile, gen uint64) error {
	spec, _, err := s.configured()
	if err != nil || spec.Dim != p.Dim || gen != s.generation() {
		return errors.New("embedding generation changed")
	}
	return s.writable(ctx)
}

func (s *semanticEngine) writable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.engine.isFollower() {
		return ErrNotLeader
	}
	return s.engine.refuseNonLeaderWrite()
}

func (s *semanticEngine) EmbedQueries(ctx context.Context, p calibration.Profile, gen uint64, texts []string) ([][]float32, error) {
	return s.embed(ctx, p, gen, texts, s.engine.embedder.Embed)
}

func (s *semanticEngine) EmbedPassages(ctx context.Context, p calibration.Profile, gen uint64, texts []string) ([][]float32, error) {
	return s.embed(ctx, p, gen, texts, s.cfg.Passage.Embed)
}

func (s *semanticEngine) embed(ctx context.Context, p calibration.Profile, gen uint64, texts []string, call func(context.Context, []string) ([]float32, error)) ([][]float32, error) {
	if err := s.checkProvider(ctx, p, gen); err != nil {
		return nil, err
	}
	if s.manager != nil {
		_, run, cancel, err := s.manager.Admit(ctx)
		if err != nil {
			return nil, err
		}
		defer cancel()
		ctx = run
	}
	flat, err := call(ctx, texts)
	if err != nil {
		return nil, err
	}
	n, err := spaces.VectorBytes(p.Dim, len(texts))
	if err != nil || len(flat) != n/4 {
		return nil, errors.New("incomplete embedding response")
	}
	rows := make([][]float32, len(texts))
	for i := range rows {
		rows[i] = flat[i*p.Dim : (i+1)*p.Dim]
		if err := spaces.ValidateVector(p.Dim, rows[i]); err != nil {
			return nil, err
		}
	}
	return rows, s.checkProvider(ctx, p, gen)
}

func (s *semanticEngine) Heads(ctx context.Context, t calibration.Target) iter.Seq2[calibration.Head, error] {
	return func(yield func(calibration.Head, error) bool) {
		ws := s.engine.store.ResolveVaultPrefix(t.Vault)
		stop := errors.New("stop sampling")
		err := s.engine.store.ScanEngrams(ctx, ws, func(eng *storage.Engram) error {
			if eng.State != storage.StateActive || !eng.ValidUntil.IsZero() {
				return nil
			}
			h := calibration.Head{ID: eng.ID.String(), Active: true, SpaceID: t.Profile.SpaceID, Text: eng.Concept + " " + eng.Content, Vector: eng.Embedding}
			if !yield(h, nil) {
				return stop
			}
			return nil
		})
		if err != nil && err != stop {
			yield(calibration.Head{}, err)
		}
	}
}

func (s *semanticEngine) target(name string, ws [8]byte, m spaceManifest) calibration.Target {
	p := calibration.Profile{SpaceID: m.State.Active.ID, Dim: m.State.Active.Dim}
	if spec, _, err := s.configured(); err == nil && s.cfg.Bundled && spec.Model == "bge-small-en-v1.5" && m.matches(spec) {
		p.BundledBGEID = p.SpaceID
	}
	return calibration.Target{Vault: name, Profile: p, ProviderGen: s.generation(), SampleRev: max(m.SampleRev, s.vault(ws).sampleRev.Load())}
}

func (s *semanticEngine) policy(resolved auth.ResolvedPlasticity) calibration.Policy {
	enabled := !s.cfg.CalibrationDisabled
	return calibration.Policy{SemanticFloor: resolved.SemanticFloorOverride, ModelCorpusPriorEnabled: &enabled}
}

func calibrationKey(ws [8]byte, id spaces.SpaceID) []byte {
	return append(append(keys.EmbedModelKey(ws), 'c'), id[:]...)
}

func (s *semanticEngine) snapshot(ws [8]byte, id spaces.SpaceID) (calibration.Snapshot, error) {
	if s.native != nil {
		return s.native.ReadCalibration(ws, id)
	}
	var snap calibration.Snapshot
	raw, err := s.persistence.get(calibrationKey(ws, id))
	if err == nil && raw != nil {
		err = json.Unmarshal(raw, &snap)
	}
	return snap, err
}

func (s *semanticEngine) Update(ctx context.Context, t calibration.Target, apply func(calibration.Target, calibration.Policy, calibration.Snapshot) (calibration.Snapshot, bool)) error {
	e := s.engine
	ws, release, err := e.vaults.BeginWrite(t.Vault)
	if err != nil {
		return err
	}
	defer release()
	v := s.vault(ws)
	v.gate.RLock()
	defer v.gate.RUnlock()
	v.calibrationMu.Lock()
	defer v.calibrationMu.Unlock()
	if err := s.writable(ctx); err != nil {
		return err
	}
	m, err := s.manifest(ws)
	if err != nil || m.State.Active.ID != t.Profile.SpaceID {
		return err
	}
	prev, err := s.snapshot(ws, t.Profile.SpaceID)
	if err != nil {
		return err
	}
	current := s.target(t.Vault, ws, m)
	next, save := apply(current, s.policy(e.ResolveVaultPlasticity(t.Vault)), prev)
	if !save {
		return nil
	}
	if s.native != nil {
		return s.native.WriteCalibration(ctx, ws, t.Profile.SpaceID, next)
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	batch := s.persistence.newBatch()
	defer batch.Close()
	if err := batch.Set(calibrationKey(ws, t.Profile.SpaceID), data, nil); err != nil {
		return err
	}
	return s.commit(ctx, t.Vault, ws, batch)
}

func (s *semanticEngine) floor(name string, ws [8]byte, m spaceManifest, resolved auth.ResolvedPlasticity) calibration.Floor {
	v := s.vault(ws)
	status := calibration.Pending
	target := s.target(name, ws, m)
	snap, err := s.snapshot(ws, m.State.Active.ID)
	if err != nil || v.unavailable.Load() {
		status = calibration.Unavailable
	}
	if snap.Target.SampleRev > target.SampleRev {
		target.SampleRev = snap.Target.SampleRev
	}
	if s.cfg.CalibrationDisabled {
		status = calibration.Disabled
		snap = calibration.Snapshot{}
	}
	floor, err := calibration.Resolve(target, s.policy(resolved), snap, status)
	if err != nil {
		return calibration.Floor{Status: calibration.Unavailable}
	}
	return floor
}

type calibrationRun struct {
	name       string
	epoch      uint64
	profile    calibration.Profile
	generation uint64
	mature     bool
}

func (s *semanticEngine) schedule(name string, ws [8]byte, m spaceManifest) {
	if s.cfg.CalibrationDisabled {
		return
	}
	e := s.engine
	v := s.vault(ws)
	resolved := e.ResolveVaultPlasticity(name)
	if resolved.SemanticFloorOverride != nil {
		return
	}
	snap, err := s.snapshot(ws, m.State.Active.ID)
	if err != nil {
		v.unavailable.Store(true)
		return
	}
	target := s.target(name, ws, m)
	target.SampleRev = max(target.SampleRev, snap.Target.SampleRev)
	policy := s.policy(resolved)
	floor, err := calibration.Resolve(target, policy, snap, calibration.Pending)
	if err != nil || floor.Basis == calibration.BundledProfile || floor.Basis == calibration.VaultCalibrated {
		return
	}
	key := calibrationRun{name: name, epoch: m.State.Epoch, profile: target.Profile, generation: target.ProviderGen}
	mature := key
	mature.mature = true
	if _, running := v.probes.Load(mature); running {
		return
	}
	_, coldRunning := v.probes.Load(key)
	hasPrior := floor.Basis == calibration.ModelCorpusPrior
	if e.store.GetVaultCount(e.stopCtx, ws) >= 64 {
		count := 0
		for head, err := range s.Heads(e.stopCtx, target) {
			if err != nil {
				v.unavailable.Store(true)
				return
			}
			if spaces.ValidateVector(target.Profile.Dim, head.Vector) == nil {
				count++
			}
			if count == 64 {
				break
			}
		}
		if count >= 64 {
			key = mature
		}
	}
	if !key.mature && (coldRunning || hasPrior) {
		return
	}
	token := new(int)
	if _, loaded := v.probes.LoadOrStore(key, token); loaded {
		return
	}
	v.calibrationMu.Lock()
	target.SampleRev = max(target.SampleRev, v.sampleRev.Load()) + 1
	v.sampleRev.Store(target.SampleRev)
	v.calibrationMu.Unlock()
	if !e.spawnJob(func() {
		defer v.probes.CompareAndDelete(key, token)
		err := <-s.coordinator.Schedule(e.stopCtx, target, policy)
		if v.sampleRev.Load() == target.SampleRev {
			v.unavailable.Store(err != nil)
		}
		if err != nil && e.stopCtx.Err() == nil {
			slog.Warn("semantic calibration unavailable", "vault", name, "error", err)
		}
	}) {
		v.probes.CompareAndDelete(key, token)
	}
}

func (e *Engine) recallFloor(name string, ws [8]byte, resolved auth.ResolvedPlasticity, req *activation.ActivateRequest) (float64, string) {
	if e.semantic == nil {
		return e.resolveSemanticBaseline(name, ws, resolved), ""
	}
	if name == "" {
		name = "default"
	}
	s := e.semantic
	m, err := s.manifest(ws)
	spec, _, configErr := s.configured()
	if err != nil || configErr != nil || !m.matches(spec) {
		req.SemanticUnavailable = "space_client_unavailable"
		if m.State.Active != m.State.Desired || m.State.Active.ID == (spaces.SpaceID{}) {
			req.SemanticUnavailable = "space_reembedding"
		}
		return 0, "calibration_unavailable"
	}
	floor := s.floor(name, ws, m, resolved)
	if floor.Status == calibration.Ready || floor.Basis == calibration.FloorDisabled {
		return floor.B, ""
	}
	return 0, fmt.Sprintf("calibration_%s", floor.Status)
}
