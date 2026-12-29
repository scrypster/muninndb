package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/vmihailenco/msgpack/v5"
)

const SpaceBatchLimit = 4 << 20
const publishSpace = "muninn.space.publish.1"

func QueueSpacePublication(batch *pebble.Batch, ws [8]byte, target spaces.Space, count int) error {
	data := append([]byte(publishSpace), ws[:]...)
	data = append(data, target.ID[:]...)
	data = binary.BigEndian.AppendUint32(data, uint32(target.Dim))
	data = binary.BigEndian.AppendUint64(data, uint64(count))
	if err := batch.LogData(data, nil); err != nil {
		return err
	}
	for _, prefix := range [][]byte{keys.HNSWNodeKey(ws, [16]byte{}, 0)[:9], keys.EmbeddingKey(ws, [16]byte{})[:9], keys.CallerEmbeddingKey(ws, ULID{})[:10], keys.SpaceVectorPrefix(ws, target.ID)} {
		if err := batch.DeleteRange(prefix, keys.PrefixUpperBound(prefix), nil); err != nil {
			return err
		}
	}
	return nil
}

func ExpandSpacePublication(db *pebble.DB, batch *pebble.Batch) error {
	reader := batch.Reader()
	kind, data, _, ok, err := reader.Next()
	if err != nil || !ok || kind != pebble.InternalKeyKindLogData || !bytes.HasPrefix(data, []byte(publishSpace)) {
		return err
	}
	data = data[len(publishSpace):]
	if len(data) != 52 {
		return errors.New("malformed space publication")
	}
	ws := [8]byte(data)
	prefix := keys.SpaceVectorPrefix(ws, [32]byte(data[8:40]))
	dim := int(binary.BigEndian.Uint32(data[40:44]))
	expected := binary.BigEndian.Uint64(data[44:])
	it, err := PrefixIterator(db, prefix)
	if err != nil {
		return err
	}
	defer it.Close()
	var count uint64
	for it.First(); it.Valid(); it.Next() {
		id, err := ParseULID(string(it.Key()[len(prefix):]))
		if err != nil {
			return err
		}
		raw, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		var v spaces.Vector
		if err := msgpack.Unmarshal(raw, &v); err != nil {
			return err
		}
		if err := spaces.ValidateVector(dim, v.Values); err != nil {
			return err
		}
		if v.Origin == spaces.Caller {
			if err := batch.Set(keys.CallerEmbeddingKey(ws, id), []byte{1}, nil); err != nil {
				return err
			}
		}
		if err := batch.Set(keys.HNSWNodeKey(ws, id, 0xff), encodeHNSWVector(v.Values), nil); err != nil {
			return err
		}
		if err := batch.Set(keys.EmbeddingKey(ws, id), erf.EncodeQuantizedEmbedding(v.Values), nil); err != nil {
			return err
		}
		count++
	}
	if err := it.Error(); err != nil {
		return err
	}
	if count != expected {
		return errors.New("incomplete staged embedding space")
	}
	return nil
}

func (ps *PebbleStore) CommitSpaceBatch(ws [8]byte, name string, batch *pebble.Batch) error {
	current, registered, err := ps.ResolveVault(name)
	if err != nil {
		return err
	}
	if !registered || ws != current {
		return ErrVaultNameCollision
	}
	if batch.Len() > SpaceBatchLimit {
		return errors.New("embedding space batch exceeds replication budget")
	}
	commit := func() error {
		if err := ExpandSpacePublication(ps.db, batch); err != nil {
			return err
		}
		return ps.commitBatch(batch, pebble.Sync)
	}
	if ps.repLogCommit != nil {
		return ps.repLogCommit(batch, commit)
	}
	var repr []byte
	if ps.repLogAppend != nil {
		repr = bytes.Clone(batch.Repr())
	}
	if err := commit(); err != nil {
		return err
	}
	if ps.repLogAppend != nil {
		return ps.repLogAppend(3, nil, repr)
	}
	return nil
}

type SpaceManifest struct {
	State            spaces.State
	Specs            map[spaces.SpaceID]spaces.SpaceSpec
	Frozen           map[spaces.SpaceID]time.Time
	Configured       map[spaces.SpaceID]spaces.SpaceID
	RolledBackFrom   spaces.SpaceID
	Total, Completed int
	SampleRev        uint64
	Legacy           bool
	RepairMissing    bool
}

type InitialSpace struct {
	Native   *SpaceManifest
	Model    string
	Manifest []byte
}

func (s *InitialSpace) Queue(batch *pebble.Batch, ws [8]byte) {
	batch.Set(keys.SpaceManifestKey(ws), s.Manifest, nil)
	batch.Set(keys.EmbedModelKey(ws), []byte(s.Model), nil)
}

func ActiveManifest(active spaces.Space, spec spaces.SpaceSpec, configured spaces.SpaceID) SpaceManifest {
	return SpaceManifest{
		State:      spaces.State{Active: active, Desired: active, Epoch: 1},
		Specs:      map[spaces.SpaceID]spaces.SpaceSpec{active.ID: spec},
		Configured: map[spaces.SpaceID]spaces.SpaceID{active.ID: configured},
		Frozen:     make(map[spaces.SpaceID]time.Time),
	}
}

func portableManifest(raw []byte, model string, width int) (*SpaceManifest, error) {
	return readManifest(raw, model, width, spaces.SpaceSpec.ID)
}

func readManifest(raw []byte, model string, width int, identify func(spaces.SpaceSpec) (spaces.SpaceID, error)) (*SpaceManifest, error) {
	if raw == nil {
		return nil, nil
	}
	var m SpaceManifest
	if err := msgpack.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	active := m.State.Active
	if active.ID == (spaces.SpaceID{}) {
		return nil, nil
	}
	spec := m.Specs[active.ID]
	id, err := identify(spec)
	config := m.Configured[active.ID]
	if err != nil || id != active.ID || config == (spaces.SpaceID{}) || spec.Dim != active.Dim || width != 0 && width != spec.Dim || model != "" && model != spec.Model {
		return nil, errors.New("incompatible active embedding space")
	}
	out := ActiveManifest(active, spec, config)
	return &out, nil
}

func (ps *PebbleStore) prepareSpaceCopy(plan *vaultCopy, raw []byte) error {
	source, err := portableManifest(raw, string(plan.model), plan.width)
	if err != nil || source == nil && plan.width == 0 {
		return err
	}
	dst, err := ps.pointGet(keys.SpaceManifestKey(plan.target))
	if err != nil {
		return err
	}
	if source == nil {
		if dst != nil {
			return errors.New("cannot assign unattributed source embeddings to a target space")
		}
		return nil
	}
	if dst != nil {
		target, err := portableManifest(dst, string(plan.model), plan.width)
		if err != nil {
			return err
		}
		if target == nil || target.Configured[target.State.Active.ID] != source.Configured[source.State.Active.ID] {
			return errors.New("cannot merge incompatible embedding spaces")
		}
		return nil
	}
	width, err := ps.VaultEmbedDimOnDisk(plan.target)
	if err != nil {
		return err
	}
	if width != 0 {
		return errors.New("cannot assign a source space to unattributed target embeddings")
	}
	plan.active, err = msgpack.Marshal(source)
	return err
}
