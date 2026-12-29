//go:build unix

package upgrade

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func lockFile(path string, info os.FileInfo) (*os.File, error) {
	flags := os.O_RDWR | unix.O_NOFOLLOW
	if info == nil {
		flags |= os.O_CREATE | os.O_EXCL
	} else {
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Nlink != 1 {
			return nil, errors.New("hard-linked lock")
		}
		dir := "/dev/fd"
		if runtime.GOOS == "linux" {
			dir = "/proc/self/fd"
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			fd, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}
			var open unix.Stat_t
			if unix.Fstat(fd, &open) == nil && open.Dev == stat.Dev && open.Ino == stat.Ino {
				return nil, errors.New("lock already open in this process")
			}
		}
	}
	file, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.FcntlFlock(file.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func isProcessAlive(pid int) bool { return unix.Kill(pid, 0) != unix.ESRCH }
func owned(_ string, info os.FileInfo) bool {
	return int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid()
}

func identity(path string, info os.FileInfo) (FileMeta, error) {
	var s unix.Stat_t
	if err := unix.Lstat(path, &s); err != nil {
		return FileMeta{}, err
	}
	return FileMeta{Device: uint64(s.Dev), Inode: s.Ino, Size: info.Size(), Change: s.Ctim.Nano()}, nil
}

func freeBytes(path string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}

func (f *frozen) move(to string) error { return f.rename(to) }
