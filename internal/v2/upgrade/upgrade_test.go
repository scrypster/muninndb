package upgrade

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/vmihailenco/msgpack/v5"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func encoded(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	must(t, err)
	return b
}
func packed(t *testing.T, v any) []byte {
	t.Helper()
	b, err := msgpack.Marshal(v)
	must(t, err)
	return b
}
func number(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

type target struct {
	corrupt, brokenIndex bool
	seen                 []Record
}

func (*target) Begin(pebble.Reader, *pebble.DB) error { return nil }
func (*target) BuildIndexes(*pebble.DB) error         { return nil }
func (*target) ScanSource(read func(func(Record) error) error, emit func(Tuple) error) error {
	return read(func(r Record) error {
		if r.Disposition == Rebuild {
			return nil
		}
		return emit(r.Tuple)
	})
}
func (t *target) Put(b *pebble.Batch, r Record) error {
	if t.seen != nil {
		t.seen = append(t.seen, r)
	}
	if r.Disposition == Rebuild {
		return nil
	}
	if t.corrupt && r.Family == "CoOccurrence" {
		r.Fields[2] = []byte{0, 0, 0, 1}
	}
	data, err := json.Marshal(r.Tuple)
	if err != nil {
		return err
	}
	h := sha256.Sum256(r.SourceKey)
	key := append([]byte{0x50}, h[:]...)
	key = append(key, r.Vault...)
	if r.Family == "ReplicationHalt" {
		key = []byte{0x49, 4}
	}
	if r.Disposition == UnresolvedLegacyRow {
		key = append([]byte{0x48, 11}, h[:]...)
	}
	return b.Set(key, data, nil)
}

func (t *target) Finish(b *pebble.Batch, p *Provenance) error {
	root := Root{Format: 2, MinReader: 2, HistoryID: [16]byte{42}}
	if p != nil {
		root.ActiveSeq = p.Cutover
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if err = b.Set([]byte{0x47, 2}, data, nil); err != nil {
			return err
		}
	}
	data, err := json.Marshal(root)
	if err != nil {
		return err
	}
	if err = b.Set([]byte{0x46}, data, nil); err != nil {
		return err
	}
	return b.Set([]byte{0x49, 3}, number(root.ActiveSeq), nil)
}
func (*target) EncodeMigration(m Migration, _ time.Time) ([]byte, error) { return json.Marshal(m) }
func (*target) DecodeMigration(raw []byte) (m Migration, err error) {
	err = json.Unmarshal(raw, &m)
	return
}
func (*target) DecodeRoot(raw []byte) (r Root, err error) { err = json.Unmarshal(raw, &r); return }
func (*target) DecodeProvenance(raw []byte) (p Provenance, err error) {
	err = json.Unmarshal(raw, &p)
	return
}
func (t *target) CheckIndexes(string, pebble.Reader) error {
	if t.brokenIndex {
		return errors.New("bad index")
	}
	return nil
}
func (*target) ScanCanonical(db pebble.Reader, emit func(Tuple) error) error {
	return scan(db, []byte{0x48}, []byte{0x51}, func(k, v []byte) error {
		if bytes.Equal(k, []byte{0x49, 3}) {
			return nil
		}
		var row Tuple
		if err := json.Unmarshal(v, &row); err != nil {
			return err
		}
		return emit(row)
	})
}

var ws = keys.VaultPrefix("alpha")
var id = [16]byte{11, 22}
var stamp = time.Unix(1700000000, 0).UTC()

func seed(t *testing.T, dir string, ver Version, extra func(*pebble.Batch)) {
	t.Helper()
	db, err := pebble.Open(filepath.Join(dir, legacy), &pebble.Options{})
	must(t, err)
	b := db.NewBatch()
	set := func(k, v []byte) { must(t, b.Set(k, v, nil)) }
	set([]byte("\xffmig_ver"), number(ver.Migration))
	schema := []byte("\x2f\x02schema_version")
	if ver.Migration < 5 {
		schema = []byte("\x19\x03schema_v")
	}
	set(schema, number(ver.Schema))
	set([]byte("\x2f\x02seq_counter"), number(77))
	set([]byte("\x2f\x02repl_halt"), []byte("halted"))
	set(keys.VaultMetaKey(ws), []byte("alpha"))
	e := &erf.Engram{ID: id, Concept: "topic", Content: "payload", CreatedAt: stamp, UpdatedAt: stamp, LastAccess: stamp, Embedding: []float32{0.125, 1}}
	raw, err := erf.Encode(e)
	must(t, err)
	set(keys.EngramKey(ws, id), raw)
	e.ID[1]++
	raw, err = erf.EncodeV2(e)
	must(t, err)
	set(keys.EngramKey(ws, e.ID), raw)
	set(keys.EmbeddingKey(ws, e.ID), erf.EncodeQuantizedEmbedding(e.Embedding))
	set(keys.HNSWNodeKey(ws, e.ID, 0xff), []byte{0x3e, 0, 0, 0, 0x3f, 0x80, 0, 0})
	set(keys.DigestFlagsKey(id), []byte{7})
	a, beta := keys.EntityNameHash("a"), keys.EntityNameHash("b")
	set(keys.EntityReverseIndexKey(a, ws, id), nil)
	set(keys.CoOccurrenceKey(ws, a, beta), packed(t, map[string]any{"a": "a", "b": "b", "n": uint32(math.MaxUint32)}))
	rel := keys.RelationshipKey(ws, id, a, keys.PredicateHash("uses"), beta)
	if ver.Migration < 7 {
		rel = append(append(rel[:33:33], 2), beta[:]...)
	}
	set(rel, packed(t, map[string]string{"from_entity": "a", "to_entity": "b", "rel_type": "uses"}))
	entity := keys.EntityKey(ws, a)
	if ver.Migration < 6 {
		entity = append([]byte{prefix.Entity}, a[:]...)
	}
	set(entity, packed(t, map[string]string{"name": "a"}))
	set(keys.IdempotencyKey("op"), encoded(t, map[string]any{"engram_id": types.ULID(id).String(), "created_at": stamp.UnixNano()}))
	if ver.Migration < 5 {
		set(append([]byte{prefix.Idempotency}, number(9)...), packed(t, struct {
			Seq uint64
			Op  uint8
			Key []byte
		}{9, 1, []byte("entry")}))
	}
	for _, p := range []byte{prefix.APIKey, prefix.Capability} {
		h := bytes.Repeat([]byte{p}, 16)
		user := auth.APIKey{ID: base64.RawURLEncoding.EncodeToString(h[:8]), StorageHash: h, Vault: "alpha", Mode: auth.ModeObserve, ExpiresAt: &stamp}
		if p == prefix.APIKey && ver.Migration < 3 {
			p = prefix.Coherence
		}
		set(append([]byte{p}, h...), encoded(t, user))
		set(append(append([]byte{p + 1}, []byte("alpha\x00")...), h[:8]...), h)
	}
	if ver.Migration < 3 {
		set([]byte("\x11abcdefghijklmnop"), encoded(t, auth.AdminUser{Username: "abcdefghijklmnop", PassHash: []byte("hash")}))
		set([]byte("\x14alpha"), encoded(t, auth.VaultConfig{Name: "alpha"}))
	}
	set([]byte{0x39, 9}, []byte("unknown"))
	if extra != nil {
		extra(b)
	}
	must(t, b.Commit(pebble.Sync))
	must(t, b.Close())
	must(t, db.Close())
	must(t, os.WriteFile(filepath.Join(dir, legacy, "LOCK"), []byte("keep intact"), 0600))
	must(t, os.Mkdir(filepath.Join(dir, "wal"), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "wal", "log"), []byte("legacy WAL"), 0600))
}

func allBytes(t *testing.T, path string) [32]byte {
	t.Helper()
	sum := sha256.New()
	must(t, filepath.WalkDir(path, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		frame(sum, []byte(p))
		frame(sum, data)
		return err
	}))
	return [32]byte(sum.Sum(nil))
}

func TestSiblingConversion(t *testing.T) {
	for i := 1; i <= 7; i++ {
		ver := Version{1, uint64(i)}
		if i == 7 {
			ver.Schema = 2
		}
		t.Run(fmt.Sprint(ver), func(t *testing.T) {
			dir := t.TempDir()
			seed(t, dir, ver, nil)
			path := filepath.Join(dir, legacy)
			before := allBytes(t, path)
			adapter := &target{seen: []Record{}}
			var progress Progress
			opt := Options{Target: adapter, Progress: func(p Progress) { progress = p }}
			session, err := EnsureV2(dir, opt)
			must(t, err)
			if !session.Coexists || progress.Pct != 100 || int(progress.Rows) != len(adapter.seen) {
				t.Fatal(progress)
			}
			if _, err = freeze(path); err == nil {
				t.Fatal("lost legacy lock")
			}
			if _, err = EnsureV2(dir, opt); err == nil {
				t.Fatal("lost data directory lock")
			}
			if _, err = get(session.DB, []byte{0x49, 4}); err != nil {
				t.Fatal(err)
			}
			state, err := readState(session.DB, adapter)
			must(t, err)
			if state.Import.Version != ver || state.ActiveSeq != 77 {
				t.Fatal(state)
			}
			must(t, session.Close())
			if before != allBytes(t, path) {
				t.Fatal("legacy bytes changed")
			}
			info, err := os.Stat(filepath.Join(dir, receipt))
			must(t, err)
			if info.Mode().Perm() != 0600 {
				t.Fatal(info.Mode())
			}
			families := map[string]Record{}
			var inline Record
			for _, r := range adapter.seen {
				if bytes.Equal(r.SourceKey, keys.EngramKey(ws, id)) {
					inline = r
				}
				families[r.Family] = r
			}
			for _, name := range []string{"CoOccurrence", "DigestFlags", "EntityReverseIndex", "AffineVector", "FloatVector", "LegacyReceipt", "Entity", "Relationship", "mk_", "cap_"} {
				r, ok := families[name]
				if !ok || !bytes.Equal(r.Vault, ws[:]) {
					t.Fatalf("%s vault %x", name, r.Vault)
				}
			}
			if binary.BigEndian.Uint32(families["CoOccurrence"].Fields[2]) != math.MaxUint32 || string(families["Relationship"].Fields[2]) != "uses" {
				t.Fatal("lost field")
			}
			if families["UnresolvedLegacyRow"].Disposition != UnresolvedLegacyRow || string(families["UnresolvedLegacyRow"].SourceValue) != "unknown" {
				t.Fatal("lost archive")
			}
			if ver.Migration < 5 && families["ReplicationLog"].Family == "" {
				t.Fatal("missing legacy log")
			}
			if ver.Migration < 3 && (families["AdminUser"].Family == "" || families["VaultConfig"].Family == "") {
				t.Fatal("auth collision")
			}
			if inline.Family != "Engram" {
				t.Fatal("missing engram")
			}
			var e erf.Engram
			must(t, msgpack.Unmarshal(inline.Fields[1], &e))
			if e.Content != "payload" || len(e.Embedding) != 2 || len(inline.Fields) != 4 {
				t.Fatal("inline ERF")
			}
		})
	}
}

func TestLiveLegacyOwner(t *testing.T) {
	if len(os.Args) >= 3 && os.Args[len(os.Args)-2] == "--upgrade-lock-helper" {
		path := os.Args[len(os.Args)-1]
		db, err := pebble.Open(path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true})
		must(t, err)
		fmt.Println("locked")
		var input [1]byte
		_, _ = os.Stdin.Read(input[:])
		must(t, db.Close())
		return
	}
	for _, version := range []Version{{1, 6}, {2, 7}} {
		dir := t.TempDir()
		seed(t, dir, version, nil)
		path := filepath.Join(dir, legacy)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		t.Cleanup(cancel)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLiveLegacyOwner$", "--", "--upgrade-lock-helper", path)
		input, err := cmd.StdinPipe()
		must(t, err)
		output, err := cmd.StdoutPipe()
		must(t, err)
		must(t, cmd.Start())
		var ready string
		_, err = fmt.Fscanln(output, &ready)
		must(t, err)
		if ready != "locked" {
			t.Fatal(ready)
		}
		before := allBytes(t, path)
		_, err = EnsureV2(dir, Options{Target: &target{}})
		must(t, input.Close())
		must(t, cmd.Wait())
		if err == nil || allBytes(t, path) != before {
			t.Fatal("live v1 not protected")
		}
	}
}

func TestInvalidInputs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		key, value []byte
	}{
		{"schema", []byte("\x2f\x02schema_version"), number(3)},
		{"migration", []byte("\xffmig_ver"), number(8)},
		{"snapshot", []byte("\x2f\x02snap_complete"), nil},
		{"truncated cursor", []byte("\x2f\x02last_applied"), make([]byte, 11)},
		{"extended counter", []byte("\x2f\x02seq_counter"), make([]byte, 12)},
		{"credential", []byte{prefix.APIKey}, nil},
		{"owner", keys.EngramKey([8]byte{4}, id), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.name == "owner" {
				var err error
				tc.value, err = erf.Encode(&erf.Engram{ID: id})
				must(t, err)
			}
			seed(t, dir, Version{2, 7}, func(b *pebble.Batch) { must(t, b.Set(tc.key, tc.value, nil)) })
			if _, err := EnsureV2(dir, Options{Target: &target{}}); err == nil {
				t.Fatal("accepted invalid source")
			}
			if _, err := os.Stat(filepath.Join(dir, live)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published invalid source")
			}
		})
	}
}

func TestIndependentVerification(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, nil)
	for _, adapter := range []*target{{corrupt: true}, {brokenIndex: true}} {
		_, err := EnsureV2(dir, Options{Target: adapter})
		if err == nil || !strings.Contains(err.Error(), "verification") && !strings.Contains(err.Error(), "index") {
			t.Fatal(err)
		}
		if _, err = os.Stat(filepath.Join(dir, live)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("published corrupt stage")
		}
	}
}

func TestReplicaCursor(t *testing.T) {
	const seq = uint64(1<<60 + 42)
	cursor := binary.BigEndian.AppendUint32(number(seq), 0x12345678)
	for _, tc := range []struct {
		ver Version
		key string
	}{{Version{1, 4}, "\x19\x02last_app"}, {Version{2, 7}, "\x2f\x02last_applied"}} {
		t.Run(fmt.Sprint(tc.ver), func(t *testing.T) {
			dir := t.TempDir()
			seed(t, dir, tc.ver, func(b *pebble.Batch) { must(t, b.Set([]byte(tc.key), cursor, nil)) })
			adapter := &target{seen: []Record{}}
			doc := Doctor{dir, adapter}
			before, err := doc.Inspect()
			must(t, err)
			if before.V1Head != seq {
				t.Fatalf("inspected v1 sequence %d, want %d", before.V1Head, seq)
			}
			s, err := EnsureV2(dir, Options{Target: adapter})
			must(t, err)
			state, err := readState(s.DB, adapter)
			must(t, s.Close())
			must(t, err)
			info, err := doc.Inspect()
			must(t, err)
			if state.Import.Cutover != seq || info.V2.ActiveSeq != seq {
				t.Fatalf("cutover %d, active %d", state.Import.Cutover, info.V2.ActiveSeq)
			}
			for _, r := range adapter.seen {
				if string(r.SourceKey) == tc.key && r.Family == "ReplicationMetadata" && bytes.Equal(r.Fields[1], cursor) {
					return
				}
			}
			t.Fatal("missing checksummed cursor")
		})
	}
}

func TestContradictionMarkers(t *testing.T) {
	dir := t.TempDir()
	partner := [16]byte{9}
	timestamp := number(uint64(stamp.UnixNano()))
	seed(t, dir, Version{2, 7}, func(b *pebble.Batch) {
		must(t, b.Set(keys.ContradictionKey(ws, 0, 0, id), partner[:], nil))
		must(t, b.Set(keys.ContradictionKey(ws, 0, 0, partner), append(id[:], timestamp...), nil))
	})
	adapter := &target{seen: []Record{}}
	s, err := EnsureV2(dir, Options{Target: adapter})
	must(t, err)
	must(t, s.Close())
	found := 0
	for _, r := range adapter.seen {
		if r.Family != "Contradiction" {
			continue
		}
		found++
		if r.Disposition != Convert || !bytes.Equal(r.Vault, ws[:]) || len(r.Fields) != 5 {
			t.Fatal(r)
		}
		if bytes.Equal(r.Fields[0], id[:]) {
			if !bytes.Equal(r.Fields[1], partner[:]) || r.Fields[2] != nil {
				t.Fatal(r)
			}
		} else if !bytes.Equal(r.Fields[0], partner[:]) || !bytes.Equal(r.Fields[1], id[:]) || !bytes.Equal(r.Fields[2], timestamp) {
			t.Fatal(r)
		}
	}
	if found != 2 {
		t.Fatalf("converted %d markers, want 2", found)
	}
}

func TestLegacyEntityVaults(t *testing.T) {
	for _, format := range []string{"msgpack", "json"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			other := keys.VaultPrefix("beta")
			a := keys.EntityNameHash("a")
			entityKey := func(name string) []byte {
				hash := keys.EntityNameHash(name)
				return append([]byte{prefix.Entity}, hash[:]...)
			}
			redirects := map[string]string{"a": "", "alias": "a", "old": "alias", "cycle": "cycle", "indirect": "b"}
			seed(t, dir, Version{1, 5}, func(b *pebble.Batch) {
				must(t, b.Set(keys.VaultMetaKey(other), []byte("beta"), nil))
				for i := range 1000 {
					var otherID [16]byte
					binary.BigEndian.PutUint64(otherID[:], uint64(i+1))
					must(t, b.Set(keys.EntityReverseIndexKey(a, other, otherID), nil, nil))
				}
				for name, into := range redirects {
					data := map[string]any{"name": name, "mention_count": int32(1200), "type": "person"}
					if into != "" {
						data["state"] = "merged"
						data["merged_into"] = into
					}
					raw := packed(t, data)
					if format == "json" {
						raw = encoded(t, data)
					}
					must(t, b.Set(entityKey(name), raw, nil))
				}
			})
			adapter := &target{seen: []Record{}}
			s, err := EnsureV2(dir, Options{Target: adapter})
			must(t, err)
			must(t, s.Close())
			vaults := map[string][][]byte{}
			var cycle bool
			for _, r := range adapter.seen {
				if bytes.Equal(r.SourceKey, entityKey("cycle")) {
					cycle = r.Disposition == UnresolvedLegacyRow
					continue
				}
				if r.Family != "Entity" {
					continue
				}
				var entity struct {
					Name       string `msgpack:"name" json:"name"`
					Type       string `msgpack:"type" json:"type"`
					Count      int32  `msgpack:"mention_count" json:"mention_count"`
					MergedInto string `msgpack:"merged_into" json:"merged_into"`
				}
				if format == "json" {
					must(t, json.Unmarshal(r.Fields[1], &entity))
				} else {
					must(t, msgpack.Unmarshal(r.Fields[1], &entity))
				}
				want := int32(0)
				if entity.Name == "a" {
					want = 1
					if bytes.Equal(r.Vault, other[:]) {
						want = 1000
					}
				}
				if entity.Count != want || entity.Type != "person" || entity.MergedInto != redirects[entity.Name] || !bytes.Equal(r.SourceKey, entityKey(entity.Name)) {
					t.Fatalf("vault %x got %+v, want %d mentions", r.Vault, entity, want)
				}
				vaults[entity.Name] = append(vaults[entity.Name], r.Vault)
			}
			if !cycle {
				t.Fatal("merge cycle not archived")
			}
			if got := vaults["indirect"]; len(got) != 1 || !bytes.Equal(got[0], ws[:]) {
				t.Fatalf("lost redirect to relationship endpoint without primary record: %x", got)
			}
			wantVaults := [][]byte{ws[:], other[:]}
			slices.SortFunc(wantVaults, bytes.Compare)
			for _, name := range []string{"a", "alias", "old"} {
				got := vaults[name]
				if !slices.EqualFunc(got, wantVaults, bytes.Equal) {
					t.Fatalf("%s vaults %x", name, got)
				}
			}
		})
	}
}
