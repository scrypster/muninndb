package v2test

import (
	"testing"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func SeedFork(t testing.TB, db *storage.Store, vault string, root, keep, rival [16]byte) {
	t.Helper()
	SeedConflict(t, db, vault, root, [2][16]byte{root, keep}, [2][16]byte{root, rival})
}

func SeedConflict(t testing.TB, db *storage.Store, vault string, root [16]byte, edges ...[2][16]byte) {
	t.Helper()
	conflict := codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, ForkPointID: root}
	seen := map[[16]byte]bool{}
	var members [][16]byte
	var decls []codec.SupersedeDecl
	for _, edge := range edges {
		for _, id := range edge {
			if !seen[id] {
				members = append(members, id)
				seen[id] = true
			}
		}
		if edge[0] == root {
			conflict.BranchIDs = append(conflict.BranchIDs, edge[1])
		}
		decls = append(decls, codec.SupersedeDecl{PredID: edge[0], SuccID: edge[1], Kind: codec.SupersedeKindEvolve})
	}
	if len(conflict.BranchIDs) < 2 {
		conflict.Kind = codec.ConflictCycle
	}
	seed, err := storage.PrepareSeedLegacyConflict(root, conflict, decls, members)
	if err != nil {
		t.Fatal(err)
	}
	vid, inc, ok := db.LookupVault(vault)
	if !ok {
		t.Fatal("missing vault", vault)
	}
	g, err := policy.IssueGrant(policy.GrantSpec{DatasetID: db.DatasetID(), VaultID: vid, Incarnation: inc, Mode: policy.ModeAdmin, OpClass: policy.OpAdmin})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Submit(t.Context(), g, seed); err != nil {
		t.Fatal(err)
	}
}
