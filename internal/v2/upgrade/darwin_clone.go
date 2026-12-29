//go:build darwin

package upgrade

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func forceClone(src, dst string) error {
	var file, dir unix.Stat_t
	var fs unix.Statfs_t
	if err := unix.Stat(src, &file); err != nil {
		return err
	}
	if err := unix.Stat(filepath.Dir(dst), &dir); err != nil {
		return err
	}
	if err := unix.Statfs(src, &fs); err != nil {
		return err
	}
	if file.Nlink != 1 || file.Dev != dir.Dev || unix.ByteSliceToString(fs.Fstypename[:]) != "apfs" {
		return errors.New("not a same-volume APFS clone")
	}
	return unix.Clonefile(src, dst, 0)
}
