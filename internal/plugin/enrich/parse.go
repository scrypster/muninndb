package enrich

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"

	"github.com/scrypster/muninndb/internal/plugin"
)

var knownEntityTypes = map[string]bool{
	"person":       true,
	"organization": true,
	"project":      true,
	"tool":         true,
	"framework":    true,
	"language":     true,
	"database":     true,
	"service":      true,
	"technology":   true,
	"location":     true,
	"concept":      true,
	"product":      true,
	"event":        true,
	"other":        true,
}

var publicMemoryTypeSet = map[string]bool{
	"fact":        true,
	"decision":    true,
	"observation": true,
	"preference":  true,
	"issue":       true,
	"task":        true,
	"procedure":   true,
	"event":       true,
	"goal":        true,
	"constraint":  true,
	"identity":    true,
	"reference":   true,
}

func extractJSON(s string) string {
	s = strings.TrimSpace(s)

	if strings.HasPrefix(s, "```json") && strings.HasSuffix(s, "```") {
		inner := s[len("```json") : len(s)-len("```")]
		if !strings.Contains(inner, "```") {
			s = strings.TrimSpace(inner)
		}
	} else if strings.HasPrefix(s, "```") && strings.HasSuffix(s, "```") && len(s) >= 6 {
		inner := s[len("```") : len(s)-len("```")]
		if !strings.Contains(inner, "```") {
			s = strings.TrimSpace(inner)
		}
	}

	start := strings.IndexAny(s, "[{")
	if start < 0 {
		return s
	}
	if start > 0 && isLeadingJSONValuePrefix(s[:start]) {
		return s
	}
	return strings.TrimSpace(s[start:])
}

func isLeadingJSONValuePrefix(prefix string) bool {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(prefix))
	dec.UseNumber()
	count := 0
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return count > 0
		}
		if err != nil {
			return false
		}
		count++
	}
}

func looksLikeTruncatedJSON(raw string) bool {
	s := strings.TrimSpace(extractJSON(raw))
	if s == "" {
		return false
	}
	if s[0] != '{' && s[0] != '[' {
		return false
	}
	return !json.Valid([]byte(s))
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON token")
	}
	return nil
}

func decodeStrictExactObject(data []byte, requiredKeys ...string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, &json.UnmarshalTypeError{Value: fmt.Sprintf("%T", tok)}
	}
	allowed := make(map[string]struct{}, len(requiredKeys))
	for _, k := range requiredKeys {
		allowed[k] = struct{}{}
	}
	fields := make(map[string]json.RawMessage, len(requiredKeys))
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected JSON object key")
		}
		if _, ok := allowed[key]; !ok {
			return nil, fmt.Errorf("unknown field %q", key)
		}
		if _, dup := fields[key]; dup {
			return nil, fmt.Errorf("duplicate field %q", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		fields[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, errors.New("expected closing brace")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected trailing JSON token")
	}
	for _, k := range requiredKeys {
		if _, ok := fields[k]; !ok {
			return nil, fmt.Errorf("missing required field %q", k)
		}
	}
	return fields, nil
}

func decodeStrictField[T any](field string, raw json.RawMessage) (T, error) {
	var zero T
	if isJSONNull(raw) {
		return zero, &json.UnmarshalTypeError{Value: "null", Field: field}
	}
	var val T
	if err := decodeStrictJSON(raw, &val); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			if typeErr.Field == "" {
				typeErr.Field = field
			}
			return zero, typeErr
		}
		return zero, err
	}
	return val, nil
}

func decodeStrictStringSlice(field string, raw json.RawMessage) ([]string, error) {
	if isJSONNull(raw) {
		return nil, &json.UnmarshalTypeError{Value: "null", Field: field}
	}
	var rawElems []json.RawMessage
	if err := decodeStrictJSON(raw, &rawElems); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			if typeErr.Field == "" {
				typeErr.Field = field
			}
			return nil, typeErr
		}
		return nil, err
	}
	if rawElems == nil {
		return nil, &json.UnmarshalTypeError{Value: "null", Field: field}
	}
	out := make([]string, 0, len(rawElems))
	for _, elem := range rawElems {
		if isJSONNull(elem) {
			return nil, &json.UnmarshalTypeError{Value: "null", Field: field}
		}
		var s string
		if err := decodeStrictJSON(elem, &s); err != nil {
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) {
				if typeErr.Field == "" {
					typeErr.Field = field
				}
				return nil, typeErr
			}
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func isEmptyJSONObject(jsonStr string) bool {
	var m map[string]json.RawMessage
	if err := decodeStrictJSON([]byte(jsonStr), &m); err != nil {
		return false
	}
	return m != nil && len(m) == 0
}

func isJSONNull(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func ParseEntityResponse(raw string) ([]plugin.ExtractedEntity, error) {
	raw = strings.TrimSpace(raw)
	n := len(raw)
	jsonStr := extractJSON(raw)

	var rawItems []json.RawMessage
	if strings.HasPrefix(jsonStr, "[") {
		if err := decodeStrictJSON([]byte(jsonStr), &rawItems); err != nil {
			return nil, newParseError("entities", n, err)
		}
		if rawItems == nil {
			return nil, newParseError("entities", n, errors.New("entities array is null"))
		}
	} else {
		fields, err := decodeStrictExactObject([]byte(jsonStr), "entities")
		if err != nil {
			return nil, newParseError("entities", n, err)
		}
		if isJSONNull(fields["entities"]) {
			return nil, newParseError("entities", n, errors.New("missing or null entities array"))
		}
		if err := decodeStrictJSON(fields["entities"], &rawItems); err != nil {
			return nil, newParseError("entities", n, err)
		}
		if rawItems == nil {
			return nil, newParseError("entities", n, errors.New("entities array is null"))
		}
	}

	entities := make([]plugin.ExtractedEntity, 0, len(rawItems))
	for _, rawItem := range rawItems {
		if isJSONNull(rawItem) {
			return nil, newParseError("entities", n, errors.New("null entity item"))
		}
		itemFields, err := decodeStrictExactObject(rawItem, "name", "type", "confidence")
		if err != nil {
			return nil, newParseError("entities", n, err)
		}
		rawName, err := decodeStrictField[string]("name", itemFields["name"])
		if err != nil {
			return nil, newParseError("entities", n, err)
		}
		rawType, err := decodeStrictField[string]("type", itemFields["type"])
		if err != nil {
			return nil, newParseError("entities", n, err)
		}
		rawConf, err := decodeStrictField[float32]("confidence", itemFields["confidence"])
		if err != nil {
			return nil, newParseError("entities", n, err)
		}
		name := strings.TrimSpace(rawName)
		if name == "" {
			return nil, newParseError("entities", n, errors.New("entity name is empty"))
		}
		conf := float64(rawConf)
		if math.IsNaN(conf) || math.IsInf(conf, 0) || conf < 0.0 || conf > 1.0 {
			return nil, newParseError("entities", n, errors.New("entity confidence out of range"))
		}
		entities = append(entities, plugin.ExtractedEntity{
			Name:       name,
			Type:       rawType,
			Confidence: rawConf,
		})
	}
	validated, err := validateAndDedupeEntitiesStrict(entities)
	if err != nil {
		return nil, newParseError("entities", n, err)
	}
	return validated, nil
}

func ParseRelationshipResponse(raw string) ([]plugin.ExtractedRelation, error) {
	raw = strings.TrimSpace(raw)
	n := len(raw)
	jsonStr := extractJSON(raw)

	var rawItems []json.RawMessage
	if strings.HasPrefix(jsonStr, "[") {
		if err := decodeStrictJSON([]byte(jsonStr), &rawItems); err != nil {
			return nil, newParseError("relationships", n, err)
		}
		if rawItems == nil {
			return nil, newParseError("relationships", n, errors.New("relationships array is null"))
		}
	} else {
		fields, err := decodeStrictExactObject([]byte(jsonStr), "relationships")
		if err != nil {
			return nil, newParseError("relationships", n, err)
		}
		if isJSONNull(fields["relationships"]) {
			return nil, newParseError("relationships", n, errors.New("missing or null relationships array"))
		}
		if err := decodeStrictJSON(fields["relationships"], &rawItems); err != nil {
			return nil, newParseError("relationships", n, err)
		}
		if rawItems == nil {
			return nil, newParseError("relationships", n, errors.New("relationships array is null"))
		}
	}

	result := make([]plugin.ExtractedRelation, 0, len(rawItems))
	for _, rawItem := range rawItems {
		if isJSONNull(rawItem) {
			return nil, newParseError("relationships", n, errors.New("null relationship item"))
		}
		itemFields, err := decodeStrictExactObject(rawItem, "from", "to", "type", "weight")
		if err != nil {
			return nil, newParseError("relationships", n, err)
		}
		rawFrom, err := decodeStrictField[string]("from", itemFields["from"])
		if err != nil {
			return nil, newParseError("relationships", n, err)
		}
		rawTo, err := decodeStrictField[string]("to", itemFields["to"])
		if err != nil {
			return nil, newParseError("relationships", n, err)
		}
		rawType, err := decodeStrictField[string]("type", itemFields["type"])
		if err != nil {
			return nil, newParseError("relationships", n, err)
		}
		rawWeight, err := decodeStrictField[float32]("weight", itemFields["weight"])
		if err != nil {
			return nil, newParseError("relationships", n, err)
		}
		from := strings.TrimSpace(rawFrom)
		to := strings.TrimSpace(rawTo)
		relType := strings.TrimSpace(rawType)
		if from == "" || to == "" || relType == "" {
			return nil, newParseError("relationships", n, errors.New("relationship contains empty required string"))
		}
		w := float64(rawWeight)
		if math.IsNaN(w) || math.IsInf(w, 0) || w < 0.0 || w > 1.0 {
			return nil, newParseError("relationships", n, errors.New("relationship weight out of range"))
		}
		result = append(result, plugin.ExtractedRelation{
			FromEntity: from,
			ToEntity:   to,
			RelType:    relType,
			Weight:     rawWeight,
		})
	}
	return validateRelationships(result), nil
}

func ParseClassificationResponse(raw string) (memType, typeLabel, category, subcategory string, tags []string, err error) {
	raw = strings.TrimSpace(raw)
	n := len(raw)
	jsonStr := extractJSON(raw)

	if isEmptyJSONObject(jsonStr) {
		return "", "", "", "", nil, emptyResultError("classification", n)
	}

	fields, err := decodeStrictExactObject([]byte(jsonStr), "memory_type", "type_label", "category", "subcategory", "tags")
	if err != nil {
		return "", "", "", "", nil, newParseError("classification", n, err)
	}
	rawMemoryType, err := decodeStrictField[string]("memory_type", fields["memory_type"])
	if err != nil {
		return "", "", "", "", nil, newParseError("classification", n, err)
	}
	rawTypeLabel, err := decodeStrictField[string]("type_label", fields["type_label"])
	if err != nil {
		return "", "", "", "", nil, newParseError("classification", n, err)
	}
	rawCategory, err := decodeStrictField[string]("category", fields["category"])
	if err != nil {
		return "", "", "", "", nil, newParseError("classification", n, err)
	}
	rawSubcategory, err := decodeStrictField[string]("subcategory", fields["subcategory"])
	if err != nil {
		return "", "", "", "", nil, newParseError("classification", n, err)
	}
	rawTags, err := decodeStrictStringSlice("tags", fields["tags"])
	if err != nil {
		return "", "", "", "", nil, newParseError("classification", n, err)
	}

	mt := strings.ToLower(strings.TrimSpace(rawMemoryType))
	tl := strings.TrimSpace(rawTypeLabel)
	cat := strings.TrimSpace(rawCategory)
	sub := strings.TrimSpace(rawSubcategory)

	if mt == "" {
		return "", "", "", "", nil, newParseError("classification", n, errors.New("missing required memory_type"))
	}
	if !publicMemoryTypeSet[mt] {
		return "", "", "", "", nil, newParseError("classification", n, fmt.Errorf("unsupported memory_type %q", mt))
	}

	var cleaned []string
	if len(rawTags) > 0 {
		seen := make(map[string]struct{}, len(rawTags))
		cleaned = make([]string, 0, minInt(len(rawTags), MaxClassifyTags))
		for _, tag := range rawTags {
			tag = strings.TrimSpace(tag)
			if tag == "" {
				continue
			}
			if _, dup := seen[tag]; dup {
				continue
			}
			seen[tag] = struct{}{}
			cleaned = append(cleaned, tag)
			if len(cleaned) >= MaxClassifyTags {
				break
			}
		}
	}

	return mt, tl, cat, sub, cleaned, nil
}

func ParseSummarizeResponse(raw string) (summary string, keyPoints []string, err error) {
	raw = strings.TrimSpace(raw)
	n := len(raw)
	jsonStr := extractJSON(raw)

	if isEmptyJSONObject(jsonStr) {
		return "", nil, emptyResultError("summary", n)
	}

	fields, err := decodeStrictExactObject([]byte(jsonStr), "summary", "key_points")
	if err != nil {
		return "", nil, newParseError("summary", n, err)
	}
	rawSummary, err := decodeStrictField[string]("summary", fields["summary"])
	if err != nil {
		return "", nil, newParseError("summary", n, err)
	}
	rawKeyPoints, err := decodeStrictStringSlice("key_points", fields["key_points"])
	if err != nil {
		return "", nil, newParseError("summary", n, err)
	}
	summary = truncateUTF8(strings.TrimSpace(rawSummary), MaxSummaryBytes)
	if summary == "" {
		return "", nil, newParseError("summary", n, errors.New("missing required summary"))
	}

	if len(rawKeyPoints) > 0 {
		cleaned := make([]string, 0, minInt(len(rawKeyPoints), MaxKeyPoints))
		for _, kp := range rawKeyPoints {
			kp = truncateUTF8(strings.TrimSpace(kp), MaxKeyPointBytes)
			if kp == "" {
				continue
			}
			cleaned = append(cleaned, kp)
			if len(cleaned) >= MaxKeyPoints {
				break
			}
		}
		keyPoints = cleaned
	}

	return summary, keyPoints, nil
}

func validateAndDedupeEntitiesStrict(entities []plugin.ExtractedEntity) ([]plugin.ExtractedEntity, error) {
	seen := make(map[string]plugin.ExtractedEntity)

	for _, e := range entities {
		e.Name = strings.TrimSpace(e.Name)
		if e.Name == "" {
			continue
		}

		normType, ok := normalizeEntityType(e.Type)
		if !ok {
			return nil, fmt.Errorf("unsupported entity type %q for entity %q", e.Type, e.Name)
		}
		e.Type = normType

		if e.Confidence < 0.0 {
			e.Confidence = 0.0
		} else if e.Confidence > 1.0 {
			e.Confidence = 1.0
		}

		if existing, ok := seen[e.Name]; ok {
			if e.Confidence > existing.Confidence {
				seen[e.Name] = e
			}
		} else {
			seen[e.Name] = e
		}
	}

	result := make([]plugin.ExtractedEntity, 0, len(seen))
	for _, e := range seen {
		result = append(result, e)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Confidence != result[j].Confidence {
			return result[i].Confidence > result[j].Confidence
		}
		return result[i].Name < result[j].Name
	})
	if len(result) > MaxEntitiesPerStage {
		result = result[:MaxEntitiesPerStage]
	}

	return result, nil
}

func validateAndDedupeEntities(entities []plugin.ExtractedEntity) []plugin.ExtractedEntity {
	res, err := validateAndDedupeEntitiesStrict(entities)
	if err != nil {
		return nil
	}
	return res
}

func normalizeEntityType(t string) (string, bool) {
	t = strings.ToLower(strings.TrimSpace(t))
	if knownEntityTypes[t] {
		return t, true
	}
	return "", false
}

func validateRelationships(rels []plugin.ExtractedRelation) []plugin.ExtractedRelation {
	result := make([]plugin.ExtractedRelation, 0, minInt(len(rels), MaxRelationshipsPerStage))

	for _, r := range rels {
		r.FromEntity = strings.TrimSpace(r.FromEntity)
		r.ToEntity = strings.TrimSpace(r.ToEntity)
		r.RelType = strings.TrimSpace(r.RelType)

		if r.FromEntity == "" || r.ToEntity == "" || r.RelType == "" {
			continue
		}

		if r.Weight < 0.0 {
			r.Weight = 0.0
		} else if r.Weight > 1.0 {
			r.Weight = 1.0
		}

		result = append(result, r)
		if len(result) >= MaxRelationshipsPerStage {
			break
		}
	}

	return result
}

func filterRelationshipsByEntities(rels []plugin.ExtractedRelation, entities []plugin.ExtractedEntity) []plugin.ExtractedRelation {
	if len(rels) == 0 || len(entities) == 0 {
		return []plugin.ExtractedRelation{}
	}
	accepted := make(map[string]string, len(entities))
	for _, e := range entities {
		name := strings.TrimSpace(e.Name)
		if name != "" {
			accepted[strings.ToLower(name)] = name
		}
	}
	filtered := make([]plugin.ExtractedRelation, 0, minInt(len(rels), MaxRelationshipsPerStage))
	for _, r := range rels {
		fromCanon, okFrom := accepted[strings.ToLower(strings.TrimSpace(r.FromEntity))]
		toCanon, okTo := accepted[strings.ToLower(strings.TrimSpace(r.ToEntity))]
		if !okFrom || !okTo {
			continue
		}
		r.FromEntity = fromCanon
		r.ToEntity = toCanon
		filtered = append(filtered, r)
		if len(filtered) >= MaxRelationshipsPerStage {
			break
		}
	}
	return filtered
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
