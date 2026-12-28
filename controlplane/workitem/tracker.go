package workitem

import (
	"context"
	"encoding/json"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/queue"
)

// TrackerRecords reads the recorded work that tracker replies can show.
type TrackerRecords struct {
	store *controlplane.Store
}

func NewTrackerRecords(store *controlplane.Store) TrackerRecords {
	return TrackerRecords{store: store}
}

// Plan returns the latest recorded plan and its generation, if any.
func (r TrackerRecords) Plan(ctx context.Context, issue int) (string, int64, error) {
	row, err := r.store.Get(ctx, controlplane.IssueKey(issue))
	if err != nil || row.Revision == 0 {
		return "", 0, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return "", 0, err
	}
	plan := latestPlan(item.Plans)
	return plan.Text, plan.Generation, nil
}

// PullRequest returns the WorkItem and its published text for the matching PR.
func (r TrackerRecords) PullRequest(ctx context.Context, branch string, number int) (int, queue.Text, error) {
	issue, ok := BranchIssue(branch)
	if !ok {
		return 0, queue.Text{}, nil
	}
	row, err := r.store.Get(ctx, controlplane.IssueKey(issue))
	if err != nil || row.Revision == 0 {
		return 0, queue.Text{}, err
	}
	published, err := PullRequestText(row)
	if err != nil || published.PR != number {
		return 0, queue.Text{}, err
	}
	return issue, published, nil
}
