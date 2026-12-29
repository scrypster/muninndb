package v2bridge

import (
	"context"
	"encoding/json"
	"time"

	"github.com/scrypster/muninndb/internal/provenance"
	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

type StoreBatch struct {
	s        *Store
	ws       [8]byte
	ctx      context.Context
	commands []v2.Prepared
	grant    policy.Grant
	err      error
	done     bool
}

func (s *Store) NewBatch() storage.StoreBatch { return &StoreBatch{s: s} }
func (b *StoreBatch) add(ctx context.Context, ws [8]byte, p v2.Prepared, err error) error {
	if b.done {
		return v2.ErrInvalidRequest
	}
	if b.err != nil {
		return b.err
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && b.ctx == nil {
		b.ctx = ctx
		b.ws = ws
		if _, err = b.s.name(ctx, ws); err == nil {
			b.grant, err = b.s.resolve(ctx, ws, policy.OpMutate, false)
			if err == v2.ErrVaultNotFound {
				err = nil
			}
		}
	}
	if err == nil && ws != b.ws {
		err = v2.ErrInvalidRequest
	}
	if err != nil {
		b.err = err
		return err
	}
	b.commands = append(b.commands, p)
	return nil
}

func (b *StoreBatch) submit() (v2.Commit, error) {
	if b.done {
		return v2.Commit{}, v2.ErrInvalidRequest
	}
	b.done = true
	if b.err != nil || len(b.commands) == 0 {
		return v2.Commit{}, b.err
	}
	p, err := v2.PrepareBatch(b.commands...)
	if err != nil {
		return v2.Commit{}, err
	}
	if b.grant.Valid() {
		return b.s.commit(b.ctx, b.grant, p)
	}
	return b.s.Submit(b.ctx, b.ws, p)
}

func (b *StoreBatch) Commit() error { _, err := b.submit(); return err }
func (b *StoreBatch) Discard()      { b.commands = nil; b.done = true }
func (b *StoreBatch) WriteEngram(ctx context.Context, ws [8]byte, e *storage.Engram) error {
	return b.WriteEngramOp(ctx, ws, e, "create")
}

func (b *StoreBatch) WriteEngramOp(ctx context.Context, ws [8]byte, e *storage.Engram, op string) error {
	return b.WriteEngramOpDetails(ctx, ws, e, op, nil)
}

func (b *StoreBatch) WriteEngramOpDetails(ctx context.Context, ws [8]byte, e *storage.Engram, op string, details *provenance.Details) error {
	var space [32]byte
	var initial []v2.Prepared
	var err error
	if e != nil && e.InitialSpace != nil && e.InitialSpace.Native != nil {
		m := e.InitialSpace.Native
		spec, errSpec := rt.StorageSpec(m.Specs[m.State.Active.ID])
		if errSpec != nil {
			return b.add(ctx, ws, nil, errSpec)
		}
		space, initial, err = prepareInitialSpace(spec)
	} else if e != nil && len(e.Embedding) > 0 {
		ptr, _, readErr := b.s.ActiveSpacePtr(ctx, ws)
		if readErr != nil {
			return b.add(ctx, ws, nil, readErr)
		}
		space, initial, err = prepareServing(ptr, len(e.Embedding))
	}
	if err != nil {
		return b.add(ctx, ws, nil, err)
	}
	for _, cmd := range initial {
		if err = b.add(ctx, ws, cmd, nil); err != nil {
			return err
		}
	}
	in, err := b.s.rememberInput(e, space)
	if err != nil {
		return b.add(ctx, ws, nil, err)
	}
	row := codec.ProvenanceRecord{Event: op, Actor: e.CreatedBy}
	details = storage.StampWriterIdentity(ctx, details)
	if details != nil {
		raw, err := json.Marshal(details)
		if err != nil {
			return b.add(ctx, ws, nil, err)
		}
		row.Detail = string(raw)
	}
	p, err := v2.PrepareRecord(in, recordMetadata(e, row), b.s.clock)
	return b.add(ctx, ws, p, err)
}

func (b *StoreBatch) UpdateEngramState(ctx context.Context, ws [8]byte, key id, state storage.LifecycleState) error {
	st := codec.LifecycleState(state)
	p, err := v2.PrepareUpdateMeta(v2.MetaUpdate{ID: key, State: &st})
	return b.add(ctx, ws, p, err)
}

func (b *StoreBatch) SupersedeEngram(ctx context.Context, ws [8]byte, key id, until time.Time) error {
	if err := b.StampValidUntil(ctx, ws, key, until, true); err != nil {
		return err
	}
	p, err := v2.PrepareSoftDelete(key, nil)
	return b.add(ctx, ws, p, err)
}

func (b *StoreBatch) StampValidUntil(ctx context.Context, ws [8]byte, key id, until time.Time, onlyIfOpen bool) error {
	p, err := v2.PrepareStampValidUntil(key, nanos(until), onlyIfOpen)
	return b.add(ctx, ws, p, err)
}

func (b *StoreBatch) RepointUpsertKey(ws [8]byte, hash [32]byte, key id) {
	p, err := v2.PrepareRepointUpsertKey(hash, key)
	b.add(context.Background(), ws, p, err)
}

func recordMetadata(e *storage.Engram, row codec.ProvenanceRecord) v2.RecordMetadata {
	return v2.RecordMetadata{State: codec.LifecycleState(e.State), UpdatedAtNs: e.UpdatedAt.UnixNano(), LastAccessNs: e.LastAccess.UnixNano(), AccessCount: e.AccessCount, Relevance: e.Relevance, Provenance: row}
}
