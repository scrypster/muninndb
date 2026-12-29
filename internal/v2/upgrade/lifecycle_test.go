package upgrade

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble"
)

func openClose(t *testing.T, dir string) {
	t.Helper()
	s, err := EnsureV2(dir, Options{Target: &target{}})
	must(t, err)
	must(t, s.Close())
}

func TestStartupSafety(t *testing.T) {
	for _, kind := range []string{"missing", "symlink", "busy", "empty v2", "receipt", "collision", "nonempty fresh"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			if kind != "nonempty fresh" {
				seed(t, dir, Version{1, 6}, nil)
			}
			lock := filepath.Join(dir, legacy, "LOCK")
			v2 := filepath.Join(dir, live)
			opt := Options{Target: &target{}}
			switch kind {
			case "missing":
				must(t, os.Remove(lock))
			case "symlink":
				must(t, os.Rename(lock, lock+".real"))
				must(t, os.Symlink(lock+".real", lock))
			case "busy":
				db, err := pebble.Open(filepath.Dir(lock), &pebble.Options{})
				must(t, err)
				defer db.Close()
			case "empty v2":
				must(t, os.Mkdir(v2, 0700))
			case "receipt":
				openClose(t, dir)
				must(t, os.RemoveAll(v2))
			case "collision":
				opt.Progress = func(p Progress) {
					if p.Phase == "publish" {
						must(t, os.Mkdir(v2, 0700))
					}
				}
			case "nonempty fresh":
				must(t, os.Mkdir(filepath.Join(dir, "wal"), 0700))
			}
			if _, err := EnsureV2(dir, opt); err == nil {
				t.Fatal("unsafe startup")
			}
			if kind == "empty v2" || kind == "collision" {
				entries, err := os.ReadDir(v2)
				must(t, err)
				if len(entries) > 0 {
					t.Fatal("overwrote existing v2")
				}
			}
		})
	}
}

func TestSweepOnlyAbandonedStages(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, nil)
	dead := filepath.Join(dir, ".v2-import-2147483647-1")
	active := filepath.Join(dir, fmt.Sprintf(".v2-import-%d-abc123", os.Getpid()))
	wrong := filepath.Join(dir, ".v2-import-2147483647-do-not-delete")
	link := filepath.Join(dir, ".v2-import-2147483647-def456")
	for _, path := range []string{dead, active, wrong} {
		must(t, os.Mkdir(path, 0700))
	}
	must(t, os.Symlink(wrong, link))
	openClose(t, dir)
	for _, path := range []string{active, wrong, link} {
		_, err := os.Lstat(path)
		must(t, err)
	}
	if _, err := os.Stat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("abandoned import survived")
	}
}

func TestBudgetRecheckedAcrossChunks(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, func(b *pebble.Batch) {
		for i := range 5000 {
			must(t, b.Set(append([]byte{0x38}, number(uint64(i))...), number(1), nil))
		}
	})
	var rows uint64
	opt := Options{Target: &target{}, Progress: func(p Progress) { rows = p.Rows }, Available: func(string) (uint64, error) {
		if rows >= 4096 {
			return 1, nil
		}
		return math.MaxUint64, nil
	}}
	_, err := EnsureV2(dir, opt)
	if err == nil || !strings.Contains(err.Error(), "available 1") || rows != 4096 {
		t.Fatal(err, rows)
	}
	opt.Available = nil
	s, err := EnsureV2(dir, opt)
	must(t, err)
	must(t, s.Close())
	if rows < 5000 {
		t.Fatal(rows)
	}
}

func TestDoctorAndRollbackBoundary(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, nil)
	doc := Doctor{Dir: dir, Target: &target{}}
	info, err := doc.Inspect()
	must(t, err)
	if info.V1 == nil || info.V2 != nil {
		t.Fatal(info)
	}
	if _, err = os.Stat(filepath.Join(dir, live)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("inspect migrated")
	}
	before := allBytes(t, filepath.Join(dir, legacy))
	openClose(t, dir)
	info, err = doc.Inspect()
	must(t, err)
	if !info.LosslessRollback || info.Diverged || info.Reclaimable == 0 || info.V2Bytes == 0 || info.V1.Schema != 2 || info.V2.Format != 2 {
		t.Fatal(info)
	}
	s, err := EnsureV2(dir, Options{Target: doc.Target})
	must(t, err)
	if doc.Compact() == nil {
		t.Fatal("online compact")
	}
	info.V2.ActiveSeq++
	must(t, s.DB.Set([]byte{0x46}, encoded(t, info.V2), pebble.Sync))
	must(t, s.Close())
	must(t, doc.Compact())
	if allBytes(t, filepath.Join(dir, legacy)) != before {
		t.Fatal("changed source during compact")
	}
	info, err = doc.Inspect()
	must(t, err)
	if info.LosslessRollback {
		t.Fatal("lost first mutation boundary")
	}
	if doc.RemoveLegacyDB(false) == nil {
		t.Fatal("unconfirmed removal")
	}
	locked, err := pebble.Open(filepath.Join(dir, legacy), &pebble.Options{ReadOnly: true})
	must(t, err)
	if doc.RemoveLegacyDB(true) == nil {
		t.Fatal("removed while v1 held")
	}
	must(t, locked.Close())
	must(t, doc.RemoveLegacyDB(true))
	for _, name := range []string{legacy, "wal"} {
		if _, err = os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("legacy not removed")
		}
	}
	openClose(t, dir)
}

func TestStaleSource(t *testing.T) {
	for _, name := range []string{legacy, "wal"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			seed(t, dir, Version{2, 7}, nil)
			openClose(t, dir)
			path := filepath.Join(dir, legacy)
			db, err := pebble.Open(path, &pebble.Options{})
			must(t, err)
			must(t, db.Close())
			openClose(t, dir)
			if name == legacy {
				db, err = pebble.Open(path, &pebble.Options{})
				must(t, err)
				must(t, db.Set([]byte{0x39, 9}, []byte("changed"), pebble.Sync))
				must(t, db.Close())
			} else {
				must(t, os.WriteFile(filepath.Join(dir, "wal", "log"), []byte("changed!!!"), 0600))
			}
			if _, err = EnsureV2(dir, Options{Target: &target{}}); !errors.Is(err, ErrDrift) {
				t.Fatal(err)
			}
			doc := Doctor{dir, &target{}}
			info, err := doc.Inspect()
			must(t, err)
			if !info.Diverged || info.LosslessRollback || info.Reclaimable != 0 {
				t.Fatal(info)
			}
			if !errors.Is(doc.RemoveLegacyDB(true), ErrDrift) {
				t.Fatal("deleted divergent source")
			}
		})
	}
}

func TestPreflight(t *testing.T) {
	root := Root{Format: 2, MinReader: 2}
	first := manifest[0].Migration
	must(t, Preflight(root, []Migration{first}))
	for _, ledger := range [][]Migration{nil, {{0, "invalid"}}, {{1, "renamed"}}, {first, first}, {{3, "gap"}}, {first, {BuildMigrationHead() + 1, "future"}}} {
		err := Preflight(root, ledger)
		if err == nil {
			t.Fatal(ledger)
		}
		if len(ledger) > 0 && ledger[len(ledger)-1].ID > BuildMigrationHead() && !errors.Is(err, ErrNewerDatabaseMigrations) {
			t.Fatal(err)
		}
	}
	for _, r := range []Root{{Format: 1, MinReader: 1}, {Format: 2, MinReader: 3}} {
		if Preflight(r, []Migration{first}) == nil {
			t.Fatal("incompatible format")
		}
	}
	dir := t.TempDir()
	s, err := EnsureV2(dir, Options{Target: &target{}})
	must(t, err)
	must(t, s.DB.Set(append([]byte{0x47, 1}, number(2)...), encoded(t, Migration{2, "newer"}), pebble.Sync))
	must(t, s.Close())
	before := allBytes(t, filepath.Join(dir, live))
	if _, err = EnsureV2(dir, Options{Target: &target{}}); !errors.Is(err, ErrNewerDatabaseMigrations) {
		t.Fatal(err)
	}
	if before != allBytes(t, filepath.Join(dir, live)) {
		t.Fatal("wrote before preflight")
	}
}

func TestBackupBudget(t *testing.T) {
	dir := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, live), 0700))
	file, err := os.Create(filepath.Join(dir, live, "sparse"))
	must(t, err)
	const gib = 1 << 30
	must(t, file.Truncate(20*gib))
	must(t, file.Close())
	root := filepath.Join(dir, backupRoot)
	dead := filepath.Join(root, ".backup-2147483647-2.staging")
	active := filepath.Join(root, fmt.Sprintf(".backup-%d-abcdef.staging", os.Getpid()))
	completed := filepath.Join(root, "completed")
	for _, path := range []string{dead, active, completed} {
		must(t, os.MkdirAll(path, 0700))
	}
	for _, tc := range []struct {
		free                  uint64
		clone, force, blocked bool
	}{
		{22 * gib, false, false, false}, {3 * gib, true, true, false}, {3 * gib, false, false, true}, {3*gib - 1, true, true, true},
	} {
		plan, err := BackupSpaceBlocker(dir, SpaceProbe{func(string) (uint64, error) { return tc.free, nil }, func(string, string) bool { return tc.clone }, gib})
		if (err != nil) != tc.blocked || plan.ForceClone != tc.force {
			t.Fatal(plan, err)
		}
	}
	_, err = BackupSpaceBlocker(dir, SpaceProbe{Available: func(string) (uint64, error) { return 0, os.ErrPermission }})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if _, err = os.Stat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale backup")
	}
	for _, path := range []string{active, completed} {
		_, err = os.Stat(path)
		must(t, err)
	}
}

func TestInterruptedRollback(t *testing.T) {
	for _, point := range []string{"explicit", "pending", "quarantined", "restored", "trial"} {
		t.Run(point, func(t *testing.T) {
			dir := t.TempDir()
			openClose(t, dir)
			u := Update{"release-2", "v2", "v2.1"}
			v2 := filepath.Join(dir, live)
			side := filepath.Join(v2, "sidecar")
			must(t, os.WriteFile(side, []byte("before"), 0600))
			must(t, BackupOnce(dir, u, 0))
			must(t, os.WriteFile(side, []byte("after"), 0600))
			must(t, BackupOnce(dir, u, 0))
			b, err := loadBackup(dir, u.ID)
			must(t, err)
			marker := filepath.Join(dir, backupRoot, u.ID, pending)
			switch point {
			case "explicit":
				must(t, TrialRollback(dir, u.ID))
			case "trial":
				must(t, writeJSON(filepath.Join(dir, selection), versionSelection{u.ID, u.TargetBinary, true}, false))
			default:
				must(t, writeJSON(marker, b, false))
				if point == "quarantined" {
					must(t, os.Rename(v2, filepath.Join(dir, "saved")))
				}
				if point == "restored" {
					must(t, os.WriteFile(side, []byte("before"), 0600))
				}
			}
			openClose(t, dir)
			data, err := os.ReadFile(side)
			must(t, err)
			if string(data) != "before" {
				t.Fatal("lost original backup")
			}
			var chosen versionSelection
			must(t, readJSON(filepath.Join(dir, selection), &chosen))
			if chosen.Binary != "v2" || chosen.Trial {
				t.Fatal(chosen)
			}
			if _, err = os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("pending marker remains")
			}
			must(t, os.WriteFile(side, []byte("subsequent"), 0600))
			openClose(t, dir)
			data, err = os.ReadFile(side)
			must(t, err)
			if string(data) != "subsequent" {
				t.Fatal("repeated rollback")
			}
		})
	}
}

func TestTrial(t *testing.T) {
	dir := t.TempDir()
	openClose(t, dir)
	failed := errors.New("trial failure")
	err := RunTrial(dir, Update{"first", "v2", "v2.1"}, Options{Target: &target{}}, 0, func(string, pebble.Reader) error { return failed })
	if !errors.Is(err, failed) {
		t.Fatal(err)
	}
	var sel versionSelection
	must(t, readJSON(filepath.Join(dir, selection), &sel))
	if sel.Binary != "v2" || sel.Trial {
		t.Fatal(sel)
	}
	must(t, RunTrial(dir, Update{"second", "v2", "v2.2"}, Options{Target: &target{}}, 0, func(string, pebble.Reader) error { return nil }))
	must(t, readJSON(filepath.Join(dir, selection), &sel))
	if sel.Binary != "v2.2" || sel.Trial {
		t.Fatal(sel)
	}
}

func TestRefuseUnrecoverableTrial(t *testing.T) {
	for _, missing := range []bool{true, false} {
		dir := t.TempDir()
		openClose(t, dir)
		u := Update{"pending", "previous", "candidate"}
		if !missing {
			must(t, BackupOnce(dir, u, 0))
			must(t, os.WriteFile(filepath.Join(dir, backupRoot, u.ID, live, "extra"), []byte("corrupt"), 0600))
		}
		must(t, writeJSON(filepath.Join(dir, selection), versionSelection{u.ID, u.TargetBinary, true}, false))
		before := allBytes(t, filepath.Join(dir, live))
		if session, err := EnsureV2(dir, Options{Target: &target{}}); err == nil {
			session.Close()
			t.Fatal("opened trial with no usable backup")
		}
		if allBytes(t, filepath.Join(dir, live)) != before {
			t.Fatal("trial changed without a verified backup")
		}
	}
}

func TestResumeAfterPublish(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{1, 6}, nil)
	openClose(t, dir)
	must(t, os.Remove(filepath.Join(dir, receipt)))
	s, err := EnsureV2(dir, Options{Target: &target{}, Progress: func(Progress) { t.Fatal("reimported published v2") }})
	must(t, err)
	var installed cutover
	must(t, readJSON(filepath.Join(dir, receipt), &installed))
	if installed.Digest == [32]byte{} {
		t.Fatal("did not recover receipt")
	}
	must(t, s.Close())
}

func TestDoctorRequiresHealthyMatchedPair(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, nil)
	openClose(t, dir)
	adapter := &target{brokenIndex: true}
	d := Doctor{dir, adapter}
	if d.RemoveLegacyDB(true) == nil {
		t.Fatal("removed with bad indexes")
	}
	adapter.brokenIndex = false
	wal := filepath.Join(dir, "wal")
	must(t, os.Rename(wal, wal+"-old"))
	must(t, os.Mkdir(wal, 0700))
	must(t, os.WriteFile(filepath.Join(wal, "log"), []byte("legacy WAL"), 0600))
	if d.RemoveLegacyDB(true) == nil {
		t.Fatal("removed a different WAL directory")
	}
	for _, name := range []string{legacy, "wal"} {
		_, err := os.Stat(filepath.Join(dir, name))
		must(t, err)
	}
}

func TestFreshStartupSidecars(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"muninn.log", "muninn.pid", "muninn.logdest", "muninn.addrs",
		"muninn.yaml", "muninn.yml", "config.yaml", "config.yml",
		"cluster.yaml", "cluster.yml", "plugin_config.json", ".DS_Store", "auth_secret",
	} {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte("keep"), 0600))
	}
	must(t, os.Mkdir(filepath.Join(dir, "models"), 0700))
	must(t, os.Mkdir(filepath.Join(dir, "cluster-tls"), 0700))
	openClose(t, dir)
	data, err := os.ReadFile(filepath.Join(dir, "muninn.log"))
	must(t, err)
	if string(data) != "keep" {
		t.Fatal("changed startup log")
	}
}

func TestFreshStartupRemnants(t *testing.T) {
	for _, name := range []string{"cluster-tls", "auth_secret", "CURRENT", "LOCK", "MANIFEST-000001", "000001.sst", "000001.log", "000001.ldb", "unknown", "models", backupRoot, "config.yaml"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if name == backupRoot || name == "config.yaml" || name == "auth_secret" {
				must(t, os.Mkdir(path, 0700))
			} else {
				must(t, os.WriteFile(path, nil, 0600))
			}
			if s, err := EnsureV2(dir, Options{Target: &target{}}); err == nil {
				s.Close()
				t.Fatal("initialized over remnant")
			}
			if _, err := os.Stat(filepath.Join(dir, live)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published v2")
			}
		})
	}
}

func TestTrialRequiresTargetAndPreparation(t *testing.T) {
	for _, missing := range []string{"target", "prepare"} {
		t.Run(missing, func(t *testing.T) {
			dir := t.TempDir()
			opt := Options{Target: &target{}}
			prepare := func(string, pebble.Reader) error { return nil }
			if missing == "target" {
				opt.Target = nil
			} else {
				prepare = nil
			}
			if err := RunTrial(dir, Update{"trial", "old", "new"}, opt, 0, prepare); err == nil {
				t.Fatal("accepted incomplete trial")
			}
			entries, err := os.ReadDir(dir)
			must(t, err)
			if len(entries) != 0 {
				t.Fatalf("mutated directory: %v", entries)
			}
		})
	}
}

func TestWindowsDirectorySyncDenied(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	must(t, err)
	defer dir.Close()
	file, err := os.CreateTemp(t.TempDir(), "file")
	must(t, err)
	defer file.Close()
	denied := &os.PathError{Op: "sync", Path: dir.Name(), Err: os.ErrPermission}
	if !windowsDirectorySyncDenied(dir, denied) || windowsDirectorySyncDenied(file, denied) || windowsDirectorySyncDenied(dir, os.ErrInvalid) {
		t.Fatal("only a denied directory flush may be ignored")
	}
}

func TestQuarantineReacquiresLock(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, nil)
	g, err := exclusive(dir)
	must(t, err)
	defer g.close()
	must(t, g.hold(legacy))
	original := g.source.path
	moved := filepath.Join(dir, "quarantined")
	assertLocked := func(path string) {
		t.Helper()
		if other, err := freeze(path); err == nil {
			other.close()
			t.Fatalf("child lock lost at %s", path)
		}
		if other, err := exclusive(dir); err == nil {
			other.close()
			t.Fatal("outer lock lost")
		}
		must(t, g.source.read(func(db *pebble.DB) error {
			_, _, err := sourceVersion(db)
			return err
		}))
	}
	must(t, os.Mkdir(moved, 0700))
	if err := g.source.moveUnlocked(moved); err == nil {
		t.Fatal("overwrote quarantine")
	}
	assertLocked(original)
	must(t, os.Remove(moved))
	must(t, g.source.moveUnlocked(moved))
	assertLocked(moved)
	must(t, g.source.moveUnlocked(original))
	assertLocked(original)
}
