package storage

import (
	"context"

	"github.com/scrypster/muninndb/internal/provenance"
)

// WriterIdentity is the hashed identity of the caller that created an engram:
// the 16-hex-char keyed session and credential hashes the label pipeline uses
// to decide self-labelling ("was this memory written in the session that
// recalled it?"). Raw tokens and session ids never reach storage.
type WriterIdentity struct {
	SessionHash    string
	CredentialHash string
}

type writerIdentityKey struct{}

// ContextWithWriterIdentity returns ctx carrying the writer identity that the
// create and evolve provenance entries of writes under ctx will record.
func ContextWithWriterIdentity(ctx context.Context, w WriterIdentity) context.Context {
	return context.WithValue(ctx, writerIdentityKey{}, w)
}

// StampWriterIdentity returns d with the ctx's writer identity added (a copy;
// d is never mutated). Returns d unchanged when ctx carries none, so a write
// from a transport that carries no session records exactly what it did
// before.
func StampWriterIdentity(ctx context.Context, d *provenance.Details) *provenance.Details {
	w, ok := ctx.Value(writerIdentityKey{}).(WriterIdentity)
	if !ok || (w.SessionHash == "" && w.CredentialHash == "") {
		return d
	}
	var out provenance.Details
	if d != nil {
		out = *d
	}
	out.SessionHash = w.SessionHash
	out.CredentialHash = w.CredentialHash
	return &out
}
