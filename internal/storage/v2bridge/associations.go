package v2bridge

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *Store) WriteAssociation(ctx context.Context, ws [8]byte, src, dst id, a *storage.Association) error {
	if a == nil {
		return v2.ErrInvalidRequest
	}
	p, err := v2.PrepareAssociation(src, dst, archiveEdge(*a), s.clock)
	return s.write(ctx, ws, p, err)
}

func (b *StoreBatch) WriteAssociation(ctx context.Context, ws [8]byte, src, dst id, a *storage.Association) error {
	if a == nil {
		return b.add(ctx, ws, nil, v2.ErrInvalidRequest)
	}
	p, err := v2.PrepareAssociation(src, dst, archiveEdge(*a), b.s.clock)
	return b.add(ctx, ws, p, err)
}

func edges(rows []v2.AssocRecord, reverse bool) []storage.Association {
	out := make([]storage.Association, len(rows))
	for i, r := range rows {
		target := r.TargetID
		if reverse {
			target = r.SourceID
		}
		e := r.Edge
		out[i] = storage.Association{TargetID: target, RelType: storage.RelType(e.RelType), Weight: e.Weight, PeakWeight: e.PeakWeight, Confidence: e.Confidence, CoActivationCount: e.CoActivationCount, CreatedAt: timestamp(e.CreatedAtNs, e.TimePresenceMask&codec.AssocTimeCreated != 0), LastActivated: int32(e.LastActivatedAtNs / 1e9), RestoredAt: int32(e.RestoredAtNs / 1e9)}
	}
	return out
}

func (s *Store) GetAssociations(ctx context.Context, ws [8]byte, keys []id, limit int) (map[id][]storage.Association, error) {
	return s.GetAssociationsFiltered(ctx, ws, keys, limit, nil)
}

func (s *Store) GetAssociationsFiltered(ctx context.Context, ws [8]byte, keys []id, limit int, allowed map[storage.RelType]struct{}) (map[id][]storage.Association, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	out := make(map[id][]storage.Association, len(keys))
	n := limit
	if len(allowed) > 0 {
		n = 0
	}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rows, err := v.Relations().GetForward(k, n)
		if err != nil {
			return nil, err
		}
		if len(allowed) > 0 {
			rows = slices.DeleteFunc(rows, func(r v2.AssocRecord) bool { _, ok := allowed[storage.RelType(r.Edge.RelType)]; return !ok })
		}
		out[k] = edges(take(rows, limit), false)
	}
	return out, nil
}

func (s *Store) GetReverseAssociations(ctx context.Context, ws [8]byte, key id, limit int) ([]storage.Association, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	rows, err := v.GetReverseAssociations(key, limit)
	return edges(rows, true), err
}

func (s *Store) GetRankingNeighbors(ctx context.Context, ws [8]byte, keys []id, limit int) (map[id][]storage.Association, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	out := make(map[id][]storage.Association, len(keys))
	for _, k := range keys {
		rows, err := v.Relations().GetRankingNeighbors(k, limit)
		if err != nil {
			return nil, err
		}
		out[k] = edges(rows, false)
	}
	return out, nil
}

func (s *Store) GetConceptAssociations(ctx context.Context, ws [8]byte, key id, limit int) ([]id, error) {
	rows, err := s.GetAssociations(ctx, ws, []id{key}, limit)
	if err != nil {
		return nil, err
	}
	var out []id
	for _, e := range rows[key] {
		out = append(out, e.TargetID)
	}
	return out, nil
}

func incoming(v v2.View, key id, rel codec.RelType) ([]id, error) {
	rows, err := v.Relations().GetReverse(key, 0)
	if err != nil {
		return nil, err
	}
	var out []id
	for _, r := range rows {
		if r.Edge.RelType == rel {
			out = append(out, r.SourceID)
		}
	}
	return out, nil
}

func (s *Store) GetChildrenByParent(ctx context.Context, ws [8]byte, key id) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return incoming(v, key, codec.RelIsPartOf)
}

func (s *Store) SupersedersOf(ctx context.Context, ws [8]byte, key id) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return incoming(v, key, codec.RelSupersedes)
}

func (s *Store) InSupersessionChain(ctx context.Context, ws [8]byte, key id) (bool, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return false, emptyVaultError(err)
	}
	defer v.Close()
	_, ok, err := v.Lineage().GetMember(key)
	return ok, err
}

func (s *Store) ForkKeepDescendants(ctx context.Context, ws [8]byte, root, keep id) ([]id, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	defer v.Close()
	return descendants(ctx, v, root, keep)
}

func descendants(ctx context.Context, v v2.View, root, keep id) ([]id, error) {
	seen := map[id]bool{root: true}
	var out []id
	for k := keep; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seen[k] {
			return nil, storage.ErrForkChanged
		}
		seen[k] = true
		next, err := incoming(v, k, codec.RelSupersedes)
		if err != nil {
			return nil, err
		}
		if len(next) == 0 {
			return out, nil
		}
		if len(next) != 1 {
			return nil, storage.ErrForkChanged
		}
		k = next[0]
		out = append(out, k)
	}
}

func (s *Store) ResolveFork(ctx context.Context, ws [8]byte, req storage.ForkResolution) error {
	unlock := s.lockEngrams(req.Targets())
	defer unlock()
	v, err := s.Pin(ctx, ws)
	if errors.Is(err, v2.ErrVaultNotFound) {
		return storage.ErrForkChanged
	}
	if err != nil {
		return err
	}
	defer v.Close()
	if _, exists, err := v.Memories().GetHeader(req.Root); err != nil {
		return err
	} else if !exists {
		return storage.ErrNotFound
	}
	member, ok, err := v.Lineage().GetMember(req.Root)
	if err != nil {
		return err
	}
	if !ok {
		return storage.ErrForkChanged
	}
	conflict, ok, err := v.Lineage().GetConflict(member.LineageID)
	if err != nil {
		return err
	}
	if !ok || conflict.ForkPointID != req.Root || !slices.Contains(conflict.BranchIDs, [16]byte(req.Keep)) {
		return storage.ErrForkChanged
	}
	keep, err := descendants(ctx, v, req.Root, req.Keep)
	if err != nil {
		return err
	}
	if !slices.Equal(req.KeepDescendants, keep) {
		return storage.ErrForkChanged
	}
	now := s.clock.NowUnixNano()
	for i, key := range append([]id{req.Keep}, keep...) {
		h, exists, err := v.Memories().GetHeader(key)
		if err != nil {
			return err
		}
		tip := i == len(keep)
		if !exists || h.State == codec.StateArchived || tip && h.IsExpired(now) {
			return storage.ErrForkChanged
		}
		if h.State == codec.StateSoftDeleted && (tip || !h.HasValidUntil()) {
			return storage.ErrForkChanged
		}
	}
	head, ok, err := v.Lineage().GetHead(member.LineageID)
	if err != nil {
		return err
	}
	if !ok {
		return storage.ErrForkChanged
	}
	r := lineage.ResolveForkRequest{LineageID: member.LineageID, ExpectedRev: head.HeadRev, KeepBranchID: req.Keep, Action: lineage.ResolveForkUnlink}
	if req.Retire {
		r.Action = lineage.ResolveForkRetireOther
	}
	expected := make(map[id]bool)
	for _, branch := range conflict.BranchIDs {
		if branch == req.Keep {
			continue
		}
		expected[branch] = true
		if !req.Retire {
			r.WithdrawDecls = append(r.WithdrawDecls, lineage.DeclKey{PredID: req.Root, SuccID: branch})
			continue
		}
		r.RetireBranchIDs = append(r.RetireBranchIDs, branch)
		children, err := descendants(ctx, v, req.Root, branch)
		if err != nil {
			return err
		}
		for _, child := range children {
			expected[child] = true
		}
	}
	if expected[req.Keep] || len(expected) != len(req.Rivals) {
		return storage.ErrForkChanged
	}
	for _, child := range keep {
		if expected[child] {
			return storage.ErrForkChanged
		}
	}
	for _, key := range req.Rivals {
		if !expected[key] {
			return storage.ErrForkChanged
		}
		delete(expected, key)
	}
	p, err := v2.PrepareResolveFork(r, s.clock)
	if err != nil {
		return err
	}
	_, err = s.SubmitPinned(ctx, v.Stamp(), p)
	for _, changed := range []error{
		lineage.ErrRevisionMismatch, lineage.ErrInvalidRequest, lineage.ErrTargetNotFound,
		lineage.ErrLineageConflicted, lineage.ErrMissingRetireConsent, lineage.ErrCycleDetected,
		lineage.ErrIdentityConflict, v2.ErrConflict, v2.ErrIncarnationMismatch, v2.ErrVaultNotFound,
	} {
		if errors.Is(err, changed) {
			return errors.Join(storage.ErrForkChanged, err)
		}
	}
	return err
}

func (s *Store) GetAssocWeight(ctx context.Context, ws [8]byte, a, b id) (float32, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return 0, emptyVaultError(err)
	}
	defer v.Close()
	edge, found, err := v.Relations().GetEdge(a, codec.RelCoActivated, b)
	if err != nil || found {
		return edge.Weight, err
	}
	rows, err := v.Relations().GetForward(a, 0)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if row.TargetID == b {
			return row.Edge.Weight, nil
		}
	}
	return 0, nil
}

func (s *Store) UpdateAssocWeight(ctx context.Context, ws [8]byte, a, b id, weight float32, delta uint32) error {
	return s.updateWeights(ctx, []storage.AssocWeightUpdate{{WS: ws, Src: a, Dst: b, Weight: weight, CountDelta: delta}}, true)
}

func (s *Store) UpdateAssocWeightBatch(ctx context.Context, updates []storage.AssocWeightUpdate) error {
	return s.updateWeights(ctx, updates, false)
}

func (s *Store) updateWeights(ctx context.Context, updates []storage.AssocWeightUpdate, matchPair bool) error {
	groups := make(map[[8]byte][]int)
	for i, u := range updates {
		groups[u.WS] = append(groups[u.WS], i)
	}
	skipped := &storage.AssocBatchSkipError{}
	for ws, indices := range groups {
		rows := make([]v2.AssocWeightUpdate, len(indices))
		for j, i := range indices {
			u := updates[i]
			rows[j] = v2.AssocWeightUpdate{MatchPair: matchPair || u.CountDelta > 0, AssociationKey: v2.AssociationKey{Src: u.Src, Dst: u.Dst, RelType: codec.RelCoActivated}, Weight: u.Weight, CountDelta: u.CountDelta, LastActivatedAtNs: int64(u.LastActivatedAt) * 1e9}
		}
		p, err := v2.PrepareUpdateAssocWeights(rows)
		r, err := submit[v2.AssocUpdateResult](s, ctx, ws, p, err)
		if err != nil {
			for _, i := range indices {
				skipped.Skipped = append(skipped.Skipped, i)
				skipped.Errs = append(skipped.Errs, err)
			}
			continue
		}
		skipped.Applied += r.Updated
		for _, j := range r.CollisionSkips {
			skipped.Skipped = append(skipped.Skipped, indices[j])
			skipped.Errs = append(skipped.Errs, storage.ErrAssocRelTypeCollision)
		}
		for _, j := range r.MissingEndpoints {
			skipped.Skipped = append(skipped.Skipped, indices[j])
			skipped.Errs = append(skipped.Errs, storage.ErrDanglingEndpoint)
		}
	}
	if len(skipped.Skipped) > 0 {
		return skipped
	}
	return nil
}

func (s *Store) DecayAssocWeights(ctx context.Context, ws [8]byte, halfLife time.Duration, minWeight float32, threshold float64) (int, error) {
	params := v2.AssocDecay{HalfLife: halfLife, MinWeight: minWeight, ArchiveThreshold: threshold}
	removed := 0
	for {
		p, err := v2.PrepareDecayAssocWeights(params)
		r, err := submit[v2.AssocDecayResult](s, ctx, ws, p, err)
		if err != nil {
			return removed, err
		}
		removed += r.Archived
		if r.Next == (v2.AssociationKey{}) {
			return removed, nil
		}
		params.After = r.Next
	}
}

func (s *Store) ArchiveBloomMayContain(src [16]byte) bool {
	ctx := context.Background()
	names, err := s.list(ctx)
	if err != nil {
		return true
	}
	for _, name := range names {
		v, err := s.Pin(ctx, s.VaultPrefix(name))
		if err != nil {
			return true
		}
		found, err := v2.HasArchivedEdges(v, src)
		v.Close()
		if err != nil || found {
			return true
		}
	}
	return false
}

func (s *Store) RestoreArchivedEdges(ctx context.Context, ws [8]byte, src [16]byte, limit int) ([][16]byte, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return nil, emptyVaultError(err)
	}
	stamp := v.Stamp()
	found, err := v2.HasArchivedEdges(v, src)
	v.Close()
	if err != nil || !found {
		return nil, err
	}
	p, err := v2.PrepareRestoreArchivedEdges(src, limit)
	if err != nil {
		return nil, err
	}
	c, err := s.SubmitPinned(ctx, stamp, p)
	if err != nil {
		return nil, err
	}
	return c.Result.([][16]byte), nil
}

func (s *Store) RestoreArchivedEdgesTransitive(ctx context.Context, ws [8]byte, src id, direct, transitive int) ([]id, error) {
	restore := func(k id, limit int) ([]id, error) {
		return ids(s.RestoreArchivedEdges(ctx, ws, k, limit))
	}
	out, err := restore(src, direct)
	if err != nil {
		return nil, err
	}
	for _, k := range out {
		more, err := restore(k, transitive)
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	return out, nil
}

func (s *Store) DeclaredContradictions(ctx context.Context, ws [8]byte, limit int) (storage.DeclaredContradictionScan, error) {
	out := storage.DeclaredContradictionScan{Complete: true}
	if limit <= 0 {
		limit = storage.DefaultDeclaredContradictionScanCap
	}
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return out, emptyVaultError(err)
	}
	defer v.Close()
	keys, err := allIDs(v)
	if err != nil {
		return out, err
	}
	seen := map[[2]id]int{}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		rows, err := v.Relations().GetForward(k, limit-out.Scanned+1)
		if err != nil {
			return out, err
		}
		for _, row := range rows {
			if out.Scanned == limit {
				out.Complete = false
				return out, nil
			}
			out.Scanned++
			if row.Edge.RelType != codec.RelContradicts {
				continue
			}
			a, b := id(row.SourceID), id(row.TargetID)
			if storage.CompareULIDs(a, b) > 0 {
				a, b = b, a
			}
			pair := [2]id{a, b}
			at := timestamp(row.Edge.CreatedAtNs, row.Edge.TimePresenceMask&codec.AssocTimeCreated != 0)
			if i, ok := seen[pair]; ok {
				if !at.IsZero() && (out.Records[i].DeclaredAt.IsZero() || at.Before(out.Records[i].DeclaredAt)) {
					out.Records[i].DeclaredAt = at
				}
				continue
			}
			seen[pair] = len(out.Records)
			out.Records = append(out.Records, storage.ContradictionRecord{A: a, B: b, DeclaredAt: at})
		}
	}
	return out, nil
}

func (s *Store) InferAssociation(ctx context.Context, ws [8]byte, src, dst id, weight float32, dry bool) (bool, error) {
	unlock := s.LockEngram(src)
	defer unlock()
	rows, err := s.GetAssociations(ctx, ws, []id{src}, 0)
	if err != nil {
		return false, err
	}
	for _, row := range rows[src] {
		if row.TargetID == dst {
			return false, nil
		}
	}
	if dry {
		return true, nil
	}
	err = s.WriteAssociation(ctx, ws, src, dst, &storage.Association{TargetID: dst, Weight: weight, Confidence: 1})
	return err == nil, err
}
