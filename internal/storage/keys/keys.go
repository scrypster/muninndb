package keys

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strings"

	"github.com/dchest/siphash"
	"golang.org/x/text/unicode/norm"

	"github.com/scrypster/muninndb/internal/prefix"
)

// SipHash keys for vault prefix computation
var (
	sipKey0 uint64 = 0x736f6d6570736575 // "somepseu"
	sipKey1 uint64 = 0x646f72616e646f6d // "dorandum"
)

// VaultPrefix computes the 8-byte SipHash prefix for a vault name.
func VaultPrefix(vault string) [8]byte {
	hashVal := siphash.Hash(sipKey0, sipKey1, []byte(vault))
	var prefix [8]byte
	binary.BigEndian.PutUint64(prefix[:], hashVal)
	return prefix
}

// EngramKey constructs the key for a full engram record (0x01 prefix).
// Key: 0x01 | wsPrefix(8) | ulid(16) = 25 bytes
func EngramKey(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Engram
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// MetaKey constructs the key for metadata-only record (0x02 prefix).
func MetaKey(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Meta
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// AssocFwdKey constructs the forward association key (0x03 prefix).
func AssocFwdKey(ws [8]byte, src [16]byte, weight float32, dst [16]byte) []byte {
	key := make([]byte, 1+8+16+4+16)
	key[0] = prefix.AssocFwd
	copy(key[1:9], ws[:])
	copy(key[9:25], src[:])
	wc := WeightComplement(weight)
	copy(key[25:29], wc[:])
	copy(key[29:45], dst[:])
	return key
}

// AssocRevKey constructs the reverse association key (0x04 prefix).
func AssocRevKey(ws [8]byte, dst [16]byte, weight float32, src [16]byte) []byte {
	key := make([]byte, 1+8+16+4+16)
	key[0] = prefix.AssocRev
	copy(key[1:9], ws[:])
	copy(key[9:25], dst[:])
	wc := WeightComplement(weight)
	copy(key[25:29], wc[:])
	copy(key[29:45], src[:])
	return key
}

// FTSPostingKey constructs the FTS posting list entry key (0x05 prefix).
// Format: 0x05 | ws[8] | term | 0x00 | field[1] | id[16]
// The field byte ensures each (term, field, engram) triple has a unique key,
// preventing multi-field postings from overwriting each other.
func FTSPostingKey(ws [8]byte, term string, field uint8, id [16]byte) []byte {
	termBytes := []byte(term)
	key := make([]byte, 1+8+len(termBytes)+1+1+16)
	key[0] = prefix.FTSPosting
	copy(key[1:9], ws[:])
	copy(key[9:9+len(termBytes)], termBytes)
	key[9+len(termBytes)] = 0x00 // separator
	key[10+len(termBytes)] = field
	copy(key[11+len(termBytes):], id[:])
	return key
}

// TrigramKey constructs the trigram index key (0x06 prefix).
func TrigramKey(ws [8]byte, trigram [3]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+3+16)
	key[0] = prefix.Trigram
	copy(key[1:9], ws[:])
	copy(key[9:12], trigram[:])
	copy(key[12:28], id[:])
	return key
}

// HNSWNodeKey constructs the HNSW node neighbor list key (0x07 prefix).
func HNSWNodeKey(ws [8]byte, id [16]byte, layer uint8) []byte {
	key := make([]byte, 1+8+16+1)
	key[0] = prefix.HNSWNode
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	key[25] = layer
	return key
}

// FTSStatsKey constructs the global FTS stats key (0x08 prefix).
func FTSStatsKey(ws [8]byte) []byte {
	key := make([]byte, 1+8+5)
	key[0] = prefix.FTSStats
	copy(key[1:9], ws[:])
	copy(key[9:14], []byte("stats"))
	return key
}

// TermStatsKey constructs the per-term stats key (0x09 prefix).
func TermStatsKey(ws [8]byte, term string) []byte {
	termBytes := []byte(term)
	key := make([]byte, 1+8+len(termBytes))
	key[0] = prefix.TermStats
	copy(key[1:9], ws[:])
	copy(key[9:], termBytes)
	return key
}

// ContradictionKeyPrefix returns the 9-byte scan prefix for all contradictions in a vault.
func ContradictionKeyPrefix(ws [8]byte) []byte {
	key := make([]byte, 9)
	key[0] = prefix.Contradiction
	copy(key[1:9], ws[:])
	return key
}

// ContradictionKey constructs the contradiction index key (0x0A prefix).
func ContradictionKey(ws [8]byte, conceptHash uint32, relType uint16, id [16]byte) []byte {
	key := make([]byte, 1+8+4+2+16)
	key[0] = prefix.Contradiction
	copy(key[1:9], ws[:])
	binary.BigEndian.PutUint32(key[9:13], conceptHash)
	binary.BigEndian.PutUint16(key[13:15], relType)
	copy(key[15:31], id[:])
	return key
}

// StateIndexKey constructs the state secondary index key (0x0B prefix).
func StateIndexKey(ws [8]byte, state uint8, id [16]byte) []byte {
	key := make([]byte, 1+8+1+16)
	key[0] = prefix.StateIndex
	copy(key[1:9], ws[:])
	key[9] = state
	copy(key[10:26], id[:])
	return key
}

// TagIndexKey constructs the tag secondary index key (0x0C prefix).
func TagIndexKey(ws [8]byte, tagHash uint32, id [16]byte) []byte {
	key := make([]byte, 1+8+4+16)
	key[0] = prefix.TagIndex
	copy(key[1:9], ws[:])
	binary.BigEndian.PutUint32(key[9:13], tagHash)
	copy(key[13:29], id[:])
	return key
}

// RawTagRangePrefix returns the 13-byte prefix shared by every raw-tag-range
// entry for a given (workspace, tagKey): 0x2B | ws(8) | Hash(tagKey)(4).
// All value-bearing entries under this prefix sort by their raw value bytes.
func RawTagRangePrefix(ws [8]byte, tagKeyHash uint32) []byte {
	key := make([]byte, 1+8+4)
	key[0] = prefix.RawTagRange
	copy(key[1:9], ws[:])
	binary.BigEndian.PutUint32(key[9:13], tagKeyHash)
	return key
}

// rawTagRangeKeyFixedLen is the fixed part of a raw-tag-range key: prefix(1) +
// ws(8) + Hash(tagKey)(4) + separator(1) + id(16).
const rawTagRangeKeyFixedLen = 13 + 1 + 16

// rawTagRangeKeyHintMaxValue bounds how much of a tag value's length is used as
// an allocation hint. It is not a limit on tag values — longer values still
// produce a correct key — only on the pre-sizing arithmetic.
const rawTagRangeKeyHintMaxValue = 1 << 16

// RawTagRangeKey constructs the ordered raw-tag-range secondary index key
// (0x2B prefix, S1). Layout:
//
//	0x2B | ws(8) | Hash(tagKey)(4) | value(N) | 0x00 | id(16)
//
// value must NOT contain a 0x00 byte — the 0x00 separator after value is what
// resolves prefix-of-each-other values (e.g. "2026" sorts before "2026-07"
// because 0x00 < '-'). Callers (internal/storage's raw-tag-range write path)
// reject values containing 0x00 before calling this.
func RawTagRangeKey(ws [8]byte, tagKeyHash uint32, value []byte, id [16]byte) []byte {
	// The capacity is only a hint. len(value) is caller-supplied (a tag value from
	// any transport), so it stays out of the size arithmetic above a bound: the sum
	// can then never overflow, and an oversized value simply grows the slice on
	// append instead of being pre-sized. The key bytes are identical either way
	// (pinned by TestRawTagRangeKey_BytesIndependentOfCapacityHint).
	hint := rawTagRangeKeyFixedLen
	if len(value) <= rawTagRangeKeyHintMaxValue {
		hint += len(value)
	}
	key := make([]byte, 0, hint)
	key = append(key, RawTagRangePrefix(ws, tagKeyHash)...)
	key = append(key, value...)
	key = append(key, 0x00)
	key = append(key, id[:]...)
	return key
}

// RawTagRangeBound computes the (lower, upper) Pebble iterator bounds for a
// single-sided comparison against a raw-tag-range index (0x2B), scoped to one
// (workspace, tagKeyHash). upper is always exclusive; lower is always
// inclusive. Ops mirror activation's tag_prefix filter: lte, gte, lt, gt, and
// eq (also the default for an unrecognized/empty op).
//
// The 0x00 separator after the value means "value + 0x01" as an exclusive
// upper bound includes every id suffix for an exact value match (0x01 > 0x00),
// and "value + 0x00" as an inclusive lower bound is <= every id suffix for
// that same value (a key ending sooner sorts before a longer key sharing the
// same prefix bytes).
func RawTagRangeBound(ws [8]byte, tagKeyHash uint32, op string, value []byte) (lower, upper []byte) {
	prefixBytes := RawTagRangePrefix(ws, tagKeyHash)

	withSep := func(sep byte) []byte {
		b := make([]byte, 0, len(prefixBytes)+len(value)+1)
		b = append(b, prefixBytes...)
		b = append(b, value...)
		b = append(b, sep)
		return b
	}

	switch op {
	case "lt":
		return prefixBytes, withSep(0x00)
	case "lte":
		return prefixBytes, withSep(0x01)
	case "gt":
		return withSep(0x01), PrefixUpperBound(prefixBytes)
	case "gte":
		return withSep(0x00), PrefixUpperBound(prefixBytes)
	default: // "eq", ""
		return withSep(0x00), withSep(0x01)
	}
}

// CombineRawTagRangeBounds intersects two (lower, upper) bound pairs produced
// by RawTagRangeBound for the same (workspace, tagKeyHash) — used when a
// recall combines two tag_prefix filters on the same prefix (e.g. gte + lte)
// into a single bounded scan. The intersection of [lower1, upper1) and
// [lower2, upper2) is [max(lower1, lower2), min(upper1, upper2)), compared
// with the same byte-lexicographic ordering Pebble itself uses for keys.
func CombineRawTagRangeBounds(lower1, upper1, lower2, upper2 []byte) (lower, upper []byte) {
	lower = lower1
	if bytes.Compare(lower2, lower1) > 0 {
		lower = lower2
	}
	upper = upper1
	if bytes.Compare(upper2, upper1) < 0 {
		upper = upper2
	}
	return lower, upper
}

// CreatorIndexKey constructs the creator secondary index key (0x0D prefix).
func CreatorIndexKey(ws [8]byte, creatorHash uint32, id [16]byte) []byte {
	key := make([]byte, 1+8+4+16)
	key[0] = prefix.CreatorIndex
	copy(key[1:9], ws[:])
	binary.BigEndian.PutUint32(key[9:13], creatorHash)
	copy(key[13:29], id[:])
	return key
}

// VaultMetaKey constructs the vault metadata key (0x0E prefix).
// Value: human-readable vault name string.
// Key: 0x0E | wsPrefix(8) = 9 bytes
func VaultMetaKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.VaultMeta
	copy(key[1:9], ws[:])
	return key
}

func VaultIncarnationKey(ws [8]byte) []byte {
	key := make([]byte, 1+8+1)
	key[0] = prefix.VaultMeta
	copy(key[1:9], ws[:])
	key[9] = 0x01
	return key
}

// VaultNameIndexKey constructs the forward vault-name index key (0x0F prefix).
// Keyed by the SipHash of the vault name so that any name resolves to its
// actual workspace prefix, even if the name is a legacy placeholder.
// Value: actual wsPrefix[8].
// Key: 0x0F | siphash(name)[8] = 9 bytes
func VaultNameIndexKey(name string) []byte {
	nameHash := siphash.Hash(sipKey0, sipKey1, []byte(name))
	key := make([]byte, 1+8)
	key[0] = prefix.VaultNameIndex
	binary.BigEndian.PutUint64(key[1:], nameHash)
	return key
}

// RelevanceBucketKey constructs the relevance bucket index key (0x10 prefix).
// Key: 0x10 | wsPrefix(8) | storedBucket(1) | id(16) = 26 bytes
// storedBucket = uint8(9 - min(9, max(0, int(math.Floor(float64(relevance)*10)))))
// Higher relevance values produce lower bucket numbers (sort first in ascending scan).
func RelevanceBucketKey(ws [8]byte, relevance float32, id [16]byte) []byte {
	key := make([]byte, 1+8+1+16)
	key[0] = prefix.RelevanceBucket
	copy(key[1:9], ws[:])

	// Calculate storedBucket
	// relevance * 10 gives us a value from 0-10 (0-9 for valid range, clamped to 9)
	// floor of that gives us 0-9
	// min(9, max(0, floor)) clamps it to [0,9]
	// 9 - that value inverts it for descending sort (1.0 rel -> 0, 0.0 rel -> 9)
	floored := int(math.Floor(float64(relevance) * 10))
	clamped := floored
	if clamped < 0 {
		clamped = 0
	}
	if clamped > 9 {
		clamped = 9
	}
	storedBucket := uint8(9 - clamped)
	key[9] = storedBucket

	copy(key[10:26], id[:])
	return key
}

// DigestFlagsKey constructs the digest flags key (0x11 prefix) for an engram.
// Key: 0x11 | id(16) = 17 bytes (global — no vault scope needed since ULIDs are globally unique)
func DigestFlagsKey(id [16]byte) []byte {
	key := make([]byte, 1+16)
	key[0] = prefix.DigestFlags
	copy(key[1:17], id[:])
	return key
}

func EnrichmentStageRevKey(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.EnrichmentStageRev
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// CoherenceKey returns the 9-byte Pebble key for vault coherence counter persistence.
// Key layout: [0x12][8-byte vault prefix]
// Value layout: 56 bytes (7 × BigEndian int64)
func CoherenceKey(vaultPrefix [8]byte) []byte {
	key := make([]byte, 9)
	key[0] = prefix.Coherence
	copy(key[1:], vaultPrefix[:])
	return key
}

// VaultWeightsKey constructs the vault scoring-weights key (0x13 prefix).
// Key: 0x13 | wsPrefix(8) = 9 bytes
func VaultWeightsKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.VaultWeights
	copy(key[1:9], ws[:])
	return key
}

// AssocWeightIndexKey constructs the association weight index key (0x14 prefix).
// Stores the current float32 weight for an ordered pair (src, dst) for O(1)
// GetAssocWeight lookups without scanning the 0x03 forward key space.
// Key: 0x14 | wsPrefix(8) | src(16) | dst(16) = 41 bytes
func AssocWeightIndexKey(ws [8]byte, src [16]byte, dst [16]byte) []byte {
	key := make([]byte, 1+8+16+16)
	key[0] = prefix.AssocWeightIndex
	copy(key[1:9], ws[:])
	copy(key[9:25], src[:])
	copy(key[25:41], dst[:])
	return key
}

// AssocFwdRangeStart returns the inclusive lower bound for scanning all forward
// associations within a vault (0x03 prefix scan lower bound).
func AssocFwdRangeStart(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.AssocFwd
	copy(key[1:9], ws[:])
	return key
}

// AssocFwdRangeEnd returns the exclusive upper bound for scanning all forward
// associations within a vault.
//
// STO-11: delegates to PrefixUpperBound, like its sibling AssocRevRangeEnd.
// This used to open-code its own carry loop that stopped at index 1 so it could
// not touch the 0x03 type byte — correct for the ~1-in-256 case where the vault
// prefix's LAST byte is 0xFF, but for an ALL-0xFF workspace prefix every
// workspace byte wrapped to 0x00 and the loop ran out of indices, producing
// 0x03|00..00: an upper bound BELOW the lower bound, so the scan returned
// nothing, silently and forever, for that vault only. Probability 2^-64, i.e.
// it will not happen — which is exactly why it is a delegation rather than a
// comment (#819). One bound rule for the keyspace, not two.
//
// Byte 0 is the 0x03 type prefix and can never be 0xFF, so PrefixUpperBound's
// carry always terminates and this never returns the unbounded nil.
// Pinned by TestAssocRangeEnds_NeverInvertTheirBound and, behaviourally, by
// TestGetAssociations_AllFFWorkspacePrefixIsNotSilentlyEmpty.
func AssocFwdRangeEnd(ws [8]byte) []byte {
	return PrefixUpperBound(AssocFwdRangeStart(ws))
}

// AssocFwdPrefixForID returns a 25-byte scan prefix covering all forward
// associations from a given source engram (0x03 | ws(8) | src(16)).
func AssocFwdPrefixForID(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.AssocFwd
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// AssocRevRangeStart returns the inclusive lower bound for scanning all reverse
// association index entries within a vault (0x04 prefix scan lower bound).
func AssocRevRangeStart(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.AssocRev
	copy(key[1:9], ws[:])
	return key
}

// AssocRevRangeEnd returns the exclusive upper bound for scanning all reverse
// association index entries within a vault.
//
// STO-11: this delegates to PrefixUpperBound rather than open-coding a
// last-byte increment. PrefixUpperBound carries across every byte, and because
// byte 0 here is the 0x04 prefix (never 0xFF) it always produces a bound
// strictly above the lower bound — including for an all-0xFF workspace prefix,
// where it now returns exactly 0x05.
//
// Before #816 the helper left the trailing 0xFFs in place, so an all-0xFF
// workspace yielded 0x05|FF..FF and a 0xFF-terminated one yielded a bound that
// reached into the NEXT vault's 0x04 range. That surplus was harmless only
// because every consumer additionally checks the 25-byte per-id prefix (see
// rankingReverseEdges). It is now tight, and AssocFwdRangeEnd delegates here
// too (#819), so the keyspace has one bound rule.
func AssocRevRangeEnd(ws [8]byte) []byte {
	return PrefixUpperBound(AssocRevRangeStart(ws))
}

// AssocRevPrefixForID returns a 25-byte scan prefix covering all reverse
// association index entries where the given engram is the target
// (0x04 | ws(8) | dstID(16)).
func AssocRevPrefixForID(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.AssocRev
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// VaultCountKey constructs the vault engram count key (0x15 prefix).
// Key: 0x15 | wsPrefix(8) = 9 bytes
// Value: BigEndian int64 total engram count for the vault.
//
// 0x15 is the sole user of this prefix. EpisodeKey uses 0x1A.
func VaultCountKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.VaultCount
	copy(key[1:9], ws[:])
	return key
}

// ProvenanceKey constructs the provenance scan lower-bound key (0x16 prefix).
// Key: 0x16 | wsPrefix(8) | id(16) = 25 bytes
// Used as the lower bound for a prefix range scan over all provenance entries
// for a given engram.
func ProvenanceKey(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Provenance
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// ProvenanceKeyUpperBound constructs the exclusive upper bound for scanning all
// provenance entries of a given engram. It increments the id portion with carry-forward
// to handle the case where the last byte is 0xFF (a standard Pebble prefix upper-bound idiom).
func ProvenanceKeyUpperBound(ws [8]byte, id [16]byte) []byte {
	lower := ProvenanceKey(ws, id)
	upper := make([]byte, len(lower)+1) // +1 guarantees we include the full lower key
	copy(upper, lower)
	// Increment the id portion (bytes 9-24) with carry-forward.
	carried := true
	for i := len(lower) - 1; i >= 9; i-- {
		upper[i]++
		if upper[i] != 0 {
			upper = upper[:len(lower)]
			carried = false
			break
		}
	}
	if carried {
		// All bytes in the id wrapped to 0xFF; keep the +1 trailing 0x00 to ensure upper bound validity.
		copy(upper, lower)
	}
	return upper
}

// ProvenanceSuffixKey constructs a unique per-entry provenance key (0x16 prefix).
// Key: 0x16 | wsPrefix(8) | id(16) | timestamp_ns(8) | seq(4) = 37 bytes
// The BigEndian timestamp ensures chronological scan order.
func ProvenanceSuffixKey(ws [8]byte, id [16]byte, ts uint64, seq uint32) []byte {
	key := make([]byte, 1+8+16+8+4)
	key[0] = prefix.Provenance
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	binary.BigEndian.PutUint64(key[25:33], ts)
	binary.BigEndian.PutUint32(key[33:37], seq)
	return key
}

// EpisodeKey constructs the key for an episode record (0x1A prefix).
// Key: 0x1A | wsPrefix(8) | episodeID(16) = 25 bytes
func EpisodeKey(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Episode
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// EpisodeFrameKey constructs the key for an episode frame (0x1A prefix, with 0xFF separator).
// Key: 0x1A | wsPrefix(8) | episodeID(16) | 0xFF | position(4) = 30 bytes
func EpisodeFrameKey(ws [8]byte, episodeID [16]byte, position uint32) []byte {
	key := make([]byte, 1+8+16+1+4)
	key[0] = prefix.Episode
	copy(key[1:9], ws[:])
	copy(key[9:25], episodeID[:])
	key[25] = 0xFF
	binary.BigEndian.PutUint32(key[26:30], position)
	return key
}

// BucketMigrationKey constructs the bucket migration version key (0x17 prefix).
// Key: 0x17 | wsPrefix(8) = 9 bytes
// Value: [version uint8][optional cursor [16]byte] — used by MigrateBuckets.
func BucketMigrationKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.BucketMigration
	copy(key[1:9], ws[:])
	return key
}

// EmbeddingKey constructs the standalone embedding key (0x18 prefix) for ERF v2.
// Stores: 8-byte quantize params + N×int8 quantized bytes.
// Key: 0x18 | wsPrefix(8) | ulid(16) = 25 bytes
func EmbeddingKey(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Embedding
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// FTSVersionKey constructs the FTS schema version key (0x1B prefix).
// Key: 0x1B | wsPrefix(8) = 9 bytes
// Value: uint8 — 0 = legacy (unstemmed), 1 = re-indexed with Porter stemming.
// Once set to 1, dual-path query fallback is skipped (all tokens are stemmed).
func FTSVersionKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.FTSVersion
	copy(key[1:9], ws[:])
	return key
}

// TransitionKey constructs the PAS transition table key (0x1C prefix).
// Key: 0x1C | wsPrefix(8) | srcID(16) | dstID(16) = 41 bytes
func TransitionKey(ws [8]byte, src [16]byte, dst [16]byte) []byte {
	key := make([]byte, 1+8+16+16)
	key[0] = prefix.Transition
	copy(key[1:9], ws[:])
	copy(key[9:25], src[:])
	copy(key[25:41], dst[:])
	return key
}

// TransitionPrefixForSrc returns a 25-byte scan prefix covering all transition
// targets from a given source engram (0x1C | ws(8) | src(16)).
func TransitionPrefixForSrc(ws [8]byte, src [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Transition
	copy(key[1:9], ws[:])
	copy(key[9:25], src[:])
	return key
}

// WeightComplement computes the weight complement for descending sort order.
func WeightComplement(weight float32) [4]byte {
	// BYTE-COMPATIBLE with every key ever written for weights in (0,1), and
	// explicitly saturated at the endpoints.
	//
	// History, because this function has now been wrong twice in opposite
	// directions:
	//
	//  1. The ORIGINAL form, uint32(weight * float32(math.MaxUint32)), was
	//     undefined for weight exactly 1.0 — float32(MaxUint32) rounds UP to
	//     2^32, the multiply lands on 2^32, and the uint32 conversion of an
	//     out-of-range float is implementation-defined (0 on arm64). A
	//     full-confidence edge was therefore written at the weight-0.0 key
	//     position and read back as 0: decide's evidence links, explicit 1.0
	//     declarations, and LTP-saturated learning were silently destroyed.
	//  2. The FIRST fix computed uint32(f * float64(math.MaxUint32)). Correct
	//     at 1.0 — and byte-INCOMPATIBLE at essentially every other weight,
	//     because float32(MaxUint32)==2^32 while float64(MaxUint32)==2^32-1:
	//     the two multipliers disagree by ~1 integer step for all interior
	//     weights (0 identical encodings in 1M samples). Every recomputed-key
	//     delete (Hebbian updates, decay, engram-delete cascade) would have
	//     missed every pre-fix key on every existing vault: metadata silently
	//     reset, permanent duplicate edges, unbounded decay key growth. Caught
	//     by adversarial review before it shipped.
	//
	// The correct form keeps the ORIGINAL expression on the open interval —
	// byte-identical to every existing on-disk key — and handles only the
	// endpoints explicitly. 0.99999994 (the largest float32 below 1.0) stays
	// on the legacy path and encodes safely to 4294967040. The endpoint
	// saturation gives 1.0 -> complement 0 (sorts first, decodes to exactly
	// 1.0). Pinned by a cross-era byte-compatibility test that reproduces the
	// legacy bytes for interior weights.
	var w uint32
	switch {
	case weight >= 1.0:
		w = math.MaxUint32
	case weight <= 0:
		w = 0
	default:
		w = uint32(weight * float32(math.MaxUint32)) // legacy expression: byte-identical on (0,1)
	}
	c := uint32(math.MaxUint32) - w
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], c)
	return buf
}

// WeightFromComplement reconstructs the weight from its complement.
func WeightFromComplement(wc [4]byte) float32 {
	c := binary.BigEndian.Uint32(wc[:])
	w := uint32(math.MaxUint32) - c
	return float32(w) / float32(math.MaxUint32)
}

// EmbedModelKey constructs the vault-level embed model marker key (0x1D prefix).
// Key: 0x1D | wsPrefix(8) = 9 bytes
// Value: UTF-8 model name string. Empty/missing = not tracked.
func EmbedModelKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.EmbedModel
	copy(key[1:9], ws[:])
	return key
}

// OrdinalKey constructs the ordinal index key (0x1E prefix).
// Stores the sibling position (ordinal) of childID within parentID.
// Key: 0x1E | wsPrefix(8) | parentID(16) | childID(16) = 41 bytes
func OrdinalKey(ws [8]byte, parentID [16]byte, childID [16]byte) []byte {
	key := make([]byte, 1+8+16+16)
	key[0] = prefix.Ordinal
	copy(key[1:9], ws[:])
	copy(key[9:25], parentID[:])
	copy(key[25:41], childID[:])
	return key
}

// OrdinalPrefixForParent returns a 25-byte scan prefix covering all child ordinals
// under a given parent engram (0x1E | ws(8) | parentID(16)).
// Used by ListChildOrdinals to scan all children of a parent.
func OrdinalPrefixForParent(ws [8]byte, parentID [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Ordinal
	copy(key[1:9], ws[:])
	copy(key[9:25], parentID[:])
	return key
}

// OrdinalWorkspacePrefix returns a 9-byte scan prefix covering ALL ordinal keys
// in a workspace (0x1E | ws(8)). Used by DeleteEngram to find all ordinal entries
// where the deleted engram is a child.
func OrdinalWorkspacePrefix(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.Ordinal
	copy(key[1:9], ws[:])
	return key
}

// IncrementWSPrefix returns the next workspace prefix for use as an exclusive
// upper bound in Pebble range operations.
func IncrementWSPrefix(ws [8]byte) ([8]byte, error) {
	result := ws
	for i := 7; i >= 0; i-- {
		result[i]++
		if result[i] != 0 {
			return result, nil
		}
	}
	return [8]byte{}, fmt.Errorf("workspace prefix overflow")
}

// Hash computes a 32-bit FNV-1a hash for string tags/creators.
func Hash(s string) uint32 {
	h := uint32(2166136261)
	for _, c := range []byte(s) {
		h ^= uint32(c)
		h *= 16777619
	}
	return h
}

// NormalizeEntityName returns the canonical identity form of an entity name:
// NFKC-normalized, lowercased, and trimmed. This is the single source of truth
// for entity identity. EntityNameHash hashes it for the 0x1F record key, and any
// caller that deduplicates entity names (e.g. ScanVaultEntityNames) must key on it
// so that case/whitespace/NFKC variants collapse onto the one record they share.
func NormalizeEntityName(name string) string {
	return strings.ToLower(strings.TrimSpace(norm.NFKC.String(name)))
}

// EntityNameHash computes the 8-byte SipHash of a NFKC-normalized, lowercased,
// trimmed entity name. Used for the 0x1F entity key and 0x20 link key.
func EntityNameHash(name string) [8]byte {
	hashVal := siphash.Hash(sipKey0, sipKey1, []byte(NormalizeEntityName(name)))
	var h [8]byte
	binary.BigEndian.PutUint64(h[:], hashVal)
	return h
}

func PredicateHash(relType string) [8]byte {
	hashVal := siphash.Hash(sipKey0, sipKey1, []byte(relType))
	var h [8]byte
	binary.BigEndian.PutUint64(h[:], hashVal)
	return h
}

// EntityKey constructs the VAULT-SCOPED entity record key (0x1F prefix).
// Key: 0x1F | wsPrefix(8) | nameHash(8) = 17 bytes
//
// #683: this key used to be 0x1F|nameHash(8) with no workspace prefix, so every
// vault that mentioned an entity of the same name shared one record — one
// mention_count summed across tenants, and a lookup from a vault with no links
// to the entity still returned another tenant's metadata. The links (0x20) and
// the relationship index (0x26) were already vault-scoped; the aggregate record
// was the odd one out. Migration v6 re-keys existing records.
func EntityKey(ws [8]byte, nameHash [8]byte) []byte {
	key := make([]byte, 1+8+8)
	key[0] = prefix.Entity
	copy(key[1:9], ws[:])
	copy(key[9:17], nameHash[:])
	return key
}

// EntityEngramLinkKey constructs the engram→entity link key (0x20 prefix).
// Key: 0x20 | wsPrefix(8) | engramID(16) | nameHash(8) = 33 bytes
func EntityEngramLinkKey(ws [8]byte, engramID [16]byte, nameHash [8]byte) []byte {
	key := make([]byte, 1+8+16+8)
	key[0] = prefix.EntityEngramLink
	copy(key[1:9], ws[:])
	copy(key[9:25], engramID[:])
	copy(key[25:33], nameHash[:])
	return key
}

// EntityEngramLinkPrefix returns a 25-byte prefix for scanning all entity links
// from a given engram (0x20 | ws(8) | engramID(16)).
func EntityEngramLinkPrefix(ws [8]byte, engramID [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.EntityEngramLink
	copy(key[1:9], ws[:])
	copy(key[9:25], engramID[:])
	return key
}

const (
	LegacyRelationshipKeyLen = 42
	RelationshipKeyLen       = 49
)

// RelationshipKey constructs a vault-scoped relationship key (0x21 prefix).
// Key: 0x21 | ws(8) | engramID(16) | fromNameHash(8) | PredicateHash(relType)(8) | toNameHash(8) = 49 bytes
func RelationshipKey(ws [8]byte, engramID [16]byte, fromHash [8]byte, predHash [8]byte, toHash [8]byte) []byte {
	key := make([]byte, RelationshipKeyLen)
	key[0] = prefix.Relationship
	copy(key[1:9], ws[:])
	copy(key[9:25], engramID[:])
	copy(key[25:33], fromHash[:])
	copy(key[33:41], predHash[:])
	copy(key[41:], toHash[:])
	return key
}

func IsLegacyRelationshipKey(key []byte) bool {
	return len(key) == LegacyRelationshipKeyLen && key[0] == prefix.Relationship
}

func RelationshipEndpoints(key []byte) (from, to [8]byte, ok bool) {
	if (len(key) != RelationshipKeyLen && len(key) != LegacyRelationshipKeyLen) || key[0] != prefix.Relationship {
		return from, to, false
	}
	return [8]byte(key[25:33]), [8]byte(key[len(key)-8:]), true
}

// RelationshipPrefix returns the 9-byte scan prefix for all relationship records
// in a given vault (0x21 | wsPrefix(8)).
func RelationshipPrefix(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.Relationship
	copy(key[1:9], ws[:])
	return key
}

// RelationshipEngramPrefix returns the 25-byte scan prefix for all relationship
// records sourced from a specific engram (0x21 | ws(8) | engramID(16)).
func RelationshipEngramPrefix(ws [8]byte, engramID [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Relationship
	copy(key[1:9], ws[:])
	copy(key[9:25], engramID[:])
	return key
}

// CoOccurrenceKey constructs the entity co-occurrence index key (0x24 prefix).
// Tracks how many times two entities appear in the same engram within a vault.
// Key: 0x24 | wsPrefix(8) | nameHashA(8) | nameHashB(8) = 25 bytes
// Always stored with nameHashA <= nameHashB (canonical pair order).
// Value: msgpack(coOccurrenceRecord{NameA, NameB, Count uint32}).
func CoOccurrenceKey(ws [8]byte, hashA, hashB [8]byte) []byte {
	key := make([]byte, 1+8+8+8)
	key[0] = prefix.CoOccurrence
	copy(key[1:9], ws[:])
	copy(key[9:17], hashA[:])
	copy(key[17:25], hashB[:])
	return key
}

// CoOccurrencePrefix returns the 9-byte scan prefix for all co-occurrence entries
// in a given vault (0x24 | wsPrefix(8)).
func CoOccurrencePrefix(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.CoOccurrence
	copy(key[1:9], ws[:])
	return key
}

// EntityReverseIndexKey constructs the entity→engram reverse index key (0x23 prefix).
// Enables "which engrams mention entity X?" queries by scanning 0x23|nameHash prefix.
// Key: 0x23 | nameHash(8) | wsPrefix(8) | engramID(16) = 33 bytes
// Value: empty (all data is encoded in the key).
func EntityReverseIndexKey(nameHash [8]byte, ws [8]byte, engramID [16]byte) []byte {
	key := make([]byte, 1+8+8+16)
	key[0] = prefix.EntityReverseIndex
	copy(key[1:9], nameHash[:])
	copy(key[9:17], ws[:])
	copy(key[17:33], engramID[:])
	return key
}

// EntityReverseIndexPrefix returns a 9-byte prefix for scanning all engrams
// that mention a given entity (0x23 | nameHash(8)), ACROSS every vault.
func EntityReverseIndexPrefix(nameHash [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.EntityReverseIndex
	copy(key[1:9], nameHash[:])
	return key
}

// EntityReverseIndexVaultPrefix returns the 17-byte prefix for scanning the
// engrams in ONE vault that mention a given entity
// (0x23 | nameHash(8) | wsPrefix(8)). The 0x23 layout puts the vault in the
// key's middle, so this is the only bound that confines a reverse-index scan to
// a single tenant — a plain EntityReverseIndexPrefix scan sees every vault.
func EntityReverseIndexVaultPrefix(nameHash [8]byte, ws [8]byte) []byte {
	key := make([]byte, 1+8+8)
	key[0] = prefix.EntityReverseIndex
	copy(key[1:9], nameHash[:])
	copy(key[9:17], ws[:])
	return key
}

// LastAccessIndexKey constructs the LastAccess index key (0x22 prefix).
// Uses inverted milliseconds (^uint64(unixMillis)) so ascending Pebble scan
// returns most-recently-accessed entries first.
// Key: 0x22 | wsPrefix(8) | invertedMillis(8) | engramID(16) = 33 bytes
// Value: empty (all data is in the key).
func LastAccessIndexKey(ws [8]byte, lastAccessMillis int64, engramID [16]byte) []byte {
	key := make([]byte, 1+8+8+16)
	key[0] = prefix.LastAccess
	copy(key[1:9], ws[:])
	inverted := ^uint64(lastAccessMillis)
	binary.BigEndian.PutUint64(key[9:17], inverted)
	copy(key[17:33], engramID[:])
	return key
}

// LastAccessIndexPrefix returns the 9-byte prefix for scanning all LastAccess
// entries in a vault (0x22 | ws(8)). Ascending scan yields most-recently-accessed first.
func LastAccessIndexPrefix(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.LastAccess
	copy(key[1:9], ws[:])
	return key
}

// IdempotencyKey constructs the global idempotency receipt key (0x19 prefix).
// Uses SipHash of the op_id string (same SipHash params as EntityNameHash).
// Key: 0x19 | siphash(op_id)(8) = 9 bytes
// Value: JSON {"engram_id": "...", "created_at": unix_nanos}
func IdempotencyKey(opID string) []byte {
	hashVal := siphash.Hash(sipKey0, sipKey1, []byte(opID))
	key := make([]byte, 1+8)
	key[0] = prefix.Idempotency
	binary.BigEndian.PutUint64(key[1:], hashVal)
	return key
}

// RelEntityIndexKey constructs the relationship entity index key (0x26 prefix).
// Written for BOTH fromEntity and toEntity on every UpsertRelationshipRecord call.
// Enables O(engrams-referencing-entity) relationship lookup instead of a full vault scan.
// Key: 0x26 | ws(8) | entityHash(8) | engramID(16) = 33 bytes
// Value: empty (all data is encoded in the key).
func RelEntityIndexKey(ws [8]byte, entityHash [8]byte, engramID [16]byte) []byte {
	key := make([]byte, 1+8+8+16)
	key[0] = prefix.RelEntityIndex
	copy(key[1:9], ws[:])
	copy(key[9:17], entityHash[:])
	copy(key[17:33], engramID[:])
	return key
}

// RelEntityIndexPrefix returns the 17-byte prefix for scanning all relationship
// engrams for a given entity in a vault (0x26 | ws(8) | entityHash(8)).
func RelEntityIndexPrefix(ws [8]byte, entityHash [8]byte) []byte {
	key := make([]byte, 1+8+8)
	key[0] = prefix.RelEntityIndex
	copy(key[1:9], ws[:])
	copy(key[9:17], entityHash[:])
	return key
}

// ArchiveAssocKey constructs the archived association key (0x25 prefix).
// No weight complement — archive keys are not sorted by weight.
// No reverse key — restore is one-directional (BFS always traverses outbound edges).
// Key: 0x25 | wsPrefix(8) | src(16) | dst(16) = 41 bytes
func ArchiveAssocKey(ws [8]byte, src [16]byte, dst [16]byte) []byte {
	key := make([]byte, 1+8+16+16)
	key[0] = prefix.ArchiveAssoc
	copy(key[1:9], ws[:])
	copy(key[9:25], src[:])
	copy(key[25:41], dst[:])
	return key
}

// ArchiveAssocPrefixForID returns a 25-byte scan prefix covering all archived
// associations from a given source engram (0x25 | ws(8) | src(16)).
func ArchiveAssocPrefixForID(ws [8]byte, src [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.ArchiveAssoc
	copy(key[1:9], ws[:])
	copy(key[9:25], src[:])
	return key
}

// ArchiveAssocRangeStart returns the inclusive lower bound for scanning all
// archived associations within a vault (0x25 | ws(8)).
func ArchiveAssocRangeStart(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.ArchiveAssoc
	copy(key[1:9], ws[:])
	return key
}

// ArchiveAssocRangeEnd returns the exclusive upper bound for scanning all
// archived associations within a vault. Increments the ws portion.
func ArchiveAssocRangeEnd(ws [8]byte) []byte {
	end := make([]byte, 1+8)
	end[0] = prefix.ArchiveAssoc
	copy(end[1:9], ws[:])
	for i := len(end) - 1; i >= 1; i-- {
		end[i]++
		if end[i] != 0 {
			break
		}
	}
	return end
}

// DreamStateKey returns the 9-byte Pebble key for per-vault dream state.
// Key layout: [0x27][8-byte vault prefix]
// Value layout: 16 bytes (last_dream_at int64 + engrams_at_dream int64, BigEndian)
func DreamStateKey(vaultPrefix [8]byte) []byte {
	key := make([]byte, 9)
	key[0] = prefix.DreamState
	copy(key[1:], vaultPrefix[:])
	return key
}

// ContentHashKey constructs the content-hash dedup index key (0x28 prefix).
// Maps a SHA-256 content hash to the engram ID within a vault, enabling O(1)
// exact-duplicate detection at write time.
// Key: 0x28 | wsPrefix(8) | sha256(32) = 41 bytes
// Value: engramID(16) bytes
func ContentHashKey(ws [8]byte, hash [32]byte) []byte {
	key := make([]byte, 1+8+32)
	key[0] = prefix.ContentHash
	copy(key[1:9], ws[:])
	copy(key[9:41], hash[:])
	return key
}

// RecallEventKey constructs the recall-event record key (0x29 prefix).
// Persists the surfaced set of one recall, keyed by a time-ordered event
// ULID (issue #573).
// Key: 0x29 | wsPrefix(8) | eventID(16) = 25 bytes
// Value: msgpack-encoded RecallEvent
// Child rows (read-only header, labels) share the 25-byte prefix — see
// RecallROHeaderKey / RecallLabelKey.
func RecallEventKey(ws [8]byte, eventID [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.RecallEvent
	copy(key[1:9], ws[:])
	copy(key[9:25], eventID[:])
	return key
}

// Recall-event CHILD rows (label pipeline, slice 2a). No new prefix byte: a
// label is a child of the 0x29 event it refers to, so it sorts immediately
// after its parent, is covered by the same ClearVault range tombstone, and is
// excluded from export and clone exactly as the parent is.
//
//	event (parent)    0x29 | ws(8) | E(16)                              = 25 B
//	read-only header  0x29 | ws(8) | E(16) | 'H'                        = 26 B
//	label             0x29 | ws(8) | E(16) | 'L' | engramID(16) | lc(8) = 50 B
//	day marker        0x29 | ws(8) | D(16) | 'B' | engramID(16) | lc(8) = 50 B
//
// D is the "day event" id: a ULID whose 48-bit time is 00:00 UTC of the day
// and whose 80 entropy bits are zero, so markers of one day form one group
// that the 0x29 retention rules prune like any labelled event. No recall
// event is ever written under D (a real event ULID carries random entropy).
// 'H' (0x48) sorts before 'L' (0x4C), so a group reads header-then-labels.
// Every reader that decodes 0x29 VALUES as RecallEvent must select keys of
// exactly RecallEventKeyLen; the child shapes carry different value types.
const (
	RecallEventKeyLen    = 1 + 8 + 16                     // 25
	RecallROHeaderKeyLen = RecallEventKeyLen + 1          // 26
	RecallLabelKeyLen    = RecallEventKeyLen + 1 + 16 + 8 // 50

	// RecallChildROHeader tags the read-only header child: written by
	// muninn_feedback (never by the recall) the first time a read-only
	// query id is labelled, standing in for the parent event a read-only
	// recall never writes.
	RecallChildROHeader byte = 'H'
	// RecallChildLabel tags a label child: one row per (event, memory,
	// labelling credential).
	RecallChildLabel byte = 'L'
	// RecallChildDayMarker tags a per-(memory, labelling credential, UTC day)
	// marker under the day event D: the DURABLE record of that credential's
	// feedback on that memory that day, and of whether it earned the day's
	// access bump. Authorisation comes from this row, never from memory.
	RecallChildDayMarker byte = 'B'
)

// RecallDayEventID is the 16-byte day-event id D for a UTC day (unix days).
func RecallDayEventID(unixDay int64) [16]byte {
	var d [16]byte
	ms := uint64(unixDay) * 86400000
	d[0], d[1], d[2], d[3], d[4], d[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	return d
}

// RecallDayMarkerKey constructs a day-marker child key (50 bytes).
func RecallDayMarkerKey(ws [8]byte, unixDay int64, engramID [16]byte, lc [8]byte) []byte {
	key := RecallLabelKey(ws, RecallDayEventID(unixDay), engramID, lc)
	key[25] = RecallChildDayMarker
	return key
}

// RecallROHeaderKey constructs the read-only header child key (26 bytes).
func RecallROHeaderKey(ws [8]byte, eventID [16]byte) []byte {
	key := make([]byte, RecallROHeaderKeyLen)
	key[0] = prefix.RecallEvent
	copy(key[1:9], ws[:])
	copy(key[9:25], eventID[:])
	key[25] = RecallChildROHeader
	return key
}

// RecallLabelKey constructs a label child key (50 bytes). lc is the
// labelling credential hash (auth.QueryIDKey.CredHash), so one credential has
// at most one label per (event, memory).
func RecallLabelKey(ws [8]byte, eventID [16]byte, engramID [16]byte, lc [8]byte) []byte {
	key := make([]byte, RecallLabelKeyLen)
	key[0] = prefix.RecallEvent
	copy(key[1:9], ws[:])
	copy(key[9:25], eventID[:])
	key[25] = RecallChildLabel
	copy(key[26:42], engramID[:])
	copy(key[42:50], lc[:])
	return key
}

// RecallEventPrefix returns the 9-byte scan prefix for all recall events in
// a vault. ULID key ordering means iteration runs in event-time order.
func RecallEventPrefix(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.RecallEvent
	copy(key[1:9], ws[:])
	return key
}

// LeaseKey constructs the ownership-lease sidecar key (0x2A prefix) for an engram.
// The lease is a work-queue checkout attribute stored next to the engram it
// guards, not a separate lock object.
// Key: 0x2A | wsPrefix(8) | ulid(16) = 25 bytes
// Value: JSON-encoded lease {owner, heartbeat, ttl}.
func LeaseKey(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.Lease
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

// ProspectiveIntentKey constructs an armed-intention index key (0x2D prefix,
// THE PUSH increment 1). One key exists per (intention, cue entity) pair so a
// focal-entity lookup is a single 17-byte-prefix scan.
// Key: 0x2D | wsPrefix(8) | EntityNameHash(cue)(8) | intentionID(16) = 33 bytes
// Value: msgpack prospectiveIntentRecord (internal/storage/prospective.go).
func ProspectiveIntentKey(ws [8]byte, cueHash [8]byte, intentionID [16]byte) []byte {
	key := make([]byte, 1+8+8+16)
	key[0] = prefix.ProspectiveIntent
	copy(key[1:9], ws[:])
	copy(key[9:17], cueHash[:])
	copy(key[17:33], intentionID[:])
	return key
}

// ProspectiveIntentPrefix returns the 17-byte scan prefix covering every
// intention armed on a given cue entity in a vault (0x2D | ws(8) | cueHash(8)).
func ProspectiveIntentPrefix(ws [8]byte, cueHash [8]byte) []byte {
	key := make([]byte, 1+8+8)
	key[0] = prefix.ProspectiveIntent
	copy(key[1:9], ws[:])
	copy(key[9:17], cueHash[:])
	return key
}

// ProspectiveIntentWorkspacePrefix returns the 9-byte scan prefix covering ALL
// armed-intention keys in a vault (0x2D | ws(8)). Used by entity-merge relink,
// which must rewrite stale cue names in every sibling record.
func ProspectiveIntentWorkspacePrefix(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.ProspectiveIntent
	copy(key[1:9], ws[:])
	return key
}

// EvolveRepairMarkKey constructs the per-vault evolve entity-link repair
// watermark key (0x2B prefix). Value: one byte, the repair-pass version that
// last completed cleanly over the vault. Presence at the current version lets
// startup skip the full soft-deleted scan on an already-healed vault.
// Key: 0x2B | wsPrefix(8) = 9 bytes
func EvolveRepairMarkKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.EvolveRepairMark
	copy(key[1:9], ws[:])
	return key
}

// UpsertKeyKey constructs the upsert forward-index key (0x30 prefix).
// Maps sha256(idempotent_id) → the engram ID it is pinned to within a vault,
// enabling O(1) upsert-key lookup at write time (issue #556). Mirrors
// ContentHashKey's shape exactly — vault-scoped, sha256-suffixed, ULID value.
// Relocated from 0x2F after #726 (replication) took it
// Key: 0x30 | wsPrefix(8) | sha256(32) = 41 bytes
// Value: engramID(16) bytes
func UpsertKeyKey(ws [8]byte, hash [32]byte) []byte {
	key := make([]byte, 1+8+32)
	key[0] = prefix.UpsertKey
	copy(key[1:9], ws[:])
	copy(key[9:41], hash[:])
	return key
}

// AssocWeightRepairMarkKey constructs the per-vault watermark key (0x2E) for
// the one-time repair of pre-fix full-weight association keys (#756). Value:
// one byte, the repair-pass version that last completed cleanly over the
// vault. Presence at the current version lets startup skip the full 0x03 scan.
// Key: 0x2E | wsPrefix(8) = 9 bytes
func AssocWeightRepairMarkKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.AssocWeightRepairMark
	copy(key[1:9], ws[:])
	return key
}

// SupersedesRestoreMarkKey constructs the per-vault watermark key (0x31) for
// the one-time restore of supersedes edges an older binary's decay archived.
// Value: one byte, the restore version that last completed over the vault.
// Key: 0x31 | wsPrefix(8) = 9 bytes
func SupersedesRestoreMarkKey(ws [8]byte) []byte {
	key := make([]byte, 1+8)
	key[0] = prefix.SupersedesRestoreMark
	copy(key[1:9], ws[:])
	return key
}

func DigestFailureKey(ws [8]byte, id [16]byte, stage uint16) []byte {
	key := make([]byte, 1+8+16+2)
	key[0] = prefix.DigestFailure
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	binary.BigEndian.PutUint16(key[25:27], stage)
	return key
}

func DigestFailureEngramPrefix(ws [8]byte, id [16]byte) []byte {
	key := make([]byte, 1+8+16)
	key[0] = prefix.DigestFailure
	copy(key[1:9], ws[:])
	copy(key[9:25], id[:])
	return key
}

func CallerEmbeddingKey(ws [8]byte, id [16]byte) []byte {
	return append(append(EmbedModelKey(ws), 'a'), id[:]...)
}

func SpaceVectorPrefix(ws [8]byte, id [32]byte) []byte {
	return append(append(EmbedModelKey(ws), 'v'), id[:]...)
}

func SpaceManifestKey(ws [8]byte) []byte {
	return append(EmbedModelKey(ws), 's')
}
