package auth

func (s *Store) SetWriteGate(fn func() error) {
	s.writeGate = fn
}

func (s *Store) refuseNonLeaderWrite() error {
	g := s.writeGate
	if g == nil {
		return nil
	}
	return g()
}
