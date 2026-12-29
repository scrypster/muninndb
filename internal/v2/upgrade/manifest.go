package upgrade

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
)

type Version struct{ Schema, Migration uint64 }

type Provenance struct {
	Version
	Digest, WALDigest [32]byte
	Cutover           uint64
	Files             []FileMeta
}

type Root struct {
	Format, MinReader uint32
	ActiveSeq         uint64
	HistoryID         [16]byte
}

type Migration struct {
	ID   uint64
	Name string
}

type step struct {
	Migration
	up func(pebble.Reader, *pebble.Batch) error
}

var manifest = []step{
	{Migration{1, "initial"}, func(pebble.Reader, *pebble.Batch) error { return nil }},
}

func ManifestDigest() [32]byte {
	h := sha256.New()
	for _, m := range manifest {
		h.Write(binary.BigEndian.AppendUint64(nil, m.ID))
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(m.Name))))
		h.Write([]byte(m.Name))
	}
	return [32]byte(h.Sum(nil))
}

func BuildMigrationHead() uint64 { return manifest[len(manifest)-1].ID }

var ErrNewerDatabaseMigrations = errors.New("database has newer migrations: upgrade the binary")

func Preflight(root Root, ledger []Migration) error {
	if root.Format != 2 || root.MinReader == 0 || root.MinReader > 2 {
		return fmt.Errorf("unsupported database format %d, minimum reader %d", root.Format, root.MinReader)
	}
	if len(ledger) == 0 {
		return errors.New("missing migration ledger")
	}
	for i, row := range ledger {
		if row.ID > BuildMigrationHead() {
			return fmt.Errorf("%w: ID %d", ErrNewerDatabaseMigrations, row.ID)
		}
		if row.ID != uint64(i+1) || i >= len(manifest) || row != manifest[i].Migration {
			return fmt.Errorf("divergent migration ledger at position %d: %d %q", i+1, row.ID, row.Name)
		}
	}
	return nil
}

type V2TargetWriter interface {
	Begin(pebble.Reader, *pebble.DB) error
	BuildIndexes(*pebble.DB) error
	Put(*pebble.Batch, Record) error
	Finish(*pebble.Batch, *Provenance) error
}

type Target interface {
	V2TargetWriter
	EncodeMigration(Migration, time.Time) ([]byte, error)
	DecodeMigration([]byte) (Migration, error)
	DecodeRoot([]byte) (Root, error)
	DecodeProvenance([]byte) (Provenance, error)
	ScanSource(func(func(Record) error) error, func(Tuple) error) error
	ScanCanonical(pebble.Reader, func(Tuple) error) error
	CheckIndexes(string, pebble.Reader) error
}

type state struct {
	Root
	Ledger []Migration
	Import *Provenance
}

func get(db pebble.Reader, k []byte) ([]byte, error) {
	value, c, err := db.Get(k)
	if err != nil {
		return nil, err
	}
	return append([]byte{}, value...), c.Close()
}

func scan(db pebble.Reader, lower, upper []byte, visit func([]byte, []byte) error) (err error) {
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for ok := it.First(); ok; ok = it.Next() {
		value, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		if err = visit(it.Key(), value); err != nil {
			return err
		}
	}
	return it.Error()
}

func readState(db pebble.Reader, t Target) (state, error) {
	var s state
	b, err := get(db, []byte{0x46})
	if err != nil {
		return s, fmt.Errorf("read v2 root: %w", err)
	}
	s.Root, err = t.DecodeRoot(b)
	if err != nil {
		return s, err
	}
	err = scan(db, []byte{0x47, 1}, []byte{0x47, 2}, func(k, v []byte) error {
		if len(k) != 10 {
			return errors.New("invalid migration ledger key")
		}
		id := binary.BigEndian.Uint64(k[2:])
		if id > BuildMigrationHead() {
			return fmt.Errorf("%w: ID %d", ErrNewerDatabaseMigrations, id)
		}
		row, err := t.DecodeMigration(v)
		if err != nil {
			return err
		}
		if id != row.ID {
			return errors.New("invalid migration ledger key")
		}
		s.Ledger = append(s.Ledger, row)
		return nil
	})
	if err != nil {
		return s, err
	}
	if err = Preflight(s.Root, s.Ledger); err != nil {
		return s, err
	}
	if _, err = get(db, []byte{0x49, 3}); err != nil {
		return s, fmt.Errorf("missing replication state: %w", err)
	}
	b, err = get(db, []byte{0x47, 2})
	if errors.Is(err, pebble.ErrNotFound) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	p, err := t.DecodeProvenance(b)
	if err != nil {
		return s, err
	}
	if p.Schema > 2 || p.Migration > 7 || p.Digest == [32]byte{} || len(p.Files) == 0 || p.Files[0].Name != legacy || p.Files[0].Size != -1 {
		return s, errors.New("invalid v1 import provenance")
	}
	s.Import = &p
	return s, nil
}

func recordStep(b *pebble.Batch, t Target, m Migration, at time.Time) error {
	raw, err := t.EncodeMigration(m, at)
	if err != nil {
		return err
	}
	return b.Set(binary.BigEndian.AppendUint64([]byte{0x47, 1}, m.ID), raw, nil)
}

func migrateForward(db *pebble.DB, t Target, applied int, at time.Time) error {
	for _, m := range manifest[applied:] {
		b := db.NewBatch()
		err := m.up(db, b)
		if err == nil {
			err = recordStep(b, t, m.Migration, at)
		}
		if err == nil {
			err = b.Commit(pebble.Sync)
		}
		if err = errors.Join(err, b.Close()); err != nil {
			return err
		}
	}
	return nil
}
