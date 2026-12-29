package upgrade

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
)

type Doctor struct {
	Dir    string
	Target Target
}

type Inspection struct {
	V1                                          *Version
	V2                                          *Root
	V1Head, MigrationHead                       uint64
	LegacyBytes, V2Bytes, Reclaimable           uint64
	MetadataChanged, Diverged, LosslessRollback bool
}

func (d Doctor) Inspect() (Inspection, error) {
	var result Inspection
	g, err := exclusive(d.Dir)
	if err != nil {
		return result, err
	}
	defer g.close()
	old, err := directory(filepath.Join(d.Dir, legacy))
	if err != nil {
		return result, err
	}
	if old {
		if err = g.hold(legacy); err != nil {
			return result, err
		}
		err = g.source.read(func(db *pebble.DB) error {
			version, head, err := sourceVersion(db)
			result.V1Head = head
			result.V1 = &version
			return err
		})
		if err != nil {
			return result, err
		}
		_, result.LegacyBytes, err = inventory(d.Dir, legacy, "wal")
		if err != nil {
			return result, err
		}
	}
	present, err := directory(filepath.Join(d.Dir, live))
	if err != nil || !present {
		return result, err
	}
	if err = g.hold(live); err != nil {
		return result, err
	}
	s, err := g.validate(d.Target)
	if err != nil {
		return result, err
	}
	result.V2 = &s.Root
	result.MigrationHead = s.Ledger[len(s.Ledger)-1].ID
	_, result.V2Bytes, err = inventory(d.Dir, live)
	if err != nil {
		return result, err
	}
	if old {
		result.MetadataChanged, err = g.drift(s, false)
		if errors.Is(err, ErrDrift) {
			result.Diverged = true
			return result, nil
		}
		if err != nil {
			return result, err
		}
		result.Reclaimable = result.LegacyBytes
		result.LosslessRollback = s.ActiveSeq == s.Import.Cutover
	}
	return result, nil
}

func (d Doctor) Compact() error {
	g, err := exclusive(d.Dir)
	if err != nil {
		return err
	}
	defer g.close()
	if err = g.resume(); err != nil {
		return err
	}
	if err = g.hold(live); err != nil {
		return err
	}
	if old, err := directory(filepath.Join(d.Dir, legacy)); err != nil {
		return err
	} else if old {
		if err = g.hold(legacy); err != nil {
			return err
		}
	}
	if _, err = g.validate(d.Target); err != nil {
		return err
	}
	db, err := g.target.open(false)
	if err != nil {
		return err
	}
	return errors.Join(db.Compact([]byte{0x46}, []byte{0x54}, true), db.Close())
}

func (d Doctor) RemoveLegacyDB(confirmed bool) error {
	if !confirmed {
		return errors.New("confirm legacy database removal explicitly")
	}
	g, err := exclusive(d.Dir)
	if err != nil {
		return err
	}
	defer g.close()
	if err = g.resume(); err != nil {
		return err
	}
	if err = g.hold(live); err != nil {
		return err
	}
	if err = g.hold(legacy); err != nil {
		return err
	}
	s, err := g.validate(d.Target)
	if err != nil {
		return err
	}
	var saved cutover
	if err = readJSON(filepath.Join(d.Dir, receipt), &saved); err != nil {
		return err
	}
	if s.Import == nil || saved != s.receipt() {
		return errors.New("unmatched import provenance")
	}
	if err = g.target.read(func(db *pebble.DB) error {
		return d.Target.CheckIndexes(d.Dir, db)
	}); err != nil {
		return err
	}
	if _, err = g.drift(s, true); err != nil {
		return err
	}
	for _, file := range s.Import.Files {
		if file.Name != legacy && file.Name != "wal" {
			continue
		}
		path := filepath.Join(d.Dir, file.Name)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		current, err := identity(path, info)
		if err != nil {
			return err
		}
		if file.Device != current.Device || file.Inode != current.Inode {
			return errors.New("legacy directory replaced since import")
		}
	}
	wal := filepath.Join(d.Dir, "wal")
	hasWAL, err := directory(wal)
	if err != nil {
		return err
	}
	quarantine, err := os.MkdirTemp(d.Dir, ".legacy-quarantine-*")
	if err != nil {
		return err
	}
	defer os.Remove(quarantine)
	original := g.source.path
	if err = g.source.move(filepath.Join(quarantine, legacy)); err != nil {
		return err
	}
	if hasWAL {
		if err = publish(wal, filepath.Join(quarantine, "wal")); err != nil {
			return errors.Join(err, g.source.move(original))
		}
	}
	if err = syncPath(quarantine); err != nil {
		return err
	}
	if err = syncPath(d.Dir); err != nil {
		return err
	}
	if err = g.source.close(); err != nil {
		return err
	}
	if err = os.RemoveAll(quarantine); err != nil {
		return err
	}
	return syncPath(d.Dir)
}
