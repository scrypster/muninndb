package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"
	"unsafe"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/replication"
)

type ClusterStore struct{ store *Store }

func (s *Store) Cluster() ClusterStore { return ClusterStore{s} }

type clusterData struct {
	State     replication.State
	Retention replication.Retention
}

type clusterWrite struct {
	data  clusterData
	valid func() bool
	ctx   context.Context
}

var clusterKey = append(prefix.ReplicationMetaKey(), 1)

func (c ClusterStore) read() (clusterData, error) {
	s := c.store
	root := s.pinCurrentRoot()
	if root == nil {
		return clusterData{}, ErrStoreClosed
	}
	defer s.releaseRoot(root)
	meta, err := loadReplicationMetaReader(root.snap)
	if err != nil {
		return clusterData{}, err
	}
	var data clusterData
	raw, closer, err := root.snap.Get(clusterKey)
	if err == nil {
		defer closer.Close()
		payload, err := codec.DecodeEnvelope(raw, codec.KindReplicationMeta, codec.CurrentVersion)
		if err != nil {
			return clusterData{}, err
		}
		if err := json.Unmarshal(payload, &data); err != nil {
			return clusterData{}, err
		}
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return clusterData{}, err
	} else if meta.Term != 0 || meta.HeadSeq != 0 || meta.AppliedSeq != 0 || root.seq != 0 {
		return clusterData{}, replication.ErrPosition
	}
	if data.Retention.Acks == nil {
		data.Retention.Acks = make(map[string]replication.Position)
	}
	st := &data.State
	st.HistoryID = s.historyID
	st.Term = meta.Term
	st.VotedFor = meta.VotedFor
	st.Head = replication.Position{Seq: meta.HeadSeq, Digest: meta.HeadDigest}
	st.Applied = replication.Position{Seq: meta.AppliedSeq, Digest: meta.AppliedDigest}
	if st.Head != st.Applied || st.Head.Seq != root.seq || data.Retention.Floor.Seq != meta.PruneFloor || meta.PruneFloor > meta.HeadSeq {
		return clusterData{}, replication.ErrPosition
	}
	st.Halted, err = dbHasReplicationHalt(root.snap)
	return data, err
}

func (c ClusterStore) Bootstrap(ctx context.Context) (replication.Position, error) {
	meta, err := c.store.ReplicationMeta()
	if err != nil {
		return replication.Position{}, err
	}
	if meta.Term == 0 && meta.HeadSeq == 0 && meta.AppliedSeq == 0 && meta.LeaderID == "" {
		_, err = c.store.stageBaseline(ctx, RoleFence{Role: RoleUnknown, Term: 1, HistoryID: c.store.HistoryID()})
		if err != nil {
			return replication.Position{}, err
		}
	}
	state, err := c.Load()
	return state.Baseline, err
}

func (c ClusterStore) Load() (replication.State, error) {
	data, err := c.read()
	return data.State, err
}
func (c ClusterStore) Retention() (replication.Retention, error) {
	data, err := c.read()
	return data.Retention, err
}

func (c ClusterStore) Entry(seq uint64) (replication.Entry, error) {
	root := c.store.pinCurrentRoot()
	if root == nil {
		return replication.Entry{}, ErrStoreClosed
	}
	defer c.store.releaseRoot(root)
	raw, closer, err := root.snap.Get(prefix.ReplicationEntryKey(seq))
	if err != nil {
		return replication.Entry{}, err
	}
	defer closer.Close()
	e, err := replication.DecodeEntry(raw)
	if err != nil {
		return replication.Entry{}, err
	}
	if e.Seq != seq || e.HistoryID != c.store.historyID {
		return replication.Entry{}, replication.ErrCorrupt
	}
	return e, nil
}

func (c ClusterStore) Proof(seq uint64) (replication.Digest, error) {
	root := c.store.pinCurrentRoot()
	if root == nil {
		return replication.Digest{}, ErrStoreClosed
	}
	defer c.store.releaseRoot(root)
	meta, err := loadReplicationMetaReader(root.snap)
	if err != nil {
		return replication.Digest{}, err
	}
	raw, closer, err := root.snap.Get(prefix.ReplicationChainProofKey(meta.ProofGen, seq))
	if err != nil {
		return replication.Digest{}, err
	}
	defer closer.Close()
	p, err := codec.DecodeReplicationChainProof(raw)
	if err != nil {
		return replication.Digest{}, err
	}
	if p.Seq != seq || p.HistoryID != c.store.historyID {
		return replication.Digest{}, replication.ErrCorrupt
	}
	return p.EntryDigest, nil
}

func (c ClusterStore) SizeAndAge(seq uint64) (uint64, time.Duration, error) {
	e, err := c.Entry(seq)
	if err != nil {
		return 0, 0, err
	}
	raw, err := codec.EncodeReplicationEntry(e.Record())
	return uint64(len(raw)), time.Duration(c.store.clock.NowUnixNano() - e.TimestampNs), err
}

func (c ClusterStore) SyncState(state replication.State) error {
	data, err := c.read()
	if err != nil {
		return err
	}
	if data.State.Halted && !state.Halted {
		return replication.ErrHalted
	}
	if data.State.Head != state.Head || data.State.Applied != state.Applied || state.HistoryID != c.store.historyID {
		return replication.ErrPosition
	}
	data.State = state
	return c.sync(data)
}

func (c ClusterStore) SyncAck(id string, pos replication.Position) error {
	data, err := c.read()
	if err != nil {
		return err
	}
	data.Retention.Acks[id] = pos
	return c.sync(data)
}

func (c ClusterStore) SyncPrune(plan replication.PrunePlan) error {
	data, err := c.read()
	if err != nil {
		return err
	}
	r := &data.Retention
	if plan.Floor.Seq <= r.Floor.Seq || plan.Floor.Seq > data.State.Head.Seq {
		return replication.ErrPosition
	}
	digest, err := c.Proof(plan.Floor.Seq)
	if err != nil || digest != plan.Floor.Digest {
		return errors.Join(replication.ErrPosition, err)
	}
	for seq := r.Floor.Seq; seq < plan.Floor.Seq; seq++ {
		size, _, err := c.SizeAndAge(seq + 1)
		if err != nil || size > r.Bytes {
			return errors.Join(replication.ErrPosition, err)
		}
		r.Bytes -= size
	}
	r.Floor = plan.Floor
	return c.sync(data)
}

func (c ClusterStore) sync(data clusterData) error {
	env := &writeEnvelope{kind: envClusterState, cluster: &clusterWrite{data: data}, sessionBytes: int64(unsafe.Sizeof(writeEnvelope{})), done: make(chan envelopeResult, 1)}
	if err := c.store.queue.Enqueue(env); err != nil {
		return err
	}
	return (<-env.done).err
}

func (s *Store) fenceAfterSync(cluster *clusterWrite) error {
	var err error
	if cluster != nil {
		st := cluster.data.State
		err = s.persistReplicationHalt(codec.ReplHalt{Reason: "lease_expired_during_sync", PositionKind: "head", LocalSeq: st.Head.Seq, LocalDigest: st.Head.Digest, LeaderID: st.LeaderID, LeaderTerm: st.LeaderTerm})
		err = errors.Join(replication.ErrHalted, err)
	}
	s.fenced.Store(true)
	return errors.Join(ErrStoreFenced, ErrNotLeader, err)
}

func writeClusterData(b *pebble.Batch, m *codec.ReplicationMeta, data clusterData) error {
	st := &data.State
	m.Term, m.VotedFor = st.Term, st.VotedFor
	m.LeaderID = ""
	if st.LeaderTerm == st.Term {
		m.LeaderID = st.LeaderID
	}
	m.HeadSeq, m.HeadDigest = st.Head.Seq, st.Head.Digest
	m.AppliedSeq, m.AppliedDigest = st.Applied.Seq, st.Applied.Digest
	m.PruneFloor = data.Retention.Floor.Seq
	st.Term, st.VotedFor, st.HistoryID, st.Halted = 0, "", [16]byte{}, false
	st.Head, st.Applied = replication.Position{}, replication.Position{}
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	raw, err := codec.EncodeEnvelope(codec.KindReplicationMeta, codec.CurrentVersion, payload)
	if err != nil {
		return err
	}
	if len(raw)+len(clusterKey) > codec.MaxSingleRowBytes {
		return ErrTooLarge
	}
	if err := b.Set(clusterKey, raw, nil); err != nil {
		return err
	}
	return writeMeta(b, *m)
}
func writeEntryMeta(b *pebble.Batch, m *codec.ReplicationMeta, w *clusterWrite, e codec.ReplicationEntry, size int) error {
	if w != nil {
		return w.append(b, m, e, size)
	}
	return writeMeta(b, *m)
}
func writeMeta(b *pebble.Batch, m codec.ReplicationMeta) error {
	meta, err := codec.EncodeReplicationMeta(m)
	if err != nil {
		return err
	}
	return b.Set(prefix.ReplicationMetaKey(), meta, nil)
}

func (w *clusterWrite) check() error {
	if w == nil {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if !w.valid() {
		return replication.ErrFenced
	}
	return nil
}

func (w *clusterWrite) append(b *pebble.Batch, m *codec.ReplicationMeta, e codec.ReplicationEntry, size int) error {
	if size > replication.MaxFrame {
		return ErrTooLarge
	}
	pos := replication.Position{Seq: e.Seq, Digest: e.EntryDigest}
	st := &w.data.State
	if e.HistoryID != st.HistoryID || e.Term > st.Term || st.LeaderTerm != st.Term {
		return replication.ErrPosition
	}
	if st.Head != pos {
		if st.Head.Seq+1 != e.Seq || st.Head.Digest != e.PrevDigest || st.Term != e.Term {
			return replication.ErrPosition
		}
		st.Head, st.Applied = pos, pos
	}
	w.data.Retention.Bytes += uint64(size)
	return writeClusterData(b, m, w.data)
}

func clusterError(err error) error {
	if errors.Is(err, ErrStoreFenced) {
		return errors.Join(replication.ErrUncertain, err)
	}
	if errors.Is(err, ErrNotLeader) {
		return errors.Join(replication.ErrFenced, err)
	}
	return err
}

func (c ClusterStore) Submit(ctx context.Context, g policy.Grant, req Prepared, state replication.State, auth replication.AuthoritySnapshot, valid func() bool) (Commit, replication.Position, error) {
	if req == nil || !req.isPrepared() || localCommand(req.preparedKind()) {
		return Commit{}, replication.Position{}, ErrInvalidRequest
	}
	ret, err := c.Retention()
	if err != nil {
		return Commit{}, replication.Position{}, err
	}
	if err := c.UpdateLeader(ctx, state.Head, auth); err != nil {
		return Commit{}, replication.Position{}, clusterError(err)
	}
	w := &clusterWrite{data: clusterData{state, ret}, valid: valid, ctx: ctx}
	commit, err := c.store.submit(context.WithoutCancel(ctx), g, req, w)
	return commit, w.data.State.Head, clusterError(err)
}

func (c ClusterStore) Apply(ctx context.Context, peer policy.PeerGrant, e replication.Entry, state replication.State, valid func() bool) error {
	ret, err := c.Retention()
	if err != nil {
		return err
	}
	if state.Head != e.Position || state.Applied != e.Position {
		return replication.ErrPosition
	}
	w := &clusterWrite{data: clusterData{state, ret}, valid: valid, ctx: ctx}
	_, err = c.store.apply(context.WithoutCancel(ctx), peer, e.Record(), w)
	return clusterError(err)
}

func (c ClusterStore) InstallSnapshot(ctx context.Context, peer policy.PeerGrant, snap *VerifiedSnapshot, state replication.State) error {
	data := clusterData{State: state, Retention: replication.Retention{Floor: state.Head}}
	return c.store.installSnapshotCommon(ctx, peer, policy.RecoveryGrant{}, false, snap, &clusterWrite{data: data})
}

func (c ClusterStore) UpdateLeader(ctx context.Context, head replication.Position, auth replication.AuthoritySnapshot) error {
	fence := RoleFence{Role: RoleLeader, LeaderID: auth.LeaderID, Term: auth.Term, HistoryID: auth.HistoryID, LeaseValidUntilNs: int64(auth.LeaseUntilMono), ProvenHeadSeq: head.Seq, ProvenHeadDigest: head.Digest}
	return c.store.UpdateRole(ctx, fence)
}
