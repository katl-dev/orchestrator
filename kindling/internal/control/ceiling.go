package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func ceilingDiagnoserSchema() (json.RawMessage, error) {
	// Narrow the enum before addRequiredProperty compacts the JSON.
	schema := json.RawMessage(strings.ReplaceAll(string(diagnoserSchema), `"retry", "existing"`, `"scope", "existing"`))
	extended, err := addRequiredProperty(schema, "affected_attempts", json.RawMessage(`{"type":"array","items":{"type":"string"},"description":"Exact attempt timestamps from the brief for an orchestrator fault, otherwise empty."}`))
	if err != nil {
		return nil, fmt.Errorf("ceiling diagnoser schema: %w", err)
	}
	return extended, nil
}

func ceilingDiagnosisBrief(o observed, d issue.CeilingDiagnosis) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n## Issue ceiling diagnosis\n\nThe next blocked step is %s. Recorded spend $%.2f, ceiling $%.2f, outer cap $%.2f. The stopping attempt is %s.\n", d.Blocked, o.spend.total, o.spend.ceiling, o.spend.cap, d.Stop.Format(time.RFC3339Nano))
	if !d.Crossed.IsZero() {
		fmt.Fprintf(&b, "The recorded charges first reached the ceiling at attempt %s.\n", d.Crossed.Format(time.RFC3339Nano))
	}
	b.WriteString("Use the ceiling-specific actions and affected_attempts field.\n\n## Recorded charges and attempt identities\n\n")
	if o.generation >= maxTriageGeneration {
		b.WriteString("The filing chain is exhausted. A diagnosis may not file a new fix.\n")
	}
	for _, a := range o.ledger.SinceRelease() {
		fmt.Fprintf(&b, "- %s %s %s head %s cost $%.4f: %s\n", a.Started.Format(time.RFC3339Nano), a.Role, a.Outcome, a.Head, a.Cost, issue.Neutralise(a.Detail))
	}
	return b.String()
}

func readDiagnosisResult(d *issue.CeilingDiagnosis, o observed, t issue.Triage, raw json.RawMessage) error {
	var result struct {
		Affected []time.Time `json:"affected_attempts"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if result.Affected == nil {
		return fmt.Errorf("ceiling diagnosis lacks affected_attempts")
	}
	if strings.TrimSpace(t.Reason) == "" {
		return fmt.Errorf("ceiling diagnosis lacks a cause")
	}
	switch t.Action {
	case issue.DiagnosisScope, issue.TriageMaintainer:
		if len(result.Affected) != 0 {
			return fmt.Errorf("only a fault diagnosis may cite affected attempts")
		}
	case issue.TriageExisting, issue.TriageTask, issue.TriageDesign:
		if o.generation >= maxTriageGeneration && t.Action != issue.TriageExisting {
			return fmt.Errorf("the diagnosis filing chain is exhausted")
		}
		if len(result.Affected) == 0 ||
			(t.Action != issue.TriageExisting && (!t.KindlingChange || t.Defect == defectNone || t.Defect == "")) {
			return fmt.Errorf("fault diagnosis lacks evidence of the stopping attempt or a Kindling fix")
		}
		for _, at := range result.Affected {
			if at.IsZero() || !slices.ContainsFunc(o.ledger.SinceRelease(), func(a issue.Attempt) bool {
				return a.Started.Equal(at) && a.Role != issue.RoleKindling && a.Role != config.RoleDiagnoser
			}) {
				return fmt.Errorf("fault diagnosis cites unknown attempt %s", at)
			}
		}
		// A diagnosis may explain an earlier rejected review that led to
		// subsequent futile triages. It must cite that review or its checker.
		if slices.ContainsFunc(o.rejectedAttempts(), func(a issue.Attempt) bool { return slices.ContainsFunc(result.Affected, a.Started.Equal) }) {
			d.Role = config.RoleReviewer
		} else if !slices.ContainsFunc(result.Affected, d.Stop.Equal) || d.Role == "" {
			return fmt.Errorf("fault diagnosis does not identify the interrupted step")
		}
		d.Affected = result.Affected
		d.IncludeReview(o.ledger)
		d.Cause = t.Reason
	default:
		return fmt.Errorf("invalid ceiling diagnosis action %q", t.Action)
	}
	return nil
}

// The stopping model attempt is the last grant on this issue, including the
// checker of a rejected review. A checker belongs to the review step.
func ceilingStop(o observed, act action) *issue.CeilingDiagnosis {
	d := &issue.CeilingDiagnosis{Blocked: act.kind.String() + ": " + act.reason, Plan: o.planScope()}
	if o.pr != nil {
		d.Head = o.pr.Head.SHA
	}
	var charged float64
	for _, a := range o.ledger.SinceRelease() {
		charged += a.Cost
		if charged >= o.spend.ceiling && o.spend.ceiling > 0 {
			d.Crossed = a.Started
			break
		}
	}
	for _, a := range slices.Backward(o.ledger.SinceRelease()) {
		if a.Role == issue.RoleKindling || a.Role == config.RoleDiagnoser || a.Class().OperatorStopped {
			continue
		}
		d.Stop, d.Role = a.Started, a.Role
		if issue.Reviews(a.Role) || a.Role == config.RoleChecker || a.Role == config.RoleRechecker {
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
	reason = fmt.Sprintf("Issue ceiling $%.2f reached (recorded spend $%.2f, cap $%.2f). %s", o.spend.ceiling, o.spend.total, o.spend.cap, reason)
	if a := o.ledger.CeilingTriage(); a != nil && a.Triage != nil {
		reason += fmt.Sprintf("\n\nRestricted decision: %s.", a.Triage.Action)
		if a.TriageTarget != nil && a.TriageTarget.PR != 0 {
			reason += fmt.Sprintf(" PR #%d at %s, disposition %q.", a.TriageTarget.PR, a.TriageTarget.Head, a.Triage.PRDisposition)
		}
	}
	if a := o.ledger.CeilingRemainder(); a != nil {
		reason += fmt.Sprintf("\n\nPart #%d. Remainder grants used: %d of 1 planner, %d of 2 author. One normal review cycle.", a.Replan.SplitPart,
			o.ledger.RemainderRuns(config.RolePlanner), o.ledger.RemainderRuns(config.RoleImplementer))
	}
	return escalation(issue.CauseCeiling, reason, reason)
}

func ceilingInstalledFix(fault *issue.Attempt) string {
	return fmt.Sprintf("The running build contains the diagnosed fix from %s.", issueRefs(fault.RecordedBlockers()))
}

func ceilingRecoveryHold(o observed, fault *issue.Attempt, reason string) action {
	blocks := fmt.Sprintf("%s %s Recorded spend $%.2f, ceiling $%.2f, cap $%.2f.",
		ceilingInstalledFix(fault), reason, o.spend.total, o.spend.ceiling, o.spend.cap)
	hold := escalation(issue.CauseCeiling, reason, blocks)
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
	d, refused := o.ledger.LastDiagnosis()
	fault, grants := o.ledger.CeilingFault()
	closure, assessment := o.pendingClosure()
	if o.spend.outcome != issues.AtCeiling && o.ledger.CeilingTriage() == nil && o.ledger.CeilingRemainder() == nil && (assessment == nil || assessment.Purpose != issue.PurposeCeilingClosure) && fault == nil && (d == nil || d.Purpose != issue.PurposeCeilingDiagnosis) {
		return act
	}
	if o.issue.State != "open" || o.held() || o.pr != nil && o.pr.Merged {
		return act
	}
	// Existing closure decisions, explicit maintainer needs and a broken
	// harness have their own paths.
	if act.kind == actEscalate && (ownsPath(act.statement.Cause) || act.statement.Cause == issue.CauseHarness) {
		// An open blocker skips build verification, leaving both results nil.
		if act.statement.Cause == issue.CauseNeed && fault != nil && o.recoveryProblem == nil && o.needsBuild == nil && len(o.blockedBy) == 0 {
			st := *act.statement
			st.Blocks += "\n\n" + ceilingInstalledFix(fault)
			act.statement = &st
		}
		return act
	}
	if o.pr != nil && o.mergeQueue.Queued && act.kind != actRelease && act.kind != actRecordHold {
		return action{kind: actWait, waitStage: "Queued", reason: fmt.Sprintf("PR #%d is in the merge queue", o.pr.Number)}
	}
	switch act.kind {
	case actRelease, actRecordHold, actNone, actOpenPR, actAssessEpicSplit, actApplyRequirement:
		// Grouping a full epic finishes a recorded filing without starting a new delivery step.
		return act
	case actUnblock:
		if o.ledger.CeilingRemainder() == nil {
			return act
		}
	}
	if closure != nil {
		if assessment != nil && assessment.Outcome == closureStands && act.kind == actTriage {
			return ceilingHold(o, "The closure assessment found that the issue stands. "+assessment.Detail)
		}
		return act
	}
	if remainder := o.ledger.CeilingRemainder(); remainder != nil {
		return c.remainderAction(o, act, remainder, limits)
	}
	if decision := o.ledger.CeilingTriage(); decision != nil {
		reason := "The restricted triage is spent. " + decision.Detail
		if last := o.ledger.Last(); last != nil && last.Outcome == issue.OutcomeRefused {
			reason += "\n\nKindling could not carry it out: " + last.Detail
		}
		return ceilingHold(o, reason)
	}
	if fault != nil {
		started, finished, failed := recoveryResult(grants)
		if failed {
			return ceilingRecoveryHold(o, fault, "The replacement step failed.")
		}
		if finished {
			if act.kind == actTriage || act.kind == actPlanStop || act.kind == actPlan && o.faultRole(*fault.CeilingDiagnosis) == config.RolePlanner || act.kind == actReview && o.rereview {
				return ceilingRecoveryHold(o, fault, "The replacement step has already been granted.")
			}
			return act
		}
		if o.recoveryProblem != nil {
			hold := ceilingHold(o, o.recoveryProblem.Error())
			switch {
			case errors.Is(o.recoveryProblem, errRecoveryOffDefault):
				hold.statement.Category = issue.CategoryInstallation
				hold.statement.Do = "Bring the linked fix's merge commit into the default branch and wait until Kindling runs a build containing it. Then release the issue."
			case errors.Is(o.recoveryProblem, errRecoveryUpdateFailed):
				hold.statement.Category = issue.CategoryInstallation
				hold.statement.Do = "Correct the cause of the update error and wait until Kindling runs a build containing the linked fix, or install such a build. Then release the issue."
			case errors.Is(o.recoveryProblem, errRecoveryInstallation):
				hold.statement.Category = issue.CategoryInstallation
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
		afterDeferral := issue.Ledger{Attempts: grants}
		var head string
		if o.pr != nil {
			head = o.pr.Head.SHA
		}
		headChanged := f.Head != "" && head != f.Head
		moved := false
		if headChanged && head != "" {
			// A rebase repair's start stays in the rewrite chain even when
			// only the fixer's final head was pushed. A standalone CI fixer
			// runs here only as the diagnosed replacement, whose success
			// returns above.
			undelivered := slices.ContainsFunc(grants, func(a issue.Attempt) bool {
				return a.Role == config.RoleFixer && a.Class().Is(issue.KindMechanical) && a.Rewrote() &&
					a.From == head && a.Head != head
			})
			// Recovery starts from a verified rebase of the interrupted head.
			// Its descendants can include nit edits delivered in the usual way.
			moved = !undelivered && slices.ContainsFunc(grants, func(a issue.Attempt) bool {
				return a.From == f.Head && a.Head != f.Head && !a.Nit && a.Rewrote() &&
					(a.Head == head || afterDeferral.RewriteOf(head, a.Head))
			})
		}
		if headChanged && !moved || !f.Plan.Equal(o.planScope()) {
			return ceilingRecoveryHold(o, fault, "The interrupted head or plan changed before recovery.")
		}
		if act.kind == actWait {
			return act
		}
		if resume := c.suspendedReplacement(o); resume.kind != actNone && resume.kind != act.kind {
			return resume
		}
		role := o.faultRole(*f)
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
	blockedMerge := d != nil && d.Purpose == issue.PurposeCeilingDiagnosis && (act.kind == actMerge || act.kind == actQueue || act.kind == actAskMerge)
	if !ceilingNeedsModel(act) && act.kind != actEscalate && !blockedMerge {
		return act
	}
	if scope := o.ledger.ScopeDiagnosis(); scope != nil {
		return c.triageStep(triageOrder{restricted: true, allowFiling: triageable(o, limits), reason: scope.Triage.Reason})
	}
	if d != nil {
		return ceilingHold(o, "The diagnosis allowance is spent. "+d.Detail+" "+refused)
	}
	st := ceilingHold(o, "The next step would be "+act.reason)
	return action{
		kind: actDiagnose, reason: st.reason, statement: st.statement, atCeiling: true,
		job: c.jobs.diagnose.with(diagnoseOrder{stop: *st.statement, ceiling: ceilingStop(o, act)}),
	}
}

// A legacy diagnosis is relevant only when its own linked deferral still
// interrupts the work. The stop and the deferral must both be on this issue,
// and the fix is verified by observeRebuild before any replacement.
func (o observed) legacyCeilingFault() (*issue.Attempt, *issue.CeilingDiagnosis) {
	grant := o.ledger.LastGrant()
	if grant == nil || grant.Outcome != issue.OutcomeDeferred || len(grant.RecordedBlockers()) == 0 {
		return nil, nil
	}
	history := o.ledger.SinceRelease()
	i := slices.IndexFunc(history, func(a issue.Attempt) bool { return a.Started.Equal(grant.Started) })
	if i < 2 {
		return nil, nil
	}
	before := issue.Ledger{Attempts: history[:i]}
	d := before.Last()
	if d == nil || d.Role != config.RoleDiagnoser || d.Outcome != issue.OutcomeDone ||
		d.Triage == nil || d.Statement == nil || strings.TrimSpace(d.Statement.Blocks) == "" || strings.TrimSpace(d.Triage.Reason) == "" {
		return nil, nil
	}
	if c := d.Statement.Cause; ownsPath(c) || c == issue.CauseHarness {
		return nil, nil
	}
	switch d.Triage.Action {
	case issue.TriageExisting:
		if !slices.Equal(d.Triage.ExistingBlockers(), grant.RecordedBlockers()) {
			return nil, nil
		}
	case issue.TriageTask, issue.TriageDesign:
		if !d.Triage.KindlingChange {
			return nil, nil
		}
	default:
		return nil, nil
	}
	before.Attempts = before.Attempts[:before.LastIndex()]
	stop := o
	stop.ledger = before
	fault := ceilingStop(stop, action{kind: actEscalate, reason: d.Statement.Blocks})
	if attempts := stop.rejectedAttempts(); o.rereview && len(attempts) > 0 {
		fault.Role = config.RoleReviewer
		fault.Stop = attempts[0].Started
	}
	if fault.Role == "" || fault.Stop.IsZero() {
		return nil, nil
	}
	// The deferral has to be on the head that was stopped. A failed rebase
	// repair may name its starting head, so its delivery establishes the
	// connection when faultRole maps it to the author.
	if fault.Head != "" && stop.faultRole(*fault) == fault.Role && !slices.ContainsFunc(before.SinceRelease(), func(a issue.Attempt) bool {
		return a.Started.Equal(fault.Stop) && (a.Head == fault.Head || a.From == fault.Head)
	}) {
		return nil, nil
	}
	fault.Affected = []time.Time{fault.Stop}
	fault.Cause = d.Triage.Reason
	fault.IncludeReview(before)
	return grant, fault
}

// A review includes its checker and the bounded fallback from a recheck or
// risky review that handed off without a verdict. Other steps get one grant.
func recoveryResult(grants []issue.Attempt) (started, finished, failed bool) {
	for _, a := range grants {
		if a.Purpose != issue.PurposeCeilingRecovery {
			continue
		}
		started = true
		switch a.Role {
		case config.RoleRechecker:
			// A successful carry settles the review step. A refusal
			// gets the usual full review fallback on the same head.
			finished = finished || a.Outcome == issue.OutcomeHolds
			failed = failed || a.Class().OperatorStopped
		case config.RoleChecker:
			failed = failed || a.Outcome != issue.OutcomeVerified
		default:
			switch a.Outcome {
			case issue.OutcomeLowRisk:
			case issue.OutcomeDone, issue.OutcomeApprove, issue.OutcomeChanges, issue.OutcomeDesign, issue.OutcomeStructured, issue.OutcomeRisky, issue.OutcomeOrdinary, issue.OutcomeMet:
				finished = true
			default:
				failed = true
			}
		}
	}
	return
}

func recoveryRole(o observed, act action) string {
	switch act.kind {
	case actReview, actRecheck:
		return config.RoleReviewer
	case actPlan:
		return config.RolePlanner
	case actImplement:
		return o.authorRole()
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
			return o.authorRole()
		}
		return config.RoleResolver
	}
	return ""
}

// faultRole maps a diagnosed failed rebase fixer to the author who must
// repair the delivered head. Other fixer faults retain their original role.
func (o observed) faultRole(f issue.CeilingDiagnosis) string {
	if f.Role == config.RoleFixer && !o.design() {
		if r := o.ledger.FailedRebaseRepair(f.Head); r != nil &&
			(r.Started.Equal(f.Stop) || slices.ContainsFunc(f.Affected, r.Started.Equal)) {
			return o.authorRole()
		}
	}
	return f.Role
}

func (o observed) replacesRole(role string) bool {
	fault, grants := o.ledger.CeilingFault()
	started, _, _ := recoveryResult(grants)
	return fault != nil && !started && o.faultRole(*fault.CeilingDiagnosis) == role
}

// A suspended ordinary step was already granted below the ceiling. Finish
// that identity before choosing the diagnosis of the next blocked step.
func (o observed) continuesSuspended(act action) bool {
	if o.suspended == nil || len(o.suspended.Attempts) == 0 {
		return false
	}
	a := o.suspended.Attempts[0].Attempt
	if a.Purpose == issue.PurposeCeilingDiagnosis || a.Purpose == issue.PurposeCeilingRecovery || a.Role == config.RoleDiagnoser {
		return false
	}
	switch act.kind {
	case actReview:
		return o.suspended.Kind == "review" || o.suspended.Kind == "risky-review"
	case actArchReview:
		return o.suspended.Kind == "architecture"
	case actJudgeRisk:
		return o.suspended.Kind == "risk"
	default:
		return ceilingNeedsModel(act) && o.suspended.Kind == act.kind.String()
	}
}

// Finish a granted replacement on its retained head before work introduced
// by a base move. The checkpoint supplies the brief and inputs on resume.
func (c cascade) suspendedReplacement(o observed) action {
	suspended := o.suspended
	if suspended == nil || len(suspended.Attempts) == 0 ||
		suspended.Attempts[0].Attempt.Purpose != issue.PurposeCeilingRecovery ||
		o.pr == nil || suspended.Expected != o.pr.Head.SHA {
		return action{}
	}
	var act action
	const reason = "continue the replacement interrupted by a build switch"
	switch suspended.Kind {
	case actImplement.String():
		act = c.implementStep(reason, &fixInput{head: o.pr.Head.SHA}, false)
	case actFix.String():
		act = c.fixStep(reason, fixInput{head: o.pr.Head.SHA})
	case actRebase.String():
		act = c.rebaseStep(reason, true)
	default:
		return action{}
	}
	act.recovery = true
	return act
}

// A checker and its reviewer are one rejected review of this head.
func (o observed) rejectedAttempts() []issue.Attempt {
	if o.pr == nil || o.latestReview == nil || o.latestReview.Head != o.pr.Head.SHA || o.latestReview.Verdict == issue.OutcomeApprove {
		return nil
	}
	var attempts []issue.Attempt
	for _, a := range slices.Backward(o.ledger.SinceRelease()) {
		if a.Head != o.pr.Head.SHA || !a.PlanStarted.Equal(o.planScope()) {
			continue
		}
		if a.Role == config.RoleChecker && len(attempts) == 0 {
			attempts = append(attempts, a)
		}
		if issue.Reviews(a.Role) {
			return append(attempts, a)
		}
	}
	return attempts
}

// A completion and the current part state, independent of ordinary split
// credits, admit delivery of the smaller scope.
func (c cascade) remainderAction(o observed, act action, completion *issue.Attempt, limits config.Limits) action {
	part := o.remainderPart
	if part.State == "open" {
		return action{kind: actWait, reason: fmt.Sprintf("waiting for ceiling split part #%d", part.Number)}
	}
	if !splitPartDelivered(part) {
		return ceilingHold(o, fmt.Sprintf("Ceiling split part #%d is missing or did not close completed.", completion.Replan.SplitPart))
	}
	if o.replan == nil || !o.replan.Started.Equal(completion.Replan.TriageStarted) ||
		!holdsReplacement(o.issue, o.replan) {
		return ceilingHold(o, "The recorded remainder scope changed.")
	}
	if len(o.blockedBy) > 0 {
		return awaitBlockers(o)
	}
	if o.plan != nil && o.plan.ExcludedOutcome != o.replan.Triage.MovedOutcome {
		return ceilingHold(o, "The replacement plan does not exclude the moved outcome.")
	}
	switch act.kind {
	case actTriage, actPlanStop, actDiagnose, actEscalate, actUnblock, actJudgeRequirement:
		reason := act.reason
		if last := o.ledger.Last(); last != nil && last.Outcome == issue.OutcomeStopped && last.Need != nil {
			if stop := c.step(o, limits); stop.statement != nil {
				reason = stop.statement.Blocks
			}
		}
		return ceilingHold(o, "The bounded remainder delivery stopped: "+reason)
	case actPlan:
		if o.ledger.RemainderRuns(config.RolePlanner) >= 1 {
			return ceilingHold(o, "The remainder planner grant is spent.")
		}
	case actImplement, actFix, actRebase:
		// A rebase without escalation goes to the resolver and costs no author grant.
		if (act.kind != actRebase || act.escalated) && o.ledger.RemainderRuns(config.RoleImplementer) >= 2 {
			return ceilingHold(o, "The two remainder author grants are spent.")
		}
	}
	return act
}
