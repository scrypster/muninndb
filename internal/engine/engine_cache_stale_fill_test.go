package engine

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

type recallPin struct {
	*v2.Store
}
type afterPinKey struct{}

func (p recallPin) Pin(ctx context.Context, g policy.Grant) (v2.View, error) {
	v, err := p.Store.Pin(ctx, g)
	if err == nil && g.OpClass() == policy.OpRead {
		if fn, ok := ctx.Value(afterPinKey{}).(func(v2.View)); ok {
			fn(v)
		}
	}
	return v, err
}

func TestForgetDuringRecall_ForgetSticksAndRestoreWorks(t *testing.T) {
	eng, _, cleanup := testEnvWithBackend(t, recallPin{v2test.New(t)})
	defer cleanup()
	ctx := context.Background()
	const vault = "apiary-log"

	for i := 0; i < 4; i++ {
		if _, err := eng.Write(ctx, &mbp.WriteRequest{
			Vault:   vault,
			Concept: fmt.Sprintf("hive %d inspection", i),
			Content: fmt.Sprintf("queen cells found on frame %d during the spring inspection", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	target, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "swarm trap relocated",
		Content: "moved the swarm trap to the east fence line before the spring inspection",
	})
	if err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)

	ws := eng.store.ResolveVaultPrefix(vault)
	tid, err := storage.ParseULID(target.ID)
	if err != nil {
		t.Fatal(err)
	}

	var fired atomic.Bool
	recallCtx := context.WithValue(ctx, afterPinKey{}, func(view v2.View) {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		if h, found, err := view.Memories().GetHeader(tid); err != nil || !found || h.State == codec.StateSoftDeleted {
			t.Fatalf("pinned target: %v, %v", h, err)
		}
		if _, err := eng.Forget(ctx, &mbp.ForgetRequest{Vault: vault, ID: target.ID}); err != nil {
			t.Errorf("Forget: %v", err)
		}
	})

	if _, err := eng.Activate(recallCtx, &mbp.ActivateRequest{
		Vault:      vault,
		Context:    []string{"swarm trap spring inspection"},
		MaxResults: 10,
	}); err != nil {
		t.Fatalf("Activate: %v", err)
	}

	if !fired.Load() {
		t.Fatal("fixture: the recall never pinned the snapshot for the target, so the forget was never interleaved")
	}

	got, err := eng.store.GetEngram(ctx, ws, tid)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != storage.StateSoftDeleted {
		t.Fatalf("forget did not stick: the memory reads as %v after a committed forget", got.State)
	}

	restored, err := eng.Restore(ctx, vault, target.ID)
	if err != nil {
		t.Fatalf("restore refused a forgotten memory: %v", err)
	}
	if restored.State != storage.StateActive {
		t.Fatalf("restore returned state %v", restored.State)
	}
	again, err := eng.store.GetEngram(ctx, ws, tid)
	if err != nil {
		t.Fatal(err)
	}
	if again.State != storage.StateActive {
		t.Fatalf("after restore the memory reads as %v", again.State)
	}
}
