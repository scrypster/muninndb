package migrate

import (
	"fmt"

	"github.com/cockroachdb/pebble"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

var legacyPredicateBytes = map[string]byte{
	"manages": 0x01, "uses": 0x02, "depends_on": 0x03,
	"implements": 0x04, "created_by": 0x05, "part_of": 0x06,
	"causes": 0x07, "contradicts": 0x08, "supports": 0x09,
	"co_occurs_with": 0x0a, "caches_with": 0x0b,
}

type relationshipValue struct {
	FromEntity string  `msgpack:"from_entity"`
	ToEntity   string  `msgpack:"to_entity"`
	Source     string  `msgpack:"source"`
	Weight     float32 `msgpack:"weight"`
	RelType    *string `msgpack:"rel_type"`
	UpdatedAt  int64   `msgpack:"updated_at"`
}

func (r relationshipValue) legacyByte() byte {
	if code, ok := legacyPredicateBytes[*r.RelType]; ok {
		return code
	}
	return 0xff
}

func (r relationshipValue) key(k []byte) []byte {
	from, to, _ := keys.RelationshipEndpoints(k)
	return keys.RelationshipKey([8]byte(k[1:9]), [16]byte(k[9:25]), from, keys.PredicateHash(*r.RelType), to)
}

func decodeRelationship(key, value []byte) (relationshipValue, error) {
	var rec relationshipValue
	if err := msgpack.Unmarshal(value, &rec); err != nil {
		return rec, err
	}
	if rec.RelType == nil {
		return rec, fmt.Errorf("missing relationship predicate")
	}
	from, to, ok := keys.RelationshipEndpoints(key)
	if !ok || from != keys.EntityNameHash(rec.FromEntity) || to != keys.EntityNameHash(rec.ToEntity) {
		return rec, fmt.Errorf("relationship endpoints differ from key")
	}
	if keys.IsLegacyRelationshipKey(key) {
		if key[33] != 0xff && rec.legacyByte() != key[33] {
			return rec, fmt.Errorf("legacy predicate differs from key")
		}
	} else if keys.PredicateHash(*rec.RelType) != [8]byte(key[33:41]) {
		return rec, fmt.Errorf("predicate differs from key")
	}
	return rec, nil
}

func RekeyRelationshipPredicateHash(db *pebble.DB) error {
	iter, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{prefix.Relationship},
		UpperBound: []byte{prefix.Relationship + 1},
	})
	if err != nil {
		return err
	}
	defer iter.Close()

	batch := db.NewIndexedBatch()
	defer batch.Close()
	const batchSize = 500
	pending := 0
	for valid := iter.First(); valid; valid = iter.Next() {
		k := iter.Key()
		if len(k) != keys.RelationshipKeyLen && !keys.IsLegacyRelationshipKey(k) {
			return fmt.Errorf("unknown relationship key length %d at %x", len(k), k)
		}
		val, err := iter.ValueAndErr()
		if err != nil {
			return err
		}
		if len(k) == keys.RelationshipKeyLen {
			if _, err := decodeRelationship(k, val); err != nil {
				return fmt.Errorf("validate relationship %x: %w", k, err)
			}
			continue
		}
		if err := rekeyRelationship(batch, k, val); err != nil {
			return fmt.Errorf("migrate relationship %x: %w", k, err)
		}
		pending++
		if pending == batchSize {
			if err := batch.Commit(pebble.Sync); err != nil {
				return err
			}
			batch.Reset()
			pending = 0
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	if batch.Empty() {
		return nil
	}
	return batch.Commit(pebble.Sync)
}

func rekeyRelationship(batch *pebble.Batch, key, value []byte) error {
	rec, err := decodeRelationship(key, value)
	if err != nil {
		return err
	}
	dst := rec.key(key)
	existing, closer, err := batch.Get(dst)
	switch err {
	case nil:
		current, err := decodeRelationship(dst, existing)
		closer.Close()
		if err != nil {
			return err
		}
		if *current.RelType != *rec.RelType {
			return fmt.Errorf("predicate hash collision at %x", dst)
		}
		if current.UpdatedAt >= rec.UpdatedAt {
			return batch.Delete(key, nil)
		}
	case pebble.ErrNotFound:
	default:
		return err
	}
	if err := batch.Set(dst, value, nil); err != nil {
		return err
	}
	return batch.Delete(key, nil)
}

func ApplyLegacyRelationship(batch *pebble.Batch, kind pebble.InternalKeyKind, key, value []byte) error {
	var dst []byte
	switch kind {
	case pebble.InternalKeyKindSet:
		rec, err := decodeRelationship(key, value)
		if err != nil {
			return err
		}
		if rec.legacyByte() != key[33] {
			return fmt.Errorf("predicate differs from replicated legacy key")
		}
		dst = rec.key(key)
	case pebble.InternalKeyKindDelete:
	default:
		return fmt.Errorf("unsupported legacy relationship operation %s", kind)
	}

	existing, err := findLegacyRelationship(batch, key)
	if err != nil {
		return err
	}
	if existing != nil {
		if err := batch.Delete(existing, nil); err != nil {
			return err
		}
	}
	if dst == nil {
		return nil
	}
	return batch.Set(dst, value, nil)
}

func findLegacyRelationship(batch *pebble.Batch, key []byte) ([]byte, error) {
	_, to, _ := keys.RelationshipEndpoints(key)
	source := key[:33]
	iter, err := batch.NewIter(&pebble.IterOptions{LowerBound: source, UpperBound: keys.PrefixUpperBound(source)})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var found []byte
	for valid := iter.First(); valid; valid = iter.Next() {
		k := iter.Key()
		_, target, ok := keys.RelationshipEndpoints(k)
		if !ok {
			return nil, fmt.Errorf("invalid relationship key %x", k)
		}
		if target != to {
			continue
		}
		value, err := iter.ValueAndErr()
		if err != nil {
			return nil, err
		}
		rec, err := decodeRelationship(k, value)
		if err != nil {
			return nil, err
		}
		if rec.legacyByte() != key[33] {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("ambiguous legacy relationship %x: multiple predicates match, re-seed from the authoritative store", key)
		}
		found = append([]byte(nil), k...)
	}
	return found, iter.Error()
}
