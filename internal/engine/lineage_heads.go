package engine

import (
	"sync"

	"github.com/scrypster/muninndb/internal/storage"
)

const maxLineageHeads = 65536

type lineageHeadCache struct {
	mu      sync.RWMutex
	version uint64
	heads   map[lineageMember]storage.ULID
}

type lineageMember struct {
	vault [8]byte
	id    storage.ULID
}

func (c *lineageHeadCache) lookup(ws [8]byte, id storage.ULID, version uint64) (storage.ULID, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	head, ok := c.heads[lineageMember{ws, id}]
	return head, ok && version == c.version
}

func (c *lineageHeadCache) remember(ws [8]byte, members map[storage.ULID]bool, head storage.ULID, version uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if version < c.version {
		return
	}
	if c.heads == nil || c.version != version {
		c.version = version
		c.heads = make(map[lineageMember]storage.ULID)
	}
	for id := range members {
		if id != head {
			if len(c.heads) >= maxLineageHeads {
				clear(c.heads)
			}
			c.heads[lineageMember{ws, id}] = head
		}
	}
}
