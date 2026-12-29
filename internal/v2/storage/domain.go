package storage

import (
	"errors"
	"unsafe"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func IsNodeLocal(req Prepared) bool {
	_, batch := req.(*PreparedBatch)
	return !batch && req != nil && req.isPrepared() && localCommand(req.preparedKind())
}

func localCommand(k commandKind) bool { return k == cmdProvider || k == cmdHNSW }
func datasetCommand(k commandKind) bool {
	return k == cmdCreateVault || k == cmdDatasetAdmin || k == cmdProvider
}

type domainMutation interface {
	Prepared
	execute(*cmdScratch, prefix.Scope, int64) (any, error)
}

type mutation[T any] struct {
	kind  commandKind
	bytes int64
	input T
	run   func(*cmdScratch, prefix.Scope, int64, T) (any, error)
}

func newMutation[T any](kind commandKind, input T, extra int, run func(*cmdScratch, prefix.Scope, int64, T) (any, error)) *mutation[T] {
	m := &mutation[T]{kind: kind, input: input, run: run}
	m.bytes = addSaturatingBytes(int64(unsafe.Sizeof(*m)), int64(extra))
	return m
}

func (m *mutation[T]) isPrepared() bool          { return m != nil && m.run != nil }
func (m *mutation[T]) preparedKind() commandKind { return m.kind }
func (m *mutation[T]) requiredOpClass() policy.OpClass {
	switch m.kind {
	case cmdAdmin, cmdDatasetAdmin, cmdProvider:
		return policy.OpAdmin
	}
	return policy.OpMutate
}

func (m *mutation[T]) priority() PriorityClass { return PriorityInteractive }
func (m *mutation[T]) estimatedBytes() int64   { return m.bytes }
func (m *mutation[T]) cloneOwned() Prepared    { cp := *m; return &cp }
func (m *mutation[T]) execute(w *cmdScratch, s prefix.Scope, now int64) (any, error) {
	return m.run(w, s, now, m.input)
}

type encodedRow[T any] struct {
	key, value []byte
}

func freezeRow[T any](key []byte, v T, encode func(T) ([]byte, error)) (encodedRow[T], error) {
	raw, err := encode(v)
	if errors.Is(err, codec.ErrPayloadTooLarge) || len(key)+len(raw) > codec.MaxSingleRowBytes {
		return encodedRow[T]{}, ErrTooLarge
	}
	if err != nil {
		return encodedRow[T]{}, err
	}
	if err = codec.ValidateKeyAndEnvelope(key, raw); err != nil {
		return encodedRow[T]{}, err
	}
	return encodedRow[T]{key, raw}, nil
}

func (r encodedRow[T]) scopedKey(s prefix.Scope) []byte {
	key := cloneBytesExact(r.key)
	switch key[0] {
	case prefix.DatasetGlobal:
		copy(key[2:], s.DatasetID[:])
	case prefix.VaultAuthoritative, prefix.VaultPrivateState:
		scope := prefix.EncodeScope(s)
		copy(key[1:], scope[:])
	}
	return key
}

func (r encodedRow[T]) size() int { return len(r.key) + len(r.value) }
func putRow[T any](kind commandKind, key []byte, v T, encode func(T) ([]byte, error)) (*mutation[encodedRow[T]], error) {
	row, err := freezeRow(key, v, encode)
	if err != nil {
		return nil, err
	}
	return newMutation(kind, row, row.size(), func(w *cmdScratch, s prefix.Scope, _ int64, r encodedRow[T]) (any, error) {
		w.Set(r.scopedKey(s), r.value)
		return nil, nil
	}), nil
}

func deletePrefix(w *cmdScratch, lo []byte) { w.DeleteRange(lo, prefix.PrefixUpperBound(lo)) }
