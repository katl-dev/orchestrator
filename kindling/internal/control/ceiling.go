package control

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// The stopping model attempt is the last grant on this issue, including the
// checker of a rejected review. A checker belongs to the review step.
func ceilingStop(o observed, act action) *ledger.CeilingDiagnosis {
	d := &ledger.CeilingDiagnosis{Blocked: act.kind.String() + ": " + act.reason, Plan: o.PlanScope()}
	if o.PR != nil {
		d.Head = o.PR.Head.SHA
	}
	var charged float64
	for _, a := range o.Ledger.SinceRelease() {
		charged += a.Cost
		if charged >= o.Spend.Ceiling && o.Spend.Ceiling > 0 {
			d.Crossed = a.Started
			break
		}
	}
	for _, a := range slices.Backward(o.Ledger.SinceRelease()) {
		if a.Role == ledger.RoleKindling || a.Role == config.RoleDiagnoser || a.Class().OperatorStopped {
			continue
		}
		d.Stop, d.Role = a.Started, a.Role
		if ledger.Reviews(a.Role) || a.Role == config.RoleChecker || a.Role == config.RoleRechecker {
			d.Role = config.RoleReviewer
			if a.Head != d.Head {
				d.Role = ""
			}
		}
		break
	}
	return d
}

func ceilingHold(o observed, reason string) action {
	reason = fmt.Sprintf("Issue ceiling $%.2f reached (recorded spend $%.2f, cap $%.2f). %s", o.Spend.Ceiling, o.Spend.Total, o.Spend.Cap, reason)
	if a := o.Ledger.CeilingTriage(); a != nil && a.Triage != nil {
		reason += fmt.Sprintf("\n\nRestricted decision: %s.", a.Triage.Action)
		if a.TriageTarget != nil && a.TriageTarget.PR != 0 {
			reason += fmt.Sprintf(" PR #%d at %s, disposition %q.", a.TriageTarget.PR, a.TriageTarget.Head, a.Triage.PRDisposition)
		}
	}
	if a := o.Ledger.CeilingRemainder(); a != nil {
		reason += fmt.Sprintf("\n\nPart #%d. Remainder grants used: %d of 1 planner, %d of 2 author. One normal review cycle.", a.Replan.SplitPart,
			o.Ledger.RemainderRuns(config.RolePlanner), o.Ledger.RemainderRuns(config.RoleImplementer))
	}
	return escalation(ledger.CauseCeiling, reason, reason)
}

func ceilingInstalledFix(fault *ledger.Attempt) string {
	return fmt.Sprintf("The running build contains the diagnosed fix from %s.", issue.NumberList(fault.RecordedBlockers()))
}

func ceilingRecoveryHold(o observed, fault *ledger.Attempt, reason string) action {
	blocks := fmt.Sprintf("%s %s Recorded spend $%.2f, ceiling $%.2f, cap $%.2f.",
		ceilingInstalledFix(fault), reason, o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap)
	hold := escalation(ledger.CauseCeiling, reason, blocks)
	hold.statement.Summary = "the diagnosed fault is fixed but recovery stopped"
	hold.statement.Why = "Recovery covers one replacement of the diagnosed step. This stop is outside that allowance."
	hold.statement.Do = "The diagnosed fault needs no further fix. Check what stopped recovery. Releasing the issue continues the work."
	return hold
}

func ceilingNeedsModel(act action) bool {
	switch act.kind {
	case actPlan, actPlanStop, actImplement, actFix, actReview, actRecheck, actTriage, actScout, actArchReview, actJudgeRisk, actNits, actRebase:
		return true
	}
	return false
}

func (c cascade) ceilingAction(o observed, act action, limits config.Limits) action {
	d, refused := o.Ledger.LastDiagnosis()
	fault, grants := o.Ledger.CeilingFault()
	closure, assessment := o.PendingClosure()
	if o.Spend.Outcome != issues.AtCeiling && o.Ledger.CeilingTriage() == nil && o.Ledger.CeilingRemainder() == nil && (assessment == nil || assessment.Purpose != ledger.PurposeCeilingClosure) && fault == nil && (d == nil || d.Purpose != ledger.PurposeCeilingDiagnosis) {
		return act
	}
	if o.Issue.State != "open" || o.held() || o.PR != nil && o.PR.Merged {
		return act
	}
	// Existing closure decisions, explicit maintainer needs and a broken
	// harness have their own paths.
	if act.kind == actEscalate && (ownsPath(act.statement.Cause) || act.statement.Cause == ledger.CauseHarness) {
		// An open blocker skips build verification, leaving both results nil.
		if act.statement.Cause == ledger.CauseNeed && fault != nil && o.recoveryProblem == nil && o.needsBuild == nil && len(o.blockedBy) == 0 {
			st := *act.statement
			st.Blocks += "\n\n" + ceilingInstalledFix(fault)
			act.statement = &st
		}
		return act
	}
	if o.PR != nil && o.mergeQueue.Queued && act.kind != actRelease && act.kind != actRecordHold {
		return action{kind: actWait, waitStage: stage.Queued, reason: fmt.Sprintf("PR #%d is in the merge queue", o.PR.Number)}
	}
	switch act.kind {
	case actRelease, actRecordHold, actNone, actOpenPR, actAssessEpicSplit, actApplyRequirement:
		// Grouping a full epic finishes a recorded filing without starting a new delivery step.
		return act
	case actUnblock:
		if o.Ledger.CeilingRemainder() == nil {
			return act
		}
	}
	if closure != nil {
		if assessment != nil && assessment.Outcome == issue.ClosureStands && act.kind == actTriage {
			return ceilingHold(o, "The closure assessment found that the issue stands. "+assessment.Detail)
		}
		return act
	}
	if remainder := o.Ledger.CeilingRemainder(); remainder != nil {
		return c.remainderAction(o, act, remainder, limits)
	}
	if decision := o.Ledger.CeilingTriage(); decision != nil {
		reason := "The restricted triage is spent. " + decision.Detail
		if last := o.Ledger.Last(); last != nil && last.Outcome == ledger.OutcomeRefused {
			reason += "\n\nKindling could not carry it out: " + last.Detail
		}
		return ceilingHold(o, reason)
	}
	if fault != nil {
		started, finished, failed := issue.RecoveryResult(grants)
		if failed {
			return ceilingRecoveryHold(o, fault, "The replacement step failed.")
		}
		if finished {
			if act.kind == actTriage || act.kind == actPlanStop || act.kind == actPlan && o.FaultRole(*fault.CeilingDiagnosis) == config.RolePlanner || act.kind == actReview && o.Rereview {
				return ceilingRecoveryHold(o, fault, "The replacement step has already been granted.")
			}
			return act
		}
		if o.recoveryProblem != nil {
			hold := ceilingHold(o, o.recoveryProblem.Error())
			switch {
			case errors.Is(o.recoveryProblem, errRecoveryOffDefault):
				hold.statement.Category = ledger.CategoryInstallation
				hold.statement.Do = "Bring the linked fix's merge commit into the default branch and wait until Kindling runs a build containing it. Then release the issue."
			case errors.Is(o.recoveryProblem, errRecoveryUpdateFailed):
				hold.statement.Category = ledger.CategoryInstallation
				hold.statement.Do = "Correct the cause of the update error and wait until Kindling runs a build containing the linked fix, or install such a build. Then release the issue."
			case errors.Is(o.recoveryProblem, errRecoveryInstallation):
				hold.statement.Category = ledger.CategoryInstallation
				hold.statement.Do = "Install a build with an identifiable commit containing the linked fix, then release the issue."
			}
			return hold
		}
		if len(o.blockedBy) > 0 {
			return awaitBlockers(o)
		}
		if o.needsBuild != nil {
			return awaitBuild(*o.needsBuild)
		}
		f := fault.CeilingDiagnosis
		afterDeferral := ledger.Ledger{Attempts: grants}
		var head string
		if o.PR != nil {
			head = o.PR.Head.SHA
		}
		headChanged := f.Head != "" && head != f.Head
		moved := false
		if headChanged && head != "" {
			// A rebase repair's start stays in the rewrite chain even when
			// only the fixer's final head was pushed. A standalone CI fixer
			// runs here only as the diagnosed replacement, whose success
			// returns above.
			undelivered := slices.ContainsFunc(grants, func(a ledger.Attempt) bool {
				return a.Role == config.RoleFixer && a.Class().Is(ledger.KindMechanical) && a.Rewrote() &&
					a.From == head && a.Head != head
			})
			// Recovery starts from a verified rebase of the interrupted head.
			// Its descendants can include nit edits delivered in the usual way.
			moved = !undelivered && slices.ContainsFunc(grants, func(a ledger.Attempt) bool {
				return a.From == f.Head && a.Head != f.Head && !a.Nit && a.Rewrote() &&
					(a.Head == head || afterDeferral.RewriteOf(head, a.Head))
			})
		}
		if headChanged && !moved || !f.Plan.Equal(o.PlanScope()) {
			return ceilingRecoveryHold(o, fault, "The interrupted head or plan changed before recovery.")
		}
		if act.kind == actWait {
			return act
		}
		if resume := c.suspendedReplacement(o); resume.kind != actNone && resume.kind != act.kind {
			return resume
		}
		role := o.FaultRole(*f)
		if recoveryRole(o, act) == role && role != "" && (!started || role == config.RoleReviewer && act.kind == actReview) {
			act.recovery = true
			return act
		}
		if !started && act.kind == actRebase && !act.escalated {
			return act
		}
		if moved {
			switch act.kind {
			case actRecheck, actReview, actScout, actArchReview, actJudgeRisk, actNits, actRestoreNits, actMerge, actQueue, actRecordInterruption, actAskMerge:
				return act
			}
		}
		if head != "" && (afterDeferral.ResolverGaveUp(head) || afterDeferral.FailedRebaseRepair(head) != nil) {
			reason := fmt.Sprintf("The rebase before recovery failed and needs the author. The diagnosed role was %s. Next step: %s", f.Role, act.reason)
			return ceilingRecoveryHold(o, fault, reason)
		}
		return ceilingRecoveryHold(o, fault, "The diagnosed fault does not explain the next step: "+act.reason)
	}
	if d == nil && o.continuesSuspended(act) {
		return act
	}
	if ceilingNeedsModel(act) && len(o.blockedBy) > 0 {
		return awaitBlockers(o)
	}
	blockedMerge := d != nil && d.Purpose == ledger.PurposeCeilingDiagnosis && (act.kind == actMerge || act.kind == actQueue || act.kind == actAskMerge)
	if !ceilingNeedsModel(act) && act.kind != actEscalate && !blockedMerge {
		return act
	}
	if scope := o.Ledger.ScopeDiagnosis(); scope != nil {
		return c.triageStep(triage.Order{Restricted: true, AllowFiling: triageable(o.Snapshot, limits), Reason: scope.Triage.Reason})
	}
	if d != nil {
		return ceilingHold(o, "The diagnosis allowance is spent. "+d.Detail+" "+refused)
	}
	st := ceilingHold(o, "The next step would be "+act.reason)
	return action{
		kind: actDiagnose, reason: st.reason, statement: st.statement, atCeiling: true,
		job: c.jobs.diagnose.With(diagnose.Order{Stop: *st.statement, Ceiling: ceilingStop(o, act)}),
	}
}

// A legacy diagnosis is relevant only when its own linked deferral still
// interrupts the work. The stop and the deferral must both be on this issue,
// and the fix is verified by observeRebuild before any replacement.
func (o observed) legacyCeilingFault() (*ledger.Attempt, *ledger.CeilingDiagnosis) {
	grant := o.Ledger.LastGrant()
	if grant == nil || grant.Outcome != ledger.OutcomeDeferred || len(grant.RecordedBlockers()) == 0 {
		return nil, nil
	}
	history := o.Ledger.SinceRelease()
	i := slices.IndexFunc(history, func(a ledger.Attempt) bool { return a.Started.Equal(grant.Started) })
	if i < 2 {
		return nil, nil
	}
	before := ledger.Ledger{Attempts: history[:i]}
	d := before.Last()
	if d == nil || d.Role != config.RoleDiagnoser || d.Outcome != ledger.OutcomeDone ||
		d.Triage == nil || d.Statement == nil || strings.TrimSpace(d.Statement.Blocks) == "" || strings.TrimSpace(d.Triage.Reason) == "" {
		return nil, nil
	}
	if c := d.Statement.Cause; ownsPath(c) || c == ledger.CauseHarness {
		return nil, nil
	}
	switch d.Triage.Action {
	case ledger.TriageExisting:
		if !slices.Equal(d.Triage.ExistingBlockers(), grant.RecordedBlockers()) {
			return nil, nil
		}
	case ledger.TriageTask, ledger.TriageDesign:
		if !d.Triage.KindlingChange {
			return nil, nil
		}
	default:
		return nil, nil
	}
	before.Attempts = before.Attempts[:before.LastIndex()]
	stop := o
	stop.Ledger = before
	fault := ceilingStop(stop, action{kind: actEscalate, reason: d.Statement.Blocks})
	if attempts := stop.RejectedAttempts(); o.Rereview && len(attempts) > 0 {
		fault.Role = config.RoleReviewer
		fault.Stop = attempts[0].Started
	}
	if fault.Role == "" || fault.Stop.IsZero() {
		return nil, nil
	}
	// The deferral has to be on the head that was stopped. A failed rebase
	// repair may name its starting head, so its delivery establishes the
	// connection when FaultRole maps it to the author.
	if fault.Head != "" && stop.FaultRole(*fault) == fault.Role && !slices.ContainsFunc(before.SinceRelease(), func(a ledger.Attempt) bool {
		return a.Started.Equal(fault.Stop) && (a.Head == fault.Head || a.From == fault.Head)
	}) {
		return nil, nil
	}
	fault.Affected = []time.Time{fault.Stop}
	fault.Cause = d.Triage.Reason
	fault.IncludeReview(before)
	return grant, fault
}

func recoveryRole(o observed, act action) string {
	switch act.kind {
	case actReview, actRecheck:
		return config.RoleReviewer
	case actPlan:
		return config.RolePlanner
	case actImplement:
		return o.AuthorRole()
	case actFix:
		return config.RoleFixer
	case actScout:
		return config.RoleScout
	case actArchReview:
		return config.RoleArchitecture
	case actJudgeRisk:
		return config.RoleRiskJudge
	case actRebase:
		if act.escalated {
			return o.AuthorRole()
		}
		return config.RoleResolver
	}
	return ""
}

// A suspended ordinary step was already granted below the ceiling. Finish
// that identity before choosing the diagnosis of the next blocked step.
func (o observed) continuesSuspended(act action) bool {
	if o.Suspended == nil || len(o.Suspended.Attempts) == 0 {
		return false
	}
	a := o.Suspended.Attempts[0].Attempt
	if a.Purpose == ledger.PurposeCeilingDiagnosis || a.Purpose == ledger.PurposeCeilingRecovery || a.Role == config.RoleDiagnoser {
		return false
	}
	switch act.kind {
	case actReview:
		return o.Suspended.Kind == "review" || o.Suspended.Kind == "risky-review"
	case actArchReview:
		return o.Suspended.Kind == "architecture"
	case actJudgeRisk:
		return o.Suspended.Kind == "risk"
	default:
		return ceilingNeedsModel(act) && o.Suspended.Kind == act.kind.String()
	}
}

// Finish a granted replacement on its retained head before work introduced
// by a base move. The checkpoint supplies the brief and inputs on resume.
func (c cascade) suspendedReplacement(o observed) action {
	suspended := o.Suspended
	if suspended == nil || len(suspended.Attempts) == 0 ||
		suspended.Attempts[0].Attempt.Purpose != ledger.PurposeCeilingRecovery ||
		o.PR == nil || suspended.Expected != o.PR.Head.SHA {
		return action{}
	}
	var act action
	const reason = "continue the replacement interrupted by a build switch"
	switch suspended.Kind {
	case actImplement.String():
		act = c.implementStep(reason, &issue.Fix{Head: o.PR.Head.SHA}, false)
	case actFix.String():
		act = c.fixStep(reason, issue.Fix{Head: o.PR.Head.SHA})
	case actRebase.String():
		act = c.rebaseStep(reason, true)
	default:
		return action{}
	}
	act.recovery = true
	return act
}

// A completion and the current part state, independent of ordinary split
// credits, admit delivery of the smaller scope.
func (c cascade) remainderAction(o observed, act action, completion *ledger.Attempt, limits config.Limits) action {
	part := o.remainderPart
	if part.State == "open" {
		return action{kind: actWait, reason: fmt.Sprintf("waiting for ceiling split part #%d", part.Number)}
	}
	if !splitPartDelivered(part) {
		return ceilingHold(o, fmt.Sprintf("Ceiling split part #%d is missing or did not close completed.", completion.Replan.SplitPart))
	}
	if o.Replan == nil || !o.Replan.Started.Equal(completion.Replan.TriageStarted) ||
		!issue.HoldsReplacement(o.Issue, o.Replan) {
		return ceilingHold(o, "The recorded remainder scope changed.")
	}
	if len(o.blockedBy) > 0 {
		return awaitBlockers(o)
	}
	if o.Plan != nil && o.Plan.ExcludedOutcome != o.Replan.Triage.MovedOutcome {
		return ceilingHold(o, "The replacement plan does not exclude the moved outcome.")
	}
	switch act.kind {
	case actTriage, actPlanStop, actDiagnose, actEscalate, actUnblock, actJudgeRequirement:
		reason := act.reason
		if last := o.Ledger.Last(); last != nil && last.Outcome == ledger.OutcomeStopped && last.Need != nil {
			if stop := c.step(o, limits); stop.statement != nil {
				reason = stop.statement.Blocks
			}
		}
		return ceilingHold(o, "The bounded remainder delivery stopped: "+reason)
	case actPlan:
		if o.Ledger.RemainderRuns(config.RolePlanner) >= 1 {
			return ceilingHold(o, "The remainder planner grant is spent.")
		}
	case actImplement, actFix, actRebase:
		// A rebase without escalation goes to the resolver and costs no author grant.
		if (act.kind != actRebase || act.escalated) && o.Ledger.RemainderRuns(config.RoleImplementer) >= 2 {
			return ceilingHold(o, "The two remainder author grants are spent.")
		}
	}
	return act
}

func spendHold(sp issue.Spend) action {
	reason := fmt.Sprintf("recorded issue spend $%.2f has reached the $%.2f cap (fixed ceiling $%.2f)", sp.Total, sp.Cap, sp.Ceiling)
	return escalation(ledger.CauseSpend, reason, reason)
}
