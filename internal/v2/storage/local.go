package storage

import (
	"crypto/sha256"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func (w *cmdScratch) localOnly() bool {
	for _, op := range w.ops {
		if len(op.Key) == 0 || (op.Key[0] != prefix.ProviderHealth && op.Key[0] != prefix.VaultLocalAccelerator) {
			return false
		}
		if op.Kind == codec.ReplOpDeleteRange && (len(op.EndKey) == 0 || op.EndKey[0] != op.Key[0]) {
			return false
		}
	}
	return true
}

func clearScope(w *cmdScratch, s prefix.Scope) {
	for _, r := range prefix.VaultClearRanges(s) {
		if r.Lower[0] != prefix.VaultLocalAccelerator {
			w.DeleteRange(r.Lower, r.Upper)
		}
	}
	w.clearedScopes[s] = true
}

func deleteLocalScope(b *pebble.Batch, dataset, vault, inc [16]byte) error {
	s := prefix.Scope{DatasetID: dataset, VaultID: vault, IncarnationID: inc}
	r := prefix.LocalAcceleratorRange(s)
	return b.DeleteRange(r.Lower, r.Upper, nil)
}

func dropRetiredImages(b *pebble.Batch, base *snapshotRoot, dataset [16]byte, next map[[16]byte][16]byte) error {
	for vault, inc := range base.vaultIncarnations {
		if nextInc, ok := next[vault]; !ok || dataset != base.datasetID || nextInc != inc {
			if err := deleteLocalScope(b, base.datasetID, vault, inc); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *pinnedView) localScope() prefix.Scope {
	s := v.scope
	s.DatasetID = v.root.datasetID
	return s
}

type PreparedSetProviderHealth = mutation[encodedRow[codec.ProviderHealth]]
type PreparedDeleteProviderHealth = mutation[providerID]
type providerID [32]byte

func PrepareSetProviderHealth(v codec.ProviderHealth) (*PreparedSetProviderHealth, error) {
	return putRow(cmdProvider, prefix.ProviderHealthKey(v.BackendID), v, codec.EncodeProviderHealth)
}

func PrepareDeleteProviderHealth(id [32]byte) (*PreparedDeleteProviderHealth, error) {
	if id == [32]byte{} {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdProvider, providerID(id), 0, func(w *cmdScratch, _ prefix.Scope, _ int64, id providerID) (any, error) {
		w.Delete(prefix.ProviderHealthKey(prefix.Hash32(id)))
		return nil, nil
	}), nil
}

type hnswImage struct {
	manifest codec.HNSWManifest
	chunks   [][]byte
}

type PreparedSaveHNSWImage = mutation[hnswImage]
type PreparedDeleteHNSWImage = mutation[imageSpace]
type imageSpace [32]byte

func PrepareSaveHNSWImage(m codec.HNSWManifest, chunks [][]byte) (*PreparedSaveHNSWImage, error) {
	if len(chunks) != int(m.Chunks) || len(chunks) == 0 {
		return nil, ErrInvalidRequest
	}
	if len(chunks) > DefaultMaxSingleCommandBytes/24 {
		return nil, ErrTooLarge
	}
	hash := sha256.New()
	img := hnswImage{chunks: make([][]byte, len(chunks))}
	size := len(chunks) * 24
	for i, data := range chunks {
		if len(data) > codec.MaxHNSWChunkBytes || size+len(data)+codec.EnvelopeOverheadBytes > DefaultMaxSingleCommandBytes {
			return nil, ErrTooLarge
		}
		raw, err := codec.EncodeHNSWGraphChunk(data)
		if err != nil {
			return nil, err
		}
		hash.Write(data)
		img.chunks[i] = raw
		size += len(raw)
	}
	digest := [32]byte(hash.Sum(nil))
	if m.Checksum != [32]byte{} && m.Checksum != digest {
		return nil, codec.ErrChecksumMismatch
	}
	m.Checksum = digest
	if _, err := codec.EncodeHNSWManifest(m); err != nil {
		return nil, err
	}
	img.manifest = m
	return newMutation(cmdHNSW, img, size, saveImage), nil
}

func saveImage(w *cmdScratch, s prefix.Scope, _ int64, img hnswImage) (any, error) {
	m := img.manifest
	key := prefix.HNSWManifestKey(s, m.SpaceID)
	raw, ok, err := w.Get(key)
	if err != nil {
		return nil, err
	}
	if ok {
		old, err := codec.DecodeHNSWManifest(raw)
		if err != nil {
			return nil, err
		}
		if m.Generation <= old.Generation || m.Sequence < old.Sequence {
			return nil, ErrConflict
		}
	}
	encoded, err := codec.EncodeHNSWManifest(m)
	if err != nil {
		return nil, err
	}
	deletePrefix(w, prefix.HNSWChunkPrefix(s, m.SpaceID))
	for i, data := range img.chunks {
		w.Set(prefix.HNSWGraphChunkKey(s, m.SpaceID, m.Generation, uint32(i)), data)
	}
	w.Set(key, encoded)
	return nil, nil
}

func PrepareDeleteHNSWImage(space [32]byte) (*PreparedDeleteHNSWImage, error) {
	if space == [32]byte{} {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdHNSW, imageSpace(space), 0, func(w *cmdScratch, s prefix.Scope, _ int64, id imageSpace) (any, error) {
		deletePrefix(w, prefix.HNSWChunkPrefix(s, prefix.Hash32(id)))
		w.Delete(prefix.HNSWManifestKey(s, prefix.Hash32(id)))
		return nil, nil
	}), nil
}
