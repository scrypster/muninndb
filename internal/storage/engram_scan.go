package storage

import (
	"time"
)

type EngramFields struct {
	ID          ULID
	CreatedAt   time.Time
	LastAccess  time.Time
	State       LifecycleState
	Confidence  float32
	Relevance   float32
	Stability   float32
	AccessCount uint32
	tags        [][]byte
}

func (f EngramFields) HasTag(tag string) bool {
	for _, t := range f.tags {
		if string(t) == tag {
			return true
		}
	}
	return false
}

func FieldsOf(e *Engram) EngramFields {
	f := EngramFields{ID: e.ID, CreatedAt: e.CreatedAt, LastAccess: e.LastAccess, State: e.State, Confidence: e.Confidence, Relevance: e.Relevance, Stability: e.Stability, AccessCount: e.AccessCount}
	for _, tag := range e.Tags {
		f.tags = append(f.tags, []byte(tag))
	}
	return f
}
