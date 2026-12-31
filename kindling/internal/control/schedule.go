package control

// setNeedsPlan updates the ranking currently published to the scheduler.
func (s *Kindling) setNeedsPlan(n int, needsPlan bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ranks.SetNeedsPlan(n, needsPlan)
}
