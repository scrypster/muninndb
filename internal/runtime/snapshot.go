package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"iter"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/replication"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

type pinnedRoot struct {
	snapshot *storage.VerifiedSnapshot
	head     replication.Position
}

func (j *replicaSink) Pin(ctx context.Context) (replication.PinnedRoot, error) {
	if j.stopped.Load() {
		return nil, replication.ErrFenced
	}
	snap, err := j.runtime.store.ExportSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	head := *j.published.Load()
	if snap.Manifest().Position != (storage.ReplicationPosition{Seq: head.Seq, Digest: head.Digest}) {
		snap.Close()
		return nil, replication.ErrPosition
	}
	return &pinnedRoot{snapshot: snap, head: head}, nil
}
func (p *pinnedRoot) Position() replication.Position { return p.head }
func (p *pinnedRoot) Close()                         { p.snapshot.Close() }
func (p *pinnedRoot) Rows(ctx context.Context) iter.Seq2[replication.Record, error] {
	return func(yield func(replication.Record, error) bool) {
		m := p.snapshot.Manifest()
		manifest, err := json.Marshal(m)
		if !yield(replication.Record{Key: []byte{prefix.DatasetGlobal}, Value: manifest}, err) || err != nil {
			return
		}
		rows, err := p.snapshot.OpenIterator()
		if err != nil {
			yield(replication.Record{}, err)
			return
		}
		defer rows.Close()
		for {
			if err := ctx.Err(); err != nil {
				yield(replication.Record{}, err)
				return
			}
			kv, ok, err := rows.Next()
			if err != nil {
				yield(replication.Record{}, err)
				return
			}
			if !ok {
				break
			}
			if !yield(replication.Record{Key: append([]byte{prefix.VaultAuthoritative}, kv.Key...), Value: kv.Value}, nil) {
				return
			}
		}
		proofs, err := p.snapshot.OpenProofIterator()
		if err != nil {
			yield(replication.Record{}, err)
			return
		}
		defer proofs.Close()
		for {
			if err := ctx.Err(); err != nil {
				yield(replication.Record{}, err)
				return
			}
			proof, ok, err := proofs.Next()
			if err != nil {
				yield(replication.Record{}, err)
				return
			}
			if !ok {
				return
			}
			data, err := codec.EncodeReplicationChainProof(proof)
			if !yield(replication.Record{Key: binary.BigEndian.AppendUint64([]byte{prefix.VaultPrivateState}, proof.Seq), Value: data}, err) || err != nil {
				return
			}
		}
	}
}

type stageIterator[T any] struct {
	ctx   context.Context
	items chan T
}

func (i stageIterator[T]) Next() (T, bool, error) {
	select {
	case item, ok := <-i.items:
		return item, ok, nil
	case <-i.ctx.Done():
		var zero T
		return zero, false, i.ctx.Err()
	}
}
func (i stageIterator[T]) Close() error { return nil }

type snapshotStage struct {
	adapter       *replicaSink
	ctx           context.Context
	cancel        context.CancelFunc
	position      replication.Position
	rows          stageIterator[storage.KV]
	proofs        stageIterator[codec.ReplicationChainProof]
	done          chan struct{}
	snapshot      *storage.VerifiedSnapshot
	err           error
	sendingProofs bool
}

func (j *replicaSink) Stage(ctx context.Context, m replication.Manifest) (replication.Stage, error) {
	run, cancel := context.WithCancel(ctx)
	return &snapshotStage{adapter: j, ctx: run, cancel: cancel, position: m.Position, rows: stageIterator[storage.KV]{run, make(chan storage.KV)}, proofs: stageIterator[codec.ReplicationChainProof]{run, make(chan codec.ReplicationChainProof)}}, nil
}
func (s *snapshotStage) Close() {
	s.cancel()
	if s.done != nil {
		<-s.done
	}
	if s.snapshot != nil {
		s.snapshot.Close()
	}
}

func (s *snapshotStage) Put(r replication.Record) error {
	if s.done == nil {
		if !bytes.Equal(r.Key, []byte{prefix.DatasetGlobal}) {
			return replication.ErrCorrupt
		}
		var m storage.SnapshotManifest
		if err := json.Unmarshal(r.Value, &m); err != nil {
			return err
		}
		opts := s.adapter.opts
		if m.Position != (storage.ReplicationPosition{Seq: s.position.Seq, Digest: s.position.Digest}) || m.DatasetID != opts.DatasetID || m.HistoryID != opts.HistoryID {
			return replication.ErrPosition
		}
		s.done = make(chan struct{})
		go func() {
			defer close(s.done)
			s.snapshot, s.err = storage.StageSnapshot(s.ctx, m, s.rows, s.proofs, opts.SnapshotAuth, opts.FS, opts.Path)
		}()
		return nil
	}
	if r.Key[0] == prefix.VaultAuthoritative && !s.sendingProofs {
		select {
		case s.rows.items <- storage.KV{Key: bytes.Clone(r.Key[1:]), Value: bytes.Clone(r.Value)}:
			return nil
		case <-s.done:
			return s.err
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
	if !s.sendingProofs {
		close(s.rows.items)
		s.sendingProofs = true
	}
	if bytes.Equal(r.Key, replication.ProofKey(s.position.Seq)) {
		close(s.proofs.items)
		<-s.done
		return s.err
	}
	if r.Key[0] != prefix.VaultPrivateState {
		return replication.ErrCorrupt
	}
	proof, err := codec.DecodeReplicationChainProof(r.Value)
	if err != nil {
		return err
	}
	select {
	case s.proofs.items <- proof:
		return nil
	case <-s.done:
		return s.err
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}
func (s *snapshotStage) InstallSync(state replication.State, floor replication.Position, until time.Duration) error {
	j := s.adapter
	if s.snapshot == nil || s.position != floor || state.Head != floor || state.Halted {
		return replication.ErrPosition
	}
	peer, err := j.follow(state, until)
	if err != nil {
		return err
	}
	fence := storage.RoleFence{Role: storage.RoleFollower, LeaderID: peer.PeerID(), Term: peer.Term(), HistoryID: peer.HistoryID(), LeaseValidUntilNs: peer.ValidUntilMonoNs(), LeaseCheck: peer.LiveAt}
	if err := j.runtime.store.UpdateRole(s.ctx, fence); err != nil {
		return err
	}
	if err := j.runtime.store.Cluster().InstallSnapshot(s.ctx, peer, s.snapshot, state); err != nil {
		return err
	}
	j.runtime.HNSW.invalidate(nil)
	return nil
}
