package storage

import (
	"fmt"
	"maps"
	"slices"
)

var relationNames = [...]string{
	RelSupports:         "supports",
	RelContradicts:      "contradicts",
	RelDependsOn:        "depends_on",
	RelSupersedes:       "supersedes",
	RelRelatesTo:        "relates_to",
	RelIsPartOf:         "is_part_of",
	RelCauses:           "causes",
	RelPrecededBy:       "preceded_by",
	RelFollowedBy:       "followed_by",
	RelCreatedByPerson:  "created_by_person",
	RelBelongsToProject: "belongs_to_project",
	RelReferences:       "references",
	RelImplements:       "implements",
	RelBlocks:           "blocks",
	RelResolves:         "resolves",
	RelRefines:          "refines",
}

var relationTypes = func() map[string]RelType {
	types := make(map[string]RelType, len(relationNames)-1)
	for code, name := range relationNames {
		if name != "" {
			types[name] = RelType(code)
		}
	}
	return types
}()

func (r RelType) Name() string {
	if int(r) >= len(relationNames) {
		return ""
	}
	return relationNames[r]
}

func (r RelType) Label() string {
	if name := r.Name(); name != "" {
		return name
	}
	return fmt.Sprintf("relation type %d", r)
}

func LookupRelType(name string) (RelType, bool) {
	if r, ok := relationTypes[name]; ok {
		return r, true
	}
	return RelRelatesTo, false
}

func RelationNames() []string {
	return slices.Sorted(maps.Keys(relationTypes))
}
