package control

import (
	"context"
	"errors"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

// handOver raises the hold the rule asked for. An update can succeed after
// observation, ending the reason for a failed-update installation hold.
func (s *Kindling) handOver(ctx context.Context, o observe.Observation, st ledger.Statement) error {
	dropped, err := s.holds.Raise(ctx, o.Snapshot, st, func() bool {
		return st.Category == ledger.CategoryInstallation && errors.Is(o.RecoveryProblem, decide.ErrRecoveryUpdateFailed) && !s.updates.Failing()
	})
	if dropped {
		s.log.Info("skipping installation hold after a successful kindling update", "issue", o.Issue.Number)
		s.sched.Add(o.Issue.Number)
	}
	return err
}
