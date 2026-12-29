package storage

import (
	"container/list"
	"sync"
)

type bodyCacheKey struct {
	CacheGen      uint64
	DatasetID     [16]byte
	IncarnationID [16]byte
	EngramID      [16]byte
	BodyRev       uint64
}

type bodyCacheEntry struct {
	key          bodyCacheKey
	body         string
	lastAccessNs int64
}

type bodyCache struct {
	mu       sync.Mutex
	capacity int
	entries  map[bodyCacheKey]*list.Element
	order    *list.List
}

func newBodyCache(capacity int) *bodyCache {
	if capacity <= 0 {
		capacity = DefaultBodyCacheCapacity
	}
	return &bodyCache{
		capacity: capacity,
		entries:  make(map[bodyCacheKey]*list.Element, capacity),
		order:    list.New(),
	}
}

func (c *bodyCache) Get(key bodyCacheKey, readOnly bool) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return "", false
	}
	if !readOnly {
		c.order.MoveToFront(elem)
	}
	return elem.Value.(*bodyCacheEntry).body, true
}

func (c *bodyCache) Put(key bodyCacheKey, body string, readOnly bool) {
	if readOnly {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return
	}
	if c.order.Len() >= c.capacity {
		back := c.order.Back()
		if back != nil {
			evicted := back.Value.(*bodyCacheEntry)
			delete(c.entries, evicted.key)
			c.order.Remove(back)
		}
	}
	elem := c.order.PushFront(&bodyCacheEntry{key: key, body: body})
	c.entries[key] = elem
}

func (c *bodyCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}
