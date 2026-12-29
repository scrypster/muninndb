package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func seedLocal(t *testing.T, s *Store, g policy.Grant, gen uint64) {
	t.Helper()
	before, err := s.ReplicationMeta()
	if err != nil {
		t.Fatal(err)
	}
	submit := domainSubmit(t, s, g)
	submit(PrepareSetProviderHealth(codec.ProviderHealth{BackendID: [32]byte{1}, Generation: gen, StatusCode: 429, Reason: "delayed"}))
	m := codec.HNSWManifest{SpaceID: [32]byte{1}, Generation: gen, Sequence: 2, Count: 2, Dim: 4, Chunks: 2}
	chunks := [][]byte{{byte(gen)}, {8, 9}}
	p, err := PrepareSaveHNSWImage(m, chunks)
	chunks[0][0] = 0
	submit(p, err)
	after, err := s.ReplicationMeta()
	if err != nil || after.HeadSeq != before.HeadSeq || after.AppliedSeq != before.AppliedSeq || after.HeadDigest != before.HeadDigest {
		t.Fatal(before, after, err)
	}
	if _, ok, err := s.ReplicationEntry(before.HeadSeq + 1); err != nil || ok {
		t.Fatal("unexpected local log entry", err)
	}
}

func checkLocal(t *testing.T, v View, gen uint64) {
	t.Helper()
	id := [32]byte{1}
	if h, ok, err := v.GetProviderHealth(id); !ok || err != nil || h.Generation != gen || h.StatusCode != 429 {
		t.Fatal(h, ok, err)
	}
	if rows, err := v.ListProviderHealth(); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if m, ok, err := v.LoadHNSWManifest(id); err != nil || !ok || m.Generation != gen || m.Chunks != 2 {
		t.Fatal(m, ok, err)
	}
	if data, ok, err := v.LoadHNSWChunk(id, gen, 0); err != nil || !ok || len(data) != 1 || data[0] != byte(gen) {
		t.Fatal(data, ok, err)
	}
	if _, ok, err := v.LoadHNSWChunk(id, gen, 2); ok || err != nil {
		t.Fatal("chunk past manifest", err)
	}
}

func TestDomainReplicaAndLocalImages(t *testing.T) {
	ctx := t.Context()
	auth := testSnapshotAuth(t)
	clock, history, _, leader, follower := openClusterPairR3(t, "domain", auth)
	peer, err := policy.IssuePeerGrant("node-1", 1, history, clock.MonotonicNano()+int64(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	domainSubmit(t, leader, domainGrant(t, leader, ""))(PrepareCreateVault("default", clock))
	g := domainGrant(t, leader, "default")
	submit := domainSubmit(t, leader, g)
	seedDomain(t, leader, g, clock)
	syncFollower := func() {
		t.Helper()
		m, err := follower.ReplicationMeta()
		if err != nil {
			t.Fatal(err)
		}
		head, err := leader.ReplicationMeta()
		if err != nil {
			t.Fatal(err)
		}
		for seq := m.HeadSeq + 1; seq <= head.HeadSeq; seq++ {
			entry, ok, err := leader.ReplicationEntry(seq)
			if err != nil || !ok {
				t.Fatal(seq, err)
			}
			for _, op := range entry.Ops {
				if !prefix.ReplicatedKey(op.Key) {
					t.Fatalf("local operation in entry %d", seq)
				}
			}
			if _, err = follower.Apply(ctx, peer, entry); err != nil {
				t.Fatal(seq, err)
			}
		}
	}
	syncFollower()
	verifyDomain(t, domainPin(t, follower, g), "default")
	seedLocal(t, leader, g, 1)
	seedLocal(t, follower, g, 7)
	old := domainPin(t, follower, g)
	checkLocal(t, old, 7)
	ordinary, err := PreparePutDreamState(codec.DreamState{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = follower.Submit(ctx, g, ordinary); !errors.Is(err, ErrNotLeader) {
		t.Fatal(err)
	}
	submit(PrepareRenameVault("default", "renamed"))
	snap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	rows := readSnapshotRows(t, snap)
	for _, r := range rows {
		if r.Key[0] == prefix.ProviderHealth || r.Key[0] == prefix.VaultLocalAccelerator {
			t.Fatal("export included local state")
		}
	}
	staged, err := StageSnapshot(ctx, snap.Manifest(), NewSliceSnapshotIterator(rows), NewSliceProofIterator(readSnapshotProofs(t, snap)), auth, vfs.NewMem(), "domain-stage")
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	if err := follower.InstallSnapshot(ctx, peer, staged); err != nil {
		t.Fatal(err)
	}
	current := domainPin(t, follower, g)
	verifyDomain(t, current, "renamed")
	checkLocal(t, current, 7)
	verifyDomain(t, old, "default")
	submit(PrepareRenameVault("renamed", "again"))
	syncFollower()
	verifyDomain(t, domainPin(t, follower, g), "again")
	submit(PrepareClearVault(clock), nil)
	syncFollower()
	refreshed := domainGrant(t, follower, "again")
	live := domainPin(t, follower, refreshed)
	if _, ok, err := live.LoadHNSWManifest([32]byte{1}); ok || err != nil {
		t.Fatal("image survived clear", err)
	}
	if _, ok, err := live.GetProviderHealth([32]byte{1}); !ok || err != nil {
		t.Fatal("lost node state", err)
	}
	if _, ok, err := live.GetDreamState(); ok || err != nil {
		t.Fatal(err)
	}
	if _, ok, err := live.GetAPIKey("access"); !ok || err != nil {
		t.Fatal(err)
	}
	seedLocal(t, follower, refreshed, 9)
	domainSubmit(t, leader, refreshed)(PrepareDeleteVault("again"))
	syncFollower()
	for _, s := range []*Store{leader, follower} {
		if _, _, ok := s.LookupVault("again"); ok {
			t.Fatal("vault still registered")
		}
		if _, err := s.Pin(ctx, refreshed); !errors.Is(err, ErrVaultNotFound) {
			t.Fatal(err)
		}
		global := domainPin(t, s, domainGrant(t, s, ""))
		if _, ok, err := global.GetAPIKeyByHash([32]byte{1}); ok || err != nil {
			t.Fatal(err)
		}
		if _, ok, err := global.GetCapabilityByHash([32]byte{1}); ok || err != nil {
			t.Fatal(err)
		}
	}
	checkLocal(t, current, 7)
}

func TestDomainRestartAndLocalDelete(t *testing.T) {
	fs := vfs.NewMem()
	e := newTestEnv(t, func(o *Options) { o.FS = fs })
	seedDomain(t, e.store, e.admin, e.clock)
	seedLocal(t, e.store, e.admin, 2)
	if err := e.store.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(Options{Path: "mem-v2", FS: fs, Clock: e.clock, GroupCommitDelay: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	old := domainPin(t, s, e.admin)
	verifyDomain(t, old, "default")
	checkLocal(t, old, 2)
	seedLocal(t, s, e.admin, 3)
	current := domainPin(t, s, e.admin)
	if _, ok, err := current.LoadHNSWChunk([32]byte{1}, 2, 0); ok || err != nil {
		t.Fatal(err)
	}
	checkLocal(t, current, 3)
	submit := domainSubmit(t, s, e.admin)
	submit(PrepareDeleteProviderHealth([32]byte{1}))
	submit(PrepareDeleteHNSWImage([32]byte{1}))
	checkLocal(t, old, 2)
	v := domainPin(t, s, e.admin)
	if _, ok, err := v.GetProviderHealth([32]byte{1}); ok || err != nil {
		t.Fatal(err)
	}
	if _, ok, err := v.LoadHNSWManifest([32]byte{1}); ok || err != nil {
		t.Fatal(err)
	}
	if _, ok, err := v.LoadHNSWChunk([32]byte{1}, 3, 1); ok || err != nil {
		t.Fatal(err)
	}
	m := codec.HNSWManifest{SpaceID: [32]byte{1}, Generation: 1, Chunks: 1, Dim: 1, Count: 1}
	if _, err := PrepareSaveHNSWImage(m, nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal(err)
	}
	if _, err := PrepareSaveHNSWImage(m, [][]byte{make([]byte, codec.MaxHNSWChunkBytes+1)}); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
}

func TestDomainMixedFollowerSubmissions(t *testing.T) {
	clock, history, _, leader, follower := openClusterPairR3(t, "mixed", testSnapshotAuth(t))
	domainSubmit(t, leader, domainGrant(t, leader, ""))(PrepareCreateVault("default", clock))
	g := domainGrant(t, leader, "default")
	entry, ok, err := leader.ReplicationEntry(1)
	if err != nil || !ok {
		t.Fatal(err)
	}
	peer, err := policy.IssuePeerGrant("node-1", 1, history, clock.MonotonicNano()+int64(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = follower.Apply(t.Context(), peer, entry); err != nil {
		t.Fatal(err)
	}
	local, err := PrepareSetProviderHealth(codec.ProviderHealth{BackendID: [32]byte{1}, Generation: 10})
	if err != nil {
		t.Fatal(err)
	}
	replicated, err := PreparePutDreamState(codec.DreamState{EngramsAtDream: 5})
	if err != nil {
		t.Fatal(err)
	}
	const count = 200
	type outcome struct {
		local bool
		err   error
	}
	results := make(chan outcome, count)
	for i := range count {
		go func() {
			var req Prepared = local
			if i%2 == 1 {
				req = replicated
			}
			_, err := follower.Submit(t.Context(), g, req)
			results <- outcome{i%2 == 0, err}
		}()
	}
	for range count {
		res := <-results
		if res.local && res.err != nil || !res.local && !errors.Is(res.err, ErrNotLeader) {
			t.Errorf("local=%v error=%v", res.local, res.err)
		}
	}
	v := domainPin(t, follower, g)
	if h, ok, err := v.GetProviderHealth([32]byte{1}); err != nil || !ok || h.Generation != 10 {
		t.Fatal(h, err)
	}
	if _, ok, err := v.GetDreamState(); ok || err != nil {
		t.Fatal(err)
	}
	if m, err := follower.ReplicationMeta(); err != nil || m.HeadSeq != 1 {
		t.Fatal(m, err)
	}
	if _, ok, err := follower.ReplicationEntry(2); ok || err != nil {
		t.Fatal(err)
	}
}
