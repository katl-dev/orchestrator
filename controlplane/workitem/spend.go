package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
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
		var prLabels []string
		if cfg.Risk.Label != "" && item.HeadRisk != nil {
			pr, err := source.PR(ctx, item.HeadRisk.PR)
			if err != nil && !errors.Is(err, github.ErrNotFound) {
				return 0, false, fmt.Errorf("read risk label on pull request #%d: %w", item.HeadRisk.PR, err)
			}
			if err == nil {
				prLabels = pr.Labels
			}
		}
		marks := riskMarks{
			Paths: item.HeadRisk != nil && item.HeadRisk.Paths,
			Label: hasRiskLabel(snapshot, prLabels, cfg.Risk.Label),
		}
		if marks.risky(item.Plans) {
			return cfg.Work.SpendCap.Risky, true, nil
		}
		return cfg.Work.SpendCap.Ordinary, true, nil
	}
}
