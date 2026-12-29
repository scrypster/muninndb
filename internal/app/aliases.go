package app

import (
	"fmt"
	"slices"
	"strings"

	"github.com/scrypster/muninndb/internal/storage"
)

type StringAliasResult struct {
	Value string
	Found bool
	Notes []string
}

func ResolveStringAlias(args map[string]any, canonical, legacy string) (StringAliasResult, error) {
	canonVal, hasCanon, err := optionalStringArg(args, canonical)
	if err != nil {
		return StringAliasResult{}, err
	}
	legacyVal, hasLegacy, err := optionalStringArg(args, legacy)
	if err != nil {
		return StringAliasResult{}, err
	}

	switch {
	case hasCanon && hasLegacy:
		if canonVal != legacyVal {
			return StringAliasResult{}, InvalidArgument(FormatConflictMessage(canonical, legacy), canonical, legacy)
		}
		return StringAliasResult{
			Value: canonVal,
			Found: true,
			Notes: []string{fmt.Sprintf("accepted deprecated alias `%s` alongside `%s`; use `%s` only", legacy, canonical, canonical)},
		}, nil
	case hasCanon:
		return StringAliasResult{Value: canonVal, Found: true}, nil
	case hasLegacy:
		return StringAliasResult{
			Value: legacyVal,
			Found: true,
			Notes: []string{fmt.Sprintf("accepted `%s` as `%s` (deprecated alias; use `%s`)", legacy, canonical, canonical)},
		}, nil
	default:
		return StringAliasResult{}, nil
	}
}

func canonicalizeRelation(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func ResolveEntityPredicateAlias(args map[string]any) (StringAliasResult, error) {
	canonRaw, hasCanon, err := optionalStringArg(args, "relation")
	if err != nil {
		return StringAliasResult{}, err
	}
	legacyRaw, hasLegacy, err := optionalStringArg(args, "rel_type")
	if err != nil {
		return StringAliasResult{}, err
	}
	canonVal := strings.TrimSpace(canonRaw)
	legacyVal := strings.TrimSpace(legacyRaw)
	hasCanon = hasCanon && canonVal != ""
	hasLegacy = hasLegacy && legacyVal != ""

	switch {
	case hasCanon && hasLegacy:
		if canonVal != legacyVal {
			return StringAliasResult{}, InvalidArgument(FormatConflictMessage("relation", "rel_type"), "relation", "rel_type")
		}
		return StringAliasResult{
			Value: canonVal,
			Found: true,
			Notes: []string{"accepted deprecated alias `rel_type` alongside `relation`; use `relation` only"},
		}, nil
	case hasCanon:
		return StringAliasResult{Value: canonVal, Found: true}, nil
	case hasLegacy:
		return StringAliasResult{
			Value: legacyVal,
			Found: true,
			Notes: []string{"accepted `rel_type` as `relation` (deprecated alias; use `relation`)"},
		}, nil
	default:
		return StringAliasResult{}, nil
	}
}

func ResolveRelationAlias(args map[string]any) (StringAliasResult, error) {
	canonRaw, hasCanon, err := optionalStringArg(args, "relation")
	if err != nil {
		return StringAliasResult{}, err
	}
	legacyRaw, hasLegacy, err := optionalStringArg(args, "rel_type")
	if err != nil {
		return StringAliasResult{}, err
	}
	canonVal := canonicalizeRelation(canonRaw)
	legacyVal := canonicalizeRelation(legacyRaw)
	hasCanon = hasCanon && canonVal != ""
	hasLegacy = hasLegacy && legacyVal != ""

	switch {
	case hasCanon && hasLegacy:
		if canonVal != legacyVal {
			return StringAliasResult{}, InvalidArgument(FormatConflictMessage("relation", "rel_type"), "relation", "rel_type")
		}
		return StringAliasResult{
			Value: canonVal,
			Found: true,
			Notes: []string{"accepted deprecated alias `rel_type` alongside `relation`; use `relation` only"},
		}, nil
	case hasCanon:
		return StringAliasResult{Value: canonVal, Found: true}, nil
	case hasLegacy:
		return StringAliasResult{
			Value: legacyVal,
			Found: true,
			Notes: []string{"accepted `rel_type` as `relation` (deprecated alias; use `relation`)"},
		}, nil
	default:
		return StringAliasResult{}, nil
	}
}

func ResolveNewContentAlias(args map[string]any) (StringAliasResult, error) {
	return ResolveStringAlias(args, "new_content", "content")
}

func ResolveNewContentStrings(newContent, content string) (StringAliasResult, error) {
	switch {
	case newContent != "" && content != "":
		if newContent != content {
			return StringAliasResult{}, InvalidArgument(FormatConflictMessage("new_content", "content"), "new_content", "content")
		}
		return StringAliasResult{
			Value: newContent,
			Found: true,
			Notes: []string{"accepted deprecated alias `content` alongside `new_content`; use `new_content` only"},
		}, nil
	case newContent != "":
		return StringAliasResult{Value: newContent, Found: true}, nil
	case content != "":
		return StringAliasResult{
			Value: content,
			Found: true,
			Notes: []string{"accepted `content` as `new_content` (deprecated alias; use `new_content`)"},
		}, nil
	default:
		return StringAliasResult{}, nil
	}
}

type RelationsAliasResult struct {
	Values []string
	Found  bool
	Notes  []string
}

func ResolveRelationsAlias(args map[string]any) (RelationsAliasResult, error) {
	type candidate struct {
		field  string
		values []string
	}
	var present []candidate

	for _, plural := range []string{"relations", "rel_types"} {
		vals, ok, err := optionalStringSliceArg(args, plural)
		if err != nil {
			return RelationsAliasResult{}, err
		}
		if ok {
			present = append(present, candidate{field: plural, values: vals})
		}
	}
	for _, singular := range []string{"relation", "rel_type"} {
		val, ok, err := optionalStringArg(args, singular)
		if err != nil {
			return RelationsAliasResult{}, err
		}
		if ok {
			present = append(present, candidate{field: singular, values: []string{val}})
		}
	}

	if len(present) == 0 {
		return RelationsAliasResult{}, nil
	}

	base := present[0]
	baseNorm := normalizeRelationSet(base.values)
	for _, other := range present[1:] {
		if !slices.Equal(baseNorm, normalizeRelationSet(other.values)) {
			return RelationsAliasResult{}, InvalidArgument(
				FormatConflictMessage(base.field, other.field),
				base.field, other.field,
			)
		}
	}

	var notes []string
	for _, c := range present {
		if c.field != "relations" {
			notes = append(notes, fmt.Sprintf("accepted `%s` as `relations` (deprecated alias; use `relations`)", c.field))
		}
	}
	canonValues := make([]string, 0, len(base.values))
	for _, v := range base.values {
		if norm := canonicalizeRelation(v); norm != "" {
			canonValues = append(canonValues, norm)
		}
	}
	return RelationsAliasResult{
		Values: canonValues,
		Found:  true,
		Notes:  notes,
	}, nil
}

func ResolveInlineRelationStrings(relation, relType string) (StringAliasResult, error) {
	canonVal := canonicalizeRelation(relation)
	legacyVal := canonicalizeRelation(relType)
	switch {
	case canonVal != "" && legacyVal != "":
		if canonVal != legacyVal {
			return StringAliasResult{}, InvalidArgument(FormatConflictMessage("relation", "rel_type"), "relation", "rel_type")
		}
		return StringAliasResult{
			Value: canonVal,
			Found: true,
			Notes: []string{"accepted deprecated alias `rel_type` alongside `relation`; use `relation` only"},
		}, nil
	case canonVal != "":
		return StringAliasResult{Value: canonVal, Found: true}, nil
	case legacyVal != "":
		return StringAliasResult{
			Value: legacyVal,
			Found: true,
			Notes: []string{"accepted `rel_type` as `relation` (deprecated alias; use `relation`)"},
		}, nil
	default:
		return StringAliasResult{}, nil
	}
}

func ResolveRESTLinkRelation(relationStr string, relTypeRaw any) (uint16, bool, []string, error) {
	trimmedRelation := canonicalizeRelation(relationStr)
	hasRelation := trimmedRelation != ""
	hasRelType := relTypeRaw != nil

	var relFromRelation uint16
	var knownRelation bool
	if hasRelation {
		rt, known := storage.LookupRelType(trimmedRelation)
		relFromRelation = uint16(rt)
		knownRelation = known
	}

	var relFromRelType uint16
	var knownRelType bool
	var relTypeStr string
	relTypeIsString := false
	if hasRelType {
		switch v := relTypeRaw.(type) {
		case float64:
			if v < 0 || v != float64(uint16(v)) {
				return 0, false, nil, InvalidArgument("invalid 'rel_type': must be an unsigned integer or relation name", "rel_type")
			}
			relFromRelType = uint16(v)
			knownRelType = true
		case int:
			if v < 0 || v > 0xFFFF {
				return 0, false, nil, InvalidArgument("invalid 'rel_type': out of range", "rel_type")
			}
			relFromRelType = uint16(v)
			knownRelType = true
		case uint16:
			relFromRelType = v
			knownRelType = true
		case string:
			trimmed := canonicalizeRelation(v)
			if trimmed == "" {
				hasRelType = false
			} else {
				relTypeIsString = true
				relTypeStr = trimmed
				rt, known := storage.LookupRelType(trimmed)
				relFromRelType = uint16(rt)
				knownRelType = known
			}
		default:
			return 0, false, nil, InvalidArgument("invalid 'rel_type': must be an integer or relation name", "rel_type")
		}
	}

	switch {
	case hasRelation && hasRelType:
		if relTypeIsString {
			if trimmedRelation != relTypeStr {
				return 0, false, nil, InvalidArgument(FormatConflictMessage("relation", "rel_type"), "relation", "rel_type")
			}
		} else if !knownRelation || relFromRelation != relFromRelType {
			return 0, false, nil, InvalidArgument(FormatConflictMessage("relation", "rel_type"), "relation", "rel_type")
		}
		return relFromRelation, knownRelation, []string{"accepted deprecated alias `rel_type` alongside `relation`; use `relation` only"}, nil
	case hasRelation:
		return relFromRelation, knownRelation, nil, nil
	case hasRelType:
		return relFromRelType, knownRelType, []string{"accepted `rel_type` as `relation` (deprecated alias; use `relation`)"}, nil
	default:
		return 0, false, nil, nil
	}
}

func optionalStringArg(args map[string]any, key string) (string, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", false, InvalidArgument(fmt.Sprintf("invalid params: %q must be a string", key), key)
	}
	if s == "" {
		return "", false, nil
	}
	return s, true, nil
}

func optionalStringSliceArg(args map[string]any, key string) ([]string, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, false, nil
	}
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if strings.TrimSpace(item) != "" {
				out = append(out, strings.TrimSpace(item))
			}
		}
		return out, true, nil
	case []any:
		out := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, false, InvalidArgument(fmt.Sprintf("invalid params: %s[%d] must be a string", key, i), key)
			}
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out, true, nil
	default:
		return nil, false, InvalidArgument(fmt.Sprintf("invalid params: %q must be an array of strings", key), key)
	}
}

func normalizeRelationSet(vals []string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		trimmed := strings.ToLower(strings.TrimSpace(v))
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
