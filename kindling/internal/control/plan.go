package control

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// planJob asks the planner for an initial or replacement plan. The ledger
// records the attempt before the plan itself. A stop between those records
// costs a repeated plan, and a missing display is retried from its record.
func (s *Kindling) planJob(ctx context.Context, o observed) error {
	n := o.issue.Number
	profile := escalate(o.ledger, config.RolePlanner, s.config().Roles[config.RolePlanner].Profiles, 0)
	started := time.Now()
	work, env, _, err := s.readOnlyCheckout(ctx, n, s.defaultRef())
	if err != nil {
		return err
	}
	brief, err := s.planBrief(ctx, o)
	if err != nil {
		return err
	}
	rec := Attempt{Role: config.RolePlanner, Profile: profile, EnvID: env.ID, Started: started}
	ceilingRemainder := o.ledger.ceilingRemainder() != nil
	if ceilingRemainder {
		rec.Purpose = purposeCeilingRemainder
	}
	run, err := s.runAgent(ctx, n, &rec, env, work, agentTurn{text: brief}, nil, nil)
	if err != nil {
		return err
	}

	var result plannerResult
	read := func(run agentRun) ([]string, error) {
		rec.Outcome, rec.Detail = run.outcome, run.detail
		if run.outcome != "" {
			return nil, nil
		}
		result = plannerResult{}
		switch err := json.Unmarshal(run.result, &result); {
		case err != nil:
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		case ceilingRemainder && (result.Status != "plan" || !issues.SameOutcome(result.ExcludedOutcome, o.replan.Triage.MovedOutcome)):
			rec.Outcome, rec.Detail = outcomeFailed, "The replacement plan must exclude the recorded moved outcome."
		case result.Status == outcomeStopped:
			problems := validateNeed(rec.Role, result.Need)
			if len(problems) == 0 {
				rec.stop(result.Need)
			}
			return problems, nil
		case result.Status == outcomeMet:
			return nil, s.checkMet(ctx, work, result.Met, &rec)
		case result.Status != "plan" || strings.TrimSpace(result.Plan) == "":
			rec.Outcome, rec.Detail = outcomeFailed, "returned no plan"
		default:
			rec.Outcome = outcomeDone
		}
		return nil, nil
	}
	problems, err := read(run)
	if err != nil {
		return err
	}
	if err := s.repairResult(ctx, n, &rec, env, work, brief, "result", run, nil, problems, read); err != nil {
		return s.recordRepairError(ctx, n, rec, err)
	}
	if rec.Outcome != outcomeDone || rec.Purpose != purposeCeilingRecovery && rec.Purpose != purposeCeilingRemainder {
		if err := s.appendAttempt(ctx, n, rec); err != nil {
			return err
		}
	}
	if rec.Outcome != outcomeDone {
		return nil
	}
	plan := Plan{Started: rec.Started, Profile: rec.Profile, Text: result.Plan, ExcludedOutcome: result.ExcludedOutcome}
	if ceilingRemainder {
		// Preserve the recorded quote for the scope check in remainderAction.
		plan.ExcludedOutcome = o.replan.Triage.MovedOutcome
	}
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		if rec.Purpose == purposeCeilingRecovery || rec.Purpose == purposeCeilingRemainder {
			// A replacement is bounded even if publication is interrupted.
			d.completeAttempt(n, rec)
		}
		addRecord(&d.Plans, plan, n, keyMarker(kindPlan, timeKey(plan.Started)), renderPlan(plan))
	})
}

// planStop records the one plan an unplanned issue gets in place of triage. The
// entry is its own replan decision: ledger.replan finds it, and the existing
// replan steps then run the planner and deliver the plan on the kept pull
// request or from the default branch. Nothing else is written, so the issue
// body and its comments are untouched.
//
// The ledger write is the only effect, and completeAttempt makes a repeat after
// a crash append nothing more: the entry names its own start as the decision it
// completes, and planFirst finds no second entry eligible once one exists.
func (s *Kindling) planStop(ctx context.Context, o observed, act action) error {
	started := time.Now()
	t := Triage{Action: triageRedo, Reason: act.reason}
	target := &triageTarget{Stop: act.reason}
	if o.pr != nil && o.pr.State == "open" {
		t.PRDisposition = prKeep
		target.PR, target.Head = o.pr.Number, o.pr.Head.SHA
	}
	s.log.Info("planning before triage", "issue", o.issue.Number, "reason", act.reason)
	err := s.appendAttempt(ctx, o.issue.Number, Attempt{
		Role: roleKindling, Outcome: outcomeReplanned, Detail: "one plan before triage: " + act.reason, Started: started,
		Triage: &t, TriageTarget: target, Replan: &replanCompletion{TriageStarted: started},
	})
	if err != nil {
		return err
	}
	s.queue.add(o.issue.Number)
	return nil
}
