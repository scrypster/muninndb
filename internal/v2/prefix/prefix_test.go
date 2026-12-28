package prefix_test

import (
	"bytes"
	"math"
	"testing"
	"time"

	legacyprefix "github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func TestRegistryCountsAndDisjointness(t *testing.T) {
	topAll := prefix.TopLevelAll()
	if len(topAll) != 10 {
		t.Fatalf("expected 10 live top-level prefixes, got %d", len(topAll))
	}

	seenTop := make(map[byte]string, len(topAll))
	for _, entry := range topAll {
		if prev, dup := seenTop[entry.Byte]; dup {
			t.Fatalf("duplicate top-level byte 0x%02x: %s and %s", entry.Byte, prev, entry.Name)
		}
		seenTop[entry.Byte] = entry.Name
		if !prefix.IsValidTopLevel(entry.Byte) {
			t.Fatalf("registered top-level prefix 0x%02x (%s) reported invalid", entry.Byte, entry.Name)
		}
		if prefix.IsLegacyReservedTopLevel(entry.Byte) {
			t.Fatalf("registered top-level prefix 0x%02x (%s) overlaps legacy reserved range", entry.Byte, entry.Name)
		}
	}

	legacyAll := legacyprefix.All()
	for _, leg := range legacyAll {
		if name, overlap := seenTop[leg.Byte]; overlap {
			t.Fatalf("v2 top-level prefix 0x%02x (%s) overlaps legacy internal/prefix %s", leg.Byte, name, leg.Name)
		}
		if prefix.IsValidTopLevel(leg.Byte) {
			t.Fatalf("legacy prefix 0x%02x (%s) must be rejected as invalid v2 top-level", leg.Byte, leg.Name)
		}
	}

	for b := 0; b <= 0x45; b++ {
		if prefix.IsValidTopLevel(byte(b)) {
			t.Fatalf("legacy reserved byte 0x%02x accepted as valid v2 top-level", b)
		}
		if !prefix.IsLegacyReservedTopLevel(byte(b)) {
			t.Fatalf("byte 0x%02x should be marked legacy reserved", b)
		}
		if err := prefix.ValidateKeyPrefix([]byte{byte(b), 0x01}); err == nil {
			t.Fatalf("ValidateKeyPrefix accepted reserved byte 0x%02x", b)
		}
	}
	if prefix.IsValidTopLevel(0xFF) || !prefix.IsLegacyReservedTopLevel(0xFF) {
		t.Fatalf("0xFF must be permanently rejected as invalid v2 top-level")
	}
	if err := prefix.ValidateKeyPrefix([]byte{0xFF}); err == nil {
		t.Fatalf("ValidateKeyPrefix accepted 0xFF")
	}

	subAll := prefix.SubKindsAll()
	if len(subAll) != 84 {
		t.Fatalf("expected 84 grouped sub-kinds, got %d", len(subAll))
	}

	expectedPerTop := map[byte]int{
		prefix.MigrationLedger:       2,
		prefix.DatasetGlobal:         12,
		prefix.Replication:           5,
		prefix.VaultAuthoritative:    27,
		prefix.VaultDerivedIndex:     22,
		prefix.VaultPrivateState:     14,
		prefix.VaultLocalAccelerator: 2,
	}
	counts := make(map[byte]int)
	seenSub := make(map[[2]byte]string, len(subAll))
	for _, sub := range subAll {
		topEntry, ok := prefix.LookupTopLevel(sub.TopLevel)
		if !ok || !topEntry.HasSubKinds {
			t.Fatalf("sub-kind %s references top-level 0x%02x without sub-kinds", sub.Name, sub.TopLevel)
		}
		pair := [2]byte{sub.TopLevel, sub.Kind}
		if prev, dup := seenSub[pair]; dup {
			t.Fatalf("duplicate sub-kind (0x%02x, 0x%02x): %s and %s", sub.TopLevel, sub.Kind, prev, sub.Name)
		}
		seenSub[pair] = sub.Name
		counts[sub.TopLevel]++
		if _, found := prefix.LookupSubKind(sub.TopLevel, sub.Kind); !found {
			t.Fatalf("LookupSubKind failed for (0x%02x, 0x%02x)", sub.TopLevel, sub.Kind)
		}
	}
	for top, want := range expectedPerTop {
		if got := counts[top]; got != want {
			t.Fatalf("top-level 0x%02x sub-kind count: got %d, want %d", top, got, want)
		}
		if got := len(prefix.SubKindsFor(top)); got != want {
			t.Fatalf("SubKindsFor(0x%02x): got %d, want %d", top, got, want)
		}
	}
}

func TestSignedTimeOrderAndRoundTrip(t *testing.T) {
	times := []int64{
		math.MinInt64,
		math.MinInt64 + 1,
		time.Time{}.UnixNano(),
		-1_000_000_000,
		-1,
		0,
		1,
		1_700_000_000_000_000_000,
		math.MaxInt64 - 1,
		math.MaxInt64,
	}

	var prevAsc [8]byte
	var prevDesc [8]byte
	for i, ts := range times {
		asc := prefix.EncodeSignedTime(ts)
		got, err := prefix.DecodeSignedTime(asc[:])
		if err != nil || got != ts {
			t.Fatalf("DecodeSignedTime(%d) = (%d, %v)", ts, got, err)
		}
		desc := prefix.EncodeInvertedSignedTime(ts)
		gotDesc, err := prefix.DecodeInvertedSignedTime(desc[:])
		if err != nil || gotDesc != ts {
			t.Fatalf("DecodeInvertedSignedTime(%d) = (%d, %v)", ts, gotDesc, err)
		}
		if i > 0 {
			if bytes.Compare(prevAsc[:], asc[:]) >= 0 {
				t.Fatalf("ascending order violated at index %d: %x >= %x", i, prevAsc, asc)
			}
			if bytes.Compare(prevDesc[:], desc[:]) <= 0 {
				t.Fatalf("descending order violated at index %d: %x <= %x", i, prevDesc, desc)
			}
		}
		prevAsc = asc
		prevDesc = desc
	}
}

func TestEscapedStringPrefixFreeOrderAndRoundTrip(t *testing.T) {
	samples := []string{
		"",
		"\x00",
		"\x00\x00",
		"\x00a",
		"a",
		"a\x00",
		"a\x00b",
		"aa",
		"alpha/beta",
		"utf8-\u00e9-\u2603",
	}

	encoded := make([][]byte, len(samples))
	for i, s := range samples {
		encoded[i] = prefix.EncodeEscapedString(nil, s)
		got, rest, err := prefix.DecodeEscapedString(append(append([]byte(nil), encoded[i]...), 'T', 'A', 'I', 'L'))
		if err != nil {
			t.Fatalf("DecodeEscapedString(%q) error: %v", s, err)
		}
		if got != s {
			t.Fatalf("DecodeEscapedString round-trip: got %q, want %q", got, s)
		}
		if string(rest) != "TAIL" {
			t.Fatalf("DecodeEscapedString trailing bytes: got %q, want TAIL", string(rest))
		}
		if i > 0 && bytes.Compare(encoded[i-1], encoded[i]) >= 0 {
			t.Fatalf("lexicographic order violated between %q (%x) and %q (%x)", samples[i-1], encoded[i-1], s, encoded[i])
		}
	}

	malformed := [][]byte{
		{},
		{0x00},
		{'a', 0x00, 0x01, 0x00, 0x00},
		{'a', 'b'},
	}
	for _, raw := range malformed {
		if _, _, err := prefix.DecodeEscapedString(raw); err == nil {
			t.Fatalf("expected error for malformed escaped string %x", raw)
		}
	}
}

func TestPrefixUpperBoundAndWeightComplement(t *testing.T) {
	if got := prefix.PrefixUpperBound(nil); got != nil {
		t.Fatalf("empty prefix upper bound: got %x, want nil", got)
	}
	if got := prefix.PrefixUpperBound([]byte{0xFF, 0xFF}); got != nil {
		t.Fatalf("all-0xFF upper bound: got %x, want nil", got)
	}
	got := prefix.PrefixUpperBound([]byte{0x50, 0xAA, 0xFF, 0xFF})
	want := []byte{0x50, 0xAB}
	if !bytes.Equal(got, want) {
		t.Fatalf("PrefixUpperBound loose or wrong: got %x, want %x", got, want)
	}

	if c := prefix.WeightComplement(1.0); c != 0 {
		t.Fatalf("WeightComplement(1.0) = %d, want 0", c)
	}
	if c := prefix.WeightComplement(2.5); c != 0 {
		t.Fatalf("WeightComplement(2.5) = %d, want 0", c)
	}
	if c := prefix.WeightComplement(0.0); c != math.MaxUint32 {
		t.Fatalf("WeightComplement(0.0) = %d, want MaxUint32", c)
	}
	if c := prefix.WeightComplement(float32(math.NaN())); c != math.MaxUint32 {
		t.Fatalf("WeightComplement(NaN) = %d, want MaxUint32", c)
	}
	if prefix.WeightComplement(0.9) >= prefix.WeightComplement(0.5) {
		t.Fatalf("higher weight must produce smaller complement")
	}
}

func TestKeyBuildersParsersAndPolicies(t *testing.T) {
	scope := prefix.Scope{
		DatasetID:     prefix.ID16{1, 2, 3, 4},
		VaultID:       prefix.ID16{5, 6, 7, 8},
		IncarnationID: prefix.ID16{9, 10, 11, 12},
	}
	idA := prefix.ID16{0x11, 0x22}
	idB := prefix.ID16{0x33, 0x44}
	space := prefix.Hash32{0xAA, 0xBB}

	hk := prefix.HeaderV2Key(scope, idA)
	gotScope, gotID, err := prefix.ParseHeaderV2Key(hk)
	if err != nil || gotScope != scope || gotID != idA {
		t.Fatalf("ParseHeaderV2Key failed: (%v, %v, %v)", gotScope, gotID, err)
	}

	ak := prefix.AssocEdgeKey(scope, idA, 0x0004, idB)
	gs, src, rel, dst, err := prefix.ParseAssocEdgeKey(ak)
	if err != nil || gs != scope || src != idA || rel != 0x0004 || dst != idB {
		t.Fatalf("ParseAssocEdgeKey failed: %v", err)
	}

	sk := prefix.SupersedeDeclKey(scope, idA, idB)
	gs, pred, succ, err := prefix.ParseSupersedeDeclKey(sk)
	if err != nil || gs != scope || pred != idA || succ != idB {
		t.Fatalf("ParseSupersedeDeclKey failed: %v", err)
	}

	ek := prefix.EntityTimelineRevKey(scope, "acme\x00corp", -42, idA)
	gs, ent, ts, id, err := prefix.ParseEntityTimelineRevKey(ek)
	if err != nil || gs != scope || ent != "acme\x00corp" || ts != -42 || id != idA {
		t.Fatalf("ParseEntityTimelineRevKey failed: %v", err)
	}

	ck := prefix.CoOccurrenceKey(scope, "zeta", "alpha")
	gs, a, b, err := prefix.ParseCoOccurrenceKey(ck)
	if err != nil || gs != scope || a != "alpha" || b != "zeta" {
		t.Fatalf("ParseCoOccurrenceKey canonicalization failed: (%q, %q, %v)", a, b, err)
	}

	vk := prefix.VectorKey(scope, space, idA)
	gs, sp, vid, err := prefix.ParseVectorKey(vk)
	if err != nil || gs != scope || sp != space || vid != idA {
		t.Fatalf("ParseVectorKey failed: %v", err)
	}

	ok := prefix.OrderedVectorDeltaKey(scope, space, 77, idA)
	gs, sp, seq, vid, err := prefix.ParseOrderedVectorDeltaKey(ok)
	if err != nil || gs != scope || sp != space || seq != 77 || vid != idA {
		t.Fatalf("ParseOrderedVectorDeltaKey failed: %v", err)
	}

	pk := prefix.FTSPostingKey(scope, "term", 2, idA)
	gs, term, field, fid, err := prefix.ParseFTSPostingKey(pk)
	if err != nil || gs != scope || term != "term" || field != 2 || fid != idA {
		t.Fatalf("ParseFTSPostingKey failed: %v", err)
	}

	pruneRng := prefix.ReplicationPruneRange(1, math.MaxUint64)
	if bytes.Compare(pruneRng.Upper, prefix.ReplicationMetaKey()) >= 0 {
		t.Fatalf("ReplicationPruneRange escaped entry sub-range: upper=%x meta=%x", pruneRng.Upper, prefix.ReplicationMetaKey())
	}
	if bytes.Compare(pruneRng.Upper, prefix.ReplicationHaltKey()) >= 0 {
		t.Fatalf("ReplicationPruneRange reached repl_halt")
	}

	if prefix.SnapshotIncludesKey(prefix.NodeRootKey()) {
		t.Fatalf("snapshot must exclude NodeRoot")
	}
	if prefix.SnapshotIncludesKey(prefix.MigrationRowKey(1)) {
		t.Fatalf("snapshot must exclude MigrationLedger")
	}
	if prefix.SnapshotIncludesKey(prefix.ReplicationEntryKey(1)) {
		t.Fatalf("snapshot must exclude ReplicationEntry")
	}
	if prefix.SnapshotIncludesKey(prefix.ReplicationHaltKey()) {
		t.Fatalf("snapshot must NEVER include ReplicationHalt")
	}
	if !prefix.SnapshotIncludesKey(prefix.ReplicationMetaKey()) {
		t.Fatalf("snapshot must include ReplicationMeta")
	}
	if prefix.SnapshotIncludesKey(prefix.HNSWManifestKey(scope, space)) {
		t.Fatalf("snapshot must exclude VaultLocalAccelerator")
	}
	if !prefix.SnapshotIncludesKey(hk) || !prefix.SnapshotIncludesKey(prefix.VaultStatsKey(scope)) || !prefix.SnapshotIncludesKey(prefix.AdvisoryLeaseKey(scope, idA)) {
		t.Fatalf("snapshot must include 0x50, 0x51, 0x52")
	}

	clearRanges := prefix.VaultClearRanges(scope)
	if len(clearRanges) != 4 {
		t.Fatalf("expected 4 clear ranges")
	}
	exportRange := prefix.VaultExportRange(scope)
	if bytes.Compare(hk, exportRange.Lower) < 0 || bytes.Compare(hk, exportRange.Upper) >= 0 {
		t.Fatalf("HeaderV2 key must fall inside VaultExportRange")
	}
	if bytes.Compare(ck, exportRange.Lower) < 0 || bytes.Compare(ck, exportRange.Upper) >= 0 {
		t.Fatalf("CoOccurrence key must fall inside VaultExportRange")
	}
	leaseKey := prefix.AdvisoryLeaseKey(scope, idA)
	if bytes.Compare(leaseKey, exportRange.Lower) >= 0 && bytes.Compare(leaseKey, exportRange.Upper) < 0 {
		t.Fatalf("AdvisoryLease key must be excluded from VaultExportRange")
	}
}
