package storage

import (
	"fmt"
)

func storedEmbeddingWidth(val []byte) (int, error) {
	if len(val) <= 8 {
		return 0, fmt.Errorf("vault embed dim: invalid vector length %d", len(val))
	}
	return len(val) - 8, nil
}
