package episodic

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type V2Backend interface {
	DatasetID() [16]byte
	LookupVault(string) ([16]byte, [16]byte, bool)
	Pin(context.Context, policy.Grant) (storage.View, error)
	Submit(context.Context, policy.Grant, storage.Prepared) (storage.Commit, error)
}

type V2EpisodicStore struct {
	store   V2Backend
	clock   policy.Clock
	resolve func([8]byte) (string, bool)
}

var _ EpisodicStore = (*V2EpisodicStore)(nil)

var episodeLocks [256]sync.Mutex

func NewV2EpisodicStore(store V2Backend, clock policy.Clock, resolve func([8]byte) (string, bool)) *V2EpisodicStore {
	return &V2EpisodicStore{store: store, clock: clock, resolve: resolve}
}

func (s *V2EpisodicStore) now() time.Time {
	return time.Unix(0, s.clock.NowUnixNano()).UTC()
}

func (s *V2EpisodicStore) grant(ws [8]byte, op policy.OpClass) (policy.Grant, error) {
	name, ok := s.resolve(ws)
	if !ok {
		return policy.Grant{}, storage.ErrVaultNotFound
	}
	dataset := s.store.DatasetID()
	id, inc, ok := s.store.LookupVault(name)
	if !ok {
		return policy.Grant{}, storage.ErrVaultNotFound
	}
	return policy.IssueGrant(policy.GrantSpec{
		Principal: "episodic", DatasetID: dataset, VaultID: id, Incarnation: inc, Mode: policy.ModeFull, OpClass: op,
	})
}

func (s *V2EpisodicStore) putEpisode(ctx context.Context, g policy.Grant, row codec.Episode) error {
	cmd, err := storage.PreparePutEpisode(row)
	if err != nil {
		return err
	}
	_, err = s.store.Submit(ctx, g, cmd)
	return err
}

func episodeFromRow(row codec.Episode) *Episode {
	return &Episode{ID: row.ID, Title: row.Title, CreatedAt: row.CreatedAt, ClosedAt: row.ClosedAt, FrameCount: row.FrameCount}
}

func frameFromRow(row codec.EpisodeFrame) *EpisodeFrame {
	return &EpisodeFrame{EpisodeID: row.EpisodeID, Position: uint32(row.Position), EngramID: row.EngramID, AddedAt: row.AddedAt, Note: row.Note}
}

func (s *V2EpisodicStore) CreateEpisode(ctx context.Context, ws [8]byte, title string) (*Episode, error) {
	g, err := s.grant(ws, policy.OpMutate)
	if err != nil {
		return nil, err
	}
	now := s.now()
	row := codec.Episode{ID: types.NewULIDWithTime(now), Title: title, CreatedAt: now}
	if err := s.putEpisode(ctx, g, row); err != nil {
		return nil, err
	}
	return episodeFromRow(row), nil
}

func (s *V2EpisodicStore) readEpisode(ctx context.Context, g policy.Grant, id types.ULID) (codec.Episode, bool, error) {
	v, err := s.store.Pin(ctx, g)
	if err != nil {
		return codec.Episode{}, false, err
	}
	defer v.Close()
	return v.GetEpisode(id)
}

func (s *V2EpisodicStore) GetEpisode(ctx context.Context, ws [8]byte, id types.ULID) (*Episode, error) {
	g, err := s.grant(ws, policy.OpRead)
	if err != nil {
		return nil, err
	}
	row, ok, err := s.readEpisode(ctx, g, id)
	if err != nil || !ok {
		return nil, err
	}
	return episodeFromRow(row), nil
}

func (s *V2EpisodicStore) AppendFrame(ctx context.Context, ws [8]byte, id, engram types.ULID, note string) (*EpisodeFrame, error) {
	g, err := s.grant(ws, policy.OpMutate)
	if err != nil {
		return nil, err
	}
	lock := &episodeLocks[id[15]]
	lock.Lock()
	defer lock.Unlock()
	ep, ok, err := s.readEpisode(ctx, g, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, storage.ErrNotFound
	}
	if ep.FrameCount >= math.MaxUint32 {
		return nil, fmt.Errorf("episodic: episode frame count overflow (max %d)", math.MaxUint32)
	}
	frame := codec.EpisodeFrame{EpisodeID: id, Position: uint64(ep.FrameCount), EngramID: engram, AddedAt: s.now(), Note: note}
	cmd, err := storage.PreparePutEpisodeFrame(frame)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err = s.store.Submit(context.WithoutCancel(ctx), g, cmd); err != nil {
		return nil, err
	}
	return frameFromRow(frame), nil
}

func (s *V2EpisodicStore) CloseEpisode(ctx context.Context, ws [8]byte, id types.ULID) error {
	g, err := s.grant(ws, policy.OpMutate)
	if err != nil {
		return err
	}
	lock := &episodeLocks[id[15]]
	lock.Lock()
	defer lock.Unlock()
	ep, ok, err := s.readEpisode(ctx, g, id)
	if err != nil {
		return err
	}
	if !ok {
		return storage.ErrNotFound
	}
	if ep.ClosedAt != nil {
		return nil
	}
	now := s.now()
	ep.ClosedAt = &now
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.putEpisode(context.WithoutCancel(ctx), g, ep)
}

func (s *V2EpisodicStore) view(ctx context.Context, ws [8]byte) (storage.View, error) {
	g, err := s.grant(ws, policy.OpRead)
	if err != nil {
		return nil, err
	}
	return s.store.Pin(ctx, g)
}

func (s *V2EpisodicStore) ListFrames(ctx context.Context, ws [8]byte, id types.ULID) ([]*EpisodeFrame, error) {
	v, err := s.view(ctx, ws)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	rows, err := v.ListEpisodeFrames(id)
	if err != nil {
		return nil, err
	}
	frames := make([]*EpisodeFrame, 0, len(rows))
	for _, row := range rows {
		if row.Position > math.MaxUint32 {
			return nil, fmt.Errorf("episodic: frame position overflow: %d", row.Position)
		}
		frames = append(frames, frameFromRow(row))
	}
	return frames, nil
}

func (s *V2EpisodicStore) ListEpisodes(ctx context.Context, ws [8]byte, limit int) ([]*Episode, error) {
	if limit <= 0 {
		return nil, nil
	}
	v, err := s.view(ctx, ws)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	rows, err := v.ListEpisodes(0)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b codec.Episode) int { return b.CreatedAt.Compare(a.CreatedAt) })
	rows = rows[:min(limit, len(rows))]
	episodes := make([]*Episode, 0, len(rows))
	for _, row := range rows {
		episodes = append(episodes, episodeFromRow(row))
	}
	return episodes, nil
}
