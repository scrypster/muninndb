package replication

import (
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
)

// The applier hands every committed batch to onCommitted and calls onReset
// when a snapshot rebases the cursor — the store's derived retired set depends
// on both (storage/retired.go).
func TestApplier_CommitHooks(t *testing.T) {
	db, err := pebble.Open("applier-hooks", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := NewApplier(db)
	var reprs [][]byte
	resets := 0
	a.SetCommitHooks(func(r []byte) { reprs = append(reprs, r) }, func() { resets++ })

	if err := a.Apply(ReplicationEntry{Seq: 1, Op: OpSet, Key: []byte("k1"), Value: []byte("v")}); err != nil {
		t.Fatal(err)
	}
	b := db.NewBatch()
	_ = b.Set([]byte("k2"), []byte("v"), nil)
	if err := a.Apply(ReplicationEntry{Seq: 2, Op: OpBatch, Value: b.Repr()}); err != nil {
		t.Fatal(err)
	}
	b.Close()
	if len(reprs) != 2 {
		t.Fatalf("onCommitted called %d times for 2 applied entries", len(reprs))
	}
	if err := a.ResetTo(2); err != nil { // same seq: the cursor does not move, the state was still replaced
		t.Fatal(err)
	}
	if resets != 1 {
		t.Fatalf("onReset called %d times after a resnapshot rebase, want 1", resets)
	}
}

type recordingGuard struct {
	events *[]string
}

func (g recordingGuard) Lock()   { *g.events = append(*g.events, "lock") }
func (g recordingGuard) Unlock() { *g.events = append(*g.events, "unlock") }

func TestApplier_PostCommitHookRunsAfterApplyGuardUnlock(t *testing.T) {
	db, err := pebble.Open("applier-post-commit", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	a := NewApplier(db)
	var events []string
	var postReprs int
	a.SetApplyGuard(recordingGuard{events: &events})
	a.SetCommitHooks(func(r []byte) {
		if len(r) == 0 {
			t.Error("onCommitted received empty repr")
		}
		events = append(events, "committed")
	}, nil)
	a.SetPostCommitHook(func(r []byte) {
		if len(r) == 0 {
			t.Error("onAfterCommitted received empty repr")
		}
		postReprs++
		events = append(events, "afterCommitted")
	})

	if err := a.Apply(ReplicationEntry{Seq: 1, Op: OpSet, Key: []byte("k1"), Value: []byte("v1")}); err != nil {
		t.Fatal(err)
	}
	want := []string{"lock", "committed", "unlock", "afterCommitted"}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events = %v, want %v", events, want)
		}
	}
	if postReprs != 1 {
		t.Fatalf("postReprs = %d, want 1", postReprs)
	}
}
