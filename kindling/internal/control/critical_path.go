package control

import "github.com/katl-dev/orchestrator/kindling/internal/control/backlog"

// publishedWaits returns the last complete wait graph. It is immutable, so a
// reader needs no lock.
func (s *Kindling) publishedWaits() *backlog.Graph {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.poll.waitGraph
}
