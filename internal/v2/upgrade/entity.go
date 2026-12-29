package upgrade

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"strconv"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/migrate"
	"github.com/vmihailenco/msgpack/v5"
)

func entityRefs(hash []byte) []byte {
	return append([]byte{0x4b, prefix.Entity}, hash...)
}

func (d decoder) referenceEntity(hash, vault []byte, mentions uint32) error {
	k := append(entityRefs(hash), vault...)
	v, err := get(d.scratch, k)
	if err == nil {
		if mentions == 0 {
			return nil
		}
		mentions += binary.BigEndian.Uint32(v)
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	if mentions > math.MaxInt32 {
		return errors.New("legacy entity mention count overflow")
	}
	return d.scratch.Set(k, binary.BigEndian.AppendUint32(nil, mentions), pebble.NoSync)
}

type legacyEntity struct {
	Name       string `msgpack:"name" json:"name"`
	State      string `msgpack:"state" json:"state"`
	MergedInto string `msgpack:"merged_into" json:"merged_into"`
}

func parseEntity(k, v []byte) (legacyEntity, bool) {
	var e legacyEntity
	if migrate.IsLegacyEntityRecord(k, v) {
		err := msgpack.Unmarshal(v, &e)
		return e, err == nil
	}
	if json.Unmarshal(v, &e) != nil || e.Name == "" || keys.EntityNameHash(e.Name) != [8]byte(k[1:]) {
		return e, false
	}
	return e, true
}

func entityValue(raw []byte, count int32) ([]byte, error) {
	if json.Valid(raw) {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		if _, ok := fields["mention_count"]; !ok {
			return raw, nil
		}
		fields["mention_count"] = strconv.AppendInt(nil, int64(count), 10)
		return json.Marshal(fields)
	}
	var fields map[string]msgpack.RawMessage
	if err := msgpack.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	values := make(map[string]any, len(fields))
	for key, value := range fields {
		values[key] = value
	}
	values["mention_count"] = count
	var buf bytes.Buffer
	err := msgpack.NewEncoder(&buf).EncodeMapSorted(values)
	return buf.Bytes(), err
}

func (d decoder) readLegacyEntity(r Record, visit func(Record) error) error {
	entity, ok := parseEntity(r.SourceKey, r.SourceValue)
	original := [8]byte(r.SourceKey[1:])
	hash := original
	seen := make(map[[8]byte]bool)
	for ok && !seen[hash] {
		seen[hash] = true
		lower := entityRefs(hash[:])
		found := false
		err := scan(d.scratch, lower, keys.PrefixUpperBound(lower), func(key, value []byte) error {
			found = true
			var count int32
			if hash == original {
				count = int32(binary.BigEndian.Uint32(value))
			}
			payload, err := entityValue(r.SourceValue, count)
			if err != nil {
				return err
			}
			r.Tuple = Tuple{"Entity", bytes.Clone(key[len(lower):]), [][]byte{r.SourceKey[1:], payload}}
			return visit(r)
		})
		if err != nil || found {
			return err
		}
		if hash != original {
			k := append([]byte{prefix.Entity}, hash[:]...)
			v, err := get(d.source, k)
			if errors.Is(err, pebble.ErrNotFound) {
				break
			}
			if err != nil {
				return err
			}
			entity, ok = parseEntity(k, v)
		}
		if !ok || entity.State != "merged" || entity.MergedInto == "" {
			break
		}
		hash = keys.EntityNameHash(entity.MergedInto)
	}
	r.unresolved()
	return visit(r)
}
