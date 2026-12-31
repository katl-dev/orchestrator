package workitem

import (
	"context"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

type riskMarks struct {
	Paths, Label bool
}

func (m riskMarks) risky(plans []Plan) bool {
	return m.Paths || m.Label || len(latestPlan(plans).Risk) != 0
}

func hasRiskLabel(snapshot github.Issue, prLabels []string, riskLabel string) bool {
	if riskLabel == "" {
		return false
	}
	for label := range snapshot.Labels {
		if issues.SameLabel(riskLabel, label) {
			return true
		}
	}
	return hasPRRiskLabel(prLabels, riskLabel)
}

func hasPRRiskLabel(prLabels []string, riskLabel string) bool {
	if riskLabel == "" {
		return false
	}
	return slices.ContainsFunc(prLabels, func(label string) bool {
		return issues.SameLabel(riskLabel, label)
	})
}

// headRisk caches the path mark for the latest open pull request head.
type headRisk struct {
	PR    int      `json:"pr"`
	Head  string   `json:"head"`
	Base  string   `json:"base"`
	Globs []string `json:"globs"`
	Paths bool     `json:"paths"`
}

func (r reconciler) observeHeadRisk(ctx context.Context, previous *headRisk, pr *PRFact, globs []string) (*headRisk, error) {
	if pr == nil || pr.Closed || pr.Merged {
		return previous, nil
	}
	base := pr.comparisonBase()
	if previous != nil && previous.PR == pr.Number && previous.Head == pr.Head &&
		previous.Base == base && slices.Equal(previous.Globs, globs) {
		return previous, nil
	}
	observed := &headRisk{PR: pr.Number, Head: pr.Head, Base: base, Globs: globs}
	if len(globs) != 0 {
		changed, err := r.repo.ChangedPaths(ctx, base, pr.Head)
		if err != nil {
			return nil, fmt.Errorf("classify risk for pull request #%d: %w", pr.Number, err)
		}
		observed.Paths = changed.Matches(globs)
	}
	return observed, nil
}
