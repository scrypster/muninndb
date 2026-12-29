package episodic

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func openV2Episodes(t *testing.T, path string) (*V2EpisodicStore, *storage.Store, *policy.ManualClock) {
	t.Helper()
	clock := policy.NewManualClock(time.Unix(1800000000, 0).UnixNano())
	db, err := storage.Open(storage.Options{Path: path, Clock: clock, GroupCommitDelay: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	g, err := policy.IssueGrant(policy.GrantSpec{DatasetID: db.DatasetID(), Mode: policy.ModeAdmin, OpClass: policy.OpAdmin})
	if err != nil {
		t.Fatal(err)
	}
	names := map[[8]byte]string{}
	for _, name := range []string{"test-vault", "second"} {
		names[keys.VaultPrefix(name)] = name
		if _, _, ok := db.LookupVault(name); ok {
			continue
		}
		cmd, err := storage.PrepareCreateVault(name, clock)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Submit(t.Context(), g, cmd); err != nil {
			t.Fatal(err)
		}
	}
	return NewV2EpisodicStore(db, clock, func(ws [8]byte) (string, bool) { name, ok := names[ws]; return name, ok }), db, clock
}

func TestV2ConcurrentAppendAndReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	s, db, clock := openV2Episodes(t, dir)
	ws := keys.VaultPrefix("test-vault")
	for _, title := range []string{"first", "second", "third"} {
		if _, err := s.CreateEpisode(ctx, ws, title); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Nanosecond)
	}
	rows, err := s.ListEpisodes(ctx, ws, 2)
	if err != nil || len(rows) != 2 || rows[0].Title != "third" || rows[1].Title != "second" {
		t.Fatal(rows, err)
	}
	id := rows[0].ID
	if other, err := s.GetEpisode(ctx, keys.VaultPrefix("second"), id); err != nil || other != nil {
		t.Fatal(other, err)
	}
	if _, err := s.GetEpisode(ctx, [8]byte{}, id); !errors.Is(err, storage.ErrVaultNotFound) {
		t.Fatal(err)
	}
	const count = 200
	stores := []EpisodicStore{s, NewV2EpisodicStore(db, clock, s.resolve)}
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			engram := types.ULID{byte(i + 1)}
			f, err := stores[i%2].AppendFrame(ctx, ws, id, engram, "note")
			if err != nil || f.EngramID != engram {
				t.Errorf("append %d: %v, %v", i, f, err)
			}
		})
	}
	wg.Wait()
	if err := s.CloseEpisode(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	closed := time.Unix(0, clock.NowUnixNano()).UTC()
	clock.Advance(time.Hour)
	if err := s.CloseEpisode(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendFrame(ctx, ws, id, types.ULID{1}, "late"); !errors.Is(err, storage.ErrConflict) {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, _, _ = openV2Episodes(t, dir)
	ep, err := s.GetEpisode(ctx, ws, id)
	if err != nil || ep == nil || ep.ClosedAt == nil || !ep.ClosedAt.Equal(closed) || ep.FrameCount != count {
		t.Fatal(ep, err)
	}
	frames, err := s.ListFrames(ctx, ws, id)
	if err != nil || len(frames) != count {
		t.Fatal(len(frames), err)
	}
	seen := map[types.ULID]bool{}
	for i, f := range frames {
		if seen[f.EngramID] || f.Position != uint32(i) || f.Note != "note" || f.EpisodeID != id {
			t.Fatal(i, f)
		}
		seen[f.EngramID] = true
	}
}
