package clusterwire

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/replication"
)

var stateKey = []byte{0x49, 3}
var haltKey = []byte{0x49, 4}

type disk struct {
	db        *pebble.DB
	close     func()
	retention replication.Retention
	published replication.Position
	installed []replication.State
	onStage   func()
	onPut     func()
}

func newDisk(t *testing.T, history [16]byte) *disk {
	db, err := pebble.Open("store", &pebble.Options{FS: vfs.NewMem()})
	must(t, err)
	closeDB := sync.OnceFunc(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(closeDB)
	d := &disk{db: db, close: closeDB, retention: replication.Retention{Acks: make(map[string]replication.Position)}}
	must(t, d.SyncState(replication.State{HistoryID: history}))
	return d
}

func (d *disk) read(key []byte) ([]byte, error) {
	b, c, err := d.db.Get(key)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(b), c.Close()
}

func (d *disk) Load() (replication.State, error) {
	var state replication.State
	b, err := d.read(stateKey)
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(b, &state)
	return state, err
}

func save(batch *pebble.Batch, state replication.State) error {
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := batch.Set(stateKey, b, nil); err != nil {
		return err
	}
	if state.Halted {
		return batch.Set(haltKey, []byte{1}, nil)
	}
	return batch.Delete(haltKey, nil)
}

func (d *disk) SyncState(state replication.State) error {
	batch := d.db.NewBatch()
	defer batch.Close()
	if err := save(batch, state); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}

func dataKey(seq uint64) []byte { return binary.BigEndian.AppendUint64([]byte{0x50}, seq) }

func proposal(payload string) []codec.ReplicationOp {
	return []codec.ReplicationOp{{Kind: codec.ReplOpSet, Value: []byte(payload)}}
}

func (d *disk) CommitEntry(ctx context.Context, e replication.Entry, s replication.State, _ replication.AuthoritySnapshot, valid func() bool) error {
	b := d.db.NewBatch()
	defer b.Close()
	if err := save(b, s); err != nil {
		return err
	}
	if err := b.Set(dataKey(e.Seq), e.Ops[0].Value, nil); err != nil {
		return err
	}
	raw, err := codec.EncodeReplicationEntry(e.Record())
	if err != nil {
		return err
	}
	if err := b.Set(replication.EntryKey(e.Seq), raw, nil); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !valid() {
		return replication.ErrFenced
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return errors.Join(replication.ErrUncertain, err)
	}
	return nil
}
func (d *disk) Publish(state replication.State) { d.published = state.Head }
func (d *disk) Entry(seq uint64) (replication.Entry, error) {
	b, err := d.read(replication.EntryKey(seq))
	if err != nil {
		return replication.Entry{}, err
	}
	return replication.DecodeEntry(b)
}
func (d *disk) Proof(seq uint64) (replication.Digest, error) {
	if b, err := d.read(replication.ProofKey(seq)); err == nil {
		return replication.Digest(b), nil
	}
	e, err := d.Entry(seq)
	return e.Digest, err
}
func (d *disk) Retention() (replication.Retention, error) {
	r := d.retention
	r.Bytes = (d.published.Seq - r.Floor.Seq) * replication.MaxFrame
	return r, nil
}
func (d *disk) SizeAndAge(uint64) (uint64, time.Duration, error) { return replication.MaxFrame, 0, nil }
func (d *disk) SyncAck(id string, p replication.Position) error  { d.retention.Acks[id] = p; return nil }
func (d *disk) SyncPrune(plan replication.PrunePlan) error {
	b := d.db.NewBatch()
	defer b.Close()
	for _, p := range plan.Retain {
		if err := b.Set(replication.ProofKey(p.Seq), p.Digest[:], nil); err != nil {
			return err
		}
	}
	if err := b.DeleteRange(plan.Start, plan.End, nil); err != nil {
		return err
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	d.retention.Floor = plan.Floor
	return nil
}

type root struct {
	snapshot *pebble.Snapshot
	pos      replication.Position
}

func (d *disk) Pin(context.Context) (replication.PinnedRoot, error) {
	return root{d.db.NewSnapshot(), d.published}, nil
}
func (r root) Position() replication.Position { return r.pos }
func (r root) Close()                         { r.snapshot.Close() }
func (r root) Rows(ctx context.Context) iter.Seq2[replication.Record, error] {
	return func(yield func(replication.Record, error) bool) {
		it, err := r.snapshot.NewIterWithContext(ctx, nil)
		if err != nil {
			yield(replication.Record{}, err)
			return
		}
		defer it.Close()
		for it.First(); it.Valid(); it.Next() {
			if !yield(replication.Record{Key: it.Key(), Value: it.Value()}, nil) {
				return
			}
		}
		if err := it.Error(); err != nil {
			yield(replication.Record{}, err)
		}
	}
}

type stage struct {
	disk  *disk
	batch *pebble.Batch
}

func (d *disk) Stage(context.Context, replication.Manifest) (replication.Stage, error) {
	if d.onStage != nil {
		d.onStage()
	}
	b := d.db.NewBatch()
	if err := b.DeleteRange([]byte{0x50}, []byte{0x51}, nil); err != nil {
		b.Close()
		return nil, err
	}
	return &stage{d, b}, nil
}
func (s *stage) Put(r replication.Record) error {
	if s.disk.onPut != nil {
		s.disk.onPut()
	}
	return s.batch.Set(r.Key, r.Value, nil)
}
func (s *stage) Close() { s.batch.Close() }
func (s *stage) InstallSync(state replication.State, floor replication.Position, _ time.Duration) error {
	if err := save(s.batch, state); err != nil {
		return err
	}
	if err := s.batch.Commit(pebble.Sync); err != nil {
		return err
	}
	s.disk.retention.Floor = floor
	s.disk.installed = append(s.disk.installed, state)
	return nil
}
