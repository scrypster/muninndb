package clusterwire

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/scrypster/muninndb/internal/v2/replication"
)

type request struct {
	Peer     string
	Version  replication.Version
	Sequence uint64
	RPC      replication.Request
	Status   bool
	Append   *replication.Entry
}

type response struct {
	Status   int
	Reply    replication.Reply
	Manifest *replication.Manifest
	Error    string
}

var wireErrors = []error{
	replication.ErrPosition, replication.ErrAuthentication, replication.ErrHalted, replication.ErrCorrupt,
	replication.ErrGap, replication.ErrUncertain, replication.ErrFenced, replication.ErrQuorum,
	replication.ErrBarrier, replication.ErrExternalFence,
	replication.ErrRediscover, replication.ErrHandoffOutcomeUnknown, replication.ErrUnavailable,
	context.Canceled, context.DeadlineExceeded,
}

func errorCode(err error) string {
	if err == nil {
		return ""
	}
	for _, known := range wireErrors {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "peer operation failed"
}

func remoteError(code string) error {
	if code == "" {
		return nil
	}
	for _, known := range wireErrors {
		if code == known.Error() {
			return known
		}
	}
	return errors.New("peer operation failed")
}

func mac(key replication.Digest, prefix, data []byte) replication.Digest {
	m := hmac.New(sha256.New, key[:])
	m.Write(prefix)
	m.Write(data)
	return replication.Digest(m.Sum(nil))
}

func parseMAC(signature string) []byte {
	if len(signature) != hex.EncodedLen(sha256.Size) {
		return nil
	}
	tag, err := hex.DecodeString(signature)
	if err != nil {
		return nil
	}
	return tag
}

func (t *Transport) authenticate(q request, path string, sig, data []byte) (replication.Digest, replication.Digest, error) {
	var zero replication.Digest
	if q.Version != t.version {
		return zero, zero, &replication.IncompatibleVersionError{Required: t.version, Offered: q.Version}
	}
	if sig == nil {
		return zero, zero, replication.ErrAuthentication
	}
	t.mu.Lock()
	s := t.sessions[q.Peer]
	t.mu.Unlock()
	if s == nil {
		return zero, zero, replication.ErrAuthentication
	}
	tag := mac(s.key, []byte(path), data)
	if !hmac.Equal(sig, tag[:]) {
		return zero, zero, replication.ErrAuthentication
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sessions[q.Peer] != s || !s.receive(q.Sequence) {
		return zero, zero, replication.ErrAuthentication
	}
	return s.key, tag, nil
}

func (t *Transport) rpcTimeout(op replication.Operation) time.Duration {
	switch op {
	case replication.Transfer, replication.Confirm:
		return t.handoffTimeout
	case replication.Grant, replication.Freeze:
		return t.voteTimeout
	default:
		return t.timeout
	}
}

func (t *Transport) rpc(w http.ResponseWriter, r *http.Request, data, signature []byte) {
	var q request
	if !t.decodeRequest(w, data, &q) {
		return
	}
	key, tag, err := t.authenticate(q, r.URL.Path, signature, data)
	if err != nil {
		respond(w, nil, err)
		return
	}
	wrongPath := (q.RPC.Op == replication.Fetch) != (r.URL.Path == snapshotPath)
	ambiguous := q.Status && q.Append != nil || (q.Status || q.Append != nil) && q.RPC.Op != 0
	if wrongPath || ambiguous {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), t.rpcTimeout(q.RPC.Op))
	defer cancel()
	controller := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	controller.SetWriteDeadline(deadline)
	var out response
	status := http.StatusOK
	switch {
	case q.Status:
		out.Reply.State, status = t.Node.Status()
	case q.Append != nil:
		var pos replication.Position
		pos, err = t.Node.Apply(ctx, q.Peer, key, q.RPC.Term, *q.Append)
		out.Reply.State.Applied = pos
	default:
		out.Reply, err = t.Node.Handle(ctx, q.Peer, key, q.RPC)
	}
	out.Error = errorCode(err)
	switch out.Error {
	case replication.ErrAuthentication.Error():
		w.WriteHeader(http.StatusUnauthorized)
		return
	case replication.ErrHalted.Error():
		status = http.StatusServiceUnavailable
	}
	out.Status = status
	snap := out.Reply.Snapshot
	if snap != nil {
		defer snap.Close()
		m := snap.Manifest()
		out.Manifest = &m
		out.Reply.Snapshot = nil
	}
	header, err := json.Marshal(out)
	if err != nil || len(header) > messageLimit {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(status)
	frames := chain{key: key, tag: tag}
	if snap == nil {
		frames.write(w, header)
		return
	}
	writeFrame := func(data []byte) error {
		if err := controller.SetWriteDeadline(writeDeadline(r.Context(), t.timeout)); err != nil {
			return err
		}
		if err := frames.write(w, data); err != nil {
			return err
		}
		return controller.Flush()
	}
	if writeFrame(header) != nil {
		return
	}
	remaining := t.snapshotLimit
	for chunk, err := range snap.Chunks(r.Context()) {
		remaining -= int64(len(chunk.Key) + len(chunk.Value) + 8)
		if err != nil || remaining < 0 || r.Context().Err() != nil || writeFrame(encodeChunk(chunk)) != nil {
			return
		}
	}
	writeFrame(nil)
}

func (t *Transport) Call(ctx context.Context, peer string, key replication.Digest, rpc replication.Request) (replication.Reply, error) {
	out, err := t.send(ctx, peer, &key, request{RPC: rpc})
	return out.Reply, err
}

func (t *Transport) Status(ctx context.Context, peer string) (replication.State, int, error) {
	out, err := t.send(ctx, peer, nil, request{Status: true})
	return out.Reply.State, out.Status, err
}

func (t *Transport) AppendEntries(ctx context.Context, peer string, term uint64, entries []replication.Entry) (replication.Position, error) {
	var applied replication.Position
	for i := range entries {
		out, err := t.send(ctx, peer, nil, request{RPC: replication.Request{Term: term}, Append: &entries[i]})
		if err != nil {
			return applied, err
		}
		applied = out.Reply.State.Applied
	}
	return applied, nil
}

func (t *Transport) send(ctx context.Context, peer string, key *replication.Digest, q request) (response, error) {
	var zero response
	t.mu.Lock()
	s := t.sessions[peer]
	t.mu.Unlock()
	if s == nil || key != nil && !hmac.Equal(s.key[:], key[:]) {
		return zero, replication.ErrAuthentication
	}
	q.Peer = t.id
	q.Sequence = s.sent.Add(1)
	q.Version = t.version
	path := rpcPath
	if q.RPC.Op == replication.Fetch {
		path = snapshotPath
	}
	data, err := json.Marshal(q)
	if err != nil || len(data) > messageLimit {
		return zero, replication.ErrCorrupt
	}
	tag := mac(s.key, []byte(path), data)
	body, err := t.post(ctx, peer, path, data, hex.EncodeToString(tag[:]), t.rpcTimeout(q.RPC.Op))
	if err != nil {
		return zero, err
	}
	streaming := false
	defer func() {
		if !streaming {
			body.Close()
		}
	}()
	frames := chain{key: s.key, tag: tag}
	header, err := frames.read(body, messageLimit)
	if err != nil {
		return zero, err
	}
	var out response
	if decode(header, &out) != nil || out.Status != body.status {
		return zero, replication.ErrCorrupt
	}
	if out.Manifest == nil {
		if err := body.expectEOF(); err != nil {
			return zero, err
		}
	}
	if err := remoteError(out.Error); err != nil {
		return zero, err
	}
	t.mu.Lock()
	current := t.sessions[peer] == s
	t.mu.Unlock()
	if !current {
		return zero, replication.ErrAuthentication
	}
	if out.Manifest != nil {
		if path != snapshotPath || out.Reply.Entry != nil {
			return zero, replication.ErrCorrupt
		}
		body.timer.Stop()
		out.Reply.Snapshot = &snapshot{manifest: *out.Manifest, frames: frames, body: body, limit: t.snapshotLimit, timeout: t.timeout}
		streaming = true
	}
	return out, nil
}
