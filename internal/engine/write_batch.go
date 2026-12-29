package engine

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

const MaxBatchSize = 50

var ErrBatchTooLarge = fmt.Errorf("batch size exceeds maximum of %d", MaxBatchSize)

type writeBatch struct {
	requests  []*mbp.WriteRequest
	responses []*mbp.WriteResponse
	errs      []error
}

type indexedWrite struct {
	index int
	preparedWrite
}

func (e *Engine) WriteBatch(ctx context.Context, reqs []*mbp.WriteRequest) ([]*mbp.WriteResponse, []error) {
	ctx = e.withWriterIdentity(ctx)
	n := len(reqs)
	b := writeBatch{requests: reqs, responses: make([]*mbp.WriteResponse, n), errs: make([]error, n)}
	err := e.refuseNonLeaderWrite()
	if err == nil && n > MaxBatchSize {
		err = ErrBatchTooLarge
	}
	if err != nil {
		for i := range b.errs {
			b.errs[i] = err
		}
		return b.responses, b.errs
	}

	workspaces := make(map[string][8]byte)
	firstOp := make(map[string]int)
	replays := make(map[int]int)
	plain := make([]int, 0, n)
	var superseding []int
	var operations []string
	for i, req := range reqs {
		ws, ok := workspaces[req.Vault]
		if !ok {
			var release func()
			ws, release, err = e.beginSpaceWrite(req.Vault)
			if err != nil {
				b.errs[i] = err
				continue
			}
			defer release()
			workspaces[req.Vault] = ws
		}
		e.activity.Record(ws)
		if req.UpsertMode {
			b.responses[i], b.errs[i] = e.writeUpsert(ctx, ws, req)
			continue
		}
		supersedes := declaresInlineSupersedes(req)
		if supersedes {
			if err := e.refuseInlineSupersedesForAppend(ctx); err != nil {
				b.errs[i] = err
				continue
			}
		}
		if op := req.IdempotentID; op != "" {
			if first, seen := firstOp[op]; seen {
				replays[i] = first
				continue
			}
			firstOp[op] = i
		}
		if supersedes {
			superseding = append(superseding, i)
			continue
		}
		plain = append(plain, i)
		if req.IdempotentID != "" {
			operations = append(operations, req.IdempotentID)
		}
	}
	prepared := b.writePlain(ctx, e, plain, operations, workspaces)
	for _, i := range superseding {
		b.responses[i], b.errs[i] = e.Write(ctx, reqs[i])
	}
	for i, first := range replays {
		if response := b.responses[first]; response != nil {
			b.responses[i] = &mbp.WriteResponse{ID: response.ID, Hint: "idempotent"}
		} else {
			b.errs[i] = b.errs[first]
		}
	}
	for i := range prepared {
		p := &prepared[i]
		if b.errs[p.index] == nil {
			e.finishWrite(ctx, &p.preparedWrite)
		}
	}
	return b.responses, b.errs
}

func (b *writeBatch) writePlain(ctx context.Context, e *Engine, plain []int, operations []string, workspaces map[string][8]byte) []indexedWrite {
	if len(plain) == 0 {
		return nil
	}
	unlock := e.operationLocks.Lock(operations...)
	defer unlock()
	pending := plain[:0]
	keys := make([]contentKey, 0, len(plain))
	for _, i := range plain {
		req := b.requests[i]
		if op := req.IdempotentID; op != "" {
			b.responses[i], b.errs[i] = e.replayOperation(ctx, op)
			if b.responses[i] != nil || b.errs[i] != nil {
				continue
			}
		}
		pending = append(pending, i)
		keys = append(keys, contentKey{workspaces[req.Vault], storage.ContentHash(req.Content)})
	}
	if len(pending) == 0 {
		return nil
	}
	prepared := b.commitContent(ctx, e, pending, keys)
	for _, i := range pending {
		if opID := b.requests[i].IdempotentID; opID != "" && b.responses[i] != nil {
			e.recordOperation(ctx, opID, b.responses[i].ID)
		}
	}
	return prepared
}

func (b *writeBatch) commitContent(ctx context.Context, e *Engine, pending []int, keys []contentKey) []indexedWrite {
	unlock := sync.OnceFunc(e.contentLocks.Lock(keys...))
	defer unlock()
	firstByContent := make(map[contentKey]int, len(keys))
	duplicates := make(map[int]int)
	byVault := make(map[[8]byte][]string)
	for j, i := range pending {
		ws := keys[j].ws
		byVault[ws] = append(byVault[ws], b.requests[i].Content)
	}
	matches := make(map[[8]byte]map[string]*storage.Engram)
	failures := make(map[[8]byte]error)
	for ws, contents := range byVault {
		matches[ws], failures[ws] = e.store.FindDuplicates(ctx, ws, contents, time.Now())
	}
	existing := make([]*storage.Engram, len(keys))
	items := make([]storage.EngramBatchItem, 0, len(keys))
	prepared := make([]indexedWrite, 0, len(keys))
	for j, i := range pending {
		req, k := b.requests[i], keys[j]
		if req.ValidFrom == nil && req.ValidUntil == nil {
			if first, seen := firstByContent[k]; seen {
				duplicates[i] = first
				continue
			}
			firstByContent[k] = i
		}
		if err := failures[k.ws]; err != nil {
			b.errs[i] = err
			continue
		}
		if eng := matches[k.ws][req.Content]; eng != nil {
			existing[j] = eng
			continue
		}
		p, err := e.prepareWrite(ctx, k.ws, req, time.Now())
		if err != nil {
			b.errs[i] = err
			continue
		}
		items = append(items, storage.EngramBatchItem{WSPrefix: p.ws, Engram: p.eng})
		prepared = append(prepared, indexedWrite{index: i, preparedWrite: p})
	}
	ids, errs := e.store.WriteEngramBatch(ctx, items)
	unlock()
	twinBatch := e.nextTwinBatchID()
	for j, p := range prepared {
		if errs[j] != nil {
			b.errs[p.index] = engramWriteError(errs[j])
			continue
		}
		e.noteTwinWrite(ctx, p.ws, p.vault, ids[j], twinBatch)
		b.responses[p.index] = &mbp.WriteResponse{ID: ids[j].String(), CreatedAt: p.eng.CreatedAt.UnixNano()}
	}
	for j, i := range pending {
		if eng := existing[j]; eng != nil {
			b.responses[i] = e.reinforceDuplicate(ctx, keys[j].ws, eng)
		}
	}
	for i, first := range duplicates {
		if response := b.responses[first]; response != nil {
			b.responses[i] = &mbp.WriteResponse{ID: response.ID, CreatedAt: response.CreatedAt, Hint: "duplicate_content"}
		} else {
			b.errs[i] = fmt.Errorf("identical content to batch item %d, which was not stored: %w", first, b.errs[first])
		}
	}
	return prepared
}
