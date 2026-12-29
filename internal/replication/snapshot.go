package replication

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/migrate"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

const (
	// defaultChunkSize is the target size in bytes for each snapshot chunk.
	defaultChunkSize = 1 << 20 // 1 MB

	// defaultRateLimit is the default transfer rate in bytes/sec.
	defaultRateLimit = 100 * 1024 * 1024 // 100 MB/s

	// maxBatchSize is the maximum Pebble write batch size on the receiver.
	maxBatchSize = 10 * 1024 * 1024 // 10 MB

	// ackTimeout is the maximum time to wait for a TypeSnapAck from the receiver.
	ackTimeout = 30 * time.Second
)

var (
	ErrSnapshotInProgress = errors.New("snapshot: transfer already in progress")
	errIncompleteSnapshot = errors.New("replication: incomplete snapshot. Keep this node out of service until a full snapshot succeeds or re-seed it from a verified copy of the leader's store")
)

// SnapshotSender streams a Pebble snapshot to a remote peer (Cortex side).
type SnapshotSender struct {
	db        *pebble.DB
	repLog    *ReplicationLog
	rateLimit float64 // bytes/sec
	mu        sync.Mutex
	sending   bool
}

// NewSnapshotSender creates a SnapshotSender with default rate limiting.
func NewSnapshotSender(db *pebble.DB, repLog *ReplicationLog) *SnapshotSender {
	return &SnapshotSender{
		db:        db,
		repLog:    repLog,
		rateLimit: defaultRateLimit,
	}
}

// Send takes a Pebble snapshot and streams all KV pairs to conn.
// Returns the SnapshotSeq (the repLog seq at snapshot time).
// Returns ErrSnapshotInProgress if a transfer is already in progress.
func (s *SnapshotSender) Send(ctx context.Context, conn *PeerConn) (uint64, error) {
	s.mu.Lock()
	if s.sending {
		s.mu.Unlock()
		return 0, ErrSnapshotInProgress
	}
	s.sending = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.sending = false
		s.mu.Unlock()
	}()

	// Capture seq BEFORE snapshot — guarantees all entries up to snapshotSeq
	// exist in the snapshot.
	snapshotSeq := s.repLog.CurrentSeq()

	snap := s.db.NewSnapshot()
	defer snap.Close()

	// Count approximate keys for progress reporting.
	totalKeys, err := s.countKeys(ctx, snap)
	if err != nil {
		return 0, fmt.Errorf("snapshot: count keys: %w", err)
	}

	// Send header.
	header := mbp.SnapHeader{
		SchemaVersion: CurrentSchemaVersion,
		SnapshotSeq:   snapshotSeq,
		NodeID:        "", // filled by caller if needed
		TotalKeys:     totalKeys,
		Timestamp:     time.Now().UnixNano(),
	}
	headerPayload, err := msgpack.Marshal(&header)
	if err != nil {
		return 0, fmt.Errorf("snapshot: marshal header: %w", err)
	}
	if err := conn.Send(mbp.TypeSnapHeader, headerPayload); err != nil {
		return 0, fmt.Errorf("snapshot: send header: %w", err)
	}

	// Wait for SnapAck.
	if err := s.waitForAck(ctx, conn); err != nil {
		return 0, fmt.Errorf("snapshot: wait for ack: %w", err)
	}

	// Stream chunks.
	if err := s.streamChunks(ctx, conn, snap); err != nil {
		return 0, fmt.Errorf("snapshot: stream chunks: %w", err)
	}

	// Send complete.
	if err := conn.Send(mbp.TypeSnapComplete, nil); err != nil {
		return 0, fmt.Errorf("snapshot: send complete: %w", err)
	}

	return snapshotSeq, nil
}

// skipFromSnapshot reports whether a key must not be shipped to a joining Lobe.
//
// #826: the snapshot iterated the WHOLE database, so the Cortex shipped its own
// replication log — every entry, each carrying the full key and value of a
// replicated write — to every Lobe, which then held a permanent mirror of it
// that nothing on that node ever read or pruned (the periodic prune is
// leader-gated). Measured on production lobes: 22 GB and 7.5 GB of replication
// log on nodes that serve no stream.
//
// A Lobe never reads the Cortex's entries: it catches up from
// SnapHeader.SnapshotSeq, and if it is later promoted its own followers rejoin
// by snapshot. So the entries are pure freight.
//
// ONLY the log entries are skipped. Replication METADATA still ships — in
// particular the seq counter, so a promoted Lobe continues the cluster's
// sequence numbering instead of restarting at 0 and having every entry it
// emits skipped as "already applied" by a follower whose watermark is higher.
//
// One metadata key is the exception: the refusal record (replHaltKey). It is a
// verdict on the sending node's own history as a follower, it means nothing on
// another node, and a node that received it would start refused. A leader
// holds none (it is removed at promotion), so this is a second lock on a door
// that is already shut.
//
// This filter is only expressible because #726 gave replication its own prefix.
// Under 0x19 it would also have dropped every idempotency receipt.
func skipFromSnapshot(k []byte) bool {
	if len(k) > 0 && k[0] == prefix.ProviderHealth {
		return true
	}
	if _, isEntry := entrySeqFromKey(k); isEntry {
		return true
	}
	return bytes.Equal(k, replHaltKey())
}

// countKeys counts the keys the snapshot will actually ship. It iterates all
// keys (O(n)) and applies the same filter as streamChunks so the progress
// total matches what arrives.
func (s *SnapshotSender) countKeys(ctx context.Context, snap *pebble.Snapshot) (uint64, error) {
	iter, err := snap.NewIter(nil)
	if err != nil {
		return 0, err
	}
	defer iter.Close()

	var count uint64
	for valid := iter.First(); valid; valid = iter.Next() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if skipFromSnapshot(iter.Key()) {
			continue
		}
		count++
	}
	return count, iter.Error()
}

func (s *SnapshotSender) waitForAck(ctx context.Context, conn *PeerConn) error {
	ctx, cancel := context.WithTimeout(ctx, ackTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	frameType, _, err := conn.Receive()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if frameType != mbp.TypeSnapAck {
		return fmt.Errorf("expected TypeSnapAck (0x%02x), got 0x%02x", mbp.TypeSnapAck, frameType)
	}
	return nil
}

// streamChunks iterates the snapshot and sends KV pairs in chunks.
func (s *SnapshotSender) streamChunks(ctx context.Context, conn *PeerConn, snap *pebble.Snapshot) error {
	iter, err := snap.NewIter(nil)
	if err != nil {
		return err
	}
	defer iter.Close()

	var (
		chunkIdx  uint32
		pairs     []mbp.KVPair
		chunkSize int
	)

	sendChunk := func(done bool) error {
		chunk := mbp.SnapChunk{
			ChunkNum:  chunkIdx,
			LastChunk: done,
			Pairs:     pairs,
		}
		payload, err := msgpack.Marshal(&chunk)
		if err != nil {
			return fmt.Errorf("marshal chunk %d: %w", chunkIdx, err)
		}
		if err := sendBulk(ctx, conn, mbp.TypeSnapChunk, payload, "snapshot chunk"); err != nil {
			return fmt.Errorf("send chunk %d: %w", chunkIdx, err)
		}
		return nil
	}

	for valid := iter.First(); valid; valid = iter.Next() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// #826: never ship the Cortex's own log entries — see skipFromSnapshot.
		if skipFromSnapshot(iter.Key()) {
			continue
		}

		// Copy key and value since iterator reuses buffers.
		key := make([]byte, len(iter.Key()))
		copy(key, iter.Key())
		val, err := iter.ValueAndErr()
		if err != nil {
			return err
		}

		pairs = append(pairs, mbp.KVPair{Key: key, Value: bytes.Clone(val)})
		chunkSize += len(key) + len(val)

		if chunkSize >= defaultChunkSize {
			chunkStart := time.Now()
			if err := sendChunk(false); err != nil {
				return err
			}
			s.rateWait(ctx, chunkSize, chunkStart)
			chunkIdx++
			pairs = nil
			chunkSize = 0
		}
	}

	if err := iter.Error(); err != nil {
		return err
	}

	// Send final chunk (may have remaining pairs or be empty).
	if err := sendChunk(true); err != nil {
		return err
	}

	return nil
}

// rateWait sleeps to enforce the rate limit, checking ctx.Done() to avoid
// blocking indefinitely on cancellation.
func (s *SnapshotSender) rateWait(ctx context.Context, chunkBytes int, chunkStart time.Time) {
	if s.rateLimit <= 0 {
		return
	}
	elapsed := time.Since(chunkStart)
	targetDuration := time.Duration(float64(chunkBytes) / s.rateLimit * float64(time.Second))
	sleepDur := targetDuration - elapsed
	if sleepDur <= 0 {
		return
	}

	timer := time.NewTimer(sleepDur)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// SnapshotReceiver reads a snapshot stream and writes it to local Pebble (Lobe side).
type SnapshotReceiver struct {
	applier *Applier
	epoch   []byte
	join    *snapshotJoin
}

type snapshotJoin struct {
	store    *EpochStore
	expected uint64
	leader   uint64
}

// NewSnapshotReceiver creates a SnapshotReceiver.
func NewSnapshotReceiver(db *pebble.DB) *SnapshotReceiver {
	return &SnapshotReceiver{applier: NewApplier(db)}
}

// WipeForResnapshot deletes all keys from the local Pebble DB to prepare for
// a fresh snapshot, preventing orphaned keys from a prior partial snapshot
// from surviving into the new state. Each batch is committed with Sync.
func (r *SnapshotReceiver) WipeForResnapshot() error {
	r.epoch = nil
	if err := r.applier.storeSnapshotPosition(nil); err != nil {
		return err
	}
	iter, err := r.applier.db.NewIter(nil)
	if err != nil {
		return fmt.Errorf("snapshot wipe: new iter: %w", err)
	}
	defer iter.Close()

	batch := r.applier.db.NewBatch()
	defer batch.Close()
	batchSize := 0

	epochKey, schemaKey := clusterEpochKey(), schemaVersionKey()
	for valid := iter.First(); valid; valid = iter.Next() {
		k := iter.Key()
		// Preserve the exact epoch and schema keys — they are fencing state, not
		// snapshot data, and wiping it would make a re-snapshotting node (e.g. a
		// deferring ex-primary) restart at epoch 0 (#531 PR3). KEEP the exact-key
		// match. The historical reason was that 0x19 was overloaded with
		// idempotency receipts (#726 has since moved replication to its own
		// prefix), but the exact match is still what we want: a prefix skip over
		// the whole replication namespace would strand the OLD log entries and
		// the old lastApplied watermark across a re-snapshot.
		if bytes.Equal(k, epochKey) || bytes.Equal(k, schemaKey) || bytes.Equal(k, snapCompleteKey) ||
			(len(k) > 0 && k[0] == prefix.ProviderHealth) {
			continue
		}
		if err := batch.Delete(k, nil); err != nil {
			return fmt.Errorf("snapshot wipe: delete: %w", err)
		}
		batchSize += len(k)
		if batchSize >= maxBatchSize {
			if err := batch.Commit(pebble.Sync); err != nil {
				return fmt.Errorf("snapshot wipe: commit batch: %w", err)
			}
			batch.Reset()
			batchSize = 0
		}
	}
	if err := iter.Error(); err != nil {
		return fmt.Errorf("snapshot wipe: scan: %w", err)
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return fmt.Errorf("snapshot wipe: commit final: %w", err)
	}
	return nil
}

// Receive reads a snapshot stream from conn and writes all KV pairs to local Pebble.
// Returns the SnapshotSeq from the SnapHeader (Lobe catches up from snapshotSeq+1).
func (r *SnapshotReceiver) Receive(ctx context.Context, conn *PeerConn) (uint64, error) {
	// Read header.
	headerType, headerPayload, err := conn.Receive()
	if err != nil {
		return 0, fmt.Errorf("snapshot recv: read header: %w", err)
	}
	if headerType != mbp.TypeSnapHeader {
		return 0, fmt.Errorf("snapshot recv: expected TypeSnapHeader (0x%02x), got 0x%02x", mbp.TypeSnapHeader, headerType)
	}

	var header mbp.SnapHeader
	if err := msgpack.Unmarshal(headerPayload, &header); err != nil {
		return 0, fmt.Errorf("snapshot recv: unmarshal header: %w", err)
	}

	if header.SchemaVersion > CurrentSchemaVersion {
		return 0, fmt.Errorf("snapshot schema %d is newer than supported schema %d", header.SchemaVersion, CurrentSchemaVersion)
	}
	if r.join != nil && r.join.store.Load() != r.join.expected {
		return 0, fmt.Errorf("snapshot recv: local epoch changed before transfer")
	}
	if err := r.WipeForResnapshot(); err != nil {
		return 0, fmt.Errorf("snapshot recv: pre-wipe: %w", err)
	}

	// Send ack.
	if err := conn.Send(mbp.TypeSnapAck, nil); err != nil {
		return 0, fmt.Errorf("snapshot recv: send ack: %w", err)
	}

	var nextChunk uint32
	var received uint64
	var lastChunk bool
	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
		}

		frameType, payload, err := conn.Receive()
		if err != nil {
			return 0, fmt.Errorf("snapshot recv: read chunk: %w", err)
		}

		if frameType == mbp.TypeSnapComplete {
			if !lastChunk || received != header.TotalKeys {
				return 0, fmt.Errorf("snapshot recv: incomplete snapshot: received %d of %d keys, last chunk %t", received, header.TotalKeys, lastChunk)
			}
			break
		}

		if frameType != mbp.TypeSnapChunk {
			return 0, fmt.Errorf("snapshot recv: expected TypeSnapChunk (0x%02x), got 0x%02x", mbp.TypeSnapChunk, frameType)
		}

		var chunk mbp.SnapChunk
		if err := msgpack.Unmarshal(payload, &chunk); err != nil {
			return 0, fmt.Errorf("snapshot recv: unmarshal chunk: %w", err)
		}

		if lastChunk || chunk.ChunkNum != nextChunk {
			return 0, fmt.Errorf("snapshot recv: unexpected chunk %d after %d chunks", chunk.ChunkNum, nextChunk)
		}
		nextChunk++
		lastChunk = chunk.LastChunk
		received += uint64(len(chunk.Pairs))
		if err := r.applyChunk(chunk.Pairs); err != nil {
			return 0, fmt.Errorf("snapshot recv: apply chunk %d: %w", chunk.ChunkNum, err)
		}
	}

	if err := r.finishSnapshot(header.SnapshotSeq); err != nil {
		return 0, fmt.Errorf("snapshot recv: finish: %w", err)
	}
	return header.SnapshotSeq, nil
}

func (r *SnapshotReceiver) applyChunk(pairs []mbp.KVPair) error {
	batch := r.applier.db.NewBatch()
	defer batch.Close()
	batchSize := 0
	schemaKey, cursorKey := schemaVersionKey(), lastAppliedKey()
	epochKey, roleKey := clusterEpochKey(), nodeRoleKey()
	for _, kv := range pairs {
		if bytes.Equal(kv.Key, epochKey) {
			r.epoch = bytes.Clone(kv.Value)
			continue
		}
		if bytes.Equal(kv.Key, snapCompleteKey) || bytes.Equal(kv.Key, schemaKey) ||
			bytes.Equal(kv.Key, cursorKey) || bytes.Equal(kv.Key, roleKey) ||
			(len(kv.Key) > 0 && kv.Key[0] == prefix.ProviderHealth) {
			continue
		}
		if err := batch.Set(kv.Key, kv.Value, nil); err != nil {
			return err
		}
		batchSize += len(kv.Key) + len(kv.Value)
		if batchSize >= maxBatchSize {
			if err := batch.Commit(pebble.NoSync); err != nil {
				return err
			}
			batch.Reset()
			batchSize = 0
		}
	}
	if batch.Empty() {
		return nil
	}
	return batch.Commit(pebble.NoSync)
}

func (r *SnapshotReceiver) finishSnapshot(seq uint64) error {
	if r.epoch != nil {
		if len(r.epoch) != 8 {
			return fmt.Errorf("snapshot: invalid epoch length %d", len(r.epoch))
		}
		if epoch := binary.BigEndian.Uint64(r.epoch); r.join != nil && epoch != r.join.leader {
			return fmt.Errorf("snapshot: epoch %d differs from join epoch %d", epoch, r.join.leader)
		}
	}
	runner := migrate.NewRunner(r.applier.db)
	migrate.RegisterMigrations(runner)
	applied, err := runner.Run()
	if err != nil {
		return err
	}
	if applied == 0 {
		if err := migrate.RekeyRelationshipPredicateHash(r.applier.db); err != nil {
			return err
		}
	}
	return r.applier.storeSnapshotPosition(&snapshotPosition{seq: seq, epoch: r.epoch, join: r.join})
}

func snapshotState(db *pebble.DB) (complete bool, err error) {
	val, closer, err := db.Get(snapCompleteKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("snapshot: read completion marker: %w", err)
	}
	defer closer.Close()
	if len(val) != 8 {
		return false, errIncompleteSnapshot
	}
	return true, nil
}

func (r *SnapshotReceiver) IsSnapshotComplete() bool {
	complete, _ := snapshotState(r.applier.db)
	return complete
}
