package upgrade

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
)

const (
	legacy  = "pebble"
	live    = "pebble-v2"
	outer   = ".muninn-data.lock"
	receipt = ".v2-cutover.json"
)

type lockFS struct{ vfs.FS }

func (lockFS) Lock(name string) (io.Closer, error) { return acquire(name, false) }

var acquiring sync.Mutex

func acquire(path string, create bool) (*os.File, error) {
	acquiring.Lock()
	defer acquiring.Unlock()
	info, err := os.Lstat(path)
	if err != nil && !(create && errors.Is(err, os.ErrNotExist)) {
		return nil, err
	}
	if info != nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("unsafe lock %s", path)
	}
	file, err := lockFile(path, info)
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	current, err := os.Lstat(path)
	opened, statErr := file.Stat()
	if err != nil || statErr != nil || !current.Mode().IsRegular() || !os.SameFile(current, opened) || (info != nil && !os.SameFile(info, opened)) {
		file.Close()
		return nil, fmt.Errorf("lock replaced: %s", path)
	}
	return file, nil
}

func directory(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("expected real directory: %s", path)
	}
	return true, nil
}

type frozen struct {
	path string
	lock *pebble.Lock
}

func freeze(path string) (*frozen, error) {
	exists, err := directory(path)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, os.ErrNotExist
	}
	lock, err := pebble.LockDirectory(path, lockFS{vfs.Default})
	if err != nil {
		return nil, err
	}
	return &frozen{path, lock}, nil
}

func (f *frozen) close() error {
	if f.lock == nil {
		return nil
	}
	err := f.lock.Close()
	f.lock = nil
	return err
}

func (f *frozen) rename(to string) error {
	if err := publish(f.path, to); err != nil {
		return err
	}
	f.path = to
	return nil
}

func (f *frozen) moveUnlocked(to string) error {
	dir, err := os.Open(f.path)
	if err != nil {
		return err
	}
	before, err := dir.Stat()
	if err = errors.Join(err, dir.Close()); err != nil {
		return err
	}
	if err = f.close(); err != nil {
		return err
	}
	moveErr := f.rename(to)
	current, err := freeze(f.path)
	if err != nil {
		return errors.Join(moveErr, err)
	}
	f.lock = current.lock
	after, err := os.Lstat(f.path)
	if err != nil {
		return errors.Join(moveErr, err)
	}
	if !os.SameFile(before, after) {
		return errors.Join(moveErr, errors.New("database directory replaced during quarantine"))
	}
	return moveErr
}

func (f *frozen) open(readOnly bool) (*pebble.DB, error) {
	return pebble.Open(f.path, &pebble.Options{ReadOnly: readOnly, ErrorIfNotExists: true, Lock: f.lock})
}

func (f *frozen) read(fn func(*pebble.DB) error) error {
	db, err := f.open(true)
	if err != nil {
		return err
	}
	return errors.Join(fn(db), db.Close())
}

type guard struct {
	dir            string
	outer          *os.File
	source, target *frozen
}

func exclusive(dir string) (*guard, error) {
	ok, err := directory(dir)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, os.ErrNotExist
	}
	file, err := acquire(filepath.Join(dir, outer), true)
	if err != nil {
		return nil, err
	}
	return &guard{dir: dir, outer: file}, nil
}

func (g *guard) close() error {
	var err error
	if g.target != nil {
		err = g.target.close()
	}
	if g.source != nil {
		err = errors.Join(err, g.source.close())
	}
	return errors.Join(err, g.outer.Close())
}

func (g *guard) hold(name string) error {
	f, err := freeze(filepath.Join(g.dir, name))
	if err != nil {
		return err
	}
	if name == legacy {
		g.source = f
	} else {
		g.target = f
	}
	return nil
}
