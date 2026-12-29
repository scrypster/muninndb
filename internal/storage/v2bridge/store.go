package v2bridge

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/scrypster/muninndb/internal/episodic"
	"github.com/scrypster/muninndb/internal/scoring"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/replication"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

type Backend interface {
	v2.Publisher
	DatasetID() [16]byte
	LookupVault(string) ([16]byte, [16]byte, bool)
}

type Store struct {
	episodic.EpisodicStore
	locks       [256]sync.Mutex
	feedbackMu  sync.Mutex
	throttle    *scoring.FeedbackThrottle
	transitions *storage.TransitionCache
	backend     Backend
	clock       policy.Clock
	mu          sync.RWMutex
	names       map[[8]byte]string
}

var _ storage.EngineStore = (*Store)(nil)
var _ storage.TransitionStore = (*Store)(nil)

func New(backend Backend, clock policy.Clock) *Store {
	s := &Store{throttle: scoring.NewFeedbackThrottle(), backend: backend, clock: clock, names: make(map[[8]byte]string)}
	s.EpisodicStore = episodic.NewV2EpisodicStore(backend, clock, func(ws [8]byte) (string, bool) {
		name, err := s.VaultOwner(ws)
		return name, err == nil
	})
	return s
}

func (s *Store) now() time.Time { return time.Unix(0, s.clock.NowUnixNano()).UTC() }
func (s *Store) Close() error {
	s.mu.Lock()
	cache := s.transitions
	s.transitions = nil
	s.mu.Unlock()
	if cache != nil {
		cache.Close()
	}
	switch b := s.backend.(type) {
	case interface{ Close(context.Context) error }:
		return b.Close(context.Background())
	case interface{ Close() error }:
		return b.Close()
	}
	return nil
}

func (s *Store) grant(ctx context.Context, id, inc [16]byte, op policy.OpClass) (policy.Grant, error) {
	mode := policy.ModeFull
	if op == policy.OpRead && storage.NoAccessCacheStampFromContext(ctx) {
		mode = policy.ModeObserve
	}
	if op == policy.OpAdmin {
		mode = policy.ModeAdmin
	}
	return policy.IssueGrant(policy.GrantSpec{Principal: "engine", DatasetID: s.backend.DatasetID(), VaultID: id, Incarnation: inc, Mode: mode, OpClass: op})
}

func (s *Store) catalog(ctx context.Context) (v2.View, error) {
	g, err := s.grant(ctx, [16]byte{}, [16]byte{}, policy.OpAdmin)
	if err != nil {
		return nil, err
	}
	return s.backend.Pin(ctx, g)
}

func (s *Store) DiskSize() int64 {
	v, err := s.catalog(context.Background())
	if err != nil {
		return 0
	}
	defer v.Close()
	return v2.DiskSize(v)
}

func (s *Store) VaultPrefix(name string) [8]byte {
	ws := keys.VaultPrefix(name)
	s.mu.Lock()
	if existing, ok := s.names[ws]; ok && existing != name {
		s.names[ws] = ""
	} else {
		s.names[ws] = name
	}
	s.mu.Unlock()
	return ws
}

func (s *Store) ResolveVaultPrefix(name string) [8]byte {
	if name == "" {
		name = "default"
	}
	return s.VaultPrefix(name)
}

func (s *Store) ResolveVault(name string) ([8]byte, bool, error) {
	ws := s.ResolveVaultPrefix(name)
	registered, err := s.name(context.Background(), ws)
	if err != nil {
		return [8]byte{}, false, err
	}
	v, err := s.catalog(context.Background())
	if err != nil {
		return ws, false, err
	}
	defer v.Close()
	reg, found, err := v.GetVaultRegistration(registered)
	if err != nil {
		return ws, false, err
	}
	if reg.ReservedBy != [16]byte{} {
		return ws, false, storage.ErrVaultNameCollision
	}
	return ws, found && !reg.AuthOnly, nil
}

func (s *Store) list(ctx context.Context) ([]string, error) {
	view, err := s.catalog(ctx)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	rows, err := view.ListVaults()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.AuthOnly {
			continue
		}
		s.VaultPrefix(row.Name)
		names = append(names, row.Name)
	}
	slices.Sort(names)
	return names, nil
}

func (s *Store) ListVaultNames() ([]string, error) { return s.list(context.Background()) }
func (s *Store) VaultOwner(ws [8]byte) (string, error) {
	return s.name(context.Background(), ws)
}

func (s *Store) name(ctx context.Context, ws [8]byte) (string, error) {
	s.mu.RLock()
	name, ok := s.names[ws]
	s.mu.RUnlock()
	if !ok {
		if _, err := s.list(ctx); err != nil {
			return "", err
		}
		s.mu.RLock()
		name, ok = s.names[ws]
		s.mu.RUnlock()
	}
	if !ok {
		return "", v2.ErrVaultNotFound
	}
	if name == "" {
		return "", storage.ErrVaultNameCollision
	}
	return name, nil
}

func (s *Store) CreateVault(ctx context.Context, name string) error {
	p, err := v2.PrepareCreateVault(name, s.clock)
	if err != nil {
		return err
	}
	g, err := s.grant(ctx, [16]byte{}, [16]byte{}, policy.OpAdmin)
	if err != nil {
		return err
	}
	_, err = s.commit(ctx, g, p)
	if err == nil {
		s.VaultPrefix(name)
	}
	return err
}

func (s *Store) WriteVaultName(ws [8]byte, name string) error {
	if keys.VaultPrefix(name) != ws {
		return storage.ErrVaultNameCollision
	}
	s.VaultPrefix(name)
	_, registered, err := s.ResolveVault(name)
	if err != nil || registered {
		return err
	}
	err = s.CreateVault(context.Background(), name)
	if errors.Is(err, v2.ErrVaultExists) {
		_, _, err = s.ResolveVault(name)
	}
	return err
}

func (s *Store) resolve(ctx context.Context, ws [8]byte, op policy.OpClass, create bool) (policy.Grant, error) {
	name, err := s.name(ctx, ws)
	if err != nil {
		return policy.Grant{}, err
	}
	id, inc, ok := s.backend.LookupVault(name)
	if !ok && create {
		if err := s.CreateVault(ctx, name); err != nil && !errors.Is(err, v2.ErrVaultExists) {
			return policy.Grant{}, err
		}
		id, inc, ok = s.backend.LookupVault(name)
	}
	if !ok {
		view, err := s.catalog(ctx)
		if err != nil {
			return policy.Grant{}, err
		}
		view.Close()
		return policy.Grant{}, v2.ErrVaultNotFound
	}
	return s.grant(ctx, id, inc, op)
}

func (s *Store) Pin(ctx context.Context, ws [8]byte) (v2.View, error) {
	if snap, ok := ctx.Value(snapshotKey{}).(readSnapshot); ok && snap.store == s && snap.ws == ws {
		if snap.view == nil {
			return nil, v2.ErrVaultNotFound
		}
		return v2.Retain(snap.view, storage.NoAccessCacheStampFromContext(ctx))
	}
	g, err := s.resolve(ctx, ws, policy.OpRead, false)
	if err != nil {
		return nil, err
	}
	return s.backend.Pin(ctx, g)
}

func (s *Store) Submit(ctx context.Context, ws [8]byte, p v2.Prepared) (v2.Commit, error) {
	g, err := s.resolve(ctx, ws, policy.OpMutate, false)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return s.createAndSubmit(ctx, ws, p)
	}
	if err != nil {
		return v2.Commit{}, err
	}
	return s.commit(ctx, g, p)
}

func (s *Store) createAndSubmit(ctx context.Context, ws [8]byte, p v2.Prepared) (v2.Commit, error) {
	name, err := s.name(ctx, ws)
	if err != nil {
		return v2.Commit{}, err
	}
	batch, isBatch := p.(*v2.PreparedBatch)
	if !isBatch {
		batch, err = v2.PrepareBatch(p)
		if err != nil {
			return v2.Commit{}, err
		}
	}
	create, err := v2.PrepareCreateVaultWithBatch(name, s.clock, batch)
	if err != nil {
		return v2.Commit{}, err
	}
	admin, err := s.grant(ctx, [16]byte{}, [16]byte{}, policy.OpAdmin)
	if err != nil {
		return v2.Commit{}, err
	}
	c, err := s.commit(ctx, admin, create)
	if errors.Is(err, v2.ErrVaultExists) {
		grant, err := s.resolve(ctx, ws, policy.OpMutate, false)
		if err != nil {
			return v2.Commit{}, err
		}
		return s.commit(ctx, grant, p)
	}
	if err != nil {
		return v2.Commit{}, err
	}
	results := c.Result.(v2.CreateVaultResult).Initial
	if isBatch {
		c.Result = results
	} else {
		c.Result = results[0]
	}
	return c, nil
}

func (s *Store) SubmitPinned(ctx context.Context, stamp v2.Stamp, p v2.Prepared) (v2.Commit, error) {
	if s.backend.DatasetID() != stamp.DatasetID {
		return v2.Commit{}, v2.ErrIncarnationMismatch
	}
	g, err := s.grant(ctx, stamp.VaultID, stamp.IncarnationID, policy.OpMutate)
	if err != nil {
		return v2.Commit{}, err
	}
	return s.commit(ctx, g, p)
}

func (s *Store) commit(ctx context.Context, g policy.Grant, p v2.Prepared) (v2.Commit, error) {
	c, err := s.backend.Submit(ctx, g, p)
	return c, writeError(err)
}

func writeError(err error) error {
	var collision *v2.AssociationCollision
	if errors.As(err, &collision) {
		return &storage.AssocRelTypeCollisionError{Existing: storage.RelType(collision.Existing.RelType), New: storage.RelType(collision.Incoming.RelType), ExistingWeight: collision.Existing.Weight, Weight: collision.Incoming.Weight, Src: collision.Source, Dst: collision.Target}
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, v2.ErrNotFound):
		return errors.Join(err, storage.ErrNotFound)
	case errors.Is(err, v2.ErrRestoreRequired):
		return errors.Join(err, storage.ErrRestoreRequired)
	case errors.Is(err, v2.ErrDanglingEndpoint):
		return errors.Join(err, storage.ErrDanglingEndpoint)
	case errors.Is(err, v2.ErrConflict):
		return errors.Join(err, storage.ErrConflict)
	case errors.Is(err, v2.ErrNotLeader), errors.Is(err, replication.ErrFenced):
		return errors.Join(err, storage.ErrNotLeader)
	}
	return err
}

func emptyVaultError(err error) error {
	if errors.Is(err, v2.ErrVaultNotFound) {
		return nil
	}
	return err
}

type adminResult struct {
	count  int64
	result any
}

func (s *Store) admin(ctx context.Context, ws [8]byte, p v2.Prepared, rename bool) (adminResult, error) {
	var result adminResult
	s.mu.RLock()
	cache := s.transitions
	s.mu.RUnlock()
	if cache != nil {
		if rename {
			if err := cache.Flush(ctx); err != nil {
				return result, err
			}
		}
		guard := cache.FlushGuard()
		guard.Lock()
		defer guard.Unlock()
	}
	g, err := s.resolve(ctx, ws, policy.OpAdmin, false)
	if err != nil {
		return result, err
	}
	if !rename {
		v, err := s.backend.Pin(ctx, g)
		if err != nil {
			return result, err
		}
		stats, err := v.Stats()
		v.Close()
		if err != nil {
			return result, err
		}
		result.count = int64(stats.Total)
	}
	commit, err := s.commit(ctx, g, p)
	if err != nil {
		return adminResult{}, err
	}
	if cache != nil {
		cache.InvalidateVault(ws)
	}
	result.result = commit.Result
	return result, nil
}

func (s *Store) forgetName(ws [8]byte) {
	s.mu.Lock()
	delete(s.names, ws)
	s.mu.Unlock()
}

func (s *Store) ClearVault(ctx context.Context, ws [8]byte) (int64, error) {
	r, err := s.admin(ctx, ws, v2.PrepareClearVault(s.clock), false)
	return r.count, err
}

func (s *Store) RenameVault(ctx context.Context, from, to string) error {
	p, err := v2.PrepareRenameVault(from, to)
	if err != nil {
		return err
	}
	ws := keys.VaultPrefix(from)
	if _, err = s.admin(ctx, ws, p, true); err != nil {
		return err
	}
	s.forgetName(ws)
	s.VaultPrefix(to)
	return nil
}

func (s *Store) DeleteVault(ctx context.Context, name string) (int64, error) {
	p, err := v2.PrepareDeleteVault(name)
	if err != nil {
		return 0, err
	}
	ws := keys.VaultPrefix(name)
	r, err := s.admin(ctx, ws, p, false)
	if err == nil {
		s.forgetName(ws)
	}
	return r.count, err
}

func (s *Store) VaultStats(ctx context.Context, ws [8]byte) (codec.VaultStats, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return codec.VaultStats{}, emptyVaultError(err)
	}
	defer v.Close()
	return v.Stats()
}

func (s *Store) GetVaultCount(ctx context.Context, ws [8]byte) int64 {
	stats, _ := s.VaultStats(ctx, ws)
	return int64(stats.Total)
}

func (s *Store) TotalEngramCount(ctx context.Context) (int64, error) {
	var total int64
	names, err := s.list(ctx)
	if err != nil {
		return 0, err
	}
	for _, name := range names {
		stats, err := s.VaultStats(ctx, keys.VaultPrefix(name))
		if err != nil {
			return 0, err
		}
		total += int64(stats.Total)
	}
	return total, nil
}

func (s *Store) write(ctx context.Context, ws [8]byte, p v2.Prepared, err error) error {
	if err != nil {
		return err
	}
	_, err = s.Submit(ctx, ws, p)
	return err
}

func submit[T any](s *Store, ctx context.Context, ws [8]byte, p v2.Prepared, err error) (T, error) {
	var zero T
	if err != nil {
		return zero, err
	}
	c, err := s.Submit(ctx, ws, p)
	if err != nil {
		return zero, err
	}
	return c.Result.(T), nil
}
