package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/app"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func seedFork(h *versionHeadHarness) (string, string, string) {
	h.t.Helper()
	root, keep, rival := forkMembers(h)
	h.seedConflict(root, root, keep, root, rival)
	h.softDelete(root)
	return root, keep, rival
}
func forkMembers(h *versionHeadHarness) (string, string, string) {
	h.t.Helper()
	root := h.write("retention policy", "Telemetry rows older than ninety days are purged nightly by the vacuum sweeper.")
	keep := h.write("retention policy", "Aged instrumentation records are compacted into cold shards after one quarter.")
	rival := h.write("orchard harvest", "Ladders are stored in the apple packing shed.")
	h.eng.waitWriteTimeIdle()
	return root, keep, rival
}

func TestResolveForkRecall(t *testing.T) {
	for _, action := range []string{"unlink", "retire_other"} {
		t.Run(action, func(t *testing.T) {
			h, cleanup := newVersionHeadHarness(t)
			defer cleanup()
			root, keep, rival := seedFork(h)
			if resp := h.recall(retentionQuery); !resp.Abstained || resp.AbstainedReason != activation.AbstainAmbiguousVersion {
				t.Fatalf("before repair: %+v", resp)
			}
			if resp := h.recall("apple packing shed"); itemByID(resp, rival) == nil {
				t.Fatalf("independent rival missing: %v", ids(resp))
			}
			req := &mbp.ResolveForkRequest{Vault: "default", Action: action, LineageID: root, KeepID: keep}
			if action == "unlink" {
				req.UnlinkIDs = []string{rival}
			} else {
				req.RetireIDs = []string{rival}
			}
			ctx := withMode(auth.ModeFull)
			if _, err := h.eng.ResolveFork(ctx, req); err != nil {
				t.Fatal(err)
			}
			resp := h.recall(retentionQuery)
			if len(resp.Activations) == 0 || resp.Activations[0].ID != keep || resp.Activations[0].SubstitutedFor != root || resp.Activations[0].ChainTruncated {
				t.Fatalf("after repair: %+v", resp)
			}
			if got := supersedersOf(t, h, root); len(got) != 1 || got[0] != keep {
				t.Fatalf("remaining successors: %v", got)
			}
			if got := itemByID(h.recall("apple packing shed"), rival); (got != nil) != (action == "unlink") {
				t.Fatalf("rival after %s: %+v", action, got)
			}
			entries, err := h.eng.store.HistoryStore().Get(ctx, h.ws, h.mustParse(rival))
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, entry := range entries {
				if entry.Operation == "resolve-fork" && strings.Contains(entry.Note, action) && strings.Contains(entry.Note, root) && strings.Contains(entry.Note, keep) {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing fork decision: %+v", entries)
			}
			if _, err := h.eng.ResolveFork(ctx, req); err == nil || app.Classify(err).Code != app.CodeConflict {
				t.Fatalf("replay: %v", err)
			}
		})
	}
}

func TestResolveForkRequiresFullModeAndExactConsent(t *testing.T) {
	h, cleanup := newVersionHeadHarness(t)
	defer cleanup()
	root, keep, rival := forkMembers(h)
	next := h.write("orchard harvest", "Tools now hang beside the loading dock.")
	h.seedConflict(root, root, keep, root, rival, rival, next)
	h.softDelete(root)
	h.softDelete(rival)
	req := mbp.ResolveForkRequest{Vault: "default", LineageID: root, KeepID: keep, Action: "retire_other", RetireIDs: []string{rival}}
	refused := func(ctx context.Context, request mbp.ResolveForkRequest, code app.ErrorCode) {
		t.Helper()
		if _, err := h.eng.ResolveFork(ctx, &request); err == nil || app.Classify(err).Code != code {
			t.Fatalf("want %v, got %v", code, err)
		}
		if len(supersedersOf(t, h, root)) != 2 {
			t.Fatal("refusal changed the fork")
		}
	}
	for _, mode := range []string{"", "read_only", auth.ModeObserve, auth.ModeAppend, auth.ModeWrite} {
		refused(withMode(mode), req, app.CodePermissionDenied)
	}
	ctx := withMode(auth.ModeFull)
	refused(context.WithValue(ctx, auth.ContextVault, "other"), req, app.CodePermissionDenied)
	invalid := req
	invalid.Vault = "../test"
	refused(ctx, invalid, app.CodeInvalidArgument)
	missing := req
	missing.LineageID = storage.NewULID().String()
	refused(ctx, missing, app.CodeNotFound)
	for _, ids := range [][]string{nil, {rival, rival}, {keep}, {root}, {"bad"}, {rival[:25] + "!"}} {
		invalid = req
		invalid.RetireIDs = ids
		refused(ctx, invalid, app.CodeInvalidArgument)
	}
	refused(ctx, req, app.CodeConflict)
	req.RetireIDs = append(req.RetireIDs, next)
	if _, err := h.eng.ResolveFork(ctx, &req); err != nil {
		t.Fatal(err)
	}
	if eng := readEngram(t, h.eng, "default", next); eng.State != storage.StateSoftDeleted || eng.ValidUntil.IsZero() {
		t.Fatalf("descendant still active: %+v", eng)
	}
}

func TestLineageHeadRechecksVisibilityAndInvalidatesOnFork(t *testing.T) {
	h, cleanup := newVersionHeadHarness(t)
	defer cleanup()
	root, head := seedRetentionChain(h)
	middle := head
	for i := 1; i < 100; i++ {
		head = h.evolve(head, "retention policy", "Cold storage revision "+strconv.Itoa(i))
	}

	h.eng.waitWriteTimeIdle()
	gate := newVisibilityGate(&activation.ActivateRequest{}, time.Now())
	checked := 0
	resolve := func() supersessionWalk {
		checked = 0
		return h.eng.resolveSupersessionHead(h.ctx, h.ws, h.mustParse(root), gate, func(eng *storage.Engram) bool {
			checked++
			return gate.Nameable(h.ctx, h.eng.store, h.ws, eng)
		})
	}
	if walk := resolve(); !walk.OK || walk.Head.ID.String() != head {
		t.Fatalf("cold lookup: %+v", walk)
	}
	if walk := resolve(); !walk.OK || walk.Head.ID.String() != head || checked != 1 {
		t.Fatalf("warm lookup: %+v, checked %d versions", walk, checked)
	}
	if _, err := h.eng.Claim(h.ctx, "default", head, "another-crew", 300); err != nil {
		t.Fatal(err)
	}
	if walk := resolve(); walk.OK || walk.Reason != supersessionBlockHidden {
		t.Fatalf("leased head: %+v", walk)
	}
	dst := h.mustParse(middle)
	if _, err := h.eng.store.WriteEngram(h.ctx, h.ws, &storage.Engram{Concept: "orchard", Content: "Spare tools hang by the door.", Associations: []storage.Association{{TargetID: dst, RelType: storage.RelSupersedes, Weight: .9}}}); err != nil {
		t.Fatal(err)
	}
	if walk := resolve(); walk.OK || walk.Reason != supersessionBlockAmbiguous {
		t.Fatalf("late fork: %+v", walk)
	}
}

func TestResolveForkJoinedBranches(t *testing.T) {
	for _, scenario := range []string{"diamond", "unlink", "retire_other", "cycle"} {
		t.Run(scenario, func(t *testing.T) {
			h, cleanup := newVersionHeadHarness(t)
			defer cleanup()
			root, keep, rival := forkMembers(h)
			edges := []string{root, keep, root, rival}
			ctx := withMode(auth.ModeFull)
			req := &mbp.ResolveForkRequest{Vault: "default", LineageID: root, KeepID: keep, Action: "unlink", UnlinkIDs: []string{rival}}
			var head string
			if scenario == "cycle" {
				x := h.write("orchard", "Climb the north ladder.")
				y := h.write("orchard", "Climb the south ladder.")
				h.seedConflict(root, append(edges, rival, x, x, y, y, x)...)
				h.softDelete(root)
			} else {
				other := keep
				if scenario != "diamond" {
					other = h.write("garden", "The rake is in the tool shed.")
					edges = append(edges, root, other)
					req.UnlinkIDs = append(req.UnlinkIDs, other)
				}
				result, err := h.eng.Consolidate(ctx, "default", []string{other, rival}, "Combined storage instructions.")
				if err != nil || len(result.Archived) != 2 {
					t.Fatalf("consolidation: %+v, %v", result, err)
				}
				head = result.MergedID.String()
				source := h
				h, cleanup = newVersionHeadHarness(t)
				defer cleanup()
				members := []string{root, keep, rival, head}
				if other != keep {
					members = append(members, other)
				}
				for _, key := range members {
					e := source.engram(key)
					e.Associations = nil
					if _, err := h.eng.store.WriteEngram(h.ctx, h.ws, e); err != nil {
						t.Fatal(err)
					}
				}
				h.seedConflict(root, append(edges, other, head, rival, head)...)
				h.softDelete(root)
				if scenario == "diamond" {
					retire := &mbp.ResolveForkRequest{Vault: "default", LineageID: root, KeepID: keep, Action: "retire_other", RetireIDs: []string{rival, head}}
					if _, err := h.eng.ResolveFork(ctx, retire); !errors.Is(err, storage.ErrForkChanged) {
						t.Fatalf("retiring shared head: %v", err)
					}
				}
				if scenario == "retire_other" {
					req.Action, req.UnlinkIDs, req.RetireIDs = scenario, nil, []string{rival, other, head}
				}
			}
			if _, err := h.eng.ResolveFork(ctx, req); err != nil {
				t.Fatal(err)
			}
			if got := h.successors(root); len(got) != 1 || got[0] != keep {
				t.Fatalf("remaining successors: %v", got)
			}
			if head != "" {
				if got := h.successors(rival); len(got) != 1 || got[0] != head {
					t.Fatalf("lost join: %v", got)
				}
				if (h.engram(head).State == storage.StateSoftDeleted) != (scenario == "retire_other") {
					t.Fatalf("unexpected merged state: %v", h.engram(head).State)
				}
			}
		})
	}
}

type forkBackend struct {
	*v2.Store
	beforeCommit func() error
}

func (b *forkBackend) Submit(ctx context.Context, g policy.Grant, p v2.Prepared) (v2.Commit, error) {
	if _, ok := p.(*v2.PreparedResolveFork); ok {
		if err := b.beforeCommit(); err != nil {
			return v2.Commit{}, err
		}
	}
	return b.Store.Submit(ctx, g, p)
}

func TestResolveForkCommitDemotion(t *testing.T) {
	db := v2test.New(t)
	eng, _, cleanup := testEnvWithBackend(t, &forkBackend{db, func() error {
		return mbp.ErrNotLeader
	}})
	defer cleanup()
	h := &versionHeadHarness{db: db, t: t, eng: eng, ctx: t.Context(), ws: eng.store.ResolveVaultPrefix("default")}
	root, keep, rival := seedFork(h)
	_, err := eng.ResolveFork(withMode(auth.ModeFull), &mbp.ResolveForkRequest{Vault: "default", LineageID: root, KeepID: keep, Action: "unlink", UnlinkIDs: []string{rival}})
	if !errors.Is(err, mbp.ErrNotLeader) || len(h.successors(root)) != 2 {
		t.Fatalf("commit refusal: %v", err)
	}
	for _, failure := range []error{err, fmt.Errorf("commit: %w", mbp.ErrNotLeader)} {
		rest := app.ToREST(failure)
		mcp, _ := app.ToMCP(failure)
		wire, _ := app.ToMBP(failure)
		if rest.HTTPStatus != 421 || mcp != -32002 || wire != 4015 {
			t.Errorf("demotion: REST %d MCP %d MBP %d", rest.HTTPStatus, mcp, wire)
		}
	}
}

func TestResolveForkSerializesKeptHeadMutation(t *testing.T) {
	for _, op := range []string{"forget", "archive"} {
		t.Run(op, func(t *testing.T) {
			atCommit := make(chan struct{})
			resume := make(chan struct{})
			db := v2test.New(t)
			eng, _, cleanup := testEnvWithBackend(t, &forkBackend{db, func() error {
				close(atCommit)
				<-resume
				return nil
			}})
			defer cleanup()
			h := &versionHeadHarness{db: db, t: t, eng: eng, ctx: t.Context(), ws: eng.store.ResolveVaultPrefix("default")}
			root, keep, rival := forkMembers(h)
			head := h.write("retention policy", "Use refrigerated storage.")
			h.seedConflict(root, root, keep, root, rival, keep, head)
			h.softDelete(root)
			h.softDelete(keep)
			repair := make(chan error, 1)
			go func() {
				_, err := eng.ResolveFork(withMode(auth.ModeFull), &mbp.ResolveForkRequest{Vault: "default", LineageID: root, KeepID: keep, Action: "retire_other", RetireIDs: []string{rival}})
				repair <- err
			}()
			select {
			case <-atCommit:
			case err := <-repair:
				t.Fatalf("repair missed commit: %v", err)
			case <-time.After(5 * time.Second):
				close(resume)
				<-repair
				t.Fatal("repair stalled")
			}
			if mu := eng.evolveLock(h.ws, h.mustParse(head)); mu.TryLock() {
				mu.Unlock()
				t.Error("kept head can evolve during commit")
			}
			mutation := make(chan error, 1)
			started := make(chan struct{})
			go func() {
				close(started)
				if op == "forget" {
					_, err := eng.Forget(h.ctx, &mbp.ForgetRequest{Vault: "default", ID: head})
					mutation <- err
				} else {
					mutation <- eng.UpdateLifecycleState(h.ctx, "default", head, "archived")
				}
				close(mutation)
			}()
			<-started
			select {
			case err := <-mutation:
				t.Errorf("%s finished before fork commit: %v", op, err)
			case <-time.After(100 * time.Millisecond):
			}
			close(resume)
			if err := <-repair; err != nil {
				t.Fatal(err)
			}
			if err := <-mutation; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLineageHeadCacheCapacity(t *testing.T) {
	var cache lineageHeadCache
	members := make(map[storage.ULID]bool)
	for i := range 100000 {
		var id storage.ULID
		binary.BigEndian.PutUint64(id[:], uint64(i))
		members[id] = true
	}
	cache.remember([8]byte{}, members, storage.NewULID(), 1)
	if len(cache.heads) > maxLineageHeads {
		t.Fatalf("cached %d heads", len(cache.heads))
	}
}

func (h *versionHeadHarness) seedConflict(root string, pairs ...string) {
	h.t.Helper()
	h.eng.waitWriteTimeIdle()
	var edges [][2][16]byte
	for i := 0; i < len(pairs); i += 2 {
		edges = append(edges, [2][16]byte{h.mustParse(pairs[i]), h.mustParse(pairs[i+1])})
	}
	v2test.SeedConflict(h.t, h.db, "default", h.mustParse(root), edges...)
	for _, edge := range edges {
		if _, err := h.eng.store.StampValidUntil(h.ctx, h.ws, edge[0], time.Now(), true); err != nil {
			h.t.Fatal(err)
		}
	}
}
