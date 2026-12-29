package hnsw

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

const chunkLimit = 1 << 20

type manifest struct {
	Version                                 uint32
	Generation, Sequence                    uint64
	Count, Dim, Entry, Chunks, Construction uint32
	Legacy                                  bool
}

func (idx *Index) cacheKey(kind byte) []byte { return append(append([]byte{7}, idx.ws[:]...), kind) }
func (idx *Index) chunkKey(gen uint64, chunk uint32) []byte {
	k := binary.BigEndian.AppendUint64(idx.cacheKey(1), gen)
	return binary.BigEndian.AppendUint32(k, chunk)
}

func checksum(data []byte) []byte {
	return binary.BigEndian.AppendUint32(data, crc32.ChecksumIEEE(data))
}

func checked(data []byte) bool {
	n := len(data) - 4
	return n >= 0 && len(data) <= chunkLimit && binary.BigEndian.Uint32(data[n:]) == crc32.ChecksumIEEE(data[:n])
}

func (idx *Index) manifest(r pebble.Reader) manifest {
	v, c, err := r.Get(idx.cacheKey(2))
	if err != nil {
		return manifest{}
	}
	defer c.Close()
	var m manifest
	if !checked(v) || len(v) != binary.Size(m)+4 {
		return manifest{}
	}
	if err := binary.Read(bytes.NewReader(v), binary.BigEndian, &m); err != nil || m.Version != 1 {
		return manifest{}
	}
	return m
}

func (idx *Index) persistGraph(ctx context.Context, g *GraphImage) error {
	key := keys.HNSWNodeKey(idx.ws, g.ids[g.entry], 0xff)
	if _, closer, err := idx.db.Get(key); err != nil {
		return err
	} else {
		closer.Close()
	}
	old := idx.manifest(idx.db)
	m := manifest{Version: 1, Generation: old.Generation + 1, Sequence: g.sequence, Count: uint32(len(g.ids)), Dim: uint32(g.dim), Entry: g.entry, Construction: uint32(idx.efConstruction), Legacy: idx.legacy}
	err := g.pack(ctx, func(chunk []byte) error {
		if err := idx.db.Set(idx.chunkKey(m.Generation, m.Chunks), chunk, pebble.NoSync); err != nil {
			return err
		}
		m.Chunks++
		return nil
	})
	if err != nil {
		return err
	}
	idx.stage("chunks")
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := binary.Append(nil, binary.BigEndian, m)
	if err != nil {
		return err
	}
	batch := idx.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(idx.cacheKey(2), checksum(encoded), nil); err != nil {
		return err
	}
	prefix := idx.cacheKey(1)
	it, err := idx.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: keys.PrefixUpperBound(prefix)})
	if err != nil {
		return err
	}
	defer it.Close()
	first, end := idx.chunkKey(m.Generation, 0), idx.chunkKey(m.Generation, m.Chunks)
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) == len(first) && (bytes.Compare(k, first) < 0 || bytes.Compare(k, end) >= 0) {
			if err := batch.Delete(k, nil); err != nil {
				return err
			}
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}

func loadGraphBytes(count, n, d, edges int) int64 {
	return flatBytes(n, d) + int64(count)*9 + int64(edges)*4
}

func (idx *Index) readGraph(r pebble.Reader, src *GraphImage, m manifest, edgeCount int) (*GraphImage, overlay, error) {
	var delta overlay
	invalid := errInvalidGeneration
	if m.Count == 0 || m.Chunks == 0 || uint64(m.Count) > uint64(len(src.ids)) || m.Entry >= m.Count || m.Dim != uint32(src.dim) || m.Chunks > m.Count || constructionWidth(int(m.Construction)) != idx.efConstruction || m.Legacy != idx.legacy {
		return nil, delta, invalid
	}
	g := &GraphImage{sequence: m.Sequence, dim: src.dim, entry: m.Entry, ids: make([][16]byte, m.Count), slots: make(map[[16]byte]uint32, m.Count), slab: make([]float32, int(m.Count)*src.dim)}
	p := Params{Space: idx.ws}
	g.levels = make([]uint8, m.Count)
	g.offsets = make([]int, m.Count)
	g.edges = make([]uint32, edgeCount)
	offset := 0
	var row uint32
	for chunk := uint32(0); chunk < m.Chunks; chunk++ {
		raw, closer, err := r.Get(idx.chunkKey(m.Generation, chunk))
		if err != nil {
			return nil, delta, err
		}
		if !checked(raw) {
			closer.Close()
			return nil, delta, invalid
		}
		buf := bytes.Clone(raw[:len(raw)-4])
		closer.Close()
		for len(buf) > 0 {
			if len(buf) < 24 || row >= m.Count {
				return nil, delta, invalid
			}
			id := [16]byte(buf)
			slot, ok := src.slots[id]
			if !ok || (row > 0 && bytes.Compare(g.ids[row-1][:], id[:]) >= 0) || vecHash(src.vector(slot)) != binary.BigEndian.Uint64(buf[16:]) {
				return nil, delta, invalid
			}
			g.ids[row], g.slots[id] = id, row
			copy(g.vector(row), src.vector(slot))
			buf = buf[24:]
			level := levelFor(p, id)
			g.levels[row] = level
			g.offsets[row] = offset
			buf, err = g.decodeLayers(row, level, buf)
			if err != nil {
				return nil, delta, err
			}
			offset += 1 + M0 + int(level)*(M+1)
			row++
		}
	}
	if row != m.Count {
		return nil, delta, invalid
	}
	g.edges = g.edges[:offset]
	if err := g.validateLayers(idx.legacy); err != nil {
		return nil, delta, err
	}
	for i, id := range src.ids {
		if _, ok := g.slots[id]; !ok {
			v := src.vector(uint32(i))
			delta.put(id, append([]float32(nil), v...))
		}
	}
	return g, delta, nil
}

func decodeInto(dst []float32, buf []byte) {
	for i := range dst {
		dst[i] = math.Float32frombits(binary.BigEndian.Uint32(buf[i*4:]))
	}
	normalize(dst, dst)
}

func (g *GraphImage) pack(ctx context.Context, write func([]byte) error) error {
	buf := make([]byte, 0, min(chunkLimit, 256*len(g.ids)+16))
	flush := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := write(checksum(buf)); err != nil {
			return err
		}
		buf = buf[:0]
		return nil
	}
	for i, id := range g.ids {
		level := -1
		if len(g.levels) > 0 {
			level = int(g.levels[i])
		}
		if len(buf)+24+1+4*M0+max(0, level)*(1+4*M)+4 > chunkLimit {
			if err := flush(); err != nil {
				return err
			}
		}
		buf = append(buf, id[:]...)
		buf = binary.BigEndian.AppendUint64(buf, vecHash(g.vector(uint32(i))))
		for l := 0; l <= level; l++ {
			adj := g.neighbors(uint32(i), l)
			buf = append(buf, byte(len(adj)))
			for _, j := range adj {
				buf = binary.BigEndian.AppendUint32(buf, j)
			}
		}
	}
	return flush()
}

var errInvalidGeneration = errors.New("hnsw: invalid generation")

func (g *GraphImage) decodeLayers(row uint32, level uint8, buf []byte) ([]byte, error) {
	for l := 0; l <= int(level); l++ {
		if len(buf) == 0 || int(buf[0]) > maxConnections(l) || len(buf) < 1+4*int(buf[0]) {
			return nil, errInvalidGeneration
		}
		n := int(buf[0])
		buf = buf[1:]
		block := g.layer(row, l)

		block[0] = uint32(n)
		for j := 0; j < n; j++ {
			v := binary.BigEndian.Uint32(buf)
			if int(v) >= len(g.ids) || v == row {
				return nil, errInvalidGeneration
			}
			block[j+1] = v
			buf = buf[4:]
		}
	}
	return buf, nil
}
func (g *GraphImage) validateLayers(legacy bool) error {
	for i, l := range g.levels {
		if l > g.levels[g.entry] {
			return errInvalidGeneration
		}
		for j := 1; j <= int(l); j++ {
			for _, to := range g.neighbors(uint32(i), j) {
				if int(g.levels[to]) < j {
					return errInvalidGeneration
				}
			}
		}
	}
	if !legacy && len(g.levels) > 0 {
		if out, in := g.disconnected(); out+in != 0 {
			return errInvalidGeneration
		}
	}

	return nil
}
