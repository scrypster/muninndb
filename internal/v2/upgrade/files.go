package upgrade

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
)

type FileMeta struct {
	Name          string
	Device, Inode uint64
	Size, Change  int64
}

func walk(root string, fn func(string, os.FileInfo) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsafe file %s", path)
		}
		return fn(path, info)
	})
}

func inventory(root string, names ...string) ([]FileMeta, uint64, error) {
	var files []FileMeta
	var size uint64
	for _, name := range names {
		path := filepath.Join(root, name)
		ok, err := directory(path)
		if err != nil {
			return nil, 0, err
		}
		if !ok {
			continue
		}
		err = walk(path, func(p string, info os.FileInfo) error {
			if p == filepath.Join(path, "LOCK") && name != "wal" {
				return nil
			}
			meta, err := identity(p, info)
			if err != nil {
				return err
			}
			meta.Name, err = filepath.Rel(root, p)
			if err != nil {
				return err
			}
			if info.IsDir() {
				meta.Size = -1
			} else {
				size += uint64(meta.Size)
			}
			files = append(files, meta)
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	return files, size, nil
}

func windowsDirectorySyncDenied(f *os.File, err error) bool {
	if !errors.Is(err, os.ErrPermission) {
		return false
	}
	info, statErr := f.Stat()
	return statErr == nil && info.IsDir()
}

func syncPath(path string) error {
	flags := os.O_RDONLY
	if runtime.GOOS == "windows" {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			flags = os.O_RDWR
		}
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if runtime.GOOS == "windows" && windowsDirectorySyncDenied(f, err) {
		err = nil
	}
	return errors.Join(err, f.Close())
}

func syncTree(root string) error {
	var dirs []string
	err := walk(root, func(path string, info os.FileInfo) error {
		if info.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		return syncPath(path)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err = syncPath(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

func writeJSON(path string, value any, replace bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if replace {
		err = os.Rename(f.Name(), path)
	} else {
		err = publish(f.Name(), path)
	}
	if err != nil {
		return err
	}
	return syncPath(dir)
}

func readJSON(path string, value any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unsafe metadata: %s", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, value)
}

func frame(h hash.Hash, b []byte) {
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(b))))
	h.Write(b)
}

func treeDigest(root string) ([32]byte, error) {
	h := sha256.New()
	err := walk(root, func(path string, info os.FileInfo) error {
		if filepath.Base(root) != "wal" && path == filepath.Join(root, "LOCK") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		frame(h, []byte(rel))
		if info.IsDir() {
			h.Write([]byte{0})
			return nil
		}
		h.Write([]byte{1})
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(info.Size())))
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(h, f)
		return errors.Join(err, f.Close())
	})
	return [32]byte(h.Sum(nil)), err
}

var imports = regexp.MustCompile(`^\.v2-import-([1-9][0-9]*)-[a-zA-Z0-9]{1,16}$`)
var backups = regexp.MustCompile(`^\.backup-([1-9][0-9]*)-[a-zA-Z0-9]{1,16}\.staging$`)

func sweep(dir string, pattern *regexp.Regexp) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		parts := pattern.FindStringSubmatch(entry.Name())
		if parts == nil || !entry.IsDir() {
			continue
		}
		pid, err := strconv.ParseInt(parts[1], 10, 32)
		if err != nil || isProcessAlive(int(pid)) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !owned(filepath.Join(dir, entry.Name()), info) {
			continue
		}
		if err = os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
