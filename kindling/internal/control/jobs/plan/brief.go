package plan

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// brief asks the planner to plan the issue.
func (j *Job) brief(ctx context.Context, o issue.Snapshot) (string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	if o.Replan == nil {
		b.WriteString("\n# Task\n\n/work holds the default branch, read-only. Plan the work needed to meet the issue's Done-when.\n")
		issue.WriteTriageGuidance(&b, o, config.RolePlanner)
		return b.String(), nil
	}
	if o.Replan.Role == ledger.RoleKindling {
		return j.stopBrief(ctx, o, &b)
	}
	b.WriteString("\n# Task\n\n/work holds the default branch, read-only. Write a complete replacement plan for the issue above.\n")
	t, target := o.Replan.Triage, o.Replan.TriageTarget
	if completion := o.Ledger.CeilingRemainder(); completion != nil {
		fmt.Fprintf(&b, "\nThe completed part #%d delivered this outcome, now out of scope: %s\nReturn this exact line in excluded_outcome and describe the delivered work as out of scope in the new plan. Plan only the rewritten issue.\n\n%s\n", completion.Replan.SplitPart, t.MovedOutcome, t.Guidance)
		return b.String(), nil
	}
	fmt.Fprintf(&b, "\n## Triage reason and guidance\n\n%s\n\n%s\n", t.Reason, t.Guidance)
	issue.WriteTriageGuidance(&b, o, config.RolePlanner)
	if t.Action != ledger.TriageChange {
		b.WriteString("\nPlan afresh from the rewritten issue and the triage guidance.\n")
		return b.String(), nil
	}

	doc, err := j.docs.Load(o.Issue.Number)
	if err != nil {
		return "", err
	}
	old := doc.LatestPlan(target.PlanStarted)
	if old == nil || strings.TrimSpace(old.Text) == "" {
		return "", fmt.Errorf("the plan selected for revision is missing from issue #%d", o.Issue.Number)
	}
	fmt.Fprintf(&b, "\n## Prior plan for revision\n\nRevise this plan using the issue and triage guidance.\n\n%s\n", old.Text)
	if review := doc.PullRequests[target.PR].LatestReview(); review != nil {
		b.WriteString("\n## Latest review of the prior work\n\n")
		issue.WriteReview(&b, review)
	}
	return b.String(), nil
}

// stopBrief completes the brief of a plan that kindling asked for, in place
// of triage, because an issue that went to the implementer without a plan did
// not converge.
func (j *Job) stopBrief(ctx context.Context, o issue.Snapshot, b *strings.Builder) (string, error) {
	target := o.Replan.TriageTarget
	b.WriteString("\n# Task\n\n/work holds the default branch, read-only. Write a plan for the issue above. The issue went to an implementer without a plan and stopped before it converged, so plan with what that attempt found.\n")
	fmt.Fprintf(b, "\n## Why it stopped\n\n%s\n", issue.Neutralise(target.Stop))
	issue.WriteHandovers(b, o.Ledger, o.AuthorRole())
	if target.PR != 0 {
		doc, err := j.docs.Load(o.Issue.Number)
		if err != nil {
			return "", err
		}
		if review := doc.PullRequests[target.PR].LatestReview(); review != nil {
			b.WriteString("\n## Latest review of the prior work\n\n")
			issue.WriteReview(b, review)
		}
		fmt.Fprintf(b, "\nPull request #%d holds the prior work and stays open; the implementer continues on it with your plan.\n", target.PR)
	}
	return b.String(), nil
}
