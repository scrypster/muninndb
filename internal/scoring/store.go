package scoring

import (
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
)

// lastUpdateLRUSize is the maximum number of (vault, engram) pairs tracked for
// RecordFeedback throttling. Entries are evicted in LRU order once the cache
// is full, preventing unbounded memory growth.
const lastUpdateLRUSize = 10_000

type FeedbackThrottle struct {
	mu      sync.Mutex
	updates *lru.Cache[[24]byte, time.Time]
}

func NewFeedbackThrottle() *FeedbackThrottle {
	updates, _ := lru.New[[24]byte, time.Time](lastUpdateLRUSize)
	return &FeedbackThrottle{updates: updates}
}

func (f *FeedbackThrottle) Purge() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates.Purge()
}

func (f *FeedbackThrottle) Allow(ws [8]byte, signal FeedbackSignal) bool {
	var key [24]byte
	copy(key[:8], ws[:])
	copy(key[8:], signal.EngramID[:])
	f.mu.Lock()
	defer f.mu.Unlock()
	if last, ok := f.updates.Peek(key); ok && signal.Timestamp.Sub(last) < 30*time.Minute {
		return false
	}
	f.updates.Add(key, signal.Timestamp)
	return true
}
