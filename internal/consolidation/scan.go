package consolidation

import (
	"context"

	"github.com/scrypster/muninndb/internal/storage"
)

func scanEngramFields(ctx context.Context, store *storage.PebbleStore, ws [8]byte, visit func(storage.EngramFields)) error {
	scan, err := store.NewEngramScan(ctx, ws)
	if err != nil {
		return err
	}
	defer scan.Close()
	return scan.ForEach(visit)
}

type relevanceCandidate struct {
	id                   storage.ULID
	relevance, stability float32
}

func selectRelevanceCandidates(ctx context.Context, store *storage.PebbleStore, ws [8]byte, include func(storage.EngramFields) bool) ([]relevanceCandidate, error) {
	var candidates []relevanceCandidate
	err := scanEngramFields(ctx, store, ws, func(row storage.EngramFields) {
		if include(row) {
			candidates = append(candidates, relevanceCandidate{row.ID, row.Relevance, row.Stability})
		}
	})
	return candidates, err
}
