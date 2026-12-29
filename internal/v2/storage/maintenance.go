package storage

import (
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type resetEmbeddings struct{}

func PrepareResetEmbeddings() Prepared {
	return newMutation(cmdDomain, resetEmbeddings{}, 0, func(w *cmdScratch, s prefix.Scope, _ int64, _ resetEmbeddings) (any, error) {
		rng := prefix.VaultKindRange(prefix.VaultAuthoritative, s, prefix.KindAuthDigestState)
		rows, err := w.ScanRange(rng.Lower, rng.Upper)
		if err != nil {
			return nil, err
		}
		var count int64
		var last [16]byte
		for _, kv := range rows {
			row, err := codec.DecodeDigestState(kv.Value)
			if err != nil {
				return nil, err
			}
			if row.Stage == DigestEmbed || row.Stage == DigestEmbedFailed {
				_, id, _, _, err := prefix.ParseDigestStateKey(kv.Key)
				if err != nil {
					return nil, err
				}
				w.Delete(kv.Key)
				if id != last {
					count++
					last = id
				}
			}
		}
		for _, kind := range []byte{prefix.KindAuthSpaceSpec, prefix.KindAuthVector, prefix.KindAuthActiveSpacePtr} {
			deletePrefix(w, prefix.VaultKindRange(prefix.VaultAuthoritative, s, kind).Lower)
		}
		for _, kind := range []byte{prefix.KindIdxChangedVectorDelta, prefix.KindIdxOrderedVectorDelta} {
			deletePrefix(w, prefix.VaultKindRange(prefix.VaultDerivedIndex, s, kind).Lower)
		}
		for _, kind := range []byte{prefix.KindPrivCalibrationSnapshot, prefix.KindPrivSpaceObligation, prefix.KindPrivSpaceTransitionCursor} {
			deletePrefix(w, prefix.VaultKindRange(prefix.VaultPrivateState, s, kind).Lower)
		}
		return count, nil
	})
}

type cleanup struct {
	receipts bool
	age      time.Duration
}

func PrepareCleanup(receipts bool, age time.Duration) Prepared {
	return newMutation(cmdDomain, cleanup{receipts, age}, 0, func(w *cmdScratch, s prefix.Scope, now int64, c cleanup) (any, error) {
		rng := prefix.VaultKindRange(prefix.VaultAuthoritative, s, prefix.KindAuthArchiveAssoc)
		if c.receipts {
			rng = prefix.VaultKindRange(prefix.VaultPrivateState, s, prefix.KindPrivIdempotencyReceipt)
		}
		rows, err := w.ScanRange(rng.Lower, rng.Upper)
		if err != nil {
			return nil, err
		}
		n := 0
		for _, kv := range rows {
			if c.receipts {
				r, err := codec.DecodeIdempotencyReceipt(kv.Value)
				if err != nil {
					return nil, err
				}
				if r.CreatedAtNs >= now-int64(c.age) {
					continue
				}
			} else {
				edge, err := codec.DecodeAssocEdge(kv.Value)
				if err != nil {
					return nil, err
				}
				if edge.TimePresenceMask&codec.AssocTimeLastActivated == 0 || edge.LastActivatedAtNs == 0 {
					continue
				}
				if edge.RelType == codec.RelSupersedes || edge.PeakWeight >= 0.15 || edge.CoActivationCount >= 3 || edge.RestoredAtNs != 0 || edge.LastActivatedAtNs >= now-int64(1095*24*time.Hour) {
					continue
				}
			}
			w.Delete(kv.Key)
			n++
		}
		return n, nil
	})
}

type mention string

func PrepareIncrementMention(name string) Prepared {
	return newMutation(cmdDomain, mention(name), len(name), func(w *cmdScratch, s prefix.Scope, now int64, n mention) (any, error) {
		key := prefix.EntityKey(s, string(n))
		r, found, err := scratchRow(w, key, codec.DecodeEntityRecord)
		if err != nil || !found {
			return nil, err
		}
		r.MentionCount++
		r.LastSeenNs = now
		raw, err := codec.EncodeEntityRecord(r)
		if err != nil {
			return nil, err
		}
		w.Set(key, raw)
		return nil, nil
	})
}

func PrepareRebuildFTS() Prepared {
	return newMutation(cmdDomain, struct{}{}, 0, func(w *cmdScratch, s prefix.Scope, _ int64, _ struct{}) (any, error) {
		for _, kind := range []byte{prefix.KindIdxFTSDocLedger, prefix.KindIdxFTSPosting, prefix.KindIdxFTSTrigram, prefix.KindIdxFTSTermDF, prefix.KindIdxFTSStats} {
			deletePrefix(w, prefix.VaultKindRange(prefix.VaultDerivedIndex, s, kind).Lower)
		}
		rng := prefix.VaultKindRange(prefix.VaultAuthoritative, s, prefix.KindAuthHeaderV2)
		rows, err := w.ScanRange(rng.Lower, rng.Upper)
		if err != nil {
			return nil, err
		}
		var indexed int64
		for _, row := range rows {
			h, err := codec.DecodeHeaderV2(row.Value)
			if err != nil {
				return nil, err
			}
			if !eligibleForFTS(h) {
				continue
			}
			if err := rebuildFTSScratch(w, s, h); err != nil {
				return nil, err
			}
			indexed++
		}
		return indexed, nil
	})
}
