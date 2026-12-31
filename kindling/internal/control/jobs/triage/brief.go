package triage

import (
	"context"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// brief asks the triager what unblocks the issue, within the actions the order
// allows.
func (j ordered) brief(ctx context.Context, o issue.Snapshot) (string, error) {
	order := j.Order
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	b := brief.New(text)
	if err := j.text.WriteLinkedWork(ctx, b, o.Issue.Number); err != nil {
		return "", err
	}
	b.Task("Kindling cannot proceed with issue #%d. Decide what unblocks it. /work holds the default branch, read-only.", o.Issue.Number)
	b.Section("Why it stopped")
	b.Text("%s", order.Reason)
	j.text.WriteStop(b, o)
	b.Section("Allowed actions")
	if o.PR != nil && o.PR.State == "open" {
		if order.Restricted {
			b.Text("A split must close the recorded PR.")
		} else if !order.Final && o.AuthorRole() == config.RoleImplementer {
			b.Text("For a replan, choose keep or close.")
		}
	} else {
		b.Text("Leave pr_disposition empty.")
	}
	if order.Restricted {
		decision := "One ceiling decision."
		if o.Spend.Total < o.Spend.Ceiling {
			decision = "One restricted scope decision."
		}
		allowed := fmt.Sprintf("%s Spend $%.2f, ceiling $%.2f, cap $%.2f, remaining $%.2f.\n", decision, o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap, o.Spend.Cap-o.Spend.Total)
		allowed += "Choose close_issue or maintainer."
		if order.AllowFiling && o.AuthorRole() == config.RoleImplementer {
			allowed += " You may also choose split, quoting moved_outcome verbatim from the original Done when. The remainder gets one fresh plan, two author grants and one normal review cycle."
		}
		if !order.AllowFiling {
			allowed += " Closure may file no new drafts."
		}
		b.Text("%s\nEvery other action is unavailable.", allowed)
		var charges []string
		for _, a := range o.Ledger.SinceRelease() {
			charges = append(charges, fmt.Sprintf("%s %s: $%.4f", a.Role, a.Started.Format(time.RFC3339Nano), a.Cost))
		}
		b.List(charges)
		doc, err := j.docs.Load(o.Issue.Number)
		if err != nil {
			return "", err
		}
		for _, p := range doc.Plans {
			b.Text("Prior plan (%s):\n%s", p.Value.Started.Format(time.RFC3339Nano), p.Value.Text)
		}
		for _, a := range o.Ledger.SinceRelease() {
			if a.Replan != nil && a.Replan.SplitPart != 0 {
				part, err := j.text.RecordedIssue(ctx, a.Replan.SplitPart)
				if err != nil {
					return "", err
				}
				state := part.State
				if state == "" {
					state = "missing"
				}
				if part.StateReason != "" {
					state += " (" + part.StateReason + ")"
				}
				b.Text("Prior split part #%d: %s.", a.Replan.SplitPart, state)
			}
		}
	} else if order.Final {
		spent := "This issue has spent its ordinary triage allowance. "
		if o.Generation >= issues.MaxFilingGeneration {
			spent = "This issue ends a chain of issues that triage filed, so it is ineligible for ordinary triage. "
		}
		if o.Ledger.FinalLinks() < issues.MaxFinalLinks {
			b.Text("%sReturn `existing` if open issues provide what is needed. Name them in blocked_by and any stale dependants in release_dependants. Otherwise return `maintainer` with summary, why, do and category. Every other action is unavailable.", spent)
		} else {
			b.Text("%sThe final links since the last release are spent. Only `maintainer` may be returned; write summary, why, do and category for the maintainer.", spent)
		}
	} else {
		b.Text("Recorded spend $%.2f, ceiling $%.2f, cap $%.2f. Remaining to ceiling $%.2f and to cap $%.2f.",
			o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap, max(0, o.Spend.Ceiling-o.Spend.Total), max(0, o.Spend.Cap-o.Spend.Total))
		if target := o.NarrowingTarget(); target != nil {
			b.Text("One narrowed replan is available for change with keep. Quote the old plan obligation and its checked blocker, and make the exclusion explicit in the replacement body.")
			if !target.Requirement.IsZero() {
				b.Text("Current recorded requirement decision: %s.", target.Requirement.Format(time.RFC3339Nano))
			}
		} else {
			b.Text("A narrowed replan allowance is unavailable.")
		}
		b.Text("Choose from retry, existing, task, design and maintainer.")
		if o.AuthorRole() == config.RoleImplementer {
			choices := "You may choose redo or split."
			if o.ReadablePlan() {
				choices += " You may also choose change to revise the plan above."
			}
			b.Text("%s", choices)
		}
		if !order.FollowClosure {
			b.Text("Check whether the issue still holds against linked work, the tracker and the default branch before deciding what unblocks it. If it should close, choose close_issue with reason and evidence.")
		} else {
			b.Text("The designer found that the issue still stands. close_issue is unavailable.")
		}
	}
	if err := j.text.WriteOpenIssues(ctx, b, o.Issue.Number); err != nil {
		return "", err
	}
	text, _ = b.Turn()
	return text, nil
}
