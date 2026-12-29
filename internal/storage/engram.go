package storage

import (
	"github.com/scrypster/muninndb/internal/storage/erf"
)

type TagChange struct {
	Engram       *Engram
	PreviousTags []string
}

func encodeRecordV2(eng *Engram) ([]byte, error) {
	record := erfRecord(eng)
	return erf.EncodeV2(&record)
}

func erfRecord(eng *Engram) erf.Engram {
	return erf.Engram{
		ID:             [16]byte(eng.ID),
		CreatedAt:      eng.CreatedAt,
		UpdatedAt:      eng.UpdatedAt,
		LastAccess:     eng.LastAccess,
		Confidence:     eng.Confidence,
		Relevance:      eng.Relevance,
		Stability:      eng.Stability,
		AccessCount:    eng.AccessCount,
		State:          uint8(eng.State),
		EmbedDim:       uint8(eng.EmbedDim),
		Concept:        eng.Concept,
		CreatedBy:      eng.CreatedBy,
		Content:        eng.Content,
		Tags:           eng.Tags,
		Summary:        eng.Summary,
		KeyPoints:      eng.KeyPoints,
		MemoryType:     uint8(eng.MemoryType),
		TypeLabel:      eng.TypeLabel,
		Classification: eng.Classification,
		Trust:          uint8(eng.Trust),
		DedupMode:      uint8(eng.DedupMode),
		ValidFrom:      eng.ValidFrom,
		ValidUntil:     eng.ValidUntil,
		Importance:     eng.Importance,
	}
}

// fromERFEngram converts erf.Engram back to storage.Engram.
func fromERFEngram(e *erf.Engram) *Engram {
	assocs := make([]Association, len(e.Associations))
	for i, a := range e.Associations {
		assocs[i] = Association{
			TargetID:      ULID(a.TargetID),
			RelType:       RelType(a.RelType),
			Weight:        a.Weight,
			Confidence:    a.Confidence,
			CreatedAt:     a.CreatedAt,
			LastActivated: a.LastActivated,
		}
	}

	return &Engram{
		ID:             ULID(e.ID),
		CreatedAt:      e.CreatedAt,
		UpdatedAt:      e.UpdatedAt,
		LastAccess:     e.LastAccess,
		Confidence:     e.Confidence,
		Relevance:      e.Relevance,
		Stability:      e.Stability,
		AccessCount:    e.AccessCount,
		State:          LifecycleState(e.State),
		EmbedDim:       EmbedDimension(e.EmbedDim),
		Concept:        e.Concept,
		CreatedBy:      e.CreatedBy,
		Content:        e.Content,
		Tags:           e.Tags,
		Associations:   assocs,
		Embedding:      e.Embedding,
		Summary:        e.Summary,
		KeyPoints:      e.KeyPoints,
		MemoryType:     MemoryType(e.MemoryType),
		TypeLabel:      e.TypeLabel,
		Classification: e.Classification,
		Trust:          TrustLevel(e.Trust),
		DedupMode:      DedupMode(e.DedupMode),
		ValidFrom:      e.ValidFrom,
		ValidUntil:     e.ValidUntil,
		Importance:     e.Importance,
	}
}
