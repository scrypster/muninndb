package storage

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"time"
)

const (
	DigestEmbedFlag         uint16 = 0x02
	DigestEnrichFlag        uint16 = digestEnrichFlag
	DigestRelationshipsFlag uint16 = digestRelationshipsFlag
	AllEnrichmentStageFlags uint16 = digestEnrichmentStageMask
)

var (
	ErrSupersededDeleted  = errors.New("enrichment superseded or engram deleted")
	ErrEnrichmentConflict = errors.New("enrichment conflict")
)

type EnrichmentBundle struct {
	ApplyDigest       bool
	ApplySummary      bool
	ApplyClassify     bool
	Summary           string
	KeyPoints         []string
	MemoryType        string
	TypeLabel         string
	ApplyEntities     bool
	Entities          []EntityRecord
	ApplyRelations    bool
	Relationships     []RelationshipRecord
	Source            string
	Explicit          bool
	RequireLive       bool
	ExpectedInputHash [32]byte
	ExpectedUpdatedAt time.Time
	ExtraDigestFlags  uint16
	FailedStageFlags  uint16
}

type EnrichmentApplyOutcome struct {
	StageRevs            DigestStageRevs
	AppliedStages        uint16
	AppliedRelationships int
	SkippedRelationships int
	UpdatedAt            time.Time
	DigestFlags          uint16
}

type EmbeddingAutoLink struct {
	TargetID ULID
	Weight   float32
}

func EnrichmentTargetLive(eng *Engram, now time.Time) bool {
	return eng != nil && eng.State != StateSoftDeleted && eng.State != StateArchived &&
		(eng.ValidUntil.IsZero() || eng.ValidUntil.After(now))
}

func EnrichmentInputHash(eng *Engram) [32]byte {
	if eng == nil {
		return [32]byte{}
	}
	h := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(eng.Concept)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(eng.Concept))
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(eng.Content)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(eng.Content))
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func MissingEnrichmentStagesForScan(eng *Engram, flags uint16) uint16 {
	missing := AllEnrichmentStageFlags
	if eng.Summary != "" {
		missing &^= digestSummarizedFlag
	}
	if eng.MemoryType != TypeFact || eng.TypeLabel != "" {
		missing &^= digestClassifiedFlag
	}
	return missing &^ flags
}
