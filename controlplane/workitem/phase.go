// Package workitem reconciles admitted issues and their pull requests.
package workitem

import (
	"cmp"
	"slices"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type Phase string

const (
	Done           Phase = controlplane.WorkItemDone
	WaitMaintainer Phase = "wait-maintainer"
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
)

type PRFact struct {
	Number              int
	Base, BaseOID, Head string
	AuthorID            int64
	Merged, Closed      bool
	UserFacing          bool
}

type Replan struct {
	Active, PlanRecorded, Delivered bool
	PlanGeneration                  int64
}

type Removal struct {
	Unsettled, Judged, Real, Handover bool
}

// Facts is one WorkItem's snapshot. Head-specific facts apply to PR.Head.
type Facts struct {
	IssueClosed, ReopenedAfterMerge bool
	P0                              bool
	IssueUserFacing                 bool
	PR                              *PRFact
	Hold, Unanswered                bool
	Attempts                        []controlplane.AttemptRecord
	Plans                           []Plan
	Reviews                         []Review

	UnackedResult, ReplanPending, SplitBlocked bool
	Replan                                     Replan
	Queued                                     bool
	Removal                                    Removal
	DesignerDrafted, Risky                     bool
	ChecksFailed, ChecksPassed, JudgedFlake    bool
	NitHead, OwnPaths, MaintainerApproved      bool
	NitsSettled                                bool
	CarriedReview                              *Review
	ReviewRounds                               int
}

// Compute returns the first matching phase and its rule number from the Phase
// section of the control-plane design.
func Compute(f Facts) (Phase, int) {
	switch {
	case f.IssueClosed:
		return Done, 1
	case f.Hold:
		return WaitMaintainer, 2
	case f.PR != nil && f.PR.Merged:
		if f.ReopenedAfterMerge {
			return Ready, 3
		}
		return Done, 3
	case f.PR != nil && f.PR.Closed:
		return Ready, 4
	case f.UnackedResult || slices.ContainsFunc(f.Attempts, busy):
		return AtWork, 5
	case f.Unanswered:
		return WaitAnswer, 6
	case f.ReplanPending:
		return ApplyReplan, 7
	case f.SplitBlocked:
		return WaitBlockers, 8
	case f.Replan.Active && !f.Replan.PlanRecorded:
		return ToPlan, 9
	case f.Replan.Active && !f.Replan.Delivered:
		return ToImplement, 9
	case f.Queued:
		return Queued, 10
	case (f.Removal.Judged && f.Removal.Real || f.Removal.Handover) && !f.NitHead:
		return ToFix, 11
	case f.Removal.Unsettled:
		return SettleRemoval, 11
	}

	plan := latestPlan(f.Plans)
	currentPlan := plan.Generation != 0 &&
		(f.PR == nil && plan.Head == "" || f.PR != nil && plan.Head == f.PR.Head)
	planCycle := plan.Generation
	if f.Replan.Active && f.Replan.PlanGeneration != 0 {
		currentPlan = true
		planCycle = f.Replan.PlanGeneration
	}
	verdict := f.verdict()
	switch {
	case f.PR == nil && !currentPlan && !f.DesignerDrafted:
		return ToPlan, 12
	case verdict == review.Design || f.reviewLimitReached(planCycle):
		return ToTriage, 13
	case !f.NitHead && (verdict == review.Changes || f.ChecksFailed && !f.JudgedFlake):
		return ToFix, 14
	case verdict == review.Approve && f.ChecksPassed && (!f.OwnPaths || f.MaintainerApproved):
		if f.NitsSettled {
			return ReadyToMerge, 15
		}
		return MakeNits, 15
	case f.PR != nil:
		return WaitChecks, 16
	case currentPlan:
		return ToImplement, 17
	case f.Risky:
		return ToPlan, 17
	default:
		return Ready, 17
	}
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

func (f Facts) reviewLimitReached(planGeneration int64) bool {
	count := rejectionCount(f.Reviews, f.Attempts, planGeneration)
	return count > 0 && count >= f.ReviewRounds
}

func (f Facts) verdict() review.Verdict {
	if f.PR == nil {
		return ""
	}
	var current Review
	for _, r := range f.Reviews {
		if r.Head == f.PR.Head && r.Generation > current.Generation {
			current = r
		}
	}
	if current.Generation != 0 {
		return current.Verdict
	}
	if f.CarriedReview != nil {
		return f.CarriedReview.Verdict
	}
	return ""
}

func rejectionCount(reviews []Review, attempts []controlplane.AttemptRecord, planGeneration int64) int {
	count := 0
	var previous int64
	for _, r := range slices.SortedFunc(slices.Values(reviews), func(a, b Review) int {
		return cmp.Compare(a.Generation, b.Generation)
	}) {
		if r.Verdict != review.Changes || r.Generation <= planGeneration {
			continue
		}
		if count == 0 || slices.ContainsFunc(attempts, func(a controlplane.AttemptRecord) bool {
			return a.Generation > previous && a.Generation < r.Generation &&
				(a.Role == implementer || a.Role == debugger)
		}) {
			count++
			previous = r.Generation
		}
	}
	return count
}
