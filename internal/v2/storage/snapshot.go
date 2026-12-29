package storage

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

var (
	snapshotStageMagic  = [5]byte{'M', 'S', '2', 'S', 0x02}
	snapshotStageFooter = uint32(0xFFFFFFFF)
)

const (
	snapshotBufferBytes            = 64 * 1024
	snapshotProofTagRecord    byte = 0x01
	snapshotProofTagFooter    byte = 0x00
	snapshotProofFixedBytes        = 96
	defaultSnapshotChunkBytes      = 4 * 1024 * 1024
	minSnapshotAuthKeyBytes        = 16
	seenOrdinalPageBits            = 64 * 64
)

var snapshotInstallChunkBytes = defaultSnapshotChunkBytes

type SnapshotAuthenticator interface {
	SignManifest(m SnapshotManifest) ([32]byte, error)
	VerifyManifest(m SnapshotManifest) error
}

type hmacSnapshotAuthenticator struct {
	key []byte
}

func NewHMACSnapshotAuthenticator(key []byte) (SnapshotAuthenticator, error) {
	if len(key) < minSnapshotAuthKeyBytes {
		return nil, ErrInvalidRequest
	}
	cp := make([]byte, len(key))
	copy(cp, key)
	return &hmacSnapshotAuthenticator{key: cp}, nil
}

func (a *hmacSnapshotAuthenticator) SignManifest(m SnapshotManifest) ([32]byte, error) {
	if a == nil || len(a.key) < minSnapshotAuthKeyBytes {
		return [32]byte{}, ErrSnapshotUnauthenticated
	}
	digest := m.ComputeManifestDigest()
	return computeManifestHMAC(a.key, digest), nil
}

func (a *hmacSnapshotAuthenticator) VerifyManifest(m SnapshotManifest) error {
	if a == nil || len(a.key) < minSnapshotAuthKeyBytes {
		return ErrSnapshotUnauthenticated
	}
	var zero32 [32]byte
	if m.ManifestMAC == zero32 {
		return ErrSnapshotUnauthenticated
	}
	digest := m.ComputeManifestDigest()
	if m.ManifestDigest != digest {
		return ErrSnapshotUnauthenticated
	}
	want := computeManifestHMAC(a.key, digest)
	if !hmac.Equal(m.ManifestMAC[:], want[:]) {
		return ErrSnapshotUnauthenticated
	}
	return nil
}

func computeManifestHMAC(key []byte, manifestDigest [32]byte) [32]byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("muninn-v2-snapshot-mac-v1"))
	mac.Write(manifestDigest[:])
	var out [32]byte
	mac.Sum(out[:0])
	return out
}

type SnapshotManifest struct {
	DatasetID      [16]byte
	HistoryID      [16]byte
	Term           uint64
	LeaderID       string
	Position       ReplicationPosition
	EntryCount     uint64
	TotalBytes     uint64
	ProofCount     uint64
	ContentDigest  [32]byte
	ProofsDigest   [32]byte
	ManifestDigest [32]byte
	ManifestMAC    [32]byte
}

func (m SnapshotManifest) ComputeManifestDigest() [32]byte {
	h := sha256.New()
	h.Write([]byte("muninn-v2-snapshot-manifest-v2"))
	h.Write(m.DatasetID[:])
	h.Write(m.HistoryID[:])
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], m.Term)
	h.Write(buf[:])
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(m.LeaderID)))
	h.Write(lenBuf[:])
	h.Write([]byte(m.LeaderID))
	binary.BigEndian.PutUint64(buf[:], m.Position.Seq)
	h.Write(buf[:])
	h.Write(m.Position.Digest[:])
	binary.BigEndian.PutUint64(buf[:], m.EntryCount)
	h.Write(buf[:])
	binary.BigEndian.PutUint64(buf[:], m.TotalBytes)
	h.Write(buf[:])
	binary.BigEndian.PutUint64(buf[:], m.ProofCount)
	h.Write(buf[:])
	h.Write(m.ContentDigest[:])
	h.Write(m.ProofsDigest[:])
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func computeSnapshotContentDigest(datasetID, historyID [16]byte, pos ReplicationPosition, entryCount, totalBytes uint64, kvDigest [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("muninn-v2-snapshot-content-v1"))
	h.Write(datasetID[:])
	h.Write(historyID[:])
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], pos.Seq)
	h.Write(buf[:])
	h.Write(pos.Digest[:])
	binary.BigEndian.PutUint64(buf[:], entryCount)
	h.Write(buf[:])
	binary.BigEndian.PutUint64(buf[:], totalBytes)
	h.Write(buf[:])
	h.Write(kvDigest[:])
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func computeSnapshotProofsDigest(datasetID, historyID [16]byte, pos ReplicationPosition, proofCount uint64, proofsSum [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("muninn-v2-snapshot-proofs-v1"))
	h.Write(datasetID[:])
	h.Write(historyID[:])
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], pos.Seq)
	h.Write(buf[:])
	h.Write(pos.Digest[:])
	binary.BigEndian.PutUint64(buf[:], proofCount)
	h.Write(buf[:])
	h.Write(proofsSum[:])
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func writeKVToHash(h io.Writer, key, value []byte) {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(key)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(key)
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(value)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(value)
}

func encodeFixedProof(dst *[snapshotProofFixedBytes]byte, p codec.ReplicationChainProof) {
	binary.BigEndian.PutUint64(dst[0:8], p.Seq)
	binary.BigEndian.PutUint64(dst[8:16], p.Term)
	copy(dst[16:32], p.HistoryID[:])
	copy(dst[32:64], p.PrevDigest[:])
	copy(dst[64:96], p.EntryDigest[:])
}

func decodeFixedProof(src []byte) codec.ReplicationChainProof {
	var p codec.ReplicationChainProof
	p.Seq = binary.BigEndian.Uint64(src[0:8])
	p.Term = binary.BigEndian.Uint64(src[8:16])
	copy(p.HistoryID[:], src[16:32])
	copy(p.PrevDigest[:], src[32:64])
	copy(p.EntryDigest[:], src[64:96])
	return p
}

type SnapshotIterator interface {
	Next() (KV, bool, error)
	Close() error
}

type sliceSnapshotIterator struct {
	entries []KV
	idx     int
}

func NewSliceSnapshotIterator(entries []KV) SnapshotIterator {
	return &sliceSnapshotIterator{entries: entries}
}

func (it *sliceSnapshotIterator) Next() (KV, bool, error) {
	if it.idx >= len(it.entries) {
		return KV{}, false, nil
	}
	kv := it.entries[it.idx]
	it.idx++
	return kv, true, nil
}

func (it *sliceSnapshotIterator) Close() error {
	return nil
}

type ProofIterator interface {
	Next() (codec.ReplicationChainProof, bool, error)
	Close() error
}

type sliceProofIterator struct {
	proofs []codec.ReplicationChainProof
	idx    int
}

func NewSliceProofIterator(proofs []codec.ReplicationChainProof) ProofIterator {
	return &sliceProofIterator{proofs: proofs}
}

func (it *sliceProofIterator) Next() (codec.ReplicationChainProof, bool, error) {
	if it.idx >= len(it.proofs) {
		return codec.ReplicationChainProof{}, false, nil
	}
	p := it.proofs[it.idx]
	it.idx++
	return p, true, nil
}

func (it *sliceProofIterator) Close() error {
	return nil
}

type VerifiedSnapshot struct {
	verified     bool
	manifest     SnapshotManifest
	fs           vfs.FS
	stageDir     string
	path         string
	proofsOffset int64
	cleanup      bool
}

func (v *VerifiedSnapshot) Manifest() SnapshotManifest {
	if v == nil {
		return SnapshotManifest{}
	}
	return cloneSnapshotManifest(v.manifest)
}

func (v *VerifiedSnapshot) openReadHandle() (io.ReadCloser, io.ReaderAt, error) {
	if v == nil || !v.verified || v.path == "" {
		return nil, nil, ErrReplicationDigest
	}
	if v.fs == nil {
		f, err := os.Open(v.path)
		if err != nil {
			return nil, nil, err
		}
		return f, f, nil
	}
	f, err := v.fs.Open(v.path)
	if err != nil {
		return nil, nil, err
	}
	return f, f, nil
}

func (v *VerifiedSnapshot) OpenIterator() (SnapshotIterator, error) {
	rc, _, err := v.openReadHandle()
	if err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(rc, snapshotBufferBytes)
	var magic [5]byte
	if _, err := io.ReadFull(br, magic[:]); err != nil {
		_ = rc.Close()
		return nil, ErrReplicationDigest
	}
	if magic != snapshotStageMagic {
		_ = rc.Close()
		return nil, ErrReplicationDigest
	}
	return &stagedFileIterator{
		closer:   rc,
		reader:   br,
		kvHasher: sha256.New(),
	}, nil
}

func (v *VerifiedSnapshot) OpenProofIterator() (ProofIterator, error) {
	rc, ra, err := v.openReadHandle()
	if err != nil {
		return nil, err
	}
	if v.proofsOffset < int64(len(snapshotStageMagic))+36 {
		_ = rc.Close()
		return nil, ErrReplicationDigest
	}
	br := bufio.NewReaderSize(&offsetReader{ra: ra, off: v.proofsOffset}, snapshotBufferBytes)
	return &stagedProofIterator{
		closer:      rc,
		reader:      br,
		proofHasher: sha256.New(),
	}, nil
}

func (v *VerifiedSnapshot) Close() error {
	if v == nil || !v.cleanup {
		return nil
	}
	v.cleanup = false
	if v.fs == nil {
		if v.stageDir != "" {
			return os.RemoveAll(v.stageDir)
		}
		if v.path != "" {
			return os.Remove(v.path)
		}
		return nil
	}
	if v.path != "" {
		return v.fs.Remove(v.path)
	}
	return nil
}

type offsetReader struct {
	ra  io.ReaderAt
	off int64
}

func (r *offsetReader) Read(p []byte) (int, error) {
	n, err := r.ra.ReadAt(p, r.off)
	r.off += int64(n)
	return n, err
}

type stagedFileIterator struct {
	closer   io.Closer
	reader   *bufio.Reader
	kvHasher hash.Hash
	done     bool
	closed   bool
}

func (it *stagedFileIterator) Next() (KV, bool, error) {
	if it.done {
		return KV{}, false, nil
	}
	var hdr [4]byte
	if _, err := io.ReadFull(it.reader, hdr[:]); err != nil {
		return KV{}, false, ErrReplicationDigest
	}
	kLen := binary.BigEndian.Uint32(hdr[:])
	if kLen == snapshotStageFooter {
		var wantSum [32]byte
		if _, err := io.ReadFull(it.reader, wantSum[:]); err != nil {
			return KV{}, false, ErrReplicationDigest
		}
		var gotSum [32]byte
		it.kvHasher.Sum(gotSum[:0])
		if gotSum != wantSum {
			return KV{}, false, ErrReplicationDigest
		}
		it.done = true
		return KV{}, false, nil
	}
	if _, err := io.ReadFull(it.reader, hdr[:]); err != nil {
		return KV{}, false, ErrReplicationDigest
	}
	vLen := binary.BigEndian.Uint32(hdr[:])
	if int64(kLen)+int64(vLen) > int64(codec.MaxSingleRowBytes) {
		return KV{}, false, ErrTooLarge
	}
	k := make([]byte, kLen)
	if _, err := io.ReadFull(it.reader, k); err != nil {
		return KV{}, false, ErrReplicationDigest
	}
	val := make([]byte, vLen)
	if _, err := io.ReadFull(it.reader, val); err != nil {
		return KV{}, false, ErrReplicationDigest
	}
	writeKVToHash(it.kvHasher, k, val)
	return KV{Key: k, Value: val}, true, nil
}

func (it *stagedFileIterator) Close() error {
	if it.closed {
		return nil
	}
	it.closed = true
	return it.closer.Close()
}

type stagedProofIterator struct {
	closer      io.Closer
	reader      *bufio.Reader
	proofHasher hash.Hash
	done        bool
	closed      bool
}

func (it *stagedProofIterator) Next() (codec.ReplicationChainProof, bool, error) {
	if it.done {
		return codec.ReplicationChainProof{}, false, nil
	}
	tag, err := it.reader.ReadByte()
	if err != nil {
		return codec.ReplicationChainProof{}, false, ErrReplicationDigest
	}
	switch tag {
	case snapshotProofTagFooter:
		var wantSum [32]byte
		if _, err := io.ReadFull(it.reader, wantSum[:]); err != nil {
			return codec.ReplicationChainProof{}, false, ErrReplicationDigest
		}
		var extra [1]byte
		if n, err := it.reader.Read(extra[:]); n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
			return codec.ReplicationChainProof{}, false, ErrReplicationDigest
		}
		var gotSum [32]byte
		it.proofHasher.Sum(gotSum[:0])
		if gotSum != wantSum {
			return codec.ReplicationChainProof{}, false, ErrReplicationDigest
		}
		it.done = true
		return codec.ReplicationChainProof{}, false, nil
	case snapshotProofTagRecord:
		var buf [snapshotProofFixedBytes]byte
		if _, err := io.ReadFull(it.reader, buf[:]); err != nil {
			return codec.ReplicationChainProof{}, false, ErrReplicationDigest
		}
		it.proofHasher.Write(buf[:])
		return decodeFixedProof(buf[:]), true, nil
	default:
		return codec.ReplicationChainProof{}, false, ErrReplicationDigest
	}
}

func (it *stagedProofIterator) Close() error {
	if it.closed {
		return nil
	}
	it.closed = true
	return it.closer.Close()
}

type vaultRefTrack struct {
	hasStats          bool
	stats             codec.VaultStats
	headerCount       uint64
	retiredCount      uint64
	hardDeleteCount   uint64
	bodyCount         uint64
	denseOrdinalCount uint64
	stateIdxCount     uint64
	bmpRetiredCount   uint64
	hasMaxOrdinal     bool
	maxOrdinal        uint64
	hasMaxBmpOrdinal  bool
	maxBmpOrdinal     uint64
	headerIDHash      hash.Hash
	bodyIDHash        hash.Hash
	headerOrdinalHash hash.Hash
	denseOrdinalHash  hash.Hash
	hdrStateCount     map[byte]uint64
	hdrStateHash      map[byte]hash.Hash
	idxStateCount     map[byte]uint64
	idxStateHash      map[byte]hash.Hash
	hdrRetiredSum     [4]uint64
	bmpRetiredSum     [4]uint64
	seenOrdinals      map[uint64]*[64]uint64
	hasHdrRange       bool
	hdrStartOff       int64
	hdrEndOff         int64
	hasFenceRange     bool
	fenceStartOff     int64
	fenceEndOff       int64
}

func (vt *vaultRefTrack) markOrdinalSeen(ord uint64) bool {
	pageIdx := ord / seenOrdinalPageBits
	bitInPage := ord % seenOrdinalPageBits
	wordIdx := bitInPage / 64
	mask := uint64(1) << (bitInPage % 64)
	page := vt.seenOrdinals[pageIdx]
	if page == nil {
		page = new([64]uint64)
		vt.seenOrdinals[pageIdx] = page
	}
	if page[wordIdx]&mask != 0 {
		return false
	}
	page[wordIdx] |= mask
	return true
}

func addOrdinalToMultiset(sum *[4]uint64, ordinal uint64) {
	var buf [32]byte
	copy(buf[0:24], "muninn-v2-retired-ord-v1")
	binary.BigEndian.PutUint64(buf[24:32], ordinal)
	digest := sha256.Sum256(buf[:])
	sum[0] += binary.BigEndian.Uint64(digest[0:8])
	sum[1] += binary.BigEndian.Uint64(digest[8:16])
	sum[2] += binary.BigEndian.Uint64(digest[16:24])
	sum[3] += binary.BigEndian.Uint64(digest[24:32])
}

type snapshotRefTracker struct {
	datasetID      [16]byte
	byName         map[[16]byte]codec.VaultRegistration
	byID           map[[16]byte]codec.VaultRegistration
	vaults         map[[16]byte]*vaultRefTrack
	globalsChecked bool
}

func newSnapshotRefTracker(datasetID [16]byte) *snapshotRefTracker {
	return &snapshotRefTracker{
		datasetID: datasetID,
		byName:    make(map[[16]byte]codec.VaultRegistration),
		byID:      make(map[[16]byte]codec.VaultRegistration),
		vaults:    make(map[[16]byte]*vaultRefTrack),
	}
}

func (t *snapshotRefTracker) trackForVault(vid [16]byte) *vaultRefTrack {
	vt := t.vaults[vid]
	if vt == nil {
		vt = &vaultRefTrack{
			headerIDHash:      sha256.New(),
			bodyIDHash:        sha256.New(),
			headerOrdinalHash: sha256.New(),
			denseOrdinalHash:  sha256.New(),
			hdrStateCount:     make(map[byte]uint64),
			hdrStateHash:      make(map[byte]hash.Hash),
			idxStateCount:     make(map[byte]uint64),
			idxStateHash:      make(map[byte]hash.Hash),
			seenOrdinals:      make(map[uint64]*[64]uint64),
		}
		t.vaults[vid] = vt
	}
	return vt
}

func (t *snapshotRefTracker) vaultMaps() (map[[16]byte][16]byte, map[string][16]byte) {
	incarnations := make(map[[16]byte][16]byte, len(t.byID))
	names := make(map[string][16]byte, len(t.byID))
	for vid, reg := range t.byID {
		incarnations[vid] = reg.IncarnationID
		names[reg.Name] = vid
	}
	return incarnations, names
}

func (t *snapshotRefTracker) verifyGlobals() error {
	if t.globalsChecked {
		return nil
	}
	t.globalsChecked = true
	if len(t.byName) != len(t.byID) {
		return ErrReplicationDigest
	}
	for vid, regByName := range t.byName {
		regByID, ok := t.byID[vid]
		if !ok || regByID != regByName {
			return ErrReplicationDigest
		}
		var zero16 [16]byte
		if regByName.VaultID == zero16 || regByName.IncarnationID == zero16 || regByName.Name == "" {
			return ErrReplicationDigest
		}
	}
	return nil
}

func (t *snapshotRefTracker) Observe(key, value []byte) error {
	switch key[0] {
	case prefix.DatasetGlobal:
		switch key[1] {
		case prefix.KindGlobalVaultByName:
			reg, err := codec.DecodeVaultRegistration(value)
			if err != nil {
				return err
			}
			if _, dup := t.byName[reg.VaultID]; dup {
				return ErrReplicationDigest
			}
			t.byName[reg.VaultID] = reg
		case prefix.KindGlobalVaultNameByID:
			reg, err := codec.DecodeVaultRegistration(value)
			if err != nil {
				return err
			}
			if _, dup := t.byID[reg.VaultID]; dup {
				return ErrReplicationDigest
			}
			t.byID[reg.VaultID] = reg
		}
		return nil
	case prefix.VaultAuthoritative, prefix.VaultDerivedIndex, prefix.VaultPrivateState:
		if err := t.verifyGlobals(); err != nil {
			return err
		}
		scope, err := prefix.DecodeScope(key[1:49])
		if err != nil {
			return err
		}
		if [16]byte(scope.DatasetID) != t.datasetID {
			return ErrReplicationDigest
		}
		vid := [16]byte(scope.VaultID)
		reg, ok := t.byID[vid]
		if !ok || reg.IncarnationID != [16]byte(scope.IncarnationID) {
			return ErrReplicationDigest
		}
		vt := t.trackForVault(vid)
		switch key[0] {
		case prefix.VaultAuthoritative:
			switch key[49] {
			case prefix.KindAuthHeaderV2:
				_, id, err := prefix.ParseHeaderV2Key(key)
				if err != nil {
					return err
				}
				hdr, err := codec.DecodeHeaderV2(value)
				if err != nil {
					return err
				}
				if !vt.markOrdinalSeen(hdr.DenseOrdinal) {
					return ErrReplicationDigest
				}
				var ordBuf [8]byte
				binary.BigEndian.PutUint64(ordBuf[:], hdr.DenseOrdinal)
				vt.headerCount++
				vt.headerIDHash.Write(id[:])
				vt.headerOrdinalHash.Write(id[:])
				vt.headerOrdinalHash.Write(ordBuf[:])
				stByte := byte(hdr.State)
				sh := vt.hdrStateHash[stByte]
				if sh == nil {
					sh = sha256.New()
					vt.hdrStateHash[stByte] = sh
				}
				sh.Write(id[:])
				vt.hdrStateCount[stByte]++
				if hdr.State.IsRetired() {
					vt.retiredCount++
					addOrdinalToMultiset(&vt.hdrRetiredSum, hdr.DenseOrdinal)
				}
				if !vt.hasMaxOrdinal || hdr.DenseOrdinal > vt.maxOrdinal {
					vt.hasMaxOrdinal = true
					vt.maxOrdinal = hdr.DenseOrdinal
				}
			case prefix.KindAuthBodyV2:
				_, id, err := prefix.ParseBodyV2Key(key)
				if err != nil {
					return err
				}
				vt.bodyCount++
				vt.bodyIDHash.Write(id[:])
			case prefix.KindAuthHardDeleteFence:
				if _, _, err := prefix.ParseHardDeleteFenceKey(key); err != nil {
					return err
				}
				vt.hardDeleteCount++
			}
		case prefix.VaultDerivedIndex:
			switch key[49] {
			case prefix.KindIdxVaultStats:
				st, err := codec.DecodeVaultStats(value)
				if err != nil {
					return err
				}
				if st.Retired > st.Total {
					return ErrReplicationDigest
				}
				vt.hasStats = true
				vt.stats = st
			case prefix.KindIdxDenseOrdinal:
				_, id, err := prefix.ParseDenseOrdinalKey(key)
				if err != nil {
					return err
				}
				ord, err := codec.DecodeDenseOrdinal(value)
				if err != nil {
					return err
				}
				var ordBuf [8]byte
				binary.BigEndian.PutUint64(ordBuf[:], ord)
				vt.denseOrdinalCount++
				vt.denseOrdinalHash.Write(id[:])
				vt.denseOrdinalHash.Write(ordBuf[:])
			case prefix.KindIdxState:
				_, stByte, id, err := prefix.ParseStateIdxKey(key)
				if err != nil {
					return err
				}
				vt.stateIdxCount++
				sh := vt.idxStateHash[stByte]
				if sh == nil {
					sh = sha256.New()
					vt.idxStateHash[stByte] = sh
				}
				sh.Write(id[:])
				vt.idxStateCount[stByte]++
			case prefix.KindIdxRetiredBitmapPage:
				_, pageIdx, err := prefix.ParseRetiredBitmapPageKey(key)
				if err != nil {
					return err
				}
				if pageIdx > math.MaxUint64/codec.RetiredBitmapBitsPerPage {
					return ErrReplicationDigest
				}
				page, err := codec.DecodeRetiredBitmapPage(value)
				if err != nil {
					return err
				}
				if page.IsEmpty() {
					return ErrReplicationDigest
				}
				pageBase := pageIdx * codec.RetiredBitmapBitsPerPage
				for wordIdx, w := range page.Words {
					for w != 0 {
						tz := bits.TrailingZeros64(w)
						ord := pageBase + uint64(wordIdx*64+tz)
						addOrdinalToMultiset(&vt.bmpRetiredSum, ord)
						vt.bmpRetiredCount++
						if !vt.hasMaxBmpOrdinal || ord > vt.maxBmpOrdinal {
							vt.hasMaxBmpOrdinal = true
							vt.maxBmpOrdinal = ord
						}
						w &= w - 1
					}
				}
			}
		}
		return nil
	default:
		return nil
	}
}

func (t *snapshotRefTracker) Finish(posSeq uint64, dataEntryCount uint64) error {
	if err := t.verifyGlobals(); err != nil {
		return err
	}
	if posSeq == 0 {
		if dataEntryCount != 0 || len(t.byID) != 0 {
			return ErrReplicationDigest
		}
		return nil
	}
	if dataEntryCount == 0 {
		return ErrReplicationDigest
	}
	for vid := range t.byID {
		vt := t.vaults[vid]
		if vt == nil || !vt.hasStats {
			return ErrReplicationDigest
		}
		if vt.headerCount != vt.stats.Total || vt.retiredCount != vt.stats.Retired {
			return ErrReplicationDigest
		}
		if vt.headerCount != vt.bodyCount || vt.headerCount != vt.denseOrdinalCount || vt.headerCount != vt.stateIdxCount {
			return ErrReplicationDigest
		}
		if vt.hardDeleteCount > vt.stats.NextOrdinal || vt.headerCount != vt.stats.NextOrdinal-vt.hardDeleteCount {
			return ErrReplicationDigest
		}
		if vt.hasMaxOrdinal && vt.maxOrdinal >= vt.stats.NextOrdinal {
			return ErrReplicationDigest
		}
		if vt.hasMaxBmpOrdinal && vt.maxBmpOrdinal >= vt.stats.NextOrdinal {
			return ErrReplicationDigest
		}
		if vt.retiredCount != vt.bmpRetiredCount || vt.hdrRetiredSum != vt.bmpRetiredSum {
			return ErrReplicationDigest
		}
		var hSum, bSum, hOrdSum, dOrdSum [32]byte
		vt.headerIDHash.Sum(hSum[:0])
		vt.bodyIDHash.Sum(bSum[:0])
		vt.headerOrdinalHash.Sum(hOrdSum[:0])
		vt.denseOrdinalHash.Sum(dOrdSum[:0])
		if hSum != bSum || hOrdSum != dOrdSum {
			return ErrReplicationDigest
		}
		if len(vt.hdrStateCount) != len(vt.idxStateCount) {
			return ErrReplicationDigest
		}
		for stByte, hdrCnt := range vt.hdrStateCount {
			if vt.idxStateCount[stByte] != hdrCnt {
				return ErrReplicationDigest
			}
			var hs, is [32]byte
			vt.hdrStateHash[stByte].Sum(hs[:0])
			vt.idxStateHash[stByte].Sum(is[:0])
			if hs != is {
				return ErrReplicationDigest
			}
		}
	}
	return nil
}

type proofChainValidator struct {
	historyID [16]byte
	pos       ReplicationPosition
	hasher    hash.Hash
	count     uint64
	hasPrev   bool
	firstSeq  uint64
	prev      codec.ReplicationChainProof
}

func newProofChainValidator(historyID [16]byte, pos ReplicationPosition) *proofChainValidator {
	return &proofChainValidator{
		historyID: historyID,
		pos:       pos,
		hasher:    sha256.New(),
	}
}

func (v *proofChainValidator) Observe(p codec.ReplicationChainProof) error {
	var zero32 [32]byte
	if p.Seq == 0 || p.Seq > v.pos.Seq || p.Term == 0 || p.HistoryID != v.historyID || p.EntryDigest == zero32 {
		return ErrReplicationDigest
	}
	if p.Seq == 1 && p.PrevDigest != zero32 {
		return ErrReplicationDigest
	}
	if v.hasPrev {
		if p.Seq != v.prev.Seq+1 {
			return ErrReplicationDigest
		}
		if p.PrevDigest != v.prev.EntryDigest || p.Term < v.prev.Term {
			return ErrReplicationDigest
		}
	} else {
		v.firstSeq = p.Seq
	}
	var buf [snapshotProofFixedBytes]byte
	encodeFixedProof(&buf, p)
	v.hasher.Write(buf[:])
	v.prev = p
	v.hasPrev = true
	v.count++
	return nil
}

func (v *proofChainValidator) Finish(m SnapshotManifest) ([32]byte, error) {
	var zero32 [32]byte
	if v.pos.Seq == 0 {
		if v.count != 0 || v.pos.Digest != zero32 {
			return zero32, ErrReplicationDigest
		}
	} else {
		if !v.hasPrev || v.prev.Seq != v.pos.Seq || v.prev.EntryDigest != v.pos.Digest {
			return zero32, ErrReplicationDigest
		}
	}
	var proofsSum [32]byte
	v.hasher.Sum(proofsSum[:0])
	gotDigest := computeSnapshotProofsDigest(m.DatasetID, m.HistoryID, m.Position, v.count, proofsSum)
	if v.count != m.ProofCount || gotDigest != m.ProofsDigest {
		return zero32, ErrReplicationDigest
	}
	return proofsSum, nil
}

func StageSnapshot(
	ctx context.Context,
	manifest SnapshotManifest,
	iter SnapshotIterator,
	proofIter ProofIterator,
	auth SnapshotAuthenticator,
	stagingFS vfs.FS,
	stagingPath string,
) (*VerifiedSnapshot, error) {
	if iter == nil {
		return nil, ErrInvalidRequest
	}
	defer func() { _ = iter.Close() }()
	if proofIter != nil {
		defer func() { _ = proofIter.Close() }()
	}

	if err := validateSnapshotManifestHeader(manifest); err != nil {
		return nil, err
	}
	if auth != nil {
		if err := auth.VerifyManifest(manifest); err != nil {
			return nil, err
		}
	}

	sf, err := createStagedSnapshotFile(stagingFS, stagingPath)
	if err != nil {
		return nil, err
	}
	cleanupFile := func() {
		sf.abort()
	}

	bw := bufio.NewWriterSize(sf.writer, snapshotBufferBytes)
	if _, err := bw.Write(snapshotStageMagic[:]); err != nil {
		cleanupFile()
		return nil, err
	}
	written := int64(len(snapshotStageMagic))

	kvHasher := sha256.New()
	refTracker := newSnapshotRefTracker(manifest.DatasetID)
	var prevKey []byte
	var entryCount uint64
	var dataEntryCount uint64
	var totalBytes uint64
	var lenBuf [8]byte

	for {
		if err := ctx.Err(); err != nil {
			cleanupFile()
			return nil, err
		}
		kv, ok, err := iter.Next()
		if err != nil {
			cleanupFile()
			return nil, err
		}
		if !ok {
			break
		}
		if int64(len(kv.Key))+int64(len(kv.Value)) > int64(codec.MaxSingleRowBytes) {
			cleanupFile()
			return nil, ErrTooLarge
		}
		if prevKey != nil && bytes.Compare(prevKey, kv.Key) >= 0 {
			cleanupFile()
			return nil, ErrReplicationDigest
		}
		if err := codec.ValidateKeyAndEnvelope(kv.Key, kv.Value); err != nil {
			cleanupFile()
			return nil, err
		}
		if kv.Key[0] != prefix.Replication {
			dsID, hasDS := prefix.KeyDatasetID(kv.Key)
			if !hasDS || dsID != manifest.DatasetID {
				cleanupFile()
				return nil, ErrReplicationDigest
			}
			if err := refTracker.Observe(kv.Key, kv.Value); err != nil {
				cleanupFile()
				return nil, err
			}
			dataEntryCount++
		}
		writeKVToHash(kvHasher, kv.Key, kv.Value)
		recStart := written
		binary.BigEndian.PutUint32(lenBuf[0:4], uint32(len(kv.Key)))
		binary.BigEndian.PutUint32(lenBuf[4:8], uint32(len(kv.Value)))
		if _, err := bw.Write(lenBuf[:]); err != nil {
			cleanupFile()
			return nil, err
		}
		if _, err := bw.Write(kv.Key); err != nil {
			cleanupFile()
			return nil, err
		}
		if _, err := bw.Write(kv.Value); err != nil {
			cleanupFile()
			return nil, err
		}
		written += 8 + int64(len(kv.Key)) + int64(len(kv.Value))
		refTracker.recordAuthByteRange(kv.Key, recStart, written)
		prevKey = append(prevKey[:0], kv.Key...)
		entryCount++
		totalBytes += uint64(len(kv.Key)) + uint64(len(kv.Value))
	}

	if err := refTracker.Finish(manifest.Position.Seq, dataEntryCount); err != nil {
		cleanupFile()
		return nil, err
	}
	var kvSum [32]byte
	kvHasher.Sum(kvSum[:0])
	gotContentDigest := computeSnapshotContentDigest(
		manifest.DatasetID,
		manifest.HistoryID,
		manifest.Position,
		entryCount,
		totalBytes,
		kvSum,
	)
	if entryCount != manifest.EntryCount || totalBytes != manifest.TotalBytes || gotContentDigest != manifest.ContentDigest {
		cleanupFile()
		return nil, ErrReplicationDigest
	}

	binary.BigEndian.PutUint32(lenBuf[0:4], snapshotStageFooter)
	if _, err := bw.Write(lenBuf[0:4]); err != nil {
		cleanupFile()
		return nil, err
	}
	if _, err := bw.Write(kvSum[:]); err != nil {
		cleanupFile()
		return nil, err
	}
	written += 4 + 32
	proofsOffset := written

	pv := newProofChainValidator(manifest.HistoryID, manifest.Position)
	var pBuf [snapshotProofFixedBytes]byte
	if proofIter != nil {
		for {
			if err := ctx.Err(); err != nil {
				cleanupFile()
				return nil, err
			}
			p, ok, err := proofIter.Next()
			if err != nil {
				cleanupFile()
				return nil, err
			}
			if !ok {
				break
			}
			if err := pv.Observe(p); err != nil {
				cleanupFile()
				return nil, err
			}
			if err := bw.WriteByte(snapshotProofTagRecord); err != nil {
				cleanupFile()
				return nil, err
			}
			encodeFixedProof(&pBuf, p)
			if _, err := bw.Write(pBuf[:]); err != nil {
				cleanupFile()
				return nil, err
			}
		}
	}
	proofsSum, err := pv.Finish(manifest)
	if err != nil {
		cleanupFile()
		return nil, err
	}
	if err := bw.WriteByte(snapshotProofTagFooter); err != nil {
		cleanupFile()
		return nil, err
	}
	if _, err := bw.Write(proofsSum[:]); err != nil {
		cleanupFile()
		return nil, err
	}
	if err := bw.Flush(); err != nil {
		cleanupFile()
		return nil, err
	}
	if err := sf.syncAndClose(); err != nil {
		sf.remove()
		return nil, err
	}

	staged := &VerifiedSnapshot{
		verified:     true,
		manifest:     cloneSnapshotManifest(manifest),
		fs:           sf.fs,
		stageDir:     sf.stageDir,
		path:         sf.path,
		proofsOffset: proofsOffset,
		cleanup:      true,
	}
	if err := verifyStagedFileHeaderFenceDisjoint(ctx, staged, refTracker); err != nil {
		_ = staged.Close()
		return nil, err
	}
	return staged, nil
}

func (t *snapshotRefTracker) recordAuthByteRange(key []byte, recStart, recEnd int64) {
	if len(key) < 50 || key[0] != prefix.VaultAuthoritative {
		return
	}
	kind := key[49]
	if kind != prefix.KindAuthHeaderV2 && kind != prefix.KindAuthHardDeleteFence {
		return
	}
	scope, err := prefix.DecodeScope(key[1:49])
	if err != nil {
		return
	}
	vt := t.vaults[[16]byte(scope.VaultID)]
	if vt == nil {
		return
	}
	switch kind {
	case prefix.KindAuthHeaderV2:
		if !vt.hasHdrRange {
			vt.hdrStartOff = recStart
			vt.hasHdrRange = true
		}
		vt.hdrEndOff = recEnd
	case prefix.KindAuthHardDeleteFence:
		if !vt.hasFenceRange {
			vt.fenceStartOff = recStart
			vt.hasFenceRange = true
		}
		vt.fenceEndOff = recEnd
	}
}

type stagedAuthIDCursor struct {
	ra   io.ReaderAt
	off  int64
	end  int64
	kind byte
}

func (c *stagedAuthIDCursor) next() ([16]byte, bool, error) {
	if c.off >= c.end {
		return [16]byte{}, false, nil
	}
	if c.end-c.off < 8+66 {
		return [16]byte{}, false, ErrReplicationDigest
	}
	var buf [8 + 66]byte
	n, err := c.ra.ReadAt(buf[:], c.off)
	if err != nil && !(n == len(buf) && errors.Is(err, io.EOF)) {
		return [16]byte{}, false, ErrReplicationDigest
	}
	kLen := binary.BigEndian.Uint32(buf[0:4])
	vLen := binary.BigEndian.Uint32(buf[4:8])
	if kLen != 66 || buf[8] != prefix.VaultAuthoritative || buf[8+49] != c.kind {
		return [16]byte{}, false, ErrReplicationDigest
	}
	recLen := int64(8) + int64(kLen) + int64(vLen)
	if recLen <= 0 || c.off+recLen > c.end {
		return [16]byte{}, false, ErrReplicationDigest
	}
	var id [16]byte
	copy(id[:], buf[8+50:8+66])
	c.off += recLen
	return id, true, nil
}

func verifyStagedFileHeaderFenceDisjoint(
	ctx context.Context,
	snap *VerifiedSnapshot,
	refTracker *snapshotRefTracker,
) error {
	needsCheck := false
	for vid := range refTracker.byID {
		vt := refTracker.vaults[vid]
		if vt != nil && vt.headerCount > 0 && vt.hardDeleteCount > 0 {
			needsCheck = true
			break
		}
	}
	if !needsCheck {
		return nil
	}
	rc, ra, err := snap.openReadHandle()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	for vid := range refTracker.byID {
		vt := refTracker.vaults[vid]
		if vt == nil || vt.headerCount == 0 || vt.hardDeleteCount == 0 {
			continue
		}
		if !vt.hasHdrRange || !vt.hasFenceRange {
			return ErrReplicationDigest
		}
		hdrCur := stagedAuthIDCursor{ra: ra, off: vt.hdrStartOff, end: vt.hdrEndOff, kind: prefix.KindAuthHeaderV2}
		fenceCur := stagedAuthIDCursor{ra: ra, off: vt.fenceStartOff, end: vt.fenceEndOff, kind: prefix.KindAuthHardDeleteFence}
		hdrID, hdrOK, err := hdrCur.next()
		if err != nil {
			return err
		}
		fenceID, fenceOK, err := fenceCur.next()
		if err != nil {
			return err
		}
		for hdrOK && fenceOK {
			if err := ctx.Err(); err != nil {
				return err
			}
			cmp := bytes.Compare(hdrID[:], fenceID[:])
			if cmp == 0 {
				return ErrReplicationDigest
			}
			if cmp < 0 {
				hdrID, hdrOK, err = hdrCur.next()
				if err != nil {
					return err
				}
			} else {
				fenceID, fenceOK, err = fenceCur.next()
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func verifyStagedPebbleHeaderFenceDisjoint(
	ctx context.Context,
	db *pebble.DB,
	physDataset [16]byte,
	refTracker *snapshotRefTracker,
) error {
	for vid, reg := range refTracker.byID {
		vt := refTracker.vaults[vid]
		if vt == nil || vt.headerCount == 0 || vt.hardDeleteCount == 0 {
			continue
		}
		scope := prefix.Scope{
			DatasetID:     prefix.ID16(physDataset),
			VaultID:       prefix.ID16(vid),
			IncarnationID: prefix.ID16(reg.IncarnationID),
		}
		if err := verifyVaultHeaderFenceDisjoint(ctx, db, scope); err != nil {
			return err
		}
	}
	return nil
}

func verifyVaultHeaderFenceDisjoint(ctx context.Context, db *pebble.DB, scope prefix.Scope) error {
	hdrRng := prefix.VaultKindRange(prefix.VaultAuthoritative, scope, prefix.KindAuthHeaderV2)
	fenceRng := prefix.VaultKindRange(prefix.VaultAuthoritative, scope, prefix.KindAuthHardDeleteFence)

	hdrIt, err := db.NewIter(&pebble.IterOptions{
		LowerBound: hdrRng.Lower,
		UpperBound: hdrRng.Upper,
	})
	if err != nil {
		return err
	}
	fenceIt, err := db.NewIter(&pebble.IterOptions{
		LowerBound: fenceRng.Lower,
		UpperBound: fenceRng.Upper,
	})
	if err != nil {
		_ = hdrIt.Close()
		return err
	}

	var checkErr error
	hdrIt.First()
	fenceIt.First()
	for hdrIt.Valid() && fenceIt.Valid() {
		if err := ctx.Err(); err != nil {
			checkErr = err
			break
		}
		_, hdrID, err := prefix.ParseHeaderV2Key(hdrIt.Key())
		if err != nil {
			checkErr = ErrReplicationDigest
			break
		}
		_, fenceID, err := prefix.ParseHardDeleteFenceKey(fenceIt.Key())
		if err != nil {
			checkErr = ErrReplicationDigest
			break
		}
		cmp := bytes.Compare(hdrID[:], fenceID[:])
		if cmp == 0 {
			checkErr = ErrReplicationDigest
			break
		}
		if cmp < 0 {
			hdrIt.Next()
		} else {
			fenceIt.Next()
		}
	}

	hdrErr := hdrIt.Error()
	fenceErr := fenceIt.Error()
	hdrCloseErr := hdrIt.Close()
	fenceCloseErr := fenceIt.Close()
	if checkErr != nil {
		return checkErr
	}
	if hdrErr != nil {
		return hdrErr
	}
	if fenceErr != nil {
		return fenceErr
	}
	if hdrCloseErr != nil {
		return hdrCloseErr
	}
	return fenceCloseErr
}

func validateSnapshotManifestHeader(m SnapshotManifest) error {
	var zero16 [16]byte
	var zero32 [32]byte
	if m.DatasetID == zero16 || m.HistoryID == zero16 || m.ContentDigest == zero32 || m.ProofsDigest == zero32 {
		return ErrReplicationDigest
	}
	if m.Position.Seq == 0 {
		if m.Position.Digest != zero32 || m.EntryCount != 0 || m.ProofCount != 0 {
			return ErrReplicationDigest
		}
	} else {
		if m.Position.Digest == zero32 || m.EntryCount == 0 || m.ProofCount == 0 {
			return ErrReplicationDigest
		}
	}
	if m.ManifestDigest != m.ComputeManifestDigest() {
		return ErrReplicationDigest
	}
	return nil
}

type stageFileHandle struct {
	fs       vfs.FS
	stageDir string
	path     string
	writer   io.Writer
	syncFn   func() error
	closeFn  func() error
}

func (h *stageFileHandle) syncAndClose() error {
	if err := h.syncFn(); err != nil {
		_ = h.closeFn()
		return err
	}
	return h.closeFn()
}

func (h *stageFileHandle) remove() {
	if h.fs == nil {
		if h.stageDir != "" {
			_ = os.RemoveAll(h.stageDir)
			return
		}
		if h.path != "" {
			_ = os.Remove(h.path)
		}
		return
	}
	if h.path != "" {
		_ = h.fs.Remove(h.path)
	}
}

func (h *stageFileHandle) abort() {
	_ = h.closeFn()
	h.remove()
}

func createPrivateOSStagedFile(baseDir string) (*stageFileHandle, error) {
	dir, err := os.MkdirTemp(baseDir, ".v2-snap-*")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	filePath := filepath.Join(dir, "snapshot.stage")
	f, err := os.OpenFile(filePath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &stageFileHandle{
		fs:       nil,
		stageDir: dir,
		path:     filePath,
		writer:   f,
		syncFn:   f.Sync,
		closeFn:  f.Close,
	}, nil
}

func isExplicitMemFS(fs vfs.FS) bool {
	if fs == nil {
		return false
	}
	_, ok := vfs.Root(fs).(*vfs.MemFS)
	return ok
}

type nonMutatingWriter struct {
	w   io.Writer
	buf []byte
}

func (w *nonMutatingWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(w.buf) == 0 {
		w.buf = make([]byte, snapshotBufferBytes)
	}
	written := 0
	for len(p) > 0 {
		n := copy(w.buf, p)
		nw, err := w.w.Write(w.buf[:n])
		written += nw
		if err != nil {
			return written, err
		}
		if nw != n {
			return written, io.ErrShortWrite
		}
		p = p[n:]
	}
	return written, nil
}

func createPrivateMemStagedFile() (*stageFileHandle, error) {
	memFS := vfs.NewMem()
	const name = "snapshot.stage"
	f, err := memFS.Create(name)
	if err != nil {
		return nil, err
	}
	return &stageFileHandle{
		fs:      memFS,
		path:    name,
		writer:  &nonMutatingWriter{w: f},
		syncFn:  f.Sync,
		closeFn: f.Close,
	}, nil
}

func createStagedSnapshotFile(stagingFS vfs.FS, stagingPath string) (*stageFileHandle, error) {
	if stagingFS == nil || stagingFS == vfs.Default {
		if stagingPath == "" {
			return createPrivateOSStagedFile("")
		}
		cleanPath := filepath.Clean(stagingPath)
		fi, err := os.Lstat(cleanPath)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, ErrInvalidRequest
		}
		return createPrivateOSStagedFile(cleanPath)
	}
	if _, isMem := stagingFS.(*vfs.MemFS); isMem {
		return createPrivateMemStagedFile()
	}
	return nil, ErrInvalidRequest
}

func cloneSnapshotManifest(m SnapshotManifest) SnapshotManifest {
	m.LeaderID = strings.Clone(m.LeaderID)
	return m
}

func (s *Store) stageExportFile() (*stageFileHandle, error) {
	if s.memStagingFS {
		return createPrivateMemStagedFile()
	}
	return createPrivateOSStagedFile("")
}

func deleteDatasetRanges(db *pebble.DB, datasetID [16]byte) error {
	batch := db.NewBatch()
	defer batch.Close()
	for _, sub := range prefix.SubKindsFor(prefix.DatasetGlobal) {
		rng := prefix.DatasetGlobalKindRange(sub.Kind, datasetID)
		if err := batch.DeleteRange(rng.Lower, rng.Upper, nil); err != nil {
			return err
		}
	}
	for _, top := range []byte{prefix.VaultAuthoritative, prefix.VaultDerivedIndex, prefix.VaultPrivateState, prefix.VaultLocalAccelerator} {
		rng := prefix.VaultTopDatasetRange(top, datasetID)
		if err := batch.DeleteRange(rng.Lower, rng.Upper, nil); err != nil {
			return err
		}
	}
	return batch.Commit(pebble.NoSync)
}

func deleteProofGenRange(db *pebble.DB, proofGen uint64) error {
	rng := prefix.ReplicationChainProofGenRange(proofGen)
	return db.DeleteRange(rng.Lower, rng.Upper, pebble.NoSync)
}

func sweepOrphanDatasets(db *pebble.DB, activePhysical [16]byte) error {
	var orphanRanges []prefix.KeyRange

	collectOrphans := func(prefixHead []byte, dsOffset int) error {
		it, err := db.NewIter(&pebble.IterOptions{
			LowerBound: prefixHead,
			UpperBound: prefix.PrefixUpperBound(prefixHead),
		})
		if err != nil {
			return err
		}
		defer func() { _ = it.Close() }()

		for it.First(); it.Valid(); {
			k := it.Key()
			if len(k) < dsOffset+prefix.ID16Len {
				it.Next()
				continue
			}
			var dsID [16]byte
			copy(dsID[:], k[dsOffset:dsOffset+prefix.ID16Len])
			lo := make([]byte, dsOffset+prefix.ID16Len)
			copy(lo, k[:dsOffset+prefix.ID16Len])
			hi := prefix.PrefixUpperBound(lo)
			if dsID != activePhysical {
				orphanRanges = append(orphanRanges, prefix.KeyRange{Lower: lo, Upper: hi})
			}
			if hi == nil {
				break
			}
			it.SeekGE(hi)
		}
		return it.Error()
	}

	for _, sub := range prefix.SubKindsFor(prefix.DatasetGlobal) {
		if err := collectOrphans([]byte{prefix.DatasetGlobal, sub.Kind}, 2); err != nil {
			return err
		}
	}
	for _, top := range []byte{prefix.VaultAuthoritative, prefix.VaultDerivedIndex, prefix.VaultPrivateState, prefix.VaultLocalAccelerator} {
		if err := collectOrphans([]byte{top}, 1); err != nil {
			return err
		}
	}

	if len(orphanRanges) == 0 {
		return nil
	}
	batch := db.NewBatch()
	defer batch.Close()
	for _, rng := range orphanRanges {
		if err := batch.DeleteRange(rng.Lower, rng.Upper, nil); err != nil {
			return err
		}
	}
	if err := batch.Delete(prefix.ReplicationSnapshotProgressKey(), nil); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}

func sweepOrphanProofGens(db *pebble.DB, activeProofGen uint64, headSeq uint64) error {
	var orphanRanges []prefix.KeyRange

	proofLo := []byte{prefix.Replication, prefix.KindReplChainProof}
	proofHi := []byte{prefix.Replication, prefix.KindReplMeta}
	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: proofLo,
		UpperBound: proofHi,
	})
	if err != nil {
		return err
	}
	for it.First(); it.Valid(); {
		k := it.Key()
		if len(k) < 10 {
			it.Next()
			continue
		}
		gen := binary.BigEndian.Uint64(k[2:10])
		genRng := prefix.ReplicationChainProofGenRange(gen)
		if gen != activeProofGen {
			orphanRanges = append(orphanRanges, genRng)
		}
		if genRng.Upper == nil {
			break
		}
		it.SeekGE(genRng.Upper)
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return iterErr
	}
	if closeErr != nil {
		return closeErr
	}

	activeRng := prefix.ReplicationChainProofGenRange(activeProofGen)
	if headSeq < ^uint64(0) {
		staleStart := prefix.ReplicationChainProofKey(activeProofGen, headSeq+1)
		it2, err := db.NewIter(&pebble.IterOptions{
			LowerBound: staleStart,
			UpperBound: activeRng.Upper,
		})
		if err != nil {
			return err
		}
		hasStale := it2.First()
		iterErr = it2.Error()
		closeErr = it2.Close()
		if iterErr != nil {
			return iterErr
		}
		if closeErr != nil {
			return closeErr
		}
		if hasStale {
			orphanRanges = append(orphanRanges, prefix.KeyRange{Lower: staleStart, Upper: activeRng.Upper})
		}
	}

	if len(orphanRanges) == 0 {
		return nil
	}
	batch := db.NewBatch()
	defer batch.Close()
	for _, rng := range orphanRanges {
		if err := batch.DeleteRange(rng.Lower, rng.Upper, nil); err != nil {
			return err
		}
	}
	return batch.Commit(pebble.Sync)
}

func (s *Store) stageSnapshotIntoPebble(
	ctx context.Context,
	snap *VerifiedSnapshot,
) (*stagedSnapshotCommit, error) {
	manifest := snap.manifest
	chunkLimit := snapshotInstallChunkBytes
	if chunkLimit <= 0 {
		chunkLimit = defaultSnapshotChunkBytes
	}

	stagedPhysDataset := s.allocateFreshPhysicalDataset()
	stagedProofGen := s.nextProofGen.Add(1)

	cleanupStaged := func() {
		_ = deleteDatasetRanges(s.db, stagedPhysDataset)
		_ = deleteProofGenRange(s.db, stagedProofGen)
	}

	kvIter, err := snap.OpenIterator()
	if err != nil {
		return nil, err
	}
	defer func() { _ = kvIter.Close() }()

	batch := s.db.NewBatch()
	defer func() {
		if batch != nil {
			_ = batch.Close()
		}
	}()

	flushChunk := func(sync bool) error {
		if batch.Count() == 0 {
			return nil
		}
		opt := pebble.NoSync
		if sync {
			opt = pebble.Sync
		}
		if err := batch.Commit(opt); err != nil || s.fenced.Load() {
			s.recordFatal(err)
			return s.fencedError()
		}
		chunkNum := s.snapChunksWritten.Add(1)
		if err := batch.Close(); err != nil {
			batch = nil
			return err
		}
		batch = s.db.NewBatch()
		if s.onStageChunk != nil {
			s.onStageChunk(chunkNum)
		}
		return nil
	}

	kvHasher := sha256.New()
	refTracker := newSnapshotRefTracker(manifest.DatasetID)
	retiredPages := make(map[retiredPageKey]codec.RetiredBitmapPage)
	var prevKey []byte
	var entryCount uint64
	var dataEntryCount uint64
	var totalBytes uint64
	var maxSnapVecSeq uint64

	for {
		if err := ctx.Err(); err != nil {
			cleanupStaged()
			return nil, err
		}
		kv, ok, err := kvIter.Next()
		if err != nil {
			cleanupStaged()
			return nil, err
		}
		if !ok {
			break
		}
		if int64(len(kv.Key))+int64(len(kv.Value)) > int64(codec.MaxSingleRowBytes) {
			cleanupStaged()
			return nil, ErrTooLarge
		}
		if prevKey != nil && bytes.Compare(prevKey, kv.Key) >= 0 {
			cleanupStaged()
			return nil, ErrReplicationDigest
		}
		if err := codec.ValidateKeyAndEnvelope(kv.Key, kv.Value); err != nil {
			cleanupStaged()
			return nil, err
		}
		if kv.Key[0] != prefix.Replication {
			dsID, hasDS := prefix.KeyDatasetID(kv.Key)
			if !hasDS || dsID != manifest.DatasetID {
				cleanupStaged()
				return nil, ErrReplicationDigest
			}
			if err := refTracker.Observe(kv.Key, kv.Value); err != nil {
				cleanupStaged()
				return nil, err
			}
			physKey, ok := prefix.RewriteKeyDatasetID(kv.Key, stagedPhysDataset)
			if !ok {
				cleanupStaged()
				return nil, ErrReplicationDigest
			}
			if len(physKey)+len(kv.Value)+32 > chunkLimit {
				cleanupStaged()
				return nil, ErrTooLarge
			}
			if batch.Count() > 0 && batch.Len()+len(physKey)+len(kv.Value)+32 > chunkLimit {
				if err := flushChunk(false); err != nil {
					cleanupStaged()
					return nil, err
				}
			}
			if err := batch.Set(physKey, kv.Value, nil); err != nil {
				cleanupStaged()
				return nil, err
			}
			if len(physKey) == 58 && physKey[0] == prefix.VaultDerivedIndex && physKey[49] == prefix.KindIdxRetiredBitmapPage {
				if sc, pageIdx, err := prefix.ParseRetiredBitmapPageKey(physKey); err == nil {
					if page, err := codec.DecodeRetiredBitmapPage(kv.Value); err == nil {
						retiredPages[retiredPageKey{Scope: sc, Page: pageIdx}] = page
					}
				}
			}
			if seq := extractVectorSeqFromKV(kv.Key, kv.Value); seq > maxSnapVecSeq {
				maxSnapVecSeq = seq
			}
			dataEntryCount++
		}
		writeKVToHash(kvHasher, kv.Key, kv.Value)
		prevKey = append(prevKey[:0], kv.Key...)
		entryCount++
		totalBytes += uint64(len(kv.Key)) + uint64(len(kv.Value))
	}

	if err := refTracker.Finish(manifest.Position.Seq, dataEntryCount); err != nil {
		cleanupStaged()
		return nil, err
	}
	var kvSum [32]byte
	kvHasher.Sum(kvSum[:0])
	gotContentDigest := computeSnapshotContentDigest(
		manifest.DatasetID,
		manifest.HistoryID,
		manifest.Position,
		entryCount,
		totalBytes,
		kvSum,
	)
	if entryCount != manifest.EntryCount || totalBytes != manifest.TotalBytes || gotContentDigest != manifest.ContentDigest {
		cleanupStaged()
		return nil, ErrReplicationDigest
	}

	proofIter, err := snap.OpenProofIterator()
	if err != nil {
		cleanupStaged()
		return nil, err
	}
	defer func() { _ = proofIter.Close() }()

	pv := newProofChainValidator(manifest.HistoryID, manifest.Position)
	for {
		if err := ctx.Err(); err != nil {
			cleanupStaged()
			return nil, err
		}
		p, ok, err := proofIter.Next()
		if err != nil {
			cleanupStaged()
			return nil, err
		}
		if !ok {
			break
		}
		if err := pv.Observe(p); err != nil {
			cleanupStaged()
			return nil, err
		}
		encProof, err := codec.EncodeReplicationChainProof(p)
		if err != nil {
			cleanupStaged()
			return nil, err
		}
		proofKey := prefix.ReplicationChainProofKey(stagedProofGen, p.Seq)
		if len(proofKey)+len(encProof)+32 > chunkLimit {
			cleanupStaged()
			return nil, ErrTooLarge
		}
		if batch.Count() > 0 && batch.Len()+len(proofKey)+len(encProof)+32 > chunkLimit {
			if err := flushChunk(false); err != nil {
				cleanupStaged()
				return nil, err
			}
		}
		if err := batch.Set(proofKey, encProof, nil); err != nil {
			cleanupStaged()
			return nil, err
		}
	}
	if _, err := pv.Finish(manifest); err != nil {
		cleanupStaged()
		return nil, err
	}

	if batch.Count() > 0 {
		if err := flushChunk(true); err != nil {
			cleanupStaged()
			return nil, err
		}
	}

	if err := verifyStagedPebbleHeaderFenceDisjoint(ctx, s.db, stagedPhysDataset, refTracker); err != nil {
		cleanupStaged()
		return nil, err
	}

	incarnations, names := refTracker.vaultMaps()
	return &stagedSnapshotCommit{
		manifest:          cloneSnapshotManifest(manifest),
		stagedPhysDataset: stagedPhysDataset,
		stagedProofGen:    stagedProofGen,
		maxVecSeq:         maxSnapVecSeq,
		firstProofSeq:     pv.firstSeq,
		vaultIncarnations: incarnations,
		vaultNames:        names,
		retiredPages:      retiredPages,
	}, nil
}
