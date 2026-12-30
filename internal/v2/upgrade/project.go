package upgrade

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	v1 "github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/vmihailenco/msgpack/v5"
)

var projectionClaims = []byte{prefix.StagingScratch, 0xf2}

func (t *productionTarget) claim(key []byte) (bool, error) {
	k := append(projectionClaims, key...)
	_, err := get(t.work, k)
	if errors.Is(err, pebble.ErrNotFound) {
		return true, t.work.Set(k, nil, pebble.NoSync)
	}
	return false, err
}

func (t *productionTarget) uniqueRows(r Record, out rowSink) rowSink {
	return func(k, v []byte) error {
		first, err := t.claim(k)
		if err != nil {
			return err
		}
		if !first {
			return t.seal(r, out)
		}
		return out(k, v)
	}
}

func (t *productionTarget) seal(r Record, out rowSink) error {
	hash := sha256.Sum256(r.SourceKey)
	key := append(t.global(prefix.KindGlobalSealedLegacyArchive), hash[:]...)
	if first, err := t.claim(key); err != nil || !first {
		return err
	}
	data := binary.BigEndian.AppendUint64(nil, uint64(len(r.SourceKey)))
	data = append(data, r.SourceKey...)
	data = append(data, r.SourceValue...)
	const chunk = 1 << 20
	if len(data) <= chunk {
		return out.fields(key, data)
	}
	for i := uint32(0); len(data) > 0; i++ {
		n := min(chunk, len(data))
		if err := out.fields(binary.BigEndian.AppendUint32(key, i), data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func (t *productionTarget) project(r Record, out rowSink) error {
	if r.Disposition == Rebuild {
		return nil
	}
	f := r.Fields
	switch r.Family {
	case "UnresolvedLegacyRow", "LegacyMetadata", "ReplicationMetadata", "ReplicationLog", "EmbedModel":
		return t.seal(r, out)
	case "ReplicationHalt":
		return out.at(prefix.ReplicationHaltKey())(codec.EncodeReplHalt(codec.ReplHalt{Reason: string(f[1])}))
	case "ProviderHealth":
		return out.fields(prefix.ProviderHealthKey(prefix.Hash32(f[0])), f[1])
	case "AdminUser":
		return out.fields(prefix.EncodeEscapedString(t.global(prefix.KindGlobalAdminUser), string(f[0])), f[1])
	}
	if len(r.Vault) != 8 {
		return fmt.Errorf("missing vault for %s", r.Family)
	}
	switch r.Family {
	case "FloatVector", "AffineVector", "SpaceVector", "CallerEmbedding", "SpaceManifest", "CalibrationSnapshot", "Transition", "Ordinal":
		if t.vaults[[8]byte(r.Vault)] == nil {
			return t.seal(r, out)
		}
		if r.Family == "CallerEmbedding" {
			return nil
		}
	}
	v := t.vault(r.Vault)
	s := v.scope
	switch r.Family {
	case "VaultMeta", "VaultConfig":
		name := string(f[1])
		if r.Family == "VaultConfig" {
			name = string(f[0])
		}
		if v.name != "" && name != v.name {
			return errors.New("conflicting vault names")
		}
		v.name = name
		if r.Family == "VaultMeta" {
			return nil
		}
		return out.fields(prefix.GlobalVaultConfigKey(s.DatasetID, s.VaultID), f[1])
	case "mk_", "cap_":
		var key auth.APIKey
		if err := json.Unmarshal(f[1], &key); err != nil {
			return err
		}
		if v.name != "" && v.name != key.Vault {
			return errors.New("credential vault mismatch")
		}
		v.name = key.Vault
		cls, idx := prefix.KindGlobalAPIKey, prefix.KindGlobalAPIKeyVaultIdx
		if r.Family == "cap_" {
			cls, idx = prefix.KindGlobalCapability, prefix.KindGlobalCapabilityVaultIdx
		}
		h := sha256.Sum256(f[0])
		locator := append(append(t.global(prefix.KindGlobalLegacyTruncatedVerifier), cls), h[:]...)
		if err := out.fields(locator, f[0]); err != nil {
			return err
		}
		byID := prefix.EncodeEscapedString(append(t.global(idx), s.VaultID[:]...), key.ID)
		if err := out.fields(byID, h[:]); err != nil {
			return err
		}
		return out.fields(append(t.global(cls), h[:]...), f[1])
	case "LegacyReceipt":
		h := sha256.Sum256(f[0])
		if err := out.fields(append(t.global(prefix.KindGlobalLegacyOpReceiptLocator), h[:]...), s.VaultID[:]); err != nil {
			return err
		}
		return out.at(prefix.IdempotencyReceiptKey(s, h))(codec.EncodeIdempotencyReceipt(codec.IdempotencyReceipt{EngramID: memoryID(f[1]), CreatedAtNs: int64(binary.BigEndian.Uint64(f[2]))}))
	case "SpaceManifest":
		if v.manifest == nil {
			return errors.New("missing embedding space registration")
		}
		return t.seal(r, out)
	case "CalibrationSnapshot":
		return v.importCalibration(r)
	case "SpaceVector":
		return t.spaceVector(v, r, out)
	case "Engram":
		return t.memory(r, v, out)
	case "ContentHash", "UpsertKey":
		key := prefix.ContentOwnerKey(s, prefix.Hash32(f[0]))
		if r.Family == "UpsertKey" {
			key = prefix.UpsertOwnerKey(s, prefix.Hash32(f[0]))
		}
		return out.at(key)(codec.EncodeOwnerPointer(codec.OwnerPointer{OwnerID: memoryID(f[1])}))
	case "FloatVector", "AffineVector":
		data := f[1]
		if len(f) == 3 {
			data = r.SourceValue
		}
		return t.vector(v, r, memoryID(f[0]), data, r.Family == "AffineVector", out)
	case "DigestFlags", "EnrichmentStageRev", "DigestFailure":
		return t.digest(v, r, out)
	case "Provenance":
		id := memoryID(f[0])
		if _, err := get(t.source, keys.EngramKey([8]byte(r.Vault), id)); errors.Is(err, pebble.ErrNotFound) {
			lo := keys.ProvenanceKey([8]byte(r.Vault), id)
			it, err := t.source.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: keys.PrefixUpperBound(lo)})
			if err != nil {
				return err
			}
			last := it.Last() && bytes.Equal(it.Key(), r.SourceKey)
			if err := errors.Join(it.Error(), it.Close()); err != nil {
				return err
			}
			if last {
				fence := codec.HardDeleteFence{FinalRev: 1}
				if err := out.at(prefix.HardDeleteFenceKey(s, id))(codec.EncodeHardDeleteFence(fence)); err != nil {
					return err
				}
			}
		} else if err != nil {
			return err
		}
		var event struct{ Operation, AgentID string }
		if err := json.Unmarshal(f[3], &event); err != nil {
			return err
		}
		at := int64(binary.BigEndian.Uint64(f[1]))
		key := prefix.ProvenanceKey(s, memoryID(f[0]), at, uint64(binary.BigEndian.Uint32(f[2])))
		return out.at(key)(codec.EncodeProvenance(codec.ProvenanceRecord{Event: event.Operation, Actor: event.AgentID, RecordedAtNs: at, Detail: string(f[3])}))
	case "AssocFwd", "ArchiveAssoc":
		return t.edge(v, r, out)
	case "Contradiction":
		a, b := f[0], f[1]
		if bytes.Compare(a, b) > 0 {
			a, b = b, a
		}
		key := prefix.ContradictionKey(s, memoryID(a), memoryID(b))
		data, err := msgpack.Marshal(f)
		if err != nil {
			return err
		}
		return t.uniqueRows(r, out).fields(key, data)
	case "Transition", "Ordinal", "Episode", "EpisodeFrame", "Coherence", "VaultWeights", "DreamState", "RecallEvent", "RecallReadOnlyHeader", "RecallLabel", "RecallDayMarker":
		return importedState(r, s, out)
	case "Entity", "EntityEngramLink", "Relationship", "CoOccurrence", "ProspectiveIntent":
		return t.entity(r, s, out)
	case "Lease":
		var l struct {
			Owner          string
			Heartbeat, TTL int64
		}
		if json.Unmarshal(f[1], &l) != nil || l.Owner == "" || l.TTL <= 0 || l.TTL > math.MaxInt64/int64(time.Second) {
			return t.seal(r, out)
		}
		return out.at(prefix.AdvisoryLeaseKey(s, memoryID(f[0])))(codec.EncodeAdvisoryLease(codec.AdvisoryLease{Owner: l.Owner, HeartbeatNs: l.Heartbeat, TTLNs: l.TTL * int64(time.Second)}))
	default:
		return fmt.Errorf("unmapped legacy family %q", r.Family)
	}
}

func importedState(r Record, s prefix.Scope, out rowSink) error {
	top := prefix.VaultAuthoritative
	var kind byte
	switch r.Family {
	case "Transition":
		kind = prefix.KindAuthPASTransition
	case "Ordinal":
		kind = prefix.KindAuthOrdinal
	case "Episode":
		kind = prefix.KindAuthEpisode
	case "EpisodeFrame":
		kind = prefix.KindAuthEpisodeFrame
	case "Coherence":
		kind = prefix.KindAuthCoherence
	case "VaultWeights":
		kind = prefix.KindAuthVaultWeights
	default:
		top = prefix.VaultPrivateState
		switch r.Family {
		case "DreamState":
			kind = prefix.KindPrivDreamState
		case "RecallEvent":
			kind = prefix.KindPrivRecallEvent
		case "RecallReadOnlyHeader":
			kind = prefix.KindPrivRecallReadOnlyHeader
		case "RecallLabel":
			kind = prefix.KindPrivRecallLabel
		case "RecallDayMarker":
			kind = prefix.KindPrivRecallDayMarker
		}
	}
	k := scoped(s, top, kind)
	for i, f := range r.Fields[:len(r.Fields)-1] {
		if kind == prefix.KindAuthEpisodeFrame && i == 1 {
			k = binary.BigEndian.AppendUint64(k, uint64(binary.BigEndian.Uint32(f)))
		} else {
			k = append(k, f...)
		}
	}
	return out.fields(k, r.SourceValue)
}

func (t *productionTarget) memory(r Record, v *importVault, out rowSink) error {
	var e erf.Engram
	if err := msgpack.Unmarshal(r.Fields[1], &e); err != nil {
		return err
	}
	s := v.scope
	h := codec.HeaderV2{ID: e.ID, RecordRev: 1, BodyRev: 1, InputRev: 1, DenseOrdinal: v.ordinal, State: codec.LifecycleState(e.State), Trust: codec.TrustLevel(e.Trust), MemoryType: codec.MemoryType(e.MemoryType), Classification: e.Classification, AccessCount: e.AccessCount, Confidence: e.Confidence, Relevance: e.Relevance, Stability: e.Stability, Importance: e.Importance, Concept: e.Concept, CreatedBy: e.CreatedBy, Tags: e.Tags, Summary: e.Summary, KeyPoints: e.KeyPoints, TypeLabel: e.TypeLabel}
	v.ordinal++
	if !e.CreatedAt.IsZero() {
		h.SetCreatedAt(e.CreatedAt.UnixNano())
	}
	if !e.UpdatedAt.IsZero() {
		h.SetUpdatedAt(e.UpdatedAt.UnixNano())
	}
	if !e.LastAccess.IsZero() {
		h.SetLastAccess(e.LastAccess.UnixNano())
	}
	if !e.ValidFrom.IsZero() {
		h.SetValidFrom(e.ValidFrom.UnixNano())
	}
	if !e.ValidUntil.IsZero() {
		h.SetValidUntil(e.ValidUntil.UnixNano())
	}
	if h.State == codec.StateSoftDeleted {
		at, err := get(t.source, keys.StateIndexKey([8]byte(r.Vault), e.State, e.ID))
		if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
		switch len(at) {
		case 0:
			h.SetDeletedAt(h.UpdatedAtNs)
		case 8:
			h.SetDeletedAt(int64(binary.BigEndian.Uint64(at)))
		default:
			return errors.New("invalid deletion timestamp")
		}
	}
	owner, err := get(t.work, ownerKey(r.Vault, e.ID[:]))
	if err == nil {
		h.HasOwnerHash = true
		h.OwnerHash = [32]byte(owner[9:])
		h.Ownership = codec.OwnershipContent
		if owner[0] == v1.UpsertKey {
			h.Ownership = codec.OwnershipUpsert
		}
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	if n := v.graph[e.ID]; n != nil {
		h.LineageID = n.member.LineageID
		if err := n.write(out, s, e.ID); err != nil {
			return err
		}
	}
	if err := out.at(prefix.HeaderV2Key(s, e.ID))(codec.EncodeHeaderV2(&h)); err != nil {
		return err
	}
	if err := out.at(prefix.BodyV2Key(s, e.ID))(codec.EncodeBodyV2([]byte(e.Content), true)); err != nil {
		return err
	}
	for _, a := range e.Associations {
		use, err := t.inlineEdge([8]byte(r.Vault), e.ID, a)
		if err != nil {
			return err
		}
		if !use {
			if err := t.seal(r, out); err != nil {
				return err
			}
			continue
		}
		edge := codec.AssocEdge{RelType: codec.RelType(a.RelType), Weight: a.Weight, PeakWeight: a.Weight, Confidence: a.Confidence}
		if !a.CreatedAt.IsZero() {
			edge.TimePresenceMask |= codec.AssocTimeCreated
			edge.CreatedAtNs = a.CreatedAt.UnixNano()
		}
		if a.LastActivated != 0 {
			edge.TimePresenceMask |= codec.AssocTimeLastActivated
			edge.LastActivatedAtNs = int64(a.LastActivated) * int64(time.Second)
		}
		if err := t.writeEdge(r, v, e.ID, a.TargetID, edge, false, out); err != nil {
			return err
		}
	}
	if len(r.Fields) == 4 {
		return t.vector(v, r, e.ID, r.Fields[3], r.Fields[2][0] != 0, out)
	}
	return nil
}

func float32BE(data []byte) float32 { return math.Float32frombits(binary.BigEndian.Uint32(data)) }

func (t *productionTarget) vector(v *importVault, r Record, id memoryID, data []byte, affine bool, out rowSink) error {
	ws := [8]byte(r.Vault)
	hasServing := v.manifest != nil && v.manifest.ptr.HasServing
	inline := r.Family == "Engram"
	if hasServing && r.Family != "FloatVector" {
		if exists, err := t.hasSourceKey(keys.HNSWNodeKey(ws, id, 0xff)); err != nil || exists {
			return err
		}
		if inline {
			if exists, err := t.hasSourceKey(keys.EmbeddingKey(ws, id)); err != nil || exists {
				return err
			}
		}
	}
	origin := codec.VectorOriginLegacyUnattributed
	if !hasServing || !inline {
		marker, err := get(t.source, keys.CallerEmbeddingKey(ws, id))
		if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
		if bytes.Equal(marker, []byte{1}) {
			origin = codec.VectorOriginCaller
		} else if hasServing {
			origin = codec.VectorOriginGenerated
		}
	}
	t.vectorSeq++
	vec := codec.Vector{Origin: origin, InputRev: 1, VectorSeq: t.vectorSeq}
	if affine {
		if len(data) <= 8 || len(data)-8 > math.MaxUint16 {
			return codec.ErrInvalidVector
		}
		vec.Codec = codec.VectorCodecLegacyInt8Affine
		vec.Scale = float32BE(data)
		vec.Offset = float32BE(data[4:])
		vec.Dim = uint16(len(data) - 8)
		vec.Int8 = make([]int8, vec.Dim)
		for i, q := range data[8:] {
			vec.Int8[i] = int8(q)
		}
	} else {
		if len(data)%4 != 0 || len(data)/4 > math.MaxUint16 {
			return codec.ErrInvalidVector
		}
		vec.Codec = codec.VectorCodecRawFloat32
		vec.Dim = uint16(len(data) / 4)
		vec.Float32 = make([]float32, vec.Dim)
		for i := range vec.Float32 {
			vec.Float32[i] = float32BE(data[i*4:])
		}
	}
	if hasServing && !inline {
		space := v.manifest.ptr.ServingSpaceID
		if vec.Dim != v.spaces[space].Dim {
			return codec.ErrInvalidVector
		}
		return t.uniqueRows(r, out).at(prefix.VectorKey(v.scope, space, id))(codec.EncodeVector(vec))
	}
	model := r.Family
	if inline {
		model = "InlineVector"
	}
	spec := codec.SpaceSpec{Provider: "legacy", Model: model, Dim: vec.Dim}
	space := spec.SpaceID()
	v.spaces[space] = spec
	return out.at(prefix.VectorKey(v.scope, space, id))(codec.EncodeVector(vec))
}
