package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

// SpendCap resolves the configured cap for an open item's risk class.
func SpendCap(store *controlplane.Store, source issueSource) func(context.Context, int) (float64, bool, error) {
	return func(ctx context.Context, issue int) (float64, bool, error) {
		cfg, _, configured := store.Target()
		if !configured {
			return 0, false, nil
		}
		row, err := store.Get(ctx, controlplane.IssueKey(issue))
		if err != nil || row.Revision == 0 {
			return 0, false, err
		}
		var item itemRecord
		if err := json.Unmarshal(row.Data, &item); err != nil {
			return 0, false, fmt.Errorf("decode WorkItem %d: %w", issue, err)
		}
		snapshot, err := item.cachedIssue(ctx, source)
		if errors.Is(err, github.ErrNotFound) || err == nil && snapshot.State == "CLOSED" {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, err
		}
		if hasRiskLabel(snapshot, cfg.Risk.Label) || len(latestPlan(item.Plans).Risk) != 0 {
			return cfg.Work.SpendCap.Risky, true, nil
		}
		return cfg.Work.SpendCap.Ordinary, true, nil
	}
}

func hasRiskLabel(snapshot github.Issue, riskLabel string) bool {
	for label := range snapshot.Labels {
		if riskLabel != "" && issues.SameLabel(riskLabel, label) {
			return true
		}
	}
	return false
}
