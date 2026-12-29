package storage

import (
	"crypto/sha256"
)

func ContentHash(content string) [32]byte {
	return sha256.Sum256([]byte(content))
}
