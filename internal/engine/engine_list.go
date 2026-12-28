package engine

import (
	"context"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

// ListEngramsParams holds all parameters for a passive engram list operation.
// No Hebbian side effects, no activity tracking, no scoring pipeline.
type ListEngramsParams struct {
	Vault   string
	Limit   int
	Offset  int
	Sort    string    // "created" (default) or "accessed"
	Tags    []string  // filter: engram must have ALL of these tags
	State   string    // filter: lifecycle state (e.g. "active", "planning"); empty = all non-deleted
	MinConf float32   // filter: minimum confidence (0–1); 0 = no min
	MaxConf float32   // filter: maximum confidence (0–1); 0 = no max
	Since   time.Time // filter: created after this time; zero = no bound
	Before  time.Time // filter: created before this time; zero = no bound
}

// ListEngramsResult holds the result of a passive engram list.
type ListEngramsResult struct {
	Engrams []*storage.Engram
	Total   int // total matching (before pagination)
}

// ListEngrams performs a passive, read-only scan of engrams in a vault.
// It applies tag/state/confidence/time filters, sorts by creation time or
// last-access time, and then paginates. No Hebbian weights are updated,
// no activity tracking occurs, and no scoring pipeline is invoked.
func (e *Engine) ListEngrams(ctx context.Context, params ListEngramsParams) (*ListEngramsResult, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	params.Offset = max(0, params.Offset)
	ws, release, err := e.vaults.Begin(params.Vault)
	if err != nil {
		return nil, err
	}
	defer release()
	scan, err := e.store.NewEngramScan(ctx, ws)
	if err != nil {
		return nil, err
	}
	defer scan.Close()

	page, total, err := params.selectPage(scan)
	if err != nil {
		return nil, err
	}
	result := &ListEngramsResult{Engrams: make([]*storage.Engram, len(page)), Total: total}
	for i, row := range page {
		result.Engrams[i], err = scan.Read(row.id)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (p *ListEngramsParams) matches(row storage.EngramFields, state *storage.LifecycleState) bool {
	if state != nil {
		if row.State != *state {
			return false
		}
	} else if row.State == storage.StateSoftDeleted || row.State == storage.StateArchived {
		return false
	}
	if p.MinConf > 0 && row.Confidence < p.MinConf {
		return false
	}
	if p.MaxConf > 0 && row.Confidence > p.MaxConf {
		return false
	}
	if !p.Since.IsZero() && row.CreatedAt.Before(p.Since) {
		return false
	}
	if !p.Before.IsZero() && !row.CreatedAt.Before(p.Before) {
		return false
	}
	for _, tag := range p.Tags {
		if !row.HasTag(tag) {
			return false
		}
	}
	return true
}

type listCandidate struct {
	id storage.ULID
	at time.Time
}

func (p *ListEngramsParams) selectPage(scan *storage.EngramScan) ([]listCandidate, int, error) {
	throughNextRow := math.MaxInt
	if p.Limit < math.MaxInt-p.Offset {
		throughNextRow = p.Offset + p.Limit + 1
	}
	rows, total, err := p.scanMatches(scan, nil, throughNextRow)
	if err != nil || p.Offset >= total {
		return nil, total, err
	}

	end := p.Offset + min(p.Limit, total-p.Offset)
	if len(rows) < total && pageHasTies(rows, p.Offset, end) {
		all := make([]listCandidate, 0, total)
		rows, _, err = p.scanMatches(scan, all, total)
		if err != nil {
			return nil, 0, err
		}
	}
	return rows[p.Offset:end], total, nil
}

func (p *ListEngramsParams) scanMatches(scan *storage.EngramScan, rows []listCandidate, keep int) ([]listCandidate, int, error) {
	var state *storage.LifecycleState
	if p.State != "" {
		if parsed, err := storage.ParseLifecycleState(p.State); err == nil {
			state = &parsed
		}
	}
	total := 0
	err := scan.ForEach(func(row storage.EngramFields) {
		if !p.matches(row, state) {
			return
		}
		at := row.CreatedAt
		if p.Sort == "accessed" {
			at = row.LastAccess
		}
		total++
		rows = append(rows, listCandidate{id: row.ID, at: at})
		if len(rows)/2 >= keep {
			slices.SortFunc(rows, func(a, b listCandidate) int { return b.at.Compare(a.at) })
			rows = rows[:keep]
		}
	})
	if err != nil {
		return nil, 0, err
	}
	if p.Offset < total {
		sort.Slice(rows, func(i, j int) bool { return rows[i].at.After(rows[j].at) })
	}
	return rows, total, nil
}

func pageHasTies(rows []listCandidate, start, end int) bool {
	for i := max(1, start); i <= end && i < len(rows); i++ {
		if rows[i-1].at.Equal(rows[i].at) {
			return true
		}
	}
	return false
}
