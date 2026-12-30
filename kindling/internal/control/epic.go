package control

import (
	"context"
	"slices"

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
	for _, r := range reports {
		if !slices.Contains(s.reports, r) {
			s.log.Warn("epic problem", "issue", r.Issue, "problem", r.Problem)
		}
	}
	s.epics, s.reports = epics, reports
	s.epicsRead = true
	return nil
}

// openEpics returns what the last resync found, and false before the first.
func (s *Kindling) openEpics() ([]intake.EpicState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.epics), s.epicsRead
}
