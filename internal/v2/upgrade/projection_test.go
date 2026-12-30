package upgrade

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	v1 "github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func convertFixture(t *testing.T, version Version, extra func(*pebble.Batch), check func(*pebble.DB)) string {
	t.Helper()
	dir := t.TempDir()
	seed(t, dir, version, func(b *pebble.Batch) {
		must(t, b.Delete([]byte("\x2f\x02repl_halt"), nil))
		extra(b)
	})
	s, err := EnsureV2(dir, Options{Target: NewTarget(), AppliedAt: stamp})
	must(t, err)
	defer func() { must(t, s.Close()) }()
	if check != nil {
		check(s.DB)
	}
	return dir
}

func checkSealed(t *testing.T, db *pebble.DB, key, value []byte, want bool) {
	t.Helper()
	raw, err := get(db, prefix.NodeRootKey())
	must(t, err)
	root, err := codec.DecodeNodeRoot(raw)
	must(t, err)
	hash := sha256.Sum256(key)
	k := append([]byte{prefix.DatasetGlobal, prefix.KindGlobalSealedLegacyArchive}, root.ActiveDataset[:]...)
	k = append(k, hash[:]...)
	raw, err = get(db, k)
	if !want {
		if !errors.Is(err, pebble.ErrNotFound) {
			t.Errorf("unexpected archive for %x: %v", key, err)
		}
		return
	}
	if errors.Is(err, pebble.ErrNotFound) {
		t.Errorf("missing archive for %x", key)
		return
	}
	must(t, err)
	data, err := codec.DecodeImportedFields(k, raw)
	must(t, err)
	if !bytes.Equal(data, append(append(number(uint64(len(key))), key...), value...)) {
		t.Errorf("archive changed for %x", key)
	}
}

func assocValue(rel codec.RelType) []byte {
	data := make([]byte, 26)
	binary.BigEndian.PutUint16(data, uint16(rel))
	binary.BigEndian.PutUint32(data[2:], math.Float32bits(1))
	return data
}

func TestProjectionSealsOrphanedVaultRows(t *testing.T) {
	orphan := keys.VaultPrefix("removed")
	other := id
	other[1]++
	rows := []struct{ key, value []byte }{
		{keys.EmbeddingKey(orphan, id), erf.EncodeQuantizedEmbedding([]float32{1, 0})},
		{keys.CallerEmbeddingKey(orphan, id), []byte{1}},
		{keys.HNSWNodeKey(orphan, other, 0xff), []byte{0x3f, 0x80, 0, 0, 0, 0, 0, 0}},
		{keys.TransitionKey(orphan, id, other), binary.BigEndian.AppendUint32(nil, 3)},
	}
	valid := keys.TransitionKey(ws, id, other)
	count := binary.BigEndian.AppendUint32(nil, 7)
	dir := convertFixture(t, Version{1, 6}, func(b *pebble.Batch) {
		for _, row := range rows {
			must(t, b.Set(row.key, row.value, nil))
		}
		must(t, b.Set(valid, count, nil))
	}, func(db *pebble.DB) {
		for _, row := range rows {
			checkSealed(t, db, row.key, row.value, true)
		}
		checkSealed(t, db, valid, count, false)
	})
	got, err := pinConverted(t, dir, "alpha").ListPASTransitions(0)
	must(t, err)
	if len(got) != 1 || got[0].Src != id || got[0].Dst != other || got[0].Count != 7 {
		t.Fatalf("unexpected transitions in surviving vault: %v", got)
	}
}

func TestProjectionCollisions(t *testing.T) {
	src, dst := memoryID{20}, memoryID{10}
	for _, kind := range []string{"live and archived supersession", "weights", "contradictions", "inline"} {
		t.Run(kind, func(t *testing.T) {
			var displaced, raw []byte
			dir := convertFixture(t, Version{2, 7}, func(b *pebble.Batch) {
				fixtureMemory(t, b, ws, src, "new", codec.StateActive)
				fixtureMemory(t, b, ws, dst, "old", codec.StateActive)
				switch kind {
				case "live and archived supersession":
					displaced, raw = keys.ArchiveAssocKey(ws, src, dst), assocValue(codec.RelSupersedes)
					must(t, b.Set(keys.AssocFwdKey(ws, src, 1, dst), raw, nil))
				case "weights":
					displaced, raw = keys.AssocFwdKey(ws, src, 0.5, dst), assocValue(codec.RelRelatesTo)
					must(t, b.Set(keys.AssocFwdKey(ws, src, 0.9, dst), raw, nil))
				case "contradictions":
					displaced, raw = keys.ContradictionKey(ws, 2, 3, src), dst[:]
					must(t, b.Set(keys.ContradictionKey(ws, 1, 2, src), raw, nil))
				case "inline":
					displaced = keys.EngramKey(ws, src)
					a := erf.Association{TargetID: dst, RelType: uint16(codec.RelRelatesTo), Weight: 0.9, CreatedAt: stamp}
					other := a
					other.Weight = 0.5
					duplicates := []erf.Association{a}
					for range 1000 {
						duplicates = append(duplicates, other)
					}
					var err error
					raw, err = erf.Encode(&erf.Engram{ID: src, Concept: "new", Content: "new", CreatedAt: stamp, Associations: duplicates})
					must(t, err)
				}
				must(t, b.Set(displaced, raw, nil))
			}, func(db *pebble.DB) { checkSealed(t, db, displaced, raw, true) })
			view := pinConverted(t, dir, "alpha")
			switch kind {
			case "weights", "inline":
				edge, found, err := view.Relations().GetEdge(src, codec.RelRelatesTo, dst)
				must(t, err)
				if !found || edge.Weight != 0.9 {
					t.Fatal(edge, found)
				}
			case "live and archived supersession":
				head, found, err := view.Lineage().GetHead(dst)
				must(t, err)
				if !found || head.CanonicalHead != src {
					t.Fatal("missing live declaration")
				}
			}
		})
	}
}

func TestProjectionSharedEntity(t *testing.T) {
	for _, source := range []string{"inline", "external", "extra metadata"} {
		t.Run(source, func(t *testing.T) {
			hash := keys.EntityNameHash("a")
			key := append([]byte{v1.Entity}, hash[:]...)
			fields := map[string]string{"name": "a", "source": source, "state": "active"}
			if source == "extra metadata" {
				fields["source"] = "inline"
				fields["legacy_label"] = "other"
			}
			raw := packed(t, fields)
			dir := convertFixture(t, Version{1, 5}, func(b *pebble.Batch) {
				beta := keys.VaultPrefix("beta")
				must(t, b.Set(keys.VaultMetaKey(beta), []byte("beta"), nil))
				fixtureMemory(t, b, beta, memoryID{55}, "other", codec.StateActive)
				must(t, b.Set(keys.EntityReverseIndexKey(hash, beta, memoryID{55}), nil, nil))
				must(t, b.Set(key, raw, nil))
			}, func(db *pebble.DB) { checkSealed(t, db, key, raw, source != "inline") })
			for _, name := range []string{"alpha", "beta"} {
				t.Run(name, func(t *testing.T) {
					rec, ok, err := pinConverted(t, dir, name).Entities().GetEntity("a")
					must(t, err)
					if !ok || rec.MentionCount != 1 {
						t.Fatal(rec, ok)
					}
				})
			}
		})
	}
}

func TestProjectionJSONEntity(t *testing.T) {
	hash := keys.EntityNameHash("jsonent")
	key := append([]byte{v1.Entity}, hash[:]...)
	raw := []byte(`{"name":"JsonEnt","source":"inline","state":"active","type":"place","confidence":0.75,"first_seen":101,"updated_at":202,"mention_count":1}`)
	dir := convertFixture(t, Version{1, 5}, func(b *pebble.Batch) {
		must(t, b.Set(key, raw, nil))
		must(t, b.Set(keys.EntityReverseIndexKey(hash, ws, id), nil, nil))
	}, func(db *pebble.DB) { checkSealed(t, db, key, raw, false) })
	rec, ok, err := pinConverted(t, dir, "alpha").Entities().GetEntity("jsonent")
	must(t, err)
	if !ok || rec != (codec.EntityRecord{Name: "jsonent", DisplayName: "JsonEnt", EntityType: "place", Confidence: 0.75, FirstSeenNs: 101, LastSeenNs: 202, MentionCount: 1}) {
		t.Fatal(rec, ok)
	}
}

func TestProjectionOrphanMention(t *testing.T) {
	key := keys.EntityEngramLinkKey(ws, memoryID{99}, keys.EntityNameHash("a"))
	convertFixture(t, Version{2, 7}, func(b *pebble.Batch) { must(t, b.Set(key, nil, nil)) }, func(db *pebble.DB) { checkSealed(t, db, key, nil, true) })
}

func TestProjectionDigestFailures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		raw, stages []byte
	}{
		{"combined", []byte{0x80}, []byte{0x80, 4}},
		{"embed", []byte{0x80, 0}, []byte{0x80}},
		{"enrich", []byte{0, 1}, []byte{4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := convertFixture(t, Version{2, 7}, func(b *pebble.Batch) { must(t, b.Set(keys.DigestFlagsKey(id), tc.raw, nil)) }, nil)
			view := pinConverted(t, dir, "alpha")
			for _, stage := range tc.stages {
				state, ok, err := view.Memories().GetDigestState(id, stage, [32]byte{})
				must(t, err)
				if !ok || state.Status != codec.DigestStatusFailed || stage == 4 && state.Detail != "0x100" {
					t.Errorf("stage %x: %+v found=%v", stage, state, ok)
				}
			}
		})
	}
}

func submitAndTrial(t *testing.T, dir string, mutate storage.Prepared, remember ...memoryID) {
	t.Helper()
	clock := policy.NewManualClock(stamp.UnixNano())
	db, err := storage.Open(storage.Options{Path: filepath.Join(dir, live), Clock: clock})
	must(t, err)
	vid, inc, ok := db.LookupVault("alpha")
	if !ok {
		t.Fatal("missing vault")
	}
	submit := func(op policy.OpClass, cmd storage.Prepared) {
		grant, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeFull, Principal: "writer", DatasetID: db.DatasetID(), VaultID: vid, Incarnation: inc, OpClass: op})
		must(t, err)
		_, err = db.Submit(t.Context(), grant, cmd)
		must(t, err)
	}
	for _, mid := range remember {
		cmd, err := storage.PrepareRemember(storage.RememberInput{ID: mid, Concept: "fruit", Content: fmt.Sprintf("fruit %d", mid[0])}, clock)
		must(t, err)
		submit(policy.OpAppend, cmd)
	}
	submit(policy.OpMutate, mutate)
	must(t, db.Close())
	opt := Options{Target: NewTarget(), AppliedAt: stamp}
	plan, err := PreflightUpdate(dir, opt.Target)
	must(t, err)
	must(t, RunTrial(dir, Update{"after-mutation", "v2", "v2.1"}, opt, plan.Workspace, opt.Target.CheckIndexes))
}

func TestTrialAfterMutation(t *testing.T) {
	a, b := memoryID{10}, memoryID{20}
	clock := policy.NewManualClock(stamp.UnixNano())
	for _, kind := range []string{"evolve", "consolidate", "archived tags"} {
		t.Run(kind, func(t *testing.T) {
			dir := convertFixture(t, Version{2, 7}, func(batch *pebble.Batch) {
				if kind == "archived tags" {
					fixtureMemory(t, batch, ws, a, "hidden", codec.StateArchived)
				}
			}, nil)
			switch kind {
			case "evolve":
				cmd, err := storage.PrepareEvolve(storage.EvolveInput{TargetID: a, SuccessorID: b, NewConcept: "pear", NewContent: "ripe"}, clock)
				must(t, err)
				submitAndTrial(t, dir, cmd, a)
			case "consolidate":
				cmd, err := storage.PrepareConsolidate(storage.ConsolidateInput{SourceIDs: []memoryID{b, a}, MergedID: memoryID{30}, Concept: "harvest", Content: "fruit"}, clock)
				must(t, err)
				submitAndTrial(t, dir, cmd, a, b)
			case "archived tags":
				cmd, err := storage.PrepareUpdateTags(a, []string{"peach"})
				must(t, err)
				submitAndTrial(t, dir, cmd)
			}
		})
	}
}

func TestProjectionDanglingSupersession(t *testing.T) {
	pred, succ := memoryID{10}, memoryID{20}
	for _, survivor := range []memoryID{pred, succ} {
		t.Run(fmt.Sprintf("survivor-%d", survivor[0]), func(t *testing.T) {
			key, raw := keys.ArchiveAssocKey(ws, succ, pred), assocValue(codec.RelSupersedes)
			dir := convertFixture(t, Version{2, 7}, func(batch *pebble.Batch) {
				fixtureMemory(t, batch, ws, survivor, "survivor", codec.StateActive)
				must(t, batch.Set(key, raw, nil))
			}, func(db *pebble.DB) { checkSealed(t, db, key, raw, true) })
			t.Run("standalone", func(t *testing.T) {
				view := pinConverted(t, dir, "alpha")
				h, found, err := view.Memories().GetHeader(survivor)
				must(t, err)
				if !found || h.LineageID != (memoryID{}) {
					t.Error(h)
				}
				head, found, err := view.Lineage().GetHead(pred)
				must(t, err)
				if found {
					t.Error(head)
				}
			})
			cmd, err := storage.PrepareEvolve(storage.EvolveInput{TargetID: survivor, SuccessorID: memoryID{30}, NewConcept: "pear", NewContent: "ripe"}, policy.NewManualClock(stamp.UnixNano()))
			must(t, err)
			submitAndTrial(t, dir, cmd)
		})
	}
}

type observingReader struct {
	pebble.Reader
	observe func()
}

func (r observingReader) NewIter(opts *pebble.IterOptions) (*pebble.Iterator, error) {
	r.observe()
	return r.Reader.NewIter(opts)
}

func TestVerifyIndexesWithoutSystemTemp(t *testing.T) {
	dir, tmp := t.TempDir(), t.TempDir()
	target := NewTarget()
	s, err := EnsureV2(dir, Options{Target: target, AppliedAt: stamp})
	must(t, err)
	defer func() { must(t, s.Close()) }()
	for _, env := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(env, tmp)
	}
	stages := func() []string {
		paths, err := filepath.Glob(filepath.Join(dir, ".v2-import-*", "CURRENT"))
		must(t, err)
		return paths
	}
	observed := false
	reader := observingReader{s.DB, func() {
		entries, err := os.ReadDir(tmp)
		must(t, err)
		if len(entries) > 0 {
			t.Fatalf("system temp files: %v", entries)
		}
		observed = observed || len(stages()) == 1
	}}
	must(t, target.CheckIndexes(dir, reader))
	if !observed || len(stages()) != 0 {
		t.Fatalf("verification database observed=%v remaining=%v", observed, stages())
	}
}

func TestProjectionEquivalentKeys(t *testing.T) {
	a, b := keys.EntityNameHash("a"), keys.EntityNameHash("b")
	for _, kind := range []string{"co-occurrence", "relationship", "digest"} {
		t.Run(kind, func(t *testing.T) {
			var displaced, raw []byte
			dir := convertFixture(t, Version{2, 7}, func(batch *pebble.Batch) {
				switch kind {
				case "co-occurrence":
					displaced = keys.CoOccurrenceKey(ws, b, a)
					raw = packed(t, map[string]any{"a": "b", "b": "a", "n": uint32(12)})
					if bytes.Compare(b[:], a[:]) < 0 {
						must(t, batch.Set(displaced, raw, nil))
						displaced = keys.CoOccurrenceKey(ws, a, b)
						raw = packed(t, map[string]any{"a": "a", "b": "b", "n": uint32(23)})
					}
				case "relationship":
					full := keys.RelationshipKey(ws, id, a, keys.PredicateHash("uses"), b)
					short := append(append(full[:33:33], 2), b[:]...)
					raw = packed(t, map[string]string{"from_entity": "a", "to_entity": "b", "rel_type": "uses"})
					if bytes.Compare(full, short) > 0 {
						full, short = short, full
					}
					must(t, batch.Set(full, raw, nil))
					displaced = short
				case "digest":
					displaced = keys.DigestFailureKey(ws, id, 2)
					raw = make([]byte, 32)
				}
				must(t, batch.Set(displaced, raw, nil))
			}, func(db *pebble.DB) { checkSealed(t, db, displaced, raw, true) })
			if kind == "relationship" {
				rels, err := pinConverted(t, dir, "alpha").Entities().ListRelationships(id)
				must(t, err)
				if len(rels) != 1 {
					t.Fatal(rels)
				}
			}
		})
	}
}

func TestProjectionSealsBlankEntityAndMention(t *testing.T) {
	hash := keys.EntityNameHash("   ")
	key := keys.EntityKey(ws, hash)
	link := keys.EntityEngramLinkKey(ws, id, hash)
	raw := packed(t, map[string]string{"name": "   "})
	convertFixture(t, Version{2, 7}, func(b *pebble.Batch) {
		must(t, b.Set(key, raw, nil))
		must(t, b.Set(link, nil, nil))
	}, func(db *pebble.DB) {
		checkSealed(t, db, key, raw, true)
		checkSealed(t, db, link, nil, true)
	})
}
