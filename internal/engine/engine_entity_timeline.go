package engine

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
)

type TimelineEntry struct {
	EngramID        string    `json:"engram_id"`
	Concept         string    `json:"concept"`
	CreatedAt       time.Time `json:"created_at"`
	Summary         string    `json:"summary"`
	TruncatedFields []string  `json:"truncated_fields,omitempty"`
	Continuation    string    `json:"continuation,omitempty"`
}

type EntityTimeline struct {
	Entity       string          `json:"entity"`
	Exists       bool            `json:"exists"`
	FirstSeen    time.Time       `json:"first_seen,omitzero"`
	MentionCount int             `json:"mention_count"`
	Entries      []TimelineEntry `json:"entries"`
	Count        int             `json:"count"`
	Total        int             `json:"total,omitempty"`
	Truncated    bool            `json:"truncated,omitempty"`
	NextCursor   string          `json:"next_cursor,omitempty"`
	HighKey      string          `json:"-"`
}

func (e *Engine) GetEntityTimeline(ctx context.Context, vault string, entityName string, limit int) (*EntityTimeline, error) {
	return e.GetEntityTimelinePage(ctx, vault, entityName, time.Time{}, "", time.Time{}, "", limit)
}

func (e *Engine) GetEntityTimelinePage(ctx context.Context, vault string, entityName string, afterCreatedAt time.Time, afterID string, maxCreatedAt time.Time, maxID string, limit int) (*EntityTimeline, error) {
	if entityName == "" {
		return nil, fmt.Errorf("entity_name is required")
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	if auth.ObserveFromContext(ctx) {
		ctx = storage.ContextWithNoAccessCacheStamp(ctx)
	}

	ws := e.store.ResolveVaultPrefix(vault)

	entityRecord, err := e.store.GetEntityRecord(ctx, ws, entityName)
	if err != nil {
		return nil, fmt.Errorf("get entity record: %w", err)
	}
	if entityRecord == nil {
		return &EntityTimeline{
			Entity:       entityName,
			Exists:       false,
			MentionCount: 0,
			Entries:      []TimelineEntry{},
			Count:        0,
		}, nil
	}

	var entries []TimelineEntry
	err = e.store.ScanEntityEngrams(ctx, entityName, func(gotWS [8]byte, id storage.ULID) error {
		if gotWS != ws {
			return nil
		}
		eng, err := e.store.GetEngram(ctx, ws, id)
		if err != nil || eng == nil {
			return nil
		}
		if eng.State == storage.StateSoftDeleted || eng.State == storage.StateArchived {
			return nil
		}
		entries = append(entries, TimelineEntry{
			EngramID:  id.String(),
			Concept:   eng.Concept,
			CreatedAt: eng.CreatedAt,
			Summary:   eng.Summary,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan entity engrams: %w", err)
	}

	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].CreatedAt.Equal(entries[j].CreatedAt) {
			return entries[i].CreatedAt.Before(entries[j].CreatedAt)
		}
		return entries[i].EngramID < entries[j].EngramID
	})

	var highKey string
	if !maxCreatedAt.IsZero() || maxID != "" {
		bounded := entries[:0]
		for _, entry := range entries {
			if entry.CreatedAt.Before(maxCreatedAt) || (entry.CreatedAt.Equal(maxCreatedAt) && entry.EngramID <= maxID) {
				bounded = append(bounded, entry)
			}
		}
		entries = bounded
		highKey = fmt.Sprintf("%d:%s", maxCreatedAt.UTC().UnixNano(), maxID)
	} else if len(entries) > 0 {
		last := entries[len(entries)-1]
		highKey = fmt.Sprintf("%d:%s", last.CreatedAt.UTC().UnixNano(), last.EngramID)
	}

	total := len(entries)
	if !afterCreatedAt.IsZero() || afterID != "" {
		filtered := entries[:0]
		for _, entry := range entries {
			if entry.CreatedAt.After(afterCreatedAt) || (entry.CreatedAt.Equal(afterCreatedAt) && entry.EngramID > afterID) {
				filtered = append(filtered, entry)
			}
		}
		entries = filtered
	}

	truncated := false
	if len(entries) > limit {
		entries = entries[:limit]
		truncated = true
	}
	if entries == nil {
		entries = []TimelineEntry{}
	}

	firstSeen := time.Unix(0, entityRecord.FirstSeen).UTC()

	return &EntityTimeline{
		Entity:       entityName,
		Exists:       true,
		FirstSeen:    firstSeen,
		MentionCount: int(entityRecord.MentionCount),
		Entries:      entries,
		Count:        len(entries),
		Total:        total,
		Truncated:    truncated,
		HighKey:      highKey,
	}, nil
}
