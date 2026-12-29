package storage

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"time"
	"unsafe"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type AssociationKey struct {
	Src, Dst [16]byte
	RelType  codec.RelType
}

func (k AssociationKey) archiveKeys(s prefix.Scope) [][]byte {
	keys := [][]byte{prefix.ArchiveAssocKey(s, k.Src, uint16(k.RelType), k.Dst)}
	if k.RelType.IsSymmetric() && k.Src != k.Dst {
		keys = append(keys, prefix.ArchiveAssocKey(s, k.Dst, uint16(k.RelType), k.Src))
	}
	return keys
}

func takeArchivedEdge(w *cmdScratch, s prefix.Scope, k AssociationKey) (codec.AssocEdge, bool, error) {
	keys := k.archiveKeys(s)
	for _, key := range keys {
		edge, found, err := scratchRow(w, key, codec.DecodeAssocEdge)
		if err != nil {
			return codec.AssocEdge{}, false, err
		}
		if found {
			for _, archive := range keys {
				w.Delete(archive)
			}
			return edge, true, nil
		}
	}
	return codec.AssocEdge{}, false, nil
}

type AssociationCollision struct {
	Source, Target     [16]byte
	Existing, Incoming codec.AssocEdge
}

func (e *AssociationCollision) Error() string {
	return "association weight already used by another relation"
}

type contradictionRevisions map[[16]byte]uint64

func (base contradictionRevisions) reset(incarnations map[[16]byte][16]byte) contradictionRevisions {
	next := make(contradictionRevisions, len(incarnations))
	for vault := range incarnations {
		next[vault] = base[vault] + 1
	}
	return next
}

func (base contradictionRevisions) apply(ops []codec.ReplicationOp, incarnations map[[16]byte][16]byte) contradictionRevisions {
	var next contradictionRevisions
	for _, op := range ops {
		var vault [16]byte
		if op.Kind == codec.ReplOpDeleteRange {
			if len(op.Key) < 1+prefix.ScopeLen || op.Key[0] != prefix.VaultAuthoritative {
				continue
			}
			scope, err := prefix.DecodeScope(op.Key[1 : 1+prefix.ScopeLen])
			if err != nil {
				continue
			}
			vault = scope.VaultID
		} else {
			scope, _, rel, _, err := prefix.ParseAssocEdgeKey(op.Key)
			if err != nil || codec.RelType(rel) != codec.RelContradicts {
				continue
			}
			vault = scope.VaultID
		}
		if next == nil {
			next = maps.Clone(base)
		}
		if _, ok := incarnations[vault]; ok {
			next[vault] = base[vault] + 1
		} else {
			delete(next, vault)
		}
	}
	if next == nil {
		return base
	}
	return next
}

func checkAssociationSlot(w *cmdScratch, s prefix.Scope, src, dst [16]byte, edge codec.AssocEdge) error {
	key := prefix.AssocFwdSortedKey(s, src, edge.Weight, 0, dst)
	lo := key[:len(key)-2-prefix.ID16Len]
	rows, err := w.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return err
	}
	for _, row := range rows {
		_, _, _, rel, target, err := prefix.ParseAssocFwdSortedKey(row.Key)
		if err != nil {
			return err
		}
		if target == dst && codec.RelType(rel) != edge.RelType {
			old, err := codec.DecodeAssocEdge(row.Value)
			if err != nil {
				return err
			}
			return &AssociationCollision{src, dst, old, edge}
		}
	}
	return nil
}

type AssocWeightUpdate struct {
	MatchPair bool
	AssociationKey
	Weight            float32
	CountDelta        uint32
	LastActivatedAtNs int64
}

type AssocUpdateResult struct {
	Updated          int
	CollisionSkips   []int
	MissingEndpoints []int
}

type PreparedUpdateAssocWeights = mutation[[]AssocWeightUpdate]

func PrepareUpdateAssocWeights(updates []AssocWeightUpdate) (*PreparedUpdateAssocWeights, error) {
	if len(updates) == 0 {
		return nil, ErrInvalidRequest
	}
	for _, u := range updates {
		if u.Src == [16]byte{} || u.Dst == [16]byte{} || u.Src == u.Dst || !unitScore(u.Weight) {
			return nil, ErrInvalidRequest
		}
	}
	return newMutation(cmdDomain, slices.Clone(updates), len(updates)*int(unsafe.Sizeof(updates[0])), updateWeights), nil
}

type weightSlot struct {
	src, dst   [16]byte
	complement uint32
}

type weightMoves map[weightSlot]map[codec.RelType]bool

func (moves weightMoves) add(slot weightSlot, rel codec.RelType) {
	if moves[slot] == nil {
		moves[slot] = make(map[codec.RelType]bool)
	}
	moves[slot][rel] = true
}

func stagedWeights(w *cmdScratch, scope prefix.Scope) weightMoves {
	moves := make(weightMoves)
	for k := range w.sets {
		s, src, weight, rel, dst, err := prefix.ParseAssocFwdSortedKey([]byte(k))
		if err == nil && s == scope {
			moves.add(weightSlot{src, dst, weight}, codec.RelType(rel))
		}
	}
	return moves
}

func (moves weightMoves) collides(w *cmdScratch, s prefix.Scope, k AssociationKey, weight float32) (bool, error) {
	slot := weightSlot{k.Src, k.Dst, prefix.WeightComplement(weight)}
	for rel := range moves[slot] {
		if rel != k.RelType {
			return true, nil
		}
	}
	key := prefix.AssocFwdSortedKey(s, k.Src, weight, 0, k.Dst)
	lo := key[:len(key)-2-prefix.ID16Len]
	it, err := w.base.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: prefix.PrefixUpperBound(lo)})
	if err != nil {
		return false, err
	}
	defer it.Close()
	for it.First(); it.Valid(); it.Next() {
		_, _, _, rel, dst, err := prefix.ParseAssocFwdSortedKey(it.Key())
		if err != nil {
			return false, err
		}
		if dst == k.Dst && codec.RelType(rel) != k.RelType {
			if _, deleted := w.deletes[string(it.Key())]; !deleted {
				return true, nil
			}
		}
	}
	return false, it.Error()
}

func (moves weightMoves) write(w *cmdScratch, s prefix.Scope, k AssociationKey, old float32, e codec.AssocEdge) error {
	previous := weightSlot{k.Src, k.Dst, prefix.WeightComplement(old)}
	delete(moves[previous], k.RelType)
	moves.add(weightSlot{k.Src, k.Dst, prefix.WeightComplement(e.Weight)}, k.RelType)
	return writeAssocScratch(w, s, k.Src, k.Dst, e)
}

func preferWeightTarget(candidate, current codec.AssocEdge) bool {
	return max(candidate.LastActivatedAtNs, candidate.CreatedAtNs) > max(current.LastActivatedAtNs, current.CreatedAtNs)
}

func updateWeights(w *cmdScratch, s prefix.Scope, now int64, updates []AssocWeightUpdate) (any, error) {
	var result AssocUpdateResult
	moves := stagedWeights(w, s)
	for i, u := range updates {
		live := true
		for _, id := range [][16]byte{u.Src, u.Dst} {
			_, ok, err := readHeaderScratch(w, s, id)
			if err != nil {
				return nil, err
			}
			if !ok {
				live = false
				break
			}
		}
		if !live {
			result.MissingEndpoints = append(result.MissingEndpoints, i)
			continue
		}
		key := prefix.AssocEdgeKey(s, u.Src, uint16(u.RelType), u.Dst)
		edge, found, err := scratchRow(w, key, codec.DecodeAssocEdge)
		if err != nil {
			return nil, err
		}

		if u.MatchPair && !found {
			lo := prefix.AssocFwdSortedPrefix(s, u.Src)
			rows, err := w.ScanRange(lo, prefix.PrefixUpperBound(lo))
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				_, _, _, _, dst, err := prefix.ParseAssocFwdSortedKey(row.Key)
				if err != nil {
					return nil, err
				}
				if dst == u.Dst {
					candidate, err := codec.DecodeAssocEdge(row.Value)
					if err != nil {
						return nil, err
					}
					if candidate.RelType == codec.RelSupersedes {
						continue
					}
					if !found || preferWeightTarget(candidate, edge) {
						edge = candidate
						u.RelType, found = edge.RelType, true
					}
				}
			}
		}
		collision, err := moves.collides(w, s, u.AssociationKey, u.Weight)
		if err != nil {
			return nil, err
		}
		if collision {
			result.CollisionSkips = append(result.CollisionSkips, i)
			continue
		}
		if !found && u.RelType != codec.RelCoActivated {
			return nil, ErrNotFound
		}
		at := u.LastActivatedAtNs
		if at == 0 {
			at = now
		}
		if !found {
			archived, exists, err := takeArchivedEdge(w, s, u.AssociationKey)
			if err != nil {
				return nil, err
			}
			if exists {
				edge = archived
				edge.TimePresenceMask |= codec.AssocTimeRestored
				edge.RestoredAtNs = at
			} else {
				edge = codec.AssocEdge{RelType: u.RelType, CreatedAtNs: at, TimePresenceMask: codec.AssocTimeCreated, Confidence: 1}
			}
		}
		if edge.TimePresenceMask&codec.AssocTimeLastActivated == 0 || at > edge.LastActivatedAtNs {
			edge.LastActivatedAtNs = at
		}
		edge.TimePresenceMask |= codec.AssocTimeLastActivated
		old := edge.Weight
		edge.Weight = u.Weight
		if found && u.MatchPair && edge.CoActivationCount == 0 {
			edge.CoActivationCount = 1
		}
		edge.CoActivationCount += min(u.CountDelta, math.MaxUint32-edge.CoActivationCount)
		if edge.TimePresenceMask&codec.AssocTimeRestored != 0 && (edge.CoActivationCount >= 3 || u.Weight > edge.PeakWeight*0.375) {
			edge.TimePresenceMask &^= codec.AssocTimeRestored
			edge.RestoredAtNs = 0
		}
		edge.PeakWeight = max(edge.PeakWeight, u.Weight)
		if err := moves.write(w, s, u.AssociationKey, old, edge); err != nil {
			return nil, err
		}
		result.Updated++
	}
	return result, nil
}

type PreparedDeleteAssociation = mutation[AssociationKey]

func PrepareDeleteAssociation(k AssociationKey) (*PreparedDeleteAssociation, error) {
	if k.Src == [16]byte{} || k.Dst == [16]byte{} || k.RelType == codec.RelSupersedes {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, k, 0, func(w *cmdScratch, s prefix.Scope, _ int64, k AssociationKey) (any, error) {
		for _, key := range k.archiveKeys(s) {
			w.Delete(key)
		}
		return nil, deleteAssocScratch(w, s, k.Src, k.RelType, k.Dst)
	}), nil
}

type AssocDecay struct {
	HalfLife         time.Duration
	MinWeight        float32
	ArchiveThreshold float64
	After            AssociationKey
	Limit            int
}

type AssocDecayResult struct {
	Updated, Archived, CollisionSkips int
	Next                              AssociationKey
}

type PreparedDecayAssocWeights = mutation[AssocDecay]

func PrepareDecayAssocWeights(p AssocDecay) (*PreparedDecayAssocWeights, error) {
	if p.HalfLife <= 0 || !unitScore(p.MinWeight) || !(p.ArchiveThreshold >= 0 && p.ArchiveThreshold <= math.MaxFloat64) || p.Limit < 0 {
		return nil, ErrInvalidRequest
	}
	if p.Limit == 0 || p.Limit > 4096 {
		p.Limit = 4096
	}
	return newMutation(cmdDomain, p, 0, decayWeights), nil
}

func decayWeights(w *cmdScratch, s prefix.Scope, now int64, p AssocDecay) (any, error) {
	r := prefix.VaultKindRange(prefix.VaultAuthoritative, s, prefix.KindAuthAssocEdge)
	if p.After != (AssociationKey{}) {
		r.Lower = prefix.PrefixUpperBound(prefix.AssocEdgeKey(s, p.After.Src, uint16(p.After.RelType), p.After.Dst))
	}
	rows, err := w.scanWindow(r.Lower, r.Upper, p.Limit+1)
	if err != nil {
		return nil, err
	}

	var result AssocDecayResult
	moves := stagedWeights(w, s)
	var last AssociationKey
	for _, row := range rows {
		if p.Limit == 0 {
			result.Next = last
			break
		}
		p.Limit--
		_, src, rel, dst, err := prefix.ParseAssocEdgeKey(row.Key)
		if err != nil {
			return nil, err
		}
		last = AssociationKey{src, dst, codec.RelType(rel)}
		if last.RelType == codec.RelSupersedes {
			continue
		}
		e, err := codec.DecodeAssocEdge(row.Value)
		if err != nil {
			return nil, err
		}
		old := e.Weight
		anchor := e.LastActivatedAtNs
		if e.TimePresenceMask&codec.AssocTimeLastActivated == 0 {
			if e.TimePresenceMask&codec.AssocTimeCreated == 0 {
				e.LastActivatedAtNs = now
				e.TimePresenceMask |= codec.AssocTimeLastActivated
				if err := writeAssocScratch(w, s, src, dst, e); err != nil {
					return nil, err
				}
				result.Updated++
				continue
			}
			anchor = e.CreatedAtNs
		}
		elapsed := float64(time.Unix(0, now).Sub(time.Unix(0, anchor)))
		if elapsed <= 0 {
			continue
		}
		peak := max(e.PeakWeight, e.Weight)
		ceiling := float32(float64(peak) * math.Exp2(-elapsed/float64(p.HalfLife)))
		const decayWriteEpsilon = 0.001
		if ceiling >= p.MinWeight && ceiling > float32(p.ArchiveThreshold) && float64(old-ceiling) < decayWriteEpsilon {
			continue
		}
		days := max(1., elapsed/float64(24*time.Hour))
		score := float64(peak) * float64(e.CoActivationCount) / days
		e.PeakWeight = peak
		e.Weight = min(old, max(peak*0.05, ceiling))
		if ceiling < p.MinWeight && p.ArchiveThreshold > 0 && score > p.ArchiveThreshold {
			raw, err := codec.EncodeAssocEdge(e)
			if err != nil {
				return nil, err
			}
			for _, key := range last.archiveKeys(s) {
				w.Set(key, raw)
			}
			if err := deleteAssocScratch(w, s, src, e.RelType, dst); err != nil {
				return nil, err
			}
			result.Archived++
			continue
		}
		if ceiling < p.MinWeight {
			e.Weight = min(old, peak*0.05)
		}
		if e.Weight >= old {
			continue
		}
		collision, err := moves.collides(w, s, last, e.Weight)
		if err != nil {
			return nil, err
		}
		if collision {
			result.CollisionSkips++
			continue
		}
		if err := moves.write(w, s, last, old, e); err != nil {
			return nil, err
		}
		result.Updated++
	}
	return result, nil
}

func deleteArchivedAssociationsScratch(w *cmdScratch, s prefix.Scope, id [16]byte) error {
	r := prefix.VaultKindRange(prefix.VaultAuthoritative, s, prefix.KindAuthArchiveAssoc)
	rows, err := w.ScanRange(r.Lower, r.Upper)
	if err != nil {
		return err
	}

	for _, row := range rows {
		_, src, _, dst, err := prefix.ParseArchiveAssocKey(row.Key)
		if err != nil {
			return err
		}
		if src == id || dst == id {
			w.Delete(row.Key)
		}
	}
	return nil
}

type restoreEdges struct {
	src   [16]byte
	limit int
}
type PreparedRestoreArchivedEdges = mutation[restoreEdges]

func PrepareRestoreArchivedEdges(src [16]byte, limit int) (*PreparedRestoreArchivedEdges, error) {
	if src == [16]byte{} {
		return nil, ErrInvalidRequest
	}
	if limit <= 0 || limit > 10 {
		limit = 10
	}
	return newMutation(cmdDomain, restoreEdges{src, limit}, 0, restoreArchivedEdges), nil
}
func restoreArchivedEdges(w *cmdScratch, s prefix.Scope, now int64, req restoreEdges) (any, error) {
	lo := prefix.ArchiveAssocKey(s, req.src, 0, [16]byte{})
	lo = lo[:len(lo)-18]
	rows, err := w.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return nil, err
	}
	type candidate struct {
		key   AssociationKey
		edge  codec.AssocEdge
		score float64
	}
	var options []candidate
	for _, row := range rows {
		_, src, rel, dst, err := prefix.ParseArchiveAssocKey(row.Key)
		if err != nil {
			return nil, err
		}
		if codec.RelType(rel) == codec.RelSupersedes {
			continue
		}
		e, err := codec.DecodeAssocEdge(row.Value)
		if err != nil {
			return nil, err
		}
		days := max(1., time.Unix(0, now).Sub(time.Unix(0, e.LastActivatedAtNs)).Hours()/24)
		options = append(options, candidate{AssociationKey{src, dst, e.RelType}, e, float64(e.PeakWeight) * float64(e.CoActivationCount) / days})
	}
	slices.SortStableFunc(options, func(a, b candidate) int { return cmp.Compare(b.score, a.score) })
	var restored [][16]byte
	moves := stagedWeights(w, s)
	for _, opt := range options {
		if len(restored) >= req.limit {
			break
		}
		k, e := opt.key, opt.edge
		if _, found, err := readHeaderScratch(w, s, k.Dst); err != nil {
			return nil, err
		} else if !found {
			continue
		}
		if _, found, err := w.Get(prefix.AssocEdgeKey(s, k.Src, uint16(k.RelType), k.Dst)); err != nil {
			return nil, err
		} else if found {
			continue
		}
		e.Weight = e.PeakWeight * 0.25
		collision, err := moves.collides(w, s, k, e.Weight)
		if err != nil {
			return nil, err
		}
		if collision {
			continue
		}
		e.TimePresenceMask |= codec.AssocTimeRestored
		e.RestoredAtNs = now
		if err := moves.write(w, s, k, 0, e); err != nil {
			return nil, err
		}
		for _, key := range k.archiveKeys(s) {
			w.Delete(key)
		}
		restored = append(restored, k.Dst)
	}
	return restored, nil
}

func HasArchivedEdges(v View, src [16]byte) (bool, error) {
	p, ok := v.(*pinnedView)
	if !ok {
		return false, ErrInvalidRequest
	}
	lo := prefix.ArchiveAssocKey(p.scope, src, 0, [16]byte{})
	lo = lo[:len(lo)-2-prefix.ID16Len]
	found := false
	err := scanView(p, lo, prefix.PrefixUpperBound(lo), false, func(_, _ []byte) (bool, error) { found = true; return true, nil })
	return found, err
}
