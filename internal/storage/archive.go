package storage

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/types"
)

type vaultArchive struct {
	manifest MuninnManifest
	data     io.ReaderAt
	size     int64
	file     *os.File
	width    int
	sections map[byte]archiveSection
	active   []byte
	callers  map[ULID]bool
}

func (a *vaultArchive) close() {
	if a.file != nil {
		a.file.Close()
		if err := os.Remove(a.file.Name()); err != nil {
			slog.Warn("import: cannot remove staged archive", "err", err)
		}
	}
}

func (a *vaultArchive) stage(r io.Reader, size int64) (string, error) {
	a.size = size
	var memory bytes.Buffer
	var dst io.Writer
	if size <= bulkBatchBytes {
		memory.Grow(int(size))
		dst = &memory
	} else {
		f, err := os.CreateTemp("", "muninn-import-*")
		if err != nil {
			return "", err
		}
		a.file = f
		dst = f
	}
	hash := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(dst, hash), r, size); err != nil {
		return "", err
	}
	if a.file != nil {
		a.data = a.file
	} else {
		a.data = bytes.NewReader(memory.Bytes())
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

type archiveStream struct {
	ctx context.Context
	src io.Reader
}

func (s archiveStream) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.src.Read(p)
}

func (a *vaultArchive) read(ctx context.Context, r io.Reader, opts ImportOpts) error {
	gz, err := gzip.NewReader(archiveStream{ctx: ctx, src: r})
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var manifest, verified bool
	var checksum string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		switch h.Name {
		case "manifest.json":
			if manifest {
				return fmt.Errorf("archive has a duplicate manifest.json entry")
			}
			dec := json.NewDecoder(tr)
			if err := dec.Decode(&a.manifest); err != nil {
				return fmt.Errorf("decode manifest: %w", err)
			}
			if err := dec.Decode(new(any)); err != io.EOF {
				return fmt.Errorf("trailing data in manifest.json")
			}
			manifest = true
			if !opts.SkipCompatCheck {
				if a.manifest.SchemaVersion != MuninnSchemaVersion {
					return fmt.Errorf("schema version mismatch: archive=%d, current=%d", a.manifest.SchemaVersion, MuninnSchemaVersion)
				}
				if opts.ExpectedModel != "" && a.manifest.EmbedderModel != opts.ExpectedModel {
					return fmt.Errorf("embedder model mismatch: archive=%q, expected=%q", a.manifest.EmbedderModel, opts.ExpectedModel)
				}
			}
		case "data.kvs":
			if !manifest {
				return fmt.Errorf("data.kvs encountered before manifest.json")
			}
			if a.data != nil {
				return fmt.Errorf("archive has a duplicate data.kvs entry")
			}
			checksum, err = a.stage(tr, h.Size)
			if err != nil {
				return fmt.Errorf("stage data.kvs: %w", err)
			}
		case "checksum.txt":
			if a.data == nil {
				return fmt.Errorf("checksum.txt encountered before data.kvs")
			}
			if verified {
				return fmt.Errorf("archive has a duplicate checksum.txt entry")
			}
			expected, err := io.ReadAll(io.LimitReader(tr, int64(len(checksum)+3)))
			if err != nil {
				return err
			}
			if int64(len(expected)) != h.Size || strings.TrimSpace(string(expected)) != checksum {
				return fmt.Errorf("archive checksum mismatch")
			}
			verified = true
		}
	}
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return fmt.Errorf("finish gzip stream: %w", err)
	}
	if !manifest {
		return fmt.Errorf("archive missing manifest.json")
	}
	if a.data == nil && a.manifest.EngramCount != 0 {
		return fmt.Errorf("archive missing data.kvs but manifest shows %d engrams", a.manifest.EngramCount)
	}
	if !verified && a.data != nil {
		slog.Warn("import: archive has no checksum.txt (legacy export)")
	}
	return ctx.Err()
}

func (a *vaultArchive) validate(ctx context.Context, ws [8]byte, opts ImportOpts) error {
	var count int64
	var decoder erf.ScanDecoder
	var previous ULID
	a.sections = make(map[byte]archiveSection)
	a.callers = make(map[ULID]bool)
	r := archiveSection{data: a.data, size: a.size}.reader(ws)
	var offset int64
	err := r.scan(ctx, func(key, value []byte) error {
		p := key[0]
		if !slices.Contains(vaultScopedExportPrefixes, p) {
			return fmt.Errorf("unexpected vault prefix 0x%02x", p)
		}
		if p == prefix.EmbedModel {
			switch {
			case len(key) == 26 && key[9] == 'a' && len(value) == 1 && value[0] == 1:
				a.callers[ULID(key[10:])] = true
			case len(key) == 10 && key[9] == 's' && a.active == nil:
				a.active = bytes.Clone(value)
			default:
				return fmt.Errorf("invalid archive embedding metadata")
			}
		}
		section, seen := a.sections[p]
		if !seen {
			section = archiveSection{data: a.data, offset: offset}
		} else if section.offset+section.size != offset {
			return fmt.Errorf("archive prefix 0x%02x is not contiguous", p)
		}
		offset = a.size - r.body.N
		section.size = offset - section.offset
		a.sections[p] = section
		if p == prefix.Engram || p == prefix.Embedding {
			if len(key) != 25 {
				return fmt.Errorf("invalid key length %d for prefix 0x%02x", len(key), p)
			}
			if seen && bytes.Compare(previous[:], key[9:]) >= 0 {
				return fmt.Errorf("duplicate or out-of-order key %x", key)
			}
			previous = ULID(key[9:])
		}
		if p == prefix.Engram {
			if _, _, err := decoder.Decode(ULID(key[9:]), value); err != nil {
				return fmt.Errorf("decode engram %x: %w", key[9:], err)
			}
			count++
		}
		return observeArchiveDimension(&a.width, p, value)
	})
	if err != nil {
		return err
	}
	if count != a.manifest.EngramCount {
		return fmt.Errorf("engram count mismatch: archive=%d, manifest=%d", count, a.manifest.EngramCount)
	}
	dimension := a.manifest.Dimension
	if dimension < 0 {
		return fmt.Errorf("invalid archive dimension %d", dimension)
	}
	if a.width > 0 {
		if err := types.CheckDim(dimension, a.width); err != nil {
			return fmt.Errorf("archive dimension mismatch: %w", err)
		}
		dimension = a.width
	}
	if !opts.SkipCompatCheck && opts.ExpectedDimension != 0 && opts.ExpectedDimension != dimension {
		return fmt.Errorf("dimension mismatch: archive=%d, expected=%d", dimension, opts.ExpectedDimension)
	}
	return nil
}

type archiveSection struct {
	data         io.ReaderAt
	offset, size int64
}

type archiveReader struct {
	ws         [8]byte
	body       io.LimitedReader
	length     [4]byte
	key, value []byte
}

func (s archiveSection) reader(ws [8]byte) *archiveReader {
	data := io.NewSectionReader(s.data, s.offset, s.size)
	return &archiveReader{ws: ws, body: io.LimitedReader{R: bufio.NewReader(data), N: s.size}}
}

func (r *archiveReader) readSize() (int, error) {
	if _, err := io.ReadFull(&r.body, r.length[:]); err != nil {
		return 0, err
	}
	n := binary.BigEndian.Uint32(r.length[:])
	if int64(n) > r.body.N {
		return 0, io.ErrUnexpectedEOF
	}
	return int(n), nil
}

func (r *archiveReader) next() error {
	n, err := r.readSize()
	if err != nil {
		return fmt.Errorf("read key length: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("empty key in data.kvs")
	}
	r.key = slices.Grow(r.key[:0], n+8)[:n+8]
	if _, err := io.ReadFull(&r.body, r.key[8:]); err != nil {
		return err
	}
	r.key[0] = r.key[8]
	copy(r.key[1:9], r.ws[:])
	n, err = r.readSize()
	if err != nil {
		return fmt.Errorf("read value length: %w", err)
	}
	r.value = slices.Grow(r.value[:0], n)[:n]
	_, err = io.ReadFull(&r.body, r.value)
	return err
}

func (r *archiveReader) scan(ctx context.Context, visit func(key, value []byte) error) error {
	for r.body.N > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.next(); err != nil {
			return err
		}
		if err := visit(r.key, r.value); err != nil {
			return err
		}
	}
	return ctx.Err()
}

type archiveRecords struct {
	ctx              context.Context
	records, vectors *archiveReader
}

func (s archiveRecords) forEachRecord(visit func(ULID, []byte) error) error {
	return s.records.scan(s.ctx, func(key, value []byte) error {
		return visit(ULID(key[9:]), value)
	})
}

func (s archiveRecords) advanceEmbedding(id ULID) ([]byte, error) {
	r := s.vectors
	for len(r.key) == 0 || bytes.Compare(r.key[9:], id[:]) < 0 {
		if r.body.N == 0 {
			return nil, nil
		}
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		if err := r.next(); err != nil {
			return nil, err
		}
	}
	if bytes.Equal(r.key[9:], id[:]) {
		return r.value, nil
	}
	return nil, nil
}
