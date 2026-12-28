package storage

import (
	"hash/fnv"
	"slices"
	"sync"
)

const lockStripes = 256

// stripedMutex is a fixed-size array of mutexes for lock striping.
// Replaces unbounded sync.Map-based lock pools. Memory usage is constant at
// lockStripes × sizeof(sync.Mutex) ≈ 6 KB regardless of key count.
//
// Two different keys may map to the same mutex stripe (false sharing), but at
// 256 stripes this is negligible in practice and safe — contention causes
// brief waiting, never data corruption.
type stripedMutex struct {
	mu [lockStripes]sync.Mutex
}

// For returns the mutex for the given byte key using FNV-32a hashing.
func (s *stripedMutex) For(key []byte) *sync.Mutex {
	return &s.mu[stripeIndex(key)]
}

func stripeIndex(key []byte) uint32 {
	h := fnv.New32a()
	h.Write(key)
	return h.Sum32() % lockStripes
}

// lockMany locks the stripes covering keys, each stripe once, in ascending
// stripe order, and returns the function that unlocks them. The fixed order
// is what keeps two multi-stripe holders from deadlocking each other. The
// stripes are not reentrant: the caller must hold none of them already.
func (s *stripedMutex) lockMany(keys [][]byte) (unlock func()) {
	var stripes stripeSet
	for _, k := range keys {
		stripes.add(k)
	}
	return stripes.lock(s)
}

type stripeSet struct {
	seen    [lockStripes]bool
	indices []uint32
}

func (s *stripeSet) add(key []byte) bool {
	index := stripeIndex(key)
	if s.seen[index] {
		return false
	}
	s.seen[index] = true
	s.indices = append(s.indices, index)
	return true
}

func (s *stripeSet) lock(m *stripedMutex) func() {
	indices := s.indices
	slices.Sort(indices)
	for _, index := range indices {
		m.mu[index].Lock()
	}
	return func() {
		for i := len(indices) - 1; i >= 0; i-- {
			m.mu[indices[i]].Unlock()
		}
	}
}
