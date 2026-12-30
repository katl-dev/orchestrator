package control

import (
	"context"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

// planStop records the one plan an unplanned issue gets in place of triage. The
// entry is its own replan decision: ledger.replan finds it, and the existing
// replan steps then run the planner and deliver the plan on the kept pull
// request or from the default branch. Nothing else is written, so the issue
// body and its comments are untouched.
//
// The ledger write is the only effect, and CompleteAttempt makes a repeat after
// a crash append nothing more: the entry names its own start as the decision it
// completes, and planFirst finds no second entry eligible once one exists.
func (s *Kindling) planStop(ctx context.Context, o observe.Observation, act decide.Action) error {
	started := time.Now()
	t := ledger.Triage{Action: ledger.TriageRedo, Reason: act.Reason}
	target := &ledger.TriageTarget{Stop: act.Reason}
	if o.PR != nil && o.PR.State == "open" {
		t.PRDisposition = ledger.PrKeep
		target.PR, target.Head = o.PR.Number, o.PR.Head.SHA
	}
	s.log.Info("planning before triage", "issue", o.Issue.Number, "reason", act.Reason)
	err := s.appendAttempt(ctx, nil, o.Issue.Number, ledger.Attempt{
		Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned, Detail: "one plan before triage: " + act.Reason, Started: started,
		Triage: &t, TriageTarget: target, Replan: &ledger.ReplanCompletion{TriageStarted: started},
	})
	if err != nil {
		return err
	}
	s.sched.Add(o.Issue.Number)
	return nil
}
