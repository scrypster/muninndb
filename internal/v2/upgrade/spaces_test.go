package upgrade

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	rt "github.com/scrypster/muninndb/internal/runtime"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	v2storage "github.com/scrypster/muninndb/internal/v2/storage"
)

func fixtureSpace(t *testing.T, model string, dim int) (spaces.Space, spaces.SpaceSpec) {
	t.Helper()
	spec := spaces.SpaceSpec{
		Provider: "local", EndpointID: "test", Model: model, Revision: "v1", Dim: dim,
		Pooling: "mean", QueryPrefix: "query ", PassagePrefix: "passage ",
		Truncation: "tail", Normalization: "l2", Quantization: "none",
	}
	id, err := spec.ID()
	must(t, err)
	return spaces.Space{ID: id, Dim: dim}, spec
}

func fixtureCalibration(t *testing.T, space spaces.Space) calibration.Snapshot {
	t.Helper()
	digest, err := hex.DecodeString("9fc604395c5978abf644c434b5967514389c6782a6a886aefc9667c69871be68")
	must(t, err)
	return calibration.Snapshot{
		Target:       calibration.Target{Vault: "alpha", Profile: calibration.Profile{SpaceID: space.ID, Dim: space.Dim}, ProviderGen: 1, SampleRev: 9},
		CorpusSHA256: [32]byte(digest), EstimatorVersion: 1, Basis: calibration.ModelCorpusPrior,
		Stats: calibration.Stats{Pairs: 24320, Domains: 20, Sigma: 0.1, B: 0.13},
	}
}

type checkedSpaceTarget struct {
	Target
	t *testing.T
}

func (c checkedSpaceTarget) Put(b *pebble.Batch, r Record) error {
	if r.Disposition == UnresolvedLegacyRow {
		c.t.Errorf("unresolved source key %x", r.SourceKey)
	}
	return c.Target.Put(b, r)
}

func upgradeSpaceFixture(t *testing.T, setup func(*pebble.Batch)) v2storage.View {
	t.Helper()
	dir := t.TempDir()
	seed(t, dir, Version{2, 7}, func(b *pebble.Batch) {
		must(t, b.Delete([]byte{0x39, 9}, nil))
		must(t, b.Delete([]byte("\x2f\x02repl_halt"), nil))
		setup(b)
	})
	session, err := EnsureV2(dir, Options{Target: checkedSpaceTarget{NewTarget(), t}, AppliedAt: stamp})
	must(t, err)
	err = NewTarget().CheckIndexes(dir, session.DB)
	must(t, session.Close())
	must(t, err)
	return pinConverted(t, dir, "alpha")
}

func TestSpaceUpgrade(t *testing.T) {
	active, spec := fixtureSpace(t, "serving", 2)
	previous, old := fixtureSpace(t, "rollback", 3)
	desired, next := fixtureSpace(t, "shadow", 4)
	caller := id
	caller[1]++
	m := storage.ActiveManifest(active, spec, active.ID)
	m.State.Previous, m.State.Desired = previous, desired
	m.State.Epoch, m.State.Cursor = 7, types.ULID(id).String()
	m.State.Enumerated = true
	m.Completed, m.Total = 1, 2
	m.Specs[previous.ID], m.Specs[desired.ID] = old, next
	m.Configured[previous.ID], m.Configured[desired.ID] = previous.ID, desired.ID
	m.Frozen[previous.ID] = stamp.Add(time.Hour)
	m.Legacy = true
	m.Frozen[spaces.SpaceID{}] = stamp.Add(2 * time.Hour)
	snapshot := fixtureCalibration(t, active)
	hash := storage.EnrichmentInputHash(&storage.Engram{Concept: "topic", Content: "payload"})
	rev := binary.BigEndian.Uint64(hash[:])
	view := upgradeSpaceFixture(t, func(b *pebble.Batch) {
		must(t, b.Set(keys.EmbeddingKey(ws, id), erf.EncodeQuantizedEmbedding([]float32{0, 1}), nil))
		must(t, b.Set(keys.SpaceManifestKey(ws), packed(t, m), nil))
		must(t, b.Set(keys.EmbedModelKey(ws), []byte(spec.Model), nil))
		must(t, b.Set(keys.CallerEmbeddingKey(ws, caller), []byte{1}, nil))
		must(t, b.Set(keys.CallerEmbeddingKey(ws, memoryID{99}), []byte{1}, nil))
		must(t, b.Set(append(append(keys.EmbedModelKey(ws), 'c'), active.ID[:]...), encoded(t, snapshot), nil))
		stage := func(space spaces.SpaceID, origin spaces.Origin, values ...float32) {
			k := append(keys.SpaceVectorPrefix(ws, space), types.ULID(caller).String()...)
			must(t, b.Set(k, packed(t, spaces.Vector{InputRev: rev, Origin: origin, Values: values}), nil))
		}
		stage(previous.ID, spaces.Caller, 1, 2, 3)
		stage(desired.ID, spaces.Generated, 4, 5, 6, 7)
		stage(active.ID, spaces.Generated, 8, 9)
		stage(spaces.SpaceID{}, spaces.LegacyUnattributed, 10, 11)
	})
	checkSpec := func(source spaces.SpaceSpec) [32]byte {
		t.Helper()
		want, err := rt.StorageSpec(source)
		must(t, err)
		got, found, err := view.Vectors().GetSpaceSpec(want.SpaceID())
		must(t, err)
		if !found || got != want {
			t.Fatalf("space %s = %+v, found %v", source.Model, got, found)
		}
		return want.SpaceID()
	}
	serving, rollback, shadow := checkSpec(spec), checkSpec(old), checkSpec(next)
	ptr, ok, err := view.ActiveSpacePtr()
	must(t, err)
	want := codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: serving, HasPrevious: true, PreviousSpaceID: rollback, HasDesired: true, DesiredSpaceID: shadow, Epoch: 7}
	if !ok || ptr != want {
		t.Fatalf("active pointer %+v", ptr)
	}
	cursor, ok, err := view.SpaceTransitionCursor(shadow)
	must(t, err)
	if !ok || cursor.After != hex.EncodeToString(id[:]) || !cursor.Enumerated || len(cursor.Frozen) != len(m.Frozen) {
		t.Fatalf("cursor %+v", cursor)
	}
	for key, until := range m.Frozen {
		if !cursor.Frozen[hex.EncodeToString(key[:])].Equal(until) {
			t.Fatalf("lost rollback deadline for %x", key)
		}
	}
	s := view.Stamp()
	scope := prefix.EncodeScope(prefix.Scope{DatasetID: s.DatasetID, VaultID: s.VaultID, IncarnationID: s.IncarnationID})
	snapshot.Target.Vault = hex.EncodeToString(scope[:])
	saved, ok, err := view.CalibrationSnapshot(serving)
	must(t, err)
	if !ok || saved != snapshot || !codec.ValidCalibrationSnapshot(saved) {
		t.Fatalf("calibration %+v", saved)
	}
	checkVector := func(space [32]byte, memory memoryID, origin codec.VectorOrigin, values ...float32) {
		t.Helper()
		vec, ok, err := view.Vectors().GetVector(space, memory)
		must(t, err)
		if !ok || vec.Origin != origin || vec.InputRev != 1 || !slices.Equal(vec.ToFloat32(), values) {
			t.Fatalf("vector %+v, found %v", vec, ok)
		}
	}
	checkVector(serving, id, codec.VectorOriginGenerated, 0, 1)
	inline := codec.SpaceSpec{Provider: "legacy", Model: "InlineVector", Dim: 2}
	_, ok, err = view.Vectors().GetVector(inline.SpaceID(), id)
	must(t, err)
	if ok {
		t.Fatal("inline embedding retained despite separate embedding row")
	}
	checkVector(serving, caller, codec.VectorOriginCaller, 0.125, 1)
	checkVector(rollback, caller, codec.VectorOriginCaller, 1, 2, 3)
	checkVector(shadow, caller, codec.VectorOriginGenerated, 4, 5, 6, 7)
	legacy := codec.SpaceSpec{Provider: "legacy", Model: "SpaceVector", Dim: 2}
	checkVector(legacy.SpaceID(), caller, codec.VectorOriginLegacyUnattributed, 10, 11)
	_, ok, err = view.Vectors().GetVector(serving, memoryID{99})
	must(t, err)
	if ok {
		t.Fatal("orphan caller marker created a vector")
	}
}

func TestInlineEmbeddingAfterCutover(t *testing.T) {
	for _, tc := range []struct {
		name         string
		values       []float32
		callerMarker bool
	}{
		{"dimension change", []float32{0, 1, 0}, true},
		{"same dimension", []float32{0, 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active, spec := fixtureSpace(t, "model-b", len(tc.values))
			m := storage.ActiveManifest(active, spec, active.ID)
			liveID := id
			liveID[1]++
			view := upgradeSpaceFixture(t, func(b *pebble.Batch) {
				raw, err := erf.Encode(&erf.Engram{
					ID: id, State: uint8(storage.StateSoftDeleted), Concept: "topic", Content: "payload",
					CreatedAt: stamp, UpdatedAt: stamp, LastAccess: stamp, Embedding: []float32{1, 0},
				})
				must(t, err)
				must(t, b.Set(keys.EngramKey(ws, id), raw, nil))
				must(t, b.Set(keys.SpaceManifestKey(ws), packed(t, m), nil))
				if tc.callerMarker {
					must(t, b.Set(keys.CallerEmbeddingKey(ws, id), []byte{1}, nil))
				}
				must(t, b.Delete(keys.HNSWNodeKey(ws, liveID, 0xff), nil))
				must(t, b.Set(keys.EmbeddingKey(ws, liveID), erf.EncodeQuantizedEmbedding(tc.values), nil))
			})
			ptr, ok, err := view.ActiveSpacePtr()
			must(t, err)
			if !ok || !ptr.HasServing {
				t.Fatal("missing serving space")
			}
			vec, ok, err := view.Vectors().GetVector(ptr.ServingSpaceID, liveID)
			must(t, err)
			if !ok || !slices.Equal(vec.ToFloat32(), tc.values) {
				t.Fatalf("serving vector %+v, found %v", vec, ok)
			}
			vec, ok, err = view.Vectors().GetVector(ptr.ServingSpaceID, id)
			must(t, err)
			if ok {
				t.Fatalf("stale inline vector in serving space: %+v", vec)
			}
			inline := codec.SpaceSpec{Provider: "legacy", Model: "InlineVector", Dim: 2}
			vec, ok, err = view.Vectors().GetVector(inline.SpaceID(), id)
			must(t, err)
			if !ok || vec.Origin != codec.VectorOriginLegacyUnattributed || !slices.Equal(vec.ToFloat32(), []float32{1, 0}) {
				t.Fatalf("legacy inline vector %+v, found %v", vec, ok)
			}
		})
	}
}

func TestOrphanLegacySpaceVector(t *testing.T) {
	view := upgradeSpaceFixture(t, func(b *pebble.Batch) {
		key := append(keys.SpaceVectorPrefix(ws, spaces.SpaceID{}), types.ULID{99}.String()...)
		vec := spaces.Vector{InputRev: 1, Origin: spaces.LegacyUnattributed, Values: []float32{1, 0}}
		must(t, b.Set(key, packed(t, vec), nil))
	})
	legacy := codec.SpaceSpec{Provider: "legacy", Model: "SpaceVector", Dim: 2}
	_, ok, err := view.Vectors().GetSpaceSpec(legacy.SpaceID())
	must(t, err)
	if ok {
		t.Error("orphan staged vector registered an empty space")
	}
	_, ok, err = view.CalibrationSnapshot(legacy.SpaceID())
	must(t, err)
	if ok {
		t.Error("orphan staged vector created a calibration snapshot")
	}
}

func TestManifestCursorDecode(t *testing.T) {
	active, spec := fixtureSpace(t, "serving", 2)
	m := storage.ActiveManifest(active, spec, active.ID)
	m.State.Cursor = "invalid"
	if _, err := decodeSpaceManifest(packed(t, m)); err == nil {
		t.Fatal("accepted malformed cursor")
	}
}

func TestRejectCorruptSpaceRows(t *testing.T) {
	active, spec := fixtureSpace(t, "serving", 2)
	m := storage.ActiveManifest(active, spec, active.ID)
	manifest := keys.SpaceManifestKey(ws)
	vector := append(keys.SpaceVectorPrefix(ws, active.ID), types.ULID(id).String()...)
	cal := append(append(keys.EmbedModelKey(ws), 'c'), active.ID[:]...)
	bad := m
	bad.State.Active.Dim++
	badCursor := m
	badCursor.State.Cursor = "invalid"
	foreign := fixtureCalibration(t, active)
	foreign.Target.Vault = "beta"
	for _, tc := range []struct {
		name, want string
		key, value []byte
	}{
		{"manifest syntax", "invalid embedding space manifest", manifest, []byte("{")},
		{"manifest dimension", "invalid embedding space reference", manifest, packed(t, bad)},
		{"cursor", "invalid embedding space ULID", manifest, packed(t, badCursor)},
		{"trailing manifest", "invalid embedding space manifest", manifest, append(packed(t, m), 0)},
		{"vector origin", "invalid vector", vector, packed(t, spaces.Vector{Origin: 99, InputRev: 1, Values: []float32{1, 1}})},
		{"vector width", "vector width", vector, packed(t, spaces.Vector{Origin: spaces.Generated, InputRev: 1, Values: []float32{1}})},
		{"nonfinite", "finite and nonzero", vector, packed(t, spaces.Vector{Origin: spaces.Generated, InputRev: 1, Values: []float32{1, float32(math.Inf(1))}})},
		{"zero", "finite and nonzero", vector, packed(t, spaces.Vector{Origin: spaces.Generated, InputRev: 1, Values: []float32{0, 0}})},
		{"foreign calibration", "calibration target mismatch", cal, encoded(t, foreign)},
		{"calibration syntax", "invalid legacy calibration snapshot", cal, []byte("{")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			seed(t, dir, Version{2, 7}, func(b *pebble.Batch) {
				must(t, b.Set(manifest, packed(t, m), nil))
				must(t, b.Set(tc.key, tc.value, nil))
			})
			session, err := EnsureV2(dir, Options{Target: NewTarget(), AppliedAt: stamp})
			if err == nil {
				must(t, session.Close())
				t.Fatal("published corrupt embedding state")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
