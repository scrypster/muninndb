package storage

import "time"

func (tc *TransitionCache) EvictColdForTest(cutoff time.Time) {
	tc.evictCold(cutoff)
}
