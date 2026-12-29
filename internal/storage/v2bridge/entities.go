package v2bridge

import (
	"context"
	"math"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func displayName(e codec.EntityRecord) string {
	if e.DisplayName != "" {
		return e.DisplayName
	}
	return e.Name
}

func resolveNames(v v2.View, names ...*string) error {
	for _, name := range names {
		rec, ok, err := v.Entities().GetEntity(*name)
		if err != nil {
			return err
		}
		if ok {
			*name = displayName(rec)
		}
	}
	return nil
}

func relationship(r storage.RelationshipRecord) v2.InlineRelationshipInput {
	return v2.InlineRelationshipInput{Source: r.Source, From: r.FromEntity, To: r.ToEntity, Predicate: r.RelType, Confidence: r.Weight}
}

func (s *Store) UpsertEntityRecord(ctx context.Context, ws [8]byte, r storage.EntityRecord, source string) error {
	p, err := v2.PrepareUpsertEntity(v2.InlineEntityInput{Source: source, State: r.State, MergedInto: r.MergedInto, Name: r.Name, EntityType: r.Type, Confidence: r.Confidence})
	if err != nil || r.State != "" {
		return s.write(ctx, ws, p, err)
	}
	batch, err := v2.PrepareBatch(p, v2.PrepareIncrementMention(r.Name))
	return s.write(ctx, ws, batch, err)
}

func (s *Store) WriteInlineEntity(ctx context.Context, ws [8]byte, key id, r storage.EntityRecord) error {
	p, err := v2.PrepareLinkEntity(key, v2.InlineEntityInput{Source: "inline", Name: r.Name, EntityType: r.Type, Confidence: r.Confidence, Explicit: true})
	return s.write(ctx, ws, p, err)
}

func (s *Store) GetEntityRecord(ctx context.Context, ws [8]byte, name string) (*storage.EntityRecord, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	r, ok, err := v.Entities().GetEntity(name)
	if err != nil || !ok {
		return nil, err
	}
	if r.Source == "" {
		r.Source = "inline"
	}
	if r.State == "" {
		r.State = "active"
	}
	return &storage.EntityRecord{Name: displayName(r), Source: r.Source, MergedInto: r.MergedInto, Type: r.EntityType, Confidence: r.Confidence, UpdatedAt: r.LastSeenNs, FirstSeen: r.FirstSeenNs, MentionCount: int32(min(r.MentionCount, math.MaxInt32)), State: r.State}, nil
}

func (s *Store) RelinkEntityEngramLink(ctx context.Context, ws [8]byte, key id, from, to string) error {
	if prefix.EntityNameHash(from) == prefix.EntityNameHash(to) {
		return nil
	}
	del, err := v2.PrepareUnlinkEntity(key, from)
	if err != nil {
		return err
	}
	link, err := v2.PrepareLinkEntity(key, v2.InlineEntityInput{Name: to})
	if err != nil {
		return err
	}
	p, err := v2.PrepareBatch(del, link)
	return s.write(ctx, ws, p, err)
}

func (s *Store) ScanEntityEngrams(ctx context.Context, name string, fn func([8]byte, id) error) error {
	names, err := s.list(ctx)
	if err != nil {
		return err
	}
	for _, vault := range names {
		ws := s.VaultPrefix(vault)
		view, err := s.Pin(ctx, ws)
		if err != nil {
			return err
		}
		rows, err := view.Entities().MentionIDs(name)
		view.Close()
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err = fn(ws, row); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) ScanEngramEntities(ctx context.Context, ws [8]byte, key id, fn func(string) error) error {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return emptyVaultError(err)
	}
	defer v.Close()
	names, err := v.Entities().ListMentions(key)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err = resolveNames(v, &name); err != nil {
			return err
		}
		if err = fn(name); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ScanVaultEntityNames(ctx context.Context, ws [8]byte, fn func(string) error) error {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.ListEntities(0)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.MentionCount > 0 {
			if err = fn(displayName(r)); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveRelationships(v v2.View, rows []codec.RelationshipRecord) error {
	for i := range rows {
		if err := resolveNames(v, &rows[i].From, &rows[i].To); err != nil {
			return err
		}
	}
	return nil
}

func visitRelationships(rows []codec.RelationshipRecord, fn func(storage.RelationshipRecord) error) error {
	for _, r := range rows {
		if err := fn(storage.RelationshipRecord{Source: r.Source, FromEntity: r.From, ToEntity: r.To, RelType: r.Predicate, Weight: r.Confidence, UpdatedAt: r.CreatedAtNs}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ScanEngramRelationships(ctx context.Context, ws [8]byte, key id, fn func(storage.RelationshipRecord) error) error {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.Entities().ListRelationships(key)
	if err != nil {
		return err
	}
	if err = resolveRelationships(v, rows); err != nil {
		return err
	}
	return visitRelationships(rows, fn)
}

func (s *Store) ScanEntityRelationships(ctx context.Context, ws [8]byte, name string, fn func(storage.RelationshipRecord) error) error {
	rows, err := s.GetRelationshipsForEntity(ctx, ws, prefix.EntityNameHash(name), 0)
	if err != nil {
		return err
	}
	return visitRelationships(rows, fn)
}

func (s *Store) ScanRelationships(ctx context.Context, ws [8]byte, fn func(storage.RelationshipRecord) error) error {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return emptyVaultError(err)
	}
	defer v.Close()
	keys, err := allIDs(v)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := v.Entities().ListRelationships(k)
		if err != nil {
			return err
		}
		if err = resolveRelationships(v, rows); err != nil {
			return err
		}
		if err = visitRelationships(rows, fn); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ScanEntityClusters(ctx context.Context, ws [8]byte, minCount int, fn func(string, string, int) error) error {
	rows, err := s.GetEntityClusters(ctx, ws, minCount, 0)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err = fn(row.EntityA, row.EntityB, int(row.Count)); err != nil {
			return err
		}
	}
	return nil
}
