package decide

import (
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func maintainerNeedStatement(n ledger.Need) ledger.Statement {
	return ledger.Statement{Summary: n.Summary, Blocks: n.What, Why: n.Why, Do: n.Do, Category: n.Category, Cause: ledger.CauseNeed}
}

func (c Cascade) requirementRoute(o Facts, limits config.Limits, stop *ledger.Attempt) Action {
	st := maintainerNeedStatement(*stop.Need)
	hold := Action{Kind: ActEscalate, Reason: st.Summary, Statement: &st}
	if !answers.LocalRequirementStop(stop) || o.Ledger.CeilingRemainder() != nil || o.Ledger.CeilingTriage() != nil ||
		o.RecoveryProblem != nil || o.NeedsBuild != nil || o.Suspended != nil || o.MergeQueue.Queued {
		return hold
	}
	role := o.AuthorRole()
	if ledger.Authored(*stop, config.RolePlanner) {
		role = config.RolePlanner
	}
	switch {
	case o.Ledger.RequirementGrantSpent():
		st.Blocks += "\n\nThe Requirement judge grant between maintainer releases is spent."
	case o.Spend.Outcome == issues.AtCeiling || o.Spend.Outcome == issues.AtCap:
		st.Blocks += fmt.Sprintf("\n\nThe Requirement judge needs spend below the issue ceiling. Recorded spend is $%.2f, ceiling $%.2f, cap $%.2f.", o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap)
	case o.Ledger.SpentAttempts(role) >= AttemptAllowance(o.Ledger, role, limits.Attempts, o.BlockedBy):
		st.Blocks += "\n\nThere is no ordinary attempt left for the interrupted job."
	default:
		return Action{Kind: ActJudgeRequirement, Reason: st.Summary, Statement: &st, Job: c.Jobs.Requirement}
	}
	return hold
}

func (c Cascade) requirementNext(o Facts, limits config.Limits, a *ledger.Attempt) (Action, bool) {
	j := a.Requirement
	switch j.Disposition {
	case "":
		return Action{Kind: ActApplyRequirement, Reason: "apply the recorded requirement judgment"}, true
	case ledger.RequirementDesign:
		return c.ordinaryTriageStep(o, limits, "The Requirement judge identified a separate design question.\n\n"+
			a.Need.What+"\n\n"+a.Need.Why), true
	case ledger.RequirementHold, ledger.RequirementRefuse:
		stop := o.Ledger.RequirementAuthor(j.Stop)
		if !ledger.RequirementStop(stop) {
			return escalation(ledger.CauseNeed, "Requirement judgment has no live author stop", j.Detail), true
		}
		st := maintainerNeedStatement(*stop.Need)
		if j.Disposition == ledger.RequirementRefuse {
			a := j.Answer
			st.Blocks += "\n\nOptions in the original stop: " + st.Do +
				"\n\nThe Requirement judge refused. " + a.Missing + "\n\n" + a.Reason + "\n\n" + a.Evidence
			st.Do = a.Steps
		} else {
			st.Blocks += "\n\n" + j.Detail
		}
		return Action{Kind: ActEscalate, Reason: st.Summary, Statement: &st}, true
	}
	return Action{}, false
}

// resumeRequirement keeps the old head out of review and merge until the
// interrupted author has delivered under the changed criterion.
func (c Cascade) resumeRequirement(o Facts, limits config.Limits) (Action, bool) {
	direction, since := o.Ledger.RequirementDirection()
	saved := o.Ledger.ReleasedRequirement()
	if direction == nil && saved == nil {
		return Action{}, false
	}
	var stop *ledger.Attempt
	reason := "resume delivery under the Requirement judge's decision"
	switch {
	case saved != nil:
		stop = saved
		reason = "revisit the saved requirement stop after release"
	case direction.Reversal != nil:
		reason = "deliver the maintainer's replacement direction"
	case direction.Requirement != nil:
		stop = o.Ledger.RequirementAuthor(direction.Requirement.Stop)
	}
	role := o.AuthorRole()
	if stop != nil && ledger.Authored(*stop, config.RolePlanner) {
		role = config.RolePlanner
	}
	// A delivery satisfies this direction across releases and deferrals.
	if saved == nil && slices.ContainsFunc(o.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.Outcome == ledger.OutcomeDone && a.Started.After(since) && ledger.Authored(a, role)
	}) {
		return Action{}, false
	}
	if len(o.BlockedBy) > 0 {
		return Action{Kind: ActWait, Reason: "blocked by " + issue.NumberList(o.BlockedBy)}, true
	}
	if role == config.RolePlanner {
		act := c.plan(o, limits)
		if act.Kind == ActPlan {
			act.Reason = reason
		}
		return act, true
	}
	if o.PR == nil {
		if act, wait := AtCap(o, limits); wait {
			return act, true
		}
		return c.withFreshAuthor(c.implement(o, limits, nil, reason), nil), true
	}
	fix := &issue.Fix{
		Head:        o.PR.Head.SHA,
		Review:      o.LatestReview,
		Asked:       o.Asked,
		Requested:   o.Requested,
		CI:          o.CIFailed,
		Interrupted: o.GroupInterrupted,
		Repair:      o.Ledger.FailedRebaseRepair(o.PR.Head.SHA),
	}
	if len(o.GroupFailed) > 0 || o.GroupOwnCause {
		fix.CI, fix.Group = o.GroupFailed, true
	}
	if fix.Review != nil && fix.Review.Verdict == ledger.OutcomeApprove {
		fix.Review = nil
	}
	return c.withFreshAuthor(c.implement(o, limits, fix, reason), fix), true
}
