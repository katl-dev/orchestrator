package decide

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

const maxPushFailures = 2

type ActionKind int

const (
	ActNone               ActionKind = iota // finished: nothing more to do
	ActWait                                 // waiting on CI or the maintainer; resync looks again
	ActAskMerge                             // ask the maintainer for an approving review
	ActRecordHold                           // the issue is labelled kindling/action-needed: record the hold
	ActEscalate                             // make the issue action needed
	ActRelease                              // the maintainer removed kindling/action-needed: record the release
	ActImplement                            // run the implementer, fresh or to fix the PR head
	ActOpenPR                               // open or recover the PR for a checked delivery
	ActReview                               // run the reviewer on the PR head
	ActRebase                               // the PR conflicts with or is behind its base: rebase it, resolving conflicts if needed
	ActMerge                                // approved, green and up to date: merge it
	ActQueue                                // approved, green and not conflicting: add it to the merge queue
	ActRecordInterruption                   // record a merge-group interruption and its cause
	ActPlan                                 // run the planner before the first implementer attempt
	ActNits                                 // settle the approving review's cosmetic edits
	ActRestoreNits                          // restore the approved head when required CI fails on its nit edits
	ActRecheck                              // judge whether the review of a mechanically rebased head still holds
	ActTriage                               // run the triager on a stop it may decide
	ActUnblock                              // apply an unblock decision or link a named prerequisite
	ActFix                                  // run the fixer on a design PR head whose CI failed
	ActCloseParent                          // every sub-issue is done: close the parent
	ActAssessClosure
	ActAssessEpicSplit
	ActApplyClosure
	ActFileDrafts // the pull request merged: file its drafts, then close the issue
	ActCloseMet   // the default branch already meets the issue's Done-when
	ActGroom
	ActScout
	ActArchReview
	ActDiagnose  // find the cause of a stop before it becomes action needed
	ActPlanStop  // an unplanned issue did not converge: record its one plan before triage
	ActJudgeRisk // decide which reviewer the PR head needs
	ActJudgeRequirement
	ActApplyRequirement
	ActCount
)

func (k ActionKind) String() string {
	return [ActCount]string{
		ActNone:             "none",
		ActWait:             status.ActionWait,
		ActAskMerge:         "ask-merge",
		ActRecordHold:       "record-hold",
		ActEscalate:         "escalate",
		ActRelease:          "release",
		ActImplement:        issue.JobImplement,
		ActOpenPR:           "open-pr",
		ActReview:           "review",
		ActRebase:           issue.JobRebase,
		ActMerge:            "merge",
		ActQueue:            "queue",
		ActPlan:             "plan",
		ActNits:             "nits",
		ActRestoreNits:      "restore-nits",
		ActRecheck:          "recheck",
		ActTriage:           "triage",
		ActUnblock:          "unblock",
		ActFix:              "fix",
		ActCloseParent:      "close-parent",
		ActAssessClosure:    "assess-closure",
		ActAssessEpicSplit:  "assess-epic-split",
		ActApplyClosure:     "apply-closure",
		ActFileDrafts:       "file-drafts",
		ActCloseMet:         "close-met",
		ActGroom:            "groom",
		ActScout:            "scout",
		ActArchReview:       "arch-review",
		ActDiagnose:         "diagnose",
		ActJudgeRequirement: "judge-requirement",
		ActApplyRequirement: "apply-requirement",
		ActPlanStop:         "plan-stop",
		ActJudgeRisk:        "judge-risk",

		ActRecordInterruption: "record-interruption",
	}[k]
}

// WaitCause names a wait on shared capacity, which the loop records so that
// freeing capacity requeues the issue.
type WaitCause int

const (
	WaitOther        WaitCause = iota
	WaitOpenPRs                // limits.open_prs
	WaitPlannedAhead           // limits.planned_ahead
)

type Action struct {
	Kind           ActionKind
	Cause          WaitCause // why an actWait waits
	WaitStage      string
	Reason         string
	WaitOnBlockers bool
	Job            jobs.Job // set for a step that a model job does
	Free           bool     // the job is admitted without a slot
	Repairs        Repair   // what an implement step answers
	InitialPlan    bool     // ActPlan begins planning an implementer issue
	// Escalated is set on actRebase when the resolver could not resolve the
	// head's conflict, so the implementer does, as one of its attempts.
	Escalated bool
	// The grant the step runs under, where the spend ceiling made it.
	Restricted   bool
	Recovery     bool
	AtCeiling    bool
	Delivery     *issues.SpendStep
	ScoutTrigger string
	ReviewStop   bool              // the step answers a checked rejection
	Statement    *ledger.Statement // actEscalate: what to tell the maintainer
}

func (o Facts) UnfinishedFiling() bool {
	return o.ReplacementPending || o.Issue.State == "closed" && o.PR != nil && o.PR.Merged && !o.Spike() && !o.ClosingRecorded
}

// ReasonActionNeeded is the status of a held issue, which waits on the
// maintainer although kindling does nothing with it.
const ReasonActionNeeded = "action needed: remove the " + issue.LabelActionNeeded + " label to continue"

func (o Facts) PrerequisiteToLink(limits config.Limits) *ledger.Attempt {
	last := o.Ledger.Last()
	if last == nil {
		return nil
	}
	stop := last
	if last.Outcome == ledger.OutcomeReleased {
		if !slices.ContainsFunc(o.NamedOpen, func(n int) bool { return !slices.Contains(o.BlockedBy, n) }) {
			return nil
		}
		stop = o.ReleasedPrerequisite()
	}
	if !stop.PrerequisiteStop() || len(stop.Need.NamedIssues(o.Issue.Number)) == 0 {
		return nil
	}
	if ledger.MechanicalRole(stop.Role) && o.Ledger.LinkedStops(stop.Role) >= limits.Attempts {
		return nil
	}
	return stop
}

// Held reports whether a label holds the issue. A covered pull request can
// keep a hold in force after it closes.
func (o Facts) Held() bool { return o.RecordedPRHeld || issue.Held(o.Issue, o.PR) }

// OpenPRHeld reports whether the open pull request itself carries the label.
func (o Facts) OpenPRHeld() bool { return issue.Held(github.Issue{}, o.PR) }

// NeedsHoldPR reports whether the labelled open PR needs to join the recorded hold.
func (o Facts) NeedsHoldPR() bool {
	return o.Ledger.Escalated() && o.OpenPRHeld() && issues.ShouldCoverHoldPR(o.Ledger.Last().CoveredHoldPRs(), o.PR.Number)
}

func escalation(cause, reason string, facts ...string) Action {
	st := FixedStatement(cause, facts...)
	return Action{Kind: ActEscalate, Reason: reason, Statement: &st}
}

// WaitsOnBlockers reports whether derive holds o's issue on its open blockers. LaneEntry
// uses it too, so a pull request that derive holds is never ahead of another in the lane.
func (o Facts) WaitsOnBlockers() bool {
	if o.Ledger.CeilingRemainder() != nil && (o.RemainderPart.State == "open" || len(o.BlockedBy) > 0) {
		return true
	}
	grant := o.Ledger.LastGrant()
	return grant != nil && (grant.Outcome == ledger.OutcomeDeferred || grant.Outcome == ledger.OutcomeLinked) && len(o.BlockedBy) > 0
}

// MergeReady is deliberately independent of the movement preference. In
// particular the rebase lane's broader eligibility does not imply readiness.
func MergeReady(act Action) bool {
	return act.Kind == ActMerge || act.Kind == ActQueue
}

// Derive decides the next step for an issue from the observation. It is the
// only place kindling's phases are defined, and it reads no state of its own,
// so a restart or a repeated reconcile reaches the same decision.
func (c Cascade) Derive(o Facts) Action {
	limits := c.Rules.Limits
	return c.gate(o, c.spendGated(o, limits))
}

// gate holds back a step that no configured role can take, and any work on a
// blocked design or spike.
func (c Cascade) gate(o Facts, act Action) Action {
	if act.Kind == ActJudgeRequirement && c.Rules.NoRequirementJudge {
		act.Kind, act.Job = ActEscalate, nil
		act.Statement.Blocks += "\n\nNo Requirement judge profile is available."
	}
	if act.Kind == ActDiagnose && c.Rules.NoDiagnoser {
		act.Kind, act.Job = ActEscalate, nil
		act.Statement.Blocks += "\n\nThe diagnoser is disabled."
	}
	if (o.Design() || o.Spike()) && len(o.BlockedBy) > 0 {
		switch act.Kind {
		case ActImplement, ActFix, ActRebase, ActTriage, ActPlan, ActReview, ActRecheck, ActJudgeRisk, ActNits:
			return awaitBlockers(o)
		}
	}
	return act
}

// spendGated is the next step within the issue's spend limits.
func (c Cascade) spendGated(o Facts, limits config.Limits) Action {
	act := c.deriveNext(o, limits)
	if o.Spend.Outcome == issues.AtCap {
		switch act.Kind {
		case ActNone, ActRecordHold, ActRelease, ActOpenPR, ActUnblock, ActApplyClosure, ActApplyRequirement:
			// Respect existing holds and finish delivery and recorded unblock
			// decisions before raising a spend hold.
		case ActEscalate:
			if last := o.DeliveryLedger().Last(); act.Statement.Category == ledger.CategoryRequirement ||
				act.Statement.Cause == ledger.CauseNeed && last != nil && last.Role == config.RoleDiagnoser &&
					last.CeilingDiagnosis != nil && last.CeilingDiagnosis.Scope != nil {
				return act
			}
			return spendHold(o.Spend)
		default:
			return spendHold(o.Spend)
		}
	}
	act = c.ceilingAction(o, act, limits)
	if o.EarlyScope != nil && act.ReviewStop && !c.Rules.NoDiagnoser {
		d := ceilingStop(o, act)
		d.Early, d.Scope = true, o.EarlyScope
		st := FixedStatement(ledger.CauseBudget, act.Reason)
		return Action{
			Kind:      ActDiagnose,
			Reason:    "assess the reviewed delivery before " + act.Reason,
			Statement: &st,
			Job:       c.Jobs.Diagnose.With(diagnose.Order{Stop: st, Diagnosis: d}),
		}
	}
	if o.Spend.Outcome == issues.BelowLimits && act.Delivery == nil && !act.Recovery &&
		!act.Restricted && o.Ledger.CeilingRemainder() == nil {
		if step := deliveryStep(o, act); step != nil && spend.DeliveryException(o.Snapshot, *step) {
			act.Delivery = step
		}
	}
	return act
}

func (c Cascade) deriveNext(o Facts, limits config.Limits) Action {
	o.Ledger = o.DeliveryLedger()
	closure, assessment := o.PendingClosure()
	switch {
	case o.Issue.State != "open" && (issue.IsEpic(o.Issue) || !o.UnfinishedFiling()):
		return Action{Kind: ActNone, Reason: "issue closed"}
	// While any hold label is set, kindling only completes the hold record.
	case o.Held() && (!o.Ledger.Escalated() || o.NeedsHoldPR()):
		return Action{Kind: ActRecordHold, Reason: "labelled " + issue.LabelActionNeeded}
	case o.Held():
		return Action{Kind: ActNone, Reason: ReasonActionNeeded}
	case o.Ledger.Escalated():
		return Action{Kind: ActRelease, Reason: issue.LabelActionNeeded + " removed"}
	case o.PR != nil && o.PR.Merged && o.filingRefused():
		return Action{Kind: ActNone, Reason: "filing refused after release: " + o.Ledger.Last().Detail}
	case o.closureRefused():
		return Action{Kind: ActNone, Reason: "epic split filing refused after release: " + o.Ledger.Last().Detail}
	case o.EpicSplit != nil && o.EpicSplit.Groups == nil && o.EpicSplit.Failure == "":
		return Action{Kind: ActAssessEpicSplit, Reason: "group a full epic", Job: c.Jobs.Grouping}
	case o.ReplacementPending:
		return Action{Kind: ActNone, Reason: "waiting for the recorded replacement filing"}
	// A parent is never worked, whatever its labels: its sub-issues are the work.
	// An issue that is not an epic is worked whether or not it has sub-issues.
	case issue.IsParent(o.Issue):
		return Parent(o)
	case issue.IsEpic(o.Issue):
		return Action{Kind: ActNone, Reason: "an epic with no sub-issues is never worked"}
	case o.UnfinishedFiling():
		return fileStep(o)
	case o.PR != nil && o.PR.Merged && (o.Ledger.CeilingTriage() != nil || o.Ledger.PendingCeilingSplit() != nil ||
		closure != nil && (o.Spend.Outcome == issues.AtCeiling || assessment != nil && assessment.Purpose == ledger.PurposeCeilingClosure)):
		if o.Spike() {
			return grooming(o)
		}
		return fileStep(o)
	case o.Ledger.PendingCeilingSplit() != nil:
		return Action{Kind: ActUnblock, Reason: "apply the recorded ceiling split"}
	case o.Ledger.Diagnosed():
		return diagnosed(o)
	case closure != nil && assessment == nil:
		if hold, held := failedRunsHold(o.Ledger); held {
			return hold
		}
		return Action{Kind: ActAssessClosure, Reason: closure.Triage.Reason, Job: c.Jobs.Closure}
	case assessment != nil && assessment.Outcome == issue.ClosureStands:
		reason := closure.TriageTarget.Stop + "\n\nThe designer found that the issue still stands. " + assessment.Detail
		return c.triageStep(triage.Order{Reason: reason, FollowClosure: true, Final: !Triageable(o.Snapshot, limits)})
	case assessment != nil:
		return Action{Kind: ActApplyClosure, Reason: assessment.Detail}
	// A merged pull request's issue waits only on a blocker its diagnosis linked.
	case o.PR != nil && o.PR.Merged && len(o.BlockedBy) > 0:
		return awaitBlockers(o)
	case o.PR != nil && o.PR.Merged && o.NeedsBuild != nil:
		return awaitBuild(*o.NeedsBuild)
	// A merged pull request is filed after the holds, so a hold on it is recorded and
	// respected like any other.
	case o.PR != nil && o.PR.Merged:
		if o.Spike() {
			return grooming(o)
		}
		return fileStep(o)

	}

	last := o.Ledger.Last()
	if last != nil && last.Role == config.RoleRequirementJudge && last.Requirement != nil {
		if act, pending := c.requirementNext(o, limits, last); pending {
			return act
		}
	}
	switch {
	case last != nil && last.Outcome == ledger.OutcomeRefused:
		// An assessment belongs to the decision it assesses.
		earlier := ledger.Ledger{Attempts: o.Ledger.Attempts[:o.Ledger.LastIndex()]}
		for a := earlier.Last(); a != nil && !a.ClosureFor.IsZero(); a = earlier.Last() {
			earlier.Attempts = earlier.Attempts[:earlier.LastIndex()]
		}
		prior := earlier.Last()
		released := o.ReleasedPrerequisite()
		if prior != nil && (ledger.MechanicalRole(prior.Role) || prior.Outcome == ledger.OutcomeReleased &&
			(o.Generation >= MaxTriageGeneration || released != nil && ledger.MechanicalRole(released.Role))) {
			// Resume the ordinary mechanical fallback, or continue after a
			// release where final triage would hand the issue straight back.
			o.NamedOpen = nil
			break
		}
		failure := "Kindling could not link the named issues"
		if prior != nil && prior.Triage != nil {
			failure = "Kindling could not carry out the previous decision (" + prior.Triage.Action + ")"
		}
		detail := failure + ": " + last.Detail
		if prior != nil && prior.Role == config.RoleTriager && prior.Final {
			return c.finalTriageEscalation(o, limits, prior, detail)
		}
		reason := c.stopReason(o, limits) + "\n\n" + detail
		return c.ordinaryTriageStep(o, limits, reason)
	case last != nil && last.Role == config.RoleTriager:
		return c.triaged(o, limits)
	case o.WaitsOnBlockers():
		return awaitBlockers(o)
	case o.PrerequisiteToLink(limits) != nil:
		return Action{Kind: ActUnblock, Reason: "link named prerequisites"}
	case o.NeedsBuild != nil:
		return awaitBuild(*o.NeedsBuild)
	}
	act := c.step(o, limits)
	merging := MergeReady(act)
	switch {
	// A broken harness would stop the triager too, and triage cannot change
	// how kindling validates a result or GitHub's push refusal. A maintainer
	// need already names the action.
	case act.Kind == ActEscalate && act.Statement.Cause != ledger.CauseHarness && act.Statement.Cause != ledger.CauseRefused &&
		act.Statement.Cause != ledger.CauseDelivery && act.Statement.Cause != ledger.CauseNeed && act.Statement.Cause != ledger.CauseDesignReview:
		next := c.ordinaryTriageStep(o, limits, act.Reason)
		next.ReviewStop = act.ReviewStop
		return next
	case merging && len(o.Own) > 0 && o.MaintainerApproved:
		// A trusted login approved this change: merge it as any other.
		return act
	case merging && len(o.Own) > 0 && o.Ready:
		return Action{Kind: ActWait, WaitStage: stage.NeedsApproval, Reason: fmt.Sprintf("PR #%d changes kindling; waiting for the maintainer's approving review", o.PR.Number)}
	case merging && len(o.Own) > 0:
		return Action{Kind: ActAskMerge, Reason: fmt.Sprintf("PR #%d is ready and changes kindling", o.PR.Number)}
	}
	return act
}

func (o Facts) filingRefused() bool {
	last := o.Ledger.Last()
	return last != nil && last.Outcome == ledger.OutcomeFilingRefused && last.Head == o.PR.Head.SHA
}

// Only applying a closure records a filing refusal with no head. It is terminal
// until the maintainer's hold and release append later ledger entries.
func (o Facts) closureRefused() bool {
	last := o.Ledger.Last()
	return last != nil && last.Outcome == ledger.OutcomeFilingRefused && last.Head == ""
}

// awaitBuild waits instead of raising Action needed, whose label only the
// maintainer can remove: a build that contains the commit ends the wait.
func awaitBuild(need RebuildNeed) Action {
	return Action{
		Kind:      ActWait,
		WaitStage: stage.WaitingForBuild,
		Reason: fmt.Sprintf("waiting for a kindling build that contains %s, which merged blocker #%d; this build is %s",
			issue.ShortSHA(need.Merged), need.Blocker, issue.ShortSHA(need.Built)),
	}
}

func awaitBlockers(o Facts) Action {
	return Action{Kind: ActWait, WaitOnBlockers: true, Reason: "blocked by " + issue.NumberList(o.BlockedBy)}
}

// fileStep decides an issue whose pull request merged: its drafts are filed and
// the issue closed. A design whose draft record is missing is the
// exception, because closing would drop the work silently.
func fileStep(o Facts) Action {
	if o.Design() && o.Drafts == nil {
		reason := fmt.Sprintf("design PR #%d merged, but the drafts of the designer attempt that wrote it are missing from the store", o.PR.Number)
		return escalation(ledger.CauseDrafts, reason, reason)
	}
	return Action{Kind: ActFileDrafts, Reason: fmt.Sprintf("PR #%d merged: filing %d drafts", o.PR.Number, len(o.MergedDrafts()))}
}

// Parent decides only from complete, nonempty direct membership.
func Parent(o Facts) Action {
	if o.PendingMembership {
		return Action{Kind: ActWait, Reason: "parent: waiting for filing to finish"}
	}
	if len(o.SubIssues) == 0 || len(o.SubIssues) != o.Issue.SubIssues.Total {
		return Action{Kind: ActWait, Reason: "parent: incomplete sub-issue list"}
	}
	closed := 0
	seen := map[int64]bool{}
	for _, sub := range o.SubIssues {
		if sub.Number == 0 || sub.ID == 0 || seen[sub.ID] {
			return Action{Kind: ActWait, Reason: "parent: incomplete sub-issue list"}
		}
		seen[sub.ID] = true
		if sub.State == "closed" {
			closed++
		}
	}
	if closed != len(o.SubIssues) {
		return Action{Kind: ActWait, Reason: fmt.Sprintf("parent: %d of %d sub-issues closed", closed, len(o.SubIssues))}
	}
	return Action{Kind: ActCloseParent, Reason: fmt.Sprintf("parent: all %d sub-issues closed", closed)}
}

// MaxTriageGeneration bounds chains of issues that triage files for one
// another: an issue that many triage filings from its root gets only a final
// triage. Triage may thus split an issue and split a prerequisite it filed,
// but not the prerequisite's own prerequisites.
const MaxTriageGeneration = issues.MaxFilingGeneration

const maxSplitCredits = 4

// maxFinalLinks bounds final existing decisions between releases.
const maxFinalLinks = issues.MaxFinalLinks

// Triageable reports whether ordinary triage is available: the issue
// is within the generation bound and has triage allowance left.
func Triageable(o issue.Snapshot, limits config.Limits) bool {
	return o.Ledger.CeilingTriage() == nil && o.Ledger.CeilingRemainder() == nil &&
		o.Generation < MaxTriageGeneration && o.Ledger.Triages()-min(o.LandedSplits, maxSplitCredits) < limits.Triages
}

// triaged follows the triager's latest attempt: its decision is carried out,
// and a decision for the maintainer, or no decision, is handed over.
func (c Cascade) triaged(o Facts, limits config.Limits) Action {
	last := o.Ledger.Last()
	if ledger.HarnessFailure(last.Outcome) && ordinaryTriage(*last) {
		if hold, held := failedRunsHold(o.Ledger); held {
			return hold
		}
		// The triage is still owed for the reason it was before the failed run.
		i := len(o.Ledger.Attempts)
		for i > 0 && (ordinaryTriage(o.Ledger.Attempts[i-1]) && ledger.HarnessFailure(o.Ledger.Attempts[i-1].Outcome) ||
			o.Ledger.Attempts[i-1].Class().OperatorStopped) {
			i--
		}
		o.Ledger.Attempts = o.Ledger.Attempts[:i]
		return c.deriveNext(o, limits)
	}
	if last.Outcome != ledger.OutcomeDone || last.Triage == nil {
		reason := "triage did not finish: " + last.Detail
		if last.Purpose == ledger.PurposeCeilingTriage {
			return CeilingHold(o, reason)
		}
		if last.Final {
			return c.finalTriageEscalation(o, limits, last, "The final triage did not finish: "+last.Detail)
		}
		return escalation(ledger.CauseTriage, reason, c.stopReason(o, limits)+"\n\nTriage did not finish: "+last.Detail)
	}
	t := last.Triage
	if t.Action == ledger.TriageMaintainer {
		if last.Purpose == ledger.PurposeCeilingTriage {
			act := CeilingHold(o, t.Reason)
			st := maintainerStatement(*act.Statement, t)
			act.Statement = &st
			return act
		}
		st := maintainerStatement(FixedStatement(ledger.CauseTriage, t.Reason), t)
		if strings.TrimSpace(t.Reason) == "" {
			st.Blocks = c.stopReason(o, limits)
		}
		return Action{Kind: ActEscalate, Reason: "triaged: " + st.Blocks, Statement: &st}
	}
	if last.Final && t.Action != ledger.TriageExisting {
		return c.finalTriageEscalation(o, limits, last, fmt.Sprintf("The final triage returned %s, which only the maintainer may follow: %s", t.Action, t.Reason))
	}
	if last.Final && o.Ledger.FinalLinks() > maxFinalLinks {
		return c.finalTriageEscalation(o, limits, last, fmt.Sprintf("The final triage returned %s after %d final links: %s", t.Action, maxFinalLinks, t.Reason))
	}
	return Action{Kind: ActUnblock, Reason: "triaged: " + t.Reason}
}

// maintainerStatement is st with each part that the decision states replaced by
// the decision's.
func maintainerStatement(st ledger.Statement, t *ledger.Triage) ledger.Statement {
	if strings.TrimSpace(t.Summary) != "" {
		st.Summary = strings.TrimSpace(t.Summary)
	}
	if strings.TrimSpace(t.Why) != "" {
		st.Why = t.Why
	}
	if strings.TrimSpace(t.Do) != "" {
		st.Do = t.Do
	}
	if slices.Contains(issue.StatementCategories, t.Category) {
		st.Category = t.Category
	}
	return st
}

func (c Cascade) finalTriageEscalation(o Facts, limits config.Limits, triage *ledger.Attempt, detail string) Action {
	var stop string
	if target := triage.TriageTarget; target != nil {
		stop = target.Stop
	}
	if stop == "" {
		stop = c.stopReason(o, limits)
	}
	return escalation(ledger.CauseBudget, detail, stop+"\n\n"+detail)
}

// stopReason is why the issue stopped before it was triaged.
func (c Cascade) stopReason(o Facts, limits config.Limits) string {
	o.Ledger = o.Ledger.BeforeTriage()
	if last := o.Ledger.Last(); last != nil && last.Outcome == ledger.OutcomeStuck {
		return last.Detail
	}
	return c.step(o, limits).Reason
}

func (o Facts) missingPrerequisite() *issue.MergedPrerequisite {
	for i := range o.Prerequisites {
		if !o.Prerequisites[i].InHead {
			return &o.Prerequisites[i]
		}
	}
	return nil
}

// repeatedFailure is the hold that ends a job whose runs keep failing.
func repeatedFailure(n int, last *ledger.Attempt) Action {
	reason := fmt.Sprintf("%d attempts in a row failed to run: %s", n, last.Detail)
	if last.Refused {
		return escalation(ledger.CauseRefused, reason, reason)
	}
	return escalation(ledger.CauseHarness, reason, reason)
}

// failedRunsHold holds a job that the loop asks again after a failed run, once
// the failed runs in a row reach the bound.
func failedRunsHold(l ledger.Ledger) (Action, bool) {
	n, _ := l.TrailingHarnessFailures()
	if n < ledger.MaxHarnessFailures {
		return Action{}, false
	}
	return repeatedFailure(n, l.Last()), true
}

// ordinaryTriage reports whether a is a triage that is asked again after a
// failed run. A final triage and the one at the spend ceiling are granted once.
func ordinaryTriage(a ledger.Attempt) bool {
	return a.Role == config.RoleTriager && !a.Final && a.Purpose != ledger.PurposeCeilingTriage
}

// step is derive before triage: what the issue's own history calls for.
func (c Cascade) step(o Facts, limits config.Limits) Action {
	if last := o.Ledger.Last(); last != nil {
		switch {
		case last.Outcome == ledger.OutcomeStopped && last.Need != nil:
			n := last.Need
			named := n.NamedIssues(o.Issue.Number)
			reason := fmt.Sprintf("the %s stopped (%s): %s", last.Role, n.Kind, n.Summary)
			if n.Kind == ledger.NeedPrerequisite && len(named) == 0 {
				reason += " (the need named no prerequisite issue to link)"
			}
			switch {
			case ledger.RequirementStop(last):
				return c.requirementRoute(o, limits, last)
			case n.Kind == ledger.NeedMaintainer:
				st := maintainerNeedStatement(*n)
				return Action{Kind: ActEscalate, Reason: reason, Statement: &st}
			case n.Kind == ledger.NeedPrerequisite || n.Kind == ledger.NeedDesign || n.Kind == ledger.NeedSplit ||
				n.Kind == ledger.NeedHandover && n.Suggest != "retry":
				blocks := reason + "\n\n" + n.What + "\n\n" + n.Why
				if n.State != "" {
					blocks += "\n\n" + n.State
				}
				if len(named) > 0 {
					blocks += "\n\nThe need names " + issue.NumberList(named) + "."
				}
				stop := escalation(ledger.CauseStopped, reason, blocks)
				if n.Kind == ledger.NeedHandover && ledger.Authored(*last, o.AuthorRole()) {
					return c.planFirst(o, limits, stop)
				}
				return stop
			}
		case last.Outcome == ledger.OutcomeMet && last.Met != nil && !last.CompletedIssue():
			reason := "the " + last.Role + " found the Done-when met"
			if o.PR == nil {
				return Action{Kind: ActCloseMet, Reason: reason}
			}
			reason = fmt.Sprintf("%s while PR #%d is open. %s Refs: %q", reason, o.PR.Number, last.Met.Account, last.Met.Refs)
			return escalation(ledger.CauseStopped, reason, reason)
		case last.Outcome == ledger.OutcomeMetUnchecked && last.Met != nil:
			reason := fmt.Sprintf("the %s found the Done-when met but kindling could not check it: %s. %s Refs: %q",
				last.Role, last.Met.Unchecked, last.Met.Account, last.Met.Refs)
			return escalation(ledger.CauseStopped, reason, reason)
		}
	}
	n, onlyAdvisory := o.Ledger.TrailingHarnessFailures()
	// Incomplete architecture can fall through to correctness review only
	// when there is a pull request eligible for that review.
	skipRefusals := onlyAdvisory && o.PR != nil && !o.DesignReview()
	if n >= ledger.MaxHarnessFailures && !skipRefusals {
		return repeatedFailure(n, o.Ledger.Last())
	}
	if n := o.Ledger.TrailingPushFailures(); n >= maxPushFailures {
		reason := fmt.Sprintf("%d pushes failed to deliver a checked head", n)
		for _, a := range slices.Backward(o.Ledger.Current()) {
			if a.Class().Is(ledger.KindAuthor, ledger.KindReviewAttempt, ledger.KindJudge, ledger.KindMechanical, ledger.KindClosureAttempt, ledger.KindKindling) && a.Outcome == ledger.OutcomePushFailed {
				return escalation(ledger.CauseDelivery, reason, a.Detail)
			}
		}
	}

	// A released hold still has open prerequisites. When we cannot wait on
	// their links, this gives triage the reason the issue stopped.
	if len(o.NamedOpen) > 0 {
		if len(o.BlockedBy) > 0 {
			return awaitBlockers(o)
		}
		reason := "the maintainer released the hold while " + issue.NumberList(o.NamedOpen) + ", which the stop names, remained open"
		return escalation(ledger.CauseStopped, reason, reason)
	}

	if o.Replan != nil {
		if o.Replan.Triage.Action == ledger.TriageSplit && len(o.BlockedBy) > 0 {
			return awaitBlockers(o)
		}
		if !o.PlanInForce() {
			return c.plan(o, limits)
		}
		if o.ApplyingPlan() {
			target := o.Replan.TriageTarget
			if o.Replan.Triage.PRDisposition == ledger.PrKeep {
				if o.PR == nil || o.PR.Number != target.PR {
					return escalation(ledger.CauseTriage, "the pull request kept for the replacement plan is no longer open", "The pull request kept for the replacement plan is no longer open.")
				}
			} else if o.PR != nil {
				return escalation(ledger.CauseTriage, "a pull request opened before delivery of the replacement plan", "A pull request opened before delivery of the replacement plan.")
			}
			if o.PR == nil {
				if wait, ok := AtCap(o, limits); ok {
					return wait
				}
			}
			return c.implement(o, limits, nil, "apply the replacement plan")
		}
		if o.PendingKeptUpdate() != nil {
			return Action{Kind: ActOpenPR, Reason: "update the kept pull request for the replacement plan"}
		}
	}

	if act, pending := c.resumeRequirement(o, limits); pending {
		return act
	}
	if o.PR == nil {
		if li := o.Ledger.LastAuthor(o.AuthorRole()); o.BranchHead != "" && li != nil && li.Outcome == ledger.OutcomeDone && li.Head == o.BranchHead {
			return Action{Kind: ActOpenPR, Reason: "branch holds a finished attempt"}
		}
		if len(o.BlockedBy) > 0 {
			return awaitBlockers(o)
		}
		if last := o.Ledger.Last(); last != nil && last.Outcome == ledger.OutcomeStopped &&
			last.Need != nil && last.Need.Kind == ledger.NeedHandover && ledger.Authored(*last, o.AuthorRole()) {
			return c.implement(o, limits, nil, "retry after the handover")
		}
		if o.NeedsPlannerRun() {
			return c.plan(o, limits)
		}
		if wait, ok := AtCap(o, limits); ok {
			return wait
		}
		return c.implement(o, limits, nil, "no pull request yet")
	}

	head := o.PR.Head.SHA
	reviewed := o.Review != nil && o.Review.Head == head && !o.Rereview
	rejected := reviewed && o.Review.Verdict != ledger.OutcomeApprove
	missing := o.missingPrerequisite()
	failedRepair := o.CI == issue.CIFailure && !o.Design() && o.Ledger.FailedRebaseRepair(head) != nil
	switch {
	case o.CI == issue.CIFailure && o.Ledger.NitDelivery(head) != nil:
		return Action{Kind: ActRestoreNits, Reason: "CI failed on nit head " + issue.ShortSHA(head), Job: c.Jobs.RestoreNits, Free: true}
	case (rejected || o.Rereview || failedRepair) && !o.Spike() && missing != nil:
		return c.rebase(o, limits, fmt.Sprintf("incorporate #%d, which merged as %s, before continuing repair", missing.Issue, missing.Commit))
	case o.Conflict && !rejected && !o.Rereview:
		// A pending recovery review or the author's answer to a rejection
		// belongs on the reviewed head, before a resolver can rewrite it.
		return c.rebase(o, limits, fmt.Sprintf("PR #%d conflicts with its base", o.PR.Number))
	case o.CI == issue.CIFailure && o.Behind && !rejected && !o.Rereview && !failedRepair &&
		!o.Ledger.RebasedForGroupFailure(head, o.CIFailed):
		// The old base may have caused the failure. For a rejected head,
		// ciFix decides whether the author needs a rebase before retrying.
		// A pending recovery review must precede the rebase.
		// A rebase that already failed its repair goes to the author.
		// So does a rebase whose merge-group failure recurs on head CI.
		return c.rebase(o, limits, fmt.Sprintf("CI failed on %s, which is behind the default branch", issue.ShortSHA(head)))
	case o.CI == issue.CIFailure && !o.Rereview:
		// Fixing CI would change the head before its owed recovery review.
		return c.ciFix(o, limits, head, o.CIFailed, false, "CI failed on "+issue.ShortSHA(head))
	case len(o.GroupFailed) > 0 || o.GroupOwnCause:
		return c.ciFix(o, limits, head, o.GroupFailed, true, "the merge group of "+issue.ShortSHA(head)+" failed")
	case len(o.GroupInterrupted) > 0:
		return Action{Kind: ActRecordInterruption, Reason: "the merge group of " + issue.ShortSHA(head) + " was interrupted"}
	case o.CI == issue.CIPending:
		return Action{Kind: ActWait, WaitStage: stage.RunningCI, Reason: "CI running on " + issue.ShortSHA(head)}
	case o.MergeQueue.Queued:
		return Action{Kind: ActWait, WaitStage: stage.Queued, Reason: fmt.Sprintf("PR #%d is in the merge queue", o.PR.Number)}
	case o.Asked:
		reason := "the maintainer asked for changes"
		fix := &issue.Fix{Head: head, Asked: true, Requested: o.Requested}
		if o.Design() && rejected {
			fix.Review = o.Review
			return c.fixReview(o, limits, fix, reason)
		}
		if o.Ledger.RebasedTo(head) {
			// A maintainer request can still be active after the rebase
			// that carried these findings forward.
			fix.Review = o.rejectionOn(head)
		}
		return c.implementOrRebase(o, limits, fix, reason)
	// A cheap check that the rebase kept the change replaces a full review.
	case !reviewed && o.carriesRebasedReview(head):
		return Action{Kind: ActRecheck, Reason: fmt.Sprintf("head %s rebases reviewed %s", issue.ShortSHA(head), issue.ShortSHA(o.Review.Head)), Job: c.Jobs.Recheck}
	}
	if !o.DesignReview() {
		if act := c.architectureStep(o, head); act.Kind != ActNone {
			return act
		}
	}
	switch {
	case !o.DesignReview() && !reviewed && o.RiskUnjudged:
		return Action{Kind: ActJudgeRisk, Reason: "judge the risk of " + issue.ShortSHA(head), Job: c.Jobs.Risk}
	case !reviewed:
		return Action{Kind: ActReview, Reason: "head " + issue.ShortSHA(head) + " not reviewed", Job: c.Jobs.Review}
	case rejected:
		return c.fixReview(o, limits, &issue.Fix{Head: head, Review: o.Review}, "review asked for changes")
	case o.CI != issue.CISuccess:
		// No runs yet is not a pass: right after a push, Actions has not
		// registered the head's runs.
		return Action{Kind: ActWait, WaitStage: stage.WaitingForCI, Reason: "approved; waiting for CI to report on " + issue.ShortSHA(head)}
	case o.Behind && !c.Rules.QueueConfigured:
		// Failed heads that are behind rebase above. For a green head,
		// rebasing lets CI check exactly what the merge will produce. Only
		// the lane's head rebases, or every merge sends all the others to CI
		// at once.
		if o.Place.Unsettled {
			return Action{Kind: ActWait, WaitStage: stage.WaitingToMerge, Reason: fmt.Sprintf("PR #%d is behind the default branch; waiting until kindling has seen every issue once since it started, so the merge order is complete", o.PR.Number)}
		}
		if o.Place.Ahead != 0 {
			return Action{Kind: ActWait, WaitStage: stage.WaitingToMerge, Reason: fmt.Sprintf("PR #%d is behind the default branch; waiting for PR #%d, ahead of it in the merge order", o.PR.Number, o.Place.Ahead)}
		}
		return c.rebase(o, limits, fmt.Sprintf("PR #%d is behind the default branch", o.PR.Number))
	case reviewed && o.Review.Nits.Status == issue.NitPending:
		return Action{Kind: ActNits, Reason: "approved with unsettled nits", Job: c.Jobs.Nits}
	}
	reason := "approved, green"
	switch {
	case c.Rules.QueueConfigured && !o.MergeQueue.On:
		return Action{Kind: ActWait, Reason: fmt.Sprintf("merge.queue is on, but %s has no merge queue: turn it on in the branch rules for %s; kindling merges nothing until then", c.Rules.DefaultBranch, c.Rules.DefaultBranch)}
	case o.WaitForInterruption != 0:
		return Action{Kind: ActWait, Reason: fmt.Sprintf("waiting for #%d to resolve the merge-group interruption", o.WaitForInterruption)}
	case c.Rules.QueueConfigured:
		return Action{Kind: ActQueue, Reason: reason + " and not conflicting"}
	case o.MergeQueue.On:
		return Action{Kind: ActWait, Reason: c.Rules.DefaultBranch + " merges only through its merge queue, but merge.queue is off: set merge.queue = true"}
	default:
		return Action{Kind: ActMerge, Reason: reason + " and up to date"}
	}
}

// NeedsPlannerRun reports whether work without a pull request ranks as
// needing a planner. A pending replacement plan takes precedence over the
// no-plan label. Only the implementer needs an initial plan.
func (o Facts) NeedsPlannerRun() bool {
	return o.PR == nil && !o.PlanInForce() &&
		(o.Replan != nil || o.AuthorRole() == config.RoleImplementer && !o.NoPlan)
}

// planFirst sends the stop of an implementer issue that has never had a plan
// to one plan instead of triage. Once that plan is recorded the issue has had
// one, so this applies at most once; a plan in flight is a replan, which step
// serves before any stop. A planner that has spent its own attempts
// leaves the stop to triage.
func (c Cascade) planFirst(o Facts, limits config.Limits, stop Action) Action {
	planner := config.RolePlanner
	if stop.Kind != ActEscalate || o.AuthorRole() != config.RoleImplementer || o.Replan != nil || o.Plan != nil || o.Ledger.LastPlanned() != nil ||
		o.Ledger.SpentAttempts(planner) >= AttemptAllowance(o.Ledger, planner, limits.Attempts, o.BlockedBy) {
		return stop
	}
	return Action{Kind: ActPlanStop, Reason: stop.Reason}
}

// PendingKeptUpdate recovers the PR edit if the checked author delivery
// reached the ledger before the PR displayed its new scope.
func (o Facts) PendingKeptUpdate() *ledger.Attempt {
	if o.Replan == nil || o.PR == nil || o.Replan.TriageTarget == nil || o.Replan.TriageTarget.PR != o.PR.Number {
		return nil
	}
	a := o.Ledger.PlanApplication(o.PlanScope())
	if a == nil || a.KeptPRSummary == nil || a.Head != o.PR.Head.SHA {
		return nil
	}
	if a.KeptPRTitle != "" && a.KeptPRTitle != o.PR.Title ||
		strings.TrimSpace(o.PR.Body) != strings.TrimSpace(issue.DeliveryPRBody(o.Issue.Number, *a.KeptPRSummary)) {
		return a
	}
	return nil
}

func (c Cascade) plan(o Facts, limits config.Limits) Action {
	if n := o.Ledger.SpentAttempts(config.RolePlanner); n >= AttemptAllowance(o.Ledger, config.RolePlanner, limits.Attempts, o.BlockedBy) && !o.ReplacesRole(config.RolePlanner) {
		reason := fmt.Sprintf("%d planner attempts; none produced a plan", n)
		return escalation(ledger.CauseBudget, reason, reason)
	}
	initial := o.PR == nil && o.Replan == nil
	if initial {
		if wait, held := atPlannedAhead(o, limits); held {
			return wait
		}
	}
	return Action{Kind: ActPlan, Reason: "no plan for the issue", Job: c.Jobs.Plan, InitialPlan: initial && o.AuthorRole() == config.RoleImplementer}
}

// fixReview sends the findings to the author. Triage takes
// over for an ordinary change when the round limit is reached or the latest
// rejection asks for a design. The designer can settle an open decision within
// the same round limit and goes directly to Action needed on exhaustion.
func (c Cascade) fixReview(o Facts, limits config.Limits, fix *issue.Fix, reason string) (act Action) {
	defer func() { act.ReviewStop = true }()
	count, latest := o.Ledger.Rejections(o.PlanScope(), o.AuthorRole())
	switch {
	case latest == ledger.OutcomeDesign && !o.Design():
		reason := "the reviews did not converge: the latest asks for a design"
		return c.planFirst(o, limits, escalation(ledger.CauseBudget, reason, reason))
	case count >= limits.ReviewRounds:
		reason := fmt.Sprintf("the reviews did not converge: %d asked for changes", count)
		if o.Design() {
			return escalation(ledger.CauseDesignReview, reason, reason)
		}
		return c.planFirst(o, limits, escalation(ledger.CauseBudget, reason, reason))
	}
	return c.implementOrRebase(o, limits, fix, reason)
}

// Check the author's allowance before substituting a rebase for a retry.
func (c Cascade) implementOrRebase(o Facts, limits config.Limits, fix *issue.Fix, reason string) Action {
	act := c.implement(o, limits, fix, reason)
	if act.Kind != ActImplement || !o.canRebaseBeforeAuthor(fix.Head) {
		return act
	}
	if !o.Spike() && o.rejectionOn(fix.Head) != nil && o.Ledger.AuthorEndedAfterFailedCheck(fix.Head, o.AuthorRole()) {
		return c.rebase(o, limits, fmt.Sprintf("the last author attempt ended on failing checks and %s is behind the default branch", issue.ShortSHA(fix.Head)))
	}
	if fix.Group && len(o.RealGroupFailures) > 0 && o.AuthorRole() == config.RoleImplementer &&
		fix.Review == nil && !o.Rereview && !o.Ledger.RebasedForGroupFailure(fix.Head, fix.CI) {
		return c.rebase(o, limits, fmt.Sprintf("the merge group failed and %s is behind the default branch", issue.ShortSHA(fix.Head)))
	}
	return act
}

func (o Facts) canRebaseBeforeAuthor(head string) bool {
	if !o.Behind {
		return false
	}
	if job := o.Suspended; job != nil && job.Kind == ActImplement.String() && job.Expected == head {
		return false
	}
	_, grants := o.Ledger.CeilingFault()
	started, _, _ := issue.RecoveryResult(grants)
	return !started
}

// rebase first leaves a conflict to the resolver, which costs no author
// attempt. A conflict it could not resolve goes to the author, so that rebase
// counts against the author's attempts.
func (c Cascade) rebase(o Facts, limits config.Limits, reason string) Action {
	if !o.Ledger.ResolverGaveUp(o.PR.Head.SHA) {
		return c.rebaseStep(reason, false)
	}
	reason += "; the resolver could not resolve it"
	if n := o.Ledger.SpentAttempts(o.AuthorRole()); n >= AttemptAllowance(o.Ledger, o.AuthorRole(), limits.Attempts, o.BlockedBy) && !o.ReplacesRole(o.AuthorRole()) {
		reason = fmt.Sprintf("%s after %d %s attempts", reason, n, o.AuthorRole())
		return c.authorExhausted(o, limits, reason)
	}
	return c.rebaseStep(reason, true)
}

func (c Cascade) implement(o Facts, limits config.Limits, fix *issue.Fix, reason string) Action {
	if n := o.Ledger.SpentAttempts(o.AuthorRole()); n >= AttemptAllowance(o.Ledger, o.AuthorRole(), limits.Attempts, o.BlockedBy) && !o.ReplacesRole(o.AuthorRole()) {
		reason = fmt.Sprintf("%d %s attempts", n, o.AuthorRole())
		if last := ledger.LastAuthorIn(o.Ledger.SinceRelease(), o.AuthorRole()); last != nil {
			reason += "; the last ended " + last.Outcome
		}
		return c.authorExhausted(o, limits, reason)
	}
	return c.implementStep(reason, fix, false)
}

func (c Cascade) authorExhausted(o Facts, limits config.Limits, reason string) Action {
	if o.Design() && o.PR != nil && o.rejectionOn(o.PR.Head.SHA) != nil {
		return escalation(ledger.CauseDesignReview, reason, reason)
	}
	return c.planFirst(o, limits, escalation(ledger.CauseBudget, reason, reason))
}

func (c Cascade) ciFix(o Facts, limits config.Limits, head string, jobs []github.Job, group bool, reason string) Action {
	fix := &issue.Fix{Head: head, CI: jobs, Group: group, Asked: o.Asked, Requested: o.Requested, Review: o.rejectionOn(head)}
	if group {
		fix.Interrupted = o.GroupInterrupted
	}
	if o.Design() {
		if fix.Review != nil {
			return c.fixReview(o, limits, fix, reason)
		}
		if !group {
			reason = "CI failed on design head " + issue.ShortSHA(head)
		}
		return c.fixChecks(o, limits, fix, reason)
	}
	if !group {
		fix.Repair = o.Ledger.FailedRebaseRepair(head)
	}
	act := c.implementOrRebase(o, limits, fix, reason)
	act.ReviewStop = fix.Review != nil && fix.Review.Head == head
	return act
}

func (o Facts) rejectionOn(head string) *issue.Review {
	if !o.Rereview && o.Review != nil && o.Review.Verdict != ledger.OutcomeApprove &&
		(o.Review.Head == head || o.Ledger.RewriteOf(head, o.Review.Head)) {
		return o.Review
	}
	return nil
}

// fixChecks sends a design head that fails CI without outstanding findings to
// the fixer. A failure the fixer already left unfixed on this head, or too many
// fixer attempts, goes to the maintainer.
func (c Cascade) fixChecks(o Facts, limits config.Limits, fix *issue.Fix, reason string) Action {
	head := fix.Head
	if n := o.Ledger.CurrentAttempts(config.RoleFixer); (n >= limits.Attempts || o.Ledger.FixerFailed(head)) && !o.ReplacesRole(config.RoleFixer) {
		reason := fmt.Sprintf("CI still fails on %s after %d fixer attempts", issue.ShortSHA(head), n)
		return escalation(ledger.CauseBudget, reason, reason)
	}
	return c.fixStep(reason, *fix)
}

// MergedDrafts returns the drafts filed when the pull request merged: a
// design's, or the author and review follow-ups that apply to the merged head.
func (o Facts) MergedDrafts() []issue.Draft {
	if o.Design() {
		return o.AuthorDrafts()
	}
	return issue.JoinDrafts(o.FollowUps, o.ReviewFollowUps(), o.ArchFollowUps)
}

// Compare ledger order because wall-clock times can move back between runs.
func (o Facts) archFollowsScout() bool {
	for i := len(o.Ledger.Attempts) - 1; i >= 0; i-- {
		a := o.Ledger.Attempts[i]
		if a.Role == config.RoleArchitecture && a.Started.Equal(o.Arch.Started) && a.Head == o.Arch.Head && a.Outcome == o.Arch.Outcome {
			return true
		}
		if a.Role == config.RoleScout && a.Started.Equal(o.Scout.Started) && a.Head == o.Scout.Head && a.Trigger == o.Scout.Trigger {
			return false
		}
	}
	return o.Arch.Started.After(o.Scout.Started)
}

// SizeGated reports whether the size of the PR decides if an earlier judgment is
// rerun, which is when observing has to measure it.
func (o Facts) SizeGated(rerunLines int, head string) bool {
	return rerunLines > 0 && o.LatestJudged != nil && o.LatestJudged.PR == o.PR.Number &&
		!o.Ledger.KeptChange(head, o.LatestJudged.Head)
}

func (c Cascade) architectureStep(o Facts, head string) Action {
	// The carried approval also settles scouting for the nit edit, even
	// when the approved head had too little code to trigger a scout.
	if o.Review != nil && o.Review.Head == head && o.Review.Nits.Status == issue.NitMade && len(o.SpreadHead.Candidates) == 0 {
		return Action{}
	}
	if o.SizeGated(c.Rules.RerunLines, head) && o.PRLines < c.Rules.RerunLines && !o.structureFinding() {
		return Action{}
	}
	arch := func(reason string) Action {
		return Action{Kind: ActArchReview, Reason: reason + issue.ShortSHA(head), Job: c.Jobs.ArchReview}
	}
	due := func(act Action) bool {
		step := deliveryStep(o, act)
		return step == nil || !o.Ledger.AdvisoryDeliveryExhausted(*step)
	}
	if last := o.Ledger.IncompleteArchitecture(head, o.PlanScope()); last != nil &&
		(!last.ExhaustedAdvisoryDelivery() || spend.Delivery(o.Snapshot, issues.SpendMember{Stage: issues.SpendReviewer}) == nil) {
		// Finish any independently due spread judgment before correctness.
		// Exhausting the scout's repair budget does not settle independent
		// repeated-edit evidence.
		if len(o.SpreadHead.Candidates) > 0 {
			return arch("judge repeated edits on ")
		}
		return Action{}
	}
	scout := func(trigger, line string) Action {
		return Action{Kind: ActScout, Reason: "scout " + issue.ShortSHA(head) + " for competing routes", ScoutTrigger: trigger, Job: c.Jobs.Scout.With(scout.Order{Trigger: trigger, Line: line})}
	}
	archOnHead := o.Arch != nil && o.Ledger.KeptChange(head, o.Arch.Head)
	spreadSettledOnHead := archOnHead && len(o.Arch.SpreadCandidates) > 0 && o.Arch.Outcome != ledger.OutcomeMore
	if o.AddedSince >= max(c.Rules.MinAdded, 1) && !spreadSettledOnHead {
		if act := scout(issue.ScoutAdded, ""); due(act) {
			return act
		}
	}
	archFollowsScout := o.Arch != nil && (o.Scout == nil || o.archFollowsScout())
	if archFollowsScout && o.Arch.Outcome == ledger.OutcomeMore && (archOnHead || o.ScoutNeedsReplacement || o.ScoutReport != nil) && !o.ScoutRan(head, issue.ScoutMore) {
		if act := scout(issue.ScoutMore, o.Arch.Detail); due(act) {
			return act
		}
	}
	if o.Scout != nil && !archFollowsScout {
		if o.ScoutReport == nil && o.ScoutNeedsReplacement {
			if act := scout(issue.ScoutUnrecorded, ""); due(act) {
				return act
			}
		}
		if o.ScoutReport != nil && len(o.ScoutReport.Candidates) > 0 {
			if act := arch("judge the scout's candidates on "); due(act) {
				return act
			}
		}
	}
	if len(o.SpreadHead.Candidates) > 0 {
		if act := arch("judge repeated edits on "); due(act) {
			return act
		}
	}
	return Action{}
}

func (o Facts) structureFinding() bool {
	return o.Review != nil && slices.ContainsFunc(o.Review.Findings, func(f issue.Finding) bool {
		return f.Verified != nil && f.Verified.Question == reviewpolicy.QuestionStructure
	})
}

// AtCap reports whether a first implementation must wait for the cap on open
// pull requests, and the wait that says so.
func AtCap(o Facts, limits config.Limits) (Action, bool) {
	if !o.Place.Full(limits.OpenPRs) || (o.PR == nil && ContinuesImplementation(o.Suspended)) {
		return Action{}, false
	}
	return Action{Kind: ActWait, Cause: WaitOpenPRs, Reason: fmt.Sprintf("%d open pull requests or first implementations yet to open one (limits.open_prs is %d)", o.Place.OpenPRs, limits.OpenPRs)}, true
}

// atPlannedAhead holds first plans before step can choose actPlan, so the
// direct-delivery trial cannot assign either arm while the issue is held.
func atPlannedAhead(o Facts, limits config.Limits) (Action, bool) {
	if !o.Place.PlansHeld(limits) || (o.Suspended != nil && o.Suspended.Kind == ActPlan.String()) {
		return Action{}, false
	}
	waiting := o.Place.Waiting(limits.OpenPRs)
	if o.Place.Unsettled {
		return Action{Kind: ActWait, Cause: WaitPlannedAhead, Reason: fmt.Sprintf("waiting for the first pass over ready issues (%d first implementations waiting for a place, limits.planned_ahead is %d)", waiting, limits.PlannedAhead)}, true
	}
	return Action{Kind: ActWait, Cause: WaitPlannedAhead, Reason: fmt.Sprintf("%d first implementations of equal or higher priority waiting for a place (limits.planned_ahead is %d)", waiting, limits.PlannedAhead)}, true
}

func ContinuesImplementation(j *issue.SuspendedJob) bool {
	return j != nil && j.Kind == ActImplement.String()
}

// OwnsPath reports causes that already name the step only the maintainer can
// take. No diagnosis or ceiling recovery overrules them. Add new causes that
// only the maintainer can act on here. Each caller handles harness failures itself.
func OwnsPath(cause string) bool {
	switch cause {
	case ledger.CauseNeed, ledger.CauseParent, ledger.CauseUnassignedDrafts, ledger.CauseSpend, ledger.CauseCeiling, ledger.CauseDesignReview:
		return true
	default:
		return false
	}
}

func AttemptAllowance(l ledger.Ledger, role string, base int, openBlockers []int) int {
	if l.CeilingRemainder() != nil {
		if role == config.RolePlanner {
			return 1
		}
		return 2
	}
	credited := map[time.Time]bool{}
	for _, a := range l.SinceRelease() {
		if a.Outcome == ledger.OutcomeDeferred && a.CeilingDiagnosis == nil && role != config.RolePlanner {
			blockers := a.RecordedBlockers()
			switch {
			case len(blockers) == 0:
				base++
			case !slices.ContainsFunc(blockers, func(n int) bool { return slices.Contains(openBlockers, n) }):
				base += 2
			}
		}
		if a.Replan == nil || credited[a.Replan.TriageStarted] {
			continue
		}
		credited[a.Replan.TriageStarted] = true
		switch role {
		case config.RolePlanner:
			base++
		case config.RoleImplementer:
			base++
			if len(a.RecordedBlockers()) > 0 {
				base++
			}
		}
	}
	return base
}

// FixedStatement fills the template for a cause from facts kindling holds. The
// facts of each cause are, in order:
//
//   - stopped: the need reported by the attempt
//   - triage: what blocks the issue
//   - budget, spend, harness and refused: why kindling stopped
//   - delivery: the details of the last missed push
//   - parent: the sub-issues closed without being done
//   - spike: what keeps the spike from being closed
//   - drafts: what keeps the drafts from being filed
//   - unassigned-drafts: the drafts that cannot be attributed to the merged head
func FixedStatement(cause string, facts ...string) ledger.Statement {
	st := ledger.Statement{Cause: cause, Blocks: facts[0]}
	switch cause {
	case ledger.CauseStopped:
		st.Summary = "an attempt needs help to continue"
		st.Why = "Triage has no further attempts available."
		st.Do = "Provide what the need names, or say in a comment here how to proceed."
	case ledger.CauseTriage:
		st.Summary = "triage could not unblock this issue"
		st.Why = "Triage found no step kindling can take."
		st.Do = "Do what is described above, or say in a comment here how to proceed."
	case ledger.CauseBudget:
		st.Summary = "the attempts are spent"
		st.Why = "The limit is reached and triage may not grant more."
		st.Do = "Read the evidence and the pull request, then fix the cause or say in a comment here what to do differently."
	case ledger.CauseDesignReview:
		st.Summary = "design review did not converge"
		st.Why = "The designer has outstanding review findings and has reached the attempt or review-round limit."
		st.Do = "Read the pull request's review and the drafts on this issue. Give the designer direction on the unresolved findings before releasing the issue."
	case ledger.CauseCeiling:
		st.Summary = "the issue ceiling needs resolution"
		st.Why = "Kindling cannot grant another ordinary attempt at this scope."
		st.Do = "Read the recorded diagnosis and spend, resolve the cause described above, then release the issue when it can continue."
	case ledger.CauseSpend:
		st.Summary = "the issue spend cap is reached"
		st.Category = "spend"
		st.Why = "The outer dollar cap bars every further model attempt, including diagnosis."
		st.Do = "Review the recorded charges and decide whether to release the issue with a fresh spend allowance."
	case ledger.CauseHarness:
		st.Summary = "the harness keeps failing"
		st.Category = ledger.CategoryInstallation
		st.Why = "Another attempt, triage included, would meet the same harness."
		st.Do = "Read the attempt's stream and stderr files in the issue's reports folder under kindling's state directory, and repair the harness or its sign-in."
	case ledger.CauseRefused:
		st.Summary = "kindling keeps refusing an attempt's result"
		st.Category = ledger.CategoryInstallation
		st.Why = "The harness ran, and triage cannot change the role's instructions or the rule that refused its result."
		st.Do = "Read the refusal above and the result in the attempt's stream file, in the issue's reports folder under kindling's state directory. If the result was reasonable, correct the rule or the role's instructions. Otherwise say in a comment here what the result should be."
	case ledger.CauseDelivery:
		st.Summary = "GitHub keeps rejecting kindling's push"
		st.Category = "access"
		st.Why = "Retrying meets the same refusal, and no agent can change it."
		st.Do = "Check the branch protection, rulesets and the App's push permission for the branch named above."
	case ledger.CauseParent:
		st.Summary = "a sub-issue was closed without being done"
		st.Why = "A requirement of this issue may have been dropped, so kindling does not close it."
		st.Do = "If dropping it was right, close this issue yourself or remove the sub-issue link. Otherwise reopen the sub-issue or add one that carries its requirements."
	case ledger.CauseSpike:
		st.Summary = "the spike cannot be closed yet"
		st.Why = "The report has merged, and kindling closes a spike only once every dependant waits on what the answer asks for. Closing it now would start them with nothing to wait on."
		st.Do = "Add in a comment what the report says would settle the question, or correct what is described above, and remove the label: kindling then investigates again and amends the same report. Or close the spike yourself, which lets its dependants start."
	case ledger.CauseDrafts:
		st.Summary = "the drafts of the merged pull request cannot be filed"
		st.Why = "The pull request has merged, and kindling closes this issue only once the issues the change drafts are filed, so that nothing waiting on it starts early."
		st.Do = "Correct what is described above, such as by reopening the issue it names, and remove the label to file again. Or file the work yourself and close this issue."
	case ledger.CauseUnassignedDrafts:
		st.Summary = "follow-ups need a filing decision"
		st.Why = "Kindling cannot tell which of the stored follow-ups still apply to the merged change."
		st.Do = "File the drafts that still apply and drop the rest. Removing the label acknowledges that decision and lets Kindling close the issue."
	}
	return st
}

func diagnosed(o Facts) Action {
	last := o.Ledger.Last()
	t := last.Triage
	if t.Action != ledger.TriageMaintainer {
		return Action{Kind: ActUnblock, Reason: "diagnosed: " + t.Reason}
	}
	st := maintainerStatement(*last.Statement, t)
	if last.CeilingDiagnosis != nil && last.CeilingDiagnosis.Scope != nil {
		st.Cause = ledger.CauseNeed
	}
	st.Blocks = t.Reason + "\n\nKindling stopped because: " + st.Blocks
	return Action{Kind: ActEscalate, Reason: "diagnosed: " + t.Reason, Statement: &st}
}

func grooming(o Facts) Action {
	inv := o.Investigation
	if inv.Answer == "inconclusive" && len(inv.Followups) == 0 {
		reason := fmt.Sprintf("The report merged in #%d is inconclusive and names no follow-up, so nothing would hold the dependants back.", o.PR.Number)
		return escalation(ledger.CauseSpike, reason, reason)
	}
	return Action{Kind: ActGroom, Reason: fmt.Sprintf("spike report merged in #%d: filing %d follow-ups", o.PR.Number, len(inv.Followups))}
}
