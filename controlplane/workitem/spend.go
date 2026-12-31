package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

// SpendTerms supplies the risk facts and configured limits for the spend ledger.
func SpendTerms(store *controlplane.Store, source issueSource) func(context.Context, int) (controlplane.SpendTerms, error) {
	return func(ctx context.Context, issue int) (controlplane.SpendTerms, error) {
		cfg, _, configured := store.Target()
		if !configured {
			return controlplane.SpendTerms{}, nil
		}
		row, err := store.Get(ctx, controlplane.IssueKey(issue))
		if err != nil {
			return controlplane.SpendTerms{}, err
		}
		var item itemRecord
		var snapshot github.Issue
		if row.Revision == 0 {
			// A shared ask can charge an issue before a WorkItem exists.
			// Use any known label, or bind the ordinary ceiling without one.
			snapshot, err = source.KnownIssue(ctx, issue)
		} else {
			if err := json.Unmarshal(row.Data, &item); err != nil {
				return controlplane.SpendTerms{}, fmt.Errorf("decode WorkItem %d: %w", issue, err)
			}
			snapshot, err = item.cachedIssue(ctx, source)
		}
		if err != nil && !errors.Is(err, github.ErrNotFound) {
			return controlplane.SpendTerms{}, err
		}
		open := err == nil && snapshot.State != "CLOSED"
		var prLabels []string
		if open && cfg.Risk.Label != "" && item.HeadRisk != nil {
			pr, err := source.PR(ctx, item.HeadRisk.PR)
			if err != nil && !errors.Is(err, github.ErrNotFound) {
				return controlplane.SpendTerms{}, fmt.Errorf("read risk label on pull request #%d: %w", item.HeadRisk.PR, err)
			}
			if err == nil {
				prLabels = pr.Labels
			}
		}
		marks := riskMarks{
			Paths: item.HeadRisk != nil && item.HeadRisk.Paths,
			Label: hasRiskLabel(snapshot, prLabels, cfg.Risk.Label),
		}
		terms := controlplane.SpendTerms{
			Risky:   marks.risky(item.Plans),
			Ceiling: cfg.Work.RescopeAt,
			HasCap:  open && row.Revision != 0,
		}
		if terms.HasCap {
			terms.Cap = cfg.Work.SpendCap.Ordinary
			if terms.Risky {
				terms.Cap = cfg.Work.SpendCap.Risky
			}
		}
		return terms, nil
	}
}
