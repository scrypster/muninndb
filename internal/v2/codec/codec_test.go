package codec_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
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

	rm := codec.ReplicationMeta{Term: 3, LeaderID: "cortex-1", VotedFor: "node-a", AppliedSeq: 10, AppliedDigest: [32]byte{1}, HeadSeq: 12, HeadDigest: [32]byte{2}, PruneFloor: 4, HandoffID: [16]byte{9}, ProofGen: 5}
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

	nr := codec.NodeRoot{Format: 2, MinReader: 2, ActiveDataset: [16]byte{1}, PhysicalDataset: [16]byte{3}, ActiveSeq: 42, HistoryID: [16]byte{2}, RootRev: 42}
	b, err = codec.EncodeNodeRoot(nr)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeNodeRoot(b); err != nil || got != nr {
		t.Fatalf("NodeRoot mismatch: %+v (%v)", got, err)
	}

	ds := codec.DigestState{
		Stage:             1,
		InputRev:          2,
		StageRev:          3,
		Status:            1,
		UpdatedAtNs:       500,
		ProviderGen:       4,
		ClaimToken:        "claim-7",
		LeaderTerm:        9,
		Detail:            "ok",
		FencedInputRev:    2,
		FencedProviderGen: 5,
		FencedLeaderTerm:  10,
		FencedClaimToken:  "claim-8",
	}
	b, err = codec.EncodeDigestState(ds)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeDigestState(b); err != nil || got != ds {
		t.Fatalf("DigestState mismatch: %+v (%v)", got, err)
	}

	prov := codec.ProvenanceRecord{Event: "fork_decl_withdrawn", LineageID: [16]byte{1}, PredID: [16]byte{2}, SuccID: [16]byte{3}, Actor: "operator", RecordedAtNs: 999, Detail: "unlink"}
	b, err = codec.EncodeProvenance(prov)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeProvenance(b); err != nil || got != prov {
		t.Fatalf("ProvenanceRecord mismatch: %+v (%v)", got, err)
	}

	job := codec.WorkJob{Stage: 2, SpaceID: [32]byte{5}, EngramID: [16]byte{6}, InputRev: 3, ClaimToken: "tok-1", ProviderGen: 2, LeaderTerm: 4, ClaimedAtNs: 1234, DueAtNs: 5678, InvalidatedFields: codec.EnrichFieldTags | codec.EnrichFieldSummary}
	b, err = codec.EncodeWorkJob(job)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeWorkJob(b); err != nil || got != job {
		t.Fatalf("WorkJob mismatch: %+v (%v)", got, err)
	}

	cp := codec.ReplicationChainProof{Seq: 12, Term: 3, HistoryID: [16]byte{7}, PrevDigest: [32]byte{8}, EntryDigest: [32]byte{9}}
	b, err = codec.EncodeReplicationChainProof(cp)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := codec.DecodeReplicationChainProof(b); err != nil || got != cp {
		t.Fatalf("ReplicationChainProof mismatch: %+v (%v)", got, err)
	}

	if err := codec.ValidateEnvelope(b); err != nil {
		t.Fatalf("ValidateEnvelope valid failed: %v", err)
	}
	if err := codec.ValidateEnvelope([]byte("raw-non-m2-bytes")); err == nil {
		t.Fatalf("ValidateEnvelope must reject non-M2 bytes")
	}
	badKind, _ := codec.EncodeEnvelope(0xFE, codec.CurrentVersion, nil)
	if err := codec.ValidateEnvelope(badKind); !errors.Is(err, codec.ErrPrefixKindMismatch) {
		t.Fatalf("ValidateEnvelope unregistered kind: got %v, want ErrPrefixKindMismatch", err)
	}

	overflowLease := codec.AdvisoryLease{Owner: "agent-a", HeartbeatNs: 100, TTLNs: math.MaxInt64}
	if !overflowLease.Live(200) {
		t.Fatalf("P2-13: lease with MaxInt64 TTL must remain live at now=200 (must not wrap negative)")
	}
	if !overflowLease.Live(math.MaxInt64) {
		t.Fatalf("P2-13: lease with Heartbeat=100 + MaxInt64 TTL must remain live at MaxInt64")
	}
	if overflowLease.ExpiresAtNs() != math.MaxInt64 {
		t.Fatalf("ExpiresAtNs overflow must saturate to MaxInt64, got %d", overflowLease.ExpiresAtNs())
	}

	if !(codec.SpaceSpec{Dim: 4}).IsDimensionStub() {
		t.Fatalf("dimension-only SpaceSpec must report IsDimensionStub=true")
	}
	if sp1.IsDimensionStub() {
		t.Fatalf("full SpaceSpec must report IsDimensionStub=false")
	}

	scope := prefix.Scope{DatasetID: prefix.ID16{1}, VaultID: prefix.ID16{2}, IncarnationID: prefix.ID16{3}}
	id1 := prefix.ID16{0x11}
	id2 := prefix.ID16{0x22}
	hdr := &codec.HeaderV2{ID: [16]byte(id1), RecordRev: 1, BodyRev: 1, InputRev: 1, State: codec.StateActive}
	hdrEnc, err := codec.EncodeHeaderV2(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.HeaderV2Key(scope, id1), hdrEnc); err != nil {
		t.Fatalf("valid HeaderV2 key+envelope rejected: %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.HeaderV2Key(scope, id1), codec.EncodeMarker()); !errors.Is(err, codec.ErrPrefixKindMismatch) {
		t.Fatalf("marker at HeaderV2 key must fail ErrPrefixKindMismatch, got %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.HeaderV2Key(scope, id2), hdrEnc); !errors.Is(err, codec.ErrMalformedPayload) {
		t.Fatalf("HeaderV2 ID mismatch must fail ErrMalformedPayload, got %v", err)
	}
	metaEnc, err := codec.EncodeReplicationMeta(rm)
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateKeyAndEnvelope(prefix.ReplicationMetaKey(), metaEnc); err != nil {
		t.Fatalf("snapshot ReplicationMeta validation failed: %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.ReplicationMetaKey(), metaEnc); !errors.Is(err, prefix.ErrInvalidTopLevel) {
		t.Fatalf("ReplicationMeta must be rejected as ReplOpSet key, got %v", err)
	}

	entAEnc, err := codec.EncodeEntityRecord(codec.EntityRecord{Name: "alpha", EntityType: "tech", Confidence: 1, MentionCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	entBEnc, err := codec.EncodeEntityRecord(codec.EntityRecord{Name: "beta", EntityType: "tech", Confidence: 1, MentionCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.EntityKey(scope, "alpha"), entAEnc); err != nil {
		t.Fatalf("matching Entity key+payload rejected: %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.EntityKey(scope, "alpha"), entBEnc); !errors.Is(err, codec.ErrMalformedPayload) {
		t.Fatalf("mismatched Entity key+payload must fail ErrMalformedPayload, got %v", err)
	}
	if err := codec.ValidateKeyAndEnvelope(prefix.EntityKey(scope, "alpha"), entBEnc); !errors.Is(err, codec.ErrMalformedPayload) {
		t.Fatalf("snapshot mismatched Entity key+payload must fail ErrMalformedPayload, got %v", err)
	}

	relEnc, err := codec.EncodeRelationshipRecord(codec.RelationshipRecord{From: "alpha", Predicate: "uses", To: "beta", Confidence: 1})
	if err != nil {
		t.Fatal(err)
	}
	relWrongEnc, err := codec.EncodeRelationshipRecord(codec.RelationshipRecord{From: "gamma", Predicate: "uses", To: "beta", Confidence: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.RelationshipKey(scope, id1, "alpha", "uses", "beta"), relEnc); err != nil {
		t.Fatalf("matching Relationship key+payload rejected: %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.RelationshipKey(scope, id1, "alpha", "uses", "beta"), relWrongEnc); !errors.Is(err, codec.ErrMalformedPayload) {
		t.Fatalf("mismatched Relationship key+payload must fail ErrMalformedPayload, got %v", err)
	}
	if err := codec.ValidateKeyAndEnvelope(prefix.RelationshipKey(scope, id1, "alpha", "uses", "beta"), relWrongEnc); !errors.Is(err, codec.ErrMalformedPayload) {
		t.Fatalf("snapshot mismatched Relationship key+payload must fail ErrMalformedPayload, got %v", err)
	}

	archEnc, err := codec.EncodeAssocEdge(codec.AssocEdge{RelType: codec.RelContradicts, Weight: 0.5, Confidence: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.ArchiveAssocKey(scope, id1, uint16(codec.RelRelatesTo), id2), archEnc); !errors.Is(err, codec.ErrMalformedPayload) {
		t.Fatalf("mismatched ArchiveAssoc key+payload must fail ErrMalformedPayload, got %v", err)
	}
}

func encodeRawWorkJobEnvelope(t *testing.T, j codec.WorkJob) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteByte(j.Stage)
	buf.Write(j.SpaceID[:])
	buf.Write(j.EngramID[:])
	var u64 [8]byte
	binary.BigEndian.PutUint64(u64[:], j.InputRev)
	buf.Write(u64[:])
	var u32 [4]byte
	binary.BigEndian.PutUint32(u32[:], uint32(len(j.ClaimToken)))
	buf.Write(u32[:])
	buf.WriteString(j.ClaimToken)
	binary.BigEndian.PutUint64(u64[:], j.ProviderGen)
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], j.LeaderTerm)
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], uint64(j.ClaimedAtNs))
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], uint64(j.DueAtNs))
	buf.Write(u64[:])
	var u16 [2]byte
	binary.BigEndian.PutUint16(u16[:], j.InvalidatedFields)
	buf.Write(u16[:])
	raw, err := codec.EncodeEnvelope(codec.KindWorkJob, codec.CurrentVersion, buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func encodeRawDigestStateEnvelope(t *testing.T, d codec.DigestState) []byte {
	t.Helper()
	var buf bytes.Buffer
	var u64 [8]byte
	var u32 [4]byte
	buf.WriteByte(d.Stage)
	binary.BigEndian.PutUint64(u64[:], d.InputRev)
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], d.StageRev)
	buf.Write(u64[:])
	buf.WriteByte(d.Status)
	binary.BigEndian.PutUint64(u64[:], uint64(d.UpdatedAtNs))
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], d.ProviderGen)
	buf.Write(u64[:])
	binary.BigEndian.PutUint32(u32[:], uint32(len(d.ClaimToken)))
	buf.Write(u32[:])
	buf.WriteString(d.ClaimToken)
	binary.BigEndian.PutUint64(u64[:], d.LeaderTerm)
	buf.Write(u64[:])
	binary.BigEndian.PutUint32(u32[:], uint32(len(d.Detail)))
	buf.Write(u32[:])
	buf.WriteString(d.Detail)
	binary.BigEndian.PutUint64(u64[:], d.FencedInputRev)
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], d.FencedProviderGen)
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], d.FencedLeaderTerm)
	buf.Write(u64[:])
	binary.BigEndian.PutUint32(u32[:], uint32(len(d.FencedClaimToken)))
	buf.Write(u32[:])
	buf.WriteString(d.FencedClaimToken)
	raw, err := codec.EncodeEnvelope(codec.KindDigestState, codec.CurrentVersion, buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func encodeRawHeaderV2Envelope(t *testing.T, h *codec.HeaderV2) []byte {
	t.Helper()
	var buf bytes.Buffer
	var u64 [8]byte
	var u32 [4]byte
	var u16 [2]byte
	writeStr := func(s string) {
		binary.BigEndian.PutUint32(u32[:], uint32(len(s)))
		buf.Write(u32[:])
		buf.WriteString(s)
	}
	writeStrSlice := func(xs []string) {
		binary.BigEndian.PutUint32(u32[:], uint32(len(xs)))
		buf.Write(u32[:])
		for _, s := range xs {
			writeStr(s)
		}
	}
	buf.Write(h.ID[:])
	binary.BigEndian.PutUint64(u64[:], h.RecordRev)
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], h.BodyRev)
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], h.InputRev)
	buf.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], h.DenseOrdinal)
	buf.Write(u64[:])
	buf.WriteByte(byte(h.State))
	buf.WriteByte(byte(h.Ownership))
	if h.HasOwnerHash {
		buf.WriteByte(1)
		buf.Write(h.OwnerHash[:])
	} else {
		buf.WriteByte(0)
	}
	buf.WriteByte(byte(h.Trust))
	buf.WriteByte(byte(h.MemoryType))
	binary.BigEndian.PutUint16(u16[:], h.Classification)
	buf.Write(u16[:])
	mask := h.TimePresenceMask & 0x3F
	buf.WriteByte(mask)
	for _, ts := range []struct {
		bit uint8
		val int64
	}{
		{codec.TimeMaskCreatedAt, h.CreatedAtNs},
		{codec.TimeMaskUpdatedAt, h.UpdatedAtNs},
		{codec.TimeMaskLastAccess, h.LastAccessNs},
		{codec.TimeMaskValidFrom, h.ValidFromNs},
		{codec.TimeMaskValidUntil, h.ValidUntilNs},
		{codec.TimeMaskDeletedAt, h.DeletedAtNs},
	} {
		if mask&ts.bit != 0 {
			binary.BigEndian.PutUint64(u64[:], uint64(ts.val))
			buf.Write(u64[:])
		}
	}
	binary.BigEndian.PutUint32(u32[:], h.AccessCount)
	buf.Write(u32[:])
	binary.BigEndian.PutUint32(u32[:], math.Float32bits(h.Confidence))
	buf.Write(u32[:])
	binary.BigEndian.PutUint32(u32[:], math.Float32bits(h.Relevance))
	buf.Write(u32[:])
	binary.BigEndian.PutUint32(u32[:], math.Float32bits(h.Stability))
	buf.Write(u32[:])
	binary.BigEndian.PutUint32(u32[:], math.Float32bits(h.Importance))
	buf.Write(u32[:])
	buf.Write(h.LineageID[:])
	writeStr(h.Concept)
	writeStr(h.CreatedBy)
	writeStrSlice(h.Tags)
	writeStr(h.Summary)
	writeStrSlice(h.KeyPoints)
	writeStr(h.TypeLabel)
	raw, err := codec.EncodeEnvelope(codec.KindHeaderV2, codec.CurrentVersion, buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func encodeRawLineagePathEnvelope(t *testing.T, p codec.LineagePath) []byte {
	t.Helper()
	var buf bytes.Buffer
	var u32 [4]byte
	var u64 [8]byte
	binary.BigEndian.PutUint32(u32[:], uint32(len(p.ParentIDs)))
	buf.Write(u32[:])
	for _, pid := range p.ParentIDs {
		buf.Write(pid[:])
	}
	var mask uint8
	if p.HasValidFrom {
		mask |= 1 << 0
	}
	if p.HasValidUntil {
		mask |= 1 << 1
	}
	buf.WriteByte(mask)
	if p.HasValidFrom {
		binary.BigEndian.PutUint64(u64[:], uint64(p.ValidFromNs))
		buf.Write(u64[:])
	}
	if p.HasValidUntil {
		binary.BigEndian.PutUint64(u64[:], uint64(p.ValidUntilNs))
		buf.Write(u64[:])
	}
	buf.WriteByte(byte(p.State))
	raw, err := codec.EncodeEnvelope(codec.KindLineagePath, codec.CurrentVersion, buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestClaimTokenLengthBound(t *testing.T) {
	scope := prefix.Scope{
		DatasetID:     prefix.ID16{1},
		VaultID:       prefix.ID16{2},
		IncarnationID: prefix.ID16{3},
	}
	id := prefix.ID16{4}
	spaceID := prefix.Hash32{5}

	parityJob := codec.WorkJob{
		Stage:             2,
		SpaceID:           [32]byte(spaceID),
		EngramID:          [16]byte(id),
		InputRev:          7,
		ClaimToken:        "parity-token",
		ProviderGen:       3,
		LeaderTerm:        4,
		ClaimedAtNs:       111,
		DueAtNs:           222,
		InvalidatedFields: codec.EnrichFieldSummary | codec.EnrichFieldTags,
	}
	encParityJob, err := codec.EncodeWorkJob(parityJob)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encodeRawWorkJobEnvelope(t, parityJob), encParityJob) {
		t.Fatalf("encodeRawWorkJobEnvelope diverged from EncodeWorkJob wire layout")
	}

	parityDS := codec.DigestState{
		Stage:             2,
		InputRev:          7,
		StageRev:          8,
		Status:            1,
		UpdatedAtNs:       333,
		ProviderGen:       3,
		ClaimToken:        "tok-a",
		LeaderTerm:        4,
		Detail:            "detail-text",
		FencedInputRev:    7,
		FencedProviderGen: 5,
		FencedLeaderTerm:  6,
		FencedClaimToken:  "tok-b",
	}
	encParityDS, err := codec.EncodeDigestState(parityDS)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encodeRawDigestStateEnvelope(t, parityDS), encParityDS) {
		t.Fatalf("encodeRawDigestStateEnvelope diverged from EncodeDigestState wire layout")
	}

	maxTokA := strings.Repeat("a", codec.MaxClaimTokenBytes)
	maxTokB := strings.Repeat("b", codec.MaxClaimTokenBytes)
	overTok := strings.Repeat("x", codec.MaxClaimTokenBytes+1)

	validJob := codec.WorkJob{
		Stage:       1,
		SpaceID:     [32]byte(spaceID),
		EngramID:    [16]byte(id),
		InputRev:    1,
		ClaimToken:  maxTokA,
		ProviderGen: 1,
	}
	encJob, err := codec.EncodeWorkJob(validJob)
	if err != nil {
		t.Fatalf("EncodeWorkJob at MaxClaimTokenBytes failed: %v", err)
	}
	if got, err := codec.DecodeWorkJob(encJob); err != nil || got != validJob {
		t.Fatalf("DecodeWorkJob at MaxClaimTokenBytes failed: %v", err)
	}
	jobKey := prefix.WorkJobKey(scope, id, 1, spaceID, 1)
	if err := codec.ValidateKeyAndEnvelope(jobKey, encJob); err != nil {
		t.Fatalf("ValidateKeyAndEnvelope WorkJob at MaxClaimTokenBytes failed: %v", err)
	}

	overJob := validJob
	overJob.ClaimToken = overTok
	if _, err := codec.EncodeWorkJob(overJob); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("EncodeWorkJob over MaxClaimTokenBytes must fail ErrPayloadTooLarge, got %v", err)
	}
	rawOverJob := encodeRawWorkJobEnvelope(t, overJob)
	if _, err := codec.DecodeWorkJob(rawOverJob); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("DecodeWorkJob over MaxClaimTokenBytes must fail ErrPayloadTooLarge, got %v", err)
	}
	if err := codec.ValidateKeyAndEnvelope(jobKey, rawOverJob); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("ValidateKeyAndEnvelope WorkJob over MaxClaimTokenBytes must fail ErrPayloadTooLarge, got %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(jobKey, rawOverJob); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("ValidateReplicatedKeyAndEnvelope WorkJob over MaxClaimTokenBytes must fail ErrPayloadTooLarge, got %v", err)
	}

	if codec.MaxDigestDetailBytes != 2_088_771 {
		t.Fatalf("MaxDigestDetailBytes = %d, want 2088771", codec.MaxDigestDetailBytes)
	}
	maxDetail := strings.Repeat("d", codec.MaxDigestDetailBytes)
	overDetail := strings.Repeat("d", codec.MaxDigestDetailBytes+1)

	validDS := codec.DigestState{
		Stage:             1,
		InputRev:          1,
		StageRev:          1,
		Status:            1,
		ProviderGen:       1,
		ClaimToken:        maxTokA,
		Detail:            maxDetail,
		FencedInputRev:    1,
		FencedProviderGen: 2,
		FencedClaimToken:  maxTokB,
	}
	encDS, err := codec.EncodeDigestState(validDS)
	if err != nil {
		t.Fatalf("EncodeDigestState at maximal bounds failed: %v", err)
	}
	if got, err := codec.DecodeDigestState(encDS); err != nil || got != validDS {
		t.Fatalf("DecodeDigestState at maximal bounds failed: %v", err)
	}
	dsKey := prefix.DigestStateKey(scope, id, 1, spaceID)
	if gotRow := len(dsKey) + len(encDS); gotRow != codec.MaxSingleRowBytes {
		t.Fatalf("maximal DigestState row bytes = %d, want exact MaxSingleRowBytes (%d)", gotRow, codec.MaxSingleRowBytes)
	}
	if err := codec.ValidateKeyAndEnvelope(dsKey, encDS); err != nil {
		t.Fatalf("ValidateKeyAndEnvelope maximal DigestState failed: %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(dsKey, encDS); err != nil {
		t.Fatalf("ValidateReplicatedKeyAndEnvelope maximal DigestState failed: %v", err)
	}

	for _, tc := range []struct {
		name string
		ds   codec.DigestState
	}{
		{name: "claim_token", ds: codec.DigestState{Stage: 1, ClaimToken: overTok}},
		{name: "fenced_claim_token", ds: codec.DigestState{Stage: 1, FencedClaimToken: overTok}},
		{name: "detail_no_tokens", ds: codec.DigestState{Stage: 1, Detail: overDetail}},
		{name: "detail_single_max_token", ds: codec.DigestState{Stage: 1, ClaimToken: maxTokA, Detail: overDetail}},
	} {
		if _, err := codec.EncodeDigestState(tc.ds); !errors.Is(err, codec.ErrPayloadTooLarge) {
			t.Fatalf("EncodeDigestState %s over bound must fail ErrPayloadTooLarge, got %v", tc.name, err)
		}
		rawOverDS := encodeRawDigestStateEnvelope(t, tc.ds)
		if _, err := codec.DecodeDigestState(rawOverDS); !errors.Is(err, codec.ErrPayloadTooLarge) {
			t.Fatalf("DecodeDigestState %s over bound must fail ErrPayloadTooLarge, got %v", tc.name, err)
		}
		if err := codec.ValidateKeyAndEnvelope(dsKey, rawOverDS); !errors.Is(err, codec.ErrPayloadTooLarge) {
			t.Fatalf("ValidateKeyAndEnvelope DigestState %s over bound must fail ErrPayloadTooLarge, got %v", tc.name, err)
		}
		if err := codec.ValidateReplicatedKeyAndEnvelope(dsKey, rawOverDS); !errors.Is(err, codec.ErrPayloadTooLarge) {
			t.Fatalf("ValidateReplicatedKeyAndEnvelope DigestState %s over bound must fail ErrPayloadTooLarge, got %v", tc.name, err)
		}
	}
}

func TestHeaderV2AndLineagePathReserveLifecycleHeadroom(t *testing.T) {
	scope := prefix.Scope{
		DatasetID:     prefix.ID16{1},
		VaultID:       prefix.ID16{2},
		IncarnationID: prefix.ID16{3},
	}
	id := prefix.ID16{4}
	lid := prefix.ID16{9}

	parityHdr := &codec.HeaderV2{
		ID:             [16]byte(id),
		RecordRev:      2,
		BodyRev:        3,
		InputRev:       4,
		DenseOrdinal:   5,
		State:          codec.StateActive,
		Ownership:      codec.OwnershipContent,
		HasOwnerHash:   true,
		OwnerHash:      [32]byte{0xAA},
		Trust:          codec.TrustVerified,
		MemoryType:     codec.TypeDecision,
		Classification: 7,
		AccessCount:    8,
		Confidence:     0.9,
		Relevance:      0.8,
		Stability:      0.7,
		Importance:     0.6,
		LineageID:      [16]byte(lid),
		Concept:        "c",
		CreatedBy:      "u",
		Tags:           []string{"t1", "t2"},
		Summary:        "s",
		KeyPoints:      []string{"k1"},
		TypeLabel:      "l",
	}
	parityHdr.SetCreatedAt(10)
	parityHdr.SetUpdatedAt(20)
	encParityHdr, err := codec.EncodeHeaderV2(parityHdr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encodeRawHeaderV2Envelope(t, parityHdr), encParityHdr) {
		t.Fatalf("encodeRawHeaderV2Envelope diverged from EncodeHeaderV2 wire layout")
	}

	hdrKey := prefix.HeaderV2Key(scope, id)
	baseHdr := &codec.HeaderV2{ID: [16]byte(id), State: codec.StateActive}
	baseEnc, err := codec.EncodeHeaderV2(baseHdr)
	if err != nil {
		t.Fatal(err)
	}
	const allSixTimestampBytes = 6 * 8
	fitSummaryLen := codec.MaxSingleRowBytes - len(hdrKey) - len(baseEnc) - allSixTimestampBytes

	fitHdr := &codec.HeaderV2{ID: [16]byte(id), State: codec.StateActive, Summary: strings.Repeat("s", fitSummaryLen)}
	fitEnc, err := codec.EncodeHeaderV2(fitHdr)
	if err != nil {
		t.Fatalf("exact-fit HeaderV2 without timestamps rejected: %v", err)
	}
	if err := codec.ValidateKeyAndEnvelope(hdrKey, fitEnc); err != nil {
		t.Fatalf("ValidateKeyAndEnvelope exact-fit HeaderV2 failed: %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(hdrKey, fitEnc); err != nil {
		t.Fatalf("ValidateReplicatedKeyAndEnvelope exact-fit HeaderV2 failed: %v", err)
	}

	fitAllTs := fitHdr.Clone()
	fitAllTs.SetCreatedAt(1)
	fitAllTs.SetUpdatedAt(2)
	fitAllTs.SetLastAccess(3)
	fitAllTs.SetValidFrom(4)
	fitAllTs.SetValidUntil(5)
	fitAllTs.SetDeletedAt(6)
	fitAllEnc, err := codec.EncodeHeaderV2(fitAllTs)
	if err != nil {
		t.Fatalf("exact-fit HeaderV2 with all 6 timestamps rejected: %v", err)
	}
	if gotRow := len(hdrKey) + len(fitAllEnc); gotRow != codec.MaxSingleRowBytes {
		t.Fatalf("maximal HeaderV2 row bytes = %d, want exact MaxSingleRowBytes (%d)", gotRow, codec.MaxSingleRowBytes)
	}

	overHdr := &codec.HeaderV2{ID: [16]byte(id), State: codec.StateActive, Summary: strings.Repeat("s", fitSummaryLen+1)}
	if _, err := codec.EncodeHeaderV2(overHdr); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("EncodeHeaderV2 1 byte past reserved timestamp headroom must fail ErrPayloadTooLarge, got %v", err)
	}
	rawOverHdr := encodeRawHeaderV2Envelope(t, overHdr)
	if len(hdrKey)+len(rawOverHdr) > codec.MaxSingleRowBytes {
		t.Fatalf("test fixture must sit below raw MaxSingleRowBytes before timestamps: %d", len(hdrKey)+len(rawOverHdr))
	}
	if _, err := codec.DecodeHeaderV2(rawOverHdr); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("DecodeHeaderV2 1 byte past reserved timestamp headroom must fail ErrPayloadTooLarge, got %v", err)
	}
	if err := codec.ValidateKeyAndEnvelope(hdrKey, rawOverHdr); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("ValidateKeyAndEnvelope HeaderV2 past reserved headroom must fail ErrPayloadTooLarge, got %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(hdrKey, rawOverHdr); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("ValidateReplicatedKeyAndEnvelope HeaderV2 past reserved headroom must fail ErrPayloadTooLarge, got %v", err)
	}

	parityLP := codec.LineagePath{
		ParentIDs:     [][16]byte{{1}, {2}},
		HasValidFrom:  true,
		ValidFromNs:   100,
		HasValidUntil: true,
		ValidUntilNs:  200,
		State:         codec.StateSoftDeleted,
	}
	encParityLP, err := codec.EncodeLineagePath(parityLP)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encodeRawLineagePathEnvelope(t, parityLP), encParityLP) {
		t.Fatalf("encodeRawLineagePathEnvelope diverged from EncodeLineagePath wire layout")
	}

	lpKey := prefix.LineagePathKey(scope, lid, 0, id)
	fitParents := make([][16]byte, codec.MaxLineagePathParents)
	fitLP := codec.LineagePath{
		ParentIDs:     fitParents,
		HasValidFrom:  true,
		ValidFromNs:   10,
		HasValidUntil: true,
		ValidUntilNs:  20,
		State:         codec.StateSoftDeleted,
	}
	encFitLP, err := codec.EncodeLineagePath(fitLP)
	if err != nil {
		t.Fatalf("EncodeLineagePath at MaxLineagePathParents failed: %v", err)
	}
	if len(lpKey)+len(encFitLP) > codec.MaxSingleRowBytes {
		t.Fatalf("maximal LineagePath row bytes %d exceeds MaxSingleRowBytes %d", len(lpKey)+len(encFitLP), codec.MaxSingleRowBytes)
	}
	if err := codec.ValidateKeyAndEnvelope(lpKey, encFitLP); err != nil {
		t.Fatalf("ValidateKeyAndEnvelope maximal LineagePath failed: %v", err)
	}

	overLP := codec.LineagePath{
		ParentIDs: make([][16]byte, codec.MaxLineagePathParents+1),
		State:     codec.StateActive,
	}
	if _, err := codec.EncodeLineagePath(overLP); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("EncodeLineagePath over MaxLineagePathParents must fail ErrPayloadTooLarge, got %v", err)
	}
	rawOverLP := encodeRawLineagePathEnvelope(t, overLP)
	if len(lpKey)+len(rawOverLP) > codec.MaxSingleRowBytes {
		t.Fatalf("overLP fixture without timestamps must sit below raw MaxSingleRowBytes: %d", len(lpKey)+len(rawOverLP))
	}
	if _, err := codec.DecodeLineagePath(rawOverLP); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("DecodeLineagePath over MaxLineagePathParents must fail ErrPayloadTooLarge, got %v", err)
	}
	if err := codec.ValidateKeyAndEnvelope(lpKey, rawOverLP); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("ValidateKeyAndEnvelope LineagePath over MaxLineagePathParents must fail ErrPayloadTooLarge, got %v", err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(lpKey, rawOverLP); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatalf("ValidateReplicatedKeyAndEnvelope LineagePath over MaxLineagePathParents must fail ErrPayloadTooLarge, got %v", err)
	}
}

func checkMetadataEnvelope[T comparable](t *testing.T, key []byte, row T, encode func(T) ([]byte, error), decode func([]byte) (T, error)) {
	t.Helper()
	raw, err := encode(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateKeyAndEnvelope(key, raw); err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(key, raw); err != nil {
		t.Fatal(err)
	}
	if got, err := decode(raw); err != nil || got != row {
		t.Fatalf("round trip got %+v, %v, want %+v", got, err, row)
	}
}

func TestOptionalMetadataEnvelopes(t *testing.T) {
	s := prefix.Scope{DatasetID: prefix.ID16{1}, VaultID: prefix.ID16{2}, IncarnationID: prefix.ID16{3}}
	entity := codec.EntityRecord{Name: "oak", Confidence: 1, MentionCount: 1}
	relationship := codec.RelationshipRecord{From: "oak", Predicate: "is", To: "tree", Confidence: 1}
	vault := codec.VaultRegistration{VaultID: s.VaultID, IncarnationID: s.IncarnationID, Rev: 1, Name: "garden"}
	for range 2 {
		checkMetadataEnvelope(t, prefix.EntityKey(s, entity.Name), entity, codec.EncodeEntityRecord, codec.DecodeEntityRecord)
		checkMetadataEnvelope(t, prefix.RelationshipKey(s, prefix.ID16{4}, relationship.From, relationship.Predicate, relationship.To), relationship, codec.EncodeRelationshipRecord, codec.DecodeRelationshipRecord)
		checkMetadataEnvelope(t, prefix.GlobalVaultByNameKey(s.DatasetID, vault.Name), vault, codec.EncodeVaultRegistration, codec.DecodeVaultRegistration)
		entity.DisplayName, entity.Source, entity.State, entity.MergedInto = "Oak", "inline", "merged", "tree"
		relationship.Source = "inline"
		vault.AuthOnly, vault.ReservedBy = true, [16]byte{5}
	}
}
