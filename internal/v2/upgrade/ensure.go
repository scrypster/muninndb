package upgrade

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type Progress struct {
	Phase string `json:"phase"`
	Bytes uint64 `json:"bytes"`
	Rows  uint64 `json:"rows"`
	Pct   int    `json:"pct"`
}

type Options struct {
	Target    Target
	AppliedAt time.Time
	Progress  func(Progress)
	Available func(string) (uint64, error)
}

type Session struct {
	DB       *pebble.DB
	Coexists bool
	guard    *guard
}

func (s *Session) Close() error {
	if s.DB == nil {
		return s.guard.close()
	}
	return errors.Join(s.DB.Close(), s.guard.close())
}

func (s *Session) StorageOptions(clock policy.Clock) (storage.Options, error) {
	db := s.DB
	raw, err := get(db, prefix.NodeRootKey())
	if err != nil {
		return storage.Options{}, err
	}
	root, err := codec.DecodeNodeRoot(raw)
	if err != nil {
		return storage.Options{}, err
	}
	s.DB = nil
	if err := db.Close(); err != nil {
		return storage.Options{}, err
	}
	return storage.Options{DatasetID: root.ActiveDataset, HistoryID: root.HistoryID, FS: vfs.Default, Path: s.guard.target.path, Lock: s.guard.target.lock, Clock: clock}, nil
}

type cutover struct {
	HistoryID [16]byte
	Digest    [32]byte
}

func (s state) receipt() cutover {
	c := cutover{HistoryID: s.HistoryID}
	if s.Import != nil {
		c.Digest = s.Import.Digest
	}
	return c
}

var ErrDrift = errors.New("legacy source diverged: reconcile before opening v2")

func walDigest(dir string) ([32]byte, error) {
	path := filepath.Join(dir, "wal")
	ok, err := directory(path)
	if err != nil || !ok {
		return [32]byte{}, err
	}
	return treeDigest(path)
}

func (g *guard) drift(s state, force bool) (bool, error) {
	if g.source == nil {
		return false, nil
	}
	if s.Import == nil {
		return true, ErrDrift
	}
	files, _, err := inventory(g.dir, legacy, "wal")
	if err != nil {
		return false, err
	}
	changed := !slices.Equal(files, s.Import.Files)
	if !changed && !force {
		return false, nil
	}
	wal, err := walDigest(g.dir)
	if err != nil {
		return changed, err
	}
	if wal != s.Import.WALDigest {
		return true, ErrDrift
	}
	err = g.source.read(func(db *pebble.DB) error {
		digest, _, err := sourceDigest(db)
		if err != nil {
			return err
		}
		if digest != s.Import.Digest {
			return ErrDrift
		}
		return nil
	})
	return changed, err
}

func (g *guard) validate(t Target) (state, error) {
	var s state
	err := g.target.read(func(db *pebble.DB) error {
		var err error
		s, err = readState(db, t)
		return err
	})
	return s, err
}

func EnsureV2(dir string, opt Options) (*Session, error) {
	if opt.Target == nil {
		return nil, errors.New("missing v2 target")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	g, err := exclusive(dir)
	if err != nil {
		return nil, err
	}
	s, err := g.ensure(opt)
	if err != nil {
		return nil, errors.Join(err, g.close())
	}
	db, err := g.target.open(false)
	if err != nil {
		return nil, errors.Join(err, g.close())
	}
	if err = migrateForward(db, opt.Target, len(s.Ledger), opt.AppliedAt); err != nil {
		return nil, errors.Join(err, db.Close(), g.close())
	}
	return &Session{db, g.source != nil, g}, nil
}

func startupSidecar(entry os.DirEntry) bool {
	switch entry.Name() {
	case "models", "cluster-tls":
		return entry.IsDir()
	case outer, "auth_secret", "muninn.log", "muninn.pid", "muninn.logdest", "muninn.addrs",
		"muninn.yaml", "muninn.yml", "config.yaml", "config.yml",
		"node-identity", "cluster.yaml", "cluster.yml", "plugin_config.json", ".DS_Store":
		return entry.Type().IsRegular()
	}
	return false
}

func (g *guard) ensure(opt Options) (state, error) {
	var zero state
	if err := g.resume(); err != nil {
		return zero, err
	}
	if err := sweep(g.dir, imports); err != nil {
		return zero, err
	}
	exists, err := directory(filepath.Join(g.dir, live))
	if err != nil {
		return zero, err
	}
	var prior cutover
	path := filepath.Join(g.dir, receipt)
	err = readJSON(path, &prior)
	recorded := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return zero, err
	}
	if !exists && recorded {
		return zero, errors.New("v2 database missing after cutover: restore from backup")
	}
	old, err := directory(filepath.Join(g.dir, legacy))
	if err != nil {
		return zero, err
	}
	if old {
		if err = g.hold(legacy); err != nil {
			return zero, err
		}
	}
	if !exists {
		if !old {
			entries, err := os.ReadDir(g.dir)
			if err != nil {
				return zero, err
			}
			for _, e := range entries {
				if !startupSidecar(e) {
					return zero, fmt.Errorf("refusing fresh initialization with unexpected entry %q", e.Name())
				}
			}
		}
		if err = g.convert(opt); err != nil && !errors.Is(err, errCollision) {
			return zero, err
		}
	}
	if err = g.hold(live); err != nil {
		return zero, err
	}
	s, err := g.validate(opt.Target)
	if err != nil {
		return zero, err
	}
	if recorded && prior != s.receipt() {
		return zero, errors.New("cutover receipt does not match installed v2")
	}
	if _, err = g.drift(s, false); err != nil {
		return zero, err
	}
	if !recorded {
		if err = syncPath(g.dir); err != nil {
			return zero, err
		}
		if err = writeJSON(path, s.receipt(), false); err != nil {
			return zero, err
		}
	}
	return s, nil
}

var errCollision = errors.New("another v2 was published")

func (g *guard) convert(opt Options) error {
	if opt.Available == nil {
		opt.Available = freeBytes
	}
	_, size, err := inventory(g.dir, legacy)
	if err != nil {
		return err
	}
	check := func(done uint64) error {
		if size > math.MaxUint64/6 {
			return errors.New("source too large")
		}
		available, err := opt.Available(g.dir)
		if err != nil {
			return err
		}
		output := size - min(size, done)
		indexes, scratch, wal, compaction := size, size, max(size, uint64(4<<20)), size
		required := output + indexes + scratch + wal + compaction
		if available < required {
			return fmt.Errorf("conversion requires %d bytes, available %d", required, available)
		}
		return nil
	}
	if err = check(0); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(g.dir, fmt.Sprintf(".v2-import-%d-*", os.Getpid()))
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	progress := Progress{Phase: "import"}
	report := func(phase string, pct int) {
		progress.Phase = phase
		progress.Pct = pct
		if opt.Progress != nil {
			opt.Progress(progress)
		}
	}
	report("import", 0)
	var provenance *Provenance
	var d decoder
	if g.source != nil {
		db, err := g.source.open(true)
		if err != nil {
			return err
		}
		defer db.Close()
		d.source = db
		version, pos, err := sourceVersion(db)
		if err != nil {
			return err
		}
		d.version = version
		files, _, err := inventory(g.dir, legacy, "wal")
		if err != nil {
			return err
		}
		digest, logical, err := sourceDigest(db)
		if err != nil {
			return err
		}
		if logical > size {
			size = logical
			if err = check(0); err != nil {
				return err
			}
		}
		wal, err := walDigest(g.dir)
		if err != nil {
			return err
		}
		provenance = &Provenance{version, digest, wal, pos, files}
	}
	work := filepath.Join(stage, "work")
	d.scratch, err = pebble.Open(work, &pebble.Options{DisableWAL: true})
	if err != nil {
		return err
	}
	build := func() error {
		if d.source != nil {
			if err := d.indexOwners(); err != nil {
				return err
			}
		}
		db, err := pebble.Open(stage, &pebble.Options{ErrorIfExists: true})
		if err != nil {
			return err
		}
		writeErr := writeImport(db, d, opt, provenance, func(n uint64, flush bool) error {
			progress.Rows++
			progress.Bytes += n
			if !flush {
				return nil
			}
			report("import", int(min(float64(progress.Bytes)/float64(max(size, 1))*90, 90)))
			return check(progress.Bytes)
		})
		if err = errors.Join(writeErr, db.Close()); err != nil {
			return err
		}
		report("verify", 95)
		if err = check(progress.Bytes); err != nil {
			return err
		}
		f, err := freeze(stage)
		if err != nil {
			return err
		}
		err = f.read(func(db *pebble.DB) error {
			s, err := readState(db, opt.Target)
			if err != nil {
				return err
			}
			if uint64(len(s.Ledger)) != BuildMigrationHead() || !reflect.DeepEqual(s.Import, provenance) {
				return errors.New("incomplete migration or provenance mismatch")
			}
			if provenance != nil && s.ActiveSeq != provenance.Cutover {
				return errors.New("incorrect cutover position")
			}
			return verify(g.dir, d, db, opt.Target)
		})
		return errors.Join(err, f.lock.Close())
	}
	if err = errors.Join(build(), d.scratch.Close()); err != nil {
		return err
	}
	if err = os.RemoveAll(work); err != nil {
		return err
	}
	if err = syncTree(stage); err != nil {
		return err
	}
	report("publish", 99)
	if err = publish(stage, filepath.Join(g.dir, live)); err != nil {
		if errors.Is(err, os.ErrExist) {
			return errCollision
		}
		return err
	}
	if err = syncPath(g.dir); err != nil {
		return err
	}
	report("published", 100)
	return nil
}

func writeImport(db *pebble.DB, d decoder, opt Options, p *Provenance, progress func(uint64, bool) error) error {
	b := db.NewIndexedBatch()
	defer b.Close()
	if err := opt.Target.Begin(d.source, d.scratch); err != nil {
		return err
	}
	rows := 0
	if d.source != nil {
		err := d.read(func(r Record) error {
			if err := opt.Target.Put(b, r); err != nil {
				return err
			}
			rows++
			flush := rows >= 2048 || b.Len() >= 4<<20
			if err := progress(uint64(len(r.SourceKey)+len(r.SourceValue)), flush); err != nil {
				return err
			}
			if flush {
				if err := b.Commit(pebble.Sync); err != nil {
					return err
				}
				b.Reset()
				rows = 0
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if !b.Empty() {
		if err := b.Commit(pebble.Sync); err != nil {
			return err
		}
		b.Reset()
	}
	if err := opt.Target.BuildIndexes(db); err != nil {
		return err
	}
	if err := opt.Target.Finish(b, p); err != nil {
		return err
	}
	for _, step := range manifest {
		if err := recordStep(b, opt.Target, step.Migration, opt.AppliedAt); err != nil {
			return err
		}
	}
	return b.Commit(pebble.Sync)
}
