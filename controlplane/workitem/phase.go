// Package workitem reconciles admitted issues and their pull requests.
package workitem

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type Phase string

const (
	Grooming       Phase = "grooming"
	Done           Phase = controlplane.WorkItemDone
	WaitMaintainer Phase = controlplane.WorkItemWaitMaintainer
	AtWork         Phase = "at-work"
	WaitAnswer     Phase = "wait-answer"
	ApplyReplan    Phase = "apply-replan"
	WaitBlockers   Phase = "wait-blockers"
	ToPlan         Phase = "to-plan"
	ToImplement    Phase = "to-implement"
	Queued         Phase = "queued"
	SettleRemoval  Phase = "settle-removal"
	ToTriage       Phase = "to-triage"
	ToFix          Phase = "to-fix"
	ReadyToMerge   Phase = "ready-to-merge"
	MakeNits       Phase = "make-nits"
	WaitChecks     Phase = "wait-checks"
	Ready          Phase = "ready"
)

const (
	planner     = "planner"
	implementer = "implementer"
	debugger    = "debugger"
	triager     = "triager"
	// investigator authors a spike's report in place of the planner and implementer.
	investigator = "investigator"
)

const (
	removalFixRule = 12
	fixRule        = 15
)

type PRFact struct {
	Number              int
	Base, BaseOID, Head string
	AuthorID            int64
	Merged, Closed      bool
	MergedAt            time.Time
	UserFacing          bool
}

func (pr PRFact) comparisonBase() string {
	return github.ComparisonBase(pr.Base, pr.BaseOID)
}

type Replan struct {
	Active, PlanRecorded, Delivered bool
	PlanGeneration                  int64
}

type Removal struct {
	Unsettled, Judged, Real, Handover bool
}

// issueFacts is the issue's contribution to routing, before PR and store facts.
type issueFacts struct {
	kind                                           string
	closed, actionNeeded, noPlan, userFacing, risk bool
}

// Facts is one WorkItem's snapshot. Head-specific facts apply to PR.Head.
type Facts struct {
	IssueClosed, ReopenedAfterMerge bool
	P0                              bool
	IssueUserFacing                 bool
	issueNumber                     int
	issue                           issueFacts
	confirmedIssue                  *github.Issue
	priorityLabels                  priorityLabelChanges
	// Spike reports that the issue's configured kind labels make it a spike.
	Spike                    bool
	designReport             bool
	StaleReport              bool
	investigation            *mergedReport
	groomHolds               []decisions.HoldView
	otherHold                bool
	PR                       *PRFact
	Hold, Unanswered         bool
	Attempts                 []controlplane.AttemptRecord
	counterResets            []controlplane.CounterReset
	Plans                    []Plan
	Reviews                  []Review // Direct reviews, used for review history and round limits.
	reviewRows               []Review // Includes carries so the same snapshot can resolve the replaced head.
	triageDecisions          []triageDecision
	prerequisites            *prerequisiteRound
	filingOrigin             filing.IssueOrigin
	triageLimit              int
	priorMergedPRs           []int
	releasedStops            []string
	activeStopHolds          []string
	raisedStopHolds          []string
	lastRelease              time.Time
	activeHold               bool
	sourceFilingHold         bool
	manualHold               string
	manualRelease            time.Time
	journeyRequestGeneration int64
	risk                     riskMarks
	headRisk                 *headRisk

	UnackedResult, ReplanPending, SplitBlocked bool
	DependencyWaiting                          bool
	prerequisiteWaiting                        bool
	dependencyPendingOnly                      bool
	Replan                                     Replan
	Queued                                     bool
	Removal                                    Removal
	JourneyFix                                 bool
	NoPlan                                     bool
	ChecksFailed, ChecksPassed, JudgedFlake    bool
	GateErrorRepeated                          bool
	NitHead                                    bool
	CarriedReview                              *Review
	ReviewRounds                               int
}

func (f Facts) pendingTriage() *triageDecision {
	return pendingTriage(f.triageDecisions, f.IssueClosed)
}

// Compute returns the first matching phase and its rule number from the Phase
// section of the control-plane design.
func Compute(f Facts) (Phase, int) {
	if f.pendingTriage() != nil {
		if f.Hold {
			return WaitMaintainer, 2
		}
		return ToTriage, 7
	}
	latest := f.latestAuthor()
	stop := f.stoppedWork(latest)
	waiting := f.DependencyWaiting || f.prerequisiteWaiting
	switch {
	case f.IssueClosed:
		return Done, 1
	case f.Hold:
		return WaitMaintainer, 2
	case f.Spike && f.PR != nil && f.PR.Merged && !f.ReopenedAfterMerge && !f.StaleReport:
		return Grooming, 3
	case f.PR != nil && f.PR.Merged && !f.ReopenedAfterMerge && !f.Spike:
		return Done, 3
	case f.PR != nil && f.PR.Merged && stop.phase == "":
		if waiting {
			return WaitBlockers, 3
		}
		return Ready, 3
	case f.PR != nil && f.PR.Closed && stop.phase == "":
		if waiting {
			return WaitBlockers, 4
		}
		return Ready, 4
	case f.UnackedResult || slices.ContainsFunc(f.Attempts, func(a controlplane.AttemptRecord) bool {
		return a.Role != journeyRunner && !judgesJourney(a) && a.JourneyRequestGeneration == 0 && busy(a)
	}):
		return AtWork, 5
	case f.Unanswered:
		return WaitAnswer, 6
	case f.ReplanPending:
		return ApplyReplan, 7
	case len(stop.linkPrerequisites) != 0:
		return ToTriage, 7
	case f.SplitBlocked || waiting:
		return WaitBlockers, 8
	case stop.phase != "":
		return stop.phase, 9
	case f.Replan.Active && !f.Replan.PlanRecorded:
		return ToPlan, 10
	case f.Replan.Active && !f.Replan.Delivered || f.needsFirstAuthor(latest):
		return ToImplement, 10
	case f.Queued:
		return Queued, 11
	case (f.Removal.Judged && f.Removal.Real || f.Removal.Handover) && !f.NitHead:
		return ToFix, 12
	case f.Removal.Unsettled:
		return SettleRemoval, 12
	}

	currentPlan, _ := f.planCycle()
	rs := f.reviewStop()
	rv := f.verdictReview()
	verdict := rv.Verdict
	switch {
	case f.PR == nil && !currentPlan && !f.NoPlan:
		return ToPlan, 13
	case rs.phase != "":
		return rs.phase, 14
	case f.JourneyFix || !f.NitHead && (verdict == review.Changes || f.triagedStopNeedsFix(rv, latest) || f.ChecksFailed && !f.JudgedFlake):
		return ToFix, fixRule
	case verdict == review.Approve && f.ChecksPassed:
		if f.nitsSettled() {
			return ReadyToMerge, 16
		}
		return MakeNits, 16
	case f.PR != nil:
		return WaitChecks, 17
	case currentPlan:
		return ToImplement, 18
	case f.risky():
		return ToPlan, 18
	default:
		return Ready, 18
	}
}

// triagedStopNeedsFix resumes the author under rule 15 once linking or triage
// has settled the stop. A retry counts when completed. A decision that links
// prerequisites also counts when a refusal superseded it, so work can resume.
// It must name the design review in force or, on an open pull request
// with no approval, the latest applied author stop, so a newer author attempt
// ends the condition.
func (f Facts) triagedStopNeedsFix(rv Review, latest controlplane.AttemptRecord) bool {
	reviewCause := (workStop{review: rv}).cause()
	openPR := f.PR != nil && !f.PR.Closed && !f.PR.Merged
	fixAuthor := openPR && rv.Verdict != review.Approve && latest.ID != "" && latest.Role != planner
	if round := f.prerequisites; fixAuthor && round.matches(latest.ID) &&
		(round.Linked || round.Refusal != "" && f.prerequisiteHoldReleased(latest.ID)) {
		return true
	}
	return slices.ContainsFunc(f.triageDecisions, func(d triageDecision) bool {
		if d.Input == nil || d.JourneyRequestGeneration != 0 {
			return false
		}
		choice, err := d.choice()
		if err != nil {
			return false
		}
		designStop := rv.Verdict == review.Design && d.Input.Stop == reviewCause
		if choice.Action == "retry" {
			return d.Progress.Completed && !d.Progress.Superseded && designStop
		}
		if choice.linksPrerequisites() {
			matchesAuthor := fixAuthor && d.Input.Stop == latest.ID
			return (d.Progress.Completed || d.Progress.Superseded && d.Progress.Refusal != "") && (designStop || matchesAuthor)
		}
		return false
	})
}

func (f Facts) risky() bool {
	// Historical facts may have an earlier plan in force.
	return f.risk.risky(f.Plans)
}

func (f Facts) reviewerRole() string {
	switch {
	case f.Spike:
		return spikeReviewer
	case f.risky():
		return riskyReviewer
	default:
		return reviewer
	}
}

func (f Facts) planCycle() (current bool, cycle int64) {
	plan := latestPlan(f.Plans)
	current = plan.Generation != 0 &&
		(f.PR == nil && plan.Head == "" || f.PR != nil && plan.Head == f.PR.Head)
	cycle = plan.Generation
	if f.Replan.Active && f.Replan.PlanGeneration != 0 {
		current = true
		cycle = f.Replan.PlanGeneration
	}
	return current, cycle
}

func latestPlan(plans []Plan) Plan {
	var latest Plan
	for _, plan := range plans {
		if plan.Generation > latest.Generation {
			latest = plan
		}
	}
	return latest
}

func busy(a controlplane.AttemptRecord) bool {
	return a.State == measures.StateOpen || a.State == measures.StateEnded
}

func (f Facts) reviewLimitReached(planGeneration int64) (Review, bool) {
	count, last := rejectionCount(f.Reviews, f.Attempts, max(planGeneration, f.resetThrough(math.MaxInt64)), f.Spike)
	return last, count > 0 && count >= f.ReviewRounds
}

func (f Facts) verdict() review.Verdict {
	return f.verdictReview().Verdict
}

func (f *Facts) setReviews(rows []Review) {
	f.reviewRows = rows
	f.Reviews, f.CarriedReview = nil, nil
	latest := latestPlan(f.Plans).Generation
	for i := range rows {
		r := &rows[i]
		if r.CarriedFrom == 0 {
			f.Reviews = append(f.Reviews, *r)
		} else if f.PR != nil && r.PR == f.PR.Number && r.Head == f.PR.Head && r.Generation > latest {
			f.CarriedReview = r
			latest = r.Generation
		}
	}
}

func (f Facts) verdictReview() Review {
	if f.PR == nil {
		return Review{}
	}
	var current Review
	plan := latestPlan(f.Plans).Generation
	for _, r := range f.Reviews {
		if r.PR != 0 && (r.PR != f.PR.Number || r.Generation <= plan) {
			continue
		}
		if r.Head == f.PR.Head && r.Generation > current.Generation {
			current = r
		}
	}
	// A direct review supersedes a carried one even if its class no longer covers the head.
	if current.Generation == 0 && f.CarriedReview != nil {
		current = *f.CarriedReview
	}
	role := f.reviewerRole()
	if current.Spike != (role == spikeReviewer) || current.Risky != (role == riskyReviewer) {
		return Review{}
	}
	return current
}

// nitsSettled checks the approval in force. A carry with a missing source is
// unsettled.
func (f Facts) nitsSettled() bool {
	rv := f.verdictReview()
	if rv.Verdict != review.Approve {
		return false
	}
	source, ok := directReview(f.Reviews, rv)
	return ok && !slices.Contains(source.Dispositions, review.Nit)
}

// directReview returns the review itself or the direct review it carries
// on the same pull request.
func directReview(rounds []Review, rv Review) (Review, bool) {
	if rv.CarriedFrom == 0 {
		return rv, true
	}
	for _, source := range rounds {
		if source.PR == rv.PR && source.Generation == rv.CarriedFrom && source.CarriedFrom == 0 {
			return source, true
		}
	}
	return Review{}, false
}

func rejectionCount(reviews []Review, attempts []controlplane.AttemptRecord, planGeneration int64, spike bool) (count int, last Review) {
	for _, r := range slices.SortedFunc(slices.Values(reviews), func(a, b Review) int {
		return cmp.Compare(a.Generation, b.Generation)
	}) {
		if r.Spike != spike || r.Verdict != review.Changes || r.Generation <= planGeneration {
			continue
		}
		if count == 0 || slices.ContainsFunc(attempts, func(a controlplane.AttemptRecord) bool {
			return a.Generation > last.Generation && a.Generation < r.Generation &&
				(a.Role == implementer || a.Role == debugger || a.Role == investigator)
		}) {
			count++
			last = r
		}
	}
	return count, last
}
