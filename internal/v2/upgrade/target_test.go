package upgrade

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	v1 "github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func pinConverted(t *testing.T, dir, name string) storage.View {
	t.Helper()
	db, err := storage.Open(storage.Options{Path: filepath.Join(dir, live), Clock: policy.NewManualClock(stamp.UnixNano())})
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	vid, inc, ok := db.LookupVault(name)
	if !ok {
		t.Fatal("missing vault", name)
	}
	grant, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeFull, Principal: "reader", DatasetID: db.DatasetID(), VaultID: vid, Incarnation: inc, OpClass: policy.OpRead})
	must(t, err)
	view, err := db.Pin(context.Background(), grant)
	must(t, err)
	t.Cleanup(func() { must(t, view.Close()) })
	return view
}

func fixtureMemory(t *testing.T, b *pebble.Batch, ws [8]byte, id memoryID, content string, state codec.LifecycleState) {
	t.Helper()
	raw, err := erf.EncodeV2(&erf.Engram{ID: id, State: uint8(state), Concept: "orchard", Content: content, CreatedBy: "gardener", Tags: []string{"fruit", "season:spring"}, CreatedAt: stamp, LastAccess: stamp, UpdatedAt: stamp})
	must(t, err)
	must(t, b.Set(keys.EngramKey(ws, id), raw, nil))
}

func TestProductionRoundTrip(t *testing.T) {
	for _, ver := range []Version{{1, 6}, {2, 7}} {
		t.Run(fmt.Sprint(ver), func(t *testing.T) {
			dir := t.TempDir()
			beta := keys.VaultPrefix("beta")
			var providerHash [32]byte
			providerHash[0] = 42
			seed(t, dir, ver, func(b *pebble.Batch) {
				must(t, b.Delete([]byte("\x2f\x02repl_halt"), nil))
				if ver.Migration != 7 {
					return
				}
				set := func(k, v []byte) { must(t, b.Set(k, v, nil)) }
				set(keys.VaultMetaKey(beta), []byte("beta"))
				set(keys.VaultIncarnationKey(beta), []byte("01ARZ3NDEKTSV4RRFFQ69G5FAV"))
				set(keys.VaultNameIndexKey("beta"), beta[:])
				fixtureMemory(t, b, beta, memoryID{22}, "independent", codec.StateActive)
				for i := byte(1); i <= 7; i++ {
					state := codec.StateActive
					if i == 7 {
						state = codec.StateSoftDeleted
					}
					fixtureMemory(t, b, ws, memoryID{i}, fmt.Sprintf("nectarine cultivar%d", i), state)
				}
				for _, pair := range [][2]byte{{2, 1}, {3, 2}, {5, 4}, {6, 4}} {
					data := make([]byte, 26)
					binary.BigEndian.PutUint16(data, uint16(codec.RelSupersedes))
					binary.BigEndian.PutUint32(data[2:], math.Float32bits(1))
					set(keys.AssocFwdKey(ws, memoryID{pair[0]}, 1, memoryID{pair[1]}), data)
					set(keys.AssocRevKey(ws, memoryID{pair[1]}, 1, memoryID{pair[0]}), data)
				}
				set(keys.EntityEngramLinkKey(ws, id, keys.EntityNameHash("a")), nil)
				set(keys.ProvenanceSuffixKey(ws, memoryID{18}, uint64(stamp.UnixNano()), 2), []byte(`{"Operation":"delete","AgentID":"writer"}`))
				set(keys.ArchiveAssocKey(ws, memoryID{1}, memoryID{7}), make([]byte, 18))
				set(append([]byte{v1.VaultConfig}, "alpha"...), []byte(`{"name":"alpha"}`))
				set(append([]byte{v1.AdminUser}, "admin"...), encoded(t, auth.AdminUser{Username: "admin", PassHash: []byte("fixture")}))
				set(keys.LeaseKey(ws, id), []byte(`{"owner":"writer","heartbeat":123,"ttl":60}`))
				stages := make([]byte, 34)
				stages[0] = 8
				binary.BigEndian.PutUint64(stages[2:], 9)
				set(keys.EnrichmentStageRevKey(ws, id), stages)
				set(append([]byte{v1.ProviderHealth}, providerHash[:]...), []byte(`{"generation":12}`))
				set(keys.DigestFailureKey(ws, id, 2), bytes.Repeat([]byte{6}, 32))
			})
			path := filepath.Join(dir, legacy)
			before, walBefore := allBytes(t, path), allBytes(t, filepath.Join(dir, "wal"))
			session, err := EnsureV2(dir, Options{Target: NewTarget(), AppliedAt: stamp})
			must(t, err)
			if ver.Migration == 7 {
				raw, err := get(session.DB, prefix.ProviderHealthKey(providerHash))
				must(t, err)
				health, err := codec.DecodeImportedFields(prefix.ProviderHealthKey(providerHash), raw)
				must(t, err)
				if string(health) != `{"generation":12}` {
					t.Fatal("provider state changed")
				}
			}
			for _, kind := range []byte{prefix.KindGlobalLegacyTruncatedVerifier, prefix.KindGlobalLegacyOpReceiptLocator, prefix.KindGlobalSealedLegacyArchive} {
				n := 0
				must(t, scan(session.DB, []byte{prefix.DatasetGlobal, kind}, []byte{prefix.DatasetGlobal, kind + 1}, func(k, v []byte) error { n++; return codec.ValidateKeyAndEnvelope(k, v) }))
				if n == 0 || kind == prefix.KindGlobalLegacyTruncatedVerifier && n != 2 {
					t.Fatal("legacy family", kind, n)
				}
			}
			must(t, session.Close())
			if allBytes(t, path) != before || allBytes(t, filepath.Join(dir, "wal")) != walBefore {
				t.Fatal("source changed")
			}
			view := pinConverted(t, dir, "alpha")
			h, body, found, err := view.Memories().Get(id)
			must(t, err)
			if !found || body != "payload" || h.Concept != "topic" || h.CreatedAtNs != stamp.UnixNano() {
				t.Fatal(h, body)
			}
			results, err := view.Keywords().Search("payload", 10)
			must(t, err)
			if len(results) != 2 {
				t.Fatal(results)
			}
			stats, err := view.Stats()
			must(t, err)
			want := codec.VaultStats{Total: 2, NextOrdinal: 2, FTSVersion: 1}
			if ver.Migration == 7 {
				want.Total = 9
				want.NextOrdinal = 9
				want.Retired = 1
			}
			if stats != want {
				t.Fatal(stats)
			}
			pairs, err := view.Entities().ListCoOccurrences("a")
			must(t, err)
			if len(pairs) != 1 || pairs[0].Partner != "b" || pairs[0].Record.Count != math.MaxUint32 {
				t.Fatal(pairs)
			}
			rels, err := view.Entities().ListRelationships(id)
			must(t, err)
			if len(rels) != 1 || rels[0].Predicate != "uses" {
				t.Fatal(rels)
			}
			second := id
			second[1]++
			for _, origin := range []string{"InlineVector", "AffineVector", "FloatVector"} {
				target := second
				if origin == "InlineVector" {
					target = id
				}
				space := codec.SpaceSpec{Provider: "legacy", Model: origin, Dim: 2}.SpaceID()
				vec, ok, err := view.Vectors().GetVector(space, target)
				must(t, err)
				if !ok || vec.Origin != codec.VectorOriginLegacyUnattributed || !slices.Equal(vec.ToFloat32(), []float32{0.125, 1}) {
					t.Fatal(origin, vec, vec.ToFloat32())
				}
			}
			if ver.Migration == 6 {
				return
			}
			fenced, err := view.Memories().IsHardDeleted(memoryID{18})
			must(t, err)
			history, err := view.Memories().ListProvenance(memoryID{18})
			must(t, err)
			if !fenced || len(history) != 1 || history[0].Actor != "writer" || history[0].RecordedAtNs != stamp.UnixNano() {
				t.Fatal(fenced, history)
			}
			tagRange, err := view.Memories().ListByRawTagRange("season", "spring", "spring", true, true)
			must(t, err)
			if len(tagRange) != 7 {
				t.Fatal(tagRange)
			}
			hits, err := view.Keywords().Search("independent", 10)
			must(t, err)
			if len(hits) != 0 {
				t.Fatal("cross-vault keyword match", hits)
			}
			lease, found, err := view.Memories().GetLease(id)
			must(t, err)
			if !found || lease.Owner != "writer" || lease.TTLNs != int64(time.Minute) {
				t.Fatal(lease)
			}
			ds, ok, err := view.Memories().GetDigestState(id, 8, [32]byte{})
			must(t, err)
			if !ok || ds.StageRev != 9 {
				t.Fatal(ds)
			}
			ds, ok, err = view.Memories().GetDigestState(id, 2, [32]byte(bytes.Repeat([]byte{6}, 32)))
			must(t, err)
			if !ok || ds.Detail != strings.Repeat("06", 32) {
				t.Fatal(ds)
			}
			tags, err := view.Memories().ListByTag("fruit")
			must(t, err)
			if len(tags) != 7 {
				t.Fatal(tags)
			}
			retired, err := view.Memories().IsRetired(memoryID{7})
			must(t, err)
			if !retired {
				t.Fatal("retired memory visible")
			}
			results, err = view.Keywords().Search("nectarine", 10)
			must(t, err)
			if len(results) != 6 {
				t.Fatal(results)
			}
			gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: stamp.UnixNano()}, view.Memories())
			resolved, err := view.Lineage().Resolve(gate, memoryID{1})
			must(t, err)
			if resolved.ResolvedID != (memoryID{3}) || resolved.LineageReads != 2 {
				t.Fatal(resolved)
			}
			fork, err := view.Lineage().Resolve(gate, memoryID{4})
			must(t, err)
			if fork.AbstainedReason != "ambiguous_version" {
				t.Fatal(fork)
			}
			conflict, found, err := view.Lineage().GetConflict(memoryID{4})
			must(t, err)
			if !found || conflict.Kind != codec.ConflictMultiSuccessorFork || len(conflict.BranchIDs) != 2 {
				t.Fatal(conflict)
			}
		})
	}
}

func TestProductionInterruptedImport(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, func(b *pebble.Batch) {
		must(t, b.Delete([]byte("\x2f\x02repl_halt"), nil))
		for i := range 5000 {
			var key memoryID
			binary.BigEndian.PutUint64(key[8:], uint64(i+1))
			fixtureMemory(t, b, ws, key, "plum", codec.StateActive)
		}
	})
	before := allBytes(t, filepath.Join(dir, legacy))
	var rows uint64
	opt := Options{Target: NewTarget(), AppliedAt: stamp, Progress: func(p Progress) { rows = p.Rows }, Available: func(string) (uint64, error) {
		if rows >= 2048 {
			return 1, nil
		}
		return math.MaxUint64, nil
	}}
	_, err := EnsureV2(dir, opt)
	if err == nil || !strings.Contains(err.Error(), "available 1") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, live)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published partial import")
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".v2-import-*"))
	must(t, err)
	if len(leftovers) > 0 {
		t.Fatal(leftovers)
	}
	opt.Available = nil
	session, err := EnsureV2(dir, opt)
	must(t, err)
	must(t, session.Close())
	if allBytes(t, filepath.Join(dir, legacy)) != before {
		t.Fatal("source changed")
	}
	view := pinConverted(t, dir, "alpha")
	stats, err := view.Stats()
	must(t, err)
	df, found, err := view.Keywords().TermDF("plum")
	must(t, err)
	if stats.Total != 5002 || !found || df != 5000 {
		t.Fatal(stats, df)
	}
}

type damagedImport struct {
	Target
	index bool
}

func (d damagedImport) BuildIndexes(db *pebble.DB) error {
	if err := d.Target.BuildIndexes(db); err != nil {
		return err
	}
	if d.index {
		return db.DeleteRange([]byte{prefix.VaultDerivedIndex}, []byte{prefix.VaultPrivateState}, pebble.Sync)
	}
	return scan(db, []byte{prefix.VaultAuthoritative}, []byte{prefix.VaultDerivedIndex}, func(k, v []byte) error {
		if k[49] != prefix.KindAuthCoOccurrence {
			return nil
		}
		changed, err := codec.EncodeCoOccurrence(codec.CoOccurrence{Count: 1})
		if err != nil {
			return err
		}
		return db.Set(k, changed, pebble.Sync)
	})
}

func TestProductionRefusesDamagedStaging(t *testing.T) {
	for _, index := range []bool{false, true} {
		dir := t.TempDir()
		seed(t, dir, Version{2, 7}, nil)
		_, err := EnsureV2(dir, Options{Target: damagedImport{NewTarget(), index}, AppliedAt: stamp})
		expected := "canonical verification failed: CoOccurrence"
		if index {
			expected = "missing v2 index family"
		}
		if err == nil || !strings.Contains(err.Error(), expected) {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, live)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestProductionTrialAfterWrite(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, func(b *pebble.Batch) {
		must(t, b.Delete([]byte("\x2f\x02repl_halt"), nil))
	})
	opt := Options{Target: NewTarget(), AppliedAt: stamp}
	s, err := EnsureV2(dir, opt)
	must(t, err)
	must(t, s.Close())
	clock := policy.NewManualClock(stamp.UnixNano())
	db, err := storage.Open(storage.Options{Path: filepath.Join(dir, live), Clock: clock})
	must(t, err)
	vid, inc, ok := db.LookupVault("alpha")
	if !ok {
		t.Fatal("missing imported vault")
	}
	grant, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeFull, Principal: "writer", DatasetID: db.DatasetID(), VaultID: vid, Incarnation: inc, OpClass: policy.OpAppend})
	must(t, err)
	cmd, err := storage.PrepareRemember(storage.RememberInput{ID: memoryID{33}, Concept: "orchard", Content: "peach", Tags: []string{"fruit"}}, clock)
	must(t, err)
	_, err = db.Submit(t.Context(), grant, cmd)
	must(t, err)
	transient := memoryID{34}
	space := codec.SpaceSpec{Provider: "legacy", Model: "InlineVector", Dim: 2}.SpaceID()
	other, err := storage.PrepareRemember(storage.RememberInput{ID: transient, Concept: "transient", Content: "discarded", SpaceID: space, Embedding: []float32{1, 2}, VectorOrigin: codec.VectorOriginCaller}, clock)
	must(t, err)
	_, err = db.Submit(t.Context(), grant, other)
	must(t, err)
	mutate, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeFull, Principal: "writer", DatasetID: db.DatasetID(), VaultID: vid, Incarnation: inc, OpClass: policy.OpMutate})
	must(t, err)
	del, err := storage.PrepareHardDelete(transient)
	must(t, err)
	_, err = db.Submit(t.Context(), mutate, del)
	must(t, err)
	must(t, db.Close())
	doc := Doctor{Dir: dir, Target: NewTarget()}
	report, err := doc.Inspect()
	must(t, err)
	if report.LosslessRollback {
		t.Fatal("write missing from rollback boundary")
	}
	plan, err := PreflightUpdate(dir, opt.Target)
	must(t, err)
	must(t, RunTrial(dir, Update{"after-write", "v2", "v2.1"}, opt, plan.Workspace, opt.Target.CheckIndexes))
	view := pinConverted(t, dir, "alpha")
	results, err := view.Keywords().Search("peach", 10)
	must(t, err)
	if len(results) != 1 {
		t.Fatal(results)
	}
}
