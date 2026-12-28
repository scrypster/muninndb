package storage

import (
	"slices"
	"testing"
)

func TestNamedRelationshipCodes(t *testing.T) {
	names := []string{
		"supports",
		"contradicts",
		"depends_on",
		"supersedes",
		"relates_to",
		"is_part_of",
		"causes",
		"preceded_by",
		"followed_by",
		"created_by_person",
		"belongs_to_project",
		"references",
		"implements",
		"blocks",
		"resolves",
		"refines",
	}
	for i, name := range names {
		code, ok := LookupRelType(name)
		if !ok || code != RelType(i+1) || code.Name() != name {
			t.Errorf("%q maps to code %d (%q), ok=%v, want %d", name, code, code.Name(), ok, i+1)
		}
	}
	slices.Sort(names)
	if got := RelationNames(); !slices.Equal(got, names) {
		t.Errorf("advertised names %v, want %v", got, names)
	}
	for _, name := range []string{"", "superseded_by", "SUPPORTS", "user_defined"} {
		if code, ok := LookupRelType(name); ok || code != RelRelatesTo {
			t.Errorf("%q mapped to %d, ok=%v, want unrecognised relates_to", name, code, ok)
		}
	}
	for _, code := range []RelType{RelCoActivated, 17, RelUserDefined, 65535} {
		if code.Name() != "" {
			t.Errorf("unexpected name for %d: %q", code, code.Name())
		}
	}
}
