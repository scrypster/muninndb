package hnsw

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
)

const chunkLimit = 1 << 20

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

func checksum(data []byte) []byte {
	return binary.BigEndian.AppendUint32(data, crc32.ChecksumIEEE(data))
}
func checked(data []byte) bool {
	n := len(data) - 4
	return n >= 0 && len(data) <= chunkLimit && binary.BigEndian.Uint32(data[n:]) == crc32.ChecksumIEEE(data[:n])
}
