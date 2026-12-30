package control

// markStarted holds mu so that a resync that replaces the ranking keeps the mark.
func (s *Kindling) markStarted(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ranks.MarkStarted(n)
}
