package storage

import (
	"errors"
)

// ErrDanglingEndpoint reports that an association write was refused because one
// of its endpoints has no 0x01 engram record — the engram was hard-deleted (or
// never existed), so the edge would point at nothing.
//
// See STO-12 in docs/internals/invariants.md.
var ErrDanglingEndpoint = errors.New("association endpoint has no engram record")
