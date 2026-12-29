package replication

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"hash/crc32"
	"iter"
	"time"
)

type Manifest struct {
	Position Position
	Count    uint64
	Digest   Digest
}

type Record struct{ Key, Value []byte }
type Chunk struct {
	Record
	CRC32C uint32
}

type PinnedRoot interface {
	Position() Position
	Rows(context.Context) iter.Seq2[Record, error]
	Close()
}

type Snapshot interface {
	Manifest() Manifest
	Chunks(context.Context) iter.Seq2[Chunk, error]
	Close()
}

type Stage interface {
	Put(Record) error
	InstallSync(state State, floor Position, leaseUntil time.Duration) error
	Close()
}

type sender struct {
	root     PinnedRoot
	manifest Manifest
}

func (s *sender) Close()             { s.root.Close() }
func (s *sender) Manifest() Manifest { return s.manifest }

func (r Record) replicated() bool {
	if len(r.Key) == 0 {
		return false
	}
	k := r.Key[0]
	return k == 0x48 || k >= 0x50 && k <= 0x52
}

func (r Record) frame() []byte {
	b := binary.BigEndian.AppendUint64(nil, uint64(len(r.Key)))
	b = append(b, r.Key...)
	b = binary.BigEndian.AppendUint64(b, uint64(len(r.Value)))
	return append(b, r.Value...)
}

func manifestHash(p Position) hash.Hash {
	h := sha256.New()
	h.Write(binary.BigEndian.AppendUint64(nil, p.Seq))
	h.Write(p.Digest[:])
	return h
}

func (n *Node) snapshot(ctx context.Context) (Snapshot, error) {
	root, err := n.sink.Pin(ctx)
	if err != nil {
		return nil, err
	}
	if root.Position() != n.state.Head {
		root.Close()
		return nil, ErrPosition
	}
	n.leave()
	defer n.enter()
	return NewSnapshot(ctx, root)
}

func NewSnapshot(ctx context.Context, root PinnedRoot) (Snapshot, error) {
	s := &sender{root: root, manifest: Manifest{Position: root.Position()}}
	h := manifestHash(s.manifest.Position)
	for chunk, err := range s.Chunks(ctx) {
		if err != nil {
			s.Close()
			return nil, err
		}
		h.Write(chunk.frame())
		s.manifest.Count++
	}
	s.manifest.Digest = Digest(h.Sum(nil))
	return s, nil
}

func (s *sender) Chunks(ctx context.Context) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		for r, err := range s.root.Rows(ctx) {
			if err != nil {
				yield(Chunk{}, err)
				return
			}
			if !r.replicated() {
				continue
			}
			if len(r.Key)+len(r.Value) > MaxFrame-20 {
				yield(Chunk{}, ErrCorrupt)
				return
			}
			if !yield(Chunk{r, crc32.Checksum(r.frame(), castagnoli)}, nil) {
				return
			}
		}
	}
}

func (n *Node) install(ctx context.Context, link stream, local State, snap Snapshot, m Manifest) error {
	stage, err := n.sink.Stage(ctx, m)
	if err != nil {
		return err
	}
	defer stage.Close()
	h := manifestHash(m.Position)
	var count uint64
	var last []byte
	for c, err := range snap.Chunks(ctx) {
		if err != nil {
			return err
		}
		if !c.replicated() || len(c.Key)+len(c.Value) > MaxFrame-20 || bytes.Compare(last, c.Key) >= 0 || count >= m.Count {
			return ErrCorrupt
		}
		frame := c.frame()
		if crc32.Checksum(frame, castagnoli) != c.CRC32C {
			return ErrCorrupt
		}
		if err := stage.Put(c.Record); err != nil {
			return err
		}
		last = bytes.Clone(c.Key)
		h.Write(frame)
		count++
	}
	if count != m.Count || Digest(h.Sum(nil)) != m.Digest {
		return ErrCorrupt
	}
	if err := stage.Put(Record{ProofKey(m.Position.Seq), m.Position.Digest[:]}); err != nil {
		return err
	}
	start := n.clock.Mono()
	r, err := n.call(ctx, link.leader, Request{Op: Validate, Term: link.term, Position: m.Position})
	if err != nil {
		return err
	}
	n.enter()
	defer n.leave()
	if n.failed || n.state != local || n.following != link || r.State.Term != link.term || r.State.LeaderID != link.leader || r.Remaining <= 0 || time.Duration(r.Remaining) > n.cfg.GrantDuration {
		return ErrFenced
	}
	link.until = deadline(start, n.conservative(time.Duration(r.Remaining)))
	if !link.live(n) {
		return ErrRediscover
	}
	local.Applied = m.Position
	local.Head = m.Position
	local.InstallingSnapshot = false
	if err := stage.InstallSync(local, m.Position, link.until); err != nil {
		if errors.Is(err, ErrHalted) {
			local.Halted = true
			n.state = local
		}
		n.failed = true
		n.fence()
		return errors.Join(ErrUncertain, err)
	}
	n.state = local
	if !link.live(n) {
		return errors.Join(ErrUncertain, n.halt())
	}
	n.following = link
	n.sink.Publish(local)
	return nil
}
