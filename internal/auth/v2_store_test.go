package auth_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	legacyPrefix "github.com/scrypster/muninndb/internal/prefix"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/episodic"
	"github.com/scrypster/muninndb/internal/index/hnsw"
	rt "github.com/scrypster/muninndb/internal/runtime"
	legacy "github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/upgrade"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

func openV2Auth(t *testing.T, dir string, clock policy.Clock) (*auth.Store, *storage.Store) {
	t.Helper()
	db, err := storage.Open(storage.Options{Path: filepath.Join(dir, "pebble-v2"), Clock: clock, GroupCommitDelay: -1})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return auth.NewV2Store(db, clock), db
}

func checkV2AuthRows(t *testing.T, dir string, opts upgrade.Options) {
	t.Helper()
	session, err := upgrade.EnsureV2(dir, opts)
	require.NoError(t, err)
	defer session.Close()
	require.NoError(t, opts.Target.CheckIndexes(dir, session.DB))
	it, err := session.DB.NewIter(&pebble.IterOptions{LowerBound: []byte{prefix.DatasetGlobal}, UpperBound: []byte{prefix.DatasetGlobal + 1}})
	require.NoError(t, err)
	defer it.Close()
	var logouts int
	for it.First(); it.Valid(); it.Next() {
		require.NoError(t, codec.ValidateKeyAndEnvelope(it.Key(), it.Value()))
		require.NoError(t, codec.ValidateReplicatedKeyAndEnvelope(it.Key(), it.Value()))
		if it.Key()[1] == prefix.KindGlobalAdminUser {
			_, name, err := prefix.ParseGlobalAdminUserKey(it.Key())
			require.NoError(t, err)
			if name[0] == 0 {
				logouts++
			}
		}
	}
	require.NoError(t, it.Error())
	require.Equal(t, 1, logouts)
}

func TestV2AdminLogoutAndBootstrap(t *testing.T) {
	t.Setenv("MUNINN_ADMIN_PASSWORD", "")
	dir := t.TempDir()
	now := time.Unix(1800000000, 0).UTC()
	clock := policy.NewManualClock(now.UnixNano())
	opts := upgrade.Options{Target: upgrade.NewTarget(), AppliedAt: now}
	session, err := upgrade.EnsureV2(dir, opts)
	require.NoError(t, err)
	require.NoError(t, session.Close())
	s, db := openV2Auth(t, dir, clock)
	path := filepath.Join(dir, "auth_secret")
	secret, err := auth.GenerateSecret()
	require.NoError(t, err)
	token, err := auth.NewSessionToken("root", secret)
	require.NoError(t, err)
	sibling, err := auth.NewSessionToken("root", secret)
	require.NoError(t, err)
	claims, err := auth.ParseSessionTokenAt(token, secret, time.Unix(0, 0))
	require.NoError(t, err)
	clock.SetWall(claims.ExpiresAt.Add(-time.Hour).UnixNano())
	var stream context.Context
	h := s.AdminAPIMiddleware(secret, func(w http.ResponseWriter, r *http.Request) { stream = r.Context() })
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: "muninn_session", Value: token})
	h.ServeHTTP(httptest.NewRecorder(), req)
	require.NotNil(t, stream)
	require.NoError(t, s.StreamStillAuthorized(stream, ""))
	principal, ok, err := s.RevokeAdminSession(token, secret)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, auth.AdminSessionPrincipal(token), principal)
	require.ErrorIs(t, s.StreamStillAuthorized(stream, ""), auth.ErrSessionLoggedOut)
	require.False(t, s.AdminExists())
	require.Error(t, s.CreateAdmin("\x00logout:reserved", "test"))
	key, err := auth.Bootstrap(s, path)
	require.NoError(t, err)
	require.NotEmpty(t, key)
	cfg, err := s.GetVaultConfig("default")
	require.NoError(t, err)
	require.True(t, cfg.Public)
	_, _, err = s.GenerateAPIKey("default", "sample", auth.ModeAppend, nil)
	require.NoError(t, err)
	expiry := claims.ExpiresAt
	_, _, err = s.GenerateCapability("default", "sample", auth.ModeObserve, "workflow", &expiry)
	require.NoError(t, err)
	require.NoError(t, s.ValidateAdmin("root", "password"))
	require.ErrorIs(t, s.ChangeAdminPassword("missing", "another"), auth.ErrAdminNotFound)
	invalid := s.ValidateAdmin("root", "wrong")
	require.Error(t, invalid)
	require.Equal(t, invalid, s.ValidateAdmin("missing", "wrong"))
	require.NoError(t, s.ChangeAdminPassword("root", "changed"))
	require.NoError(t, s.CreateAdmin("secondary", "second"))
	admin, err := s.GetAdmin("secondary")
	require.NoError(t, err)
	require.Equal(t, "secondary", admin.Username)
	require.NoError(t, s.DeleteAdmin("secondary"))
	users, err := s.ListAdmins()
	require.NoError(t, err)
	require.Len(t, users, 1)
	require.Equal(t, "root", users[0].Username)
	require.NoError(t, db.Close())
	require.ErrorIs(t, s.ValidateAdminSession(sibling, secret), auth.ErrSessionRevoked)
	checkV2AuthRows(t, dir, opts)
	s, _ = openV2Auth(t, dir, clock)
	reopened, err := auth.Bootstrap(s, path)
	require.NoError(t, err)
	require.Equal(t, key, reopened)
	require.NoError(t, s.ValidateAdmin("root", "changed"))
	require.ErrorIs(t, s.ValidateAdminSession(token, secret), auth.ErrSessionLoggedOut)
	require.NoError(t, s.ValidateAdminSession(sibling, secret))
	require.Equal(t, 1, s.RevokedAdminSessionCount())
	clock.Advance(time.Hour)
	require.Equal(t, 0, s.RevokedAdminSessionCount())
	require.ErrorIs(t, s.ValidateAdminSession(token, secret), auth.ErrSessionExpired)
}

func TestV2CredentialsAndStreams(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	clock := policy.NewManualClock(now.UnixNano())
	dir := t.TempDir()
	s, db := openV2Auth(t, dir, clock)
	expiry := now.Add(time.Hour)
	_, _, err := s.GenerateCapability("one", "test", auth.ModeFull, "workflow", nil)
	require.Error(t, err)
	_, _, err = s.GenerateAPIKey("one", "test", "admin", nil)
	require.Error(t, err)
	for _, test := range []struct {
		mode        string
		read, write int
	}{
		{auth.ModeObserve, 200, 403},
		{auth.ModeWrite, 403, 200},
		{auth.ModeAppend, 200, 200},
		{auth.ModeFull, 200, 200},
	} {
		mode := test.mode
		token, key, err := s.GenerateAPIKey("one", "test", mode, &expiry)
		require.NoError(t, err)
		validated, err := s.ValidateAPIKey(token)
		require.NoError(t, err)
		require.Equal(t, key, validated)
		capToken, c, err := s.GenerateCapability("one", "test", mode, "workflow", &expiry)
		require.NoError(t, err)
		capRow, err := s.ValidateCapability(capToken)
		require.NoError(t, err)
		require.Equal(t, c, capRow)
		_, err = s.ValidateAPIKey("mk_" + capToken[4:])
		require.Error(t, err)
		_, err = s.ValidateCapability("cap_" + token[3:])
		require.Error(t, err)
		request := func(vault string, guard func(http.HandlerFunc) http.HandlerFunc) int {
			r := httptest.NewRequest(http.MethodGet, "/?vault="+vault, nil)
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			s.VaultAuthMiddleware(guard(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })).ServeHTTP(w, r)
			return w.Code
		}
		require.Equal(t, 401, request("two", auth.WriteOnlyGuard))
		require.Equal(t, test.read, request("one", auth.WriteOnlyGuard))
		require.Equal(t, test.write, request("one", auth.ReadOnlyGuard))
	}
	token, key, err := s.GenerateAPIKey("two", "permanent", auth.ModeFull, nil)
	require.NoError(t, err)
	capToken, c, err := s.GenerateCapability("two", "temporary", auth.ModeAppend, "workflow", &expiry)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	s, _ = openV2Auth(t, dir, clock)
	keys, err := s.ListAPIKeys("one")
	require.NoError(t, err)
	require.Len(t, keys, 4)
	caps, err := s.ListCapabilities("one")
	require.NoError(t, err)
	require.Len(t, caps, 4)
	require.ErrorIs(t, s.RevokeAPIKey("one", key.ID), auth.ErrKeyNotFound)
	require.ErrorIs(t, s.RevokeCapability("one", c.ID), auth.ErrCapabilityNotFound)
	require.NoError(t, s.APIKeyStillValid(&key))
	ctx := context.WithValue(t.Context(), auth.ContextAPIKey, &key)
	require.NoError(t, s.StreamStillAuthorized(ctx, "two"))
	_, err = s.ValidateAPIKey(token)
	require.NoError(t, err)
	_, err = s.ValidateCapability(capToken)
	require.NoError(t, err)
	var revoked []string
	s.RegisterRevocationHook("listener", func(id, reason string) { revoked = append(revoked, id) })
	require.NoError(t, s.RevokeAPIKey("two", key.ID))
	require.NoError(t, s.RevokeCapability("two", c.ID))
	require.Equal(t, []string{auth.TokenPrincipal(token), auth.TokenPrincipal(capToken)}, revoked)
	require.ErrorIs(t, s.StreamStillAuthorized(ctx, "two"), auth.ErrKeyNoLongerValid)
	_, err = s.ValidateAPIKey(token)
	require.Error(t, err)
	_, err = s.ValidateCapability(capToken)
	require.Error(t, err)
	found, err := s.HasVaultCredentials("two")
	require.NoError(t, err)
	require.False(t, found)
	clock.Advance(2 * time.Hour)
	for i := range keys {
		require.ErrorIs(t, s.APIKeyStillValid(&keys[i]), auth.ErrKeyNoLongerValid)
	}
}

func TestV2VaultPolicyAndWriteGate(t *testing.T) {
	clock := policy.NewManualClock(time.Unix(1800000000, 0).UnixNano())
	ctx := t.Context()
	runtime, err := rt.Open(ctx, rt.Config{
		Storage:     storage.Options{Clock: clock, FS: vfs.NewMem(), Path: "primary", GroupCommitDelay: -1},
		GraphBudget: hnsw.NewMemoryBudget(64 << 20),
	})
	require.NoError(t, err)
	defer runtime.Close(ctx)
	s := auth.NewV2Store(runtime, clock)
	require.ErrorIs(t, s.StreamStillAuthorized(ctx, "initial"), auth.ErrVaultNoLongerPublic)
	behavior, recall := "custom", "deep"
	cfg := auth.VaultConfig{Name: "initial", Public: true, Plasticity: &auth.PlasticityConfig{Preset: "working", BehaviorMode: &behavior, RecallMode: &recall, ExcludeTags: []string{"draft"}}}
	require.NoError(t, s.SetVaultConfig(cfg))
	require.NoError(t, s.StreamStillAuthorized(ctx, "initial"))
	name := "initial"
	episodes := episodic.NewV2EpisodicStore(runtime, clock, func(ws [8]byte) (string, bool) { return name, ws == [8]byte{1} })
	episode, err := episodes.CreateEpisode(ctx, [8]byte{1}, "retained")
	require.NoError(t, err)
	token, key, err := s.GenerateAPIKey("initial", "key", auth.ModeObserve, nil)
	require.NoError(t, err)
	expiry := time.Unix(1800003600, 0).UTC()
	capToken, _, err := s.GenerateCapability("initial", "cap", auth.ModeWrite, "workflow", &expiry)
	require.NoError(t, err)
	require.NoError(t, s.RenameVaultConfig("initial", "renamed"))
	require.ErrorIs(t, s.StreamStillAuthorized(ctx, "initial"), auth.ErrVaultNoLongerPublic)
	require.ErrorIs(t, s.APIKeyStillValid(&key), auth.ErrKeyNoLongerValid)
	name = "renamed"
	retained, err := episodes.GetEpisode(ctx, [8]byte{1}, episode.ID)
	require.NoError(t, err)
	require.Equal(t, episode, retained)
	cfg.Name = "renamed"
	configs, err := s.ListVaultConfigs()
	require.NoError(t, err)
	require.Equal(t, []auth.VaultConfig{cfg}, configs)
	current, err := s.ValidateAPIKey(token)
	require.NoError(t, err)
	require.Equal(t, "renamed", current.Vault)
	capRow, err := s.ValidateCapability(capToken)
	require.NoError(t, err)
	require.Equal(t, "renamed", capRow.Vault)
	blocked := errors.New("follower")
	s.SetWriteGate(func() error { return blocked })
	require.ErrorIs(t, s.DeleteVaultConfig("renamed"), blocked)
	require.ErrorIs(t, s.RevokeAPIKey("renamed", key.ID), blocked)
	require.ErrorIs(t, s.RevokeCapability("renamed", capRow.ID), blocked)
	s.SetWriteGate(nil)
	require.NoError(t, s.ConfigureVault("renamed", func(c *auth.VaultConfig) { c.Public = false }))
	require.ErrorIs(t, s.StreamStillAuthorized(ctx, "renamed"), auth.ErrVaultNoLongerPublic)
	require.NoError(t, s.DeleteVaultConfig("renamed"))
	require.NoError(t, s.DeleteVaultConfig("renamed"))
	require.NoError(t, s.APIKeyStillValid(&current))
	clock.Advance(2 * time.Hour)
	_, err = s.ValidateCapability(capToken)
	require.Error(t, err)
}

func TestV2ImportedCredentials(t *testing.T) {
	dir := t.TempDir()
	stamp := time.Unix(1800000000, 0).UTC()
	clock := policy.NewManualClock(stamp.UnixNano())
	legacy, err := pebble.Open(filepath.Join(dir, "pebble"), &pebble.Options{})
	require.NoError(t, err)
	require.NoError(t, legacy.Set([]byte("\xffmig_ver"), binary.BigEndian.AppendUint64(nil, 7), nil))
	require.NoError(t, legacy.Set([]byte("\x2f\x02schema_version"), binary.BigEndian.AppendUint64(nil, 2), nil))
	old := auth.NewV2Store(v2test.New(t), clock)
	old.SetClock(func() time.Time { return stamp })
	expiry := stamp.Add(time.Hour)
	token, key, err := old.GenerateAPIKey("example", "import", auth.ModeAppend, &expiry)
	require.NoError(t, err)
	capToken, c, err := old.GenerateCapability("example", "import", auth.ModeWrite, "workflow", &expiry)
	require.NoError(t, err)
	for kind, record := range map[byte]struct {
		hash  []byte
		value any
	}{
		legacyPrefix.APIKey: {key.StorageHash, key}, legacyPrefix.Capability: {c.StorageHash, c},
	} {
		data, err := json.Marshal(record.value)
		require.NoError(t, err)
		require.NoError(t, legacy.Set(append([]byte{kind}, record.hash...), data, nil))
	}
	require.NoError(t, legacy.Close())
	session, err := upgrade.EnsureV2(dir, upgrade.Options{Target: upgrade.NewTarget(), AppliedAt: stamp})
	require.NoError(t, err)
	require.NoError(t, session.Close())
	s, _ := openV2Auth(t, dir, clock)
	got, err := s.ValidateAPIKey(token)
	require.NoError(t, err)
	require.Equal(t, key, got)
	gotCap, err := s.ValidateCapability(capToken)
	require.NoError(t, err)
	require.Equal(t, c, gotCap)
	require.NoError(t, s.RevokeAPIKey("example", key.ID))
	require.NoError(t, s.RevokeCapability("example", c.ID))
	_, err = s.ValidateAPIKey(token)
	require.Error(t, err)
	_, err = s.ValidateCapability(capToken)
	require.Error(t, err)
}

func TestV2FollowerRevalidatesStreamsAfterReplication(t *testing.T) {
	clock := policy.NewManualClock(time.Unix(1700000000, 0).UnixNano())
	history := [16]byte{1}
	open := func(role storage.RoleKind) (*auth.Store, *storage.Store) {
		t.Helper()
		db, err := storage.Open(storage.Options{
			Path: t.TempDir(), Clock: clock, GroupCommitDelay: -1, HistoryID: history, DatasetID: [16]byte{2},
			InitialRole: storage.RoleFence{Role: role, LeaderID: "leader", Term: 1, LeaseValidUntilNs: int64(time.Hour)},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return auth.NewV2Store(db, clock), db
	}
	writer, leader := open(storage.RoleLeader)
	reader, follower := open(storage.RoleFollower)
	peer, err := policy.IssuePeerGrant("leader", 1, history, int64(time.Hour))
	require.NoError(t, err)
	replicate := func() {
		t.Helper()
		start, err := follower.ReplicationMeta()
		require.NoError(t, err)
		end, err := leader.ReplicationMeta()
		require.NoError(t, err)
		for seq := start.HeadSeq + 1; seq <= end.HeadSeq; seq++ {
			entry, ok, err := leader.ReplicationEntry(seq)
			require.NoError(t, err)
			require.True(t, ok)
			_, err = follower.Apply(t.Context(), peer, entry)
			require.NoError(t, err)
		}
	}
	require.NoError(t, writer.SetVaultConfig(auth.VaultConfig{Name: "sample", Public: true}))
	token, key, err := writer.GenerateAPIKey("sample", "reader", auth.ModeObserve, nil)
	require.NoError(t, err)
	replicate()
	got, err := reader.ValidateAPIKey(token)
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), auth.ContextAPIKey, &got)
	require.NoError(t, reader.StreamStillAuthorized(ctx, "sample"))
	require.NoError(t, reader.StreamStillAuthorized(t.Context(), "sample"))
	require.ErrorIs(t, reader.RevokeAPIKey("sample", key.ID), storage.ErrNotLeader)
	require.NoError(t, writer.RevokeAPIKey("sample", key.ID))
	require.NoError(t, writer.DeleteVaultConfig("sample"))
	replicate()
	require.ErrorIs(t, reader.StreamStillAuthorized(ctx, "sample"), auth.ErrKeyNoLongerValid)
	require.ErrorIs(t, reader.StreamStillAuthorized(t.Context(), "sample"), auth.ErrVaultNoLongerPublic)
}

func TestV2WorkflowLifecycle(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	expiry := now.Add(time.Hour)
	clock := policy.NewManualClock(now.UnixNano())
	s, db := openV2Auth(t, t.TempDir(), clock)
	const name = "wf-ephemeral"
	token, cap, err := s.CreateWorkflowVault(name, "task", now, expiry)
	require.NoError(t, err)
	_, _, exists := db.LookupVault(name)
	require.True(t, exists)
	record, err := s.GetVaultRecord(name)
	require.NoError(t, err)
	require.Equal(t, expiry, *record.WorkflowExpiresAt)
	require.Equal(t, "working", record.Plasticity.Preset)
	require.True(t, *record.Plasticity.MultiUser)
	got, err := s.ValidateCapability(token)
	require.NoError(t, err)
	require.Equal(t, cap.ID, got.ID)
	_, _, err = s.CreateWorkflowVault(name, "other", now, expiry)
	require.ErrorIs(t, err, auth.ErrWorkflowVaultExists)
	ok, err := s.ReclaimWorkflowVault(name, expiry, nil)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = s.ReclaimWorkflowVault(name, expiry.Add(time.Second), nil)
	require.NoError(t, err)
	require.True(t, ok)
	_, _, exists = db.LookupVault(name)
	require.False(t, exists)
	_, err = s.ValidateCapability(token)
	require.Error(t, err)
	_, cap, err = s.CreateWorkflowVault(name, "replacement", now, expiry)
	require.NoError(t, err)
	var principals []string
	s.RegisterRevocationHook(t, func(key, reason string) { principals = append(principals, key) })
	removed, err := s.DeleteUnregisteredVault(name)
	require.True(t, removed)
	require.NoError(t, err)
	require.Equal(t, []string{auth.CapabilityPrincipal(cap.StorageHash)}, principals)
	inUse, err := s.VaultNameInUse(name)
	require.NoError(t, err)
	require.False(t, inUse)
}

func TestV2WorkflowReclaimGuards(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	expiry := now.Add(time.Hour)
	clock := policy.NewManualClock(now.UnixNano())
	s, db := openV2Auth(t, t.TempDir(), clock)
	bridge := v2bridge.New(db, clock)
	for _, name := range []string{"wf-keyed", "wf-nonempty"} {
		token, _, err := s.CreateWorkflowVault(name, "task", now, expiry)
		require.NoError(t, err)
		if name == "wf-keyed" {
			_, _, err = s.GenerateAPIKey(name, "key", auth.ModeFull, nil)
		} else {
			_, err = bridge.WriteEngram(t.Context(), bridge.VaultPrefix(name), &legacy.Engram{Concept: "orchard", Content: "pear"})
		}
		require.NoError(t, err)
		reclaimed, err := s.ReclaimWorkflowVault(name, expiry.Add(time.Minute), func() (func(), error) {
			t.Error("started clearing a retained workflow")
			return func() {}, nil
		})
		require.NoError(t, err)
		require.False(t, reclaimed)
		_, err = s.ValidateCapability(token)
		require.NoError(t, err)
	}
}

func TestV2ConcurrentWorkflowCreation(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	clock := policy.NewManualClock(now.UnixNano())
	s, db := openV2Auth(t, t.TempDir(), clock)
	peer := auth.NewV2Store(db, clock)
	results := make(chan error, 2)
	for _, store := range []*auth.Store{s, peer} {
		go func() {
			_, _, err := store.CreateWorkflowVault("wf-concurrent", "task", now, now.Add(time.Hour))
			results <- err
		}()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, auth.ErrWorkflowVaultExists)
}

func TestV2UnboundKeyAfterRename(t *testing.T) {
	clock := policy.NewManualClock(1700000000000000000)
	s, db := openV2Auth(t, t.TempDir(), clock)
	vaults := v2bridge.New(db, clock)
	require.NoError(t, vaults.CreateVault(t.Context(), "original"))
	token, key, err := s.GenerateAPIKey("original", "reader", auth.ModeFull, nil)
	require.NoError(t, err)
	require.NoError(t, s.APIKeyStillValid(&key))
	_, err = vaults.RetireVault(t.Context(), "original", "renamed")
	require.NoError(t, err)
	_, err = s.ValidateAPIKey(token)
	require.Error(t, err)
	require.ErrorIs(t, s.APIKeyStillValid(&key), auth.ErrKeyNoLongerValid)
}
