package storage

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"sort"
	"testing"
)

// ---------------------------------------------------------------------------
// COG-31: RelType symmetry classification
// ---------------------------------------------------------------------------

// relTypeSymmetryClassification is the census table: every RelType constant
// declared in types.go, and whether it asserts the same fact in both
// directions. Keyed by CONSTANT NAME so the completeness check below can be
// derived from the source rather than from a second hand-maintained list.
//
// A "false" here is not a shrug — it is a claim that reading this relation
// backwards would state something the author never wrote. RelSupersedes is the
// canonical case: backwards it says the OLD version supersedes the NEW one.
var relTypeSymmetryClassification = map[string]struct {
	value     RelType
	symmetric bool
}{
	"RelCoActivated":      {RelCoActivated, true}, // Hebbian: "these fired together"
	"RelSupports":         {RelSupports, false},   // A supports B ≠ B supports A
	"RelContradicts":      {RelContradicts, true}, // mutual by definition
	"RelDependsOn":        {RelDependsOn, false},  //
	"RelSupersedes":       {RelSupersedes, false}, // the whole point is which is newer
	"RelRelatesTo":        {RelRelatesTo, true},   // "related" is mutual
	"RelIsPartOf":         {RelIsPartOf, false},   //
	"RelCauses":           {RelCauses, false},     //
	"RelPrecededBy":       {RelPrecededBy, false}, //
	"RelFollowedBy":       {RelFollowedBy, false}, //
	"RelCreatedByPerson":  {RelCreatedByPerson, false},
	"RelBelongsToProject": {RelBelongsToProject, false},
	"RelReferences":       {RelReferences, false},
	"RelImplements":       {RelImplements, false},
	"RelBlocks":           {RelBlocks, false},
	"RelResolves":         {RelResolves, false},
	"RelRefines":          {RelRefines, false},
	"RelUserDefined":      {RelUserDefined, false}, // DIRECTIONAL by default
}

// TestRelType_SymmetryCensus requires an explicit symmetry classification for
// every RelType constant DECLARED IN types.go — the declared set is parsed out
// of the source with go/ast, not hand-listed, so a new constant that nobody
// classified fails CI here instead of silently inheriting a default.
//
// This is the SEC-15 method-census shape (`TestAppendMode_MethodCensus`) and
// the same reasoning as SEC-6: the way this class of bug actually happens is
// that someone adds a member and never learns there was a table to update.
//
// #800: six increments each locally guessed a direction convention that was
// never written down, and guessed it backwards.
func TestRelType_SymmetryCensus(t *testing.T) {
	declared := declaredRelTypeConstants(t)
	if len(declared) == 0 {
		t.Fatal("parsed zero RelType constants from types.go — the parser, not the code, is broken")
	}

	for _, name := range declared {
		entry, ok := relTypeSymmetryClassification[name]
		if !ok {
			t.Errorf("RelType constant %s is declared in types.go but has NO symmetry "+
				"classification. Add it to relTypeSymmetryClassification and decide, "+
				"explicitly, whether reading it backwards states something its author "+
				"never wrote (COG-31).", name)
			continue
		}
		if got := entry.value.IsSymmetric(); got != entry.symmetric {
			t.Errorf("%s (0x%04X).IsSymmetric() = %v, want %v",
				name, uint16(entry.value), got, entry.symmetric)
		}
	}

	// The converse: a classification for a constant that no longer exists.
	declaredSet := make(map[string]bool, len(declared))
	for _, n := range declared {
		declaredSet[n] = true
	}
	for name := range relTypeSymmetryClassification {
		if !declaredSet[name] {
			t.Errorf("relTypeSymmetryClassification names %s, which is not declared in types.go", name)
		}
	}
}

// declaredRelTypeConstants parses internal/storage/types.go and returns the
// names of every RelType constant it declares. Parsing the source is the
// point: a hand-maintained mirror list is exactly the drift the census exists
// to prevent.
func declaredRelTypeConstants(t *testing.T) []string {
	t.Helper()
	return relTypeConstantNames(t, "types.go", nil)
}

// relTypeConstBlockAnchor is a member of the RelType const block used to
// locate that block in the AST. Any member would do; RelSupports is picked
// because it is the oldest and least likely to be renamed. If it ever is,
// relTypeConstantNames fails loudly rather than censusing an empty set.
const relTypeConstBlockAnchor = "RelSupports"

// relTypeConstantNames is declaredRelTypeConstants with the source injected so
// the parser itself can be tested against forms types.go does not currently
// use. src is anything go/parser accepts (nil reads filename from disk).
//
// # What it recognises, and what it does not
//
// It collects EVERY name declared in the const block containing
// relTypeConstBlockAnchor, regardless of how that name is typed, plus any
// constant elsewhere in the FILE whose type annotation is the identifier
// `RelType` (parenthesised annotations are unwrapped). So all of these are
// censused:
//
//	RelX RelType = 0x0012   // annotated (the house style), anywhere in the file
//	RelX (RelType) = 0x0012 // parenthesised annotation, anywhere in the file
//	RelX = RelType(0x0012)  // nil Type, CallExpr value — ANCHOR BLOCK ONLY
//	RelX = 0x0012           // untyped, inheriting the block — ANCHOR BLOCK ONLY
//	RelX                    // iota continuation — ANCHOR BLOCK ONLY
//
// Keying off the BLOCK rather than off `vs.Type` is deliberate. The census
// exists to catch someone who adds a member without learning there was a table
// to update (SEC-6/SEC-15) — and that person is exactly the one who will not
// match the house style. A parser that only saw the annotated form let the
// other three through with a green suite. Pinned by
// TestRelTypeConstantNames_CatchesUnannotatedDeclarations.
//
// The residual, stated so the boundary is visible — these forms escape, each
// confirmed against this parser rather than reasoned about:
//
//	// A SECOND const block: only the `RelType`-annotated form is swept there,
//	// so everything the anchor block gets for free is invisible.
//	const ( RelStray = RelType(0x0031); RelIota; RelBare = 0x0032 )
//
//	// ALIAS-annotated. It IS annotated, and the annotation is not the
//	// identifier `RelType`. go/ast alone cannot resolve the alias; only a
//	// type-checked pass (go/types) could.
//	type RelKind = RelType
//	const RelAliased RelKind = 0x0032
//
//	// ANOTHER FILE. This parses types.go and nothing else.
//	// internal/storage/relations_extra.go: const RelSideways RelType = 0x0030
//
// Note that the second and third are ANNOTATED members that still escape, which
// is not what "unannotated" would lead a reader to expect. All are off the path
// today — every member lives in one block in types.go, and the anchor check
// t.Fatals if that block stops existing — but if that changes, move the anchor,
// sweep the package rather than the file, or type-check.
func relTypeConstantNames(t *testing.T, filename string, src any) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", filename, err)
	}

	seen := make(map[string]bool)
	add := func(name string) {
		if name != "_" && !seen[name] {
			seen[name] = true
		}
	}

	anchored := false
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}

		// Is this THE RelType block?
		isAnchorBlock := false
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, n := range vs.Names {
				if n.Name == relTypeConstBlockAnchor {
					isAnchorBlock = true
				}
			}
		}
		if isAnchorBlock {
			anchored = true
		}

		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			// Unwrap `(RelType)` — a legal annotation that parses as a
			// ParenExpr, not an Ident.
			texpr := vs.Type
			for {
				p, ok := texpr.(*ast.ParenExpr)
				if !ok {
					break
				}
				texpr = p.X
			}
			typed := false
			if ident, ok := texpr.(*ast.Ident); ok && ident.Name == "RelType" {
				typed = true
			}
			if !isAnchorBlock && !typed {
				continue
			}
			for _, n := range vs.Names {
				add(n.Name)
			}
		}
	}
	if !anchored {
		t.Fatalf("%s declares no const block containing %s — the census anchor moved or was "+
			"renamed, so the parser, not the code, is what needs fixing",
			filename, relTypeConstBlockAnchor)
	}

	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// TestRelType_BidirectionalForRanking pins the two deliberate divergences
// between the strict predicate and the ranking one.
func TestRelType_BidirectionalForRanking(t *testing.T) {
	// Symmetric types are bidirectional for ranking.
	for _, rt := range []RelType{RelCoActivated, RelRelatesTo, RelContradicts} {
		if !rt.BidirectionalForRanking() {
			t.Errorf("RelType(0x%04X).BidirectionalForRanking() = false, want true", uint16(rt))
		}
	}
	// Directional types are NOT — RelSupersedes above all: reading it backwards
	// is literally "the OLD version supersedes the NEW one".
	for _, rt := range []RelType{RelSupersedes, RelSupports, RelDependsOn, RelCauses, RelRefines} {
		if rt.BidirectionalForRanking() {
			t.Errorf("RelType(0x%04X).BidirectionalForRanking() = true, want false", uint16(rt))
		}
	}
	// The user-defined range is admitted for RANKING ONLY (principle #4:
	// fail open on presentation) but is NOT symmetric for any writer.
	if !RelUserDefined.BidirectionalForRanking() {
		t.Error("RelUserDefined.BidirectionalForRanking() = false, want true")
	}
	if RelUserDefined.IsSymmetric() {
		t.Error("RelUserDefined.IsSymmetric() = true, want false — a writer must never assume it")
	}
	if !RelType(0x9001).BidirectionalForRanking() {
		t.Error("RelType(0x9001) in the user-defined range should be bidirectional for ranking")
	}
	// An unknown value BELOW the user-defined range is directional.
	if RelType(0x0500).BidirectionalForRanking() {
		t.Error("unknown RelType(0x0500) must not be bidirectional for ranking")
	}
}

// ---------------------------------------------------------------------------
// GetRankingNeighbors
// ---------------------------------------------------------------------------

// TestRelTypeConstantNames_CatchesUnannotatedDeclarations guards the census's
// own parser.
//
// TestRelType_SymmetryCensus is only as complete as the set of names it is
// handed. The parser used to require `vs.Type` to be the identifier `RelType`,
// so a member written in any other legal form — `RelMentions =
// RelType(0x0012)`, a ValueSpec with a nil Type and a CallExpr value — was
// invisible, and the census stayed green while an unclassified relation
// shipped. Every constant in types.go today uses the annotated form, so that
// gap was latent; but the census's whole premise (SEC-6/SEC-15) is catching
// the person who adds a member without learning there was a table to update,
// and that person is precisely the one who will not match the house style.
//
// The fixture is synthetic source, not types.go, because the point is to
// exercise forms types.go does not contain.
func TestRelTypeConstantNames_CatchesUnannotatedDeclarations(t *testing.T) {
	const src = `package storage

type RelType uint16

const (
	RelCoActivated RelType = 0x0000
	RelSupports    RelType = 0x0001
	// Not the house style. Nil Type, CallExpr value — invisible to a parser
	// that keys off vs.Type.
	RelMentions = RelType(0x0012)
	// Untyped, inheriting the block. Also invisible to that parser.
	RelWhispers = 0x0013
	_           = 0x0014
)

// A second block, annotated: found by the type sweep, not the anchor.
const RelStrayTyped RelType = 0x0015

// Annotated inside parentheses. Legal Go, an *ast.ParenExpr rather than an
// *ast.Ident, and outside the anchor block — so the type sweep must unwrap it.
const RelParenTyped (RelType) = 0x0016

// Not a RelType at all, and in its own block: must NOT be collected.
const someUnrelatedConst = 7
`

	got := relTypeConstantNames(t, "synthetic_types.go", src)
	want := []string{
		"RelCoActivated",
		"RelMentions",
		"RelParenTyped",
		"RelStrayTyped",
		"RelSupports",
		"RelWhispers",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("relTypeConstantNames() = %v, want %v\n"+
			"The census is only as complete as this list. A RelType member the parser "+
			"cannot see is a member nobody is forced to classify (COG-31).", got, want)
	}
}
