package storage

import (
	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func IndexImportedMemory(b *pebble.Batch, s prefix.Scope, h *codec.HeaderV2, content string) error {
	scratch := newCmdScratch(b)
	stats, err := readVaultStatsScratch(scratch, s)
	if err != nil {
		return err
	}
	stats.Total++
	stats.NextOrdinal = max(stats.NextOrdinal, h.DenseOrdinal+1)
	if h.State.IsRetired() {
		stats.Retired++
		if err := setRetiredBitScratch(scratch, s, h.DenseOrdinal, true); err != nil {
			return err
		}
	}
	if err := writeVaultStatsScratch(scratch, s, stats); err != nil {
		return err
	}
	if err := indexMemoryHeaderScratch(scratch, s, h); err != nil {
		return err
	}
	if eligibleForFTS(h) {
		ledger := BuildDocLedger(FTSDocument{Concept: h.Concept, CreatedBy: h.CreatedBy, Content: content, Tags: h.Tags})
		if err := applyFTSUpsert(scratch, s, h.ID, ledger); err != nil {
			return err
		}
	}
	_, err = scratch.FlushTo(b)
	return err
}

func IndexImportedRelationship(b *pebble.Batch, s prefix.Scope, id [16]byte, rel codec.RelationshipRecord) error {
	hash := hashLengthDelimited(rel.From, rel.Predicate, rel.To)
	for _, name := range []string{rel.From, rel.To} {
		if err := b.Set(prefix.RelEntityRevKey(s, name, id, hash), codec.EncodeMarker(), nil); err != nil {
			return err
		}
	}
	return nil
}
