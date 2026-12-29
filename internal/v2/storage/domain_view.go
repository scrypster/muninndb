package storage

import (
	"bytes"
	"errors"
	"sort"
	"strings"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/rankorder"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func readRow[T any](v *pinnedView, key []byte, decode func([]byte) (T, error)) (T, bool, error) {
	return readSpaceRow(v, key, func(k, raw []byte) (T, error) { return codec.DecodeDomainRow(k, raw, decode) })
}

func scanView(v *pinnedView, lo, hi []byte, reverse bool, visit func([]byte, []byte) (bool, error)) error {
	it, err := v.root.snap.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: hi})
	if err != nil {
		return err
	}
	start, next := it.First, it.Next
	if reverse {
		start, next = it.Last, it.Prev
	}
	for ok := start(); ok; ok = next() {
		stop, err := visit(it.Key(), it.Value())
		if err != nil {
			_ = it.Close()
			return err
		}
		if stop {
			break
		}
	}
	return errors.Join(it.Error(), it.Close())
}

func listRows[T any](v *pinnedView, lo []byte, limit int, decode func([]byte) (T, error)) ([]T, error) {
	var out []T
	err := scanView(v, lo, prefix.PrefixUpperBound(lo), false, func(k, raw []byte) (bool, error) {
		row, err := codec.DecodeDomainRow(k, raw, decode)
		if err != nil {
			return false, err
		}
		out = append(out, row)
		return limit > 0 && len(out) >= limit, nil
	})
	return out, err
}

func (v *pinnedView) admin() bool {
	return v.grant.Mode() == policy.ModeAdmin && v.grant.OpClass() == policy.OpAdmin
}

func (v *pinnedView) GetVaultRegistration(name string) (codec.VaultRegistration, bool, error) {
	if !v.admin() {
		return codec.VaultRegistration{}, false, policy.ErrPermissionDenied
	}
	if _, ok := v.root.vaultNames[name]; !ok {
		return codec.VaultRegistration{}, false, nil
	}
	return readRow(v, prefix.GlobalVaultByNameKey(v.scope.DatasetID, name), codec.DecodeVaultRegistration)
}

func (v *pinnedView) ListVaults() ([]codec.VaultRegistration, error) {
	if !v.admin() {
		return nil, policy.ErrPermissionDenied
	}
	return listRows(v, prefix.DatasetGlobalKindRange(prefix.KindGlobalVaultByName, v.scope.DatasetID).Lower, 0, codec.DecodeVaultRegistration)
}

func (v *pinnedView) GetAdminUser(name string) (codec.AdminUser, bool, error) {
	if !v.admin() {
		return codec.AdminUser{}, false, policy.ErrPermissionDenied
	}
	return readRow(v, prefix.GlobalAdminUserKey(v.scope.DatasetID, name), codec.DecodeAdminUser)
}

func (v *pinnedView) ListAdminUsers() ([]codec.AdminUser, error) {
	if !v.admin() {
		return nil, policy.ErrPermissionDenied
	}
	return listRows(v, prefix.DatasetGlobalKindRange(prefix.KindGlobalAdminUser, v.scope.DatasetID).Lower, 0, codec.DecodeAdminUser)
}

func (v *pinnedView) GetVaultConfig(vault string) (codec.VaultConfig, bool, error) {
	if !v.admin() {
		return codec.VaultConfig{}, false, policy.ErrPermissionDenied
	}
	id, ok := v.root.vaultNames[vault]
	if !ok {
		return codec.VaultConfig{}, false, nil
	}
	return readRow(v, prefix.GlobalVaultConfigKey(v.scope.DatasetID, id), codec.DecodeVaultConfig)
}

func (t credentialTable[T]) byHash(v *pinnedView, hash [32]byte) (T, bool, error) {
	var zero T
	if !v.admin() {
		return zero, false, policy.ErrPermissionDenied
	}
	c, ok, err := readRow(v, t.key(v.scope.DatasetID, hash), t.decode)
	if err != nil || !ok {
		return zero, false, err
	}
	if _, exists := v.root.vaultNames[codec.APIKey(c).Vault]; !exists || codec.APIKey(c).KeyHash != hash {
		return zero, false, codec.ErrMalformedPayload
	}
	return c, true, nil
}

func (t credentialTable[T]) byID(v *pinnedView, id string) (T, bool, error) {
	var zero T
	if !v.admin() {
		return zero, false, policy.ErrPermissionDenied
	}
	if v.scope.VaultID == [16]byte{} {
		var match codec.CredentialIndex
		found := false
		for vault := range v.root.vaultIncarnations {
			idx, ok, err := readRow(v, t.indexKey(v.scope.DatasetID, vault, id), t.decodeIndex)
			if err != nil {
				return zero, false, err
			}
			if !ok {
				continue
			}
			if found {
				return zero, false, ErrConflict
			}
			found = true
			match = idx
		}
		if !found {
			return zero, false, nil
		}
		return t.resolve(v, match)
	}
	idx, ok, err := readRow(v, t.indexKey(v.scope.DatasetID, v.scope.VaultID, id), t.decodeIndex)
	if err != nil || !ok {
		return zero, false, err
	}
	return t.resolve(v, idx)
}

func (t credentialTable[T]) resolve(v *pinnedView, index codec.CredentialIndex) (T, bool, error) {
	c, ok, err := t.byHash(v, index.KeyHash)
	if err != nil {
		return c, false, err
	}
	record := codec.APIKey(c)
	if !ok || record.ID != index.ID || v.root.vaultNames[record.Vault] != index.VaultID {
		var zero T
		return zero, false, codec.ErrMalformedPayload
	}
	return c, true, nil
}

func (t credentialTable[T]) list(v *pinnedView, vault string) ([]T, error) {
	if !v.admin() {
		return nil, policy.ErrPermissionDenied
	}
	vid, ok := v.root.vaultNames[vault]
	if !ok {
		return nil, ErrVaultNotFound
	}
	lo := prefix.CredentialIndexPrefix(v.scope.DatasetID, vid, t.indexKind)
	indexes, err := listRows(v, lo, 0, t.decodeIndex)
	if err != nil {
		return nil, err
	}
	rows := make([]T, 0, len(indexes))
	for _, idx := range indexes {
		row, _, err := t.resolve(v, idx)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (v *pinnedView) GetAPIKey(id string) (codec.APIKey, bool, error) { return apiKeys.byID(v, id) }
func (v *pinnedView) GetCapability(id string) (codec.Capability, bool, error) {
	return capabilities.byID(v, id)
}

func (v *pinnedView) GetAPIKeyByHash(hash [32]byte) (codec.APIKey, bool, error) {
	return apiKeys.byHash(v, hash)
}

func (v *pinnedView) GetCapabilityByHash(hash [32]byte) (codec.Capability, bool, error) {
	return capabilities.byHash(v, hash)
}

func (v *pinnedView) ListAPIKeys(vault string) ([]codec.APIKey, error) { return apiKeys.list(v, vault) }
func (v *pinnedView) ListCapabilities(vault string) ([]codec.Capability, error) {
	return capabilities.list(v, vault)
}

func (v *pinnedView) GetProviderHealth(id [32]byte) (codec.ProviderHealth, bool, error) {
	if !v.admin() {
		return codec.ProviderHealth{}, false, policy.ErrPermissionDenied
	}
	return readRow(v, prefix.ProviderHealthKey(id), codec.DecodeProviderHealth)
}

func (v *pinnedView) ListProviderHealth() ([]codec.ProviderHealth, error) {
	if !v.admin() {
		return nil, policy.ErrPermissionDenied
	}
	return listRows(v, []byte{prefix.ProviderHealth}, 0, codec.DecodeProviderHealth)
}

func (v *pinnedView) LoadHNSWManifest(space [32]byte) (codec.HNSWManifest, bool, error) {
	return readRow(v, prefix.HNSWManifestKey(v.localScope(), space), codec.DecodeHNSWManifest)
}

func (v *pinnedView) LoadHNSWChunk(space [32]byte, gen uint64, idx uint32) ([]byte, bool, error) {
	return readRow(v, prefix.HNSWGraphChunkKey(v.localScope(), space, gen, idx), codec.DecodeHNSWGraphChunk)
}

func (v *pinnedView) ListContradictions(limit int) ([]codec.Contradiction, error) {
	return listRows(v, prefix.VaultKindRange(prefix.VaultAuthoritative, v.scope, prefix.KindAuthContradiction).Lower, limit, codec.DecodeContradiction)
}

func (v *pinnedView) ListPASTransitions(limit int) ([]codec.PASTransition, error) {
	return listRows(v, prefix.VaultKindRange(prefix.VaultAuthoritative, v.scope, prefix.KindAuthPASTransition).Lower, limit, codec.DecodePASTransition)
}

func (v *pinnedView) ListEpisodes(limit int) ([]codec.Episode, error) {
	return listRows(v, prefix.VaultKindRange(prefix.VaultAuthoritative, v.scope, prefix.KindAuthEpisode).Lower, limit, codec.DecodeEpisode)
}

func (v *pinnedView) ListRecallEvents(limit int) ([]codec.RecallEvent, error) {
	return listRows(v, prefix.VaultKindRange(prefix.VaultPrivateState, v.scope, prefix.KindPrivRecallEvent).Lower, limit, codec.DecodeRecallEvent)
}

func (v *pinnedView) ListProspectiveIntents(limit int) ([]codec.ProspectiveIntent, error) {
	return listRows(v, prefix.VaultKindRange(prefix.VaultPrivateState, v.scope, prefix.KindPrivProspectiveIntent).Lower, limit, codec.DecodeProspectiveIntent)
}

func (v *pinnedView) ListEntities(limit int) ([]codec.EntityRecord, error) {
	return listRows(v, prefix.VaultKindRange(prefix.VaultAuthoritative, v.scope, prefix.KindAuthEntity).Lower, limit, codec.DecodeEntityRecord)
}

func (v *pinnedView) GetEpisode(id [16]byte) (codec.Episode, bool, error) {
	return readRow(v, prefix.EpisodeKey(v.scope, id), codec.DecodeEpisode)
}

func (v *pinnedView) GetCoherence() (codec.Coherence, bool, error) {
	return readRow(v, prefix.CoherenceKey(v.scope), codec.DecodeCoherence)
}

func (v *pinnedView) GetVaultWeights() (codec.VaultWeights, bool, error) {
	return readRow(v, prefix.VaultWeightsKey(v.scope), codec.DecodeVaultWeights)
}

func (v *pinnedView) GetDreamState() (codec.DreamState, bool, error) {
	return readRow(v, prefix.DreamStateKey(v.scope), codec.DecodeDreamState)
}

func (v *pinnedView) GetRecallReadOnlyHeader(id [16]byte) (codec.RecallReadOnlyHeader, bool, error) {
	return readRow(v, prefix.RecallReadOnlyHeaderKey(v.scope, id), codec.DecodeRecallReadOnlyHeader)
}

func (v *pinnedView) GetRecallLabel(event, id [16]byte, cred [8]byte) (codec.RecallLabel, bool, error) {
	return readRow(v, prefix.RecallLabelKey(v.scope, event, id, cred), codec.DecodeRecallLabel)
}

func (v *pinnedView) GetRecallDayMarker(day, id [16]byte, cred [8]byte) (codec.RecallDayMarker, bool, error) {
	return readRow(v, prefix.RecallDayMarkerKey(v.scope, day, id, cred), codec.DecodeRecallDayMarker)
}

func (v *pinnedView) ListEpisodeFrames(id [16]byte) ([]codec.EpisodeFrame, error) {
	return listRows(v, prefix.EpisodeFramePrefix(v.scope, id), 0, codec.DecodeEpisodeFrame)
}

func (v *pinnedView) ListOrdinals(parent [16]byte) ([]codec.Ordinal, error) {
	rows, err := listRows(v, prefix.OrdinalPrefix(v.scope, parent), 0, codec.DecodeOrdinal)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Ordinal < rows[j].Ordinal })
	return rows, err
}

func (v *pinnedView) ListWorkJobs(dueBeforeNs int64, limit int) ([]codec.WorkJob, error) {
	lo := prefix.VaultKindRange(prefix.VaultPrivateState, v.scope, prefix.KindPrivWorkDueIdx).Lower
	ts := prefix.EncodeSignedTime(dueBeforeNs)
	hi := append(bytes.Clone(lo), ts[:]...)
	var jobs []codec.WorkJob
	err := scanView(v, lo, hi, false, func(k, raw []byte) (bool, error) {
		_, due, stage, space, id, rev, err := prefix.ParseWorkDueIdxKey(k)
		if err != nil {
			return false, err
		}
		if err = codec.DecodeMarker(raw); err != nil {
			return false, err
		}
		j, ok, err := readRow(v, prefix.WorkJobKey(v.scope, id, stage, space, rev), codec.DecodeWorkJob)
		if err != nil {
			return false, err
		}
		if !ok || j.DueAtNs != due {
			return false, codec.ErrMalformedPayload
		}
		jobs = append(jobs, j)
		return limit > 0 && len(jobs) >= limit, nil
	})
	return jobs, err
}

func (v *pinnedView) indexIDs(lo []byte, limit int, after [16]byte) ([][16]byte, error) {
	hi := prefix.PrefixUpperBound(lo)
	if after != [16]byte{} {
		lo = prefix.PrefixUpperBound(append(lo, after[:]...))
	}
	var seen map[[16]byte]bool
	if lo[49] == prefix.KindIdxRawTagRange {
		seen = make(map[[16]byte]bool)
	}
	var ids [][16]byte
	err := scanView(v, lo, hi, false, func(k, _ []byte) (bool, error) {
		id := [16]byte(k[len(k)-16:])
		if seen != nil {
			if seen[id] {
				return false, nil
			}
			seen[id] = true
		}
		ids = append(ids, id)
		return limit > 0 && len(ids) >= limit, nil
	})
	return ids, err
}

func (v *pinnedView) ListByState(state codec.LifecycleState, limit int, afterID [16]byte) ([][16]byte, error) {
	return v.indexIDs(prefix.StateIdxPrefix(v.scope, byte(state)), limit, afterID)
}

func (v *pinnedView) ListByTag(tag string, limit int) ([][16]byte, error) {
	return v.indexIDs(prefix.TagExactIdxPrefix(v.scope, tag), limit, [16]byte{})
}

func (v *pinnedView) ListByCreator(creator string, limit int) ([][16]byte, error) {
	lo := prefix.VaultKindRange(prefix.VaultDerivedIndex, v.scope, prefix.KindIdxCreator).Lower
	return v.indexIDs(prefix.EncodeEscapedString(lo, creator), limit, [16]byte{})
}

func (v *pinnedView) ListByRawTagRange(rawPrefix string, limit int) ([][16]byte, error) {
	key, val, hasValue := strings.Cut(rawPrefix, ":")
	lo := prefix.VaultKindRange(prefix.VaultDerivedIndex, v.scope, prefix.KindIdxRawTagRange).Lower
	lo = prefix.EncodeEscapedString(lo, key)
	if hasValue {
		lo = prefix.EncodeEscapedString(lo, val)
	}
	return v.indexIDs(lo[:len(lo)-2], limit, [16]byte{})
}

func (v *pinnedView) ListByCreatedDesc(limit int, beforeID [16]byte) ([][16]byte, error) {
	r := prefix.VaultKindRange(prefix.VaultAuthoritative, v.scope, prefix.KindAuthHeaderV2)
	if beforeID != [16]byte{} {
		r.Upper = prefix.HeaderV2Key(v.scope, beforeID)
	}
	var ids [][16]byte
	err := scanView(v, r.Lower, r.Upper, true, func(_, raw []byte) (bool, error) {
		h, err := codec.DecodeHeaderV2(raw)
		if err != nil {
			return false, err
		}
		if h.State != codec.StateSoftDeleted {
			ids = append(ids, h.ID)
		}
		return limit > 0 && len(ids) >= limit, nil
	})
	return ids, err
}

func (v *pinnedView) RecentActive(topK int) ([][16]byte, error) {
	var ids [][16]byte
	for bucket := byte(0); bucket < 10; bucket++ {
		lo := prefix.RelevanceBucketIdxKey(v.scope, bucket, [16]byte{})
		hi := prefix.RelevanceBucketIdxKey(v.scope, bucket+1, [16]byte{})
		err := scanView(v, lo, hi, rankorder.NewestFirst(), func(k, _ []byte) (bool, error) {
			id := [16]byte(k[len(k)-16:])
			h, ok, err := v.Memories().GetHeader(id)
			if err != nil {
				return false, err
			}
			if ok && !h.State.IsRetired() {
				ids = append(ids, id)
			}
			return topK > 0 && len(ids) >= topK, nil
		})
		if err != nil || topK > 0 && len(ids) >= topK {
			return ids, err
		}
	}
	return ids, nil
}

func (v *pinnedView) GetAssociations(srcIDs [][16]byte, maxPerNode int) (map[[16]byte][]AssocRecord, error) {
	out := make(map[[16]byte][]AssocRecord, len(srcIDs))
	for _, src := range srcIDs {
		rows, err := v.Relations().GetForward(src, maxPerNode)
		if err != nil {
			return nil, err
		}
		out[src] = rows
	}
	return out, nil
}

func (v *pinnedView) GetReverseAssociations(dst [16]byte, maxPerNode int) ([]AssocRecord, error) {
	return v.Relations().GetReverse(dst, maxPerNode)
}

type EntityCluster struct {
	EntityA, EntityB string
	Count            uint64
}

func (v *pinnedView) GetEntity(nameHash [8]byte) (codec.EntityRecord, bool, error) {
	v.entityIndexOnce.Do(func() {
		v.entityNames = make(map[[8]byte]string)
		r := prefix.VaultKindRange(prefix.VaultAuthoritative, v.scope, prefix.KindAuthEntity)
		v.entityIndexErr = scanView(v, r.Lower, r.Upper, false, func(k, _ []byte) (bool, error) {
			_, name, err := prefix.ParseEntityKey(k)
			if err != nil {
				return false, err
			}
			hash := prefix.EntityNameHash(name)
			if _, duplicate := v.entityNames[hash]; duplicate {
				name = ""
			}
			v.entityNames[hash] = name
			return false, nil
		})
	})
	name, found := v.entityNames[nameHash]
	if !found || v.entityIndexErr != nil {
		return codec.EntityRecord{}, false, v.entityIndexErr
	}
	if name == "" {
		return codec.EntityRecord{}, false, ErrConflict
	}
	return readRow(v, prefix.EntityKey(v.scope, name), codec.DecodeEntityRecord)
}

func (v *pinnedView) EntityTimeline(hash [8]byte, limit int, afterCreatedNs int64, afterID [16]byte) ([]EntityTimelineEntry, error) {
	rec, ok, err := v.GetEntity(hash)
	if err != nil || !ok {
		return nil, err
	}
	return v.timeline(rec.Name, limit, afterCreatedNs, afterID)
}

func (v *pinnedView) timeline(name string, limit int, afterCreatedNs int64, afterID [16]byte) ([]EntityTimelineEntry, error) {
	lo := prefix.EntityTimelineRevPrefix(v.scope, name)
	hi := prefix.PrefixUpperBound(lo)
	if afterID != [16]byte{} || afterCreatedNs != 0 {
		lo = prefix.PrefixUpperBound(prefix.EntityTimelineRevKey(v.scope, name, afterCreatedNs, afterID))
	}
	var rows []EntityTimelineEntry
	err := scanView(v, lo, hi, false, func(k, _ []byte) (bool, error) {
		_, _, at, id, err := prefix.ParseEntityTimelineRevKey(k)
		if err != nil {
			return false, err
		}
		h, ok, err := v.Memories().GetHeader(id)
		if err != nil {
			return false, err
		}
		if ok && !h.State.IsRetired() {
			rows = append(rows, EntityTimelineEntry{id, at, h})
		}
		return limit > 0 && len(rows) >= limit, nil
	})
	return rows, err
}

func (v *pinnedView) GetEntityClusters(minCount, limit int) ([]EntityCluster, error) {
	r := prefix.VaultKindRange(prefix.VaultAuthoritative, v.scope, prefix.KindAuthCoOccurrence)
	var rows []EntityCluster
	err := scanView(v, r.Lower, r.Upper, false, func(k, raw []byte) (bool, error) {
		_, a, b, err := prefix.ParseCoOccurrenceKey(k)
		if err != nil {
			return false, err
		}
		c, err := codec.DecodeCoOccurrence(raw)
		if err != nil {
			return false, err
		}
		if c.Count >= uint64(max(0, minCount)) {
			rows = append(rows, EntityCluster{a, b, c.Count})
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Count > rows[j].Count })
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (v *pinnedView) GetRelationshipsForEntity(hash [8]byte, limit int) ([]codec.RelationshipRecord, error) {
	entity, ok, err := v.GetEntity(hash)
	if err != nil || !ok {
		return nil, err
	}
	lo := prefix.VaultKindRange(prefix.VaultDerivedIndex, v.scope, prefix.KindIdxRelEntityRev).Lower
	lo = prefix.EncodeEscapedString(lo, entity.Name)
	var rows []codec.RelationshipRecord
	var prev [16]byte
	err = scanView(v, lo, prefix.PrefixUpperBound(lo), false, func(key, _ []byte) (bool, error) {
		if len(key) != len(lo)+48 {
			return false, prefix.ErrInvalidKey
		}
		id := [16]byte(key[len(lo):])
		if id == prev {
			return false, nil
		}
		prev = id
		h, ok, err := v.Memories().GetHeader(id)
		if err != nil || !ok || h.State.IsRetired() {
			return false, err
		}
		rels, err := v.Entities().ListRelationships(id)
		if err != nil {
			return false, err
		}
		for _, rel := range rels {
			if rel.From != entity.Name && rel.To != entity.Name {
				continue
			}
			rows = append(rows, rel)
			if limit > 0 && len(rows) >= limit {
				return true, nil
			}
		}
		return false, nil
	})
	return rows, err
}
