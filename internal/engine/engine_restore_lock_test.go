package engine

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func writeApiaryCorpus(t *testing.T, eng *Engine, vault string) storage.ULID {
	t.Helper()
	ctx := context.Background()
	for _, c := range []string{
		"inspected the north hive and found capped brood on six frames",
		"replaced the queen excluder on the south hive before the flow",
		"fed one to one syrup to the nucleus colony after the cold snap",
	} {
		if _, err := eng.Write(ctx, &mbp.WriteRequest{Vault: vault, Concept: "hive inspection", Content: c}); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "smoker fuel",
		Content: "the smokerwick pellets burn cool and long enough for a full inspection",
		Tags:    []string{"apiary-kit"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := storage.ParseULID(resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	awaitFTS(t, eng)
	return id
}

type restoreProbe struct {
	*v2.Store
	beforeRestore func() error
}

func (p *restoreProbe) Submit(ctx context.Context, grant policy.Grant, cmd v2.Prepared) (v2.Commit, error) {
	if _, ok := cmd.(*v2.PreparedRestore); ok {
		if err := p.beforeRestore(); err != nil {
			return v2.Commit{}, err
		}
	}
	return p.Store.Submit(ctx, grant, cmd)
}

func TestRestore_ReadsCommittedStateUnderLock(t *testing.T) {
	db := &restoreProbe{Store: v2test.New(t)}
	eng, _, cleanup := testEnvWithBackend(t, db)
	defer cleanup()
	ctx := context.Background()
	const vault = "apiary-restore-lock"
	id := writeApiaryCorpus(t, eng, vault)
	ws := eng.store.ResolveVaultPrefix(vault)

	if _, err := eng.Forget(ctx, &mbp.ForgetRequest{Vault: vault, ID: id.String()}); err != nil {
		t.Fatal(err)
	}
	eng.WaitWriteTimeIdle()
	var fired bool
	db.beforeRestore = func() error {
		fired = true
		return eng.store.UpdateConfidence(ctx, ws, id, 0.42)
	}
	_, err := eng.Restore(ctx, vault, id.String())
	if err != nil {
		t.Fatal(err)
	}
	if !fired {
		t.Fatal("fixture: no seam fired inside Restore")
	}

	got, err := eng.store.GetEngramUncached(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != storage.StateActive {
		t.Fatalf("state after restore = %v", got.State)
	}
	if got.Confidence != 0.42 {
		t.Fatalf("confidence = %v, want 0.42: Restore wrote back a value it read before a committed confidence change", got.Confidence)
	}
}
