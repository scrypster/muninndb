package storage

import (
	"strings"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type PreparedUnlinkEntity = mutation[entityLink]

func PrepareUnlinkEntity(id [16]byte, name string) (*PreparedUnlinkEntity, error) {
	name = strings.Clone(normalizeEntityName(name))
	if id == [16]byte{} || name == "" {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, entityLink{id, InlineEntityInput{Name: name}}, len(name), func(w *cmdScratch, s prefix.Scope, _ int64, l entityLink) (any, error) {
		h, ok, err := readHeaderScratch(w, s, l.id)
		if err != nil || !ok {
			return nil, err
		}
		name := l.entity.Name
		if _, ok, err := w.Get(prefix.EntityMentionKey(s, l.id, name)); err != nil || !ok {
			return nil, err
		}
		mentions, err := listMentionsScratch(w, s, l.id)
		if err != nil {
			return nil, err
		}
		for _, other := range mentions {
			if other != name {
				if err := decrementCoOccurrenceScratch(w, s, name, other); err != nil {
					return nil, err
				}
			}
		}
		return nil, removeMentionScratch(w, s, h, name)
	}), nil
}

type entityPair struct{ a, b string }
type PreparedIncrementCoOccurrence = mutation[entityPair]

func PrepareIncrementCoOccurrence(a, b string) (*PreparedIncrementCoOccurrence, error) {
	a, b = strings.Clone(normalizeEntityName(a)), strings.Clone(normalizeEntityName(b))
	if a == "" || b == "" || a == b {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, entityPair{a, b}, len(a)+len(b), func(w *cmdScratch, s prefix.Scope, now int64, p entityPair) (any, error) {
		return nil, incrementCoOccurrenceScratch(w, s, p.a, p.b, now)
	}), nil
}

type PreparedRelinkRelationships = mutation[entityPair]

func PrepareRelinkRelationships(from, to string) (*PreparedRelinkRelationships, error) {
	target := normalizeEntities([]InlineEntityInput{{Name: to}})
	from, to = strings.Clone(normalizeEntityName(from)), strings.Clone(normalizeEntityName(to))
	if from == "" || to == "" {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, entityPair{from, to}, len(from)+len(to)+int(entitySliceBytes(target)), func(w *cmdScratch, s prefix.Scope, now int64, p entityPair) (any, error) {
		r := prefix.VaultKindRange(prefix.VaultAuthoritative, s, prefix.KindAuthRelationship)
		rows, err := w.ScanRange(r.Lower, r.Upper)
		if err != nil {
			return nil, err
		}
		for _, kv := range rows {
			_, id, a, pred, b, err := prefix.ParseRelationshipKey(kv.Key)
			if err != nil {
				return nil, err
			}
			if a != p.a && b != p.a {
				continue
			}
			rec, err := codec.DecodeRelationshipRecord(kv.Value)
			if err != nil {
				return nil, err
			}
			hash := hashLengthDelimited(a, pred, b)
			w.Delete(kv.Key)
			w.Delete(prefix.RelEntityRevKey(s, a, id, hash))
			w.Delete(prefix.RelEntityRevKey(s, b, id, hash))
			if a == p.a {
				a = p.b
			}
			if b == p.a {
				b = p.b
			}
			if _, ok, err := w.Get(prefix.EntityKey(s, p.b)); err != nil {
				return nil, err
			} else if !ok {
				if _, err := upsertEntity(w, s, now, target[0]); err != nil {
					return nil, err
				}
			}
			if err := addRelationshipsScratch(w, s, id, rec.CreatedAtNs, []InlineRelationshipInput{{Source: rec.Source, From: a, Predicate: pred, To: b, Confidence: rec.Confidence}}); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}), nil
}
