package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
)

// keepEpics brings the open epics to the form selection reads and records what
// intake found about them.
func (s *Kindling) keepEpics(ctx context.Context, withPR map[int]bool) error {
	epics, reports, err := s.intake.KeepEpics(ctx, withPR)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.poll.keepEpics(s.log, epics, reports)
	return nil
}

// openEpics returns what the last resync found, and false before the first.
func (s *Kindling) openEpics() ([]intake.EpicState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.poll.openEpics()
}
