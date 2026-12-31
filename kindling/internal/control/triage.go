package control

import (
	"context"
	"errors"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/unblock"
)

// applyUnblock carries out an unblock and records a refusal of it.
func (s *Kindling) applyUnblock(ctx context.Context, o observe.Observation, limits config.Limits) error {
	err := s.unblocker.Apply(ctx, o.Facts, limits)
	if errors.Is(err, issue.ErrDiagnosisReobserve) {
		s.sched.Add(o.Issue.Number)
		return nil
	}
	var refused unblock.Refusal
	if !errors.As(err, &refused) {
		return err
	}
	// Once the refusal is recorded, the next pass retries cleanup and
	// derives the fallback without retrying the same links.
	n := o.Issue.Number
	if err := s.publisher.Append(ctx, n, issue.RefusedDecision(refused.Error())); err != nil {
		return err
	}
	if err := s.unblocker.ClearSplitMarker(ctx, n); err != nil {
		return err
	}
	s.sched.Add(n)
	return nil
}
