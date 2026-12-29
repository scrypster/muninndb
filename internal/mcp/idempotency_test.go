package mcp

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestHandleRemember_ConcurrentSameOpID(t *testing.T) {
	eng, adapter, done := newRealEngineAdapter(t)
	defer done()
	srv := newTestServerWith(adapter)
	ctx := t.Context()

	const n = 200
	type result struct {
		id         string
		idempotent bool
	}
	results := make([]result, n)
	errs := make([]error, n)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			if i%2 == 0 {
				args := map[string]any{
					"vault":   "default",
					"content": fmt.Sprintf("mcp version %d", i),
					"op_id":   "race-op-123",
				}
				w := postRPC(t, srv, string(mkToolCallBody("muninn_remember", args)))
				resp := decodeResp(t, w.Body.String())
				if resp.Error != nil {
					errs[i] = fmt.Errorf("rpc error: %s", resp.Error.Message)
					return
				}
				content := extractInnerJSON(t, resp)
				id, _ := content["id"].(string)
				idempotent, _ := content["idempotent"].(bool)
				results[i] = result{id: id, idempotent: idempotent}
				return
			}
			resp, err := eng.Write(ctx, &mbp.WriteRequest{
				Vault:        "default",
				Concept:      "concurrent",
				Content:      fmt.Sprintf("engine version %d", i),
				IdempotentID: "race-op-123",
			})
			if err != nil {
				errs[i] = err
				return
			}
			results[i] = result{id: resp.ID, idempotent: resp.Hint == "idempotent"}
		})
	}
	close(start)
	wg.Wait()
	eng.WaitWriteTimeIdle()

	fresh := 0
	for i, r := range results {
		require.NoError(t, errs[i])
		require.NotEmpty(t, r.id)
		require.Equal(t, results[0].id, r.id)
		if !r.idempotent {
			fresh++
		}
	}
	require.Equal(t, 1, fresh)
	stat, err := eng.Stat(ctx, &mbp.StatRequest{Vault: "default"})
	require.NoError(t, err)
	require.EqualValues(t, 1, stat.EngramCount)
}

func TestHandleRemember_DirectReplayDuringCallback(t *testing.T) {
	eng, adapter, done := newRealEngineAdapter(t)
	defer done()
	srv := newTestServerWith(adapter)
	ctx := t.Context()

	const n = 200
	const vault = "editions"
	commits := 0
	var next *mbp.WriteRequest
	var repeat *mbp.WriteResponse
	var nestedErr error
	eng.SetOnWrite(func() {
		commits++
		if next == nil {
			return
		}
		req := next
		next = nil
		repeat, nestedErr = eng.Write(ctx, req)
	})

	for i := range n {
		op := fmt.Sprintf("edition-%d", i)
		next = &mbp.WriteRequest{
			Vault:        vault,
			Concept:      "notes",
			Content:      fmt.Sprintf("different %d", i),
			IdempotentID: op,
		}
		args := map[string]any{
			"vault":   vault,
			"content": fmt.Sprintf("original %d", i),
			"op_id":   op,
		}
		first := extractInnerJSON(t, decodeResp(t, postRPC(t, srv, string(mkToolCallBody("muninn_remember", args))).Body.String()))
		require.NoError(t, nestedErr)
		require.NotNil(t, repeat)
		require.Equal(t, first["id"], repeat.ID)
		require.Equal(t, "idempotent", repeat.Hint)

		args["content"] = "updated"
		again := extractInnerJSON(t, decodeResp(t, postRPC(t, srv, string(mkToolCallBody("muninn_remember", args))).Body.String()))
		require.Equal(t, first["id"], again["id"])
		require.Equal(t, true, again["idempotent"])
	}
	eng.WaitWriteTimeIdle()
	stat, err := eng.Stat(ctx, &mbp.StatRequest{Vault: vault})
	require.NoError(t, err)
	require.Equal(t, n, commits)
	require.EqualValues(t, n, stat.EngramCount)
}

func TestHandleRemember_CorruptReceiptReturnsError(t *testing.T) {
	store := damagedReceiptStore{v2bridge.New(v2test.New(t), policy.NewSystemClock())}
	ftsIdx := fts.NewV2Index(store)
	embedder := activation.NewNoopEmbedder()
	actEngine := activation.New(store, activation.NewFTSAdapter(ftsIdx), nil, embedder)
	trigSystem := trigger.New(store, trigger.NewFTSAdapter(ftsIdx), nil, embedder)
	eng := engine.NewEngine(engine.EngineConfig{
		Store: store, FTSIndex: ftsIdx, ActivationEngine: actEngine,
		TriggerSystem: trigSystem, Embedder: embedder,
	})
	defer func() {
		eng.Stop()
		store.Close()
	}()
	srv := newTestServerWith(NewEngineAdapter(eng, nil, nil))
	ctx := t.Context()

	args := map[string]any{
		"vault":   "default",
		"content": "should not store",
		"op_id":   "broken-op",
	}
	resp := decodeResp(t, postRPC(t, srv, string(mkToolCallBody("muninn_remember", args))).Body.String())
	require.NotNil(t, resp.Error)
	stat, err := eng.Stat(ctx, &mbp.StatRequest{Vault: "default"})
	require.NoError(t, err)
	require.Zero(t, stat.EngramCount)
}

type damagedReceiptStore struct{ *v2bridge.Store }

func (damagedReceiptStore) CheckIdempotency(context.Context, string) (*storage.IdempotencyReceipt, error) {
	return nil, codec.ErrMalformedPayload
}
