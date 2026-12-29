package releasegate

import (
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type CommitSite struct {
	File     string
	Function string
	Line     int
}

func (s CommitSite) owner() string { return s.File + ":" + s.Function }

func AuditModuleRawPebbleCommits(repoRoot string) ([]CommitSite, error) {
	const db = "(*github.com/cockroachdb/pebble.DB)."
	methods := map[string]string{
		"Commit":              "(*github.com/cockroachdb/pebble.Batch).Commit",
		"Apply":               db + "Apply",
		"ApplyNoSyncWait":     db + "ApplyNoSyncWait",
		"Set":                 db + "Set",
		"Delete":              db + "Delete",
		"SingleDelete":        db + "SingleDelete",
		"DeleteRange":         db + "DeleteRange",
		"DeleteSized":         db + "DeleteSized",
		"Merge":               db + "Merge",
		"LogData":             db + "LogData",
		"Ingest":              db + "Ingest",
		"IngestAndExcise":     db + "IngestAndExcise",
		"IngestWithStats":     db + "IngestWithStats",
		"IngestExternalFiles": db + "IngestExternalFiles",
		"RangeKeySet":         db + "RangeKeySet",
		"RangeKeyUnset":       db + "RangeKeyUnset",
		"RangeKeyDelete":      db + "RangeKeyDelete",
	}
	files := token.NewFileSet()
	tree := os.DirFS(repoRoot)
	packages := map[string][]*ast.File{}
	type reference struct {
		name  *ast.Ident
		owner string
	}
	candidates := map[string][]reference{}
	err := fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name == "." {
				return nil
			}
			if d.Name() == ".git" || d.Name() == "vendor" || d.Name() == "node_modules" {
				return fs.SkipDir
			}
			if _, err := fs.Stat(tree, path.Join(name, "go.mod")); err == nil {
				return fs.SkipDir
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(tree, name)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(files, name, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := path.Dir(name)
		packages[dir] = append(packages[dir], file)
		for _, decl := range file.Decls {
			before := len(candidates[dir])
			for node := range ast.Preorder(decl) {
				if sel, ok := node.(*ast.SelectorExpr); ok && methods[sel.Sel.Name] != "" {
					candidates[dir] = append(candidates[dir], reference{sel.Sel, declName(decl)})
				}
			}
			if fn, ok := decl.(*ast.FuncDecl); ok && before == len(candidates[dir]) {
				fn.Body = nil
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	dirs := slices.Sorted(maps.Keys(candidates))
	cfg, err := commitTypeConfig(repoRoot, dirs, files)
	if err != nil {
		return nil, err
	}
	var sites []CommitSite
	for _, dir := range dirs {
		info := types.Info{Uses: make(map[*ast.Ident]types.Object)}
		_, typeErr := cfg.Check(dir, files, packages[dir], &info)
		for _, ref := range candidates[dir] {
			pos := files.PositionFor(ref.name.Pos(), false)
			obj := info.Uses[ref.name]
			if obj == nil {
				return nil, fmt.Errorf("%s: unresolved %s receiver: %v", pos, ref.name.Name, typeErr)
			}
			if method, ok := obj.(*types.Func); ok && method.FullName() == methods[ref.name.Name] {
				sites = append(sites, CommitSite{pos.Filename, ref.owner, pos.Line})
			}
		}
	}
	return sites, nil
}

func declName(decl ast.Decl) string {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		return "<initializer>"
	}
	if fn.Recv == nil {
		return fn.Name.Name
	}
	return "(" + types.ExprString(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func commitTypeConfig(repoRoot string, dirs []string, files *token.FileSet) (*types.Config, error) {
	args := []string{"list", "-deps", "-export", "-f", "{{.ImportPath}} {{.Export}}"}
	for _, dir := range dirs {
		args = append(args, "./"+dir)
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "GOWORK=off")
	output, err := cmd.Output()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("reading package types: %w: %s", err, failure.Stderr)
		}
		return nil, fmt.Errorf("reading package types: %w", err)
	}
	exports := map[string]string{}
	for line := range strings.Lines(string(output)) {
		pkg, file, _ := strings.Cut(strings.TrimSpace(line), " ")
		exports[pkg] = file
	}
	return &types.Config{Importer: importer.ForCompiler(files, "gc", func(pkg string) (io.ReadCloser, error) {
		return os.Open(exports[pkg])
	}), Error: func(error) {}}, nil
}

func TestNoRawPebbleCommitsAcrossModule(t *testing.T) {
	t.Parallel()
	allowed := map[string]int{
		"internal/v2/storage/snapshot.go:(*Store).stageSnapshotIntoPebble":             1,
		"internal/v2/storage/snapshot.go:deleteDatasetRanges":                          1,
		"internal/v2/storage/snapshot.go:deleteProofGenRange":                          1,
		"internal/v2/storage/snapshot.go:sweepOrphanDatasets":                          1,
		"internal/v2/storage/snapshot.go:sweepOrphanProofGens":                         1,
		"internal/v2/storage/writer.go:(*Store).anchorStandaloneBaseline":              1,
		"internal/v2/storage/writer.go:(*Store).applyReplicaEntry":                     2,
		"internal/v2/storage/writer.go:(*Store).commitStagedSnapshot":                  1,
		"internal/v2/storage/writer.go:(*Store).handleClientBatchChunk":                1,
		"internal/v2/storage/writer.go:(*Store).persistReplicationHalt":                1,
		"internal/v2/storage/writer.go:(*Store).syncClusterState":                      1,
		"internal/v2/storage/writer.go:(*Store).verifyAndPreserveLocalProofsOffWriter": 1,
		"internal/v2/storage/writer.go:applyRoleTransition":                            2,
		"internal/v2/storage/writer.go:loadOrInitNodeRoot":                             1,
		"internal/v2/upgrade/ensure.go:writeImport":                                    3,
		"internal/v2/upgrade/entity.go:(decoder).referenceEntity":                      1,
		"internal/v2/upgrade/indexes.go:(*productionTarget).BuildIndexes":              1,
		"internal/v2/upgrade/indexes.go:indexRows":                                     1,
		"internal/v2/upgrade/manifest.go:migrateForward":                               1,
		"internal/v2/upgrade/project.go:(*productionTarget).claim":                     1,
		"internal/v2/upgrade/target.go:(*productionTarget).prepare":                    3,
		"internal/v2/upgrade/v1reader.go:(decoder).own":                                2,
		"internal/v2/upgrade/verify.go:summarize":                                      1,
	}
	sites, err := AuditModuleRawPebbleCommits("../../..")
	require.NoError(t, err)
	unauthorized := 0
	for _, site := range sites {
		t.Logf("%s line %d", site.owner(), site.Line)
		allowed[site.owner()]--
		if allowed[site.owner()] < 0 {
			unauthorized++
			t.Errorf("%s:%d route this mutation through the storage writer", site.File, site.Line)
		}
	}
	for owner, n := range allowed {
		if n > 0 {
			t.Errorf("remove stale commit allowance for %s (%d unused)", owner, n)
		}
	}
	t.Logf("%d Pebble mutations, %d unauthorized", len(sites), unauthorized)
}

func TestAuditModuleRawPebbleCommits(t *testing.T) {
	root := t.TempDir()
	for file, data := range map[string]string{
		"go.mod": "module github.com/cockroachdb/pebble\n\ngo 1.27.5\n",
		"batch.go": `package pebble
type Batch struct{}
func (*Batch) Commit(opt any) {}
type DB struct{}
var Sync any
func (*DB) Apply(b *Batch, opt any) {}
func (*DB) Set() {}
func (*DB) Delete() {}
func (*DB) DeleteRange() {}
func (*DB) Merge() {}
func (*DB) LogData() {}
func (*DB) ApplyNoSyncWait() {}
func (*DB) SingleDelete() {}
func (*DB) DeleteSized() {}
func (*DB) RangeKeySet() {}
func (*DB) IngestAndExcise() {}
func (*Batch) Apply(b *Batch, opt any) {}
`,
		"sdk/go.mod": "module example.org/sdk\n",
		"sdk/save.go": `package sdk
func save(b interface{ Commit() }) { b.Commit() }
`,
		"internal/v2/storage/apply.go": `package storage
import "github.com/cockroachdb/pebble"
func apply(db *pebble.DB, b *pebble.Batch) {
 b.Apply(b, pebble.Sync)
 db.Apply(b, pebble.Sync)
 db.Set()
 db.Delete()
 db.DeleteRange()
 db.Merge()
 db.LogData()
 db.ApplyNoSyncWait()
 db.SingleDelete()
 db.DeleteSized()
 db.RangeKeySet()
 db.IngestAndExcise()
}
`,
		"old/legacy.go": `package old
import p "github.com/cockroachdb/pebble"
type Other struct{}
func (*Other) Commit(opt any) {}
func save(b *p.Batch, unrelated *Other) {
 unrelated.Commit(nil)
 b.Commit(nil)
}
`,
		"testdata/seed.go": `package testdata
import p "github.com/cockroachdb/pebble"
var write = (*p.DB).Set
`,
		"old/legacy_test.go": `package old
import p "github.com/cockroachdb/pebble"
func helper(b *p.Batch){b.Commit(nil)}
`,
		"internal/v2/storage/extra.go": `package storage
import p "github.com/cockroachdb/pebble"
type Store struct{}
func (*Store) extra(b *p.Batch) {
 commit:=b.Commit
 commit(nil)
}
`,
	} {
		name := filepath.Join(root, file)
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0755))
		require.NoError(t, os.WriteFile(name, []byte(data), 0600))
	}
	sites, err := AuditModuleRawPebbleCommits(root)
	require.NoError(t, err)
	require.Equal(t, []CommitSite{
		{"internal/v2/storage/apply.go", "apply", 5},
		{"internal/v2/storage/apply.go", "apply", 6},
		{"internal/v2/storage/apply.go", "apply", 7},
		{"internal/v2/storage/apply.go", "apply", 8},
		{"internal/v2/storage/apply.go", "apply", 9},
		{"internal/v2/storage/apply.go", "apply", 10},
		{"internal/v2/storage/apply.go", "apply", 11},
		{"internal/v2/storage/apply.go", "apply", 12},
		{"internal/v2/storage/apply.go", "apply", 13},
		{"internal/v2/storage/apply.go", "apply", 14},
		{"internal/v2/storage/apply.go", "apply", 15},
		{"internal/v2/storage/extra.go", "(*Store).extra", 5},
		{"old/legacy.go", "save", 7},
		{"testdata/seed.go", "<initializer>", 3},
	}, sites)
}
