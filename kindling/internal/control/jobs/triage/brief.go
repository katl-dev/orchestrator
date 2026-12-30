package triage

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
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
	var b strings.Builder
	b.WriteString(text)
	if err := j.text.WriteLinkedWork(ctx, &b, o.Issue.Number); err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "\n# Task\n\nKindling cannot proceed with issue #%d. Decide what unblocks it. /work holds the default branch, read-only.\n\n## Why it stopped\n\n%s\n", o.Issue.Number, order.Reason)
	j.text.WriteStop(&b, o)
	if o.PR != nil && o.PR.State == "open" {
		if order.Restricted {
			b.WriteString("A split must close the recorded PR.\n")
		} else if !order.Final && o.AuthorRole() == config.RoleImplementer {
			b.WriteString("For a replan, choose keep or close.\n")
		}
	} else {
		b.WriteString("Leave pr_disposition empty.\n")
	}
	b.WriteString("\n## Allowed actions\n\n")
	if order.Restricted {
		fmt.Fprintf(&b, "One ceiling decision. Spend $%.2f, ceiling $%.2f, cap $%.2f, remaining $%.2f.\n", o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap, o.Spend.Cap-o.Spend.Total)
		b.WriteString("Choose close_issue or maintainer.")
		if order.AllowFiling && o.AuthorRole() == config.RoleImplementer {
			b.WriteString(" You may also choose split, quoting moved_outcome verbatim from the original Done when. The remainder gets one fresh plan, two author grants and one normal review cycle.")
		}
		if !order.AllowFiling {
			b.WriteString(" Closure may file no new drafts.")
		}
		b.WriteString("\nEvery other action is unavailable.\n")
		for _, a := range o.Ledger.SinceRelease() {
			fmt.Fprintf(&b, "- %s %s: $%.4f\n", a.Role, a.Started.Format(time.RFC3339Nano), a.Cost)
		}
		doc, err := j.docs.Load(o.Issue.Number)
		if err != nil {
			return "", err
		}
		for _, p := range doc.Plans {
			fmt.Fprintf(&b, "\nPrior plan (%s):\n%s\n", p.Value.Started.Format(time.RFC3339Nano), p.Value.Text)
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
				fmt.Fprintf(&b, "\nPrior split part #%d: %s.\n", a.Replan.SplitPart, state)
			}
		}
	} else if order.Final {
		if o.Generation >= issues.MaxFilingGeneration {
			b.WriteString("This issue ends a chain of issues that triage filed, so it is ineligible for ordinary triage. ")
		} else {
			b.WriteString("This issue has spent its ordinary triage allowance. ")
		}
		if o.Ledger.FinalLinks() < issues.MaxFinalLinks {
			b.WriteString("Return `existing` if open issues provide what is needed. Name them in blocked_by and any stale dependants in release_dependants. Otherwise return `maintainer` with summary, why, do and category. Every other action is unavailable.\n")
		} else {
			b.WriteString("The final links since the last release are spent. Only `maintainer` may be returned; write summary, why, do and category for the maintainer.\n")
		}
	} else {
		b.WriteString("Choose from retry, existing, task, design and maintainer.\n")
		if o.AuthorRole() == config.RoleImplementer {
			b.WriteString("\nYou may choose redo or split.")
			if o.ReadablePlan() {
				b.WriteString(" You may also choose change to revise the plan above.")
			}
			b.WriteString("\n")
		}
		if !order.FollowClosure {
			b.WriteString("\nCheck whether the issue still holds against linked work, the tracker and the default branch before deciding what unblocks it. If it should close, choose close_issue with reason and evidence.\n")
		} else {
			b.WriteString("\nThe designer found that the issue still stands. close_issue is unavailable.\n")
		}
	}
	if err := j.text.WriteOpenIssues(ctx, &b, o.Issue.Number); err != nil {
		return "", err
	}
	return b.String(), nil
}
