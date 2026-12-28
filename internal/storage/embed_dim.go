package storage

import (
	"bytes"
	"slices"

	"github.com/scrypster/muninndb/internal/types"
)

func (ps *PebbleStore) CheckEmbeddingDim(ws [8]byte, cached, size int) error {
	if cached > 0 {
		return types.CheckDim(cached, size)
	}
	want, err := ps.VaultEmbedDimOnDisk(ws)
	if err != nil {
		return err
	}
	return types.CheckDim(want, size)
}

type embeddingDimension struct {
	size    int
	err     error
	release func()
}

func (ps *PebbleStore) holdEmbeddingDim(ws [8]byte) embeddingDimension {
	lock := &ps.locksForVault(ws).dimension
	lock.RLock()
	size, err := ps.VaultEmbedDimOnDisk(ws)
	if size != 0 || err != nil {
		return embeddingDimension{size, err, lock.RUnlock}
	}
	lock.RUnlock()
	lock.Lock()
	size, err = ps.VaultEmbedDimOnDisk(ws)
	return embeddingDimension{size, err, lock.Unlock}
}

func (dim embeddingDimension) check(size int) error {
	if size == 0 {
		return nil
	}
	if dim.err != nil {
		return dim.err
	}
	return types.CheckDim(dim.size, size)
}

type embeddingWrites map[[8]byte]embeddingDimension

func (writes embeddingWrites) acquire(ps *PebbleStore) {
	vaults := make([][8]byte, 0, len(writes))
	for ws := range writes {
		vaults = append(vaults, ws)
	}
	slices.SortFunc(vaults, func(a, b [8]byte) int {
		return bytes.Compare(a[:], b[:])
	})
	for _, ws := range vaults {
		writes[ws] = ps.holdEmbeddingDim(ws)
	}
}

func (writes embeddingWrites) release() {
	for _, dim := range writes {
		dim.release()
	}
}

func (writes embeddingWrites) record(ws [8]byte, size int) {
	if size > 0 && writes[ws].size == 0 {
		dim := writes[ws]
		dim.size = size
		writes[ws] = dim
	}
}

// DimFromLen maps a vector length (number of float32 elements, or quantized byte count)
// to an EmbedDimension enum value. Returns EmbedOther for any non-zero unknown length.
func DimFromLen(n int) types.EmbedDimension {
	switch n {
	case 0:
		return types.EmbedNone
	case 384:
		return types.Embed384
	case 768:
		return types.Embed768
	case 1536:
		return types.Embed1536
	case 3072:
		return types.Embed3072
	default:
		if n > 0 {
			return types.EmbedOther
		}
		return types.EmbedNone
	}
}
