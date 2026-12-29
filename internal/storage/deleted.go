package storage

import (
	"time"
)

type DeletedEngram struct {
	ID        ULID
	DeletedAt time.Time
	Concept   string
	Tags      []string
}
