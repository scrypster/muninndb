package storage_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
)

// A vault's engram count is seeded from a scan the first time anything touches
// the vault in a process. Every path that counts a write used to seed it AFTER
// committing that write, so the scan already saw the new engrams and the
// following Add counted them a second time: one high after a single write,
// 2k after a first batch of k. The count is persisted and trusted on restart,
// so the inflation was permanent, and PruneVault (excess = count - MaxEngrams)
// deleted real memories to pay for it. These tests pin every counting path.

func vcEngram(i int) *storage.Engram {
	return &storage.Engram{Concept: fmt.Sprintf("apiary note %d", i), Content: fmt.Sprintf("hive %d was inspected and the brood looked even", i)}
}

func TestVaultCount_FirstSingleWritesNotInflated(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("vc-single")
	for i := 0; i < 3; i++ {
		if _, err := ps.WriteEngram(ctx, ws, vcEngram(i)); err != nil {
			t.Fatal(err)
		}
	}
	if got := ps.GetVaultCount(ctx, ws); got != 3 {
		t.Fatalf("GetVaultCount = %d after 3 writes into a fresh vault, want 3", got)
	}
}

func TestVaultCount_FirstBatchNotInflated(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("vc-batch")
	items := make([]storage.EngramBatchItem, 5)
	for i := range items {
		items[i] = storage.EngramBatchItem{WSPrefix: ws, Engram: vcEngram(i)}
	}
	_, errs := ps.WriteEngramBatch(ctx, items)
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := ps.GetVaultCount(ctx, ws); got != 5 {
		t.Fatalf("GetVaultCount = %d after a first batch of 5, want 5", got)
	}
}

func TestVaultCount_FirstStoreBatchNotInflated(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	ws := ps.VaultPrefix("vc-storebatch")
	b := ps.NewBatch()
	for i := 0; i < 4; i++ {
		if err := b.WriteEngram(ctx, ws, vcEngram(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	b.Discard()
	if got := ps.GetVaultCount(ctx, ws); got != 4 {
		t.Fatalf("GetVaultCount = %d after a first storage.StoreBatch of 4, want 4", got)
	}
}

func TestVaultCount_ConcurrentFirstWritesCountEachOnce(t *testing.T) {
	ps := newV2Store(t)
	ctx := context.Background()
	const vaults, singles, batches, perBatch = 20, 6, 3, 4
	for v := 0; v < vaults; v++ {
		ws := ps.VaultPrefix(fmt.Sprintf("vcc%05d", v)) // 8 bytes: a distinct prefix per vault
		var wg sync.WaitGroup
		start := make(chan struct{})
		errc := make(chan error, singles+batches)
		for g := 0; g < singles; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start
				if _, err := ps.WriteEngram(ctx, ws, vcEngram(g)); err != nil {
					errc <- err
				}
			}(g)
		}
		for g := 0; g < batches; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start
				items := make([]storage.EngramBatchItem, perBatch)
				for i := range items {
					items[i] = storage.EngramBatchItem{WSPrefix: ws, Engram: vcEngram(100 + g*perBatch + i)}
				}
				_, errs := ps.WriteEngramBatch(ctx, items)
				for _, err := range errs {
					if err != nil {
						errc <- err
					}
				}
			}(g)
		}
		close(start)
		wg.Wait()
		close(errc)
		for err := range errc {
			t.Fatal(err)
		}
		want := int64(singles + batches*perBatch)
		if got := ps.GetVaultCount(ctx, ws); got != want {
			t.Fatalf("vault %d: GetVaultCount = %d after %d concurrent first writes, want %d", v, got, want, want)
		}
	}
}
