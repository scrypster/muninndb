package replication

import (
	"context"
	"errors"
	"math"
	"time"
)

const (
	SoftLimit = 512 << 20
	HardLimit = 1 << 30
	MaxAge    = 24 * time.Hour
)

type Retention struct {
	Floor Position
	Bytes uint64
	Acks  map[string]Position
}

type PrunePlan struct {
	Start, End []byte
	Floor      Position
	Retain     []Position
}

type LogStore interface {
	Entry(uint64) (Entry, error)
	Proof(uint64) (Digest, error)
	Retention() (Retention, error)
	SizeAndAge(uint64) (uint64, time.Duration, error)
	SyncAck(string, Position) error
	SyncPrune(PrunePlan) error
}

func (n *Node) proven(p Position) bool {
	if !p.valid() || p.Seq > n.state.Head.Seq {
		return false
	}
	if p.Seq == n.state.Head.Seq {
		return p == n.state.Head
	}
	if p == (Position{}) || p == n.cfg.Anchor {
		return true
	}
	d, err := n.log.Proof(p.Seq)
	if err == nil {
		return d == p.Digest
	}
	r, err := n.log.Retention()
	return err == nil && p == r.Floor
}

func (n *Node) syncAck(r Retention, id string, p Position) error {
	if prev, ok := r.Acks[id]; ok && prev.Seq >= p.Seq {
		if prev.Seq == p.Seq && prev != p {
			return ErrPosition
		}
		return nil
	}
	return n.log.SyncAck(id, p)
}

type PeerStatus struct {
	ID               string
	Durable          Position
	Lag              uint64
	SnapshotRequired bool
}

func (n *Node) Peers() ([]PeerStatus, error) {
	n.enter()
	defer n.leave()
	if n.log == nil {
		return nil, ErrFenced
	}
	r, err := n.log.Retention()
	if err != nil {
		return nil, err
	}
	var peers []PeerStatus
	for _, m := range n.cfg.Members {
		if m.ID == n.cfg.ID || m.Role == Sentinel {
			continue
		}
		p := r.Acks[m.ID]
		if p.Seq > n.state.Head.Seq {
			return nil, ErrPosition
		}
		peers = append(peers, PeerStatus{m.ID, p, n.state.Head.Seq - p.Seq, p.Seq < r.Floor.Seq})
	}
	return peers, nil
}

func (n *Node) Prune(ctx context.Context) error {
	auth, err := n.Authority()
	if err != nil {
		return err
	}
	for {
		more, err := n.pruneWindow(ctx, auth.Term)
		if err != nil || !more {
			return err
		}
	}
}

const pruneWindowSize = 256

func (n *Node) pruneWindow(ctx context.Context, term uint64) (bool, error) {
	n.enter()
	defer n.leave()
	if !n.live() || n.state.Term != term {
		return false, ErrFenced
	}
	r, err := n.log.Retention()
	if err != nil {
		return false, err
	}
	minAck := n.state.Head.Seq
	var retain []Position
	for _, m := range n.cfg.Members {
		if m.ID == n.cfg.ID || m.Role == Sentinel {
			continue
		}
		p := r.Acks[m.ID]
		if p != (Position{}) {
			if !n.proven(p) {
				return false, ErrPosition
			}
			retain = append(retain, p)
		}
		minAck = min(minAck, p.Seq)
	}
	floor := r.Floor.Seq
	remaining := r.Bytes
	for floor < n.state.Head.Seq && floor-r.Floor.Seq < pruneWindowSize {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		size, age, err := n.log.SizeAndAge(floor + 1)
		if err != nil {
			return false, err
		}
		if size == 0 || size > remaining {
			return false, errors.New("invalid log accounting")
		}
		if remaining <= HardLimit && (floor >= minAck || remaining <= SoftLimit && age < MaxAge) {
			break
		}
		remaining -= size
		floor++
	}
	if floor == r.Floor.Seq {
		return false, nil
	}
	digest, err := n.log.Proof(floor)
	if err != nil {
		return false, err
	}
	boundary := Position{floor, digest}
	if !n.proven(boundary) {
		return false, ErrPosition
	}
	end := []byte{0x49, 2}
	if floor != math.MaxUint64 {
		end = EntryKey(floor + 1)
	}
	if !n.live() || n.state.Term != term {
		return false, ErrFenced
	}
	return floor-r.Floor.Seq == pruneWindowSize, n.log.SyncPrune(PrunePlan{EntryKey(r.Floor.Seq + 1), end, boundary, append(retain, boundary)})
}
