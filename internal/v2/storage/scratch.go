package storage

import (
	"bytes"
	"errors"
	"sort"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type retiredPageKey struct {
	Scope prefix.Scope
	Page  uint64
}

type cmdScratch struct {
	base              *pebble.Batch
	sets              map[string][]byte
	deletes           map[string]struct{}
	deleteRanges      []prefix.KeyRange
	ops               []codec.ReplicationOp
	dirtyRetiredPages map[retiredPageKey]*codec.RetiredBitmapPage
	clearedScopes     map[prefix.Scope]bool
	newIncarnations   map[[16]byte][16]byte
	vaultNames        map[string][16]byte
}

func newCmdScratch(base *pebble.Batch) *cmdScratch {
	return &cmdScratch{
		base:              base,
		sets:              make(map[string][]byte),
		deletes:           make(map[string]struct{}),
		dirtyRetiredPages: make(map[retiredPageKey]*codec.RetiredBitmapPage),
		clearedScopes:     make(map[prefix.Scope]bool),
		newIncarnations:   make(map[[16]byte][16]byte),
		vaultNames:        make(map[string][16]byte),
	}
}

func (s *cmdScratch) Set(key, val []byte) {
	kCopy := append([]byte(nil), key...)
	vCopy := append([]byte(nil), val...)
	ks := string(kCopy)
	s.sets[ks] = vCopy
	delete(s.deletes, ks)
	s.ops = append(s.ops, codec.ReplicationOp{
		Kind:  codec.ReplOpSet,
		Key:   kCopy,
		Value: vCopy,
	})
}

func (s *cmdScratch) Delete(key []byte) {
	kCopy := append([]byte(nil), key...)
	ks := string(kCopy)
	delete(s.sets, ks)
	s.deletes[ks] = struct{}{}
	s.ops = append(s.ops, codec.ReplicationOp{
		Kind: codec.ReplOpDelete,
		Key:  kCopy,
	})
}

func (s *cmdScratch) DeleteRange(lower, upper []byte) {
	lo := append([]byte(nil), lower...)
	hi := append([]byte(nil), upper...)
	s.deleteRanges = append(s.deleteRanges, prefix.KeyRange{Lower: lo, Upper: hi})
	for ks := range s.sets {
		kb := []byte(ks)
		if bytes.Compare(kb, lo) >= 0 && (len(hi) == 0 || bytes.Compare(kb, hi) < 0) {
			delete(s.sets, ks)
		}
	}
	s.ops = append(s.ops, codec.ReplicationOp{
		Kind:   codec.ReplOpDeleteRange,
		Key:    lo,
		EndKey: hi,
	})
}

func (s *cmdScratch) inDeletedRange(key []byte) bool {
	for _, r := range s.deleteRanges {
		if bytes.Compare(key, r.Lower) >= 0 && (len(r.Upper) == 0 || bytes.Compare(key, r.Upper) < 0) {
			return true
		}
	}
	return false
}

func (s *cmdScratch) Get(key []byte) ([]byte, bool, error) {
	ks := string(key)
	if v, ok := s.sets[ks]; ok {
		out := make([]byte, len(v))
		copy(out, v)
		return out, true, nil
	}
	if _, del := s.deletes[ks]; del {
		return nil, false, nil
	}
	if s.inDeletedRange(key) {
		return nil, false, nil
	}
	v, closer, err := s.base.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, len(v))
	copy(out, v)
	if err := closer.Close(); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func (s *cmdScratch) ScanRange(lower, upper []byte) ([]KV, error) {
	merged := make(map[string][]byte)
	it, err := s.base.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	if err != nil {
		return nil, err
	}
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if s.inDeletedRange(k) {
			continue
		}
		ks := string(k)
		if _, del := s.deletes[ks]; del {
			continue
		}
		vCopy := make([]byte, len(it.Value()))
		copy(vCopy, it.Value())
		merged[ks] = vCopy
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	for ks, v := range s.sets {
		kb := []byte(ks)
		if bytes.Compare(kb, lower) >= 0 && (len(upper) == 0 || bytes.Compare(kb, upper) < 0) {
			vCopy := make([]byte, len(v))
			copy(vCopy, v)
			merged[ks] = vCopy
		}
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]KV, len(keys))
	for i, k := range keys {
		out[i] = KV{Key: []byte(k), Value: merged[k]}
	}
	return out, nil
}

func (s *cmdScratch) FlushTo(batch *pebble.Batch) ([]codec.ReplicationOp, error) {
	var replOps []codec.ReplicationOp
	for _, op := range s.ops {
		switch op.Kind {
		case codec.ReplOpSet:
			if err := batch.Set(op.Key, op.Value, nil); err != nil {
				return nil, err
			}
		case codec.ReplOpDelete:
			if err := batch.Delete(op.Key, nil); err != nil {
				return nil, err
			}
		case codec.ReplOpDeleteRange:
			if err := batch.DeleteRange(op.Key, op.EndKey, nil); err != nil {
				return nil, err
			}
		}
		if prefix.ReplicatedKey(op.Key) {
			replOps = append(replOps, op)
		}
	}
	return replOps, nil
}

type scratchLineageReader struct {
	scratch *cmdScratch
	scope   prefix.Scope
}

func (r *scratchLineageReader) GetLease(id [16]byte) (codec.AdvisoryLease, bool, error) {
	raw, found, err := r.scratch.Get(prefix.AdvisoryLeaseKey(r.scope, id))
	if err != nil || !found {
		return codec.AdvisoryLease{}, found, err
	}
	l, err := codec.DecodeAdvisoryLease(raw)
	return l, true, err
}

func (r *scratchLineageReader) GetHeader(id [16]byte) (*codec.HeaderV2, bool, error) {
	raw, found, err := r.scratch.Get(prefix.HeaderV2Key(r.scope, id))
	if err != nil || !found {
		return nil, found, err
	}
	h, err := codec.DecodeHeaderV2(raw)
	return h, true, err
}

func (r *scratchLineageReader) GetLineageMember(id [16]byte) (*codec.LineageMember, bool, error) {
	raw, found, err := r.scratch.Get(prefix.LineageMemberKey(r.scope, id))
	if err != nil || !found {
		return nil, found, err
	}
	m, err := codec.DecodeLineageMember(raw)
	if err != nil {
		return nil, false, err
	}
	return &m, true, nil
}

func (r *scratchLineageReader) GetLineageHead(lineageID [16]byte) (*codec.LineageHead, bool, error) {
	raw, found, err := r.scratch.Get(prefix.LineageHeadKey(r.scope, lineageID))
	if err != nil || !found {
		return nil, found, err
	}
	h, err := codec.DecodeLineageHead(raw)
	if err != nil {
		return nil, false, err
	}
	return &h, true, nil
}

func (r *scratchLineageReader) GetLineageConflict(lineageID [16]byte) (*codec.LineageConflict, bool, error) {
	raw, found, err := r.scratch.Get(prefix.LineageConflictKey(r.scope, lineageID))
	if err != nil || !found {
		return nil, found, err
	}
	c, err := codec.DecodeLineageConflict(raw)
	if err != nil {
		return nil, false, err
	}
	return &c, true, nil
}

func (r *scratchLineageReader) GetSupersedeDecl(predID, succID [16]byte) (*codec.SupersedeDecl, bool, error) {
	raw, found, err := r.scratch.Get(prefix.SupersedeDeclKey(r.scope, predID, succID))
	if err != nil || !found {
		return nil, found, err
	}
	d, err := codec.DecodeSupersedeDecl(raw)
	if err != nil {
		return nil, false, err
	}
	return &d, true, nil
}

func (r *scratchLineageReader) ListSupersedeDeclsByPred(predID [16]byte) ([]codec.SupersedeDecl, error) {
	lo := prefix.SupersedeDeclPredPrefix(r.scope, predID)
	kvs, err := r.scratch.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return nil, err
	}
	out := make([]codec.SupersedeDecl, 0, len(kvs))
	for _, kv := range kvs {
		d, err := codec.DecodeSupersedeDecl(kv.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

func (r *scratchLineageReader) ListSupersedeDeclsByLineage(lineageID [16]byte) ([]codec.SupersedeDecl, error) {
	rng := prefix.VaultKindRange(prefix.VaultAuthoritative, r.scope, prefix.KindAuthSupersedeDecl)
	kvs, err := r.scratch.ScanRange(rng.Lower, rng.Upper)
	if err != nil {
		return nil, err
	}
	var out []codec.SupersedeDecl
	for _, kv := range kvs {
		d, err := codec.DecodeSupersedeDecl(kv.Value)
		if err != nil {
			return nil, err
		}
		if d.LineageID == lineageID {
			out = append(out, d)
		}
	}
	return out, nil
}

func (r *scratchLineageReader) GetLineagePathEntry(lineageID [16]byte, order uint64, memberID [16]byte) (*codec.LineagePath, bool, error) {
	raw, found, err := r.scratch.Get(prefix.LineagePathKey(r.scope, lineageID, order, memberID))
	if err != nil || !found {
		return nil, found, err
	}
	p, err := codec.DecodeLineagePath(raw)
	if err != nil {
		return nil, false, err
	}
	return &p, true, nil
}

func (r *scratchLineageReader) ScanLineagePath(lineageID [16]byte) ([]lineage.PathRecord, error) {
	lo := prefix.LineagePathPrefix(r.scope, lineageID)
	kvs, err := r.scratch.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return nil, err
	}
	out := make([]lineage.PathRecord, 0, len(kvs))
	for _, kv := range kvs {
		_, lid, ord, mid, err := prefix.ParseLineagePathKey(kv.Key)
		if err != nil {
			return nil, err
		}
		p, err := codec.DecodeLineagePath(kv.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, lineage.PathRecord{
			LineageID: lid,
			Order:     ord,
			MemberID:  mid,
			Path:      p,
		})
	}
	return out, nil
}
