package fts

import (
	"context"
	"errors"
	"slices"

	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

type V2Backend interface {
	Pin(context.Context, [8]byte) (v2.View, error)
}

func NewV2Index(backend V2Backend) *Index { return &Index{v2: backend} }
func keywordHits(rows []v2.ScoredID) []ScoredID {
	out := make([]ScoredID, len(rows))
	for i, r := range rows {
		out[i] = ScoredID(r)
	}
	return out
}

func (idx *Index) searchV2(ctx context.Context, ws [8]byte, query string, k, shadowBudget int, liveOnly bool, retired func([16]byte) bool) ([]ScoredID, []ScoredID, error) {
	v, err := idx.v2.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer v.Close()
	if !liveOnly {
		hits, err := v.Keywords().SearchIncludingArchived(query, k)
		return keywordHits(hits), nil, err
	}
	live, shadows, err := v2.SearchKeywordsLive(v, query, k, shadowBudget, retired)
	return keywordHits(live), keywordHits(shadows), err
}

func (idx *Index) hasV2Postings(ws [8]byte, id [16]byte, doc Document) (bool, error) {
	v, err := idx.v2.Pin(context.Background(), ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer v.Close()
	ledger, ok, err := v.Keywords().DocLedger(id)
	if err != nil || !ok {
		return false, err
	}
	expected := v2.BuildDocLedger(v2.FTSDocument{Concept: doc.Concept, Content: doc.Content, CreatedBy: doc.CreatedBy, Tags: doc.Tags})
	return ledger.DocLen == expected.DocLen && slices.Equal(ledger.Terms, expected.Terms), nil
}

func (idx *Index) V2Stats(ctx context.Context, ws [8]byte) (codec.FTSStats, error) {
	if idx.v2 == nil {
		return codec.FTSStats{}, v2.ErrInvalidRequest
	}
	v, err := idx.v2.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return codec.FTSStats{}, nil
	}
	if err != nil {
		return codec.FTSStats{}, err
	}
	defer v.Close()
	return v.Keywords().Stats()
}
