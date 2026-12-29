package storage

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type refEngram struct {
	id         [16]byte
	concept    string
	content    string
	tags       []string
	state      codec.LifecycleState
	superseded bool
	successor  [16]byte
	bodyRev    uint64
}

type refModel struct {
	engrams map[[16]byte]*refEngram
	ids     [][16]byte
}

func newRefModel() *refModel {
	return &refModel{engrams: make(map[[16]byte]*refEngram)}
}

func (m *refModel) counts() (total, retired uint64) {
	for _, e := range m.engrams {
		total++
		if e.state.IsRetired() {
			retired++
		}
	}
	return total, retired
}

func (m *refModel) activeIDs() [][16]byte {
	var out [][16]byte
	for _, id := range m.ids {
		if e, ok := m.engrams[id]; ok && !e.state.IsRetired() {
			out = append(out, id)
		}
	}
	return out
}

func (m *refModel) softDeletedTrashIDs() [][16]byte {
	var out [][16]byte
	for _, id := range m.ids {
		if e, ok := m.engrams[id]; ok && e.state == codec.StateSoftDeleted && !e.superseded {
			out = append(out, id)
		}
	}
	return out
}

func (m *refModel) existingIDs() [][16]byte {
	var out [][16]byte
	for _, id := range m.ids {
		if _, ok := m.engrams[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

func (m *refModel) canonicalHead(id [16]byte) [16]byte {
	cur := id
	var zero [16]byte
	for {
		e, ok := m.engrams[cur]
		if !ok || e.successor == zero {
			return cur
		}
		cur = e.successor
	}
}

func TestDifferentialAgainstSerialReferenceModel(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(20261228))
	ref := newRefModel()

	verifyViewMatchesModel := func(step int, v View, model *refModel) {
		t.Helper()
		stats, err := v.Stats()
		if err != nil {
			t.Fatalf("step %d Stats: %v", step, err)
		}
		wantTotal, wantRetired := model.counts()
		if stats.Total != wantTotal || stats.Retired != wantRetired {
			t.Fatalf("step %d VaultStats mismatch: got total=%d retired=%d, want total=%d retired=%d",
				step, stats.Total, stats.Retired, wantTotal, wantRetired)
		}

		for id, want := range model.engrams {
			hdr, body, found, err := v.Memories().Get(id)
			if err != nil || !found {
				t.Fatalf("step %d Get(%x): found=%v err=%v", step, id, found, err)
			}
			if hdr.State != want.state || hdr.Concept != want.concept || body != want.content || hdr.BodyRev != want.bodyRev {
				t.Fatalf("step %d engram %x mismatch: got state=%d bodyRev=%d body=%q, want state=%d bodyRev=%d body=%q",
					step, id, hdr.State, hdr.BodyRev, body, want.state, want.bodyRev, want.content)
			}
			gotTags := append([]string(nil), hdr.Tags...)
			wantTags := append([]string(nil), want.tags...)
			sort.Strings(gotTags)
			sort.Strings(wantTags)
			if len(gotTags) != len(wantTags) {
				t.Fatalf("step %d tags length mismatch on %x: got %v want %v", step, id, gotTags, wantTags)
			}
			for i := range gotTags {
				if gotTags[i] != wantTags[i] {
					t.Fatalf("step %d tag mismatch on %x: got %v want %v", step, id, gotTags, wantTags)
				}
			}
			isRet, err := v.Memories().IsRetired(id)
			if err != nil {
				t.Fatalf("step %d IsRetired(%x): %v", step, id, err)
			}
			if isRet != want.state.IsRetired() {
				t.Fatalf("step %d IsRetired(%x)=%v want %v", step, id, isRet, want.state.IsRetired())
			}

			if !want.state.IsRetired() {
				hits, _, err := v.Keywords().SearchLive(want.concept, 50, 16)
				if err != nil {
					t.Fatalf("step %d SearchLive(%q): %v", step, want.concept, err)
				}
				seen := false
				for _, h := range hits {
					if h.ID == id {
						seen = true
						break
					}
				}
				if !seen {
					t.Fatalf("step %d live engram %x (%q) missing from FTS SearchLive", step, id, want.concept)
				}
			}

			if want.superseded {
				headID := model.canonicalHead(id)
				if headObj, ok := model.engrams[headID]; ok && !headObj.state.IsRetired() {
					gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: env.clock.NowUnixNano()}, nil)
					res, err := v.Lineage().Resolve(gate, id)
					if err != nil {
						t.Fatalf("step %d Lineage.Resolve(%x): %v", step, id, err)
					}
					if res.Status != lineage.ResolveSubstituted || res.ResolvedID != headID {
						t.Fatalf("step %d Lineage.Resolve(%x) got status=%d id=%x, want %x", step, id, res.Status, res.ResolvedID, headID)
					}
				}
			}
		}
	}

	var pinnedSnapshots []struct {
		view  View
		total uint64
	}
	defer func() {
		for _, ps := range pinnedSnapshots {
			_ = ps.view.Close()
		}
	}()

	const steps = 250
	for step := 1; step <= steps; step++ {
		env.clock.Advance(time.Millisecond)
		op := rng.Intn(100)

		switch {
		case op < 35 || len(ref.engrams) == 0:
			concept := fmt.Sprintf("uniquetok%d", step)
			content := fmt.Sprintf("document payload for step %d with keyword %s", step, concept)
			tags := []string{fmt.Sprintf("k:%d", step%5), "gen:v2"}
			prep, err := PrepareRemember(RememberInput{Concept: concept, Content: content, Tags: tags}, env.clock)
			if err != nil {
				t.Fatal(err)
			}
			cmt, err := env.store.Submit(ctx, env.full, prep)
			if err != nil {
				t.Fatalf("step %d Remember: %v", step, err)
			}
			rr := cmt.Result.(RememberResult)
			ref.engrams[rr.ID] = &refEngram{
				id:      rr.ID,
				concept: concept,
				content: content,
				tags:    tags,
				state:   codec.StateActive,
				bodyRev: 1,
			}
			ref.ids = append(ref.ids, rr.ID)

		case op < 55:
			actives := ref.activeIDs()
			if len(actives) == 0 {
				continue
			}
			target := actives[rng.Intn(len(actives))]
			newConcept := fmt.Sprintf("evolvedtok%d", step)
			newContent := fmt.Sprintf("evolved body step %d for %s", step, newConcept)
			prep, err := PrepareEvolve(EvolveInput{
				TargetID:   target,
				NewConcept: newConcept,
				NewContent: newContent,
			}, env.clock)
			if err != nil {
				t.Fatal(err)
			}
			cmt, err := env.store.Submit(ctx, env.full, prep)
			if err != nil {
				t.Fatalf("step %d Evolve(%x): %v", step, target, err)
			}
			er := cmt.Result.(EvolveResult)
			pred := ref.engrams[target]
			pred.state = codec.StateSoftDeleted
			pred.superseded = true
			pred.successor = er.SuccessorID
			ref.engrams[er.SuccessorID] = &refEngram{
				id:      er.SuccessorID,
				concept: newConcept,
				content: newContent,
				tags:    cloneStrings(pred.tags),
				state:   codec.StateActive,
				bodyRev: 1,
			}
			ref.ids = append(ref.ids, er.SuccessorID)

		case op < 75:
			existing := ref.existingIDs()
			if len(existing) == 0 {
				continue
			}
			target := existing[rng.Intn(len(existing))]
			newTags := []string{fmt.Sprintf("k:%d", step%7), fmt.Sprintf("round:%d", step)}
			prep, err := PrepareUpdateTags(target, newTags)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.store.Submit(ctx, env.full, prep); err != nil {
				t.Fatalf("step %d UpdateTags: %v", step, err)
			}
			ref.engrams[target].tags = newTags

		case op < 85:
			actives := ref.activeIDs()
			if len(actives) == 0 {
				continue
			}
			target := actives[rng.Intn(len(actives))]
			prep, _ := PrepareSoftDelete(target, nil)
			if _, err := env.store.Submit(ctx, env.full, prep); err != nil {
				t.Fatalf("step %d SoftDelete: %v", step, err)
			}
			ref.engrams[target].state = codec.StateSoftDeleted

		case op < 92:
			trash := ref.softDeletedTrashIDs()
			if len(trash) == 0 {
				continue
			}
			target := trash[rng.Intn(len(trash))]
			prep, _ := PrepareRestore(target)
			if _, err := env.store.Submit(ctx, env.full, prep); err != nil {
				t.Fatalf("step %d Restore: %v", step, err)
			}
			ref.engrams[target].state = codec.StateActive

		case op < 98:
			existing := ref.existingIDs()
			if len(existing) == 0 {
				continue
			}
			target := existing[rng.Intn(len(existing))]
			if ref.engrams[target].superseded {
				continue
			}
			var isHeadOfChain bool
			for _, other := range ref.engrams {
				if other.successor == target {
					isHeadOfChain = true
					break
				}
			}
			if isHeadOfChain {
				continue
			}
			prep, _ := PrepareHardDelete(target)
			if _, err := env.store.Submit(ctx, env.full, prep); err != nil {
				t.Fatalf("step %d HardDelete: %v", step, err)
			}
			delete(ref.engrams, target)

		default:
			if step == 125 {
				pClear := PrepareClearVault(env.clock)
				clrCmt, err := env.store.Submit(ctx, env.admin, pClear)
				if err != nil {
					t.Fatalf("step %d ClearVault: %v", step, err)
				}
				clrRes := clrCmt.Result.(ClearVaultResult)
				env.rebindIncarnation(t, clrRes.NewIncarnationID)
				ref = newRefModel()
			}
		}

		if step%10 == 0 || step == steps {
			v, err := env.store.Pin(ctx, env.read)
			if err != nil {
				t.Fatalf("step %d Pin: %v", step, err)
			}
			verifyViewMatchesModel(step, v, ref)
			if step%50 == 0 {
				tot, _ := ref.counts()
				pinnedSnapshots = append(pinnedSnapshots, struct {
					view  View
					total uint64
				}{view: v, total: tot})
			} else {
				_ = v.Close()
			}
		}
	}

	for i, ps := range pinnedSnapshots {
		st, err := ps.view.Stats()
		if err != nil {
			t.Fatalf("pinned snapshot %d Stats: %v", i, err)
		}
		if st.Total != ps.total {
			t.Fatalf("snapshot isolation broken on pinned view %d: got Total=%d, want %d", i, st.Total, ps.total)
		}
	}
}

func TestConcurrentWritersAndPinnedReadersSnapshotInvariantsUnderRace(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	store, err := Open(Options{
		Path:                "race-v2",
		FS:                  vfs.NewMem(),
		Clock:               clock,
		GroupCommitDelay:    200 * time.Microsecond,
		GroupCommitMaxReqs:  32,
		GroupCommitMaxBytes: 512 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: store.DatasetID(), OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("racevault", clock)
	vc, err := store.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	vid := vcRes.VaultID
	incID := vcRes.IncarnationID
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "w", Mode: policy.ModeFull, DatasetID: store.DatasetID(), VaultID: vid, Incarnation: incID, OpClass: policy.OpMutate})
	ro, _ := policy.IssueGrant(policy.GrantSpec{Principal: "r", Mode: policy.ModeObserve, DatasetID: store.DatasetID(), VaultID: vid, Incarnation: incID, OpClass: policy.OpRead, ReadOnly: true})

	var mu sync.Mutex
	var sharedIDs [][16]byte
	addID := func(id [16]byte) {
		mu.Lock()
		sharedIDs = append(sharedIDs, id)
		mu.Unlock()
	}
	pickID := func(r *rand.Rand) ([16]byte, bool) {
		mu.Lock()
		defer mu.Unlock()
		if len(sharedIDs) == 0 {
			return [16]byte{}, false
		}
		return sharedIDs[r.Intn(len(sharedIDs))], true
	}

	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	var checksPassed int64
	var checksMu sync.Mutex

	for rIdx := 0; rIdx < 4; rIdx++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				v, err := store.Pin(ctx, ro)
				if err != nil {
					t.Errorf("reader Pin: %v", err)
					return
				}
				st1, err := v.Stats()
				if err != nil {
					v.Close()
					t.Errorf("reader Stats: %v", err)
					return
				}
				pv := v.(*pinnedView)
				hdrRng := prefix.VaultKindRange(prefix.VaultAuthoritative, pv.scope, prefix.KindAuthHeaderV2)
				it, err := pv.root.snap.NewIter(&pebble.IterOptions{LowerBound: hdrRng.Lower, UpperBound: hdrRng.Upper})
				if err != nil {
					v.Close()
					t.Errorf("reader NewIter: %v", err)
					return
				}
				var actualTotal, actualRetired uint64
				for it.First(); it.Valid(); it.Next() {
					h, decErr := codec.DecodeHeaderV2(it.Value())
					if decErr != nil {
						t.Errorf("reader DecodeHeaderV2: %v", decErr)
						break
					}
					actualTotal++
					isRet := pv.isRetiredByOrdinal(h.DenseOrdinal)
					if h.State.IsRetired() {
						actualRetired++
					}
					if isRet != h.State.IsRetired() {
						t.Errorf("STO-23/COG-9 bitmap disagreement on %x: header retired=%v bitmap=%v", h.ID, h.State.IsRetired(), isRet)
					}
				}
				it.Close()

				if st1.Total != actualTotal || st1.Retired != actualRetired {
					t.Errorf("snapshot stats mismatch: stats=(%d,%d) actual=(%d,%d)", st1.Total, st1.Retired, actualTotal, actualRetired)
				}
				st2, _ := v.Stats()
				if st1 != st2 {
					t.Errorf("pinned view mutated while held: %+v vs %+v", st1, st2)
				}
				_, _, _ = v.Keywords().SearchLive("concurrent", 10, 4)
				v.Close()

				checksMu.Lock()
				checksPassed++
				checksMu.Unlock()
			}
		}()
	}

	var writerWG sync.WaitGroup
	for wIdx := 0; wIdx < 8; wIdx++ {
		writerWG.Add(1)
		go func(worker int) {
			defer writerWG.Done()
			r := rand.New(rand.NewSource(int64(1000 + worker)))
			for step := 0; step < 30; step++ {
				clock.Advance(time.Microsecond * 100)
				switch step % 5 {
				case 0, 1:
					p, _ := PrepareRemember(RememberInput{
						Concept: fmt.Sprintf("concurrent worker %d step %d", worker, step),
						Content: fmt.Sprintf("concurrent payload worker %d step %d", worker, step),
						Tags:    []string{fmt.Sprintf("w:%d", worker)},
					}, clock)
					c, err := store.Submit(ctx, full, p)
					if err != nil {
						t.Errorf("worker %d remember: %v", worker, err)
						return
					}
					addID(c.Result.(RememberResult).ID)
				case 2:
					if id, ok := pickID(r); ok {
						p, _ := PrepareUpdateTags(id, []string{fmt.Sprintf("w:%d", worker), fmt.Sprintf("s:%d", step)})
						_, _ = store.Submit(ctx, full, p)
					}
				case 3:
					if id, ok := pickID(r); ok {
						p, _ := PrepareEvolve(EvolveInput{
							TargetID:   id,
							NewConcept: fmt.Sprintf("concurrent evolved %d-%d", worker, step),
							NewContent: "updated concurrent fact",
						}, clock)
						if c, err := store.Submit(ctx, full, p); err == nil {
							addID(c.Result.(EvolveResult).SuccessorID)
						}
					}
				case 4:
					if id, ok := pickID(r); ok {
						if r.Intn(2) == 0 {
							p, _ := PrepareSoftDelete(id, nil)
							_, _ = store.Submit(ctx, full, p)
						} else {
							p, _ := PrepareRestore(id)
							_, _ = store.Submit(ctx, full, p)
						}
					}
				}
			}
		}(wIdx)
	}

	writerWG.Wait()
	close(stopReaders)
	readerWG.Wait()

	lastTicket := store.WorkTracker().LatestTicket()
	if _, err := store.WorkTracker().WaitIdle(ctx, lastTicket); err != nil {
		t.Fatalf("WorkTracker.WaitIdle: %v", err)
	}

	vFinal, err := store.Pin(ctx, ro)
	if err != nil {
		t.Fatal(err)
	}
	defer vFinal.Close()
	pvFinal := vFinal.(*pinnedView)
	ftsStats, err := vFinal.Keywords().Stats()
	if err != nil {
		t.Fatal(err)
	}
	ledgerRng := prefix.VaultKindRange(prefix.VaultDerivedIndex, pvFinal.scope, prefix.KindIdxFTSDocLedger)
	it, err := pvFinal.root.snap.NewIter(&pebble.IterOptions{LowerBound: ledgerRng.Lower, UpperBound: ledgerRng.Upper})
	if err != nil {
		t.Fatal(err)
	}
	var ledgerCount uint64
	for it.First(); it.Valid(); it.Next() {
		ledgerCount++
	}
	it.Close()
	if ftsStats.TotalDocs != ledgerCount {
		t.Fatalf("FTSStats.TotalDocs (%d) != actual FTSDocLedger count (%d)", ftsStats.TotalDocs, ledgerCount)
	}
	if checksPassed == 0 {
		t.Fatalf("expected concurrent readers to execute snapshot consistency checks")
	}
}
