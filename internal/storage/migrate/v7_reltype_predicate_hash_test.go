package migrate

import (
	"encoding/binary"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func TestMigrationV7_ResumesAfterBadRecord(t *testing.T) {
	db := openTestDB(t)
	require.Equal(t, 7, MaxRegisteredVersion())
	require.NoError(t, writeMigrationVersion(db, 6))
	runner := NewRunner(db)
	RegisterMigrations(runner)

	rec := storage.RelationshipRecord{FromEntity: "service", ToEntity: "platform", RelType: "Deployed_on", Source: "inline", Weight: 0.7, UpdatedAt: 17}
	value, err := msgpack.Marshal(rec)
	require.NoError(t, err)
	from, to := keys.EntityNameHash(rec.FromEntity), keys.EntityNameHash(rec.ToEntity)
	const rows = 1001
	var id [16]byte
	for n := range rows {
		binary.BigEndian.PutUint64(id[:], uint64(n))
		key := makeRelKey(wsAlpha, id, from, to)
		key[33] = 0xff
		require.NoError(t, db.Set(key, value, nil))
	}
	badKey := makeRelKey(wsAlpha, id, from, to)
	badKey[33] = 0xff
	require.NoError(t, db.Set(badKey, []byte{0xc1}, nil))
	_, err = runner.Run()
	require.Error(t, err)
	version, err := readMigrationVersion(db)
	require.NoError(t, err)
	require.Equal(t, 6, version)
	require.NoError(t, db.Set(badKey, value, nil))
	applied, err := runner.Run()
	require.NoError(t, err)
	require.Equal(t, 1, applied)

	for n := range rows {
		binary.BigEndian.PutUint64(id[:], uint64(n))
		key := keys.RelationshipKey(wsAlpha, id, from, keys.PredicateHash(rec.RelType), to)
		got, closer, err := db.Get(key)
		require.NoError(t, err)
		require.Equal(t, value, got)
		closer.Close()
		old := makeRelKey(wsAlpha, id, from, to)
		old[33] = 0xff
		_, _, err = db.Get(old)
		require.ErrorIs(t, err, pebble.ErrNotFound)
	}

	oldRunner := NewRunner(db)
	oldRunner.Register(Migration{Version: 6})
	_, err = oldRunner.Run()
	require.Error(t, err)
}

func TestMigrationV7_RecoveryKeepsNewestAndRestoresIndexes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		legacyTime int64
		wantSource string
	}{
		{"legacy newer", 11, "legacy"},
		{"current newer", 9, "current"},
		{"equal timestamps", 10, "current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestDB(t)
			require.NoError(t, writeMigrationVersion(db, 7))
			rec := storage.RelationshipRecord{FromEntity: "service", ToEntity: "platform", RelType: "manages", Source: "legacy", UpdatedAt: tc.legacyTime}
			from, to := keys.EntityNameHash(rec.FromEntity), keys.EntityNameHash(rec.ToEntity)
			id := [16]byte{7}
			legacy := makeRelKey(wsBeta, id, from, to)
			current := keys.RelationshipKey(wsBeta, id, from, keys.PredicateHash(rec.RelType), to)
			value, err := msgpack.Marshal(rec)
			require.NoError(t, err)
			require.NoError(t, db.Set(legacy, value, nil))
			rec.UpdatedAt, rec.Source = 10, "current"
			value, err = msgpack.Marshal(rec)
			require.NoError(t, err)
			require.NoError(t, db.Set(current, value, nil))
			runner := NewRunner(db)
			RegisterMigrations(runner)
			for range 2 {
				require.NoError(t, db.Delete(keys.RelEntityIndexKey(wsBeta, to, id), nil))
				require.NoError(t, ForceRerunMigrations(db))
				_, err := runner.Run()
				require.NoError(t, err)
				require.True(t, hasRelEntityIndexKey(t, db, wsBeta, from, id))
				require.True(t, hasRelEntityIndexKey(t, db, wsBeta, to, id))
				_, _, err = db.Get(legacy)
				require.ErrorIs(t, err, pebble.ErrNotFound)
				got, closer, err := db.Get(current)
				require.NoError(t, err)
				var result storage.RelationshipRecord
				require.NoError(t, msgpack.Unmarshal(got, &result))
				closer.Close()
				require.Equal(t, tc.wantSource, result.Source)
			}
		})
	}
}

func TestMigrationV7_PreservesBothRowsOnInvalidDestination(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, writeMigrationVersion(db, 6))
	rec := storage.RelationshipRecord{FromEntity: "service", ToEntity: "host", RelType: "manages"}
	from, to := keys.EntityNameHash(rec.FromEntity), keys.EntityNameHash(rec.ToEntity)
	old := makeRelKey(wsAlpha, eid(1), from, to)
	dst := keys.RelationshipKey(wsAlpha, eid(1), from, keys.PredicateHash(rec.RelType), to)
	value, err := msgpack.Marshal(rec)
	require.NoError(t, err)
	require.NoError(t, db.Set(old, value, nil))
	require.NoError(t, db.Set(dst, []byte{0xc1}, nil))
	runner := NewRunner(db)
	RegisterMigrations(runner)
	_, err = runner.Run()
	require.Error(t, err)
	version, err := readMigrationVersion(db)
	require.NoError(t, err)
	require.Equal(t, 6, version)
	for key, want := range map[string][]byte{string(old): value, string(dst): {0xc1}} {
		got, closer, err := db.Get([]byte(key))
		require.NoError(t, err)
		require.Equal(t, want, got)
		closer.Close()
	}
}

func TestMigrationV7_PredicateAddedToLegacyVocabulary(t *testing.T) {
	db := openTestDB(t)
	rec := storage.RelationshipRecord{FromEntity: "service", ToEntity: "host", RelType: "caches_with", UpdatedAt: 11}
	from, to := keys.EntityNameHash(rec.FromEntity), keys.EntityNameHash(rec.ToEntity)
	old := makeRelKey(wsAlpha, eid(1), from, to)
	old[33] = 0x0b
	newest, err := msgpack.Marshal(rec)
	require.NoError(t, err)
	require.NoError(t, db.Set(old, newest, nil))
	old[33] = 0xff
	rec.UpdatedAt = 9
	previous, err := msgpack.Marshal(rec)
	require.NoError(t, err)
	require.NoError(t, db.Set(old, previous, nil))
	require.NoError(t, RekeyRelationshipPredicateHash(db))
	dst := keys.RelationshipKey(wsAlpha, eid(1), from, keys.PredicateHash(rec.RelType), to)
	got, closer, err := db.Get(dst)
	require.NoError(t, err)
	defer closer.Close()
	require.Equal(t, newest, got)
}

func TestMigrationV7_RejectsUnknownOrCorruptRows(t *testing.T) {
	for _, size := range []int{43, keys.RelationshipKeyLen} {
		db := openTestDB(t)
		require.NoError(t, writeMigrationVersion(db, 6))
		bad := make([]byte, size)
		bad[0] = 0x21
		require.NoError(t, db.Set(bad, []byte{0xc1}, nil))
		runner := NewRunner(db)
		RegisterMigrations(runner)
		_, err := runner.Run()
		require.Error(t, err, "size %d", size)
		version, err := readMigrationVersion(db)
		require.NoError(t, err)
		require.Equal(t, 6, version)
	}
}
