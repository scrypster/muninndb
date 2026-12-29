package replication

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
	"sync/atomic"

	"github.com/cockroachdb/pebble"
)

const MaxFrame = 16 << 20
const entryOverhead = 32 + 8 + 8 + 32 + 32 + 4

var (
	ErrCorrupt   = errors.New("invalid replication frame")
	ErrGap       = errors.New("fetch missing entries before continuing")
	ErrUncertain = errors.New("uncertain sync, reopen for recovery")
	castagnoli   = crc32.MakeTable(crc32.Castagnoli)
)

type Entry struct {
	HistoryID Digest
	Term      uint64
	Position
	PrevDigest Digest
	Payload    []byte
	CRC32C     uint32
}

func (e Entry) body() []byte {
	b := make([]byte, 0, entryOverhead+len(e.Payload))
	b = append(b, e.HistoryID[:]...)
	b = binary.BigEndian.AppendUint64(b, e.Term)
	b = binary.BigEndian.AppendUint64(b, e.Seq)
	b = append(b, e.PrevDigest[:]...)
	return append(b, e.Payload...)
}

func (e Entry) encoded() []byte {
	b := e.body()
	b = append(b, e.Digest[:]...)
	return binary.BigEndian.AppendUint32(b, e.CRC32C)
}

func (e Entry) valid() bool {
	if e.Seq == 0 || e.Term == 0 || len(e.Payload) > MaxFrame-entryOverhead {
		return false
	}
	b := e.body()
	return e.Digest == sha256.Sum256(b) && e.CRC32C == crc32.Checksum(append(b, e.Digest[:]...), castagnoli)
}

func DecodeEntry(b []byte) (Entry, error) {
	if len(b) < entryOverhead || len(b) > MaxFrame {
		return Entry{}, ErrCorrupt
	}
	e := Entry{
		HistoryID: Digest(b[:32]), Term: binary.BigEndian.Uint64(b[32:40]),
		Position:   Position{binary.BigEndian.Uint64(b[40:48]), Digest(b[len(b)-36:])},
		PrevDigest: Digest(b[48:80]), Payload: b[80 : len(b)-36],
		CRC32C: binary.BigEndian.Uint32(b[len(b)-4:]),
	}
	if !e.valid() {
		return Entry{}, ErrCorrupt
	}
	return e, nil
}

func EntryKey(seq uint64) []byte { return binary.BigEndian.AppendUint64([]byte{0x49, 1}, seq) }
func ProofKey(seq uint64) []byte { return binary.BigEndian.AppendUint64([]byte{0x49, 2}, seq) }

type StorageSink interface {
	Prepare(context.Context, Entry, State) (*pebble.Batch, error)
	Publish(State)
	Pin(context.Context) (PinnedRoot, error)
	Stage(context.Context, Manifest) (Stage, error)
}

type Admission struct {
	node      *Node
	authority AuthoritySnapshot
	done      atomic.Bool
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

func (a *Admission) Commit(ctx context.Context, payload []byte) (Position, error) {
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
	if n.state.Head.Seq == math.MaxUint64 || len(payload) > MaxFrame-entryOverhead {
		return Position{}, ErrCorrupt
	}
	e := Entry{HistoryID: n.state.HistoryID, Term: n.state.Term, PrevDigest: n.state.Head.Digest, Payload: payload}
	e.Seq = n.state.Head.Seq + 1
	b := e.body()
	e.Digest = sha256.Sum256(b)
	e.CRC32C = crc32.Checksum(append(b, e.Digest[:]...), castagnoli)
	return n.commit(ctx, e, valid)
}

func (n *Node) commit(ctx context.Context, e Entry, valid func() bool) (Position, error) {
	s := n.state
	s.Head = e.Position
	s.Applied = e.Position
	batch, err := n.sink.Prepare(ctx, e, s)
	if err != nil {
		return Position{}, err
	}
	defer batch.Close()
	if err := batch.Set(EntryKey(e.Seq), e.encoded(), nil); err != nil {
		return Position{}, err
	}
	if err := ctx.Err(); err != nil {
		return Position{}, err
	}
	if !valid() {
		return Position{}, ErrFenced
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		n.failed = true
		n.fence()
		return Position{}, errors.Join(ErrUncertain, err)
	}
	n.state = s
	if !valid() {
		return Position{}, errors.Join(ErrUncertain, n.halt())
	}
	n.sink.Publish(s)
	if !valid() {
		return Position{}, errors.Join(ErrUncertain, n.halt())
	}
	return e.Position, nil
}

func (n *Node) halt() error {
	n.fence()
	s := n.state
	s.Halted = true
	return errors.Join(ErrHalted, n.save(s))
}
