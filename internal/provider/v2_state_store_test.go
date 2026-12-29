package provider

import (
	"math"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func TestV2ProviderFollowerRestart(t *testing.T) {
	now := time.Unix(1800000000, 123456789).UTC()
	clock := policy.NewManualClock(now.UnixNano())
	opts := storage.Options{Path: t.TempDir(), Clock: clock, InitialRole: storage.RoleFence{
		Role: storage.RoleFollower, LeaderID: "leader", Term: 1, LeaseValidUntilNs: int64(time.Hour),
	}}
	open := func() *storage.Store {
		t.Helper()
		db, err := storage.Open(opts)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	before, err := db.ReplicationMeta()
	if err != nil {
		t.Fatal(err)
	}
	backend := BackendID{Endpoint: "endpoint", Model: "test", CredentialRef: "account", Purpose: "embed"}
	want := PersistedState{State: StatePausedOperatorAction, StatusCode: 402, Reason: "paused",
		RetryNotBefore: now.Add(time.Hour), RateLimitUntil: now.Add(time.Minute), ProviderRetryUntil: now.Add(time.Second),
		ProviderRetryStatus: 503, ProviderRetryReason: "unavailable", Generation: math.MaxUint64, UpdatedAt: now}
	store := NewV2StateStore(db, clock)
	if err := store.Save(backend, want); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	store = NewV2StateStore(db, clock)
	if got, ok, err := store.Load(backend); err != nil || !ok || got != want {
		t.Fatal(got, ok, err)
	}
	if err := store.Delete(backend); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.Load(backend); err != nil || ok {
		t.Fatal(ok, err)
	}
	checkPersistedPauseAndThrottle(t, store, func() {
		if meta, err := db.ReplicationMeta(); err != nil || meta.HeadSeq != before.HeadSeq {
			t.Fatal(meta, err)
		}
	})
	if meta, err := db.ReplicationMeta(); err != nil || meta.HeadSeq != before.HeadSeq || meta.HeadDigest != before.HeadDigest || meta.AppliedSeq != before.AppliedSeq {
		t.Fatal(meta, err)
	}
}
