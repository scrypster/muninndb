package storage

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/stretchr/testify/require"
)

// TestCloneVaultData_VaultCountComputedNotCopied verifies that the target vault's
// count equals the number of engrams actually copied, not the source count key.
func TestCloneVaultData_VaultCountComputedNotCopied(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	wsSource := store.VaultPrefix("src-cnt")
	wsTarget := store.VaultPrefix("dst-cnt")

	// Write 3 engrams to source.
	for i := 0; i < 3; i++ {
		_, err := store.WriteEngram(ctx, wsSource, &Engram{
			Concept: "concept",
			Content: "content",
		})
		if err != nil {
			t.Fatalf("WriteEngram[%d]: %v", i, err)
		}
	}

	if err := store.WriteVaultName(wsTarget, "dst-cnt"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}
	copied, err := store.CloneVaultData(ctx, wsSource, wsTarget, nil)
	if err != nil {
		t.Fatalf("CloneVaultData: %v", err)
	}
	if copied != 3 {
		t.Errorf("expected 3 engrams copied, got %d", copied)
	}

	// The clone resets the target's count rather than computing it: no saved
	// key may disagree with what is stored (vault_count.go).
	vaultCountKey := keys.VaultCountKey(wsTarget)
	val, err := Get(store.db, vaultCountKey)
	if err != nil {
		t.Fatalf("Get VaultCountKey: %v", err)
	}
	if len(val) == 8 {
		if storedCount := int64(binary.BigEndian.Uint64(val)); storedCount != 3 {
			t.Errorf("saved vault count = %d, want 3 or no key", storedCount)
		}
	}

	// Also verify in-memory counter.
	inMemCount := store.GetVaultCount(ctx, wsTarget)
	if inMemCount != 3 {
		t.Errorf("in-memory vault count = %d, want 3", inMemCount)
	}
}

// TestCloneVaultData_0x15VaultCountKeySkipped verifies that the 9-byte
// VaultCountKey from the source is NOT directly copied into the target keyspace.
// The test writes extra 0x15-prefix data (a count key) and checks that the target
// only has the newly computed count key value.
func TestCloneVaultData_0x15VaultCountKeySkipped(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	wsSource := store.VaultPrefix("src-skip15")
	wsTarget := store.VaultPrefix("dst-skip15")

	// Manually write an inflated VaultCountKey in source (simulates a corrupt/old count).
	srcCountKey := keys.VaultCountKey(wsSource)
	inflatedBuf := make([]byte, 8)
	binary.BigEndian.PutUint64(inflatedBuf, 9999)
	if err := store.db.Set(srcCountKey, inflatedBuf, nil); err != nil {
		t.Fatalf("write inflated count: %v", err)
	}

	// Write 1 real engram.
	_, err := store.WriteEngram(ctx, wsSource, &Engram{Concept: "c", Content: "x"})
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}

	if err := store.WriteVaultName(wsTarget, "dst-skip15"); err != nil {
		t.Fatalf("WriteVaultName: %v", err)
	}
	copied, err := store.CloneVaultData(ctx, wsSource, wsTarget, nil)
	if err != nil {
		t.Fatalf("CloneVaultData: %v", err)
	}

	// Target count must equal the real engram count (1), not the inflated
	// source value. The source's key is never copied, and the target's count
	// is reset and seeded from a scan (vault_count.go).
	dstCountKey := keys.VaultCountKey(wsTarget)
	val, err := Get(store.db, dstCountKey)
	if err != nil {
		t.Fatalf("Get dst VaultCountKey: %v", err)
	}
	if len(val) == 8 && int64(binary.BigEndian.Uint64(val)) == 9999 {
		t.Fatal("the source's count key was copied to the target")
	}
	dstCount := store.GetVaultCount(ctx, wsTarget)
	if dstCount != copied {
		t.Errorf("dst vault count = %d, want %d (copied engrams)", dstCount, copied)
	}
	if dstCount == 9999 {
		t.Error("dst vault count is the inflated source value — VaultCountKey was not skipped/recomputed")
	}
}

func TestMergeVaultData_RetryAfterScanFailure(t *testing.T) {
	for _, kind := range []byte{prefix.Engram, prefix.Embedding, prefix.TagIndex} {
		t.Run(fmt.Sprintf("%02x", kind), func(t *testing.T) {
			store := newTestStore(t)
			ctx := t.Context()
			a, b := store.VaultPrefix("day"), store.VaultPrefix("year")
			var want []ULID
			for _, item := range []string{"first", "second"} {
				id, err := store.WriteEngram(ctx, a, &Engram{Concept: item, Content: "survey", Tags: []string{"coast"}, Embedding: []float32{1, 2, 3}})
				require.NoError(t, err)
				want = append(want, id)
			}
			store.DrainProvenance()
			store.iterFault = func(p []byte, it scanIterator) scanIterator {
				if len(p) >= 9 && p[0] == kind && [8]byte(p[1:]) == a {
					return &truncatingIter{scanIterator: it, remaining: 1}
				}
				return nil
			}
			_, err := store.MergeVaultData(ctx, a, b, nil)
			store.iterFault = nil
			require.ErrorIs(t, err, errInjectedScan)
			_, err = store.MergeVaultData(ctx, a, b, nil)
			require.NoError(t, err)
			got, err := store.ListByTagInRange(ctx, b, "coast", time.Time{}, time.Time{}, 10)
			require.NoError(t, err)
			require.ElementsMatch(t, want, got)
		})
	}
}
