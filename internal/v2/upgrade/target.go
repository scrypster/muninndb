package upgrade

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
	v1 "github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/vmihailenco/msgpack/v5"
)

type productionTarget struct {
	dataset, history [16]byte
	root             codec.NodeRoot
	source           pebble.Reader
	work             *pebble.DB
	vaults           map[[8]byte]*importVault
	vectorSeq        uint64
}

type importVault struct {
	scope    prefix.Scope
	name     string
	ordinal  uint64
	spaces   map[[32]byte]codec.SpaceSpec
	manifest *importManifest
	graph    legacyGraph
}

func NewTarget() Target { return &productionTarget{} }
func NewClusterTarget(dataset, history [16]byte) Target {
	return &productionTarget{dataset: dataset, history: history}
}

func (*productionTarget) EncodeMigration(m Migration, at time.Time) ([]byte, error) {
	return codec.EncodeMigrationLedgerRow(codec.MigrationLedgerRow{ID: m.ID, Name: m.Name, AppliedAtNs: at.UnixNano()})
}
func (*productionTarget) DecodeMigration(raw []byte) (Migration, error) {
	m, err := codec.DecodeMigrationLedgerRow(raw)
	return Migration{m.ID, m.Name}, err
}
func (*productionTarget) DecodeRoot(raw []byte) (Root, error) {
	r, err := codec.DecodeNodeRoot(raw)
	if err == nil && (r.ActiveDataset == [16]byte{} || r.HistoryID == [16]byte{}) {
		err = errors.New("missing dataset or history identity")
	}
	return Root{r.Format, r.MinReader, r.ActiveSeq, r.HistoryID}, err
}
func (*productionTarget) DecodeProvenance(raw []byte) (Provenance, error) {
	c, err := codec.DecodeImportProvenance(raw)
	p := Provenance{Version: Version{uint64(c.SrcSchema), uint64(c.SrcMigVer)}, Digest: c.SrcDigest, WALDigest: c.WALDigest, Cutover: c.CutoverPos}
	for _, f := range c.LegacyFiles {
		p.Files = append(p.Files, FileMeta{Name: f.Name, Device: f.Device, Inode: f.Inode, Size: f.Size, Change: f.CTimeNs})
	}
	return p, err
}

func (t *productionTarget) Begin(source pebble.Reader, work *pebble.DB) error {
	root := codec.NodeRoot{Format: 2, MinReader: 2}
	if t.dataset != ([16]byte{}) && t.history != ([16]byte{}) {
		root.ActiveDataset = t.dataset
		root.HistoryID = t.history
	} else {
		rand.Read(root.ActiveDataset[:])
		rand.Read(root.HistoryID[:])
	}
	root.PhysicalDataset = root.ActiveDataset
	return t.prepare(root, source, work)
}

func (t *productionTarget) prepare(root codec.NodeRoot, source pebble.Reader, work *pebble.DB) error {
	*t = productionTarget{dataset: t.dataset, history: t.history, root: root, source: source, work: work, vaults: make(map[[8]byte]*importVault)}
	if source == nil {
		return nil
	}
	if err := work.DeleteRange(projectionClaims, keys.PrefixUpperBound(projectionClaims), pebble.NoSync); err != nil {
		return err
	}
	for _, kind := range []byte{v1.VaultMeta, v1.ContentHash, v1.UpsertKey, v1.AssocFwd, v1.ArchiveAssoc, v1.Engram} {
		err := scan(source, []byte{kind}, []byte{kind + 1}, func(k, v []byte) error {
			if len(k) < 9 || kind == v1.VaultMeta && len(k) != 9 {
				return nil
			}
			vault := t.vault(k[1:9])
			switch kind {
			case v1.VaultMeta:
				vault.name = string(v)
				return vault.loadManifest(source, [8]byte(k[1:9]))
			case v1.ContentHash, v1.UpsertKey:
				if len(k) == 41 && len(v) == 16 {
					key := ownerKey(k[1:9], v)
					if prev, err := get(work, key); err == nil && !bytes.Equal(prev, k) {
						return errors.New("multiple legacy owners for memory")
					} else if err != nil && !errors.Is(err, pebble.ErrNotFound) {
						return err
					}
					return work.Set(key, k, pebble.NoSync)
				}
			case v1.AssocFwd, v1.ArchiveAssoc:
				r := Record{SourceKey: k, SourceValue: v}
				if err := association(&r); err != nil {
					return err
				}
				if r.Disposition == UnresolvedLegacyRow {
					return nil
				}
				src, dst := memoryID(r.Fields[0]), memoryID(r.Fields[1])
				rel := uint16(0)
				if len(v) >= 2 {
					rel = binary.BigEndian.Uint16(v)
				}
				if rel == uint16(codec.RelSupersedes) {
					for _, id := range []memoryID{src, dst} {
						ok, err := t.hasMemory([8]byte(k[1:9]), id)
						if err != nil || !ok {
							return err
						}
					}
					vault.graph.add(dst, src)
				}
				return work.Set(legacyEdgeKey([8]byte(k[1:9]), src, dst), k, pebble.NoSync)
			case v1.Engram:
				if len(k) != 25 || len(v) < erf.OffsetAssocCount+2 || binary.BigEndian.Uint16(v[erf.OffsetAssocCount:]) == 0 {
					return nil
				}
				e, err := erf.DecodeAt(memoryID(k[9:]), v)
				if err != nil {
					return err
				}
				for _, a := range e.Associations {
					if a.RelType != uint16(codec.RelSupersedes) {
						continue
					}
					use, err := t.inlineEdge([8]byte(k[1:9]), e.ID, a)
					if err != nil {
						return err
					}
					if use {
						vault.graph.add(a.TargetID, e.ID)
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, v := range t.vaults {
		v.graph.resolve()
	}
	return nil
}

func ownerKey(ws, id []byte) []byte {
	return append(append([]byte{prefix.StagingScratch, v1.ContentHash}, ws...), id...)
}

func (t *productionTarget) vault(ws []byte) *importVault {
	w := [8]byte(ws)
	if v := t.vaults[w]; v != nil {
		return v
	}
	hash := sha256.Sum256(append(t.root.ActiveDataset[:], ws...))
	v := &importVault{scope: prefix.Scope{DatasetID: t.root.ActiveDataset, VaultID: prefix.ID16(hash[:16]), IncarnationID: prefix.ID16(hash[16:])}, spaces: make(map[[32]byte]codec.SpaceSpec), graph: make(legacyGraph)}
	t.vaults[w] = v
	return v
}

type rowSink func(key, value []byte) error

func (out rowSink) at(key []byte) func([]byte, error) error {
	return func(raw []byte, err error) error {
		if err != nil {
			return err
		}
		return out(key, raw)
	}
}
func (out rowSink) fields(key, data []byte) error {
	return out.at(key)(codec.EncodeImportedFields(key, data))
}
func (t *productionTarget) global(kind byte) []byte {
	return append([]byte{prefix.DatasetGlobal, kind}, t.root.ActiveDataset[:]...)
}
func scoped(s prefix.Scope, top, kind byte) []byte {
	x := prefix.EncodeScope(s)
	return append(append([]byte{top}, x[:]...), kind)
}

func (t *productionTarget) Put(b *pebble.Batch, r Record) error {
	err := t.project(r, func(k, v []byte) error { return b.Set(k, v, nil) })
	if err != nil {
		return fmt.Errorf("import %s: %w", r.Family, err)
	}
	return nil
}

func (t *productionTarget) finishRows(out rowSink) error {
	for _, v := range t.vaults {
		if v.name == "" {
			return errors.New("missing legacy vault registration")
		}
		reg := codec.VaultRegistration{Name: v.name, VaultID: v.scope.VaultID, IncarnationID: v.scope.IncarnationID, Rev: 1}
		for _, key := range [][]byte{prefix.GlobalVaultByNameKey(v.scope.DatasetID, v.name), prefix.GlobalVaultNameByIDKey(v.scope.DatasetID, v.scope.VaultID)} {
			if err := out.at(key)(codec.EncodeVaultRegistration(reg)); err != nil {
				return err
			}
		}
		for id, spec := range v.spaces {
			snapshot := calibration.Snapshot{Target: calibration.Target{Vault: v.name, Profile: calibration.Profile{SpaceID: id, Dim: int(spec.Dim)}}, Basis: calibration.NoModelBaseline}
			if v.manifest != nil {
				if saved, ok := v.manifest.snapshots[id]; ok {
					snapshot = saved
				}
			}
			raw, err := msgpack.Marshal(snapshot)
			if err != nil {
				return err
			}
			if err := out.fields(prefix.CalibrationSnapshotKey(v.scope, id), raw); err != nil {
				return err
			}
			if err := out.at(prefix.SpaceSpecKey(v.scope, id))(codec.EncodeSpaceSpec(spec)); err != nil {
				return err
			}
		}
		if v.manifest != nil {
			if err := v.manifest.write(v.scope, out); err != nil {
				return err
			}
		} else if len(v.spaces) > 0 {
			if err := out.at(prefix.ActiveSpacePtrKey(v.scope))(codec.EncodeActiveSpacePtr(codec.ActiveSpacePtr{Epoch: 1})); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *productionTarget) Finish(b *pebble.Batch, p *Provenance) error {
	out := rowSink(func(k, v []byte) error { return b.Set(k, v, nil) })
	root := t.root
	meta := codec.ReplicationMeta{}
	if p != nil {
		c := codec.ImportProvenance{SrcSchema: uint32(p.Schema), SrcMigVer: uint32(p.Migration), SrcDigest: p.Digest, WALDigest: p.WALDigest, CutoverPos: p.Cutover}
		for _, f := range p.Files {
			c.LegacyFiles = append(c.LegacyFiles, codec.LegacyFileMeta{Name: f.Name, Device: f.Device, Size: f.Size, CTimeNs: f.Change, Inode: f.Inode})
		}
		if err := out.at(prefix.ImportProvenanceKey())(codec.EncodeImportProvenance(c)); err != nil {
			return err
		}
		root.ActiveSeq = p.Cutover
		root.RootRev = p.Cutover
	}
	if err := out.at(prefix.NodeRootKey())(codec.EncodeNodeRoot(root)); err != nil {
		return err
	}
	return out.at(prefix.ReplicationMetaKey())(codec.EncodeReplicationMeta(meta))
}

func canonicalRow(emit func(Tuple) error) rowSink {
	return func(k, v []byte) error {
		if len(k) == 0 {
			return prefix.ErrInvalidKey
		}
		var group string
		var vault []byte
		switch k[0] {
		case prefix.ProviderHealth:
			if _, err := codec.DecodeImportedFields(k, v); err != nil {
				return err
			}
			group = "ProviderHealth"
		case prefix.Replication:
			if !bytes.Equal(k, prefix.ReplicationHaltKey()) {
				return prefix.ErrInvalidKey
			}
			if _, err := codec.DecodeReplHalt(v); err != nil {
				return err
			}
			group = "ReplicationHalt"
		default:
			if err := codec.ValidateReplicatedKeyAndEnvelope(k, v); err != nil {
				return fmt.Errorf("invalid imported family %x: %w", k[0], err)
			}
			kind := k[1]
			if k[0] != prefix.DatasetGlobal {
				kind = k[49]
				vault = k[17:25]
			}
			entry, ok := prefix.LookupSubKind(k[0], kind)
			if !ok {
				return prefix.ErrInvalidKey
			}
			group = entry.Name
		}
		_, _, payload, err := codec.InspectEnvelope(v)
		if err != nil {
			return err
		}
		if group == "BodyV2" {
			body, err := codec.DecodeBodyV2(v)
			if err != nil {
				return err
			}
			payload = body.Content
		}
		return emit(Tuple{Family: group, Vault: vault, Fields: [][]byte{k, payload}})
	}
}

func (t *productionTarget) ScanSource(read func(func(Record) error) error, emit func(Tuple) error) error {
	var copyTarget productionTarget
	if err := copyTarget.prepare(t.root, t.source, t.work); err != nil {
		return err
	}
	out := canonicalRow(emit)
	if err := read(func(r Record) error { return copyTarget.project(r, out) }); err != nil {
		return err
	}
	return copyTarget.finishRows(out)
}

func (*productionTarget) ScanCanonical(db pebble.Reader, emit func(Tuple) error) error {
	out := canonicalRow(emit)
	return scan(db, nil, nil, func(k, v []byte) error {
		if len(k) == 0 {
			return prefix.ErrInvalidKey
		}
		switch k[0] {
		case prefix.NodeRoot, prefix.MigrationLedger, prefix.VaultDerivedIndex:
			return nil
		case prefix.Replication:
			if bytes.Equal(k, prefix.ReplicationMetaKey()) {
				_, err := codec.DecodeReplicationMeta(v)
				return err
			}
		}
		return out(k, v)
	})
}

func legacyEdgeKey(ws [8]byte, src, dst memoryID) []byte {
	return append(append(append([]byte{prefix.StagingScratch, v1.AssocFwd}, ws[:]...), src[:]...), dst[:]...)
}
func (t *productionTarget) inlineEdge(ws [8]byte, src memoryID, a erf.Association) (bool, error) {
	_, err := get(t.work, legacyEdgeKey(ws, src, a.TargetID))
	if !errors.Is(err, pebble.ErrNotFound) {
		return false, err
	}
	return t.hasMemory(ws, a.TargetID)
}

func (t *productionTarget) hasMemory(ws [8]byte, id memoryID) (bool, error) {
	return t.hasSourceKey(keys.EngramKey(ws, id))
}

func (t *productionTarget) hasSourceKey(key []byte) (bool, error) {
	_, closer, err := t.source.Get(key)
	if err == nil {
		return true, closer.Close()
	}
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	return false, err
}
