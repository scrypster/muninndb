package upgrade

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
)

const pending = ".restore-pending"
const selection = ".v2-version.json"

type versionSelection struct {
	ID, Binary string
	Trial      bool
}

func TrialRollback(dir, id string) error {
	g, err := exclusive(dir)
	if err != nil {
		return err
	}
	defer g.close()
	b, err := loadBackup(dir, id)
	if err != nil {
		return err
	}
	return g.restore(b)
}

func (g *guard) resume() error {
	var active versionSelection
	err := readJSON(filepath.Join(g.dir, selection), &active)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	root := filepath.Join(g.dir, backupRoot)
	ok, err := directory(root)
	if err != nil {
		return err
	}
	if !ok {
		if active.Trial {
			return errors.New("interrupted trial has no backup")
		}
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var id string
	for _, entry := range entries {
		if !entry.IsDir() || !updateID.MatchString(entry.Name()) {
			continue
		}
		path := filepath.Join(root, entry.Name(), pending)
		if _, err = os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if id != "" {
			return errors.New("multiple pending restores")
		}
		id = entry.Name()
	}
	if active.Trial {
		if id != "" && id != active.ID {
			return errors.New("conflicting pending trial and restore")
		}
		id = active.ID
		if id == "" {
			return errors.New("missing trial ID")
		}
	}
	if id == "" {
		return nil
	}
	b, err := loadBackup(g.dir, id)
	if err != nil {
		return err
	}
	if active.Trial && active.Binary != b.TargetBinary {
		return errors.New("trial does not match backup")
	}
	return g.restore(b)
}

func (g *guard) restore(b backup) error {
	root := filepath.Join(g.dir, backupRoot, b.ID)
	marker := filepath.Join(root, pending)
	dst := filepath.Join(g.dir, live)
	exists, err := directory(dst)
	if err != nil {
		return err
	}
	var current *frozen
	if exists {
		current, err = freeze(dst)
		if err != nil {
			return err
		}
		defer current.close()
	}
	var saved backup
	err = readJSON(marker, &saved)
	if errors.Is(err, os.ErrNotExist) {
		if err = writeJSON(marker, b, false); err != nil {
			return err
		}
	} else if err != nil || saved != b {
		return errors.New("invalid restore marker")
	}
	if !exists || checkCopy(dst, b.Digest) != nil {
		src := filepath.Join(root, live)
		plan, err := budget(src, g.dir, SpaceProbe{})
		if err != nil {
			return err
		}
		stage, err := os.MkdirTemp(g.dir, fmt.Sprintf(".v2-import-%d-*", os.Getpid()))
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		copyPath := filepath.Join(stage, live)
		if err = copyStore(src, copyPath, plan.ForceClone, b.Digest); err != nil {
			return err
		}
		if exists {
			quarantine, err := os.MkdirTemp(g.dir, ".failed-trial-*")
			if err != nil {
				return err
			}
			defer os.Remove(quarantine)
			if err = current.move(filepath.Join(quarantine, live)); err != nil {
				return err
			}
			if err = syncPath(quarantine); err != nil {
				return err
			}
			if err = syncPath(g.dir); err != nil {
				return err
			}
		}
		if err = publish(copyPath, dst); err != nil {
			return err
		}
	}
	if err = syncPath(g.dir); err != nil {
		return err
	}
	if err = writeJSON(filepath.Join(g.dir, selection), versionSelection{b.ID, b.FromBinary, false}, true); err != nil {
		return err
	}
	if err = os.Remove(marker); err != nil {
		return err
	}
	return syncPath(root)
}

func RunTrial(dir string, u Update, opt Options, workspace uint64, prepare func(string, pebble.Reader) error) error {
	if opt.Target == nil || prepare == nil {
		return errors.New("trial requires a v2 target and preparation function")
	}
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
	s, err := g.validate(opt.Target)
	if err != nil {
		return err
	}
	if ok, err := directory(filepath.Join(dir, legacy)); err != nil {
		return err
	} else if ok {
		if err = g.hold(legacy); err != nil {
			return err
		}
		if _, err = g.drift(s, false); err != nil {
			return err
		}
	}
	if err = g.backupOnce(u, workspace); err != nil {
		return err
	}
	b, err := loadBackup(dir, u.ID)
	if err != nil {
		return err
	}
	if err = checkCopy(g.target.path, b.Digest); err != nil {
		return errors.New("trial source differs from completed backup")
	}
	path := filepath.Join(dir, selection)
	if err = writeJSON(path, versionSelection{u.ID, u.TargetBinary, true}, true); err != nil {
		return err
	}
	db, err := g.target.open(false)
	if err == nil {
		err = migrateForward(db, opt.Target, len(s.Ledger), opt.AppliedAt)
		if err == nil {
			view := db.NewSnapshot()
			err = errors.Join(prepare(dir, view), view.Close())
		}
		err = errors.Join(err, db.Close())
	}
	if err == nil {
		return writeJSON(path, versionSelection{u.ID, u.TargetBinary, false}, true)
	}
	closeErr := g.target.lock.Close()
	g.target = nil
	return errors.Join(err, closeErr, g.restore(b))
}

func ResumePending(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, selection)); errors.Is(err, os.ErrNotExist) {
		if ok, err := directory(filepath.Join(dir, backupRoot)); err != nil || !ok {
			return err
		}
	} else if err != nil {
		return err
	}
	g, err := exclusive(dir)
	if err != nil {
		return err
	}
	defer g.close()
	return g.resume()
}

type UpdatePlan struct {
	Present       bool
	Workspace     uint64
	MigrationHead uint64
}

func EstimateUpdate(dir string) (bool, error) {
	path := filepath.Join(dir, live)
	present, err := directory(path)
	if err != nil || !present {
		return present, err
	}
	_, size, err := inventory(dir, live)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	_, err = budget(path, dir, SpaceProbe{Workspace: size})
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return true, err
}

func PreflightUpdate(dir string, t Target) (UpdatePlan, error) {
	var plan UpdatePlan
	if err := ResumePending(dir); err != nil {
		return plan, err
	}
	exists, err := directory(filepath.Join(dir, live))
	if err != nil {
		return plan, err
	}
	if !exists {
		if _, err := os.Lstat(filepath.Join(dir, receipt)); errors.Is(err, os.ErrNotExist) {
			return plan, nil
		} else if err != nil {
			return plan, err
		}
		return plan, errors.New("v2 database missing after cutover")
	}
	g, err := exclusive(dir)
	if err != nil {
		return plan, err
	}
	defer g.close()
	if err = g.hold(live); err != nil {
		return plan, err
	}
	state, err := g.validate(t)
	if err != nil {
		return plan, err
	}
	var saved cutover
	if err = readJSON(filepath.Join(dir, receipt), &saved); err != nil {
		return plan, err
	}
	if saved != state.receipt() {
		return plan, errors.New("cutover receipt does not match installed v2")
	}
	_, size, err := inventory(dir, live)
	if err != nil {
		return plan, err
	}
	plan = UpdatePlan{Present: true, Workspace: size, MigrationHead: uint64(len(state.Ledger))}
	if plan.MigrationHead < BuildMigrationHead() {
		if size > ^uint64(0)/2 {
			return plan, errors.New("migration workspace overflow")
		}
		plan.Workspace += size
	}
	_, err = BackupSpaceBlocker(dir, SpaceProbe{Workspace: plan.Workspace})
	return plan, err
}
