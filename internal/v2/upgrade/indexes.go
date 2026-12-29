package upgrade

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func (t *productionTarget) BuildIndexes(db *pebble.DB) error {
	b := db.NewBatch()
	defer b.Close()
	if err := t.finishRows(func(k, v []byte) error { return b.Set(k, v, nil) }); err != nil {
		return err
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	return indexRows(db, db)
}

func (t *productionTarget) CheckIndexes(dir string, db pebble.Reader) (err error) {
	state, err := readState(db, t)
	if err != nil {
		return err
	}
	allowHistory := state.ActiveSeq > 0 && (state.Import == nil || state.ActiveSeq > state.Import.Cutover)
	if dir == "" {
		return errors.New("index check requires a data directory")
	}
	path, err := os.MkdirTemp(dir, fmt.Sprintf(".v2-import-%d-*", os.Getpid()))
	if err != nil {
		return err
	}
	defer os.RemoveAll(path)
	expected, err := pebble.Open(path, &pebble.Options{DisableWAL: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, expected.Close()) }()
	if err = indexRows(db, expected); err != nil {
		return err
	}
	it, err := expected.NewIter(nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	it.First()
	err = scan(db, []byte{prefix.VaultDerivedIndex}, []byte{prefix.VaultPrivateState}, func(k, v []byte) error {
		if !it.Valid() || !bytes.Equal(it.Key(), k) {
			if !allowHistory {
				return errors.New("missing or unexpected v2 index entry")
			}
			return checkHistoricalEntry(db, k, v)
		}
		want, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		if !bytes.Equal(want, v) {
			return fmt.Errorf("incorrect v2 index value in family %02x", k[49])
		}
		it.Next()
		return nil
	})
	if err != nil {
		return err
	}
	if it.Valid() {
		return fmt.Errorf("missing v2 index family %02x", it.Key()[49])
	}
	if err := it.Error(); err != nil {
		return err
	}
	return scan(db, []byte{prefix.VaultPrivateState}, []byte{prefix.VaultLocalAccelerator}, codec.ValidateReplicatedKeyAndEnvelope)
}

func checkHistoricalEntry(db pebble.Reader, k, v []byte) error {
	if err := codec.ValidateReplicatedKeyAndEnvelope(k, v); err != nil {
		return err
	}
	s, err := prefix.DecodeScope(k[1:])
	if err != nil {
		return err
	}
	switch k[49] {
	case prefix.KindIdxFTSStats:
		stats, err := codec.DecodeFTSStats(v)
		if err == nil && stats == (codec.FTSStats{}) {
			return nil
		}
	case prefix.KindIdxChangedVectorDelta:
		space, id := prefix.Hash32(k[50:82]), prefix.ID16(k[82:])
		d, err := codec.DecodeChangedVectorDelta(v)
		if err != nil || d.Op != codec.VectorDeltaDelete {
			break
		}
		if _, err := get(db, prefix.HardDeleteFenceKey(s, id)); errors.Is(err, pebble.ErrNotFound) {
			raw, err := get(db, prefix.HeaderV2Key(s, id))
			if err != nil {
				return err
			}
			h, err := codec.DecodeHeaderV2(raw)
			if err != nil {
				return err
			}
			if h.InputRev <= 1 {
				return errors.New("vector deletion without an input edit or hard delete")
			}
		} else if err != nil {
			return err
		}
		if _, err := get(db, prefix.VectorKey(s, space, id)); !errors.Is(err, pebble.ErrNotFound) {
			return errors.New("deleted vector still present")
		}
		if _, err := get(db, prefix.OrderedVectorDeltaKey(s, space, d.VectorSeq, id)); err != nil {
			return err
		}
		return nil
	case prefix.KindIdxOrderedVectorDelta:
		_, space, seq, id, err := prefix.ParseOrderedVectorDeltaKey(k)
		if err != nil {
			return err
		}
		raw, err := get(db, prefix.ChangedVectorDeltaKey(s, space, id))
		if err != nil {
			return err
		}
		d, err := codec.DecodeChangedVectorDelta(raw)
		if err != nil {
			return err
		}
		op, err := codec.DecodeOrderedVectorDelta(v)
		if err == nil && (seq < d.VectorSeq || seq == d.VectorSeq && op == codec.VectorDeltaDelete && op == d.Op) {
			return nil
		}
	}
	return errors.New("missing or unexpected v2 index entry")
}

func indexRows(src pebble.Reader, dst *pebble.DB) error {
	b := dst.NewIndexedBatch()
	defer b.Close()
	sync := pebble.Sync
	if src != dst {
		sync = pebble.NoSync
	}
	flush := func() error {
		if err := b.Commit(sync); err != nil {
			return err
		}
		b.Reset()
		return nil
	}
	out := rowSink(func(k, v []byte) error { return b.Set(k, v, nil) })
	vaults := make(map[prefix.Scope]bool)
	parents := make(map[prefix.Scope]map[memoryID][]memoryID)
	deletions := make(map[prefix.Scope]uint64)
	err := scan(src, []byte{prefix.DatasetGlobal}, []byte{prefix.VaultDerivedIndex}, func(k, v []byte) error {
		if err := codec.ValidateEnvelope(v); err != nil {
			return err
		}
		if k[0] == prefix.ProviderHealth {
			return codec.ValidateKeyAndEnvelope(k, v)
		}
		if k[0] == prefix.Replication {
			switch {
			case bytes.Equal(k, prefix.ReplicationMetaKey()):
				_, err := codec.DecodeReplicationMeta(v)
				return err
			case bytes.Equal(k, prefix.ReplicationHaltKey()):
				_, err := codec.DecodeReplHalt(v)
				return err
			default:
				return nil
			}
		}
		if err := codec.ValidateReplicatedKeyAndEnvelope(k, v); err != nil {
			return err
		}
		if k[0] == prefix.DatasetGlobal {
			if k[1] != prefix.KindGlobalVaultByName {
				return nil
			}
			reg, err := codec.DecodeVaultRegistration(v)
			if err != nil {
				return err
			}
			s := prefix.Scope{DatasetID: prefix.ID16(k[2:18]), VaultID: reg.VaultID, IncarnationID: reg.IncarnationID}
			reverse, err := get(src, prefix.GlobalVaultNameByIDKey(s.DatasetID, s.VaultID))
			if err != nil || !bytes.Equal(reverse, v) {
				return errors.New("vault registration mismatch")
			}
			vaults[s] = true
			return out.at(prefix.VaultStatsKey(s))(codec.EncodeVaultStats(codec.VaultStats{FTSVersion: 1}))
		}
		s, err := prefix.DecodeScope(k[1:])
		if err != nil || !vaults[s] {
			return errors.New("unregistered v2 memory scope")
		}
		if b.Len() >= 4<<20 || b.Count() >= 2048 {
			if err := flush(); err != nil {
				return err
			}
		}
		switch k[49] {
		case prefix.KindAuthHeaderV2:
			h, err := codec.DecodeHeaderV2(v)
			if err != nil {
				return err
			}
			raw, err := get(src, prefix.BodyV2Key(s, h.ID))
			if err != nil {
				return err
			}
			body, err := codec.DecodeBodyV2(raw)
			if err != nil {
				return err
			}
			return storage.IndexImportedMemory(b, s, h, string(body.Content))
		case prefix.KindAuthHardDeleteFence:
			fence, err := codec.DecodeHardDeleteFence(v)
			if err != nil {
				return err
			}
			if fence.DeletedAtNs != 0 {
				deletions[s]++
			}
		case prefix.KindAuthAssocEdge:
			_, a, rel, z, err := prefix.ParseAssocEdgeKey(k)
			if err != nil {
				return err
			}
			e, err := codec.DecodeAssocEdge(v)
			if err != nil {
				return err
			}
			if err := out(prefix.AssocFwdSortedKey(s, a, e.Weight, rel, z), v); err != nil {
				return err
			}
			return out(prefix.AssocRevSortedKey(s, z, e.Weight, rel, a), v)
		case prefix.KindAuthSupersedeDecl:
			d, err := codec.DecodeSupersedeDecl(v)
			if err != nil {
				return err
			}
			if parents[s] == nil {
				parents[s] = make(map[memoryID][]memoryID)
			}
			parents[s][d.SuccID] = append(parents[s][d.SuccID], d.PredID)
		case prefix.KindAuthEntityMention:
			_, id, name, err := prefix.ParseEntityMentionKey(k)
			if err != nil {
				return err
			}
			h, err := readHeader(src, s, id)
			if err != nil {
				return err
			}
			return out(prefix.EntityTimelineRevKey(s, name, h.CreatedAtNs, id), codec.EncodeMarker())
		case prefix.KindAuthRelationship:
			rel, err := codec.DecodeRelationshipRecord(v)
			if err != nil {
				return err
			}
			return storage.IndexImportedRelationship(b, s, memoryID(k[50:]), rel)
		case prefix.KindAuthVector:
			_, space, id, err := prefix.ParseVectorKey(k)
			if err != nil {
				return err
			}
			vec, err := codec.DecodeVector(v)
			if err != nil {
				return err
			}
			raw, err := get(src, prefix.SpaceSpecKey(s, space))
			if err != nil {
				return err
			}
			spec, err := codec.DecodeSpaceSpec(raw)
			if err != nil || spec.Dim != vec.Dim {
				return codec.ErrInvalidVector
			}
			delta := codec.ChangedVectorDelta{VectorSeq: vec.VectorSeq, Op: codec.VectorDeltaUpsert}
			if err := out.at(prefix.ChangedVectorDeltaKey(s, space, id))(codec.EncodeChangedVectorDelta(delta)); err != nil {
				return err
			}
			return out.at(prefix.OrderedVectorDeltaKey(s, space, vec.VectorSeq, id))(codec.EncodeOrderedVectorDelta(delta.Op))
		}
		return nil
	})
	if err != nil {
		return err
	}
	for s := range vaults {
		if deletions[s] > 0 {
			key := prefix.VaultStatsKey(s)
			raw, err := get(b, key)
			if err != nil {
				return err
			}
			stats, err := codec.DecodeVaultStats(raw)
			if err != nil {
				return err
			}
			stats.NextOrdinal = max(stats.NextOrdinal, stats.Total+deletions[s])
			if err := out.at(key)(codec.EncodeVaultStats(stats)); err != nil {
				return err
			}
		}
		lo := scoped(s, prefix.VaultAuthoritative, prefix.KindAuthLineageMember)
		err = scan(src, lo, prefix.PrefixUpperBound(lo), func(k, v []byte) error {
			m, err := codec.DecodeLineageMember(v)
			if err != nil {
				return err
			}
			id := memoryID(k[50:])
			h, err := readHeader(src, s, id)
			if err != nil {
				return err
			}
			if h.LineageID != m.LineageID {
				return errors.New("lineage header mismatch")
			}
			from, hasFrom := h.EffectiveValidFromNs()
			path := codec.LineagePath{ParentIDs: parents[s][id], State: h.State, HasValidFrom: hasFrom, ValidFromNs: from, HasValidUntil: h.HasValidUntil(), ValidUntilNs: h.ValidUntilNs}
			if b.Count() >= 2048 || b.Len() >= 4<<20 {
				if err := flush(); err != nil {
					return err
				}
			}
			return out.at(prefix.LineagePathKey(s, m.LineageID, m.Order, id))(codec.EncodeLineagePath(path))
		})
		if err != nil {
			return err
		}
	}
	return flush()
}

func readHeader(db pebble.Reader, s prefix.Scope, id memoryID) (*codec.HeaderV2, error) {
	raw, err := get(db, prefix.HeaderV2Key(s, id))
	if err != nil {
		return nil, err
	}
	return codec.DecodeHeaderV2(raw)
}
