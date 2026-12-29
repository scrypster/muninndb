package storage

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/work"
)

type envelopeKind uint8

const (
	envClientCommand        envelopeKind = 1
	envReplicaApply         envelopeKind = 2
	envInstallSnap          envelopeKind = 3
	envInstallRecoverySnap  envelopeKind = 4
	envUpdateRole           envelopeKind = 5
	envSetHalt              envelopeKind = 6
	envAnchorStandalone     envelopeKind = 7
	envBeginSnapshotInstall envelopeKind = 8
	envEndSnapshotInstall   envelopeKind = 9
	envClusterState         envelopeKind = 10
)

type stagedSnapshotCommit struct {
	cluster               *clusterWrite
	installToken          uint64
	manifest              SnapshotManifest
	stagedPhysDataset     [16]byte
	stagedProofGen        uint64
	maxVecSeq             uint64
	firstProofSeq         uint64
	pinnedActiveSeq       uint64
	pinnedDatasetID       [16]byte
	pinnedPhysicalDataset [16]byte
	pinnedLocalHeadSeq    uint64
	pinnedLocalHeadDigest [32]byte
	pinnedProofGen        uint64
	vaultIncarnations     map[[16]byte][16]byte
	vaultNames            map[string][16]byte
	retiredPages          map[retiredPageKey]codec.RetiredBitmapPage
	aborted               atomic.Bool
}

type stagedAnchorCommit struct {
	pinnedActiveSeq       uint64
	pinnedDatasetID       [16]byte
	pinnedPhysicalDataset [16]byte
	anchorDigest          [32]byte
}

type snapshotInstallBeginResult struct {
	pinnedRoot       *snapshotRoot
	pinnedReplMeta   codec.ReplicationMeta
	pinnedHeadSeq    uint64
	pinnedHeadDigest [32]byte
}

type writeEnvelope struct {
	cluster       *clusterWrite
	kind          envelopeKind
	vaultID       [16]byte
	priority      PriorityClass
	bytes         int64
	sessionBytes  int64
	grant         policy.Grant
	prepared      Prepared
	ticket        work.Ticket
	peerGrant     policy.PeerGrant
	recoveryGrant policy.RecoveryGrant
	hasRecovery   bool
	allowRollback bool
	installToken  uint64
	replEntry     codec.ReplicationEntry
	stagedSnap    *stagedSnapshotCommit
	stagedAnchor  *stagedAnchorCommit
	roleFence     RoleFence
	replHalt      codec.ReplHalt
	aborted       atomic.Bool
	done          chan envelopeResult
}

func (e *writeEnvelope) totalBytes() int64 {
	return addSaturatingBytes(e.bytes, e.sessionBytes)
}

type envelopeResult struct {
	commit       Commit
	pos          ReplicationPosition
	installBegin *snapshotInstallBeginResult
	err          error
}

type admissionQueue struct {
	mu                sync.Mutex
	closed            bool
	maxEnvelopes      int
	maxBytes          int64
	maxSingleBytes    int64
	groupDelay        time.Duration
	groupMaxReqs      int
	groupMaxBytes     int64
	curEnvelopes      int
	curBytes          int64
	systemQueue       []*writeEnvelope
	interOrder        [][16]byte
	interQueues       map[[16]byte][]*writeEnvelope
	interCursor       int
	maintOrder        [][16]byte
	maintQueues       map[[16]byte][]*writeEnvelope
	maintCursor       int
	interactiveStreak int
	notifyCh          chan struct{}
}

func newAdmissionQueue(opts Options) *admissionQueue {
	maxEnv := opts.QueueMaxEnvelopes
	if maxEnv <= 0 {
		maxEnv = DefaultQueueMaxEnvelopes
	}
	maxBytes := opts.QueueMaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultQueueMaxBytes
	}
	maxSingle := opts.MaxSingleCommandBytes
	if maxSingle <= 0 || maxSingle > DefaultMaxSingleCommandBytes {
		maxSingle = DefaultMaxSingleCommandBytes
	}
	groupDelay := opts.GroupCommitDelay
	if groupDelay == 0 {
		groupDelay = DefaultGroupCommitDelay
	} else if groupDelay < 0 {
		groupDelay = 0
	}
	groupMaxReqs := opts.GroupCommitMaxReqs
	if groupMaxReqs <= 0 {
		groupMaxReqs = DefaultGroupCommitMaxReqs
	}
	groupMaxBytes := opts.GroupCommitMaxBytes
	if groupMaxBytes <= 0 {
		groupMaxBytes = DefaultGroupCommitMaxBytes
	}
	return &admissionQueue{
		maxEnvelopes:   maxEnv,
		maxBytes:       maxBytes,
		maxSingleBytes: maxSingle,
		groupDelay:     groupDelay,
		groupMaxReqs:   groupMaxReqs,
		groupMaxBytes:  groupMaxBytes,
		interQueues:    make(map[[16]byte][]*writeEnvelope),
		maintQueues:    make(map[[16]byte][]*writeEnvelope),
		notifyCh:       make(chan struct{}),
	}
}

func (q *admissionQueue) Enqueue(env *writeEnvelope) error {
	if env.bytes > q.maxSingleBytes || env.sessionBytes > q.maxSingleBytes {
		return ErrTooLarge
	}
	total := env.totalBytes()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return ErrStoreClosed
	}
	if q.curEnvelopes+1 > q.maxEnvelopes || addSaturatingBytes(q.curBytes, total) > q.maxBytes {
		return ErrOverloaded
	}
	q.curEnvelopes++
	q.curBytes = addSaturatingBytes(q.curBytes, total)
	switch env.kind {
	case envClientCommand:
		if env.priority == PriorityMaintenance {
			if len(q.maintQueues[env.vaultID]) == 0 {
				q.maintOrder = append(q.maintOrder, env.vaultID)
			}
			q.maintQueues[env.vaultID] = append(q.maintQueues[env.vaultID], env)
		} else {
			if len(q.interQueues[env.vaultID]) == 0 {
				q.interOrder = append(q.interOrder, env.vaultID)
			}
			q.interQueues[env.vaultID] = append(q.interQueues[env.vaultID], env)
		}
	default:
		q.systemQueue = append(q.systemQueue, env)
	}
	q.signalLocked()
	return nil
}

func (q *admissionQueue) EnqueueControl(env *writeEnvelope) error {
	total := env.totalBytes()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return ErrStoreClosed
	}
	q.curEnvelopes++
	q.curBytes = addSaturatingBytes(q.curBytes, total)
	q.systemQueue = append(q.systemQueue, env)
	q.signalLocked()
	return nil
}

func (q *admissionQueue) Close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.signalLocked()
	}
	q.mu.Unlock()
}

func (q *admissionQueue) DrainRemaining(err error) {
	q.mu.Lock()
	var remaining []*writeEnvelope
	remaining = append(remaining, q.systemQueue...)
	q.systemQueue = nil
	for _, vid := range q.interOrder {
		remaining = append(remaining, q.interQueues[vid]...)
		delete(q.interQueues, vid)
	}
	q.interOrder = nil
	for _, vid := range q.maintOrder {
		remaining = append(remaining, q.maintQueues[vid]...)
		delete(q.maintQueues, vid)
	}
	q.maintOrder = nil
	q.curEnvelopes = 0
	q.curBytes = 0
	q.mu.Unlock()

	for _, env := range remaining {
		env.done <- envelopeResult{err: err}
	}
}

func (q *admissionQueue) PopBatch(ctx context.Context) ([]*writeEnvelope, bool) {
	q.mu.Lock()
	for q.curEnvelopes == 0 && !q.closed {
		ch := q.notifyCh
		q.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, false
		}
		q.mu.Lock()
	}
	if q.curEnvelopes == 0 && q.closed {
		q.mu.Unlock()
		return nil, false
	}

	first := q.popOneLocked()
	if first == nil {
		q.mu.Unlock()
		return nil, false
	}
	if first.cluster != nil || first.kind != envClientCommand || first.totalBytes() > q.groupMaxBytes {
		q.mu.Unlock()
		return []*writeEnvelope{first}, true
	}

	batch := make([]*writeEnvelope, 0, min(q.groupMaxReqs, 16))
	batch = append(batch, first)
	batchBytes := first.totalBytes()

	q.fillBatchLocked(&batch, &batchBytes)
	if q.groupDelay <= 0 || len(batch) >= q.groupMaxReqs || batchBytes >= q.groupMaxBytes || q.closed || len(q.systemQueue) > 0 {
		q.mu.Unlock()
		return batch, true
	}

	ch := q.notifyCh
	delay := q.groupDelay
	q.mu.Unlock()

	timer := time.NewTimer(delay)
	defer timer.Stop()

	for {
		select {
		case <-ch:
		case <-timer.C:
			return batch, true
		case <-ctx.Done():
			return batch, true
		}
		q.mu.Lock()
		q.fillBatchLocked(&batch, &batchBytes)
		done := len(batch) >= q.groupMaxReqs || batchBytes >= q.groupMaxBytes || q.closed || len(q.systemQueue) > 0
		ch = q.notifyCh
		q.mu.Unlock()
		if done {
			return batch, true
		}
	}
}

func (q *admissionQueue) fillBatchLocked(batch *[]*writeEnvelope, batchBytes *int64) {
	for len(*batch) < q.groupMaxReqs && *batchBytes < q.groupMaxBytes && len(q.systemQueue) == 0 {
		next := q.peekNextClientLocked()
		if next == nil || next.cluster != nil || next.totalBytes() > q.groupMaxBytes || addSaturatingBytes(*batchBytes, next.totalBytes()) > q.groupMaxBytes {
			return
		}
		popped := q.popNextClientLocked()
		*batch = append(*batch, popped)
		*batchBytes = addSaturatingBytes(*batchBytes, popped.totalBytes())
	}
}

func (q *admissionQueue) peekNextClientFitsLocked(batchBytes int64) bool {
	next := q.peekNextClientLocked()
	return next != nil && next.totalBytes() <= q.groupMaxBytes && addSaturatingBytes(batchBytes, next.totalBytes()) <= q.groupMaxBytes
}

func (q *admissionQueue) popOneLocked() *writeEnvelope {
	if len(q.systemQueue) > 0 {
		env := q.systemQueue[0]
		q.systemQueue[0] = nil
		q.systemQueue = q.systemQueue[1:]
		q.curEnvelopes--
		q.curBytes -= env.totalBytes()
		return env
	}
	return q.popNextClientLocked()
}

func (q *admissionQueue) chooseMaintLocked() bool {
	hasInter := len(q.interOrder) > 0
	hasMaint := len(q.maintOrder) > 0
	if !hasMaint {
		return false
	}
	if !hasInter {
		return true
	}
	return q.interactiveStreak >= DefaultMaintenanceInterval-1
}

func (q *admissionQueue) peekNextClientLocked() *writeEnvelope {
	if q.chooseMaintLocked() {
		if len(q.maintOrder) == 0 {
			return nil
		}
		idx := q.maintCursor % len(q.maintOrder)
		return q.maintQueues[q.maintOrder[idx]][0]
	}
	if len(q.interOrder) == 0 {
		return nil
	}
	idx := q.interCursor % len(q.interOrder)
	return q.interQueues[q.interOrder[idx]][0]
}

func (q *admissionQueue) popNextClientLocked() *writeEnvelope {
	if q.chooseMaintLocked() {
		env := popRoundRobin(&q.maintOrder, q.maintQueues, &q.maintCursor)
		q.interactiveStreak = 0
		q.curEnvelopes--
		q.curBytes -= env.totalBytes()
		return env
	}
	if len(q.interOrder) == 0 {
		return nil
	}
	env := popRoundRobin(&q.interOrder, q.interQueues, &q.interCursor)
	if len(q.maintOrder) > 0 {
		q.interactiveStreak++
	} else {
		q.interactiveStreak = 0
	}
	q.curEnvelopes--
	q.curBytes -= env.totalBytes()
	return env
}

func popRoundRobin(order *[][16]byte, queues map[[16]byte][]*writeEnvelope, cursor *int) *writeEnvelope {
	idx := *cursor % len(*order)
	vid := (*order)[idx]
	list := queues[vid]
	env := list[0]
	list[0] = nil
	list = list[1:]
	if len(list) == 0 {
		delete(queues, vid)
		*order = append((*order)[:idx], (*order)[idx+1:]...)
		if len(*order) == 0 {
			*cursor = 0
		} else {
			*cursor = idx % len(*order)
		}
	} else {
		queues[vid] = list
		*cursor = (idx + 1) % len(*order)
	}
	return env
}

func (q *admissionQueue) signalLocked() {
	close(q.notifyCh)
	q.notifyCh = make(chan struct{})
}
