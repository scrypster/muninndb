package storage

import (
	"context"
	"sort"

	"github.com/scrypster/muninndb/internal/rankorder"
)

// TransitionUpdate represents a single transition to increment.
type TransitionUpdate struct {
	WS  [8]byte
	Src [16]byte
	Dst [16]byte
}

// TransitionSet represents an absolute transition count to write (overwrite, not increment).
type TransitionSet struct {
	WS    [8]byte
	Src   [16]byte
	Dst   [16]byte
	Count uint32
}

// TransitionTarget is one transition target with its accumulated count.
type TransitionTarget struct {
	ID    [16]byte
	Count uint32
}

// TransitionStore abstracts Pebble-backed transition persistence so the
// TransitionCache can delegate cold reads and flush writes.
type TransitionStore interface {
	SetTransitionBatch(ctx context.Context, sets []TransitionSet) error
	GetTopTransitions(ctx context.Context, ws [8]byte, srcID [16]byte, topK int) ([]TransitionTarget, error)
}

func rankTransitions(targets []TransitionTarget, topK int) []TransitionTarget {
	if len(targets) == 0 {
		return nil
	}
	// Equal counts break newest-first (rankorder): this list is cut at topK
	// and feeds PAS candidate injection, which precedes recall's final sort.
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].Count != targets[j].Count {
			return targets[i].Count > targets[j].Count
		}
		return rankorder.Before(targets[i].ID, targets[j].ID)
	})

	if len(targets) > topK {
		targets = targets[:topK]
	}

	return targets
}
