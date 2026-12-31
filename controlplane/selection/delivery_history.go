package selection

import (
	"context"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
)

// ApplyDeliveryHistory updates planning needs and returns the issues whose
// attempts or open pull requests protect their milestone placement.
func (v *View) ApplyDeliveryHistory(ctx context.Context, store *controlplane.Store, prs []github.PR, branch func(int) string) (map[int]bool, error) {
	attempts, err := store.Attempts(ctx)
	if err != nil {
		return nil, err
	}
	attempted := make(map[string]bool)
	latestPlanner := make(map[string]controlplane.AttemptRecord)
	for _, attempt := range attempts {
		attempted[attempt.WorkItem] = true
		if attempt.Role == "planner" && attempt.JourneyRequestGeneration == 0 &&
			attempt.Generation > latestPlanner[attempt.WorkItem].Generation {
			latestPlanner[attempt.WorkItem] = attempt
		}
	}
	openBranches := make(map[string]bool)
	for _, pr := range prs {
		if !pr.IsCrossRepository {
			openBranches[pr.HeadRef] = true
		}
	}
	started := make(map[int]bool)
	for i, issue := range v.Issues {
		n := issue.Number
		item := controlplane.IssueKey(n).ID
		hasPR := openBranches[branch(n)]
		if attempted[item] || hasPR {
			started[n] = true
		}
		// Only the latest delivery planner can have supplied the plan in
		// force. An open pull request also ends the planning need.
		plan := latestPlanner[item]
		if hasPR || plan.State == measures.StateSettled && plan.Settlement == measures.SettlementApplied &&
			plan.Outcome == measures.OutcomeDone {
			v.Order.Open[i].NeedsPlan = false
		}
	}
	return started, nil
}
