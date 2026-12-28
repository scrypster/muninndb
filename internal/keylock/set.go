package keylock

import "sync"

type Set[K comparable] struct {
	mu   sync.Mutex
	held map[K]chan struct{}
}

func (s *Set[K]) Lock(keys ...K) func() {
	if len(keys) == 0 {
		return func() {}
	}
	s.mu.Lock()
	for {
		wait := s.blocker(keys)
		if wait == nil {
			break
		}
		s.mu.Unlock()
		<-wait
		s.mu.Lock()
	}
	if s.held == nil {
		s.held = make(map[K]chan struct{}, len(keys))
	}
	done := make(chan struct{})
	for _, key := range keys {
		s.held[key] = done
	}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		for _, key := range keys {
			delete(s.held, key)
		}
		s.mu.Unlock()
		close(done)
	}
}

func (s *Set[K]) blocker(keys []K) chan struct{} {
	for _, key := range keys {
		if done := s.held[key]; done != nil {
			return done
		}
	}
	return nil
}
