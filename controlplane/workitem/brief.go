package workitem

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
)

type materialSource interface {
	IssueMaterial(context.Context, int, string) (admission.Material, error)
	PRMaterial(context.Context, int, string, string) (admission.Material, error)
	HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error)
}

func (r reconciler) brief(ctx context.Context, item itemRecord, pr *PRFact, role string, generation int64, readyLabel string) (string, bool, error) {
	issue, err := r.material.IssueMaterial(ctx, item.Issue, readyLabel)
	if err != nil || !issue.Admitted {
		return "", false, err
	}
	id := fmt.Sprintf("%s/g%d", role, generation)
	key := controlplane.IssueKey(item.Issue)
	if err := admission.RecordWithheld(ctx, r.store, key, id+"/issue", issue); err != nil {
		return "", false, err
	}

	var brief strings.Builder
	fmt.Fprintf(&brief, "## Issue #%d\n\n", item.Issue)
	appendMaterial(&brief, issue)
	if role == planner || role == implementer || role == debugger {
		if item.JourneyRequired {
			brief.WriteString("\nThis change is user-facing. A journey is required.\n")
		} else {
			brief.WriteString("\nThis change has no recorded user-facing mark. No journey is required.\n")
		}
	}
	if role == implementer || role == debugger {
		if plan := latestPlan(item.Plans); plan.Generation != 0 {
			fmt.Fprintf(&brief, "\n## Plan\n\n%s", plan.Text)
			if !strings.HasSuffix(plan.Text, "\n") {
				brief.WriteByte('\n')
			}
		}
	}
	if pr != nil {
		var title, body string
		if text := item.PublishedText; text != nil && text.PR == pr.Number {
			title, body = text.Title, text.Body
		}
		material, err := r.material.PRMaterial(ctx, pr.Number, title, body)
		if err != nil {
			return "", false, err
		}
		if err := admission.RecordWithheld(ctx, r.store, key, id+"/pr", material); err != nil {
			return "", false, err
		}
		fmt.Fprintf(&brief, "\n## Pull request #%d\n\n", pr.Number)
		appendMaterial(&brief, material)
	}
	return brief.String(), true, nil
}

func appendMaterial(brief *strings.Builder, material admission.Material) {
	if material.Admitted {
		fmt.Fprintf(brief, "%s\n\n%s\n", material.Title.String(), material.Body.String())
	}
	for _, comment := range material.Comments {
		fmt.Fprintf(brief, "\n%s\n", comment.Body.String())
	}
}
