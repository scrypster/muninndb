package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/spaces"
)

func (s *semanticEngine) run() {
	ctx := s.engine.stopCtx
	if s.manager != nil {
		if err := s.manager.WaitUntilReady(ctx); err != nil {
			return
		}
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if s.writable(ctx) == nil {
			names, err := s.engine.store.ListVaultNames()
			if err != nil {
				slog.Warn("list embedding spaces", "error", err)
			}
			for _, name := range names {
				s.wake(name)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *semanticEngine) wake(name string) {
	if name == "" {
		name = "default"
	}
	e := s.engine
	ws := e.store.ResolveVaultPrefix(name)
	v := s.vault(ws)
	v.pending.Store(&name)
	if !v.running.CompareAndSwap(false, true) {
		return
	}
	if !e.spawnJob(func() {
		select {
		case <-e.stopCtx.Done():
			v.running.Store(false)
			return
		case <-time.After(15 * time.Millisecond):
		}
		defer func() {
			v.running.Store(false)
			if pending := v.pending.Load(); pending != nil {
				s.wake(*pending)
			}
		}()
		pending := v.pending.Swap(nil)
		if pending == nil {
			return
		}
		name := *pending
		ctx := e.stopCtx
		if s.writable(ctx) != nil {
			return
		}
		_, release, err := e.vaults.Begin(name)
		if err != nil {
			return
		}
		defer release()
		if !e.store.VaultNameExists(name) {
			return
		}
		unlock, err := e.lockVaultForJob(name)
		if err != nil {
			return
		}
		defer unlock()
		if err := s.reconcile(ctx, name, ws, nil); err != nil && ctx.Err() == nil {
			slog.Warn("embedding space pending", "vault", name, "error", err)
		}
	}) {
		v.running.Store(false)
	}
}

func (e *Engine) beginSpaceWrite(name string) ([8]byte, func(), error) {
	if e.semantic == nil {
		return e.vaults.BeginWrite(name)
	}
	if name == "" {
		name = "default"
	}
	v := e.semantic.vault(e.store.ResolveVaultPrefix(name))
	v.gate.RLock()
	defer v.gate.RUnlock()
	ws, release, err := e.vaults.BeginWrite(name)
	if err != nil {
		return ws, nil, err
	}
	return ws, func() { v.revision.Add(1); release(); e.semantic.wake(name) }, nil
}

func (s *semanticEngine) initializeSpace(ctx context.Context, name string, ws [8]byte) error {
	v := s.vault(ws)
	v.initMu.Lock()
	defer v.initMu.Unlock()
	initial, err := s.initialSpace(ctx, ws, 0)
	if err != nil || initial == nil {
		return err
	}
	return s.native.SaveManifest(ctx, ws, *initial.Native)
}

func (s *semanticEngine) initialSpace(ctx context.Context, ws [8]byte, size int) (*storage.InitialSpace, error) {
	current, err := s.manifest(ws)
	if err != nil {
		return nil, err
	}
	if current.State.Active.Dim != 0 {
		if size == 0 {
			return nil, nil
		}
		return nil, clientEmbeddingError(types.CheckDim(current.State.Active.Dim, size))
	}
	dim, err := s.engine.store.VaultEmbedDimOnDisk(ws)
	if err != nil {
		return nil, err
	}
	if dim != 0 {
		if size == 0 {
			return nil, nil
		}
		return nil, clientEmbeddingError(types.CheckDim(dim, size))
	}
	spec, id, err := s.configured()
	if err != nil {
		return nil, nil
	}
	if size != 0 {
		if err := types.CheckDim(spec.Dim, size); err != nil {
			return nil, clientEmbeddingError(err)
		}
	}
	if current.State.Epoch != 0 {
		return nil, nil
	}
	stats, err := s.native.VaultStats(ctx, ws)
	if err != nil || stats.Total != 0 {
		return nil, err
	}
	if err := s.writable(ctx); err != nil {
		return nil, err
	}
	m := storage.ActiveManifest(spaces.Space{ID: id, Dim: spec.Dim}, spec, id)
	m.SampleRev = s.vault(ws).sampleRev.Load()
	return &storage.InitialSpace{Native: &m}, nil
}

func (s *semanticEngine) reconcile(ctx context.Context, name string, ws [8]byte, job *vaultjob.Job) error {
	spec, configID, err := s.configured()
	if err != nil {
		return err
	}
	m, err := s.manifest(ws)
	if err != nil {
		return err
	}
	b := newSpaceBatch(name, ws, m)
	for id := range m.Frozen {
		if s.transitions.Reclaim(b, id) && id == (spaces.SpaceID{}) {
			b.Legacy = false
		}
	}
	if m.State.Active != m.State.Desired && m.Configured[m.State.Desired.ID] != configID {
		if err := s.transitions.Abort(b); err != nil {
			return err
		}
	}
	matched := b.matches(spec)
	if b.State().Active == b.State().Desired && job == nil && (matched || b.RolledBackFrom == configID) {
		if len(b.deleted) > 0 {
			if err := s.checkpoint(ctx, b, nil); err != nil {
				return err
			}
		}
		if !matched {
			return nil
		}
		if b.RepairMissing {
			if err := s.repairRollback(ctx, b); err != nil {
				return err
			}
		} else if b.State().Enumerated && b.Total > 0 {
			if err := s.backfill(ctx, b, nil); err != nil {
				return err
			}
			if s.vault(ws).revision.Load() != b.revision {
				return spaces.ErrNotReady
			}
			b.resetEnumeration()
			if err := s.save(ctx, b); err != nil {
				return err
			}
			s.refreshEmbeddingFlags(ctx, b)
		}
		s.schedule(name, ws, b.spaceManifest)
		return nil
	}
	if b.State().Active.ID == (spaces.SpaceID{}) && b.State().Desired.ID == (spaces.SpaceID{}) {
		dim, err := s.engine.store.VaultEmbedDimOnDisk(ws)
		if err != nil {
			return err
		}
		b.Legacy = dim > 0
		if dim == 0 && job == nil && b.State().Epoch == 0 {
			if err := s.initializeSpace(ctx, name, ws); err != nil {
				return err
			}
			m, err := s.manifest(ws)
			if err != nil {
				return err
			}
			if m.matches(spec) {
				s.schedule(name, ws, m)
				s.notify()
				return nil
			}
			if m.State.Epoch != 0 {
				s.wake(name)
				return nil
			}
		}
	}
	if b.State().Active == b.State().Desired {
		if _, frozen := b.Frozen[configID]; matched || frozen {
			spec.Revision = fmt.Sprintf("%s-refresh-%d", spec.Revision, b.State().Epoch+1)
		}
		if err := s.transitions.Begin(b, spec); err != nil {
			return err
		}
		b.Configured[b.State().Desired.ID] = configID
		b.RolledBackFrom = spaces.SpaceID{}
	}
	if err := s.checkpoint(ctx, b, nil); err != nil {
		return err
	}
	for {
		if err := s.backfill(ctx, b, job); err != nil {
			return err
		}
		err := s.activate(ctx, b, false)
		if err == nil {
			s.activated(b)
			s.refreshEmbeddingFlags(ctx, b)
			return nil
		}
		if !errors.Is(err, spaces.ErrNotReady) && !errors.Is(err, auth.ErrVaultBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (s *semanticEngine) refreshEmbeddingFlags(ctx context.Context, b *spaceBatch) {
	for _, id := range b.ids {
		if ctx.Err() != nil {
			return
		}
		eng := b.rows[id]
		if len(eng.Embedding) == 0 {
			if err := s.engine.store.SetDigestFlagIfLive(ctx, b.ws, eng.ID, plugin.DigestEmbed, storage.EnrichmentInputHash(eng)); err != nil && !errors.Is(err, storage.ErrSupersededDeleted) {
				slog.Warn("refresh embedding flag", "error", err)
			}
		}
	}
}

func (b *spaceBatch) resetEnumeration() {
	b.spaceManifest.State.Cursor = ""
	b.spaceManifest.State.Enumerated = false
	b.Total, b.Completed = 0, 0
}

func (s *semanticEngine) backfill(ctx context.Context, b *spaceBatch, job *vaultjob.Job) error {
	if err := s.scan(ctx, b); err != nil {
		return err
	}
	if err := s.readVectors(ctx, b, b.State().Desired.ID); err != nil {
		return err
	}
	b.resetEnumeration()
	state := b.State()
	clear(b.jobs)
	if b.Configured[state.Active.ID] == b.Configured[state.Desired.ID] || state.Active.ID == (spaces.SpaceID{}) || b.Specs[state.Active.ID] == spaces.EmbeddedSpec(state.Active.Dim) {
		for _, id := range b.ids {
			current, err := s.currentVector(b, id)
			if err != nil {
				return err
			}
			if current.Origin == spaces.Caller && len(current.Values) == state.Desired.Dim {
				b.PutVector(state.Desired.ID, id, current)
			}
		}
	}
	for !b.State().Enumerated {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.transitions.Enumerate(b); err != nil {
			return err
		}
	}
	b.Total = len(b.ids)
	b.Completed = b.Total - len(b.jobs)
	if job != nil {
		job.SetTotals(int64(b.Total), 0)
		job.CopyCurrent.Store(int64(b.Completed))
	}
	if err := s.checkpoint(ctx, b, nil); err != nil {
		return err
	}
	var pending []string
	for _, id := range b.ids {
		if _, ok := b.jobs[id]; ok {
			pending = append(pending, id)
		}
	}
	profile := calibration.Profile{SpaceID: b.Configured[state.Desired.ID], Dim: state.Desired.Dim}
	gen := s.generation()
	for ids := range slices.Chunk(pending, 32) {
		texts := make([]string, len(ids))
		for i, id := range ids {
			eng := b.rows[id]
			texts[i] = eng.Concept + " " + eng.Content
		}
		vectors, err := s.EmbedPassages(ctx, profile, gen, texts)
		if err != nil {
			return err
		}
		for i, id := range ids {
			ok, err := s.transitions.Complete(b, b.jobs[id], vectors[i])
			if err != nil {
				return err
			}
			if !ok {
				return spaces.ErrNotReady
			}
		}
		b.Completed += len(ids)
		if job != nil {
			job.CopyCurrent.Store(int64(b.Completed))
		}
		if err := s.checkpoint(ctx, b, ids); err != nil {
			return err
		}
	}
	return nil
}

func (s *semanticEngine) activate(ctx context.Context, b *spaceBatch, rollback bool) error {
	state := b.State()
	target := state.Desired
	var proof spaces.Verification
	if rollback {
		target = state.Previous
	} else {
		var err error
		proof, err = spaces.Verify(b)
		if err != nil {
			return err
		}
	}
	vectors := make(map[[16]byte][]float32, len(b.ids))
	for _, id := range b.ids {
		rev, _ := b.SearchableRevision(id)
		if v, ok := b.Vector(target.ID, id); ok && v.InputRev == rev {
			vectors[b.rows[id].ID] = v.Values
		}
	}
	if !rollback && len(vectors) != len(b.ids) {
		return spaces.ErrNotReady
	}
	image, err := hnsw.Build(ctx, hnsw.VectorSnapshot{Vectors: vectors}, hnsw.Params{Space: b.ws, SpaceID: target.ID})
	if err != nil {
		return err
	}
	defer image.Close()
	b.ready = target.ID
	v := s.vault(b.ws)
	v.gate.Lock()
	defer v.gate.Unlock()
	e := s.engine
	_, release, err := e.vaults.BeginReset(b.name)
	if err != nil {
		return err
	}
	defer release()
	if v.revision.Load() != b.revision {
		return spaces.ErrNotReady
	}
	if err := s.stageSwitch(ctx, b, target); err != nil {
		return err
	}
	if rollback {
		if err := s.transitions.Rollback(b); err != nil {
			return err
		}
		b.RolledBackFrom = b.Configured[state.Active.ID]
		b.RepairMissing = len(vectors) != len(b.ids)
	} else {
		b.RepairMissing = false
		if err := s.transitions.Cutover(b, proof); err != nil {
			return err
		}
	}
	b.resetEnumeration()
	v.revision.Add(1)
	b.SampleRev = max(b.SampleRev, v.sampleRev.Load()) + 1
	v.sampleRev.Store(b.SampleRev)
	if e.hnswRegistry != nil {
		e.hnswRegistry.BeginClear(b.ws)
		defer e.hnswRegistry.EndClear(b.ws)
	}
	if state.Active.ID == (spaces.SpaceID{}) && b.Legacy {
		b.Freeze(spaces.SpaceID{}, s.cfg.Clock.Now().Add(cmp.Or(s.cfg.Grace, 24*time.Hour)))
	}
	if err := s.save(ctx, b); err != nil {
		return err
	}
	e.resetTwinVault(b.ws)
	v.unavailable.Store(false)
	return nil
}

func (s *semanticEngine) activated(b *spaceBatch) {
	if spec, _, err := s.configured(); err == nil && b.matches(spec) {
		s.schedule(b.name, b.ws, b.spaceManifest)
		if b.RepairMissing {
			s.wake(b.name)
		}
	}
	s.notify()
}

func (s *semanticEngine) repairRollback(ctx context.Context, b *spaceBatch) error {
	e := s.engine
	p := calibration.Profile{SpaceID: b.State().Active.ID, Dim: b.State().Active.Dim}
	gen := s.generation()
	err := e.store.ScanEngrams(ctx, b.ws, func(eng *storage.Engram) error {
		if !spaceSearchable(eng) || len(eng.Embedding) != 0 {
			return nil
		}
		rows, err := s.EmbedPassages(ctx, p, gen, []string{eng.Concept + " " + eng.Content})
		if err != nil {
			return err
		}
		hash := storage.EnrichmentInputHash(eng)
		applied, err := e.store.RepairSpaceEmbedding(ctx, b.ws, eng.ID, rows[0], hash, spaceSearchable)
		if errors.Is(err, storage.ErrSupersededDeleted) {
			return nil
		}
		if err != nil || !applied {
			return err
		}
		s.vault(b.ws).revision.Add(1)
		if e.hnswRegistry != nil {
			if err := e.hnswRegistry.InsertMissing(ctx, b.ws, eng.ID, rows[0]); err != nil {
				return err
			}
		}
		if eng.State == storage.StateArchived || eng.State == storage.StateSoftDeleted {
			return nil
		}
		return e.store.SetDigestFlagIfLive(ctx, b.ws, eng.ID, plugin.DigestEmbed, hash)
	})
	if err != nil {
		return err
	}
	b.RepairMissing = false
	return s.checkpoint(ctx, b, nil)
}

func (s *semanticEngine) notify() {
	if fn, ok := s.engine.onWrite.Load().(func()); ok && fn != nil {
		fn()
	}
}

type embeddingStore struct {
	plugin.PluginStore
	plugin.StageFailureStore
	atomicStore plugin.AtomicEmbeddingStore
	s           *semanticEngine
}

func SpaceEmbeddingStore(e *Engine, base plugin.PluginStore) plugin.PluginStore {
	if e.semantic == nil {
		return base
	}
	return &embeddingStore{base, base.(plugin.StageFailureStore), base.(plugin.AtomicEmbeddingStore), e.semantic}
}

func (a *embeddingStore) allowed(ws [8]byte) bool {
	m, err := a.s.manifest(ws)
	spec, _, configErr := a.s.configured()
	return err == nil && configErr == nil && m.matches(spec)
}

type spaceIterator struct {
	plugin.EngramIterator
	allowed func([8]byte) bool
}

func (it *spaceIterator) Next() bool {
	for it.EngramIterator.Next() {
		if it.allowed(it.CurrentWS()) {
			return true
		}
	}
	return false
}

func (a *embeddingStore) ScanPending(ctx context.Context, span storage.PendingRange) plugin.EngramIterator {
	return &spaceIterator{a.PluginStore.ScanPending(ctx, span), a.allowed}
}

func (a *embeddingStore) ApplyEmbeddingAtomic(ctx context.Context, ref plugin.EngramRef, vec []float32, flag uint16, hash [32]byte) (bool, error) {
	v := a.s.vault(ref.WS)
	v.gate.RLock()
	defer v.gate.RUnlock()
	if !a.allowed(ref.WS) {
		return false, nil
	}
	if caller, err := a.s.callerEmbedding(ref.WS, ref.ID); err != nil || caller {
		return false, err
	}
	applied, err := a.atomicStore.ApplyEmbeddingAtomic(ctx, ref, vec, flag, hash)
	if applied {
		v.revision.Add(1)
		if owner, err := a.s.engine.store.VaultOwner(ref.WS); err == nil && owner != "" {
			a.s.wake(owner)
		}
	}
	return applied, err
}
