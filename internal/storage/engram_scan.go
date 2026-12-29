package storage

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

type EngramFields struct {
	ID          ULID
	CreatedAt   time.Time
	LastAccess  time.Time
	State       LifecycleState
	Confidence  float32
	Relevance   float32
	Stability   float32
	AccessCount uint32
	tags        [][]byte
}

func (f EngramFields) HasTag(tag string) bool {
	for _, t := range f.tags {
		if string(t) == tag {
			return true
		}
	}
	return false
}

type EngramScan struct {
	ctx           context.Context
	ws            [8]byte
	records       scanIterator
	embeddings    scanIterator
	snapshot      *pebble.Snapshot
	warnedCorrupt bool
}

func (ps *PebbleStore) NewEngramScan(ctx context.Context, ws [8]byte) (*EngramScan, error) {
	return ps.newEngramScan(ctx, ws, true)
}

func (ps *PebbleStore) newEngramScan(ctx context.Context, ws [8]byte, withEmbeddings bool) (*EngramScan, error) {
	s := &EngramScan{ctx: ctx, ws: ws}
	reader := ps.pebbleReader(ctx)
	if snapshotFromContext(ctx) == nil {
		s.snapshot = ps.NewSnapshot()
		reader = s.snapshot
	}
	open := func(prefix []byte) (scanIterator, error) {
		it, err := reader.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: keys.PrefixUpperBound(prefix)})
		if err != nil {
			return nil, err
		}
		return ps.scanIter(prefix, it), nil
	}
	var err error
	s.records, err = open(keys.EngramKey(ws, ULID{})[:9])
	if err == nil && withEmbeddings {
		s.embeddings, err = open(keys.EmbeddingKey(ws, ULID{})[:9])
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("scan engrams: %w", err)
	}
	return s, nil
}

func (ps *PebbleStore) ScanEngramRecords(ctx context.Context, ws [8]byte, fn func(*Engram) error) error {
	scan, err := ps.newEngramScan(ctx, ws, false)
	if err != nil {
		return err
	}
	defer scan.Close()
	return scan.forEachRecord(func(id ULID, raw []byte) error {
		record, err := erf.DecodeAt(id, raw)
		if err != nil {
			scan.warnCorrupt(id, err)
			return nil
		}
		return fn(fromERFEngram(record))
	})
}

func (s *EngramScan) Close() {
	if s.records != nil {
		s.records.Close()
	}
	if s.embeddings != nil {
		s.embeddings.Close()
	}
	if s.snapshot != nil {
		s.snapshot.Close()
	}
}

func (s *EngramScan) forEachRecord(visit func(ULID, []byte) error) error {
	for valid := s.records.First(); valid; valid = s.records.Next() {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		key := s.records.Key()
		if len(key) != 25 {
			continue
		}
		raw, err := s.records.ValueAndErr()
		if err != nil {
			return err
		}
		if err := visit(ULID(key[9:]), raw); err != nil {
			return err
		}
	}
	return s.records.Error()
}

func (s *EngramScan) warnCorrupt(id ULID, err error) {
	if !s.warnedCorrupt {
		slog.Warn("scan engrams: skipping corrupt records", "first_id", id.String(), "err", err)
		s.warnedCorrupt = true
	}
}

func (s *EngramScan) ForEach(visit func(EngramFields)) error {
	var decoder erf.ScanDecoder
	return s.forEachRecord(func(id ULID, raw []byte) error {
		meta, tags, err := decoder.Decode(id, raw)
		if err != nil {
			s.warnCorrupt(id, err)
			return nil
		}
		visit(EngramFields{
			ID:          id,
			CreatedAt:   meta.CreatedAt,
			LastAccess:  meta.LastAccess,
			State:       LifecycleState(meta.State),
			Confidence:  meta.Confidence,
			Relevance:   meta.Relevance,
			Stability:   meta.Stability,
			AccessCount: meta.AccessCount,
			tags:        tags,
		})
		return nil
	})
}

func (s *EngramScan) Read(id ULID) (*Engram, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := seekScanValue(s.records, keys.EngramKey(s.ws, id))
	if err != nil {
		return nil, fmt.Errorf("read scanned engram %s: %w", id, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("read scanned engram %s: %w", id, ErrNotFound)
	}
	record, err := erf.DecodeAt(id, raw)
	if err != nil {
		return nil, fmt.Errorf("decode scanned engram %s: %w", id, err)
	}
	vector, err := seekScanValue(s.embeddings, keys.EmbeddingKey(s.ws, id))
	if err != nil {
		return nil, fmt.Errorf("read embedding for %s: %w", id, err)
	}
	return fromScannedEngram(record, vector), nil
}

func seekScanValue(iter scanIterator, key []byte) ([]byte, error) {
	if !iter.SeekGE(key) || !bytes.Equal(iter.Key(), key) {
		return nil, iter.Error()
	}
	return iter.ValueAndErr()
}

func fromScannedEngram(record *erf.Engram, vector []byte) *Engram {
	if embedding := erf.DecodeQuantizedEmbedding(vector); embedding != nil {
		record.Embedding = embedding
	}
	return fromERFEngram(record)
}

func (s *EngramScan) advanceEmbedding(id ULID) ([]byte, error) {
	for s.embeddings.Valid() {
		key := s.embeddings.Key()
		if len(key) == 25 {
			switch bytes.Compare(key[9:], id[:]) {
			case 0:
				return s.embeddings.ValueAndErr()
			case 1:
				return nil, nil
			}
		}
		s.embeddings.Next()
	}
	return nil, s.embeddings.Error()
}

func FieldsOf(e *Engram) EngramFields {
	f := EngramFields{ID: e.ID, CreatedAt: e.CreatedAt, LastAccess: e.LastAccess, State: e.State, Confidence: e.Confidence, Relevance: e.Relevance, Stability: e.Stability, AccessCount: e.AccessCount}
	for _, tag := range e.Tags {
		f.tags = append(f.tags, []byte(tag))
	}
	return f
}
