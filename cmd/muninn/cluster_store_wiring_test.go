package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"

	"github.com/scrypster/muninndb/internal/replication"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func wiringOpen(t *testing.T, dir string) (*storage.PebbleStore, *pebble.DB) {
	t.Helper()
	db, err := storage.OpenPebble(dir, storage.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	return storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 100}), db
}

// wiringSeed writes n memories through the store's own write path and saves
// the count, as a follower's recount at open would have.
func wiringSeed(t *testing.T, store *storage.PebbleStore, ws [8]byte, n int) []storage.ULID {
	t.Helper()
	var ids []storage.ULID
	for i := 0; i < n; i++ {
		id, err := store.WriteEngram(context.Background(), ws, &storage.Engram{
			Concept: fmt.Sprintf("signal box %d", i), Content: fmt.Sprintf("signal box %d was relevered", i)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	store.FlushCounters()
	return ids
}

// The applier wiring in server.go is what tells the store that a follower's
// applied records never moved its counts. Through it, a former follower's
// clean restart recounts instead of trusting the stale count.
func TestWireApplierToStore_FollowerCountsAreNotCertified(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, db := wiringOpen(t, dir)
	ws := store.VaultPrefix("signal-boxes")
	ids := wiringSeed(t, store, ws, 8)

	b := db.NewBatch() // the leader forgets 3: one replicated batch, never committed here
	for _, id := range ids[:3] {
		if err := b.Delete(keys.EngramKey(ws, [16]byte(id)), nil); err != nil {
			t.Fatal(err)
		}
	}
	repr := append([]byte(nil), b.Repr()...)
	b.Close()

	applier := replication.NewApplier(db)
	wireApplierToStore(applier, store, nil)
	if err := applier.Apply(replication.ReplicationEntry{Seq: 1, Op: replication.OpBatch, Value: repr}); err != nil {
		t.Fatal(err)
	}
	if got := store.GetVaultCount(ctx, ws); got != 5 {
		t.Errorf("running follower counts %d records after deleting three of eight", got)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	again, _ := wiringOpen(t, dir)
	defer again.Close()
	if got := again.GetVaultCount(ctx, ws); got != 5 {
		t.Fatalf("after a clean restart the former follower counts %d for a vault holding 5", got)
	}
}

// The promotion hook resets a stale count.
func TestVaultCountResetAtPromotion_ResetsAStaleCount(t *testing.T) {
	ctx := context.Background()
	store, db := wiringOpen(t, t.TempDir())
	defer store.Close()
	ws := store.VaultPrefix("signal-boxes")
	ids := wiringSeed(t, store, ws, 8)
	b := db.NewBatch() // raw deletes, as the applier writes them
	for _, id := range ids[:3] {
		if err := b.Delete(keys.EngramKey(ws, [16]byte(id)), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	b.Close()
	if got := store.GetVaultCount(ctx, ws); got != 8 {
		t.Fatalf("fixture: stale count %d, want 8", got)
	}
	vaultCountResetAtPromotion(store)(1)
	if got := store.GetVaultCount(ctx, ws); got != 5 {
		t.Fatalf("count %d after the promotion hook, the vault holds 5", got)
	}
}

// server.go must install both, and the promotion hook must be in place before
// the coordinator starts: set later (after startCoordinator, or from a
// goroutine) it can miss the first promotion. Removing or moving either line
// leaves the functions above tested and the server unprotected, so the source
// is checked: each call must exist, and the BeforeBecomingCortex assignment
// must sit in the same function as the startCoordinator call, outside any
// function literal, and before it.
func TestServerWiresVaultCountsIntoTheCluster(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "server.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var stack []ast.Node // enclosing FuncDecl and FuncLit nodes
	var applierWired bool
	var hookFunc, startFunc ast.Node
	var hookPos, startPos token.Pos
	top := func() ast.Node {
		if len(stack) == 0 {
			return nil
		}
		return stack[len(stack)-1]
	}
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		ast.Inspect(n, func(c ast.Node) bool {
			if c == nil || c == n {
				return c != nil
			}
			switch x := c.(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				stack = append(stack, x)
				walk(x)
				stack = stack[:len(stack)-1]
				return false
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok {
					switch id.Name {
					case "wireApplierToStore":
						applierWired = true
					case "startCoordinator":
						if startFunc == nil {
							startFunc, startPos = top(), x.Pos()
						}
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "BeforeBecomingCortex" || i >= len(x.Rhs) {
						continue
					}
					if call, ok := x.Rhs[i].(*ast.CallExpr); ok {
						if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "vaultCountResetAtPromotion" {
							hookFunc, hookPos = top(), x.Pos()
						}
					}
				}
			}
			return true
		})
	}
	walk(f)
	if !applierWired {
		t.Error("server.go no longer calls wireApplierToStore: a follower's clean Close certifies stale vault counts")
	}
	if hookFunc == nil {
		t.Fatal("server.go no longer sets BeforeBecomingCortex to vaultCountResetAtPromotion: a new leader prunes from a follower's stale counts")
	}
	if startFunc == nil {
		t.Fatal("server.go has no startCoordinator call: this check needs updating to where the coordinator now starts")
	}
	if hookFunc != startFunc || hookPos > startPos {
		t.Error("server.go sets BeforeBecomingCortex inside a function literal or after startCoordinator: " +
			"a promotion that runs first takes the leader role on a follower's stale counts")
	}
}

func TestWireApplierToStore_SerializesEvolveRepairWithReplicatedDelete(t *testing.T) {
	newFixture := func(t *testing.T) (*storage.PebbleStore, *replication.Applier, [8]byte, storage.ULID, []byte) {
		t.Helper()
		ctx := context.Background()
		store, db := wiringOpen(t, t.TempDir())
		t.Cleanup(func() { _ = store.Close() })

		ws := store.VaultPrefix("repair-wire")
		if err := store.WriteVaultName(ws, "repair-wire"); err != nil {
			t.Fatal(err)
		}
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "wired-target",
			Content: "target engram for applier serialization",
		})
		if err != nil {
			t.Fatal(err)
		}

		delBatch := db.NewBatch()
		if err := delBatch.Delete(keys.EngramKey(ws, id), nil); err != nil {
			t.Fatal(err)
		}
		if err := delBatch.Delete(keys.MetaKey(ws, id), nil); err != nil {
			t.Fatal(err)
		}
		repr := append([]byte(nil), delBatch.Repr()...)
		delBatch.Close()

		applier := replication.NewApplier(db)
		wireApplierToStore(applier, store, nil)
		return store, applier, ws, id, repr
	}

	t.Run("replicated delete before lock aborts repair at reread", func(t *testing.T) {
		ctx := context.Background()
		store, applier, ws, id, repr := newFixture(t)

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, gotID storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && gotID == id {
				close(paused)
				<-resume
			}
		})
		defer restore()

		errCh := make(chan error, 1)
		go func() {
			_, rErr := store.RepairEvolveEntityCarry(ctx, ws, id, []string{"Alice"}, nil, 0x08)
			errCh <- rErr
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			close(resume)
			t.Fatal("repair did not reach beforeCommit hook")
		}
		if err := applier.Apply(replication.ReplicationEntry{Seq: 1, Op: replication.OpBatch, Value: repr}); err != nil {
			close(resume)
			t.Fatalf("applier.Apply: %v", err)
		}
		close(resume)
		if err := <-errCh; err != nil {
			t.Fatalf("RepairEvolveEntityCarry: %v", err)
		}
		if _, err := store.GetEngramUncached(ctx, ws, id); err == nil {
			t.Fatal("wireApplierToStore did not prevent paused repair from resurrecting replicated hard delete")
		}
	})

	t.Run("replicated delete after validation waits on ApplyGuard mutual exclusion", func(t *testing.T) {
		ctx := context.Background()
		store, applier, ws, id, repr := newFixture(t)

		paused := make(chan struct{})
		resume := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, gotID storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommitLocked" && gotID == id {
				close(paused)
				<-resume
			}
		})
		defer restore()

		repairErrCh := make(chan error, 1)
		go func() {
			_, rErr := store.RepairEvolveEntityCarry(ctx, ws, id, []string{"Alice"}, nil, 0x08)
			repairErrCh <- rErr
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			close(resume)
			t.Fatal("repair did not reach beforeCommitLocked hook")
		}

		applyErrCh := make(chan error, 1)
		go func() {
			applyErrCh <- applier.Apply(replication.ReplicationEntry{Seq: 1, Op: replication.OpBatch, Value: repr})
		}()

		bypassed := false
		var applyErr error
		select {
		case applyErr = <-applyErrCh:
			bypassed = true
		case <-time.After(75 * time.Millisecond):
		}

		close(resume)

		select {
		case err := <-repairErrCh:
			if err != nil {
				t.Fatalf("RepairEvolveEntityCarry: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("RepairEvolveEntityCarry did not finish after resume")
		}

		if !bypassed {
			select {
			case applyErr = <-applyErrCh:
			case <-time.After(5 * time.Second):
				t.Fatal("applier.Apply did not finish after repair released ApplyGuard")
			}
		}
		if applyErr != nil {
			t.Fatalf("applier.Apply: %v", applyErr)
		}
		if bypassed {
			t.Error("applier.Apply completed while repair held applierMu after final validation: ApplyGuard mutual exclusion is missing")
		}
		if _, err := store.GetEngramUncached(ctx, ws, id); err == nil {
			t.Fatal("repair committed after unguarded replicated hard delete and resurrected the deleted engram")
		}
	})
}

func waitForStackOrDone(substr string, timeout time.Duration, done ...<-chan struct{}) bool {
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 256*1024)
	for time.Now().Before(deadline) {
		for _, ch := range done {
			select {
			case <-ch:
				return false
			default:
			}
		}
		n := runtime.Stack(buf, true)
		if strings.Contains(string(buf[:n]), substr) {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

func TestWireApplierToStore_NoDeadlockAcrossRepairDeleteAndApplier(t *testing.T) {
	type fixture struct {
		store       *storage.PebbleStore
		db          *pebble.DB
		applier     *replication.Applier
		repLog      *replication.ReplicationLog
		ws          [8]byte
		id1         storage.ULID
		id2         storage.ULID
		id3         storage.ULID
		del3Repr    []byte
		demoted     *atomic.Bool
		pauseAppend *atomic.Bool
		appendHit   chan struct{}
		appendGo    chan struct{}
		deadlocked  *atomic.Bool
	}

	newFixture := func(t *testing.T) *fixture {
		t.Helper()
		ctx := context.Background()
		db, err := storage.OpenPebble(t.TempDir(), storage.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		repLog := replication.NewReplicationLog(db)
		demoted := &atomic.Bool{}
		pauseAppend := &atomic.Bool{}
		appendHit := make(chan struct{})
		appendGo := make(chan struct{})
		var appendSignaled atomic.Bool
		deadlocked := &atomic.Bool{}
		deadlocked.Store(true)

		store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{
			CacheSize: 100,
			RepLogAppend: func(op uint8, key, value []byte) error {
				if demoted.Load() {
					return nil
				}
				_, aErr := repLog.Append(replication.WALOp(op), key, value)
				if aErr != nil {
					return aErr
				}
				if pauseAppend.Load() && appendSignaled.CompareAndSwap(false, true) {
					close(appendHit)
					<-appendGo
				}
				return nil
			},
			RepLogCommit: func(batch *pebble.Batch, commit func() error) error {
				if demoted.Load() {
					return mbp.ErrNotLeader
				}
				return repLog.CommitBatch(batch, commit)
			},
		})
		t.Cleanup(func() {
			if !deadlocked.Load() {
				_ = store.Close()
			}
		})

		ws := store.VaultPrefix("deadlock-repro")
		if err := store.WriteVaultName(ws, "deadlock-repro"); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertEntityRecord(ctx, ws, storage.EntityRecord{
			Name:       "Ada",
			Type:       "person",
			Confidence: 1.0,
		}, "inline"); err != nil {
			t.Fatal(err)
		}

		id1, err := store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "target-1",
			Content: "successor 1 awaiting repair",
		})
		if err != nil {
			t.Fatal(err)
		}

		var id2 storage.ULID
		for i := 0; i < 64; i++ {
			cand, wErr := store.WriteEngram(ctx, ws, &storage.Engram{
				Concept: fmt.Sprintf("sibling-2-%d", i),
				Content: fmt.Sprintf("sibling engram %d linked to Ada", i),
			})
			if wErr != nil {
				t.Fatal(wErr)
			}
			unlock1 := store.LockEngram(id1)
			sameStripe := store.EngramStripeHeldForTesting(cand)
			unlock1()
			if !sameStripe {
				id2 = cand
				break
			}
		}
		if id2 == (storage.ULID{}) {
			t.Fatal("failed to allocate sibling engram on a distinct casLocks stripe")
		}
		if err := store.WriteEntityEngramLink(ctx, ws, id2, "Ada"); err != nil {
			t.Fatal(err)
		}

		id3, err := store.WriteEngram(ctx, ws, &storage.Engram{
			Concept: "replicated-3",
			Content: "engram deleted by replicated batch",
		})
		if err != nil {
			t.Fatal(err)
		}

		if got := store.GetVaultCount(ctx, ws); got < 3 {
			t.Fatalf("seeded vault count = %d, want >= 3", got)
		}

		del3 := db.NewBatch()
		if err := del3.Delete(keys.EngramKey(ws, id3), nil); err != nil {
			t.Fatal(err)
		}
		if err := del3.Delete(keys.MetaKey(ws, id3), nil); err != nil {
			t.Fatal(err)
		}
		del3Repr := bytes.Clone(del3.Repr())
		del3.Close()

		applier := replication.NewApplier(db)
		wireApplierToStore(applier, store, nil)

		return &fixture{
			store:       store,
			db:          db,
			applier:     applier,
			repLog:      repLog,
			ws:          ws,
			id1:         id1,
			id2:         id2,
			id3:         id3,
			del3Repr:    del3Repr,
			demoted:     demoted,
			pauseAppend: pauseAppend,
			appendHit:   appendHit,
			appendGo:    appendGo,
			deadlocked:  deadlocked,
		}
	}

	awaitAll := func(t *testing.T, f *fixture, timeout time.Duration, repairErrCh, deleteErrCh, applyErrCh <-chan error) (repairErr, deleteErr, applyErr error) {
		t.Helper()
		var gotRepair, gotDelete, gotApply bool
		deadline := time.After(timeout)
		for !(gotRepair && gotDelete && gotApply) {
			select {
			case repairErr = <-repairErrCh:
				gotRepair = true
			case deleteErr = <-deleteErrCh:
				gotDelete = true
			case applyErr = <-applyErrCh:
				gotApply = true
			case <-deadline:
				doneCount := 0
				if gotRepair {
					doneCount++
				}
				if gotDelete {
					doneCount++
				}
				if gotApply {
					doneCount++
				}
				t.Fatalf("deadlock: only %d of 3 operations returned within %v (repair=%v delete=%v apply=%v)",
					doneCount, timeout, gotRepair, gotDelete, gotApply)
			}
		}
		f.deadlocked.Store(false)
		return repairErr, deleteErr, applyErr
	}

	t.Run("different engrams sharing one entity", func(t *testing.T) {
		ctx := context.Background()
		f := newFixture(t)

		repairPaused := make(chan struct{})
		resumeRepair := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, gotID storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && gotID == f.id1 {
				close(repairPaused)
				<-resumeRepair
			}
		})
		defer restore()

		repairErrCh := make(chan error, 1)
		repairDone := make(chan struct{})
		go func() {
			defer close(repairDone)
			_, err := f.store.RepairEvolveEntityCarry(ctx, f.ws, f.id1, []string{"Ada"}, nil, 0x08)
			repairErrCh <- err
		}()

		select {
		case <-repairPaused:
		case <-time.After(5 * time.Second):
			close(resumeRepair)
			close(f.appendGo)
			t.Fatal("repair did not reach beforeCommit hook")
		}

		f.pauseAppend.Store(true)
		deleteErrCh := make(chan error, 1)
		go func() {
			_, err := f.store.DeleteEngram(ctx, f.ws, f.id2)
			deleteErrCh <- err
		}()

		select {
		case <-f.appendHit:
		case <-time.After(5 * time.Second):
			close(resumeRepair)
			close(f.appendGo)
			t.Fatal("DeleteEngram did not reach post-append pause")
		}

		f.demoted.Store(true)

		applyErrCh := make(chan error, 1)
		applyDone := make(chan struct{})
		go func() {
			defer close(applyDone)
			applyErrCh <- f.applier.Apply(replication.ReplicationEntry{
				Seq:   1,
				Op:    replication.OpBatch,
				Value: f.del3Repr,
			})
		}()

		waitForStackOrDone("dropCounter", 500*time.Millisecond, applyDone)

		close(resumeRepair)
		waitForStackOrDone("commitStagedRepairCarry", 200*time.Millisecond, repairDone)
		close(f.appendGo)

		repairErr, deleteErr, applyErr := awaitAll(t, f, 2*time.Second, repairErrCh, deleteErrCh, applyErrCh)
		if deleteErr != nil {
			t.Fatalf("DeleteEngram: %v", deleteErr)
		}
		if applyErr != nil {
			t.Fatalf("applier.Apply: %v", applyErr)
		}
		if repairErr != nil && !errors.Is(repairErr, mbp.ErrNotLeader) {
			t.Fatalf("RepairEvolveEntityCarry: got %v, want nil or ErrNotLeader", repairErr)
		}
		if _, err := f.store.GetEngramUncached(ctx, f.ws, f.id2); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("deleted id2 err = %v, want ErrNotFound", err)
		}
		if _, err := f.store.GetEngramUncached(ctx, f.ws, f.id3); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("replicated-deleted id3 err = %v, want ErrNotFound", err)
		}
	})

	t.Run("same successor at beforeCommit", func(t *testing.T) {
		ctx := context.Background()
		f := newFixture(t)
		close(f.appendGo)

		repairPaused := make(chan struct{})
		resumeRepair := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, gotID storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommit" && gotID == f.id1 {
				close(repairPaused)
				<-resumeRepair
			}
		})
		defer restore()

		repairErrCh := make(chan error, 1)
		go func() {
			_, err := f.store.RepairEvolveEntityCarry(ctx, f.ws, f.id1, []string{"Ada"}, nil, 0x08)
			repairErrCh <- err
		}()

		select {
		case <-repairPaused:
		case <-time.After(5 * time.Second):
			close(resumeRepair)
			t.Fatal("repair did not reach beforeCommit hook")
		}

		deleteErrCh := make(chan error, 1)
		deleteDone := make(chan struct{})
		go func() {
			defer close(deleteDone)
			_, err := f.store.DeleteEngram(ctx, f.ws, f.id1)
			deleteErrCh <- err
		}()

		waitForStackOrDone("LockEngram", 300*time.Millisecond, deleteDone)

		f.demoted.Store(true)

		applyErrCh := make(chan error, 1)
		applyDone := make(chan struct{})
		go func() {
			defer close(applyDone)
			applyErrCh <- f.applier.Apply(replication.ReplicationEntry{
				Seq:   1,
				Op:    replication.OpBatch,
				Value: f.del3Repr,
			})
		}()

		waitForStackOrDone("dropCounter", 300*time.Millisecond, applyDone)

		close(resumeRepair)

		repairErr, deleteErr, applyErr := awaitAll(t, f, 2*time.Second, repairErrCh, deleteErrCh, applyErrCh)
		if deleteErr != nil {
			t.Fatalf("DeleteEngram: %v", deleteErr)
		}
		if applyErr != nil {
			t.Fatalf("applier.Apply: %v", applyErr)
		}
		if repairErr != nil && !errors.Is(repairErr, mbp.ErrNotLeader) {
			t.Fatalf("RepairEvolveEntityCarry: got %v, want nil or ErrNotLeader", repairErr)
		}
		if _, err := f.store.GetEngramUncached(ctx, f.ws, f.id1); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("deleted id1 was resurrected: err = %v", err)
		}
		if _, err := f.store.GetEngramUncached(ctx, f.ws, f.id3); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("replicated-deleted id3 err = %v, want ErrNotFound", err)
		}
	})

	t.Run("same successor at beforeCommitLocked", func(t *testing.T) {
		ctx := context.Background()
		f := newFixture(t)
		close(f.appendGo)

		repairPaused := make(chan struct{})
		resumeRepair := make(chan struct{})
		restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, gotID storage.ULID) {
			if op == "RepairEvolveEntityCarry:beforeCommitLocked" && gotID == f.id1 {
				close(repairPaused)
				<-resumeRepair
			}
		})
		defer restore()

		repairErrCh := make(chan error, 1)
		go func() {
			_, err := f.store.RepairEvolveEntityCarry(ctx, f.ws, f.id1, []string{"Ada"}, nil, 0x08)
			repairErrCh <- err
		}()

		select {
		case <-repairPaused:
		case <-time.After(5 * time.Second):
			close(resumeRepair)
			t.Fatal("repair did not reach beforeCommitLocked hook")
		}

		deleteErrCh := make(chan error, 1)
		deleteDone := make(chan struct{})
		go func() {
			defer close(deleteDone)
			_, err := f.store.DeleteEngram(ctx, f.ws, f.id1)
			deleteErrCh <- err
		}()

		waitForStackOrDone("LockEngram", 300*time.Millisecond, deleteDone)

		f.demoted.Store(true)

		applyErrCh := make(chan error, 1)
		applyDone := make(chan struct{})
		go func() {
			defer close(applyDone)
			applyErrCh <- f.applier.Apply(replication.ReplicationEntry{
				Seq:   1,
				Op:    replication.OpBatch,
				Value: f.del3Repr,
			})
		}()

		waitForStackOrDone("storeApplyGuard", 300*time.Millisecond, applyDone)

		close(resumeRepair)

		repairErr, deleteErr, applyErr := awaitAll(t, f, 2*time.Second, repairErrCh, deleteErrCh, applyErrCh)
		if deleteErr != nil {
			t.Fatalf("DeleteEngram: %v", deleteErr)
		}
		if applyErr != nil {
			t.Fatalf("applier.Apply: %v", applyErr)
		}
		if repairErr != nil && !errors.Is(repairErr, mbp.ErrNotLeader) {
			t.Fatalf("RepairEvolveEntityCarry: got %v, want nil or ErrNotLeader", repairErr)
		}
		if _, err := f.store.GetEngramUncached(ctx, f.ws, f.id1); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("deleted id1 was resurrected: err = %v", err)
		}
		if _, err := f.store.GetEngramUncached(ctx, f.ws, f.id3); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("replicated-deleted id3 err = %v, want ErrNotFound", err)
		}
	})

	t.Run("DeleteVaultIfEmpty with TransitionCache Flush and Applier Apply", func(t *testing.T) {
		ctx := context.Background()
		db, err := storage.OpenPebble(t.TempDir(), storage.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		deadlocked := &atomic.Bool{}
		deadlocked.Store(true)
		store := storage.NewPebbleStore(db, storage.PebbleStoreConfig{CacheSize: 100})
		t.Cleanup(func() {
			if !deadlocked.Load() {
				_ = store.Close()
			}
		})

		const name = "wf-deadlock"
		ws := store.VaultPrefix(name)
		if err := store.WriteVaultName(ws, name); err != nil {
			t.Fatal(err)
		}
		if got := store.GetVaultCount(ctx, ws); got != 0 {
			t.Fatalf("seeded empty vault count = %d, want 0", got)
		}
		store.TransitionCache().Incr(ws, storage.NewULID(), storage.NewULID())

		delBatch := db.NewBatch()
		if err := delBatch.Delete(keys.EngramKey(ws, storage.NewULID()), nil); err != nil {
			t.Fatal(err)
		}
		delRepr := bytes.Clone(delBatch.Repr())
		delBatch.Close()

		applier := replication.NewApplier(db)
		wireApplierToStore(applier, store, nil)

		deleteEntered := make(chan struct{})
		resumeDelete := make(chan struct{})
		deleteErrCh := make(chan error, 1)
		go func() {
			b := db.NewBatch()
			defer b.Close()
			_, dErr := store.DeleteVaultIfEmpty(name, b, func() (func(), error) {
				close(deleteEntered)
				<-resumeDelete
				return func() {}, nil
			})
			deleteErrCh <- dErr
		}()

		select {
		case <-deleteEntered:
		case <-time.After(5 * time.Second):
			close(resumeDelete)
			t.Fatal("DeleteVaultIfEmpty did not acquire vault count lock")
		}

		applyErrCh := make(chan error, 1)
		applyDone := make(chan struct{})
		go func() {
			defer close(applyDone)
			applyErrCh <- applier.Apply(replication.ReplicationEntry{
				Seq:   1,
				Op:    replication.OpBatch,
				Value: delRepr,
			})
		}()
		waitForStackOrDone("dropCounter", 500*time.Millisecond, applyDone)

		flushErrCh := make(chan error, 1)
		flushDone := make(chan struct{})
		go func() {
			defer close(flushDone)
			flushErrCh <- store.TransitionCache().Flush(ctx)
		}()
		waitForStackOrDone("TransitionCache).Flush", 200*time.Millisecond, flushDone)

		close(resumeDelete)

		var gotDelete, gotApply, gotFlush bool
		var deleteErr, applyErr, flushErr error
		deadline := time.After(2 * time.Second)
		for !(gotDelete && gotApply && gotFlush) {
			select {
			case deleteErr = <-deleteErrCh:
				gotDelete = true
			case applyErr = <-applyErrCh:
				gotApply = true
			case flushErr = <-flushErrCh:
				gotFlush = true
			case <-deadline:
				t.Fatalf("deadlock across DeleteVaultIfEmpty/Flush/Apply (delete=%v apply=%v flush=%v)",
					gotDelete, gotApply, gotFlush)
			}
		}
		deadlocked.Store(false)
		if deleteErr != nil {
			t.Fatalf("DeleteVaultIfEmpty: %v", deleteErr)
		}
		if applyErr != nil {
			t.Fatalf("applier.Apply: %v", applyErr)
		}
		if flushErr != nil {
			t.Fatalf("TransitionCache.Flush: %v", flushErr)
		}
	})
}
