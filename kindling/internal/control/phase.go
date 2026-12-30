package control

import (
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
)

const maxPushFailures = 2

// observed is everything kindling knows about one issue, read from GitHub
// and the issue store on each reconcile. The Snapshot is what a job is given;
// the rest only the loop reads.
type observed struct {
	issue.Snapshot

	investigation *ledger.Attempt
	blockedBy     []int    // open issues GitHub records as blocking this one; read until the PR merges
	conflict      bool     // the open PR conflicts with its base
	behind        bool     // the open PR's head lacks commits the default branch has
	labelCopies   []string // labels kindling recorded as its copies on pr
	// recordedPRHeld says a pull request covered by the hold still carries
	// kindling/action-needed, even if it is closed or merged.
	recordedPRHeld bool
	// place is what the capacity board read for this issue.
	place lane.Place
	// overlap holds current movement and complete changed-directory facts.
	overlap spread.OverlapHead
	// noPlan says the issue's labels send it to the implementer without a plan.
	noPlan          bool
	queueConfigured bool
	mergeQueue      github.MergeQueueState // zero until the queue is read
	defaultBranch   string
	remainderPart   github.Issue // current observation of the ceiling split part
	needsBuild      *rebuildNeed
	recoveryProblem error
	spendRisky      bool // the class that chose Spend's allowances

	groupFailed         []github.Job // failed merge-group jobs to send to fix
	groupInterrupted    []github.Job // interrupted jobs in the same group
	groupOwnCause       bool         // a further interruption of its cause's own PR needs a fix
	interruptedGroup    string       // commit for an interruption to record, when known
	waitForInterruption int          // open cause of a recorded repeat interruption

	scoutNeedsReplacement bool // a pending report is missing or its ranges changed
	arch                  *ledger.Attempt
	architectureStats     status.ArchitectureStats
	addedSince            int
	minAdded              int
	rerunLines            int // minimum PR size for reruns after an earlier judgment
	// prLines counts additions and deletions against the default branch's merge
	// base when the size gate applies. A skipped measurement leaves it zero.
	prLines       int
	spread        consolidation.Filing
	archFollowUps []issue.Draft
	// own lists the paths of kindling's own that the open PR changes. Any
	// makes the PR need the maintainer's approval before it merges.
	own []string
	// riskUnjudged is set when the judge has yet to see the head's change and
	// nothing else marks it.
	riskUnjudged bool
	// change identifies the head's change when own is not empty, and
	// maintainerApproved says that a trusted login's approving review holds for it.
	// requested holds the trusted logins' standing requests for changes. The
	// verdicts are read from GitHub on every pass.
	change             string
	maintainerApproved bool
	requested          []github.Review
	// ready is set when the maintainer has been asked to approve the head's
	// change. asked is set for a review submitted after the author started or
	// a comment replying to an approval request for that author attempt.
	ready bool
	asked bool
	// subIssues are the sub-issues of a parent, open and closed.
	subIssues         []github.Issue
	pendingMembership bool
	// Stored follow-ups needing a maintainer's decision when the merged
	// head has no recorded author.
	unassignedDrafts []issue.Draft
	closingRecorded  bool
}

type rebuildNeed struct {
	blocker       int
	merged, built string
}

type actionKind int

const (
	actNone               actionKind = iota // finished: nothing more to do
	actWait                                 // waiting on CI or the maintainer; resync looks again
	actAskMerge                             // ask the maintainer for an approving review
	actRecordHold                           // the issue is labelled kindling/action-needed: record the hold
	actEscalate                             // make the issue action needed
	actRelease                              // the maintainer removed kindling/action-needed: record the release
	actImplement                            // run the implementer, fresh or to fix the PR head
	actOpenPR                               // open or recover the PR for a checked delivery
	actReview                               // run the reviewer on the PR head
	actRebase                               // the PR conflicts with or is behind its base: rebase it, resolving conflicts if needed
	actMerge                                // approved, green and up to date: merge it
	actQueue                                // approved, green and not conflicting: add it to the merge queue
	actRecordInterruption                   // record a merge-group interruption and its cause
	actPlan                                 // run the planner before the first implementer attempt
	actNits                                 // settle the approving review's cosmetic edits
	actRestoreNits                          // restore the approved head when required CI fails on its nit edits
	actRecheck                              // judge whether the review of a mechanically rebased head still holds
	actTriage                               // run the triager on a stop it may decide
	actUnblock                              // apply an unblock decision or link a named prerequisite
	actFix                                  // run the fixer on a design PR head whose CI failed
	actCloseParent                          // every sub-issue is done: close the parent
	actAssessClosure
	actAssessEpicSplit
	actApplyClosure
	actFileDrafts // the pull request merged: file its drafts, then close the issue
	actCloseMet   // the default branch already meets the issue's Done-when
	actGroom
	actScout
	actArchReview
	actDiagnose  // find the cause of a stop before it becomes action needed
	actPlanStop  // an unplanned issue did not converge: record its one plan before triage
	actJudgeRisk // decide which reviewer the PR head needs
	actJudgeRequirement
	actApplyRequirement
	actCount
)

func (k actionKind) String() string {
	return [actCount]string{
		actNone:             "none",
		actWait:             status.ActionWait,
		actAskMerge:         "ask-merge",
		actRecordHold:       "record-hold",
		actEscalate:         "escalate",
		actRelease:          "release",
		actImplement:        "implement",
		actOpenPR:           "open-pr",
		actReview:           "review",
		actRebase:           "rebase",
		actMerge:            "merge",
		actQueue:            "queue",
		actPlan:             "plan",
		actNits:             "nits",
		actRestoreNits:      "restore-nits",
		actRecheck:          "recheck",
		actTriage:           "triage",
		actUnblock:          "unblock",
		actFix:              "fix",
		actCloseParent:      "close-parent",
		actAssessClosure:    "assess-closure",
		actAssessEpicSplit:  "assess-epic-split",
		actApplyClosure:     "apply-closure",
		actFileDrafts:       "file-drafts",
		actCloseMet:         "close-met",
		actGroom:            "groom",
		actScout:            "scout",
		actArchReview:       "arch-review",
		actDiagnose:         "diagnose",
		actJudgeRequirement: "judge-requirement",
		actApplyRequirement: "apply-requirement",
		actPlanStop:         "plan-stop",
		actJudgeRisk:        "judge-risk",

		actRecordInterruption: "record-interruption",
	}[k]
}

// waitCause names a wait on shared capacity, which the loop records so that
// freeing capacity requeues the issue.
type waitCause int

const (
	waitOther        waitCause = iota
	waitOpenPRs                // limits.open_prs
	waitPlannedAhead           // limits.planned_ahead
)

type action struct {
	kind           actionKind
	cause          waitCause // why an actWait waits
	waitStage      string
	reason         string
	waitOnBlockers bool
	job            jobs.Job // set for a step that a model job does
	free           bool     // the job is admitted without a slot
	repairs        repair   // what an implement step answers
	// escalated is set on actRebase when the resolver could not resolve the
	// head's conflict, so the implementer does, as one of its attempts.
	escalated bool
	// The grant the step runs under, where the spend ceiling made it.
	restricted bool
	recovery   bool
	atCeiling  bool
	statement  *ledger.Statement // actEscalate: what to tell the maintainer
}

func (o observed) unfinishedFiling() bool {
	return o.Issue.State == "closed" && o.PR != nil && o.PR.Merged && !o.Spike() && !o.closingRecorded
}

// reasonActionNeeded is the status of a held issue, which waits on the
// maintainer although kindling does nothing with it.
const reasonActionNeeded = "action needed: remove the " + issue.LabelActionNeeded + " label to continue"

func (o observed) prerequisiteToLink(limits config.Limits) *ledger.Attempt {
	last := o.Ledger.Last()
	if last == nil {
		return nil
	}
	stop := last
	if last.Outcome == ledger.OutcomeReleased {
		if !slices.ContainsFunc(o.NamedOpen, func(n int) bool { return !slices.Contains(o.blockedBy, n) }) {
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

// held reports whether a label holds the issue. A covered pull request can
// keep a hold in force after it closes.
func (o observed) held() bool { return o.recordedPRHeld || issue.Held(o.Issue, o.PR) }

// openPRHeld reports whether the open pull request itself carries the label.
func (o observed) openPRHeld() bool { return issue.Held(github.Issue{}, o.PR) }

// needsHoldPR reports whether the labelled open PR needs to join the recorded hold.
func (o observed) needsHoldPR() bool {
	return o.Ledger.Escalated() && o.openPRHeld() && issues.ShouldCoverHoldPR(o.Ledger.Last().CoveredHoldPRs(), o.PR.Number)
}

func escalation(cause, reason string, facts ...string) action {
	st := fixedStatement(cause, facts...)
	return action{kind: actEscalate, reason: reason, statement: &st}
}

// waitsOnBlockers reports whether derive holds o's issue on its open blockers. laneEntry
// uses it too, so a pull request that derive holds is never ahead of another in the lane.
func (o observed) waitsOnBlockers() bool {
	if o.Ledger.CeilingRemainder() != nil && (o.remainderPart.State == "open" || len(o.blockedBy) > 0) {
		return true
	}
	grant := o.Ledger.LastGrant()
	return grant != nil && (grant.Outcome == ledger.OutcomeDeferred || grant.Outcome == ledger.OutcomeLinked) && len(o.blockedBy) > 0
}

// mergeReady is deliberately independent of the movement preference. In
// particular the rebase lane's broader eligibility does not imply readiness.
func mergeReady(act action) bool {
	return act.kind == actMerge || act.kind == actQueue
}

// derive decides the next step for an issue from the observation. It is the
// only place kindling's phases are defined, and it reads no state of its own,
// so a restart or a repeated reconcile reaches the same decision.
func (c cascade) derive(o observed, limits config.Limits) action {
	return c.gate(o, c.spendGated(o, limits))
}

// gate holds back a step that no configured role can take, and any work on a
// blocked design or spike.
func (c cascade) gate(o observed, act action) action {
	if act.kind == actJudgeRequirement && c.noRequirementJudge {
		act.kind, act.job = actEscalate, nil
		act.statement.Blocks += "\n\nNo Requirement judge profile is available."
	}
	if act.kind == actDiagnose && c.noDiagnoser {
		act.kind, act.job = actEscalate, nil
		act.statement.Blocks += "\n\nThe diagnoser is disabled."
	}
	if (o.Design() || o.Spike()) && len(o.blockedBy) > 0 {
		switch act.kind {
		case actImplement, actFix, actRebase, actTriage, actPlan, actReview, actRecheck, actJudgeRisk, actNits:
			return awaitBlockers(o)
		}
	}
	return act
}

// spendGated is the next step within the issue's spend limits.
func (c cascade) spendGated(o observed, limits config.Limits) action {
	act := c.deriveNext(o, limits)
	if o.Spend.Outcome == issues.AtCap {
		switch act.kind {
		case actNone, actRecordHold, actRelease, actOpenPR, actUnblock, actApplyClosure, actApplyRequirement:
			// Respect existing holds and finish delivery and recorded unblock
			// decisions before raising a spend hold.
		case actEscalate:
			if act.statement.Category == ledger.CategoryRequirement {
				return act
			}
			return spendHold(o.Spend)
		default:
			return spendHold(o.Spend)
		}
	}
	return c.ceilingAction(o, act, limits)
}

func (c cascade) deriveNext(o observed, limits config.Limits) action {
	o.Ledger = o.Ledger.WithoutSpentDiagnosis()
	closure, assessment := o.PendingClosure()
	switch {
	case o.Issue.State != "open" && (issue.IsEpic(o.Issue) || !o.unfinishedFiling()):
		return action{kind: actNone, reason: "issue closed"}
	// While any hold label is set, kindling only completes the hold record.
	case o.held() && (!o.Ledger.Escalated() || o.needsHoldPR()):
		return action{kind: actRecordHold, reason: "labelled " + issue.LabelActionNeeded}
	case o.held():
		return action{kind: actNone, reason: reasonActionNeeded}
	case o.Ledger.Escalated():
		return action{kind: actRelease, reason: issue.LabelActionNeeded + " removed"}
	case o.PR != nil && o.PR.Merged && o.filingRefused():
		return action{kind: actNone, reason: "filing refused after release: " + o.Ledger.Last().Detail}
	case o.closureRefused():
		return action{kind: actNone, reason: "epic split filing refused after release: " + o.Ledger.Last().Detail}
	case o.EpicSplit != nil && o.EpicSplit.Groups == nil && o.EpicSplit.Failure == "":
		return action{kind: actAssessEpicSplit, reason: "group a full epic", job: c.jobs.grouping}
	// A parent is never worked, whatever its labels: its sub-issues are the work.
	// An issue that is not an epic is worked whether or not it has sub-issues.
	case issue.IsParent(o.Issue):
		return parent(o)
	case issue.IsEpic(o.Issue):
		return action{kind: actNone, reason: "an epic with no sub-issues is never worked"}
	case o.unfinishedFiling():
		return fileStep(o)
	case o.PR != nil && o.PR.Merged && (o.Ledger.CeilingTriage() != nil || o.Ledger.PendingCeilingSplit() != nil ||
		closure != nil && (o.Spend.Outcome == issues.AtCeiling || assessment != nil && assessment.Purpose == ledger.PurposeCeilingClosure)):
		if o.Spike() {
			return grooming(o)
		}
		return fileStep(o)
	case o.Ledger.PendingCeilingSplit() != nil:
		return action{kind: actUnblock, reason: "apply the recorded ceiling split"}
	case o.Ledger.Diagnosed():
		return diagnosed(o)
	case closure != nil && assessment == nil:
		if hold, held := failedRunsHold(o.Ledger); held {
			return hold
		}
		return action{kind: actAssessClosure, reason: closure.Triage.Reason, job: c.jobs.closure}
	case assessment != nil && assessment.Outcome == issue.ClosureStands:
		reason := closure.TriageTarget.Stop + "\n\nThe designer found that the issue still stands. " + assessment.Detail
		return c.triageStep(triage.Order{Reason: reason, FollowClosure: true, Final: !triageable(o.Snapshot, limits)})
	case assessment != nil:
		return action{kind: actApplyClosure, reason: assessment.Detail}
	// A merged pull request's issue waits only on a blocker its diagnosis linked.
	case o.PR != nil && o.PR.Merged && len(o.blockedBy) > 0:
		return awaitBlockers(o)
	case o.PR != nil && o.PR.Merged && o.needsBuild != nil:
		return awaitBuild(*o.needsBuild)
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
			(o.Generation >= maxTriageGeneration || released != nil && ledger.MechanicalRole(released.Role))) {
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
	case o.waitsOnBlockers():
		return awaitBlockers(o)
	case o.prerequisiteToLink(limits) != nil:
		return action{kind: actUnblock, reason: "link named prerequisites"}
	case o.needsBuild != nil:
		return awaitBuild(*o.needsBuild)
	}
	act := c.step(o, limits)
	merging := mergeReady(act)
	switch {
	// A broken harness would stop the triager too, and triage cannot change
	// how kindling validates a result or GitHub's push refusal. A maintainer
	// need already names the action.
	case act.kind == actEscalate && act.statement.Cause != ledger.CauseHarness && act.statement.Cause != ledger.CauseRefused &&
		act.statement.Cause != ledger.CauseDelivery && act.statement.Cause != ledger.CauseNeed && act.statement.Cause != ledger.CauseDesignReview:
		return c.ordinaryTriageStep(o, limits, act.reason)
	case merging && len(o.own) > 0 && o.maintainerApproved:
		// A trusted login approved this change: merge it as any other.
		return act
	case merging && len(o.own) > 0 && o.ready:
		return action{kind: actWait, waitStage: stage.NeedsApproval, reason: fmt.Sprintf("PR #%d changes kindling; waiting for the maintainer's approving review", o.PR.Number)}
	case merging && len(o.own) > 0:
		return action{kind: actAskMerge, reason: fmt.Sprintf("PR #%d is ready and changes kindling", o.PR.Number)}
	}
	return act
}

func (o observed) filingRefused() bool {
	last := o.Ledger.Last()
	return last != nil && last.Outcome == ledger.OutcomeFilingRefused && last.Head == o.PR.Head.SHA
}

// Only applyClosure records a filing refusal with no head. It is terminal
// until the maintainer's hold and release append later ledger entries.
func (o observed) closureRefused() bool {
	last := o.Ledger.Last()
	return last != nil && last.Outcome == ledger.OutcomeFilingRefused && last.Head == ""
}

// awaitBuild waits instead of raising Action needed, whose label only the
// maintainer can remove: a build that contains the commit ends the wait.
func awaitBuild(need rebuildNeed) action {
	return action{kind: actWait, waitStage: stage.WaitingForBuild, reason: fmt.Sprintf("waiting for a kindling build that contains %s, which merged blocker #%d; this build is %s",
		issue.ShortSHA(need.merged), need.blocker, issue.ShortSHA(need.built))}
}

func awaitBlockers(o observed) action {
	return action{kind: actWait, waitOnBlockers: true, reason: "blocked by " + issue.NumberList(o.blockedBy)}
}

// fileStep decides an issue whose pull request merged: its drafts are filed and
// the issue closed. A design whose draft record is missing is the
// exception, because closing would drop the work silently.
func fileStep(o observed) action {
	if o.Design() && o.Drafts == nil {
		reason := fmt.Sprintf("design PR #%d merged, but the drafts of the designer attempt that wrote it are missing from the store", o.PR.Number)
		return escalation(ledger.CauseDrafts, reason, reason)
	}
	return action{kind: actFileDrafts, reason: fmt.Sprintf("PR #%d merged: filing %d drafts", o.PR.Number, len(o.mergedDrafts()))}
}

// parent decides only from complete, nonempty direct membership.
func parent(o observed) action {
	if o.pendingMembership {
		return action{kind: actWait, reason: "parent: waiting for filing to finish"}
	}
	if len(o.subIssues) == 0 || len(o.subIssues) != o.Issue.SubIssues.Total {
		return action{kind: actWait, reason: "parent: incomplete sub-issue list"}
	}
	closed := 0
	seen := map[int64]bool{}
	for _, sub := range o.subIssues {
		if sub.Number == 0 || sub.ID == 0 || seen[sub.ID] {
			return action{kind: actWait, reason: "parent: incomplete sub-issue list"}
		}
		seen[sub.ID] = true
		if sub.State == "closed" {
			closed++
		}
	}
	if closed != len(o.subIssues) {
		return action{kind: actWait, reason: fmt.Sprintf("parent: %d of %d sub-issues closed", closed, len(o.subIssues))}
	}
	return action{kind: actCloseParent, reason: fmt.Sprintf("parent: all %d sub-issues closed", closed)}
}

// maxTriageGeneration bounds chains of issues that triage files for one
// another: an issue that many triage filings from its root gets only a final
// triage. Triage may thus split an issue and split a prerequisite it filed,
// but not the prerequisite's own prerequisites.
const maxTriageGeneration = issues.MaxFilingGeneration

const maxSplitCredits = 4

// maxFinalLinks bounds final existing decisions between releases.
const maxFinalLinks = issues.MaxFinalLinks

// Triageable is triageable under the configured limits.
func (s *Kindling) Triageable(o issue.Snapshot) bool { return triageable(o, s.config().Limits) }

// triageable reports whether ordinary triage is available: the issue
// is within the generation bound and has triage allowance left.
func triageable(o issue.Snapshot, limits config.Limits) bool {
	return o.Ledger.CeilingTriage() == nil && o.Ledger.CeilingRemainder() == nil &&
		o.Generation < maxTriageGeneration && o.Ledger.Triages()-min(o.LandedSplits, maxSplitCredits) < limits.Triages
}

// triaged follows the triager's latest attempt: its decision is carried out,
// and a decision for the maintainer, or no decision, is handed over.
func (c cascade) triaged(o observed, limits config.Limits) action {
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
			return ceilingHold(o, reason)
		}
		if last.Final {
			return c.finalTriageEscalation(o, limits, last, "The final triage did not finish: "+last.Detail)
		}
		return escalation(ledger.CauseTriage, reason, c.stopReason(o, limits)+"\n\nTriage did not finish: "+last.Detail)
	}
	t := last.Triage
	if t.Action == ledger.TriageMaintainer {
		if last.Purpose == ledger.PurposeCeilingTriage {
			act := ceilingHold(o, t.Reason)
			st := maintainerStatement(*act.statement, t)
			act.statement = &st
			return act
		}
		st := maintainerStatement(fixedStatement(ledger.CauseTriage, t.Reason), t)
		if strings.TrimSpace(t.Reason) == "" {
			st.Blocks = c.stopReason(o, limits)
		}
		return action{kind: actEscalate, reason: "triaged: " + st.Blocks, statement: &st}
	}
	if last.Final && t.Action != ledger.TriageExisting {
		return c.finalTriageEscalation(o, limits, last, fmt.Sprintf("The final triage returned %s, which only the maintainer may follow: %s", t.Action, t.Reason))
	}
	if last.Final && o.Ledger.FinalLinks() > maxFinalLinks {
		return c.finalTriageEscalation(o, limits, last, fmt.Sprintf("The final triage returned %s after %d final links: %s", t.Action, maxFinalLinks, t.Reason))
	}
	return action{kind: actUnblock, reason: "triaged: " + t.Reason}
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

func (c cascade) finalTriageEscalation(o observed, limits config.Limits, triage *ledger.Attempt, detail string) action {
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
func (c cascade) stopReason(o observed, limits config.Limits) string {
	o.Ledger = o.Ledger.BeforeTriage()
	if last := o.Ledger.Last(); last != nil && last.Outcome == ledger.OutcomeStuck {
		return last.Detail
	}
	return c.step(o, limits).reason
}

func (o observed) missingPrerequisite() *issue.MergedPrerequisite {
	for i := range o.Prerequisites {
		if !o.Prerequisites[i].InHead {
			return &o.Prerequisites[i]
		}
	}
	return nil
}

// repeatedFailure is the hold that ends a job whose runs keep failing.
func repeatedFailure(n int, last *ledger.Attempt) action {
	reason := fmt.Sprintf("%d attempts in a row failed to run: %s", n, last.Detail)
	if last.Refused {
		return escalation(ledger.CauseRefused, reason, reason)
	}
	return escalation(ledger.CauseHarness, reason, reason)
}

// failedRunsHold holds a job that the loop asks again after a failed run, once
// the failed runs in a row reach the bound.
func failedRunsHold(l ledger.Ledger) (action, bool) {
	n, _ := l.TrailingHarnessFailures()
	if n < ledger.MaxHarnessFailures {
		return action{}, false
	}
	return repeatedFailure(n, l.Last()), true
}

// ordinaryTriage reports whether a is a triage that is asked again after a
// failed run. A final triage and the one at the spend ceiling are granted once.
func ordinaryTriage(a ledger.Attempt) bool {
	return a.Role == config.RoleTriager && !a.Final && a.Purpose != ledger.PurposeCeilingTriage
}

// step is derive before triage: what the issue's own history calls for.
func (c cascade) step(o observed, limits config.Limits) action {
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
				return action{kind: actEscalate, reason: reason, statement: &st}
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
				return action{kind: actCloseMet, reason: reason}
			}
			reason = fmt.Sprintf("%s while PR #%d is open. %s Refs: %q", reason, o.PR.Number, last.Met.Account, last.Met.Refs)
			return escalation(ledger.CauseStopped, reason, reason)
		case last.Outcome == ledger.OutcomeMetUnchecked && last.Met != nil:
			reason := fmt.Sprintf("the %s found the Done-when met but kindling could not check it: %s. %s Refs: %q",
				last.Role, last.Met.Unchecked, last.Met.Account, last.Met.Refs)
			return escalation(ledger.CauseStopped, reason, reason)
		}
	}
	n, onlyArchRefusals := o.Ledger.TrailingHarnessFailures()
	// Incomplete architecture can fall through to correctness review only
	// when there is a pull request eligible for that review.
	skipRefusals := onlyArchRefusals && o.PR != nil && !o.DesignReview()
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
		if len(o.blockedBy) > 0 {
			return awaitBlockers(o)
		}
		reason := "the maintainer released the hold while " + issue.NumberList(o.NamedOpen) + ", which the stop names, remained open"
		return escalation(ledger.CauseStopped, reason, reason)
	}

	if o.Replan != nil {
		if o.Replan.Triage.Action == ledger.TriageSplit && len(o.blockedBy) > 0 {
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
				if wait, ok := atCap(o, limits); ok {
					return wait
				}
			}
			return c.implement(o, limits, nil, "apply the replacement plan")
		}
		if o.pendingKeptUpdate() != nil {
			return action{kind: actOpenPR, reason: "update the kept pull request for the replacement plan"}
		}
	}

	if act, pending := c.resumeRequirement(o, limits); pending {
		return act
	}
	if o.PR == nil {
		if li := o.Ledger.LastAuthor(o.AuthorRole()); o.BranchHead != "" && li != nil && li.Outcome == ledger.OutcomeDone && li.Head == o.BranchHead {
			return action{kind: actOpenPR, reason: "branch holds a finished attempt"}
		}
		if len(o.blockedBy) > 0 {
			return awaitBlockers(o)
		}
		if last := o.Ledger.Last(); last != nil && last.Outcome == ledger.OutcomeStopped &&
			last.Need != nil && last.Need.Kind == ledger.NeedHandover && ledger.Authored(*last, o.AuthorRole()) {
			return c.implement(o, limits, nil, "retry after the handover")
		}
		if needsPlan(o) {
			return c.plan(o, limits)
		}
		if wait, ok := atCap(o, limits); ok {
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
		return action{kind: actRestoreNits, reason: "CI failed on nit head " + issue.ShortSHA(head), job: c.jobs.restoreNits, free: true}
	case (rejected || o.Rereview || failedRepair) && !o.Spike() && missing != nil:
		return c.rebase(o, limits, fmt.Sprintf("incorporate #%d, which merged as %s, before continuing repair", missing.Issue, missing.Commit))
	case o.conflict && !rejected && !o.Rereview:
		// A pending recovery review or the author's answer to a rejection
		// belongs on the reviewed head, before a resolver can rewrite it.
		return c.rebase(o, limits, fmt.Sprintf("PR #%d conflicts with its base", o.PR.Number))
	case o.CI == issue.CIFailure && o.behind && !rejected && !o.Rereview && !failedRepair:
		// The old base may have caused the failure. For a rejected head,
		// ciFix decides whether the author needs a rebase before retrying.
		// A pending recovery review must precede the rebase.
		// A rebase that already failed its repair goes to the author.
		return c.rebase(o, limits, fmt.Sprintf("CI failed on %s, which is behind the default branch", issue.ShortSHA(head)))
	case o.CI == issue.CIFailure && !o.Rereview:
		// Fixing CI would change the head before its owed recovery review.
		return c.ciFix(o, limits, head, o.CIFailed, false, "CI failed on "+issue.ShortSHA(head))
	case len(o.groupFailed) > 0 || o.groupOwnCause:
		return c.ciFix(o, limits, head, o.groupFailed, true, "the merge group of "+issue.ShortSHA(head)+" failed")
	case len(o.groupInterrupted) > 0:
		return action{kind: actRecordInterruption, reason: "the merge group of " + issue.ShortSHA(head) + " was interrupted"}
	case o.CI == issue.CIPending:
		return action{kind: actWait, waitStage: stage.RunningCI, reason: "CI running on " + issue.ShortSHA(head)}
	case o.mergeQueue.Queued:
		return action{kind: actWait, waitStage: stage.Queued, reason: fmt.Sprintf("PR #%d is in the merge queue", o.PR.Number)}
	case o.asked:
		reason := "the maintainer asked for changes"
		fix := &issue.Fix{Head: head, Asked: true, Requested: o.requested}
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
		return action{kind: actRecheck, reason: fmt.Sprintf("head %s rebases reviewed %s", issue.ShortSHA(head), issue.ShortSHA(o.Review.Head)), job: c.jobs.recheck}
	}
	if !o.DesignReview() {
		if act := c.architectureStep(o, head); act.kind != actNone {
			return act
		}
	}
	switch {
	case !o.DesignReview() && !reviewed && o.riskUnjudged:
		return action{kind: actJudgeRisk, reason: "judge the risk of " + issue.ShortSHA(head), job: c.jobs.risk}
	case !reviewed:
		return action{kind: actReview, reason: "head " + issue.ShortSHA(head) + " not reviewed", job: c.jobs.review}
	case rejected:
		return c.fixReview(o, limits, &issue.Fix{Head: head, Review: o.Review}, "review asked for changes")
	case o.CI != issue.CISuccess:
		// No runs yet is not a pass: right after a push, Actions has not
		// registered the head's runs.
		return action{kind: actWait, waitStage: stage.WaitingForCI, reason: "approved; waiting for CI to report on " + issue.ShortSHA(head)}
	case o.behind && !o.queueConfigured:
		// Failed heads that are behind rebase above. For a green head,
		// rebasing lets CI check exactly what the merge will produce. Only
		// the lane's head rebases, or every merge sends all the others to CI
		// at once.
		if o.place.Unsettled {
			return action{kind: actWait, waitStage: stage.WaitingToMerge, reason: fmt.Sprintf("PR #%d is behind the default branch; waiting until kindling has seen every issue once since it started, so the merge order is complete", o.PR.Number)}
		}
		if o.place.Ahead != 0 {
			return action{kind: actWait, waitStage: stage.WaitingToMerge, reason: fmt.Sprintf("PR #%d is behind the default branch; waiting for PR #%d, ahead of it in the merge order", o.PR.Number, o.place.Ahead)}
		}
		return c.rebase(o, limits, fmt.Sprintf("PR #%d is behind the default branch", o.PR.Number))
	case reviewed && o.Review.Nits.Status == issue.NitPending:
		return action{kind: actNits, reason: "approved with unsettled nits", job: c.jobs.nits}
	}
	reason := "approved, green"
	switch {
	case o.queueConfigured && !o.mergeQueue.On:
		return action{kind: actWait, reason: fmt.Sprintf("merge.queue is on, but %s has no merge queue: turn it on in the branch rules for %s; kindling merges nothing until then", o.defaultBranch, o.defaultBranch)}
	case o.waitForInterruption != 0:
		return action{kind: actWait, reason: fmt.Sprintf("waiting for #%d to resolve the merge-group interruption", o.waitForInterruption)}
	case o.queueConfigured:
		return action{kind: actQueue, reason: reason + " and not conflicting"}
	case o.mergeQueue.On:
		return action{kind: actWait, reason: o.defaultBranch + " merges only through its merge queue, but merge.queue is off: set merge.queue = true"}
	default:
		return action{kind: actMerge, reason: reason + " and up to date"}
	}
}

// needsPlan reports whether the issue gets a plan before its first implementer
// attempt: its change is written by the implementer, no pull request exists yet
// and no plan is in force. A design issue is never planned, because the designer
// decides in its change what a plan would.
//
// An issue labelled kindling/no-plan, such as a task a design drafted, goes
// straight to the implementer, unless it carries the risk label. A replan plans
// whatever the label, because step reaches the planner through o.replan.
func needsPlan(o observed) bool {
	return o.AuthorRole() == config.RoleImplementer && o.PR == nil && !o.PlanInForce() && !o.noPlan
}

// planFirst sends the stop of an implementer issue that has never had a plan
// to one plan instead of triage. Once that plan is recorded the issue has had
// one, so this applies at most once; a plan in flight is a replan, which step
// serves before any stop. A planner that has spent its own attempts
// leaves the stop to triage.
func (c cascade) planFirst(o observed, limits config.Limits, stop action) action {
	planner := config.RolePlanner
	if stop.kind != actEscalate || o.AuthorRole() != config.RoleImplementer || o.Replan != nil || o.Plan != nil || o.Ledger.LastPlanned() != nil ||
		o.Ledger.SpentAttempts(planner) >= attemptAllowance(o.Ledger, planner, limits.Attempts, o.blockedBy) {
		return stop
	}
	return action{kind: actPlanStop, reason: stop.reason}
}

// pendingKeptUpdate recovers the PR edit if the checked author delivery
// reached the ledger before the PR displayed its new scope.
func (o observed) pendingKeptUpdate() *ledger.Attempt {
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

func (c cascade) plan(o observed, limits config.Limits) action {
	if n := o.Ledger.SpentAttempts(config.RolePlanner); n >= attemptAllowance(o.Ledger, config.RolePlanner, limits.Attempts, o.blockedBy) && !o.ReplacesRole(config.RolePlanner) {
		reason := fmt.Sprintf("%d planner attempts; none produced a plan", n)
		return escalation(ledger.CauseBudget, reason, reason)
	}
	if o.PR == nil && o.Replan == nil {
		if wait, held := atPlannedAhead(o, limits); held {
			return wait
		}
	}
	return action{kind: actPlan, reason: "no plan for the issue", job: c.jobs.plan}
}

// fixReview sends the findings to the author. Triage takes
// over for an ordinary change when the round limit is reached or the latest
// rejection asks for a design. The designer can settle an open decision within
// the same round limit and goes directly to Action needed on exhaustion.
func (c cascade) fixReview(o observed, limits config.Limits, fix *issue.Fix, reason string) action {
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
func (c cascade) implementOrRebase(o observed, limits config.Limits, fix *issue.Fix, reason string) action {
	act := c.implement(o, limits, fix, reason)
	if act.kind == actImplement && o.shouldRebaseAfterCheckFailure(fix.Head) {
		return c.rebase(o, limits, fmt.Sprintf("the last author attempt ended on failing checks and %s is behind the default branch", issue.ShortSHA(fix.Head)))
	}
	return act
}

func (o observed) shouldRebaseAfterCheckFailure(head string) bool {
	if !o.behind || o.Spike() || o.rejectionOn(head) == nil {
		return false
	}
	if job := o.Suspended; job != nil && job.Kind == actImplement.String() && job.Expected == head {
		return false
	}
	_, grants := o.Ledger.CeilingFault()
	if started, _, _ := issue.RecoveryResult(grants); started {
		return false
	}
	return o.Ledger.AuthorEndedAfterFailedCheck(head, o.AuthorRole())
}

// rebase first leaves a conflict to the resolver, which costs no author
// attempt. A conflict it could not resolve goes to the author, so that rebase
// counts against the author's attempts.
func (c cascade) rebase(o observed, limits config.Limits, reason string) action {
	if !o.Ledger.ResolverGaveUp(o.PR.Head.SHA) {
		return c.rebaseStep(reason, false)
	}
	reason += "; the resolver could not resolve it"
	if n := o.Ledger.SpentAttempts(o.AuthorRole()); n >= attemptAllowance(o.Ledger, o.AuthorRole(), limits.Attempts, o.blockedBy) && !o.ReplacesRole(o.AuthorRole()) {
		reason = fmt.Sprintf("%s after %d %s attempts", reason, n, o.AuthorRole())
		return c.authorExhausted(o, limits, reason)
	}
	return c.rebaseStep(reason, true)
}

func (c cascade) implement(o observed, limits config.Limits, fix *issue.Fix, reason string) action {
	if n := o.Ledger.SpentAttempts(o.AuthorRole()); n >= attemptAllowance(o.Ledger, o.AuthorRole(), limits.Attempts, o.blockedBy) && !o.ReplacesRole(o.AuthorRole()) {
		reason = fmt.Sprintf("%d %s attempts", n, o.AuthorRole())
		if last := ledger.LastAuthorIn(o.Ledger.SinceRelease(), o.AuthorRole()); last != nil {
			reason += "; the last ended " + last.Outcome
		}
		return c.authorExhausted(o, limits, reason)
	}
	return c.implementStep(reason, fix, false)
}

func (c cascade) authorExhausted(o observed, limits config.Limits, reason string) action {
	if o.Design() && o.PR != nil && o.rejectionOn(o.PR.Head.SHA) != nil {
		return escalation(ledger.CauseDesignReview, reason, reason)
	}
	return c.planFirst(o, limits, escalation(ledger.CauseBudget, reason, reason))
}

func (c cascade) ciFix(o observed, limits config.Limits, head string, jobs []github.Job, group bool, reason string) action {
	fix := &issue.Fix{Head: head, CI: jobs, Group: group, Asked: o.asked, Requested: o.requested, Review: o.rejectionOn(head)}
	if group {
		fix.Interrupted = o.groupInterrupted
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
	return c.implementOrRebase(o, limits, fix, reason)
}

func (o observed) rejectionOn(head string) *issue.Review {
	if !o.Rereview && o.Review != nil && o.Review.Verdict != ledger.OutcomeApprove &&
		(o.Review.Head == head || o.Ledger.RewriteOf(head, o.Review.Head)) {
		return o.Review
	}
	return nil
}

// fixChecks sends a design head that fails CI without outstanding findings to
// the fixer. A failure the fixer already left unfixed on this head, or too many
// fixer attempts, goes to the maintainer.
func (c cascade) fixChecks(o observed, limits config.Limits, fix *issue.Fix, reason string) action {
	head := fix.Head
	if n := o.Ledger.CurrentAttempts(config.RoleFixer); (n >= limits.Attempts || o.Ledger.FixerFailed(head)) && !o.ReplacesRole(config.RoleFixer) {
		reason := fmt.Sprintf("CI still fails on %s after %d fixer attempts", issue.ShortSHA(head), n)
		return escalation(ledger.CauseBudget, reason, reason)
	}
	return c.fixStep(reason, *fix)
}

// mergedDrafts returns the drafts filed when the pull request merged: a
// design's, or the author and review follow-ups that apply to the merged head.
func (o observed) mergedDrafts() []issue.Draft {
	if o.Design() {
		return o.AuthorDrafts()
	}
	return issue.JoinDrafts(o.FollowUps, o.ReviewFollowUps(), o.archFollowUps)
}

// Compare ledger order because wall-clock times can move back between runs.
func (o observed) archFollowsScout() bool {
	for i := len(o.Ledger.Attempts) - 1; i >= 0; i-- {
		a := o.Ledger.Attempts[i]
		if a.Role == config.RoleArchitecture && a.Started.Equal(o.arch.Started) && a.Head == o.arch.Head && a.Outcome == o.arch.Outcome {
			return true
		}
		if a.Role == config.RoleScout && a.Started.Equal(o.Scout.Started) && a.Head == o.Scout.Head && a.Trigger == o.Scout.Trigger {
			return false
		}
	}
	return o.arch.Started.After(o.Scout.Started)
}

func (o observed) sizeGated(head string) bool {
	return o.rerunLines > 0 && o.LatestJudged != nil && o.LatestJudged.PR == o.PR.Number &&
		!o.Ledger.KeptChange(head, o.LatestJudged.Head)
}

func (c cascade) architectureStep(o observed, head string) action {
	// The carried approval also settles scouting for the nit edit, even
	// when the approved head had too little code to trigger a scout.
	if o.Review != nil && o.Review.Head == head && o.Review.Nits.Status == issue.NitMade && len(o.SpreadHead.Candidates) == 0 {
		return action{}
	}
	if o.sizeGated(head) && o.prLines < o.rerunLines && !o.structureFinding() {
		return action{}
	}
	if o.Ledger.IncompleteArchitecture(head, o.PlanScope()) != nil {
		// Exhausting the scout's repair budget does not settle independent
		// repeated-edit evidence.
		if len(o.SpreadHead.Candidates) > 0 {
			return action{kind: actArchReview, reason: "judge repeated edits on " + issue.ShortSHA(head), job: c.jobs.archReview}
		}
		return action{}
	}
	scout := func(trigger, line string) action {
		return action{kind: actScout, reason: "scout " + issue.ShortSHA(head) + " for similar code", job: c.jobs.scout.With(scout.Order{Trigger: trigger, Line: line})}
	}
	archOnHead := o.arch != nil && o.Ledger.KeptChange(head, o.arch.Head)
	spreadSettledOnHead := archOnHead && len(o.arch.SpreadCandidates) > 0 && o.arch.Outcome != ledger.OutcomeMore
	if o.addedSince >= max(o.minAdded, 1) && !spreadSettledOnHead {
		return scout(issue.ScoutAdded, "")
	}
	archFollowsScout := o.arch != nil && (o.Scout == nil || o.archFollowsScout())
	if archFollowsScout && o.arch.Outcome == ledger.OutcomeMore && (archOnHead || o.scoutNeedsReplacement || o.ScoutReport != nil) && !o.ScoutRan(head, issue.ScoutMore) {
		return scout(issue.ScoutMore, o.arch.Detail)
	}
	if o.Scout != nil && !archFollowsScout {
		if o.ScoutReport == nil && o.scoutNeedsReplacement {
			return scout(issue.ScoutUnrecorded, "")
		}
		if o.ScoutReport != nil && len(o.ScoutReport.Candidates) > 0 {
			return action{kind: actArchReview, reason: "judge the scout's candidates on " + issue.ShortSHA(head), job: c.jobs.archReview}
		}
	}
	if len(o.SpreadHead.Candidates) > 0 {
		return action{kind: actArchReview, reason: "judge repeated edits on " + issue.ShortSHA(head), job: c.jobs.archReview}
	}
	return action{}
}

func (o observed) structureFinding() bool {
	return o.Review != nil && slices.ContainsFunc(o.Review.Findings, func(f issue.Finding) bool {
		return f.Verified != nil && f.Verified.Question == reviewpolicy.QuestionStructure
	})
}
