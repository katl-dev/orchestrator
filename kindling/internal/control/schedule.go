package control

import "github.com/katl-dev/orchestrator/kindling/internal/control/backlog"

// progressLocked combines the lane board and planning facts. The caller holds mu.
func (s *Kindling) progressLocked(n int, needsPlan bool) backlog.Progress {
	switch {
	case s.board.InFlight(n):
		return backlog.InFlight
	case needsPlan:
		return backlog.NeedsPlan
	default:
		return backlog.ReadyToImplement
	}
}

// setProgressLocked updates the ranking currently published to the scheduler.
// The caller holds mu.
func (s *Kindling) setProgressLocked(n int, needsPlan bool) {
	s.ranks.SetProgress(n, s.progressLocked(n, needsPlan))
}
