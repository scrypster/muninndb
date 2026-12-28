package replication

import (
	"encoding/binary"
	"fmt"

	"github.com/cockroachdb/pebble"
)

// CurrentSchemaVersion is the schema version written by this binary.
// Increment whenever a backward-incompatible change is made to Pebble key
// encoding, replication log format, snapshot format, or cognitive state.
const CurrentSchemaVersion uint64 = 2

// CheckAndSetSchemaVersion reads the stored schema version from Pebble.
//   - Fresh DB (no key): writes CurrentSchemaVersion, returns nil.
//   - stored == current: returns nil (no-op).
//   - stored > current: returns error (downgrade blocked).
//   - stored < current: updates stored version.
func CheckAndSetSchemaVersion(db *pebble.DB) error {
	stored, err := CheckSchemaVersion(db)
	if err != nil {
		return err
	}
	if stored < CurrentSchemaVersion {
		return writeSchemaVersion(db, CurrentSchemaVersion)
	}
	return nil
}

func CheckSchemaVersion(db *pebble.DB) (uint64, error) {
	if _, err := snapshotState(db); err != nil {
		return 0, err
	}
	return compatibleSchemaVersion(db)
}

func compatibleSchemaVersion(db *pebble.DB) (uint64, error) {
	stored, err := readSchemaVersion(db)
	if err != nil {
		return 0, fmt.Errorf("schema version: read: %w", err)
	}
	if stored > CurrentSchemaVersion {
		return 0, fmt.Errorf(
			"schema version: database was written by a newer binary (stored=%d, current=%d); "+
				"refusing to start to prevent data corruption — upgrade the binary",
			stored, CurrentSchemaVersion,
		)
	}
	return stored, nil
}

func readSchemaVersion(db *pebble.DB) (uint64, error) {
	val, closer, err := db.Get(schemaVersionKey())
	if err == pebble.ErrNotFound {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(val) < 8 {
		return 0, fmt.Errorf("schema version: corrupt value (len=%d)", len(val))
	}
	return binary.BigEndian.Uint64(val), nil
}

func writeSchemaVersion(db *pebble.DB, v uint64) error {
	buf := make([]byte, 8)
	binary.BigEndian.PutUint64(buf, v)
	return db.Set(schemaVersionKey(), buf, pebble.Sync)
}
