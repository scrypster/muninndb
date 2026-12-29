package storage

import (
	"errors"
	"slices"
)

var ErrForkChanged = errors.New("expected a fork with exactly the specified branches")

type ForkResolution struct {
	Root, Keep      ULID
	KeepDescendants []ULID
	Rivals          []ULID
	Retire          bool
}

func (req ForkResolution) Targets() []ULID {
	return slices.Concat([]ULID{req.Root, req.Keep}, req.KeepDescendants, req.Rivals)
}
