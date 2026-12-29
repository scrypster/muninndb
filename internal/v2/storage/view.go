package storage

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type pinnedView struct {
	store           *Store
	root            *snapshotRoot
	grant           policy.Grant
	scope           prefix.Scope
	observe         bool
	closed          atomic.Bool
	entityIndexOnce sync.Once
	entityNames     map[[8]byte]string
	entityIndexErr  error
}

func (v *pinnedView) Stamp() Stamp {
	return Stamp{
		DatasetID:      v.root.datasetID,
		VaultID:        v.scope.VaultID,
		IncarnationID:  v.scope.IncarnationID,
		Seq:            v.root.seq,
		PolicyRev:      v.root.policyRev,
		SpaceRev:       v.root.spaceRev,
		ContradictsRev: v.root.contradictsRev[v.scope.VaultID],
	}
}

func (v *pinnedView) Memories() MemoryReader    { return (*viewMemories)(v) }
func (v *pinnedView) Lineage() LineageReader    { return (*viewLineage)(v) }
func (v *pinnedView) Relations() RelationReader { return (*viewRelations)(v) }
func (v *pinnedView) Keywords() KeywordReader   { return (*viewKeywords)(v) }
func (v *pinnedView) Vectors() VectorReader     { return (*viewVectors)(v) }
func (v *pinnedView) Entities() EntityReader    { return (*viewEntities)(v) }
func (v *pinnedView) Policy() policy.Resolved   { return v.grant.Resolved() }

func (v *pinnedView) Close() error {
	if v.closed.CompareAndSwap(false, true) {
		return v.store.releaseRoot(v.root)
	}
	return nil
}

func (v *pinnedView) Stats() (codec.VaultStats, error) {
	raw, closer, err := v.root.snap.Get(prefix.VaultStatsKey(v.scope))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.VaultStats{FTSVersion: 1}, nil
	}
	if err != nil {
		return codec.VaultStats{}, err
	}
	st, decErr := codec.DecodeVaultStats(raw)
	closer.Close()
	return st, decErr
}

func (v *pinnedView) ExportAuthoritative(ctx context.Context) ([]KV, error) {
	rng := prefix.VaultExportRange(v.scope)
	it, err := v.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: rng.Lower,
		UpperBound: rng.Upper,
	})
	if err != nil {
		return nil, err
	}
	var out []KV
	for it.First(); it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			it.Close()
			return nil, err
		}
		k := make([]byte, len(it.Key()))
		copy(k, it.Key())
		if v.root.physicalDataset != v.root.datasetID {
			if rw, ok := prefix.RewriteKeyDatasetID(k, v.root.datasetID); ok {
				k = rw
			}
		}
		val := make([]byte, len(it.Value()))
		copy(val, it.Value())
		out = append(out, KV{Key: k, Value: val})
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (v *pinnedView) isRetiredByOrdinal(ordinal uint64) bool {
	pageIdx, bit := codec.RetiredPageAndBit(ordinal)
	page, ok := v.root.retiredPages[retiredPageKey{Scope: v.scope, Page: pageIdx}]
	if !ok {
		return false
	}
	return page.Test(bit)
}

func (v *pinnedView) isRetiredByID(id [16]byte) (bool, error) {
	if len(v.root.retiredPages) == 0 {
		return false, nil
	}
	raw, closer, err := v.root.snap.Get(prefix.DenseOrdinalKey(v.scope, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ord, decErr := codec.DecodeDenseOrdinal(raw)
	closer.Close()
	if decErr != nil {
		return false, decErr
	}
	return v.isRetiredByOrdinal(ord), nil
}

type viewMemories pinnedView

func (m *viewMemories) GetHeader(id [16]byte) (*codec.HeaderV2, bool, error) {
	raw, closer, err := m.root.snap.Get(prefix.HeaderV2Key(m.scope, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	h, decErr := codec.DecodeHeaderV2(raw)
	closer.Close()
	return h, decErr == nil, decErr
}

func (m *viewMemories) ScanBodies(visit func([16]byte, string) (bool, error)) error {
	r := prefix.VaultKindRange(prefix.VaultAuthoritative, m.scope, prefix.KindAuthBodyV2)
	return scanView((*pinnedView)(m), r.Lower, r.Upper, true, func(key, raw []byte) (bool, error) {
		_, id, err := prefix.ParseBodyV2Key(key)
		if err != nil {
			return false, err
		}
		body, err := codec.DecodeBodyV2(raw)
		if err != nil {
			return false, err
		}
		return visit(id, string(body.Content))
	})
}

func (m *viewMemories) GetBody(id [16]byte) (string, bool, error) {
	hdr, found, err := m.GetHeader(id)
	if err != nil || !found {
		return "", found, err
	}
	return m.getBodyWithRev(id, hdr.BodyRev)
}

func (m *viewMemories) cacheKey(id [16]byte, bodyRev uint64) bodyCacheKey {
	return bodyCacheKey{
		CacheGen:      m.root.cacheGen,
		DatasetID:     m.scope.DatasetID,
		IncarnationID: m.scope.IncarnationID,
		EngramID:      id,
		BodyRev:       bodyRev,
	}
}
func CacheAccessTime(view View, h *codec.HeaderV2, stamp int64) int64 {
	m := (*viewMemories)(view.(*pinnedView))
	cache := m.store.bodyCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	elem := cache.entries[m.cacheKey(h.ID, h.BodyRev)]
	if elem == nil {
		return 0
	}
	entry := elem.Value.(*bodyCacheEntry)
	if stamp != 0 && !m.observe && !m.grant.ReadOnly() {
		entry.lastAccessNs = stamp
	}
	return entry.lastAccessNs
}
func (m *viewMemories) getBodyWithRev(id [16]byte, bodyRev uint64) (string, bool, error) {
	key := m.cacheKey(id, bodyRev)
	readOnly := m.observe || m.grant.ReadOnly()
	if cached, ok := m.store.bodyCache.Get(key, readOnly); ok {
		return cached, true, nil
	}
	raw, closer, err := m.root.snap.Get(prefix.BodyV2Key(m.scope, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	body, decErr := codec.DecodeBodyV2(raw)
	closer.Close()
	if decErr != nil {
		return "", false, decErr
	}
	text := string(body.Content)
	m.store.bodyCache.Put(key, text, readOnly)
	return text, true, nil
}

func (m *viewMemories) Get(id [16]byte) (*codec.HeaderV2, string, bool, error) {
	hdr, found, err := m.GetHeader(id)
	if err != nil || !found {
		return nil, "", found, err
	}
	body, _, err := m.getBodyWithRev(id, hdr.BodyRev)
	if err != nil {
		return nil, "", false, err
	}
	return hdr, body, true, nil
}

func (m *viewMemories) GetLease(id [16]byte) (codec.AdvisoryLease, bool, error) {
	raw, closer, err := m.root.snap.Get(prefix.AdvisoryLeaseKey(m.scope, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.AdvisoryLease{}, false, nil
	}
	if err != nil {
		return codec.AdvisoryLease{}, false, err
	}
	l, decErr := codec.DecodeAdvisoryLease(raw)
	closer.Close()
	return l, decErr == nil, decErr
}

type DigestStage struct {
	Stage  uint8
	Status uint8
	Rev    uint64
}

func (m *viewMemories) ScanDigests(only *[16]byte, visit func(*codec.HeaderV2, []DigestStage) error) (err error) {
	headers := prefix.VaultKindRange(prefix.VaultAuthoritative, m.scope, prefix.KindAuthHeaderV2)
	states := prefix.VaultKindRange(prefix.VaultAuthoritative, m.scope, prefix.KindAuthDigestState)
	if only != nil {
		headers.Lower = prefix.HeaderV2Key(m.scope, *only)
		headers.Upper = prefix.PrefixUpperBound(headers.Lower)
		states.Lower = prefix.DigestStateEngramPrefix(m.scope, *only)
		states.Upper = prefix.PrefixUpperBound(states.Lower)
	}
	it, err := m.root.snap.NewIter(&pebble.IterOptions{LowerBound: states.Lower, UpperBound: states.Upper})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	it.First()
	return scanView((*pinnedView)(m), headers.Lower, headers.Upper, false, func(_, raw []byte) (bool, error) {
		h, err := codec.DecodeHeaderV2(raw)
		if err != nil {
			return false, err
		}
		var stages []DigestStage
		for ; it.Valid(); it.Next() {
			_, id, stage, space, err := prefix.ParseDigestStateKey(it.Key())
			if err != nil {
				return false, err
			}
			if bytes.Compare(id[:], h.ID[:]) > 0 {
				break
			}
			if id != h.ID || space != [32]byte{} || stage == 0 || stage&(stage-1) != 0 {
				continue
			}
			row, err := codec.DecodeDigestState(it.Value())
			if err != nil {
				return false, err
			}
			if row.InputRev == h.InputRev && (row.Status == codec.DigestStatusApplied || row.Status == codec.DigestStatusFailed) {
				stages = append(stages, DigestStage{stage, row.Status, row.StageRev})
			}
		}
		if err := it.Error(); err != nil {
			return false, err
		}
		return false, visit(h, stages)
	})
}

func (m *viewMemories) GetDigestState(id [16]byte, stage uint8, spaceID [32]byte) (codec.DigestState, bool, error) {
	raw, closer, err := m.root.snap.Get(prefix.DigestStateKey(m.scope, id, stage, spaceID))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.DigestState{}, false, nil
	}
	if err != nil {
		return codec.DigestState{}, false, err
	}
	ds, decErr := codec.DecodeDigestState(raw)
	closer.Close()
	if decErr != nil {
		return codec.DigestState{}, false, decErr
	}
	if ds.Status == codec.DigestStatusRetired {
		return codec.DigestState{}, false, nil
	}
	ds.FencedInputRev = 0
	ds.FencedProviderGen = 0
	ds.FencedLeaderTerm = 0
	ds.FencedClaimToken = ""
	return ds, true, nil
}

func (m *viewMemories) ListProvenance(id [16]byte) ([]codec.ProvenanceRecord, error) {
	lo := prefix.ProvenanceEngramPrefix(m.scope, id)
	it, err := m.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []codec.ProvenanceRecord
	for it.First(); it.Valid(); it.Next() {
		rec, decErr := codec.DecodeProvenance(it.Value())
		if decErr != nil {
			_ = it.Close()
			return nil, decErr
		}
		out = append(out, rec)
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (m *viewMemories) IsRetired(id [16]byte) (bool, error) {
	return (*pinnedView)(m).isRetiredByID(id)
}

func (m *viewMemories) IsHardDeleted(id [16]byte) (bool, error) {
	_, closer, err := m.root.snap.Get(prefix.HardDeleteFenceKey(m.scope, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, closer.Close()
}

func (m *viewMemories) ListByState(state codec.LifecycleState) ([][16]byte, error) {
	lo := prefix.StateIdxPrefix(m.scope, byte(state))
	return scanTrailingIDs(m.root.snap, lo, prefix.PrefixUpperBound(lo))
}

func (m *viewMemories) ListByTag(tag string) ([][16]byte, error) {
	lo := prefix.TagExactIdxPrefix(m.scope, tag)
	return scanTrailingIDs(m.root.snap, lo, prefix.PrefixUpperBound(lo))
}

func (m *viewMemories) ListByRawTagRange(tagKey, minVal, maxVal string, includeMin, includeMax bool) ([][16]byte, error) {
	keyPrefix := prefix.RawTagRangeKeyPrefix(m.scope, tagKey)
	it, err := m.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: keyPrefix,
		UpperBound: prefix.PrefixUpperBound(keyPrefix),
	})
	if err != nil {
		return nil, err
	}
	var out [][16]byte
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) < len(keyPrefix)+2+prefix.ID16Len {
			continue
		}
		val, rest, err := prefix.DecodeEscapedString(k[len(keyPrefix):])
		if err != nil || len(rest) != prefix.ID16Len {
			continue
		}
		if minVal != "" {
			if includeMin && val < minVal {
				continue
			}
			if !includeMin && val <= minVal {
				continue
			}
		}
		if maxVal != "" {
			if includeMax && val > maxVal {
				break
			}
			if !includeMax && val >= maxVal {
				break
			}
		}
		var id [16]byte
		copy(id[:], rest)
		out = append(out, id)
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

type viewLineage pinnedView

func (l *viewLineage) GetLease(id [16]byte) (codec.AdvisoryLease, bool, error) {
	return (*viewMemories)(l).GetLease(id)
}

func (l *viewLineage) GetHeader(id [16]byte) (*codec.HeaderV2, bool, error) {
	return (*viewMemories)(l).GetHeader(id)
}

func (l *viewLineage) IsHardDeleted(id [16]byte) (bool, error) {
	return (*viewMemories)(l).IsHardDeleted(id)
}

func (l *viewLineage) GetLineageMember(id [16]byte) (*codec.LineageMember, bool, error) {
	return l.GetMember(id)
}

func (l *viewLineage) GetMember(id [16]byte) (*codec.LineageMember, bool, error) {
	raw, closer, err := l.root.snap.Get(prefix.LineageMemberKey(l.scope, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	mem, decErr := codec.DecodeLineageMember(raw)
	closer.Close()
	if decErr != nil {
		return nil, false, decErr
	}
	return &mem, true, nil
}

func (l *viewLineage) GetLineageHead(lineageID [16]byte) (*codec.LineageHead, bool, error) {
	return l.GetHead(lineageID)
}

func (l *viewLineage) GetHead(lineageID [16]byte) (*codec.LineageHead, bool, error) {
	raw, closer, err := l.root.snap.Get(prefix.LineageHeadKey(l.scope, lineageID))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	h, decErr := codec.DecodeLineageHead(raw)
	closer.Close()
	if decErr != nil {
		return nil, false, decErr
	}
	return &h, true, nil
}

func (l *viewLineage) GetLineageConflict(lineageID [16]byte) (*codec.LineageConflict, bool, error) {
	return l.GetConflict(lineageID)
}

func (l *viewLineage) GetConflict(lineageID [16]byte) (*codec.LineageConflict, bool, error) {
	raw, closer, err := l.root.snap.Get(prefix.LineageConflictKey(l.scope, lineageID))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	c, decErr := codec.DecodeLineageConflict(raw)
	closer.Close()
	if decErr != nil {
		return nil, false, decErr
	}
	return &c, true, nil
}

func (l *viewLineage) GetSupersedeDecl(predID, succID [16]byte) (*codec.SupersedeDecl, bool, error) {
	raw, closer, err := l.root.snap.Get(prefix.SupersedeDeclKey(l.scope, predID, succID))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	d, decErr := codec.DecodeSupersedeDecl(raw)
	closer.Close()
	if decErr != nil {
		return nil, false, decErr
	}
	return &d, true, nil
}

func (l *viewLineage) ListSupersedeDeclsByPred(predID [16]byte) ([]codec.SupersedeDecl, error) {
	lo := prefix.SupersedeDeclPredPrefix(l.scope, predID)
	it, err := l.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []codec.SupersedeDecl
	for it.First(); it.Valid(); it.Next() {
		d, err := codec.DecodeSupersedeDecl(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out = append(out, d)
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (l *viewLineage) ListSupersedeDeclsByLineage(lineageID [16]byte) ([]codec.SupersedeDecl, error) {
	paths, err := l.ScanPath(lineageID)
	if err != nil {
		return nil, err
	}
	seen := make(map[lineage.DeclKey]struct{}, len(paths))
	var out []codec.SupersedeDecl
	for _, rec := range paths {
		decls, err := l.ListSupersedeDeclsByPred(rec.MemberID)
		if err != nil {
			return nil, err
		}
		for _, d := range decls {
			if d.LineageID != lineageID {
				continue
			}
			dk := lineage.DeclKey{PredID: d.PredID, SuccID: d.SuccID}
			if _, dup := seen[dk]; dup {
				continue
			}
			seen[dk] = struct{}{}
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if c := bytes.Compare(out[i].PredID[:], out[j].PredID[:]); c != 0 {
			return c < 0
		}
		return bytes.Compare(out[i].SuccID[:], out[j].SuccID[:]) < 0
	})
	return out, nil
}

func (l *viewLineage) GetLineagePathEntry(lineageID [16]byte, order uint64, memberID [16]byte) (*codec.LineagePath, bool, error) {
	raw, closer, err := l.root.snap.Get(prefix.LineagePathKey(l.scope, lineageID, order, memberID))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	p, decErr := codec.DecodeLineagePath(raw)
	closer.Close()
	if decErr != nil {
		return nil, false, decErr
	}
	return &p, true, nil
}

func (l *viewLineage) ScanLineagePath(lineageID [16]byte) ([]lineage.PathRecord, error) {
	return l.ScanPath(lineageID)
}

func (l *viewLineage) ScanPath(lineageID [16]byte) ([]lineage.PathRecord, error) {
	lo := prefix.LineagePathPrefix(l.scope, lineageID)
	it, err := l.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []lineage.PathRecord
	for it.First(); it.Valid(); it.Next() {
		_, lid, ord, mid, err := prefix.ParseLineagePathKey(it.Key())
		if err != nil {
			it.Close()
			return nil, err
		}
		p, err := codec.DecodeLineagePath(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out = append(out, lineage.PathRecord{
			LineageID: lid,
			Order:     ord,
			MemberID:  mid,
			Path:      p,
		})
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (l *viewLineage) Resolve(gate *lineage.VisibilityGate, id [16]byte) (lineage.Resolution, error) {
	if gate == nil {
		gate = lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: l.store.clock.NowUnixNano()}, l)
	} else if gate.Leases == nil {
		cp := *gate
		cp.Leases = l
		gate = &cp
	}
	return lineage.Resolve(l, gate, id)
}

type viewRelations pinnedView

func (r *viewRelations) GetEdge(src [16]byte, relType codec.RelType, dst [16]byte) (codec.AssocEdge, bool, error) {
	raw, closer, err := r.root.snap.Get(prefix.AssocEdgeKey(r.scope, src, uint16(relType), dst))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.AssocEdge{}, false, nil
	}
	if err != nil {
		return codec.AssocEdge{}, false, err
	}
	edge, decErr := codec.DecodeAssocEdge(raw)
	closer.Close()
	return edge, decErr == nil, decErr
}

func (r *viewRelations) GetForward(src [16]byte, limit int) ([]AssocRecord, error) {
	lo := prefix.AssocFwdSortedPrefix(r.scope, src)
	it, err := r.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []AssocRecord
	for it.First(); it.Valid(); it.Next() {
		_, sID, _, _, dID, err := prefix.ParseAssocFwdSortedKey(it.Key())
		if err != nil {
			continue
		}
		edge, err := codec.DecodeAssocEdge(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out = append(out, AssocRecord{SourceID: sID, TargetID: dID, Edge: edge})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (r *viewRelations) GetReverse(dst [16]byte, limit int) ([]AssocRecord, error) {
	lo := prefix.AssocRevSortedPrefix(r.scope, dst)
	it, err := r.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []AssocRecord
	for it.First(); it.Valid(); it.Next() {
		_, dID, _, _, sID, err := prefix.ParseAssocRevSortedKey(it.Key())
		if err != nil {
			continue
		}
		edge, err := codec.DecodeAssocEdge(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out = append(out, AssocRecord{SourceID: sID, TargetID: dID, Edge: edge})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (r *viewRelations) GetRankingNeighbors(id [16]byte, limit int) ([]AssocRecord, error) {
	fwd, err := r.GetForward(id, 0)
	if err != nil {
		return nil, err
	}
	revAll, err := r.GetReverse(id, 0)
	if err != nil {
		return nil, err
	}
	var rev []AssocRecord
	for _, rec := range revAll {
		if rec.Edge.RelType.BidirectionalForRanking() {
			rev = append(rev, AssocRecord{
				SourceID: id,
				TargetID: rec.SourceID,
				Edge:     rec.Edge,
			})
		}
	}

	seen := make(map[[16]byte]bool)
	var merged []AssocRecord
	i, j := 0, 0
	for i < len(fwd) || j < len(rev) {
		var pick AssocRecord
		switch {
		case j >= len(rev):
			pick = fwd[i]
			i++
		case i >= len(fwd):
			pick = rev[j]
			j++
		case fwd[i].Edge.Weight >= rev[j].Edge.Weight:
			pick = fwd[i]
			i++
		default:
			pick = rev[j]
			j++
		}
		if seen[pick.TargetID] {
			continue
		}
		seen[pick.TargetID] = true
		merged = append(merged, pick)
		if limit > 0 && len(merged) >= limit {
			break
		}
	}
	return merged, nil
}

type viewKeywords pinnedView

func (k *viewKeywords) Search(query string, topK int) ([]ScoredID, error) {
	live, _, err := searchFTS(k.root.snap, k.scope, query, topK, func(id [16]byte) (bool, error) {
		v := (*pinnedView)(k)
		retired, err := v.isRetiredByID(id)
		if err != nil || !retired {
			return false, err
		}
		h, ok, err := v.Memories().GetHeader(id)
		if err != nil || !ok {
			return true, err
		}
		return !h.CarriesSupersessionSignature(), nil
	}, 0)
	return live, err
}
func (k *viewKeywords) SearchIncludingArchived(query string, topK int) ([]ScoredID, error) {
	live, _, err := searchFTS(k.root.snap, k.scope, query, topK, nil, 0)
	return live, err
}

func (k *viewKeywords) SearchLive(query string, topK int, shadowBudget int) ([]ScoredID, []ScoredID, error) {
	return searchFTS(k.root.snap, k.scope, query, topK, (*pinnedView)(k).isRetiredByID, shadowBudget)
}

func (k *viewKeywords) Stats() (codec.FTSStats, error) {
	raw, closer, err := k.root.snap.Get(prefix.FTSStatsKey(k.scope))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.FTSStats{}, nil
	}
	if err != nil {
		return codec.FTSStats{}, err
	}
	st, decErr := codec.DecodeFTSStats(raw)
	closer.Close()
	return st, decErr
}

func (k *viewKeywords) TermDF(term string) (uint64, bool, error) {
	tokens := tokenizeFTS(term)
	lookup := term
	if len(tokens) > 0 {
		lookup = tokens[0]
	}
	raw, closer, err := k.root.snap.Get(prefix.FTSTermDFKey(k.scope, lookup))
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	df, decErr := codec.DecodeFTSTermDF(raw)
	closer.Close()
	return df, decErr == nil, decErr
}

func (k *viewKeywords) DocLedger(id [16]byte) (codec.FTSDocLedger, bool, error) {
	raw, closer, err := k.root.snap.Get(prefix.FTSDocLedgerKey(k.scope, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.FTSDocLedger{}, false, nil
	}
	if err != nil {
		return codec.FTSDocLedger{}, false, err
	}
	l, decErr := codec.DecodeFTSDocLedger(raw)
	closer.Close()
	return l, decErr == nil, decErr
}

type viewVectors pinnedView

func (v *viewVectors) GetSpaceSpec(spaceID [32]byte) (codec.SpaceSpec, bool, error) {
	raw, closer, err := v.root.snap.Get(prefix.SpaceSpecKey(v.scope, spaceID))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.SpaceSpec{}, false, nil
	}
	if err != nil {
		return codec.SpaceSpec{}, false, err
	}
	spec, decErr := codec.DecodeSpaceSpec(raw)
	closer.Close()
	return spec, decErr == nil, decErr
}

func (v *viewVectors) GetVector(spaceID [32]byte, id [16]byte) (codec.Vector, bool, error) {
	raw, closer, err := v.root.snap.Get(prefix.VectorKey(v.scope, spaceID, id))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.Vector{}, false, nil
	}
	if err != nil {
		return codec.Vector{}, false, err
	}
	vec, decErr := codec.DecodeVector(raw)
	closer.Close()
	return vec, decErr == nil, decErr
}

func (v *viewVectors) ExactSearch(spaceID [32]byte, query []float32, topK int, shadowBudget int, filterRetired bool) ([]ScoredID, []ScoredID, error) {
	if len(query) == 0 || len(query) > 65535 {
		return nil, nil, codec.ErrInvalidVector
	}
	if spec, found, err := v.GetSpaceSpec(spaceID); err != nil {
		return nil, nil, err
	} else if found && int(spec.Dim) != len(query) {
		return nil, nil, ErrDimensionMismatch
	}
	qNorm, err := normalizeFloat32(query)
	if err != nil {
		return nil, nil, err
	}

	lo := prefix.VectorSpacePrefix(v.scope, spaceID)
	it, err := v.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, nil, err
	}

	type scoredCandidate struct {
		scored  ScoredID
		retired bool
	}
	var candidates []scoredCandidate
	for it.First(); it.Valid(); it.Next() {
		_, _, id, parseErr := prefix.ParseVectorKey(it.Key())
		if parseErr != nil {
			continue
		}
		vec, decErr := codec.DecodeVector(it.Value())
		if decErr != nil {
			_ = it.Close()
			return nil, nil, decErr
		}
		if int(vec.Dim) != len(qNorm) {
			_ = it.Close()
			return nil, nil, ErrDimensionMismatch
		}
		hdr, found, hdrErr := (*viewMemories)(v).GetHeader(id)
		if hdrErr != nil {
			_ = it.Close()
			return nil, nil, hdrErr
		}
		if !found || vec.InputRev != hdr.InputRev {
			continue
		}
		f32 := vec.ToFloat32()
		sim, ok := cosineWithNormalizedQuery(qNorm, f32)
		if !ok {
			continue
		}
		candidates = append(candidates, scoredCandidate{
			scored:  ScoredID{ID: id, Score: sim},
			retired: (*pinnedView)(v).isRetiredByOrdinal(hdr.DenseOrdinal),
		})
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, nil, iterErr
	}
	if closeErr != nil {
		return nil, nil, closeErr
	}

	if !filterRetired {
		out := make([]ScoredID, len(candidates))
		for i, c := range candidates {
			out[i] = c.scored
		}
		sortScoredIDs(out)
		if topK > 0 && len(out) > topK {
			out = out[:topK]
		}
		return out, nil, nil
	}

	scoredAll := make([]ScoredID, len(candidates))
	retiredMap := make(map[[16]byte]bool, len(candidates))
	for i, c := range candidates {
		scoredAll[i] = c.scored
		retiredMap[c.scored.ID] = c.retired
	}
	sortScoredIDs(scoredAll)

	var live, shadows []ScoredID
	for _, r := range scoredAll {
		if retiredMap[r.ID] {
			if len(shadows) < shadowBudget {
				shadows = append(shadows, r)
			}
			continue
		}
		if topK > 0 && len(live) >= topK {
			if len(shadows) >= shadowBudget {
				break
			}
			continue
		}
		live = append(live, r)
	}
	return live, shadows, nil
}

func (v *viewVectors) ListChangedDeltas(spaceID [32]byte) ([]VectorDeltaRecord, error) {
	lo := prefix.ChangedVectorDeltaSpacePrefix(v.scope, spaceID)
	it, err := v.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []VectorDeltaRecord
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) != 50+prefix.Hash32Len+prefix.ID16Len {
			continue
		}
		var id [16]byte
		copy(id[:], k[82:98])
		d, err := codec.DecodeChangedVectorDelta(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out = append(out, VectorDeltaRecord{ID: id, VectorSeq: d.VectorSeq, Op: d.Op})
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (v *viewVectors) ScanOrderedDeltas(spaceID [32]byte, afterVecSeq uint64) ([]VectorDeltaRecord, error) {
	lo := prefix.OrderedVectorDeltaSpacePrefix(v.scope, spaceID)
	after := prefix.OrderedVectorDeltaKey(v.scope, spaceID, afterVecSeq, [16]byte{})
	start := prefix.PrefixUpperBound(after[:len(after)-prefix.ID16Len])
	it, err := v.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: start,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []VectorDeltaRecord
	for it.First(); it.Valid(); it.Next() {
		_, _, seq, id, err := prefix.ParseOrderedVectorDeltaKey(it.Key())
		if err != nil || seq <= afterVecSeq {
			continue
		}
		op, err := codec.DecodeOrderedVectorDelta(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out = append(out, VectorDeltaRecord{ID: id, VectorSeq: seq, Op: op})
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

type viewEntities pinnedView

func (e *viewEntities) GetEntity(name string) (codec.EntityRecord, bool, error) {
	norm := normalizeEntityName(name)
	raw, closer, err := e.root.snap.Get(prefix.EntityKey(e.scope, norm))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.EntityRecord{}, false, nil
	}
	if err != nil {
		return codec.EntityRecord{}, false, err
	}
	rec, decErr := codec.DecodeEntityRecord(raw)
	closer.Close()
	return rec, decErr == nil, decErr
}

func (e *viewEntities) ListMentions(id [16]byte) ([]string, error) {
	lo := prefix.EntityMentionEngramPrefix(e.scope, id)
	it, err := e.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []string
	for it.First(); it.Valid(); it.Next() {
		_, _, name, err := prefix.ParseEntityMentionKey(it.Key())
		if err != nil {
			continue
		}
		out = append(out, name)
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (e *viewEntities) ListRelationships(id [16]byte) ([]codec.RelationshipRecord, error) {
	lo := prefix.RelationshipEngramPrefix(e.scope, id)
	it, err := e.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	var out []codec.RelationshipRecord
	for it.First(); it.Valid(); it.Next() {
		rec, err := codec.DecodeRelationshipRecord(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out = append(out, rec)
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func (e *viewEntities) ListCoOccurrences(entity string) ([]CoOccurrencePair, error) {
	norm := normalizeEntityName(entity)
	rng := prefix.VaultKindRange(prefix.VaultAuthoritative, e.scope, prefix.KindAuthCoOccurrence)
	it, err := e.root.snap.NewIter(&pebble.IterOptions{
		LowerBound: rng.Lower,
		UpperBound: rng.Upper,
	})
	if err != nil {
		return nil, err
	}
	var out []CoOccurrencePair
	for it.First(); it.Valid(); it.Next() {
		_, a, b, err := prefix.ParseCoOccurrenceKey(it.Key())
		if err != nil {
			continue
		}
		var partner string
		switch {
		case a == norm:
			partner = b
		case b == norm:
			partner = a
		default:
			continue
		}
		rec, err := codec.DecodeCoOccurrence(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out = append(out, CoOccurrencePair{Partner: partner, Record: rec})
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Record.Count != out[j].Record.Count {
			return out[i].Record.Count > out[j].Record.Count
		}
		return out[i].Partner < out[j].Partner
	})
	return out, nil
}

func (e *viewEntities) ListLiveCoOccurrences(entity string) ([]CoOccurrencePair, error) {
	all, err := e.ListCoOccurrences(entity)
	if err != nil || len(all) == 0 {
		return all, err
	}
	entries, err := e.Timeline(entity, 501)
	if err != nil {
		return nil, err
	}
	if len(entries) > 500 {
		return all, nil
	}
	livePartners := make(map[string]bool)
	for _, entry := range entries {
		mentions, err := e.ListMentions(entry.ID)
		if err != nil {
			return all, nil
		}
		for _, m := range mentions {
			livePartners[m] = true
		}
	}
	var filtered []CoOccurrencePair
	for _, p := range all {
		if livePartners[p.Partner] {
			filtered = append(filtered, p)
		}
	}
	return filtered, nil
}

func (e *viewEntities) MentionIDs(name string) ([][16]byte, error) {
	lo := prefix.EntityTimelineRevPrefix(e.scope, normalizeEntityName(name))
	return scanTrailingIDs(e.root.snap, lo, prefix.PrefixUpperBound(lo))
}
func (e *viewEntities) Timeline(entity string, limit int) ([]EntityTimelineEntry, error) {
	return (*pinnedView)(e).timeline(normalizeEntityName(entity), limit, 0, [16]byte{})
}

func scanTrailingIDs(r pebble.Reader, lo, hi []byte) ([][16]byte, error) {
	it, err := r.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: hi,
	})
	if err != nil {
		return nil, err
	}
	var out [][16]byte
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) < len(lo)+prefix.ID16Len {
			continue
		}
		var id [16]byte
		copy(id[:], k[len(k)-prefix.ID16Len:])
		out = append(out, id)
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func normalizeFloat32(v []float32) ([]float32, error) {
	var normSq float64
	for _, f := range v {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil, codec.ErrInvalidVector
		}
		normSq += float64(f) * float64(f)
	}
	if normSq <= 0 || math.IsInf(normSq, 0) || math.IsNaN(normSq) {
		return nil, codec.ErrInvalidVector
	}
	inv := float32(1.0 / math.Sqrt(normSq))
	out := make([]float32, len(v))
	for i, f := range v {
		out[i] = f * inv
	}
	return out, nil
}

func cosineWithNormalizedQuery(qNorm, v []float32) (float64, bool) {
	var dot, normSq float64
	for i := range qNorm {
		fv := float64(v[i])
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return 0, false
		}
		dot += float64(qNorm[i]) * fv
		normSq += fv * fv
	}
	if normSq <= 0 || math.IsInf(normSq, 0) || math.IsNaN(normSq) {
		return 0, false
	}
	return dot / math.Sqrt(normSq), true
}

func SearchKeywordsLive(v View, query string, topK, shadowBudget int, retired func([16]byte) bool) ([]ScoredID, []ScoredID, error) {
	if retired == nil {
		return v.Keywords().SearchLive(query, topK, shadowBudget)
	}
	p, ok := v.(*pinnedView)
	if !ok {
		return nil, nil, ErrInvalidRequest
	}
	return searchFTS(p.root.snap, p.scope, query, topK, func(key [16]byte) (bool, error) {
		if retired(key) {
			return true, nil
		}
		return p.isRetiredByID(key)
	}, shadowBudget)
}

func Retain(v View, observe bool) (View, error) {
	p, ok := v.(*pinnedView)
	if !ok {
		return nil, ErrInvalidRequest
	}
	p.store.pubMu.Lock()
	defer p.store.pubMu.Unlock()
	if p.closed.Load() {
		return nil, ErrStoreClosed
	}
	p.root.refs++
	return &pinnedView{store: p.store, root: p.root, grant: p.grant, scope: p.scope, observe: p.observe || observe}, nil
}

func Metrics(v View) *pebble.Metrics { return v.(*pinnedView).store.db.Metrics() }

func Checkpoint(v View, path string) error { return v.(*pinnedView).store.db.Checkpoint(path) }
