package control

import (
	"context"
	"errors"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/obsolete"
)

// applyClosure closes the issue as its assessment decided and settles a
// refusal of it.
func (s *Kindling) applyClosure(ctx context.Context, o observe.Observation) error {
	decision, assessment := o.PendingClosure()
	var rejected filing.Refusal
	err := s.closer.Close(ctx, o.Snapshot, decision, assessment)
	if errors.As(err, &rejected) {
		doc, err := s.store.Load(o.Issue.Number)
		if err != nil {
			return err
		}
		if doc.EpicSplit.RefusedAgain(o.Issue.Number) {
			return s.appendAttempt(ctx, nil, o.Issue.Number, ledger.Attempt{
				Role: ledger.RoleKindling, Outcome: ledger.OutcomeFilingRefused, Started: time.Now(), Detail: rejected.Error(),
			})
		}
		// The same condition the assessment checks takes the same route here.
		if rejected == obsolete.SourceChanged || rejected == obsolete.SourceChangedDuringTransfer {
			if err := s.appendAttempt(ctx, nil, o.Issue.Number, issue.RefusedDecision(rejected.Error())); err != nil {
				return err
			}
			s.sched.Add(o.Issue.Number)
			return nil
		}
		if assessment.Purpose == ledger.PurposeCeilingClosure || decision.Purpose == ledger.PurposeCeilingTriage {
			return s.handOver(ctx, o, *decide.CeilingHold(o.Facts, rejected.Error()).Statement)
		}
		return s.handOver(ctx, o, decide.FixedStatement(ledger.CauseTriage, rejected.Error()))
	}
	return err
}
