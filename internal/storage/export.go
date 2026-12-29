package storage

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/vmihailenco/msgpack/v5"
)

// vaultScopedExportPrefixes lists every prefix scoped by a vault workspace
// that should be exported. 0x01 (engrams) is iterated first with the engram
// count tracked. 0x0E (VaultMetaKey) and 0x0F (VaultNameIndexKey) are
// global/name keys excluded from the data stream (written by WriteVaultName
// on import). 0x11 (DigestFlagsKey) is globally keyed by ULID — excluded.
var vaultScopedExportPrefixes = []byte{
	prefix.Engram, prefix.Meta, prefix.AssocFwd, prefix.AssocRev,
	prefix.FTSPosting, prefix.Trigram, prefix.HNSWNode, prefix.FTSStats,
	prefix.TermStats, prefix.Contradiction, prefix.StateIndex, prefix.TagIndex,
	prefix.CreatorIndex, prefix.RelevanceBucket, prefix.Coherence, prefix.VaultWeights,
	prefix.AssocWeightIndex, prefix.VaultCount, prefix.Provenance, prefix.BucketMigration,
	prefix.Embedding, prefix.Episode, prefix.FTSVersion, prefix.Ordinal, prefix.ContentHash, prefix.RawTagRange,
	prefix.UpsertKey, prefix.EmbedModel,
}

// ExportVaultData streams all vault-scoped keys to w as a gzip'd tar archive.
//
// The archive contains three entries:
//   - manifest.json: JSON-encoded MuninnManifest
//   - data.kvs: binary stream of (key_len uint32 BE)(key bytes)(val_len uint32 BE)(val bytes)
//     where the 8 workspace bytes are stripped from bytes 1-8 of every key.
//   - checksum.txt: SHA256 checksum of the data.kvs byte stream ("sha256:<hex>\n")
//
// Returns an ExportResult with the engram count and total key count.
func (ps *PebbleStore) ExportVaultData(
	ctx context.Context,
	ws [8]byte,
	vaultName string,
	opts ExportOpts,
	w io.Writer,
) (*ExportResult, error) {
	snap := ps.db.NewSnapshot()
	defer snap.Close()
	scan := func(visit func(key, value []byte) error) error {
		for _, p := range vaultScopedExportPrefixes {
			if p == prefix.EmbedModel {
				if err := ps.scanVaultPrefix(ctx, snap, ws, p, func(key, value []byte) error {
					if len(key) == 26 && key[9] == 'a' {
						return visit(key, value)
					}
					if len(key) != 10 || key[9] != 's' {
						return nil
					}
					m, err := portableManifest(value, opts.EmbedderModel, opts.Dimension)
					if err != nil || m == nil {
						return err
					}
					data, err := msgpack.Marshal(m)
					if err != nil {
						return err
					}
					return visit(key, data)
				}); err != nil {
					return err
				}
				continue
			}
			if err := ps.scanVaultPrefix(ctx, snap, ws, p, visit); err != nil {
				return fmt.Errorf("export prefix 0x%02x: %w", p, err)
			}
		}
		return ctx.Err()
	}
	model, err := getFromReader(snap, keys.EmbedModelKey(ws))
	if err != nil {
		return nil, fmt.Errorf("export: read embedding model: %w", err)
	}
	if len(model) > 0 {
		opts.EmbedderModel = string(model)
	}
	return WriteVaultArchive(vaultName, opts, ps.now(), w, scan)
}

func WriteVaultArchive(vaultName string, opts ExportOpts, at time.Time, w io.Writer, scan func(func([]byte, []byte) error) error) (*ExportResult, error) {
	var result ExportResult
	var size int64
	err := scan(func(key, value []byte) error {
		strippedKeySize := len(key) - 8
		size += int64(4 + strippedKeySize + 4 + len(value))
		result.TotalKeys++
		if key[0] == prefix.Engram {
			result.EngramCount++
		}
		return observeArchiveDimension(&opts.Dimension, key[0], value)
	})
	if err != nil {
		return nil, err
	}
	manifest := MuninnManifest{
		MuninnVersion: "1",
		SchemaVersion: MuninnSchemaVersion,
		Vault:         vaultName,
		EmbedderModel: opts.EmbedderModel,
		Dimension:     opts.Dimension,
		EngramCount:   result.EngramCount,
		CreatedAt:     at.UTC(),
		ResetMetadata: opts.ResetMetadata,
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("export: marshal manifest: %w", err)
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	header := func(name string, size int64) error {
		return tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: size, ModTime: manifest.CreatedAt})
	}
	if err := header("manifest.json", int64(len(encoded))); err != nil {
		return nil, fmt.Errorf("export: manifest header: %w", err)
	}
	if _, err := tw.Write(encoded); err != nil {
		return nil, fmt.Errorf("export: write manifest: %w", err)
	}
	if err := header("data.kvs", size); err != nil {
		return nil, fmt.Errorf("export: data header: %w", err)
	}

	hash := sha256.New()
	data := io.MultiWriter(tw, hash)
	var buf []byte
	err = scan(func(key, value []byte) error {
		buf = binary.BigEndian.AppendUint32(buf[:0], uint32(len(key)-8))
		buf = append(buf, key[0])
		buf = append(buf, key[9:]...)
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(value)))
		if _, err := data.Write(buf); err != nil {
			return err
		}
		_, err := data.Write(value)
		return err
	})
	if err != nil {
		return nil, err
	}
	checksum := []byte("sha256:" + hex.EncodeToString(hash.Sum(nil)) + "\n")
	if err := header("checksum.txt", int64(len(checksum))); err != nil {
		return nil, fmt.Errorf("export: checksum header: %w", err)
	}
	if _, err := tw.Write(checksum); err != nil {
		return nil, fmt.Errorf("export: write checksum: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("export: tar close: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("export: gzip close: %w", err)
	}
	return &result, nil
}

func observeArchiveDimension(width *int, p byte, value []byte) error {
	var n int
	switch p {
	case prefix.Embedding:
		size, err := storedEmbeddingWidth(value)
		if err != nil {
			return err
		}
		n = size
	case prefix.Engram:
		if len(value) < erf.HeaderSize || value[4] != erf.Version || value[5]&erf.FlagHasEmbedding == 0 {
			return nil
		}
		legacy, err := erf.Decode(value)
		if err != nil {
			return err
		}
		n = len(legacy.Embedding)
		if n == 0 {
			return nil
		}
	default:
		return nil
	}
	if err := types.CheckDim(*width, n); err != nil {
		return err
	}
	*width = n
	return nil
}

func EncodeArchiveEngram(e *Engram) ([]byte, error) { return encodeRecordV2(e) }
func EncodeArchiveAssociation(a Association) [30]byte {
	base := encodeAssocValue(a.RelType, a.Confidence, a.CreatedAt, a.LastActivated, a.PeakWeight, a.CoActivationCount)
	var raw [30]byte
	copy(raw[:], base[:])
	binary.BigEndian.PutUint32(raw[26:], uint32(a.RestoredAt))
	return raw
}
