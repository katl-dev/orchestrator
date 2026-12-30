package control

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
)

const maxPushFailures = 2

type ciState int

const (
	ciNone ciState = iota // no CI jobs on the head yet
	ciPending
	ciSuccess
	ciFailure
)

// observed is everything kindling knows about one issue, read from GitHub
// and the issue store on each reconcile.
type observed struct {
	epicSplit     *issue.EpicSplit
	investigation *issue.Attempt
	suspended     *issue.SuspendedJob
	issue         github.Issue
	// author is the role that writes the issue's change: the designer for a
	// design issue, otherwise the implementer. Empty means the implementer.
	author string
	// pr is the branch's open pull request, else its merged one, else nil. A
	// pull request closed without merging is ignored, so the next attempt
	// opens a new one.
	pr          *github.PR
	branchHead  string   // kindling branch's commit, or empty when it does not exist
	blockedBy   []int    // open issues GitHub records as blocking this one; read until the PR merges
	conflict    bool     // the open PR conflicts with its base
	behind      bool     // the open PR's head lacks commits the default branch has
	labelCopies []string // labels kindling recorded as its copies on pr
	// recordedPRHeld says a pull request covered by the hold still carries
	// kindling/action-needed, even if it is closed or merged.
	recordedPRHeld bool
	// laneAhead is the pull request this one waits behind to be rebased, or
	// zero: it is in the merge lane and another lane member goes first.
	laneAhead int
	// overlap holds current movement and complete changed-directory facts.
	overlap spread.OverlapHead
	// laneUnsettled says kindling has not yet seen every issue once since it
	// started, so the merge order and ready implementation count are incomplete.
	laneUnsettled bool
	// noPlan says the issue's labels send it to the implementer without a plan.
	noPlan bool
	// openPRs counts the other open pull requests that kindling would merge,
	// and p0 says the issue is exempt from the cap on them.
	openPRs int
	p0      bool
	// readyImplementations counts other issues ready for a first
	// implementation with at least this issue's effective priority.
	readyImplementations int

	ledger          issue.Ledger
	spend           issueSpend     // includes the lower crossing for scope resolution
	reviews         []issue.Review // every review of the PR, oldest first
	review          *issue.Review  // the latest applicable review, of whichever head
	rereview        bool           // a diagnosed rejection needs a fresh review
	plan            *issue.Plan    // the plan in force, if its comment exists
	planHistory     planHistory    // matching merges up to the job's checkout base
	replan          *issue.Attempt // the latest accepted triage decision
	latestReview    *issue.Review  // prior review for triage and profile selection, regardless of plan
	ci              ciState
	ciFailed        []github.Job // the failing Actions jobs, when ci is ciFailure
	queueConfigured bool
	mergeQueue      github.MergeQueueState // zero until the queue is read
	defaultBranch   string
	spawned         bool         // kindling filed this issue
	generation      int          // triage filings in the chain that produced this issue
	landedSplits    int          // applied splits whose parts are closed as completed
	remainderPart   github.Issue // current observation of the ceiling split part
	needsBuild      *rebuildNeed
	recoveryProblem error
	prerequisites   []mergedPrerequisite

	groupFailed         []github.Job // failed merge-group jobs to send to fix
	groupInterrupted    []github.Job // interrupted jobs in the same group
	groupOwnCause       bool         // a further interruption of its cause's own PR needs a fix
	interruptedGroup    string       // commit for an interruption to record, when known
	waitForInterruption int          // open cause of a recorded repeat interruption

	scout                 *issue.Attempt
	scoutReport           *issue.ScoutReport // pending reports with locations in the current head
	scoutNeedsReplacement bool               // a pending report is missing or its ranges changed
	arch                  *issue.Attempt
	latestJudged          *issue.Attempt
	judged                []issue.Instance
	judgedOnHead          []issue.Instance
	architectureStats     ArchitectureStats
	addedSince            int
	minAdded              int
	rerunLines            int // minimum PR size for reruns after an earlier judgment
	// prLines counts additions and deletions against the default branch's merge
	// base when the size gate applies. A skipped measurement leaves it zero.
	prLines        int
	spreadHead     spread.Head
	spreadMerged   *issue.SpreadMerge
	spreadBindings []spreadBinding
	spreadUnfiled  []string
	archFollowUps  []issue.Draft
	headFollowUps  []issue.Draft // author drafts that would file if this open head merged
	// own lists the paths of kindling's own that the open PR changes. Any
	// makes the PR need the maintainer's approval before it merges.
	own  []string
	risk riskMarks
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
	// Drafts and follow-ups in force. Once merged, these come from the
	// author and fixers on the merged head's rewrite chain.
	drafts    *issue.AttemptDrafts
	followUps []issue.Draft
	// Stored follow-ups needing a maintainer's decision when the merged
	// head has no recorded author.
	unassignedDrafts []issue.Draft
	closingRecorded  bool

	// namedOpen holds the issues still open that the prerequisite need behind a
	// released hold names, as releasedPrerequisite selects it.
	namedOpen []int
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
		actWait:             "wait",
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

type action struct {
	kind           actionKind
	waitStage      string
	reason         string
	waitOnBlockers bool
	job            modelJob // set for a step that a model job does
	free           bool     // the job is admitted without a slot
	repairs        repair   // what an implement step answers
	// escalated is set on actRebase when the resolver could not resolve the
	// head's conflict, so the implementer does, as one of its attempts.
	escalated bool
	// The grant the step runs under, where the spend ceiling made it.
	restricted bool
	recovery   bool
	atCeiling  bool
	statement  *issue.Statement // actEscalate: what to tell the maintainer
}

// authorRole is the role whose attempts write the issue's change, are limited,
// escalated and resumed.
func (o observed) authorRole() string {
	if o.author == "" {
		return config.RoleImplementer
	}
	return o.author
}

// design reports whether the issue is labelled as a design and uses the designer.
func (o observed) design() bool { return o.authorRole() == config.RoleDesigner }

// designReview reports whether a design can use the design reviewer alone.
func (o observed) designReview() bool { return o.design() && !o.ledger.OwesCodeReview() }

func (o observed) spike() bool { return o.authorRole() == config.RoleInvestigator }

func (o observed) unfinishedFiling() bool {
	return o.issue.State == "closed" && o.pr != nil && o.pr.Merged && !o.spike() && !o.closingRecorded
}

// reasonActionNeeded is the status of a held issue, which waits on the
// maintainer although kindling does nothing with it.
const reasonActionNeeded = "action needed: remove the " + labelActionNeeded + " label to continue"

func held(ghIssue github.Issue, pr *github.PR) bool {
	return ghIssue.HasLabel(labelActionNeeded) ||
		pr != nil && pr.State == "open" && !pr.Merged && pr.HasLabel(labelActionNeeded)
}

// releasedPrerequisite returns the stop behind a released hold so observation
// can check whether its named prerequisites are still open.
func (o observed) releasedPrerequisite() *issue.Attempt {
	if o.issue.State != "open" {
		return nil
	}
	return o.ledger.BeforeTriage().ReleasedPrerequisite()
}

func (o observed) prerequisiteToLink(limits config.Limits) *issue.Attempt {
	last := o.ledger.Last()
	if last == nil {
		return nil
	}
	stop := last
	if last.Outcome == issue.OutcomeReleased {
		if !slices.ContainsFunc(o.namedOpen, func(n int) bool { return !slices.Contains(o.blockedBy, n) }) {
			return nil
		}
		stop = o.releasedPrerequisite()
	}
	if !stop.PrerequisiteStop() || len(stop.Need.NamedIssues(o.issue.Number)) == 0 {
		return nil
	}
	if issue.MechanicalRole(stop.Role) && o.ledger.LinkedStops(stop.Role) >= limits.Attempts {
		return nil
	}
	return stop
}

// held reports whether a label holds the issue. A covered pull request can
// keep a hold in force after it closes.
func (o observed) held() bool { return o.recordedPRHeld || held(o.issue, o.pr) }

// openPRHeld reports whether the open pull request itself carries the label.
func (o observed) openPRHeld() bool { return held(github.Issue{}, o.pr) }

// needsHoldPR reports whether the labelled open PR needs to join the recorded hold.
func (o observed) needsHoldPR() bool {
	return o.ledger.Escalated() && o.openPRHeld() && issues.ShouldCoverHoldPR(o.ledger.Last().CoveredPRs(), o.pr.Number)
}

func escalation(cause, reason string, facts ...string) action {
	st := fixedStatement(cause, facts...)
	return action{kind: actEscalate, reason: reason, statement: &st}
}

// fixInput is what a fix attempt must address on the PR head.
type fixInput struct {
	head        string
	ci          []github.Job    // failing CI jobs
	interrupted []github.Job    // interrupted merge-group jobs
	repair      *issue.Attempt  // failed rebase fixer whose edits were discarded
	group       bool            // the jobs ran in the merge queue
	review      *issue.Review   // blocking review of the head, or nil
	asked       bool            // the maintainer asked for changes in a review or a comment
	requested   []github.Review // the reviews that asked, whose text the author reads
	conflict    bool            // the worktree holds a replay of the PR onto the default branch
	conflicted  []string        // paths left after replaying a conflicting PR for its author
}

// waitsOnBlockers reports whether derive holds o's issue on its open blockers. laneEntry
// uses it too, so a pull request that derive holds is never ahead of another in the lane.
func (o observed) waitsOnBlockers() bool {
	if o.ledger.CeilingRemainder() != nil && (o.remainderPart.State == "open" || len(o.blockedBy) > 0) {
		return true
	}
	grant := o.ledger.LastGrant()
	return grant != nil && (grant.Outcome == issue.OutcomeDeferred || grant.Outcome == issue.OutcomeLinked) && len(o.blockedBy) > 0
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
	act := c.deriveNext(o, limits)
	if o.spend.outcome == issues.AtCap {
		switch act.kind {
		case actNone, actRecordHold, actRelease, actOpenPR, actUnblock, actApplyClosure, actApplyRequirement:
			// Respect existing holds and finish delivery and recorded unblock
			// decisions before raising a spend hold.
		case actEscalate:
			if act.statement.Category == issue.CategoryRequirement {
				return act
			}
			return o.spend.hold()
		default:
			return o.spend.hold()
		}
	}
	return c.ceilingAction(o, act, limits)
}

func (c cascade) deriveNext(o observed, limits config.Limits) action {
	o.ledger = o.ledger.WithoutSpentDiagnosis()
	closure, assessment := o.pendingClosure()
	switch {
	case o.issue.State != "open" && (isEpic(o.issue) || !o.unfinishedFiling()):
		return action{kind: actNone, reason: "issue closed"}
	// While any hold label is set, kindling only completes the hold record.
	case o.held() && (!o.ledger.Escalated() || o.needsHoldPR()):
		return action{kind: actRecordHold, reason: "labelled " + labelActionNeeded}
	case o.held():
		return action{kind: actNone, reason: reasonActionNeeded}
	case o.ledger.Escalated():
		return action{kind: actRelease, reason: labelActionNeeded + " removed"}
	case o.pr != nil && o.pr.Merged && o.filingRefused():
		return action{kind: actNone, reason: "filing refused after release: " + o.ledger.Last().Detail}
	case o.closureRefused():
		return action{kind: actNone, reason: "epic split filing refused after release: " + o.ledger.Last().Detail}
	case o.epicSplit != nil && o.epicSplit.Groups == nil && o.epicSplit.Failure == "":
		return action{kind: actAssessEpicSplit, reason: "group a full epic", job: c.jobs.grouping}
	// A parent is never worked, whatever its labels: its sub-issues are the work.
	// An issue that is not an epic is worked whether or not it has sub-issues.
	case isParent(o.issue):
		return parent(o)
	case isEpic(o.issue):
		return action{kind: actNone, reason: "an epic with no sub-issues is never worked"}
	case o.unfinishedFiling():
		return filing(o)
	case o.pr != nil && o.pr.Merged && (o.ledger.CeilingTriage() != nil || o.ledger.PendingCeilingSplit() != nil ||
		closure != nil && (o.spend.outcome == issues.AtCeiling || assessment != nil && assessment.Purpose == issue.PurposeCeilingClosure)):
		if o.spike() {
			return grooming(o)
		}
		return filing(o)
	case o.ledger.PendingCeilingSplit() != nil:
		return action{kind: actUnblock, reason: "apply the recorded ceiling split"}
	case o.ledger.Diagnosed():
		return diagnosed(o)
	case closure != nil && assessment == nil:
		if hold, held := failedRunsHold(o.ledger); held {
			return hold
		}
		return action{kind: actAssessClosure, reason: closure.Triage.Reason, job: c.jobs.closure}
	case assessment != nil && assessment.Outcome == closureStands:
		reason := closure.TriageTarget.Stop + "\n\nThe designer found that the issue still stands. " + assessment.Detail
		return c.triageStep(triageOrder{reason: reason, followClosure: true, final: !triageable(o, limits)})
	case assessment != nil:
		return action{kind: actApplyClosure, reason: assessment.Detail}
	// A merged pull request's issue waits only on a blocker its diagnosis linked.
	case o.pr != nil && o.pr.Merged && len(o.blockedBy) > 0:
		return awaitBlockers(o)
	case o.pr != nil && o.pr.Merged && o.needsBuild != nil:
		return awaitBuild(*o.needsBuild)
	// A merged pull request is filed after the holds, so a hold on it is recorded and
	// respected like any other.
	case o.pr != nil && o.pr.Merged:
		if o.spike() {
			return grooming(o)
		}
		return filing(o)

	}

	last := o.ledger.Last()
	if last != nil && last.Role == config.RoleRequirementJudge && last.Requirement != nil {
		if act, pending := c.requirementNext(o, limits, last); pending {
			return act
		}
	}
	switch {
	case last != nil && last.Outcome == issue.OutcomeRefused:
		// An assessment belongs to the decision it assesses.
		earlier := issue.Ledger{Attempts: o.ledger.Attempts[:o.ledger.LastIndex()]}
		for a := earlier.Last(); a != nil && !a.ClosureFor.IsZero(); a = earlier.Last() {
			earlier.Attempts = earlier.Attempts[:earlier.LastIndex()]
		}
		prior := earlier.Last()
		released := o.releasedPrerequisite()
		if prior != nil && (issue.MechanicalRole(prior.Role) || prior.Outcome == issue.OutcomeReleased &&
			(o.generation >= maxTriageGeneration || released != nil && issue.MechanicalRole(released.Role))) {
			// Resume the ordinary mechanical fallback, or continue after a
			// release where final triage would hand the issue straight back.
			o.namedOpen = nil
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
	case act.kind == actEscalate && act.statement.Cause != issue.CauseHarness && act.statement.Cause != issue.CauseRefused &&
		act.statement.Cause != issue.CauseDelivery && act.statement.Cause != issue.CauseNeed && act.statement.Cause != issue.CauseDesignReview:
		return c.ordinaryTriageStep(o, limits, act.reason)
	case merging && len(o.own) > 0 && o.maintainerApproved:
		// A trusted login approved this change: merge it as any other.
		return act
	case merging && len(o.own) > 0 && o.ready:
		return action{kind: actWait, waitStage: "Needs approval", reason: fmt.Sprintf("PR #%d changes kindling; waiting for the maintainer's approving review", o.pr.Number)}
	case merging && len(o.own) > 0:
		return action{kind: actAskMerge, reason: fmt.Sprintf("PR #%d is ready and changes kindling", o.pr.Number)}
	}
	return act
}

func (o observed) filingRefused() bool {
	last := o.ledger.Last()
	return last != nil && last.Outcome == issue.OutcomeFilingRefused && last.Head == o.pr.Head.SHA
}

// Only applyClosure records a filing refusal with no head. It is terminal
// until the maintainer's hold and release append later ledger entries.
func (o observed) closureRefused() bool {
	last := o.ledger.Last()
	return last != nil && last.Outcome == issue.OutcomeFilingRefused && last.Head == ""
}

// awaitBuild waits instead of raising Action needed, whose label only the
// maintainer can remove: a build that contains the commit ends the wait.
func awaitBuild(need rebuildNeed) action {
	return action{kind: actWait, waitStage: "Waiting for build", reason: fmt.Sprintf("waiting for a kindling build that contains %s, which merged blocker #%d; this build is %s",
		issue.ShortSHA(need.merged), need.blocker, issue.ShortSHA(need.built))}
}

func awaitBlockers(o observed) action {
	return action{kind: actWait, waitOnBlockers: true, reason: "blocked by " + issueRefs(o.blockedBy)}
}

// filing decides an issue whose pull request merged: its drafts are filed and
// the issue closed. A design whose draft record is missing is the
// exception, because closing would drop the work silently.
func filing(o observed) action {
	if o.design() && o.drafts == nil {
		reason := fmt.Sprintf("design PR #%d merged, but the drafts of the designer attempt that wrote it are missing from the store", o.pr.Number)
		return escalation(issue.CauseDrafts, reason, reason)
	}
	return action{kind: actFileDrafts, reason: fmt.Sprintf("PR #%d merged: filing %d drafts", o.pr.Number, len(o.mergedDrafts()))}
}

// authorDrafts returns the drafts in force: a design's, or the follow-ups of any
// other issue.
func (o observed) authorDrafts() []issue.Draft {
	if o.design() {
		if o.drafts == nil {
			return nil
		}
		return o.drafts.Drafts
	}
	return o.followUps
}

// parent decides only from complete, nonempty direct membership.
func parent(o observed) action {
	if o.pendingMembership {
		return action{kind: actWait, reason: "parent: waiting for filing to finish"}
	}
	if len(o.subIssues) == 0 || len(o.subIssues) != o.issue.SubIssues.Total {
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

// triageable reports whether ordinary triage is available: the issue
// is within the generation bound and has triage allowance left.
func triageable(o observed, limits config.Limits) bool {
	return o.ledger.CeilingTriage() == nil && o.ledger.CeilingRemainder() == nil &&
		o.generation < maxTriageGeneration && o.ledger.Triages()-min(o.landedSplits, maxSplitCredits) < limits.Triages
}

// triaged follows the triager's latest attempt: its decision is carried out,
// and a decision for the maintainer, or no decision, is handed over.
func (c cascade) triaged(o observed, limits config.Limits) action {
	last := o.ledger.Last()
	if issue.HarnessFailure(last.Outcome) && ordinaryTriage(*last) {
		if hold, held := failedRunsHold(o.ledger); held {
			return hold
		}
		// The triage is still owed for the reason it was before the failed run.
		i := len(o.ledger.Attempts)
		for i > 0 && (ordinaryTriage(o.ledger.Attempts[i-1]) && issue.HarnessFailure(o.ledger.Attempts[i-1].Outcome) ||
			o.ledger.Attempts[i-1].Class().OperatorStopped) {
			i--
		}
		o.ledger.Attempts = o.ledger.Attempts[:i]
		return c.deriveNext(o, limits)
	}
	if last.Outcome != issue.OutcomeDone || last.Triage == nil {
		reason := "triage did not finish: " + last.Detail
		if last.Purpose == issue.PurposeCeilingTriage {
			return ceilingHold(o, reason)
		}
		if last.Final {
			return c.finalTriageEscalation(o, limits, last, "The final triage did not finish: "+last.Detail)
		}
		return escalation(issue.CauseTriage, reason, c.stopReason(o, limits)+"\n\nTriage did not finish: "+last.Detail)
	}
	t := last.Triage
	if t.Action == issue.TriageMaintainer {
		if last.Purpose == issue.PurposeCeilingTriage {
			act := ceilingHold(o, t.Reason)
			st := maintainerStatement(*act.statement, t)
			act.statement = &st
			return act
		}
		st := maintainerStatement(fixedStatement(issue.CauseTriage, t.Reason), t)
		if strings.TrimSpace(t.Reason) == "" {
			st.Blocks = c.stopReason(o, limits)
		}
		return action{kind: actEscalate, reason: "triaged: " + st.Blocks, statement: &st}
	}
	if last.Final && t.Action != issue.TriageExisting {
		return c.finalTriageEscalation(o, limits, last, fmt.Sprintf("The final triage returned %s, which only the maintainer may follow: %s", t.Action, t.Reason))
	}
	if last.Final && o.ledger.FinalLinks() > maxFinalLinks {
		return c.finalTriageEscalation(o, limits, last, fmt.Sprintf("The final triage returned %s after %d final links: %s", t.Action, maxFinalLinks, t.Reason))
	}
	return action{kind: actUnblock, reason: "triaged: " + t.Reason}
}

// maintainerStatement is st with each part that the decision states replaced by
// the decision's.
func maintainerStatement(st issue.Statement, t *issue.Triage) issue.Statement {
	if strings.TrimSpace(t.Summary) != "" {
		st.Summary = strings.TrimSpace(t.Summary)
	}
	if strings.TrimSpace(t.Why) != "" {
		st.Why = t.Why
	}
	if strings.TrimSpace(t.Do) != "" {
		st.Do = t.Do
	}
	if slices.Contains(statementCategories, t.Category) {
		st.Category = t.Category
	}
	return st
}

func (c cascade) finalTriageEscalation(o observed, limits config.Limits, triage *issue.Attempt, detail string) action {
	var stop string
	if target := triage.TriageTarget; target != nil {
		stop = target.Stop
	}
	if stop == "" {
		stop = c.stopReason(o, limits)
	}
	return escalation(issue.CauseBudget, detail, stop+"\n\n"+detail)
}

// stopReason is why the issue stopped before it was triaged.
func (c cascade) stopReason(o observed, limits config.Limits) string {
	o.ledger = o.ledger.BeforeTriage()
	if last := o.ledger.Last(); last != nil && last.Outcome == issue.OutcomeStuck {
		return last.Detail
	}
	return c.step(o, limits).reason
}

type mergedPrerequisite struct {
	issue  int
	commit string
	inHead bool
}

func (o observed) missingPrerequisite() *mergedPrerequisite {
	for i := range o.prerequisites {
		if !o.prerequisites[i].inHead {
			return &o.prerequisites[i]
		}
	}
	return nil
}

// repeatedFailure is the hold that ends a job whose runs keep failing.
func repeatedFailure(n int, last *issue.Attempt) action {
	reason := fmt.Sprintf("%d attempts in a row failed to run: %s", n, last.Detail)
	if last.Refused {
		return escalation(issue.CauseRefused, reason, reason)
	}
	return escalation(issue.CauseHarness, reason, reason)
}

// failedRunsHold holds a job that the loop asks again after a failed run, once
// the failed runs in a row reach the bound.
func failedRunsHold(l issue.Ledger) (action, bool) {
	n, _ := l.TrailingHarnessFailures()
	if n < issue.MaxHarnessFailures {
		return action{}, false
	}
	return repeatedFailure(n, l.Last()), true
}

// ordinaryTriage reports whether a is a triage that is asked again after a
// failed run. A final triage and the one at the spend ceiling are granted once.
func ordinaryTriage(a issue.Attempt) bool {
	return a.Role == config.RoleTriager && !a.Final && a.Purpose != issue.PurposeCeilingTriage
}

// step is derive before triage: what the issue's own history calls for.
func (c cascade) step(o observed, limits config.Limits) action {
	if last := o.ledger.Last(); last != nil {
		switch {
		case last.Outcome == issue.OutcomeStopped && last.Need != nil:
			n := last.Need
			named := n.NamedIssues(o.issue.Number)
			reason := fmt.Sprintf("the %s stopped (%s): %s", last.Role, n.Kind, n.Summary)
			if n.Kind == issue.NeedPrerequisite && len(named) == 0 {
				reason += " (the need named no prerequisite issue to link)"
			}
			switch {
			case issue.RequirementStop(last):
				return c.requirementRoute(o, limits, last)
			case n.Kind == issue.NeedMaintainer:
				st := maintainerNeedStatement(*n)
				return action{kind: actEscalate, reason: reason, statement: &st}
			case n.Kind == issue.NeedPrerequisite || n.Kind == issue.NeedDesign || n.Kind == issue.NeedSplit ||
				n.Kind == issue.NeedHandover && n.Suggest != "retry":
				blocks := reason + "\n\n" + n.What + "\n\n" + n.Why
				if n.State != "" {
					blocks += "\n\n" + n.State
				}
				if len(named) > 0 {
					blocks += "\n\nThe need names " + issueRefs(named) + "."
				}
				stop := escalation(issue.CauseStopped, reason, blocks)
				if n.Kind == issue.NeedHandover && issue.Authored(*last, o.authorRole()) {
					return c.planFirst(o, limits, stop)
				}
				return stop
			}
		case last.Outcome == issue.OutcomeMet && last.Met != nil && !last.CompletedIssue():
			reason := "the " + last.Role + " found the Done-when met"
			if o.pr == nil {
				return action{kind: actCloseMet, reason: reason}
			}
			reason = fmt.Sprintf("%s while PR #%d is open. %s Refs: %q", reason, o.pr.Number, last.Met.Account, last.Met.Refs)
			return escalation(issue.CauseStopped, reason, reason)
		case last.Outcome == issue.OutcomeMetUnchecked && last.Met != nil:
			reason := fmt.Sprintf("the %s found the Done-when met but kindling could not check it: %s. %s Refs: %q",
				last.Role, last.Met.Unchecked, last.Met.Account, last.Met.Refs)
			return escalation(issue.CauseStopped, reason, reason)
		}
	}
	n, onlyArchRefusals := o.ledger.TrailingHarnessFailures()
	// Incomplete architecture can fall through to correctness review only
	// when there is a pull request eligible for that review.
	skipRefusals := onlyArchRefusals && o.pr != nil && !o.designReview()
	if n >= issue.MaxHarnessFailures && !skipRefusals {
		return repeatedFailure(n, o.ledger.Last())
	}
	if n := o.ledger.TrailingPushFailures(); n >= maxPushFailures {
		reason := fmt.Sprintf("%d pushes failed to deliver a checked head", n)
		for _, a := range slices.Backward(o.ledger.Current()) {
			if a.Class().Is(issue.KindAuthor, issue.KindReviewAttempt, issue.KindJudge, issue.KindMechanical, issue.KindClosureAttempt, issue.KindKindling) && a.Outcome == issue.OutcomePushFailed {
				return escalation(issue.CauseDelivery, reason, a.Detail)
			}
		}
	}

	// A released hold still has open prerequisites. When we cannot wait on
	// their links, this gives triage the reason the issue stopped.
	if len(o.namedOpen) > 0 {
		if len(o.blockedBy) > 0 {
			return awaitBlockers(o)
		}
		reason := "the maintainer released the hold while " + issueRefs(o.namedOpen) + ", which the stop names, remained open"
		return escalation(issue.CauseStopped, reason, reason)
	}

	if o.replan != nil {
		if o.replan.Triage.Action == issue.TriageSplit && len(o.blockedBy) > 0 {
			return awaitBlockers(o)
		}
		if !o.planInForce() {
			return c.plan(o, limits)
		}
		if o.applyingPlan() {
			target := o.replan.TriageTarget
			if o.replan.Triage.PRDisposition == issue.PrKeep {
				if o.pr == nil || o.pr.Number != target.PR {
					return escalation(issue.CauseTriage, "the pull request kept for the replacement plan is no longer open", "The pull request kept for the replacement plan is no longer open.")
				}
			} else if o.pr != nil {
				return escalation(issue.CauseTriage, "a pull request opened before delivery of the replacement plan", "A pull request opened before delivery of the replacement plan.")
			}
			if o.pr == nil {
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
	if o.pr == nil {
		if li := o.ledger.LastAuthor(o.authorRole()); o.branchHead != "" && li != nil && li.Outcome == issue.OutcomeDone && li.Head == o.branchHead {
			return action{kind: actOpenPR, reason: "branch holds a finished attempt"}
		}
		if len(o.blockedBy) > 0 {
			return awaitBlockers(o)
		}
		if last := o.ledger.Last(); last != nil && last.Outcome == issue.OutcomeStopped &&
			last.Need != nil && last.Need.Kind == issue.NeedHandover && issue.Authored(*last, o.authorRole()) {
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

	head := o.pr.Head.SHA
	reviewed := o.review != nil && o.review.Head == head && !o.rereview
	rejected := reviewed && o.review.Verdict != issue.OutcomeApprove
	missing := o.missingPrerequisite()
	failedRepair := o.ci == ciFailure && !o.design() && o.ledger.FailedRebaseRepair(head) != nil
	switch {
	case o.ci == ciFailure && o.ledger.NitDelivery(head) != nil:
		return action{kind: actRestoreNits, reason: "CI failed on nit head " + issue.ShortSHA(head), job: c.jobs.restoreNits, free: true}
	case (rejected || o.rereview || failedRepair) && !o.spike() && missing != nil:
		return c.rebase(o, limits, fmt.Sprintf("incorporate #%d, which merged as %s, before continuing repair", missing.issue, missing.commit))
	case o.conflict && !rejected && !o.rereview:
		// A pending recovery review or the author's answer to a rejection
		// belongs on the reviewed head, before a resolver can rewrite it.
		return c.rebase(o, limits, fmt.Sprintf("PR #%d conflicts with its base", o.pr.Number))
	case o.ci == ciFailure && o.behind && !rejected && !o.rereview && !failedRepair:
		// The old base may have caused the failure. For a rejected head,
		// ciFix decides whether the author needs a rebase before retrying.
		// A pending recovery review must precede the rebase.
		// A rebase that already failed its repair goes to the author.
		return c.rebase(o, limits, fmt.Sprintf("CI failed on %s, which is behind the default branch", issue.ShortSHA(head)))
	case o.ci == ciFailure && !o.rereview:
		// Fixing CI would change the head before its owed recovery review.
		return c.ciFix(o, limits, head, o.ciFailed, false, "CI failed on "+issue.ShortSHA(head))
	case len(o.groupFailed) > 0 || o.groupOwnCause:
		return c.ciFix(o, limits, head, o.groupFailed, true, "the merge group of "+issue.ShortSHA(head)+" failed")
	case len(o.groupInterrupted) > 0:
		return action{kind: actRecordInterruption, reason: "the merge group of " + issue.ShortSHA(head) + " was interrupted"}
	case o.ci == ciPending:
		return action{kind: actWait, waitStage: "Running CI", reason: "CI running on " + issue.ShortSHA(head)}
	case o.mergeQueue.Queued:
		return action{kind: actWait, waitStage: "Queued", reason: fmt.Sprintf("PR #%d is in the merge queue", o.pr.Number)}
	case o.asked:
		reason := "the maintainer asked for changes"
		fix := &fixInput{head: head, asked: true, requested: o.requested}
		if o.design() && rejected {
			fix.review = o.review
			return c.fixReview(o, limits, fix, reason)
		}
		if o.ledger.RebasedTo(head) {
			// A maintainer request can still be active after the rebase
			// that carried these findings forward.
			fix.review = o.rejectionOn(head)
		}
		return c.implementOrRebase(o, limits, fix, reason)
	// A cheap check that the rebase kept the change replaces a full review.
	case !reviewed && o.carriesRebasedReview(head):
		return action{kind: actRecheck, reason: fmt.Sprintf("head %s rebases reviewed %s", issue.ShortSHA(head), issue.ShortSHA(o.review.Head)), job: c.jobs.recheck}
	}
	if !o.designReview() {
		if act := c.architectureStep(o, head); act.kind != actNone {
			return act
		}
	}
	switch {
	case !o.designReview() && !reviewed && o.risk.unjudged:
		return action{kind: actJudgeRisk, reason: "judge the risk of " + issue.ShortSHA(head), job: c.jobs.risk}
	case !reviewed:
		return action{kind: actReview, reason: "head " + issue.ShortSHA(head) + " not reviewed", job: c.jobs.review}
	case rejected:
		return c.fixReview(o, limits, &fixInput{head: head, review: o.review}, "review asked for changes")
	case o.ci != ciSuccess:
		// No runs yet is not a pass: right after a push, Actions has not
		// registered the head's runs.
		return action{kind: actWait, waitStage: "Waiting for CI", reason: "approved; waiting for CI to report on " + issue.ShortSHA(head)}
	case o.behind && !o.queueConfigured:
		// Failed heads that are behind rebase above. For a green head,
		// rebasing lets CI check exactly what the merge will produce. Only
		// the lane's head rebases, or every merge sends all the others to CI
		// at once.
		if o.laneUnsettled {
			return action{kind: actWait, waitStage: "Waiting to merge", reason: fmt.Sprintf("PR #%d is behind the default branch; waiting until kindling has seen every issue once since it started, so the merge order is complete", o.pr.Number)}
		}
		if o.laneAhead != 0 {
			return action{kind: actWait, waitStage: "Waiting to merge", reason: fmt.Sprintf("PR #%d is behind the default branch; waiting for PR #%d, ahead of it in the merge order", o.pr.Number, o.laneAhead)}
		}
		return c.rebase(o, limits, fmt.Sprintf("PR #%d is behind the default branch", o.pr.Number))
	case reviewed && o.review.Nits.Status == issue.NitPending:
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
	return o.authorRole() == config.RoleImplementer && o.pr == nil && !o.planInForce() && !o.noPlan
}

// planFirst sends the stop of an implementer issue that has never had a plan
// to one plan instead of triage. Once that plan is recorded the issue has had
// one, so this applies at most once; a plan in flight is a replan, which step
// serves before any stop. A planner that has spent its own attempts
// leaves the stop to triage.
func (c cascade) planFirst(o observed, limits config.Limits, stop action) action {
	planner := config.RolePlanner
	if stop.kind != actEscalate || o.authorRole() != config.RoleImplementer || o.replan != nil || o.plan != nil || o.ledger.LastPlanned() != nil ||
		o.ledger.SpentAttempts(planner) >= attemptAllowance(o.ledger, planner, limits.Attempts, o.blockedBy) {
		return stop
	}
	return action{kind: actPlanStop, reason: stop.reason}
}

// planInForce reports whether the latest plan is the one the ledger's last
// planner entry wrote. The plan is recorded after its entry, so an entry
// without its plan means the planner must write it again.
// Earlier ledgers recorded the planner as the architect, which counts.
func (o observed) planInForce() bool {
	if o.plan == nil || o.ledger.SupersededPlan(o.plan) {
		return false
	}
	if o.replan != nil {
		// observe only supplies the plan named by the ledger after a replan.
		return true
	}
	planned := o.ledger.LastPlanned()
	return planned == nil || o.plan.Started.Equal(planned.Started)
}

// planScope identifies the replacement plan for deliveries and reviews. Older
// records have a zero scope and remain usable on issues without a replan.
func (o observed) planScope() time.Time {
	if o.replan != nil && o.plan != nil {
		return o.plan.Started
	}
	return time.Time{}
}

func (o observed) applyingPlan() bool {
	return o.replan != nil && o.ledger.PlanApplication(o.planScope()) == nil
}

// pendingKeptUpdate recovers the PR edit if the checked author delivery
// reached the ledger before the PR displayed its new scope.
func (o observed) pendingKeptUpdate() *issue.Attempt {
	if o.replan == nil || o.pr == nil || o.replan.TriageTarget == nil || o.replan.TriageTarget.PR != o.pr.Number {
		return nil
	}
	a := o.ledger.PlanApplication(o.planScope())
	if a == nil || a.KeptPRSummary == nil || a.Head != o.pr.Head.SHA {
		return nil
	}
	if a.KeptPRTitle != "" && a.KeptPRTitle != o.pr.Title ||
		strings.TrimSpace(o.pr.Body) != strings.TrimSpace(deliveryPRBody(o.issue.Number, *a.KeptPRSummary)) {
		return a
	}
	return nil
}

func (c cascade) plan(o observed, limits config.Limits) action {
	if n := o.ledger.SpentAttempts(config.RolePlanner); n >= attemptAllowance(o.ledger, config.RolePlanner, limits.Attempts, o.blockedBy) && !o.replacesRole(config.RolePlanner) {
		reason := fmt.Sprintf("%d planner attempts; none produced a plan", n)
		return escalation(issue.CauseBudget, reason, reason)
	}
	if o.pr == nil && o.replan == nil {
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
func (c cascade) fixReview(o observed, limits config.Limits, fix *fixInput, reason string) action {
	count, latest := o.ledger.Rejections(o.planScope(), o.authorRole())
	switch {
	case latest == issue.OutcomeDesign && !o.design():
		reason := "the reviews did not converge: the latest asks for a design"
		return c.planFirst(o, limits, escalation(issue.CauseBudget, reason, reason))
	case count >= limits.ReviewRounds:
		reason := fmt.Sprintf("the reviews did not converge: %d asked for changes", count)
		if o.design() {
			return escalation(issue.CauseDesignReview, reason, reason)
		}
		return c.planFirst(o, limits, escalation(issue.CauseBudget, reason, reason))
	}
	return c.implementOrRebase(o, limits, fix, reason)
}

// Check the author's allowance before substituting a rebase for a retry.
func (c cascade) implementOrRebase(o observed, limits config.Limits, fix *fixInput, reason string) action {
	act := c.implement(o, limits, fix, reason)
	if act.kind == actImplement && o.shouldRebaseAfterCheckFailure(fix.head) {
		return c.rebase(o, limits, fmt.Sprintf("the last author attempt ended on failing checks and %s is behind the default branch", issue.ShortSHA(fix.head)))
	}
	return act
}

func (o observed) shouldRebaseAfterCheckFailure(head string) bool {
	if !o.behind || o.spike() || o.rejectionOn(head) == nil {
		return false
	}
	if job := o.suspended; job != nil && job.Kind == actImplement.String() && job.Expected == head {
		return false
	}
	_, grants := o.ledger.CeilingFault()
	if started, _, _ := recoveryResult(grants); started {
		return false
	}
	return o.ledger.AuthorEndedAfterFailedCheck(head, o.authorRole())
}

// rebase first leaves a conflict to the resolver, which costs no author
// attempt. A conflict it could not resolve goes to the author, so that rebase
// counts against the author's attempts.
func (c cascade) rebase(o observed, limits config.Limits, reason string) action {
	if !o.ledger.ResolverGaveUp(o.pr.Head.SHA) {
		return c.rebaseStep(reason, false)
	}
	reason += "; the resolver could not resolve it"
	if n := o.ledger.SpentAttempts(o.authorRole()); n >= attemptAllowance(o.ledger, o.authorRole(), limits.Attempts, o.blockedBy) && !o.replacesRole(o.authorRole()) {
		reason = fmt.Sprintf("%s after %d %s attempts", reason, n, o.authorRole())
		return c.authorExhausted(o, limits, reason)
	}
	return c.rebaseStep(reason, true)
}

func issueRefs(ns []int) string {
	refs := make([]string, len(ns))
	for i, n := range ns {
		refs[i] = fmt.Sprintf("#%d", n)
	}
	return strings.Join(refs, ", ")
}

func (c cascade) implement(o observed, limits config.Limits, fix *fixInput, reason string) action {
	if n := o.ledger.SpentAttempts(o.authorRole()); n >= attemptAllowance(o.ledger, o.authorRole(), limits.Attempts, o.blockedBy) && !o.replacesRole(o.authorRole()) {
		reason = fmt.Sprintf("%d %s attempts", n, o.authorRole())
		if last := issue.LastAuthorIn(o.ledger.SinceRelease(), o.authorRole()); last != nil {
			reason += "; the last ended " + last.Outcome
		}
		return c.authorExhausted(o, limits, reason)
	}
	return c.implementStep(reason, fix, false)
}

func (c cascade) authorExhausted(o observed, limits config.Limits, reason string) action {
	if o.design() && o.pr != nil && o.rejectionOn(o.pr.Head.SHA) != nil {
		return escalation(issue.CauseDesignReview, reason, reason)
	}
	return c.planFirst(o, limits, escalation(issue.CauseBudget, reason, reason))
}

// chooseAuthor picks the profile for the next attempt of the authoring role and
// the session to resume, if any. Each unfinished attempt steps up once, with
// one timeout grace per profile. A fix round after a successful attempt resumes
// that attempt's session when its harness can, so its cache is still warm.
func chooseAuthor(l issue.Ledger, role string, profiles []string, canResume func(profile string) bool) (profile, resume string) {
	cur := l.Current()
	var last *issue.Attempt
	start := 0
	for i := len(cur) - 1; i >= 0; i-- {
		a := &cur[i]
		if !issue.Authored(*a, role) {
			continue
		}
		if last == nil {
			last = a
		}
		if a.Outcome == issue.OutcomeDone {
			start = i + 1
			break
		}
	}

	steps := 0
	timedOut := make(map[string]bool)
	for _, a := range cur[start:] {
		if !issue.Authored(a, role) || a.Class().OperatorStopped {
			continue
		}
		if a.Outcome == issue.OutcomeTimeout && !timedOut[a.Profile] {
			timedOut[a.Profile] = true
			continue
		}
		steps++
	}
	profile = profiles[min(steps, len(profiles)-1)]
	if last != nil && last.Outcome == issue.OutcomeDone && last.Profile == profile && last.Session != "" && canResume(profile) {
		resume = last.Session
	}
	return profile, resume
}

// escalate picks a role's profile: one step along its list for each attempt
// of the role in a row, since its allowance was last granted, that gave no result.
func escalate(l issue.Ledger, role string, profiles []string, misses int) string {
	cur := l.Current()
	failures := 0
	for i := len(cur) - 1; i >= 0; i-- {
		if cur[i].Role != role || !cur[i].Class().Active(issue.KindAuthor, issue.KindReviewAttempt, issue.KindJudge, issue.KindMechanical, issue.KindClosureAttempt, issue.KindKindling) {
			continue
		}
		if !issue.HarnessFailure(cur[i].Outcome) {
			break
		}
		failures++
	}
	return profiles[min(failures+misses, len(profiles)-1)]
}

func (c cascade) ciFix(o observed, limits config.Limits, head string, jobs []github.Job, group bool, reason string) action {
	fix := &fixInput{head: head, ci: jobs, group: group, asked: o.asked, requested: o.requested, review: o.rejectionOn(head)}
	if group {
		fix.interrupted = o.groupInterrupted
	}
	if o.design() {
		if fix.review != nil {
			return c.fixReview(o, limits, fix, reason)
		}
		if !group {
			reason = "CI failed on design head " + issue.ShortSHA(head)
		}
		return c.fixChecks(o, limits, fix, reason)
	}
	if !group {
		fix.repair = o.ledger.FailedRebaseRepair(head)
	}
	return c.implementOrRebase(o, limits, fix, reason)
}

func (o observed) rejectionOn(head string) *issue.Review {
	if !o.rereview && o.review != nil && o.review.Verdict != issue.OutcomeApprove &&
		(o.review.Head == head || o.ledger.RewriteOf(head, o.review.Head)) {
		return o.review
	}
	return nil
}

// fixChecks sends a design head that fails CI without outstanding findings to
// the fixer. A failure the fixer already left unfixed on this head, or too many
// fixer attempts, goes to the maintainer.
func (c cascade) fixChecks(o observed, limits config.Limits, fix *fixInput, reason string) action {
	head := fix.head
	if n := o.ledger.CurrentAttempts(config.RoleFixer); (n >= limits.Attempts || o.ledger.FixerFailed(head)) && !o.replacesRole(config.RoleFixer) {
		reason := fmt.Sprintf("CI still fails on %s after %d fixer attempts", issue.ShortSHA(head), n)
		return escalation(issue.CauseBudget, reason, reason)
	}
	return c.fixStep(reason, *fix)
}

// mergedDrafts returns the drafts filed when the pull request merged: a
// design's, or the author and review follow-ups that apply to the merged head.
func (o observed) mergedDrafts() []issue.Draft {
	if o.design() {
		return o.authorDrafts()
	}
	return issue.JoinDrafts(o.followUps, reviewFollowUps(o), o.archFollowUps)
}

func (o observed) scoutRan(head, trigger string) bool {
	return slices.ContainsFunc(o.ledger.Attempts, func(a issue.Attempt) bool {
		return a.Role == config.RoleScout && a.Outcome == issue.OutcomeDone && a.Head == head && a.Trigger == trigger
	})
}

// Compare ledger order because wall-clock times can move back between runs.
func (o observed) archFollowsScout() bool {
	for i := len(o.ledger.Attempts) - 1; i >= 0; i-- {
		a := o.ledger.Attempts[i]
		if a.Role == config.RoleArchitecture && a.Started.Equal(o.arch.Started) && a.Head == o.arch.Head && a.Outcome == o.arch.Outcome {
			return true
		}
		if a.Role == config.RoleScout && a.Started.Equal(o.scout.Started) && a.Head == o.scout.Head && a.Trigger == o.scout.Trigger {
			return false
		}
	}
	return o.arch.Started.After(o.scout.Started)
}

func (o observed) sizeGated(head string) bool {
	return o.rerunLines > 0 && o.latestJudged != nil && o.latestJudged.PR == o.pr.Number &&
		!o.ledger.KeptChange(head, o.latestJudged.Head)
}

func (c cascade) architectureStep(o observed, head string) action {
	// The carried approval also settles scouting for the nit edit, even
	// when the approved head had too little code to trigger a scout.
	if o.review != nil && o.review.Head == head && o.review.Nits.Status == issue.NitMade && len(o.spreadHead.Candidates) == 0 {
		return action{}
	}
	if o.sizeGated(head) && o.prLines < o.rerunLines && !o.structureFinding() {
		return action{}
	}
	if o.ledger.IncompleteArchitecture(head, o.planScope()) != nil {
		// Exhausting the scout's repair budget does not settle independent
		// repeated-edit evidence.
		if len(o.spreadHead.Candidates) > 0 {
			return action{kind: actArchReview, reason: "judge repeated edits on " + issue.ShortSHA(head), job: c.jobs.archReview}
		}
		return action{}
	}
	scout := func(trigger, line string) action {
		return action{kind: actScout, reason: "scout " + issue.ShortSHA(head) + " for similar code", job: c.jobs.scout.with(scoutOrder{trigger: trigger, line: line})}
	}
	archOnHead := o.arch != nil && o.ledger.KeptChange(head, o.arch.Head)
	spreadSettledOnHead := archOnHead && len(o.arch.SpreadCandidates) > 0 && o.arch.Outcome != issue.OutcomeMore
	if o.addedSince >= max(o.minAdded, 1) && !spreadSettledOnHead {
		return scout(issue.ScoutAdded, "")
	}
	archFollowsScout := o.arch != nil && (o.scout == nil || o.archFollowsScout())
	if archFollowsScout && o.arch.Outcome == issue.OutcomeMore && (archOnHead || o.scoutNeedsReplacement || o.scoutReport != nil) && !o.scoutRan(head, issue.ScoutMore) {
		return scout(issue.ScoutMore, o.arch.Detail)
	}
	if o.scout != nil && !archFollowsScout {
		if o.scoutReport == nil && o.scoutNeedsReplacement {
			return scout(issue.ScoutUnrecorded, "")
		}
		if o.scoutReport != nil && len(o.scoutReport.Candidates) > 0 {
			return action{kind: actArchReview, reason: "judge the scout's candidates on " + issue.ShortSHA(head), job: c.jobs.archReview}
		}
	}
	if len(o.spreadHead.Candidates) > 0 {
		return action{kind: actArchReview, reason: "judge repeated edits on " + issue.ShortSHA(head), job: c.jobs.archReview}
	}
	return action{}
}

func (o observed) structureFinding() bool {
	return o.review != nil && slices.ContainsFunc(o.review.Findings, func(f issue.Finding) bool {
		return f.Verified != nil && f.Verified.Question == reviewpolicy.QuestionStructure
	})
}

// replaceNote tells o's author how its result relates to the drafts in force.
func (o observed) replaceNote() string {
	if o.authorRole() == config.RoleImplementer {
		return replaceFollowUpsNote
	}
	return replaceDraftsNote
}
