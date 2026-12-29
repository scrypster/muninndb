package replication

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
)

type Digest [32]byte

type Role uint8

const (
	RoleUnknown Role = iota
	Cortex
	Lobe
	Sentinel
	Observer
)

func (r Role) candidate() bool { return r == Cortex || r == Lobe }

const (
	PeerProtocol  = 3
	StorageSchema = 3
)

type Version struct {
	PeerProtocol, StorageSchema uint32
	ManifestDigest              Digest
}

type IncompatibleVersionError struct{ Required, Offered Version }

func (e *IncompatibleVersionError) Error() string {
	return fmt.Sprintf("requires peer protocol %d, storage schema %d and migration manifest %x", e.Required.PeerProtocol, e.Required.StorageSchema, e.Required.ManifestDigest)
}

func (e *IncompatibleVersionError) HTTPStatus() int { return http.StatusUpgradeRequired }

var ErrAuthentication = errors.New("invalid or superseded peer session")

type Hello struct {
	NodeID, ClusterID string
	Role              Role
	MembershipGen     uint64
	Version           Version
	Nonce             Digest
}

type Challenge struct {
	Hello Hello
	Proof Digest
}

type exchange struct {
	node          *Node
	first, second Hello
	used          atomic.Bool
}

type Initiator struct {
	exchange
	peer   string
	joined atomic.Bool
}
type Responder struct{ exchange }

func (n *Node) hello() Hello {
	h := Hello{NodeID: n.cfg.ID, ClusterID: n.cfg.ClusterID, Role: n.members[n.cfg.ID], MembershipGen: n.cfg.MembershipGen, Version: n.version()}
	rand.Read(h.Nonce[:])
	return h
}

func (n *Node) version() Version { return Version{PeerProtocol, StorageSchema, n.cfg.ManifestDigest} }

func (n *Node) check(h Hello) error {
	if h.Version != n.version() {
		return &IncompatibleVersionError{n.version(), h.Version}
	}
	if h.Nonce == (Digest{}) || h.ClusterID != n.cfg.ClusterID || h.MembershipGen != n.cfg.MembershipGen || h.NodeID == n.cfg.ID || h.Role == RoleUnknown || n.members[h.NodeID] != h.Role {
		return ErrAuthentication
	}
	return nil
}

func (n *Node) Begin(peer string) (*Initiator, Hello) {
	h := n.hello()
	return &Initiator{exchange: exchange{node: n, first: h}, peer: peer}, h
}

func (n *Node) Challenge(first Hello) (*Responder, Challenge, error) {
	if err := n.check(first); err != nil {
		return nil, Challenge{}, err
	}
	r := &Responder{exchange{node: n, first: first, second: n.hello()}}
	return r, Challenge{r.second, r.mac("HELLO")}, nil
}

func (x *exchange) mac(label string) Digest {
	m := hmac.New(sha256.New, x.node.cfg.Secret)
	m.Write([]byte(label))
	m.Write(x.first.Nonce[:])
	m.Write(x.second.Nonce[:])
	for _, h := range []Hello{x.first, x.second} {
		for _, s := range []string{h.NodeID, h.ClusterID} {
			m.Write(binary.BigEndian.AppendUint64(nil, uint64(len(s))))
			m.Write([]byte(s))
		}
		m.Write([]byte{byte(h.Role)})
		m.Write(binary.BigEndian.AppendUint64(nil, h.MembershipGen))
		m.Write(binary.BigEndian.AppendUint32(nil, h.Version.PeerProtocol))
		m.Write(binary.BigEndian.AppendUint32(nil, h.Version.StorageSchema))
		m.Write(h.Version.ManifestDigest[:])
	}
	m.Write(x.node.policy[:])
	return Digest(m.Sum(nil))
}

func (i *Initiator) Join(c Challenge) (Digest, error) {
	if i.used.Swap(true) {
		return Digest{}, ErrAuthentication
	}
	if err := i.node.check(c.Hello); err != nil {
		return Digest{}, err
	}
	if c.Hello.NodeID != i.peer {
		return Digest{}, ErrAuthentication
	}
	i.second = c.Hello
	expected := i.mac("HELLO")
	if !hmac.Equal(expected[:], c.Proof[:]) {
		return Digest{}, ErrAuthentication
	}
	proof := i.mac("JOIN")
	i.joined.Store(true)
	return proof, nil
}

func (r *Responder) Accept(proof Digest) (Digest, error) {
	expected := r.mac("JOIN")
	if r.used.Swap(true) || !hmac.Equal(expected[:], proof[:]) {
		return Digest{}, ErrAuthentication
	}
	r.node.register(r.first.NodeID, r.mac("SESSION"))
	return r.mac("ACCEPT"), nil
}

func (i *Initiator) Finish(ack Digest) error {
	if !i.joined.CompareAndSwap(true, false) {
		return ErrAuthentication
	}
	expected := i.mac("ACCEPT")
	if !hmac.Equal(expected[:], ack[:]) {
		return ErrAuthentication
	}
	i.node.register(i.peer, i.mac("SESSION"))
	return nil
}

func (n *Node) register(id string, key Digest) {
	n.enter()
	defer n.leave()
	n.sessions.Store(id, key)
}

func (n *Node) authenticated(id string, key Digest) bool {
	actual, ok := n.sessions.Load(id)
	if !ok {
		return false
	}
	expected := actual.(Digest)
	return hmac.Equal(expected[:], key[:])
}

type PeerTransport interface {
	Call(context.Context, string, Digest, Request) (Reply, error)
}

type Operation uint8

const (
	Barrier Operation = iota + 1
	Grant
	Freeze
	Fetch
	Transfer
	Resolve
	Confirm
	Validate
)

type Request struct {
	Op        Operation
	Term      uint64
	HistoryID [16]byte
	Position  Position
	Handoff   Handoff
}

type Reply struct {
	State           State
	Entry           *Entry
	Snapshot        Snapshot
	Remaining       int64
	Conflict        bool
	ProvenPrefix    *Position
	CanonicalDigest Digest
}

func (n *Node) call(ctx context.Context, id string, q Request) (Reply, error) {
	q.HistoryID = n.cfg.HistoryID
	if id == n.cfg.ID {
		return n.handle(ctx, n.cfg.ID, Digest{}, q)
	}
	key, ok := n.sessions.Load(id)
	if !ok {
		return Reply{}, ErrAuthentication
	}
	r, err := n.transport.Call(ctx, id, key.(Digest), q)
	if !n.authenticated(id, key.(Digest)) {
		if r.Snapshot != nil {
			r.Snapshot.Close()
		}
		return Reply{}, ErrAuthentication
	}
	return r, err
}

func (n *Node) Handle(ctx context.Context, peer string, key Digest, q Request) (Reply, error) {
	if peer == n.cfg.ID || !n.authenticated(peer, key) {
		return Reply{}, ErrAuthentication
	}
	return n.handle(ctx, peer, key, q)
}
