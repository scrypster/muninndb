package runtime

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble"
)

type metadataStore interface {
	read([]byte) ([]byte, error)
	write(func(*pebble.Batch) error) error
}

type pebbleMetadata struct{ db *pebble.DB }

func (m pebbleMetadata) read(key []byte) ([]byte, error) {
	data, c, err := m.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return bytes.Clone(data), nil
}

func (m pebbleMetadata) write(edit func(*pebble.Batch) error) error {
	b := m.db.NewBatch()
	defer b.Close()
	if err := edit(b); err != nil {
		return err
	}
	return m.db.Apply(b, pebble.Sync)
}

func readJSON(m metadataStore, key []byte, dst any) error {
	data, err := m.read(key)
	if err != nil || data == nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func putJSON(b *pebble.Batch, key []byte, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return b.Set(key, data, nil)
}
