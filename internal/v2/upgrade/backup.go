package upgrade

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
)

const backupRoot = ".v2-backups"

type SpaceProbe struct {
	Available func(string) (uint64, error)
	CanClone  func(string, string) bool
	Workspace uint64
}

type BackupPlan struct {
	Size, Required, Available uint64
	ForceClone                bool
}

func BackupSpaceBlocker(dir string, probe SpaceProbe) (BackupPlan, error) {
	root := filepath.Join(dir, backupRoot)
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return BackupPlan{}, err
	}
	if _, err := directory(root); err != nil {
		return BackupPlan{}, err
	}
	if err := sweep(root, backups); err != nil {
		return BackupPlan{}, err
	}
	return budget(filepath.Join(dir, live), root, probe)
}

func budget(src, dest string, probe SpaceProbe) (BackupPlan, error) {
	var plan BackupPlan
	err := walk(src, func(path string, info os.FileInfo) error {
		if info.Mode().IsRegular() {
			if uint64(info.Size()) > math.MaxUint64-plan.Size {
				return errors.New("backup size overflow")
			}
			plan.Size += uint64(info.Size())
		}
		return nil
	})
	if err != nil {
		return plan, err
	}
	if probe.Available == nil {
		probe.Available = freeBytes
	}
	if probe.CanClone == nil {
		probe.CanClone = canClone
	}
	plan.Available, err = probe.Available(dest)
	if err != nil {
		return plan, fmt.Errorf("cannot determine backup capacity: %w", err)
	}
	if plan.Size > math.MaxUint64/2 || probe.Workspace > math.MaxUint64/2 {
		return plan, errors.New("backup budget overflow")
	}
	full := plan.Size + (plan.Size+19)/20
	clone := max(uint64(1<<30), (plan.Size+9)/10)
	if plan.Available < probe.Workspace || plan.Available-probe.Workspace < full {
		if clone < full && probe.CanClone(src, dest) {
			plan.ForceClone = true
			full = clone
		}
	}
	if full > math.MaxUint64-probe.Workspace {
		return plan, errors.New("backup workspace overflow")
	}
	plan.Required = full + probe.Workspace
	if plan.Available < plan.Required {
		return plan, fmt.Errorf("backup requires %d bytes, available %d", plan.Required, plan.Available)
	}
	return plan, nil
}

func canClone(src, dest string) bool {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return false
	}
	tmp, err := os.MkdirTemp(dest, ".probe-*")
	if err != nil {
		return false
	}
	defer os.RemoveAll(tmp)
	return walk(src, func(path string, info os.FileInfo) error {
		if info.IsDir() || path == filepath.Join(src, "LOCK") {
			return nil
		}
		test := filepath.Join(tmp, "clone")
		if err := forceClone(path, test); err != nil {
			return err
		}
		return os.Remove(test)
	}) == nil
}

func copyFile(src, dst string, force bool) error {
	if force {
		return forceClone(src, dst)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		flag := "--reflink=auto"
		if runtime.GOOS == "darwin" {
			flag = "-c"
		}
		if err := exec.Command("/bin/cp", flag, "--", src, dst).Run(); err == nil {
			return nil
		}
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	from, err := os.Open(src)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	return errors.Join(err, to.Close())
}

func copyStore(src, dst string, force bool, want [32]byte) error {
	err := walk(src, func(path string, info os.FileInfo) error {
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if rel == "LOCK" {
			return os.WriteFile(target, nil, 0600)
		}
		return copyFile(path, target, force)
	})
	if err != nil {
		return err
	}
	if err = syncTree(dst); err != nil {
		return err
	}
	return checkCopy(dst, want)
}

func checkCopy(path string, want [32]byte) error {
	got, err := treeDigest(path)
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("backup content mismatch")
	}
	info, err := os.Lstat(filepath.Join(path, "LOCK"))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid backup lock")
	}
	return nil
}

type Update struct{ ID, FromBinary, TargetBinary string }
type backup struct {
	Update
	Digest [32]byte
}

var updateID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (u Update) valid() bool {
	return updateID.MatchString(u.ID) && u.FromBinary != "" && u.TargetBinary != "" && u.FromBinary != u.TargetBinary
}

func loadBackup(dir, id string) (backup, error) {
	var b backup
	if !updateID.MatchString(id) {
		return b, errors.New("invalid update ID")
	}
	path := filepath.Join(dir, backupRoot, id)
	for _, d := range []string{filepath.Dir(path), path, filepath.Join(path, live)} {
		if ok, err := directory(d); err != nil {
			return b, err
		} else if !ok {
			return b, os.ErrNotExist
		}
	}
	if err := readJSON(filepath.Join(path, "update.json"), &b); err != nil {
		return b, err
	}
	if !b.valid() || b.ID != id {
		return b, errors.New("incorrect backup identity")
	}
	return b, checkCopy(filepath.Join(path, live), b.Digest)
}

func BackupOnce(dir string, u Update, workspace uint64) error {
	g, err := exclusive(dir)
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
	return g.backupOnce(u, workspace)
}

func (g *guard) backupOnce(u Update, workspace uint64) error {
	if !u.valid() {
		return errors.New("invalid update")
	}
	root := filepath.Join(g.dir, backupRoot)
	path := filepath.Join(root, u.ID)
	if ok, err := directory(path); err != nil {
		return err
	} else if ok {
		b, err := loadBackup(g.dir, u.ID)
		if err != nil {
			return err
		}
		if b.Update != u {
			return errors.New("update ID already used")
		}
		return nil
	}
	plan, err := BackupSpaceBlocker(g.dir, SpaceProbe{Workspace: workspace})
	if err != nil {
		return err
	}
	if err = syncPath(g.dir); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(root, fmt.Sprintf(".backup-%d-*.staging", os.Getpid()))
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	digest, err := treeDigest(g.target.path)
	if err != nil {
		return err
	}
	if err = copyStore(g.target.path, filepath.Join(stage, live), plan.ForceClone, digest); err != nil {
		return err
	}
	if err = writeJSON(filepath.Join(stage, "update.json"), backup{u, digest}, false); err != nil {
		return err
	}
	if err = publish(stage, path); err != nil {
		return err
	}
	return syncPath(root)
}
