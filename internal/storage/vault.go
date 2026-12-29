package storage

import (
	"errors"
)

var ErrVaultNameCollision = errors.New("vault name already exists")
