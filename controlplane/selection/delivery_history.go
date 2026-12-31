package selection

import (
	"context"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
)

// ApplyDeliveryHistory sets each ready issue's progress from its attempts and
// open pull requests, and returns the issues whose attempts or open pull
// requests protect their milestone placement. An issue with an open pull
// request, or whose implementation or investigation has not settled, is in
// flight; the applied planner attempt that settled done makes it ready to
// implement. Other progress keeps the value the order input gave it.
func (v *View) ApplyDeliveryHistory(ctx context.Context, store *controlplane.Store, prs []github.PR, branch func(int) string) (map[int]bool, error) {
	attempts, err := store.Attempts(ctx)
	if err != nil {
		return nil, err
	}
	attempted := make(map[string]bool)
	inFlight := make(map[string]bool)
	latestPlanner := make(map[string]controlplane.AttemptRecord)
	for _, attempt := range attempts {
		attempted[attempt.WorkItem] = true
		if attempt.JourneyRequestGeneration != 0 {
			continue
		}
		switch attempt.Role {
		case "planner":
			if attempt.Generation > latestPlanner[attempt.WorkItem].Generation {
				latestPlanner[attempt.WorkItem] = attempt
			}
		case "implementer", "investigator":
			if attempt.State != measures.StateSettled {
				inFlight[attempt.WorkItem] = true
			}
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
		switch {
		case hasPR || inFlight[item]:
			v.Order.Open[i].Progress = controlplane.InFlight
		case plan.State == measures.StateSettled && plan.Settlement == measures.SettlementApplied &&
			plan.Outcome == measures.OutcomeDone:
			v.Order.Open[i].Progress = controlplane.ReadyToImplement
		}
	}
	return started, nil
}
