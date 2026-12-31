package control

import (
	"context"
	"errors"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

// perform returns the job function that runs m and stores what it decided.
func (s *Kindling) perform(m jobs.Job, o observe.Observation) func(context.Context, *attempt.Job) error {
	return func(ctx context.Context, j *attempt.Job) error {
		update, err := m.Run(ctx, s.attempts.Context(j), o.Snapshot)
		if update == nil {
			return err
		}
		if delivery, ok := update.(issue.Delivery); ok && len(delivery.Batch) == 1 {
			a := &delivery.Batch[0]
			if a.Outcome == ledger.OutcomeRebased && a.DeliveryGrant != nil {
				if grantErr := s.attempts.GrantCleanRebase(ctx, j, a); grantErr != nil {
					return errors.Join(err, grantErr)
				}
			}
		}
		return errors.Join(err, s.delivery.Apply(ctx, j.Issue, j.ShowStep, update))
	}
}
