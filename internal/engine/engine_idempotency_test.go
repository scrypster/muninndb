package engine

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/scrypster/muninndb/internal/v2/v2test"

	"github.com/stretchr/testify/require"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/codec"
)

// TestWrite_IdempotentID_ReturnsSameID verifies that two Write calls with the same
// idempotent_id return the same engram ID (idempotency guarantee on gRPC/REST path).
func TestWrite_IdempotentID_ReturnsSameID(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	r1, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:        "default",
		Concept:      "test concept",
		Content:      "first write",
		IdempotentID: "op-abc-123",
	})
	if err != nil {
		t.Fatalf("first Write: %v", err)
	}

	r2, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:        "default",
		Concept:      "test concept",
		Content:      "first write",
		IdempotentID: "op-abc-123",
	})
	if err != nil {
		t.Fatalf("second Write: %v", err)
	}

	if r1.ID != r2.ID {
		t.Errorf("expected same ID on idempotent re-write; got %q then %q", r1.ID, r2.ID)
	}
	if r2.Hint != "idempotent" {
		t.Errorf("expected Hint=%q on second write; got %q", "idempotent", r2.Hint)
	}
}

// TestWrite_IdempotentID_ChangedContent_ReturnsOriginal verifies that a re-submission
// with a different content but the same idempotent_id still returns the original engram.
// This is the correct idempotency semantic: the operation already ran.
func TestWrite_IdempotentID_ChangedContent_ReturnsOriginal(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	r1, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:        "default",
		Concept:      "original concept",
		Content:      "original content",
		IdempotentID: "op-content-drift",
	})
	if err != nil {
		t.Fatalf("first Write: %v", err)
	}

	r2, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:        "default",
		Concept:      "updated concept",
		Content:      "different content entirely",
		IdempotentID: "op-content-drift",
	})
	if err != nil {
		t.Fatalf("second Write with changed content: %v", err)
	}

	if r1.ID != r2.ID {
		t.Errorf("expected original ID returned on content drift; got %q then %q", r1.ID, r2.ID)
	}
	if r2.Hint != "idempotent" {
		t.Errorf("expected Hint=%q; got %q", "idempotent", r2.Hint)
	}
}

// TestWriteBatch_IdempotentID_DedupsIntraBatch verifies that two items within the same
// batch sharing an idempotent_id produce only one engram, with the duplicate returning
// the first item's ID.
func TestWriteBatch_IdempotentID_DedupsIntraBatch(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	resps, errs := eng.WriteBatch(ctx, []*mbp.WriteRequest{
		{
			Vault:        "default",
			Concept:      "first",
			Content:      "content a",
			IdempotentID: "op-batch-dedup",
		},
		{
			Vault:        "default",
			Concept:      "second",
			Content:      "content b",
			IdempotentID: "op-batch-dedup",
		},
	})

	for i, err := range errs {
		if err != nil {
			t.Errorf("item %d unexpected error: %v", i, err)
		}
	}
	if resps[0] == nil || resps[1] == nil {
		t.Fatal("expected both responses to be non-nil")
	}
	if resps[0].ID != resps[1].ID {
		t.Errorf("expected duplicate item to return same ID as first; got %q and %q", resps[0].ID, resps[1].ID)
	}
	if resps[1].Hint != "idempotent" {
		t.Errorf("expected duplicate item Hint=%q; got %q", "idempotent", resps[1].Hint)
	}
}

// TestWrite_IdempotentID_DifferentKeys verifies that different idempotent_ids produce
// distinct engrams (basic sanity check).
func TestWrite_IdempotentID_DifferentKeys(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := context.Background()

	r1, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:        "default",
		Concept:      "concept a",
		Content:      "content a",
		IdempotentID: "op-key-1",
	})
	if err != nil {
		t.Fatalf("first Write: %v", err)
	}

	r2, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:        "default",
		Concept:      "concept b",
		Content:      "content b",
		IdempotentID: "op-key-2",
	})
	if err != nil {
		t.Fatalf("second Write: %v", err)
	}

	if r1.ID == r2.ID {
		t.Errorf("expected distinct IDs for different idempotency keys; both returned %q", r1.ID)
	}
}

func TestWriteBatchAndSingleShareOneDecision(t *testing.T) {
	const vault = "journal"
	for _, byOperation := range []bool{false, true} {
		t.Run(fmt.Sprintf("operation=%t", byOperation), func(t *testing.T) {
			eng, cleanup := testEnv(t)
			defer cleanup()
			ctx := t.Context()
			const n = 200
			results := make([]*mbp.WriteResponse, n)
			errs := make([]error, n)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					req := writeReq(vault, "log", "fox at the gate")
					if byOperation {
						req.IdempotentID = "entry"
						req.Content = fmt.Sprintf("version %d", i)
					}
					<-start
					if i%2 == 0 {
						results[i], errs[i] = eng.Write(ctx, req)
					} else {
						batch, failures := eng.WriteBatch(ctx, []*mbp.WriteRequest{req})
						results[i], errs[i] = batch[0], failures[0]
					}
				})
			}
			close(start)
			wg.Wait()
			created := 0
			for i, result := range results {
				require.NoError(t, errs[i])
				require.NotNil(t, result)
				require.Equal(t, results[0].ID, result.ID)
				if result.Hint == "" {
					created++
				} else if byOperation {
					require.Equal(t, "idempotent", result.Hint)
				} else {
					require.Equal(t, "duplicate_content", result.Hint)
				}
			}
			require.Equal(t, 1, created)
			stat, err := eng.Stat(ctx, &mbp.StatRequest{Vault: vault})
			require.NoError(t, err)
			require.EqualValues(t, 1, stat.EngramCount)
		})
	}
}

func TestDuplicateContentRecordsEverySuccessfulOperation(t *testing.T) {
	eng, cleanup := testEnv(t)
	defer cleanup()
	ctx := t.Context()
	entry := func(op, text string) *mbp.WriteRequest {
		r := writeReq("journal", "entry", text)
		r.IdempotentID = op
		return r
	}
	first, err := eng.Write(ctx, entry("", "meadow"))
	require.NoError(t, err)
	single, err := eng.Write(ctx, entry("single", "meadow"))
	require.NoError(t, err)
	require.Equal(t, first.ID, single.ID)
	rows, errs := eng.WriteBatch(ctx, []*mbp.WriteRequest{
		entry("stored", "meadow"), entry("", "brook"), entry("sibling", "brook"),
		entry("sibling", "ridge"),
	})
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, first.ID, rows[0].ID)
	require.Equal(t, rows[1].ID, rows[2].ID)
	require.Equal(t, rows[1].ID, rows[3].ID)
	for op, want := range map[string]string{"single": first.ID, "stored": first.ID, "sibling": rows[1].ID} {
		result, err := eng.Write(ctx, entry(op, "different "+op))
		require.NoError(t, err)
		require.Equal(t, want, result.ID)
		require.Equal(t, "idempotent", result.Hint)
	}
}

func TestUnreadableReceiptFailsOnlyItsOperation(t *testing.T) {
	ctx := t.Context()
	req := writeReq("journal", "entry", "elk")
	req.IdempotentID = "damaged"
	eng, _, stop := testEnvWithEngineStore(t, v2test.New(t), func(s *v2bridge.Store) storage.EngineStore { return unreadableReceiptStore{s} })
	defer stop()
	_, err := eng.Write(ctx, req)
	require.Error(t, err)
	rows, errs := eng.WriteBatch(ctx, []*mbp.WriteRequest{req, writeReq("journal", "entry", "fox"), req})
	require.Error(t, errs[0])
	require.NoError(t, errs[1])
	require.Error(t, errs[2])
	require.NotEmpty(t, rows[1].ID)
	stat, err := eng.Stat(ctx, &mbp.StatRequest{Vault: req.Vault})
	require.NoError(t, err)
	require.EqualValues(t, 1, stat.EngramCount)
}

type unreadableReceiptStore struct{ *v2bridge.Store }

func (s unreadableReceiptStore) CheckIdempotency(ctx context.Context, op string) (*storage.IdempotencyReceipt, error) {
	if op == "damaged" {
		return nil, codec.ErrMalformedPayload
	}
	return s.Store.CheckIdempotency(ctx, op)
}
