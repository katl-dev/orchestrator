package decide

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
)

// The stopping model attempt is the last grant on this issue, including the
// checker of a rejected review. A checker belongs to the review step.
func ceilingStop(o Facts, act Action) *ledger.CeilingDiagnosis {
	d := &ledger.CeilingDiagnosis{Blocked: act.Kind.String() + ": " + act.Reason, Plan: o.PlanScope()}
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

func CeilingHold(o Facts, reason string) Action {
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

func ceilingRecoveryHold(o Facts, fault *ledger.Attempt, reason string) Action {
	blocks := fmt.Sprintf("%s %s Recorded spend $%.2f, ceiling $%.2f, cap $%.2f.",
		ceilingInstalledFix(fault), reason, o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap)
	hold := escalation(ledger.CauseCeiling, reason, blocks)
	hold.Statement.Summary = "the diagnosed fault is fixed but recovery stopped"
	hold.Statement.Why = "Recovery covers one replacement of the diagnosed step. This stop is outside that allowance."
	hold.Statement.Do = "The diagnosed fault needs no further fix. Check what stopped recovery. Releasing the issue continues the work."
	return hold
}

func ceilingNeedsModel(act Action) bool {
	switch act.Kind {
	case ActPlan, ActPlanStop, ActImplement, ActFix, ActReview, ActRecheck, ActTriage, ActScout, ActArchReview, ActJudgeRisk, ActNits, ActRebase:
		return true
	}
	return false
}

func (c Cascade) ceilingAction(o Facts, act Action, limits config.Limits) Action {
	d, refused := o.Ledger.LastDiagnosis()
	scope := o.Ledger.ScopeDiagnosis()
	scopeBound := scope != nil && (scope.CeilingDiagnosis == nil || o.MatchesDiagnosisScope(*scope.CeilingDiagnosis))
	fault, grants := o.Ledger.CeilingFault()
	closure, assessment := o.PendingClosure()
	if o.Spend.Outcome != issues.AtCeiling && o.Ledger.CeilingTriage() == nil && o.Ledger.CeilingRemainder() == nil && (assessment == nil || assessment.Purpose != ledger.PurposeCeilingClosure) && fault == nil && (d == nil || d.Purpose != ledger.PurposeCeilingDiagnosis) && !scopeBound {
		return act
	}
	if o.Issue.State != "open" || o.Held() || o.PR != nil && o.PR.Merged {
		return act
	}
	// Existing closure decisions, explicit maintainer needs and a broken
	// harness have their own paths.
	if act.Kind == ActEscalate && (OwnsPath(act.Statement.Cause) || act.Statement.Cause == ledger.CauseHarness) {
		// An open blocker skips build verification, leaving both results nil.
		if act.Statement.Cause == ledger.CauseNeed && fault != nil && o.RecoveryProblem == nil && o.NeedsBuild == nil && len(o.BlockedBy) == 0 {
			st := *act.Statement
			st.Blocks += "\n\n" + ceilingInstalledFix(fault)
			act.Statement = &st
		}
		return act
	}
	if o.PR != nil && o.MergeQueue.Queued && act.Kind != ActRelease && act.Kind != ActRecordHold {
		return Action{Kind: ActWait, WaitStage: stage.Queued, Reason: fmt.Sprintf("PR #%d is in the merge queue", o.PR.Number)}
	}
	switch act.Kind {
	case ActRelease, ActRecordHold, ActNone, ActAssessEpicSplit, ActApplyRequirement:
		// Grouping a full epic finishes a recorded filing without starting a new delivery step.
		return act
	case ActOpenPR:
		if fault == nil || fault.CeilingDiagnosis.ScopeVerdict != ledger.ScopeDivide {
			return act
		}
	case ActUnblock:
		if o.Ledger.CeilingRemainder() == nil {
			return act
		}
	}
	if closure != nil {
		if assessment != nil && assessment.Outcome == issue.ClosureStands && act.Kind == ActTriage {
			return CeilingHold(o, "The closure assessment found that the issue stands. "+assessment.Detail)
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
		return CeilingHold(o, reason)
	}
	if fault != nil {
		started, finished, failed := issue.RecoveryResult(grants)
		if failed {
			return ceilingRecoveryHold(o, fault, "The replacement step failed.")
		}
		if finished {
			if act.Kind == ActTriage || act.Kind == ActPlanStop || act.Kind == ActPlan && o.FaultRole(*fault.CeilingDiagnosis) == config.RolePlanner || act.Kind == ActReview && o.Rereview {
				return ceilingRecoveryHold(o, fault, "The replacement step has already been granted.")
			}
			return act
		}
		if o.RecoveryProblem != nil {
			hold := CeilingHold(o, o.RecoveryProblem.Error())
			switch {
			case errors.Is(o.RecoveryProblem, ErrRecoveryOffDefault):
				hold.Statement.Category = ledger.CategoryInstallation
				hold.Statement.Do = "Bring the linked fix's merge commit into the default branch and wait until Kindling runs a build containing it. Then release the issue."
			case errors.Is(o.RecoveryProblem, ErrRecoveryUpdateFailed):
				hold.Statement.Category = ledger.CategoryInstallation
				hold.Statement.Do = "Correct the cause of the update error and wait until Kindling runs a build containing the linked fix, or install such a build. Then release the issue."
			case errors.Is(o.RecoveryProblem, ErrRecoveryInstallation):
				hold.Statement.Category = ledger.CategoryInstallation
				hold.Statement.Do = "Install a build with an identifiable commit containing the linked fix, then release the issue."
			}
			return hold
		}
		if len(o.BlockedBy) > 0 {
			return awaitBlockers(o)
		}
		if o.NeedsBuild != nil {
			return awaitBuild(*o.NeedsBuild)
		}
		f := fault.CeilingDiagnosis
		if f.ScopeVerdict == ledger.ScopeDivide {
			if !o.MatchesDiagnosisScope(*f) {
				return ceilingRecoveryHold(o, fault, "The reviewed head or scope changed while waiting for the fix.")
			}
			return c.restrictedScope(o, limits, f, ceilingInstalledFix(fault))
		}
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
		if act.Kind == ActWait {
			return act
		}
		if resume := c.suspendedReplacement(o); resume.Kind != ActNone && resume.Kind != act.Kind {
			return resume
		}
		role := o.FaultRole(*f)
		if recoveryRole(o, act) == role && role != "" && (!started || role == config.RoleReviewer && act.Kind == ActReview) {
			act.Recovery = true
			return act
		}
		if !started && act.Kind == ActRebase && !act.Escalated {
			return act
		}
		if moved {
			switch act.Kind {
			case ActRecheck, ActReview, ActScout, ActArchReview, ActJudgeRisk, ActNits, ActRestoreNits, ActMerge, ActQueue, ActRecordInterruption, ActAskMerge:
				return act
			}
		}
		if head != "" && (afterDeferral.ResolverGaveUp(head) || afterDeferral.FailedRebaseRepair(head) != nil) {
			reason := fmt.Sprintf("The rebase before recovery failed and needs the author. The diagnosed role was %s. Next step: %s", f.Role, act.Reason)
			return ceilingRecoveryHold(o, fault, reason)
		}
		return ceilingRecoveryHold(o, fault, "The diagnosed fault does not explain the next step: "+act.Reason)
	}
	if d == nil && o.continuesSuspended(act) {
		act.Delivery = deliveryStep(o, act)
		return act
	}
	if ceilingNeedsModel(act) && len(o.BlockedBy) > 0 {
		return awaitBlockers(o)
	}
	spentAtCeiling := d != nil && (d.Purpose == ledger.PurposeCeilingDiagnosis ||
		o.Spend.Outcome == issues.AtCeiling && d.CeilingDiagnosis != nil && d.CeilingDiagnosis.Early)
	blockedMerge := (scopeBound || spentAtCeiling) && (act.Kind == ActMerge || act.Kind == ActQueue || act.Kind == ActAskMerge)
	if !ceilingNeedsModel(act) && act.Kind != ActEscalate && !blockedMerge {
		return act
	}
	if scopeBound {
		return c.restrictedScope(o, limits, scope.CeilingDiagnosis, scope.Triage.Reason)
	}
	if d != nil {
		return CeilingHold(o, "The diagnosis allowance is spent. "+d.Detail+" "+refused)
	}
	if step := deliveryStep(o, act); step != nil && spend.DeliveryException(o.Snapshot, *step) {
		act.Delivery = step
		return act
	}
	st := CeilingHold(o, "The next step would be "+act.Reason)
	return Action{
		Kind:      ActDiagnose,
		Reason:    st.Reason,
		Statement: st.Statement,
		AtCeiling: true,
		Job:       c.Jobs.Diagnose.With(diagnose.Order{Stop: *st.Statement, Diagnosis: ceilingStop(o, act), AtCeiling: true}),
	}
}

func deliveryStep(o Facts, act Action) *issues.SpendStep {
	var member issues.SpendMember
	switch act.Kind {
	case ActPlan:
		member.Stage = issues.SpendPlanner
	case ActImplement:
		member.Stage = issues.SpendAuthor
	case ActReview:
		member = issues.SpendMember{Stage: issues.SpendReviewer, Member: o.ReviewRole()}
	case ActJudgeRisk:
		member.Stage = issues.SpendRisk
	case ActScout:
		member = spend.ScoutMember(act.ScoutTrigger)
	case ActArchReview:
		var scout time.Time
		if o.ScoutReport != nil && len(o.ScoutReport.Candidates) > 0 && o.Scout != nil {
			scout = o.Scout.Started
		}
		member = spend.ArchitectureMember(scout)
	case ActRebase:
		if act.Escalated {
			return nil
		}
		member.Stage = issues.SpendRebase
	default:
		return nil
	}
	step := spend.Delivery(o.Snapshot, member)
	if step != nil && member.Stage == issues.SpendRebase {
		// The job pins the actual base commit before replay. Here only the
		// due rebase and its source are known.
		step.BaseTarget = o.DiffBase("origin/HEAD")
	}
	return step
}

func (c Cascade) restrictedScope(o Facts, limits config.Limits, d *ledger.CeilingDiagnosis, reason string) Action {
	if d != nil && d.ScopeReason != "" {
		reason += "\n\n" + d.ScopeReason + "\n\nIndependent outcomes:"
		for _, outcome := range d.ScopeOutcomes {
			reason += "\n- " + outcome
		}
		reason += "\n\nChecked blockers: " + strings.Join(d.ScopeFindings, ", ") + "."
	}
	return c.triageStep(triage.Order{Restricted: true, AllowFiling: Triageable(o.Snapshot, limits), Reason: reason})
}

// A legacy diagnosis is relevant only when its own linked deferral still
// interrupts the work. The stop and the deferral must both be on this issue,
// and the fix is verified by observeRebuild before any replacement.
func (o Facts) LegacyCeilingFault() (*ledger.Attempt, *ledger.CeilingDiagnosis) {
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
	if d == nil || d.Role != config.RoleDiagnoser || d.Outcome != ledger.OutcomeDone {
		return nil, nil
	}
	if d.CeilingDiagnosis != nil {
		if len(d.CeilingDiagnosis.Affected) == 0 {
			return nil, nil
		}
		fault := *d.CeilingDiagnosis
		return grant, &fault
	}
	if d.Triage == nil || d.Statement == nil || strings.TrimSpace(d.Statement.Blocks) == "" || strings.TrimSpace(d.Triage.Reason) == "" {
		return nil, nil
	}
	if c := d.Statement.Cause; OwnsPath(c) || c == ledger.CauseHarness {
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
	fault := ceilingStop(stop, Action{Kind: ActEscalate, Reason: d.Statement.Blocks})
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

func recoveryRole(o Facts, act Action) string {
	switch act.Kind {
	case ActReview, ActRecheck:
		return config.RoleReviewer
	case ActPlan:
		return config.RolePlanner
	case ActImplement:
		return o.AuthorRole()
	case ActFix:
		return config.RoleFixer
	case ActScout:
		return config.RoleScout
	case ActArchReview:
		return config.RoleArchitecture
	case ActJudgeRisk:
		return config.RoleRiskJudge
	case ActRebase:
		if act.Escalated {
			return o.AuthorRole()
		}
		return config.RoleResolver
	}
	return ""
}

// A suspended ordinary step was already granted below the ceiling. Finish
// that identity before choosing the diagnosis of the next blocked step.
func (o Facts) continuesSuspended(act Action) bool {
	if o.Suspended == nil || len(o.Suspended.Attempts) == 0 {
		return false
	}
	a := o.Suspended.Attempts[0].Attempt
	if a.Purpose == ledger.PurposeCeilingDiagnosis || a.Purpose == ledger.PurposeCeilingRecovery || a.Role == config.RoleDiagnoser {
		return false
	}
	switch act.Kind {
	case ActReview:
		return o.Suspended.Kind == "review" || o.Suspended.Kind == "risky-review"
	case ActArchReview:
		return o.Suspended.Kind == "architecture"
	case ActJudgeRisk:
		return o.Suspended.Kind == "risk"
	default:
		return ceilingNeedsModel(act) && o.Suspended.Kind == act.Kind.String()
	}
}

// Finish a granted replacement on its retained head before work introduced
// by a base move. The checkpoint supplies the brief and inputs on resume.
func (c Cascade) suspendedReplacement(o Facts) Action {
	suspended := o.Suspended
	if suspended == nil || len(suspended.Attempts) == 0 ||
		suspended.Attempts[0].Attempt.Purpose != ledger.PurposeCeilingRecovery ||
		o.PR == nil || suspended.Expected != o.PR.Head.SHA {
		return Action{}
	}
	var act Action
	const reason = "continue the replacement interrupted by a build switch"
	switch suspended.Kind {
	case ActImplement.String():
		act = c.implementStep(reason, &issue.Fix{Head: o.PR.Head.SHA}, false)
	case ActFix.String():
		act = c.fixStep(reason, issue.Fix{Head: o.PR.Head.SHA})
	case ActRebase.String():
		act = c.rebaseStep(reason, true)
	default:
		return Action{}
	}
	act.Recovery = true
	return act
}

// A completion and the current part state, independent of ordinary split
// credits, admit delivery of the smaller scope.
func (c Cascade) remainderAction(o Facts, act Action, completion *ledger.Attempt, limits config.Limits) Action {
	part := o.RemainderPart
	if part.State == "open" {
		return Action{Kind: ActWait, Reason: fmt.Sprintf("waiting for ceiling split part #%d", part.Number)}
	}
	if !SplitPartDelivered(part) {
		return CeilingHold(o, fmt.Sprintf("Ceiling split part #%d is missing or did not close completed.", completion.Replan.SplitPart))
	}
	if o.Replan == nil || !o.Replan.Started.Equal(completion.Replan.TriageStarted) ||
		!issue.HoldsReplacement(o.Issue, o.Replan) {
		return CeilingHold(o, "The recorded remainder scope changed.")
	}
	if len(o.BlockedBy) > 0 {
		return awaitBlockers(o)
	}
	if o.Plan != nil && o.Plan.ExcludedOutcome != o.Replan.Triage.MovedOutcome {
		return CeilingHold(o, "The replacement plan does not exclude the moved outcome.")
	}
	switch act.Kind {
	case ActTriage, ActPlanStop, ActDiagnose, ActEscalate, ActUnblock, ActJudgeRequirement:
		reason := act.Reason
		if last := o.Ledger.Last(); last != nil && last.Outcome == ledger.OutcomeStopped && last.Need != nil {
			if stop := c.step(o, limits); stop.Statement != nil {
				reason = stop.Statement.Blocks
			}
		}
		return CeilingHold(o, "The bounded remainder delivery stopped: "+reason)
	case ActPlan:
		if o.Ledger.RemainderRuns(config.RolePlanner) >= 1 {
			return CeilingHold(o, "The remainder planner grant is spent.")
		}
	case ActImplement, ActFix, ActRebase:
		// A rebase without escalation goes to the resolver and costs no author grant.
		if (act.Kind != ActRebase || act.Escalated) && o.Ledger.RemainderRuns(config.RoleImplementer) >= 2 {
			return CeilingHold(o, "The two remainder author grants are spent.")
		}
	}
	return act
}

func spendHold(sp issue.Spend) Action {
	reason := fmt.Sprintf("recorded issue spend $%.2f has reached the $%.2f cap (fixed ceiling $%.2f)", sp.Total, sp.Cap, sp.Ceiling)
	return escalation(ledger.CauseSpend, reason, reason)
}
