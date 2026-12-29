package clusterwire

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/v2/replication"
)

const (
	maxPendingPerPeer = 8
	maxPending        = 256
)

type challengeID struct {
	peer  string
	nonce replication.Digest
}

type pending struct {
	responder     *replication.Responder
	first, second replication.Hello
	start         time.Duration
}

type join struct {
	Hello                 replication.Hello
	ChallengeNonce, Proof replication.Digest
}

type session struct {
	key, peerNonce replication.Digest
	sent           atomic.Uint64
	highest, seen  uint64
}

func (s *session) receive(seq uint64) bool {
	if seq == 0 {
		return false
	}
	if seq > s.highest {
		s.seen <<= seq - s.highest
		s.highest = seq
	}
	bit := uint64(1) << (s.highest - seq)
	if bit == 0 || s.seen&bit != 0 {
		return false
	}
	s.seen |= bit
	return true
}

func policyDigest(p replication.Policy) replication.Digest {
	p.Members = slices.Clone(p.Members)
	slices.SortFunc(p.Members, func(a, b replication.Member) int { return strings.Compare(a.ID, b.ID) })
	data, _ := json.Marshal(p)
	return sha256.Sum256(data)
}

func (t *Transport) sessionKey(first, second replication.Hello) replication.Digest {
	m := hmac.New(sha256.New, t.secret)
	m.Write([]byte("SESSION"))
	m.Write(first.Nonce[:])
	m.Write(second.Nonce[:])
	for _, h := range []replication.Hello{first, second} {
		for _, v := range []string{h.NodeID, h.ClusterID} {
			m.Write(binary.BigEndian.AppendUint64(nil, uint64(len(v))))
			m.Write([]byte(v))
		}
		m.Write([]byte{byte(h.Role)})
		m.Write(binary.BigEndian.AppendUint64(nil, h.MembershipGen))
		m.Write(binary.BigEndian.AppendUint32(nil, h.Version.PeerProtocol))
		m.Write(binary.BigEndian.AppendUint32(nil, h.Version.StorageSchema))
		m.Write(h.Version.ManifestDigest[:])
	}
	m.Write(t.policy[:])
	return replication.Digest(m.Sum(nil))
}

func (t *Transport) exchange(ctx context.Context, peer, path string, request, response any) error {
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if len(data) > controlLimit {
		return replication.ErrCorrupt
	}
	res, err := t.post(ctx, peer, path, data, "", t.timeout)
	if err != nil {
		return err
	}
	defer res.Close()
	return readJSON(res, response)
}

func (t *Transport) Connect(ctx context.Context, peer string) error {
	t.mu.Lock()
	if _, busy := t.connecting[peer]; busy {
		t.mu.Unlock()
		return replication.ErrAuthentication
	}
	t.connecting[peer] = true
	if t.id < peer {
		maps.DeleteFunc(t.pending, func(id challengeID, _ pending) bool { return id.peer == peer })
	}
	t.mu.Unlock()
	defer func() { t.mu.Lock(); delete(t.connecting, peer); t.mu.Unlock() }()
	i, h := t.Node.Begin(peer)
	var c replication.Challenge
	if err := t.exchange(ctx, peer, helloPath, h, &c); err != nil {
		return err
	}
	proof, err := i.Join(c)
	if err != nil {
		return err
	}
	var ack replication.Digest
	if err := t.exchange(ctx, peer, joinPath, join{h, c.Hello.Nonce, proof}, &ack); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.connecting[peer] {
		return replication.ErrAuthentication
	}
	if err := i.Finish(ack); err != nil {
		return err
	}
	t.sessions[peer] = &session{key: t.sessionKey(h, c.Hello), peerNonce: c.Hello.Nonce}
	return nil
}

func (t *Transport) challenge(h replication.Hello) (replication.Challenge, error) {
	r, c, err := t.Node.Challenge(h)
	if err != nil {
		return c, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.sessions[h.NodeID]
	if (t.connecting[h.NodeID] && t.id < h.NodeID) || (s != nil && s.peerNonce == h.Nonce) {
		return replication.Challenge{}, replication.ErrAuthentication
	}
	now := t.clock.Mono()
	count := 0
	for id, p := range t.pending {
		if now-p.start >= t.timeout {
			delete(t.pending, id)
			continue
		}
		if id.peer == h.NodeID {
			if p.first.Nonce == h.Nonce {
				return replication.Challenge{}, replication.ErrAuthentication
			}
			count++
		}
	}
	if count >= maxPendingPerPeer || len(t.pending) >= maxPending {
		return replication.Challenge{}, replication.ErrUnavailable
	}
	t.pending[challengeID{h.NodeID, c.Hello.Nonce}] = pending{r, h, c.Hello, now}
	return c, nil
}

func (t *Transport) accept(j join) (replication.Digest, error) {
	h := j.Hello
	if h.Version != t.version {
		return replication.Digest{}, &replication.IncompatibleVersionError{Required: t.version, Offered: h.Version}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	id := challengeID{h.NodeID, j.ChallengeNonce}
	p, ok := t.pending[id]
	if !ok || p.first != h {
		return replication.Digest{}, replication.ErrAuthentication
	}
	delete(t.pending, id)
	if t.clock.Mono()-p.start >= t.timeout {
		return replication.Digest{}, replication.ErrAuthentication
	}
	ack, err := p.responder.Accept(j.Proof)
	if err == nil {
		if t.connecting[h.NodeID] {
			t.connecting[h.NodeID] = false
		}
		t.sessions[h.NodeID] = &session{key: t.sessionKey(h, p.second), peerNonce: h.Nonce}
	}
	return ack, err
}
