package codec_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/scrypster/muninndb/internal/v2/codec"
)

func TestEnvelopeCRC32CTamperAndLimits(t *testing.T) {
	payload := []byte("hello-muninn-v2-envelope")
	raw, err := codec.EncodeEnvelope(codec.KindNodeRoot, codec.CurrentVersion, payload)
	if err != nil {
		t.Fatalf("EncodeEnvelope failed: %v", err)
	}
	got, err := codec.DecodeEnvelope(raw, codec.KindNodeRoot, codec.CurrentVersion)
	if err != nil {
		t.Fatalf("DecodeEnvelope failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %q, want %q", got, payload)
	}

	if _, err := codec.DecodeEnvelope(raw, codec.KindHeaderV2, codec.CurrentVersion); !errors.Is(err, codec.ErrPrefixKindMismatch) {
		t.Fatalf("expected ErrPrefixKindMismatch, got %v", err)
	}
	if _, err := codec.DecodeEnvelope(raw, codec.KindNodeRoot, codec.CurrentVersion+1); !errors.Is(err, codec.ErrUnsupportedVersion) {
		t.Fatalf("expected ErrUnsupportedVersion, got %v", err)
	}

	for i := range raw {
		tampered := append([]byte(nil), raw...)
		tampered[i] ^= 0x01
		if _, err := codec.DecodeEnvelope(tampered, codec.KindNodeRoot, codec.CurrentVersion); err == nil {
			t.Fatalf("tampering byte %d was not rejected", i)
		}
	}

	oversized := make([]byte, codec.MaxPayloadLen+1)
	if _, err := codec.EncodeEnvelope(codec.KindNodeRoot, codec.CurrentVersion, oversized); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("expected ErrPayloadTooLarge, got %v", err)
	}
}

func TestHeaderV2TimePresenceMaskZeroTimePreservation(t *testing.T) {
	empty := &codec.HeaderV2{
		ID:           [16]byte{1, 2, 3},
		RecordRev:    1,
		BodyRev:      1,
		InputRev:     1,
		DenseOrdinal: 42,
		State:        codec.StateActive,
		Trust:        codec.TrustVerified,
		MemoryType:   codec.TypeDecision,
		Concept:      "empty-times",
	}
	rawEmpty, err := codec.EncodeHeaderV2(empty)
	if err != nil {
		t.Fatalf("EncodeHeaderV2 empty failed: %v", err)
	}
	decEmpty, err := codec.DecodeHeaderV2(rawEmpty)
	if err != nil {
		t.Fatalf("DecodeHeaderV2 empty failed: %v", err)
	}
	if decEmpty.TimePresenceMask != 0 || decEmpty.HasCreatedAt() || decEmpty.HasValidUntil() || decEmpty.HasLastAccess() {
		t.Fatalf("expected zero TimePresenceMask, got %08b", decEmpty.TimePresenceMask)
	}

	sentinelInstant := time.Time{}.UnixNano()
	special := &codec.HeaderV2{
		ID:             [16]byte{4, 5, 6},
		RecordRev:      7,
		BodyRev:        3,
		InputRev:       2,
		DenseOrdinal:   99,
		State:          codec.StateSoftDeleted,
		Ownership:      codec.OwnershipUpsert,
		HasOwnerHash:   true,
		OwnerHash:      [32]byte{0xAA, 0xBB},
		Trust:          codec.TrustExternal,
		MemoryType:     codec.TypeConstraint,
		Classification: 512,
		AccessCount:    12,
		Confidence:     0.85,
		Relevance:      0.65,
		Stability:      14.5,
		Importance:     0.75,
		LineageID:      [16]byte{9, 8, 7},
		Concept:        "zero-time-and-sentinel",
		CreatedBy:      "agent-1",
		Tags:           []string{"due:2026-07-01", "tier:core"},
		Summary:        "summary text",
		KeyPoints:      []string{"kp1", "kp2"},
		TypeLabel:      "arch_decision",
	}
	special.SetCreatedAt(0)
	special.SetUpdatedAt(sentinelInstant)
	special.SetLastAccess(math.MinInt64)
	special.SetValidFrom(sentinelInstant)
	special.SetValidUntil(0)
	special.SetDeletedAt(math.MaxInt64)

	rawSpecial, err := codec.EncodeHeaderV2(special)
	if err != nil {
		t.Fatalf("EncodeHeaderV2 special failed: %v", err)
	}
	decSpecial, err := codec.DecodeHeaderV2(rawSpecial)
	if err != nil {
		t.Fatalf("DecodeHeaderV2 special failed: %v", err)
	}
	if !reflect.DeepEqual(decSpecial, special) {
		t.Fatalf("HeaderV2 round-trip mismatch:\ngot:  %+v\nwant: %+v", decSpecial, special)
	}
	if !decSpecial.HasCreatedAt() || decSpecial.CreatedAtNs != 0 {
		t.Fatalf("epoch-zero CreatedAt lost presence")
	}
	if !decSpecial.HasUpdatedAt() || decSpecial.UpdatedAtNs != sentinelInstant {
		t.Fatalf("ERF sentinel instant aliased on UpdatedAt")
	}
	if !decSpecial.HasValidUntil() || decSpecial.ValidUntilNs != 0 {
		t.Fatalf("epoch-zero ValidUntil lost presence")
	}
}

func TestBodyV2SEC21PreDecompressionGuardAndZstdBomb(t *testing.T) {
	shortContent := []byte("small uncompressed body")
	rawShort, err := codec.EncodeBodyV2(shortContent, true)
	if err != nil {
		t.Fatalf("EncodeBodyV2 short failed: %v", err)
	}
	decShort, err := codec.DecodeBodyV2(rawShort)
	if err != nil {
		t.Fatalf("DecodeBodyV2 short failed: %v", err)
	}
	if decShort.Compressed || !bytes.Equal(decShort.Content, shortContent) {
		t.Fatalf("unexpected short decode: compressed=%v content=%q", decShort.Compressed, decShort.Content)
	}

	largeContent := bytes.Repeat([]byte("muninn-v2-compressible-body-"), 600)
	largeContent = largeContent[:codec.MaxBodyRawLen]
	rawLarge, err := codec.EncodeBodyV2(largeContent, true)
	if err != nil {
		t.Fatalf("EncodeBodyV2 max failed: %v", err)
	}
	decLarge, err := codec.DecodeBodyV2(rawLarge)
	if err != nil {
		t.Fatalf("DecodeBodyV2 max failed: %v", err)
	}
	if !decLarge.Compressed || !bytes.Equal(decLarge.Content, largeContent) {
		t.Fatalf("large body round-trip failed: compressed=%v len=%d", decLarge.Compressed, len(decLarge.Content))
	}

	tooBig := make([]byte, codec.MaxBodyRawLen+1)
	if _, err := codec.EncodeBodyV2(tooBig, true); !errors.Is(err, codec.ErrBodyTooLarge) {
		t.Fatalf("expected ErrBodyTooLarge on encode, got %v", err)
	}

	tamperedHeaderPayload := make([]byte, 1+4+8)
	tamperedHeaderPayload[0] = codec.BodyFlagZstd
	binary.BigEndian.PutUint32(tamperedHeaderPayload[1:5], codec.MaxBodyRawLen+1)
	copy(tamperedHeaderPayload[5:], []byte("not-zstd"))
	tamperedEnv, err := codec.EncodeEnvelope(codec.KindBodyV2, codec.CurrentVersion, tamperedHeaderPayload)
	if err != nil {
		t.Fatalf("EncodeEnvelope failed: %v", err)
	}
	if _, err := codec.DecodeBodyV2(tamperedEnv); !errors.Is(err, codec.ErrBodyTooLarge) {
		t.Fatalf("expected ErrBodyTooLarge BEFORE zstd decode on RawLen > 16384, got %v", err)
	}

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	defer enc.Close()
	bombRaw := make([]byte, 64*1024)
	bombCompressed := enc.EncodeAll(bombRaw, nil)
	bombPayload := make([]byte, 1+4+len(bombCompressed))
	bombPayload[0] = codec.BodyFlagZstd
	binary.BigEndian.PutUint32(bombPayload[1:5], codec.MaxBodyRawLen)
	copy(bombPayload[5:], bombCompressed)
	bombEnv, err := codec.EncodeEnvelope(codec.KindBodyV2, codec.CurrentVersion, bombPayload)
	if err != nil {
		t.Fatalf("EncodeEnvelope bomb: %v", err)
	}
	if _, err := codec.DecodeBodyV2(bombEnv); !errors.Is(err, codec.ErrBodyTooLarge) {
		t.Fatalf("expected ErrBodyTooLarge on zstd bomb, got %v", err)
	}

	var streamedBuf bytes.Buffer
	streamEnc, err := zstd.NewWriter(&streamedBuf)
	if err != nil {
		t.Fatalf("zstd stream writer: %v", err)
	}
	if _, err := streamEnc.Write(bombRaw); err != nil {
		t.Fatalf("stream write: %v", err)
	}
	if err := streamEnc.Close(); err != nil {
		t.Fatalf("stream close: %v", err)
	}
	streamedPayload := make([]byte, 1+4+streamedBuf.Len())
	streamedPayload[0] = codec.BodyFlagZstd
	binary.BigEndian.PutUint32(streamedPayload[1:5], codec.MaxBodyRawLen)
	copy(streamedPayload[5:], streamedBuf.Bytes())
	streamedEnv, err := codec.EncodeEnvelope(codec.KindBodyV2, codec.CurrentVersion, streamedPayload)
	if err != nil {
		t.Fatalf("EncodeEnvelope streamed bomb: %v", err)
	}
	if _, err := codec.DecodeBodyV2(streamedEnv); !errors.Is(err, codec.ErrBodyTooLarge) {
		t.Fatalf("expected ErrBodyTooLarge on undeclared-FCS zstd bomb, got %v", err)
	}
}

func TestAllRecordCodecsRoundTrip(t *testing.T) {
	rawVec := codec.Vector{
		InputRev:  3,
		VectorSeq: 12,
		Origin:    codec.VectorOriginCaller,
		Dim:       2560,
		Codec:     codec.VectorCodecRawFloat32,
		Float32:   make([]float32, 2560),
	}
	rawVec.Float32[0] = 0.5
	rawVec.Float32[2559] = -0.25
	encVec, err := codec.EncodeVector(rawVec)
	if err != nil {
		t.Fatalf("EncodeVector 2560-dim: %v", err)
	}
	decVec, err := codec.DecodeVector(encVec)
	if err != nil || !reflect.DeepEqual(decVec, rawVec) {
		t.Fatalf("DecodeVector mismatch: %v", err)
	}

	badZeroVec := rawVec
	badZeroVec.Float32 = make([]float32, 2560)
	if _, err := codec.EncodeVector(badZeroVec); !errors.Is(err, codec.ErrInvalidVector) {
		t.Fatalf("all-zero vector must be rejected, got %v", err)
	}
	badDimVec := codec.Vector{Origin: codec.VectorOriginCaller, Dim: 0, Codec: codec.VectorCodecRawFloat32}
	if _, err := codec.EncodeVector(badDimVec); !errors.Is(err, codec.ErrInvalidVector) {
		t.Fatalf("dim=0 vector must be rejected, got %v", err)
	}

	legacyVec := codec.Vector{
		InputRev:  1,
		VectorSeq: 2,
		Origin:    codec.VectorOriginLegacyUnattributed,
		Dim:       4,
		Codec:     codec.VectorCodecLegacyInt8Affine,
		Scale:     0.01,
		Offset:    -0.5,
		Int8:      []int8{-128, -1, 0, 127},
	}
	encLegacyVec, err := codec.EncodeVector(legacyVec)
	if err != nil {
		t.Fatalf("EncodeVector legacy int8: %v", err)
	}
	decLegacyVec, err := codec.DecodeVector(encLegacyVec)
	if err != nil || !reflect.DeepEqual(decLegacyVec, legacyVec) {
		t.Fatalf("DecodeVector legacy int8 mismatch: %v", err)
	}

	edge := codec.AssocEdge{
		RelType:           codec.RelContradicts,
		Weight:            0.95,
		Confidence:        0.8,
		PeakWeight:        1.0,
		CoActivationCount: 4,
		TimePresenceMask:  codec.AssocTimeCreated | codec.AssocTimeLastActivated | codec.AssocTimeRestored,
		CreatedAtNs:       time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano(),
		LastActivatedAtNs: time.Date(2201, 6, 15, 0, 0, 0, 0, time.UTC).UnixNano(),
		RestoredAtNs:      0,
	}
	encEdge, err := codec.EncodeAssocEdge(edge)
	if err != nil {
		t.Fatalf("EncodeAssocEdge: %v", err)
	}
	decEdge, err := codec.DecodeAssocEdge(encEdge)
	if err != nil || !reflect.DeepEqual(decEdge, edge) {
		t.Fatalf("DecodeAssocEdge mismatch: %+v vs %+v (%v)", decEdge, edge, err)
	}

	lm := codec.LineageMember{LineageID: [16]byte{1}, Order: 99, MemberRev: 5}
	b, err := codec.EncodeLineageMember(lm)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeLineageMember(b); err != nil || got != lm {
		t.Fatalf("LineageMember mismatch: %+v (%v)", got, err)
	}

	lh := codec.LineageHead{LineageID: [16]byte{1}, CanonicalHead: [16]byte{2}, HeadRev: 10, State: codec.LineageStateClean, MemberCount: 1001, NextOrder: 1001}
	b, err = codec.EncodeLineageHead(lh)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeLineageHead(b); err != nil || got != lh {
		t.Fatalf("LineageHead mismatch: %+v (%v)", got, err)
	}

	sd := codec.SupersedeDecl{PredID: [16]byte{1}, SuccID: [16]byte{2}, LineageID: [16]byte{3}, Kind: codec.SupersedeKindEvolve, DeclaredAtNs: 12345, Reason: "updated fact"}
	b, err = codec.EncodeSupersedeDecl(sd)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeSupersedeDecl(b); err != nil || got != sd {
		t.Fatalf("SupersedeDecl mismatch: %+v (%v)", got, err)
	}

	lc := codec.LineageConflict{LineageID: [16]byte{1}, Kind: codec.ConflictMultiSuccessorFork, ForkPointID: [16]byte{2}, BranchIDs: [][16]byte{{3}, {4}}, DetectedAtNs: 999, Rev: 2}
	b, err = codec.EncodeLineageConflict(lc)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeLineageConflict(b); err != nil || !reflect.DeepEqual(got, lc) {
		t.Fatalf("LineageConflict mismatch: %+v (%v)", got, err)
	}

	lp := codec.LineagePath{ParentIDs: [][16]byte{{1}, {2}}, HasValidFrom: true, ValidFromNs: 100, HasValidUntil: true, ValidUntilNs: 200, State: codec.StateSoftDeleted}
	b, err = codec.EncodeLineagePath(lp)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeLineagePath(b); err != nil || !reflect.DeepEqual(got, lp) {
		t.Fatalf("LineagePath mismatch: %+v (%v)", got, err)
	}

	vs := codec.VaultStats{Total: 5000, Retired: 4100, NextOrdinal: 6000, FTSVersion: 1}
	b, err = codec.EncodeVaultStats(vs)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeVaultStats(b); err != nil || got != vs {
		t.Fatalf("VaultStats mismatch: %+v (%v)", got, err)
	}

	var page codec.RetiredBitmapPage
	for _, bit := range []uint16{0, 1, 63, 64, 2048, 4095} {
		page.Set(bit)
	}
	if page.Count() != 6 {
		t.Fatalf("expected 6 retired bits, got %d", page.Count())
	}
	pIdx, bit := codec.RetiredPageAndBit(4096 + 7)
	if pIdx != 1 || bit != 7 {
		t.Fatalf("RetiredPageAndBit(4103) = (%d, %d)", pIdx, bit)
	}
	b, err = codec.EncodeRetiredBitmapPage(page)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeRetiredBitmapPage(b); err != nil || got != page {
		t.Fatalf("RetiredBitmapPage mismatch: %v", err)
	}

	ledger := codec.FTSDocLedger{
		DocLen: 5,
		Terms: []codec.FTSTermEntry{
			{Term: "alpha", FieldCounts: [5]uint16{0, 2, 1, 0, 0}},
			{Term: "beta", FieldCounts: [5]uint16{0, 0, 0, 2, 0}},
		},
	}
	b, err = codec.EncodeFTSDocLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeFTSDocLedger(b); err != nil || !reflect.DeepEqual(got, ledger) {
		t.Fatalf("FTSDocLedger mismatch: %+v (%v)", got, err)
	}

	ftsSt := codec.FTSStats{TotalDocs: 10, TotalTokenLen: 250, VocabSize: 80}
	b, err = codec.EncodeFTSStats(ftsSt)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeFTSStats(b); err != nil || got != ftsSt {
		t.Fatalf("FTSStats mismatch: %+v (%v)", got, err)
	}

	co := codec.CoOccurrence{Count: 7, FirstSeenNs: 10, LastSeenNs: 20}
	b, err = codec.EncodeCoOccurrence(co)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeCoOccurrence(b); err != nil || got != co {
		t.Fatalf("CoOccurrence mismatch: %+v (%v)", got, err)
	}

	sp1 := codec.SpaceSpec{Provider: "openai", EndpointID: "ep-1", Model: "embed-v3", ModelRev: "r1", Dim: 2560, Pooling: "mean", QueryPrefix: "query: ", PassagePrefix: "passage: ", Normalization: "l2"}
	sp2 := sp1
	sp2.QueryPrefix = "search: "
	if sp1.SpaceID() == sp2.SpaceID() {
		t.Fatalf("SpaceSpec with different QueryPrefix must produce distinct SpaceID")
	}
	b, err = codec.EncodeSpaceSpec(sp1)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeSpaceSpec(b); err != nil || got != sp1 {
		t.Fatalf("SpaceSpec mismatch: %+v (%v)", got, err)
	}

	asp := codec.ActiveSpacePtr{HasServing: true, ServingSpaceID: sp1.SpaceID(), HasDesired: true, DesiredSpaceID: sp2.SpaceID(), Epoch: 3, UpdatedAtNs: 555}
	b, err = codec.EncodeActiveSpacePtr(asp)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeActiveSpacePtr(b); err != nil || got != asp {
		t.Fatalf("ActiveSpacePtr mismatch: %+v (%v)", got, err)
	}

	mr := codec.MigrationLedgerRow{ID: 1, Name: "init_v2", AppliedAtNs: 777}
	b, err = codec.EncodeMigrationLedgerRow(mr)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeMigrationLedgerRow(b); err != nil || got != mr {
		t.Fatalf("MigrationLedgerRow mismatch: %+v (%v)", got, err)
	}

	ip := codec.ImportProvenance{SrcSchema: 2, SrcMigVer: 7, SrcDigest: [32]byte{1, 2}, CutoverPos: 50, LegacyFiles: []codec.LegacyFileMeta{{Name: "CURRENT", Size: 16, CTimeNs: 100, Inode: 9}}}
	b, err = codec.EncodeImportProvenance(ip)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeImportProvenance(b); err != nil || !reflect.DeepEqual(got, ip) {
		t.Fatalf("ImportProvenance mismatch: %+v (%v)", got, err)
	}

	re := codec.ReplicationEntry{
		Seq: 1, Term: 2, HistoryID: [16]byte{7}, TimestampNs: 1000, PrevDigest: [32]byte{8},
		Ops: []codec.ReplicationOp{{Kind: codec.ReplOpSet, Key: []byte{0x50, 1}, Value: []byte{1, 2, 3}}},
	}
	re.EntryDigest = re.ComputeEntryDigest()
	b, err = codec.EncodeReplicationEntry(re)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeReplicationEntry(b); err != nil || !reflect.DeepEqual(got, re) {
		t.Fatalf("ReplicationEntry mismatch: %+v (%v)", got, err)
	}

	rm := codec.ReplicationMeta{Term: 3, VotedFor: "node-a", AppliedSeq: 10, AppliedDigest: [32]byte{1}, HeadSeq: 12, HeadDigest: [32]byte{2}, PruneFloor: 4, HandoffID: [16]byte{9}}
	b, err = codec.EncodeReplicationMeta(rm)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeReplicationMeta(b); err != nil || got != rm {
		t.Fatalf("ReplicationMeta mismatch: %+v (%v)", got, err)
	}

	rh := codec.ReplHalt{Reason: "diverged", PositionKind: "apply_cursor", LocalSeq: 99, LocalDigest: [32]byte{3}, LeaderID: "cortex-1", LeaderTerm: 4, RecordedAtNs: 888}
	b, err = codec.EncodeReplHalt(rh)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeReplHalt(b); err != nil || got != rh {
		t.Fatalf("ReplHalt mismatch: %+v (%v)", got, err)
	}

	nr := codec.NodeRoot{Format: 2, MinReader: 2, ActiveDataset: [16]byte{1}, ActiveSeq: 42, HistoryID: [16]byte{2}, RootRev: 42}
	b, err = codec.EncodeNodeRoot(nr)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeNodeRoot(b); err != nil || got != nr {
		t.Fatalf("NodeRoot mismatch: %+v (%v)", got, err)
	}
}
