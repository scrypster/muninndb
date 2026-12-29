package enrich

import (
	"context"
	"strings"
	"unicode/utf8"
)

type FinishReason string

const (
	FinishReasonStop    FinishReason = "stop"
	FinishReasonLength  FinishReason = "length"
	FinishReasonRefusal FinishReason = "refusal"
	FinishReasonTool    FinishReason = "tool"
	FinishReasonUnknown FinishReason = "unknown"
)

const (
	MaxEntitiesPerStage      = 32
	MaxRelationshipsPerStage = 48
	MaxClassifyTags          = 16
	MaxSummaryBytes          = 2048
	MaxKeyPoints             = 5
	MaxKeyPointBytes         = 512

	TokensEntitiesV1      = 2048
	TokensRelationshipsV1 = 3072
	TokensClassifyV1      = 512
	TokensSummaryV1       = 1024
	MaxRetryOutputTokens  = 8192
	MaxCallsPerStage      = 8
	SplitTextThreshold    = 2048
)

type StageSchema struct {
	Name        string
	ToolName    string
	Description string
	MaxTokens   int
	JSONSchema  map[string]any
}

type CompletionRequest struct {
	System      string
	User        string
	MaxTokens   int
	Schema      *StageSchema
	ConsumeCall func() error
}

func SchemaForStage(stage string) *StageSchema {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "entities":
		return SchemaEntitiesV1
	case "relationships":
		return SchemaRelationshipsV1
	case "classification", "classify":
		return SchemaClassifyV1
	case "summary", "summarize":
		return SchemaSummaryV1
	default:
		return SchemaSummaryV1
	}
}

type CompletionResponse struct {
	Content      string
	FinishReason FinishReason
}

type StructuredLLMProvider interface {
	LLMProvider
	CompleteStructured(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
}

var knownEntityTypeEnum = []string{
	"person",
	"organization",
	"project",
	"tool",
	"framework",
	"language",
	"database",
	"service",
	"technology",
	"location",
	"concept",
	"product",
	"event",
	"other",
}

var publicMemoryTypeEnum = []string{
	"fact",
	"decision",
	"observation",
	"preference",
	"issue",
	"task",
	"procedure",
	"event",
	"goal",
	"constraint",
	"identity",
	"reference",
}

var (
	SchemaEntitiesV1 = &StageSchema{
		Name:        "entities.v1",
		ToolName:    "extract_entities",
		Description: "Extract up to 32 named entities with known entity type and confidence in [0,1].",
		MaxTokens:   TokensEntitiesV1,
		JSONSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"entities"},
			"properties": map[string]any{
				"entities": map[string]any{
					"type":     "array",
					"maxItems": MaxEntitiesPerStage,
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"name", "type", "confidence"},
						"properties": map[string]any{
							"name": map[string]any{"type": "string"},
							"type": map[string]any{
								"type": "string",
								"enum": knownEntityTypeEnum,
							},
							"confidence": map[string]any{
								"type":    "number",
								"minimum": 0,
								"maximum": 1,
							},
						},
					},
				},
			},
		},
	}

	SchemaRelationshipsV1 = &StageSchema{
		Name:        "relationships.v1",
		ToolName:    "extract_relationships",
		Description: "Extract up to 48 relationships between accepted entities.",
		MaxTokens:   TokensRelationshipsV1,
		JSONSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"relationships"},
			"properties": map[string]any{
				"relationships": map[string]any{
					"type":     "array",
					"maxItems": MaxRelationshipsPerStage,
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"from", "to", "type", "weight"},
						"properties": map[string]any{
							"from": map[string]any{"type": "string"},
							"to":   map[string]any{"type": "string"},
							"type": map[string]any{"type": "string"},
							"weight": map[string]any{
								"type":    "number",
								"minimum": 0,
								"maximum": 1,
							},
						},
					},
				},
			},
		},
	}

	SchemaClassifyV1 = &StageSchema{
		Name:        "classify.v1",
		ToolName:    "classify_memory",
		Description: "Classify memory into public memory_type, type_label, category, subcategory, and up to 16 tags.",
		MaxTokens:   TokensClassifyV1,
		JSONSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"memory_type", "type_label", "category", "subcategory", "tags"},
			"properties": map[string]any{
				"memory_type": map[string]any{
					"type": "string",
					"enum": publicMemoryTypeEnum,
				},
				"type_label":  map[string]any{"type": "string"},
				"category":    map[string]any{"type": "string"},
				"subcategory": map[string]any{"type": "string"},
				"tags": map[string]any{
					"type":     "array",
					"maxItems": MaxClassifyTags,
					"items":    map[string]any{"type": "string"},
				},
			},
		},
	}

	SchemaSummaryV1 = &StageSchema{
		Name:        "summary.v1",
		ToolName:    "summarize_memory",
		Description: "Produce a concise summary (<=2048B) and up to 5 key points (<=512B each).",
		MaxTokens:   TokensSummaryV1,
		JSONSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"summary", "key_points"},
			"properties": map[string]any{
				"summary": map[string]any{"type": "string"},
				"key_points": map[string]any{
					"type":     "array",
					"maxItems": MaxKeyPoints,
					"items":    map[string]any{"type": "string"},
				},
			},
		},
	}
)

func googleResponseSchema(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		switch k {
		case "additionalProperties", "minimum", "maximum", "maxItems", "minItems":
			continue
		case "properties":
			if props, ok := v.(map[string]any); ok {
				cleaned := make(map[string]any, len(props))
				for pk, pv := range props {
					if sub, ok := pv.(map[string]any); ok {
						cleaned[pk] = googleResponseSchema(sub)
					} else {
						cleaned[pk] = pv
					}
				}
				out[k] = cleaned
			}
		case "items":
			if sub, ok := v.(map[string]any); ok {
				out[k] = googleResponseSchema(sub)
			} else {
				out[k] = v
			}
		default:
			out[k] = v
		}
	}
	return out
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func splitSentences(text string, maxChunkBytes int, maxChunks int) []string {
	text = strings.TrimSpace(text)
	if text == "" || maxChunkBytes <= 0 || len(text) <= maxChunkBytes || maxChunks <= 1 {
		if text == "" {
			return nil
		}
		return []string{text}
	}

	var sentences []string
	start := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '.' || c == '!' || c == '?' || c == '\n' {
			end := i + 1
			for end < len(text) && (text[end] == ' ' || text[end] == '\t' || text[end] == '\n') {
				end++
			}
			part := strings.TrimSpace(text[start:end])
			if part != "" {
				sentences = append(sentences, part)
			}
			start = end
			i = end - 1
		}
	}
	if start < len(text) {
		if tail := strings.TrimSpace(text[start:]); tail != "" {
			sentences = append(sentences, tail)
		}
	}

	var chunks []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			chunks = append(chunks, strings.TrimSpace(cur.String()))
			cur.Reset()
		}
	}
	for _, s := range sentences {
		if len(s) > maxChunkBytes {
			flush()
			for len(s) > maxChunkBytes {
				cut := truncateUTF8(s, maxChunkBytes)
				if cut == "" {
					break
				}
				chunks = append(chunks, strings.TrimSpace(cut))
				s = strings.TrimSpace(s[len(cut):])
			}
			if s != "" {
				cur.WriteString(s)
			}
			continue
		}
		if cur.Len() > 0 && cur.Len()+1+len(s) > maxChunkBytes {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteByte(' ')
		}
		cur.WriteString(s)
	}
	flush()

	if len(chunks) > maxChunks {
		merged := strings.Join(chunks[maxChunks-1:], " ")
		chunks = append(chunks[:maxChunks-1], merged)
	}
	return chunks
}
