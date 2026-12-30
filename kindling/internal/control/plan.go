package control

import (
	"context"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

// planStop records the one plan an unplanned issue gets in place of triage.
// Nothing else is written, so the issue body and its comments are untouched.
//
// The ledger write is the only effect, and CompleteAttempt makes a repeat after
// a crash append nothing more.
func (s *Kindling) planStop(ctx context.Context, o observe.Observation, act decide.Action) error {
	s.log.Info("planning before triage", "issue", o.Issue.Number, "reason", act.Reason)
	err := s.publisher.Append(ctx, o.Issue.Number, decide.PlanStopAttempt(o.Facts, act, time.Now()))
	if err != nil {
		return err
	}
	s.sched.Add(o.Issue.Number)
	return nil
}
