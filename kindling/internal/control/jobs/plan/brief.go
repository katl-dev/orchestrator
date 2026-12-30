package plan

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// brief asks the planner to plan the issue.
func (j *Job) brief(ctx context.Context, o issue.Snapshot) (string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	b := brief.New(text)
	turn := func() (string, error) {
		text, _ := b.Turn()
		return text, nil
	}
	if o.Replan == nil {
		b.Task("/work holds the default branch, read-only. Plan the work needed to meet the issue's Done-when.")
		b.TriageGuidance(o, config.RolePlanner)
		return turn()
	}
	if o.Replan.Role == ledger.RoleKindling {
		if err := j.stopBrief(o, b); err != nil {
			return "", err
		}
		return turn()
	}
	b.Task("/work holds the default branch, read-only. Write a complete replacement plan for the issue above.")
	t, target := o.Replan.Triage, o.Replan.TriageTarget
	if completion := o.Ledger.CeilingRemainder(); completion != nil {
		b.Task("The completed part #%d delivered this outcome, now out of scope: %s\nReturn this exact line in excluded_outcome and describe the delivered work as out of scope in the new plan. Plan only the rewritten issue.", completion.Replan.SplitPart, t.MovedOutcome)
		b.Task("%s", t.Guidance)
		return turn()
	}
	b.Section("Triage reason and guidance")
	b.Text("%s\n\n%s", t.Reason, t.Guidance)
	b.TriageGuidance(o, config.RolePlanner)
	if t.Action != ledger.TriageChange {
		b.Task("Plan afresh from the rewritten issue and the triage guidance.")
		return turn()
	}

	doc, err := j.docs.Load(o.Issue.Number)
	if err != nil {
		return "", err
	}
	old := doc.LatestPlan(target.PlanStarted)
	if old == nil || strings.TrimSpace(old.Text) == "" {
		return "", fmt.Errorf("the plan selected for revision is missing from issue #%d", o.Issue.Number)
	}
	b.Section("Prior plan for revision")
	b.Text("Revise this plan using the issue and triage guidance.")
	b.Text("%s", old.Text)
	if review := doc.PullRequests[target.PR].LatestReview(); review != nil {
		b.Section("Latest review of the prior work")
		b.Review(review)
	}
	return turn()
}

// stopBrief completes the brief of a plan that kindling asked for, in place
// of triage, because an issue that went to the implementer without a plan did
// not converge.
func (j *Job) stopBrief(o issue.Snapshot, b *brief.Brief) error {
	target := o.Replan.TriageTarget
	b.Task("/work holds the default branch, read-only. Write a plan for the issue above. The issue went to an implementer without a plan and stopped before it converged, so plan with what that attempt found.")
	b.Section("Why it stopped")
	b.Text("%s", issue.Neutralise(target.Stop))
	b.Handovers(o.Ledger, o.AuthorRole())
	if target.PR != 0 {
		doc, err := j.docs.Load(o.Issue.Number)
		if err != nil {
			return err
		}
		if review := doc.PullRequests[target.PR].LatestReview(); review != nil {
			b.Section("Latest review of the prior work")
			b.Review(review)
		}
		b.Task("Pull request #%d holds the prior work and stays open; the implementer continues on it with your plan.", target.PR)
	}
	return nil
}
