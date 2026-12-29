package replication

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
	"sync/atomic"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

const MaxFrame = 16 << 20

var (
	ErrCorrupt   = errors.New("invalid replication frame")
	ErrNoOp      = errors.New("write produced no mutations")
	ErrGap       = errors.New("fetch missing entries before continuing")
	ErrUncertain = errors.New("uncertain sync, reopen for recovery")
	castagnoli   = crc32.MakeTable(crc32.Castagnoli)
)

type Entry struct {
	HistoryID [16]byte
	Term      uint64
	Position
	PrevDigest  Digest
	TimestampNs int64
	Ops         []codec.ReplicationOp
	CRC32C      uint32
}

func (e Entry) Record() codec.ReplicationEntry {
	return codec.ReplicationEntry{Seq: e.Seq, Term: e.Term, HistoryID: e.HistoryID, TimestampNs: e.TimestampNs, PrevDigest: e.PrevDigest, EntryDigest: e.Digest, Ops: e.Ops}
}

func DecodeEntry(b []byte) (Entry, error) {
	if len(b) > MaxFrame {
		return Entry{}, ErrCorrupt
	}
	r, err := codec.DecodeReplicationEntry(b)
	if err != nil || r.Seq == 0 || r.Term == 0 || r.EntryDigest != r.ComputeEntryDigest() {
		return Entry{}, ErrCorrupt
	}
	return Entry{HistoryID: r.HistoryID, Term: r.Term, Position: Position{r.Seq, r.EntryDigest}, PrevDigest: r.PrevDigest, TimestampNs: r.TimestampNs, Ops: r.Ops, CRC32C: binary.BigEndian.Uint32(b[len(b)-4:])}, nil
}

func (e Entry) valid() bool {
	r := e.Record()
	b, err := codec.EncodeReplicationEntry(r)
	return err == nil && len(b) <= MaxFrame && e.Seq != 0 && e.Term != 0 && e.CRC32C == binary.BigEndian.Uint32(b[len(b)-4:]) && e.Digest == r.ComputeEntryDigest()
}

func EntryKey(seq uint64) []byte { return prefix.ReplicationEntryKey(seq) }
func ProofKey(seq uint64) []byte { return prefix.ReplicationChainProofKey(0, seq) }

type StorageSink interface {
	CommitEntry(context.Context, Entry, State, AuthoritySnapshot, func() bool) error
	Publish(State)
	Pin(context.Context) (PinnedRoot, error)
	Stage(context.Context, Manifest) (Stage, error)
}

type Admission struct {
	node      *Node
	authority AuthoritySnapshot
	done      atomic.Bool
}

func (n *Node) DrainWrites(ctx context.Context) error {
	n.enter()
	n.paused = true
	drained := n.drained
	n.leave()
	if drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (n *Node) Admit() (*Admission, error) {
	n.enter()
	defer n.leave()
	if n.paused || !n.live() {
		return nil, ErrFenced
	}
	if n.accepted == 0 {
		n.drained = make(chan struct{})
	}
	n.accepted++
	return &Admission{node: n, authority: n.authority}, nil
}

func (a *Admission) release() {
	n := a.node
	n.accepted--
	if n.accepted == 0 {
		close(n.drained)
	}
}

func (a *Admission) Cancel() {
	if a.done.Swap(true) {
		return
	}
	a.node.enter()
	defer a.node.leave()
	a.release()
}

type LeaderWrite func(State, AuthoritySnapshot, func() bool) (Position, error)

func (a *Admission) Commit(ctx context.Context, ops []codec.ReplicationOp) (Position, error) {
	return a.CommitWrite(ctx, func(s State, auth AuthoritySnapshot, valid func() bool) (Position, error) {
		r := codec.ReplicationEntry{HistoryID: s.HistoryID, Term: auth.Term, Seq: s.Head.Seq + 1, PrevDigest: s.Head.Digest, Ops: ops}
		r.EntryDigest = r.ComputeEntryDigest()
		buf, err := codec.EncodeReplicationEntry(r)
		if err != nil {
			return Position{}, err
		}
		e, err := DecodeEntry(buf)
		if err != nil {
			return Position{}, err
		}
		s.Head, s.Applied = e.Position, e.Position
		return e.Position, a.node.sink.CommitEntry(ctx, e, s, auth, valid)
	})
}

func (a *Admission) CommitWrite(ctx context.Context, write LeaderWrite) (Position, error) {
	if a.done.Swap(true) {
		return Position{}, ErrFenced
	}
	n := a.node
	n.enter()
	defer n.leave()
	defer a.release()
	valid := func() bool {
		return n.live() && n.authority.Term == a.authority.Term && n.authority.LeaderID == a.authority.LeaderID && n.authority.HistoryID == a.authority.HistoryID
	}
	if !valid() {
		return Position{}, ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return Position{}, err
	}
	if n.state.Head.Seq == math.MaxUint64 || write == nil {
		return Position{}, ErrCorrupt
	}
	s := n.state
	pos, err := write(s, n.authority, valid)
	if errors.Is(err, ErrNoOp) {
		if !valid() {
			return Position{}, ErrFenced
		}
		return s.Head, nil
	}
	if err == nil && (pos.Seq != s.Head.Seq+1 || !pos.valid()) {
		err = errors.Join(ErrUncertain, ErrPosition)
	}
	s.Head, s.Applied = pos, pos
	return n.finishCommit(s, valid, err)
}

func (n *Node) commit(ctx context.Context, e Entry, s State, valid func() bool) (Position, error) {
	s.Head, s.Applied = e.Position, e.Position
	auth := AuthoritySnapshot{LeaderID: s.LeaderID, Term: s.LeaderTerm, HistoryID: s.HistoryID, LeaseUntilMono: n.following.until}
	err := n.sink.CommitEntry(ctx, e, s, auth, valid)
	return n.finishCommit(s, valid, err)
}

func (n *Node) finishCommit(s State, valid func() bool, err error) (Position, error) {
	if err != nil {
		if errors.Is(err, ErrUncertain) {
			if errors.Is(err, ErrHalted) {
				s.Halted = true
				n.state = s
			}
			n.failed = true
			n.fence()
		}
		return Position{}, err
	}
	n.state = s
	if !valid() {
		return Position{}, errors.Join(ErrUncertain, n.halt())
	}
	n.sink.Publish(s)
	if !valid() {
		return Position{}, errors.Join(ErrUncertain, n.halt())
	}
	return s.Head, nil
}

func (n *Node) halt() error {
	n.fence()
	s := n.state
	s.Halted = true
	return errors.Join(ErrHalted, n.save(s))
}
