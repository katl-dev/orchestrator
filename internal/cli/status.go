package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
)

func (c *Client) status(ctx context.Context, args []string) int {
	// Deliberate duplication: cmd/seter/main.go validates status arguments
	// before dialing. Share this when CLI dispatch can validate before dialing.
	if len(args) != 0 {
		return c.usage("seter status")
	}
	response, err := c.api.GetReleaseInWork(ctx, &apiv1.GetReleaseInWorkRequest{})
	if err != nil {
		return c.callError(err)
	}

	var items []*apiv1.WorkItem
	query := &apiv1.ListWorkItemsRequest{}
	for {
		page, err := c.api.ListWorkItems(ctx, query)
		if err != nil {
			return c.callError(err)
		}
		if len(page.GetWorkItems()) == 0 {
			break
		}
		items = append(items, page.GetWorkItems()...)
		query.After = page.GetNextAfter()
	}

	var out strings.Builder
	writeReleaseStatus(&out, response.GetRelease())
	if len(items) == 0 {
		_, _ = out.WriteString("No WorkItems in work.\n")
	} else {
		_, _ = out.WriteString("WorkItems in work:\n")
		for _, item := range items {
			_, _ = fmt.Fprintf(&out, "#%d %s %s\n", item.GetIssue(), printable(item.GetPhase()), printable(item.GetUrl()))
		}
	}
	_, err = io.WriteString(c.stdout, out.String())
	return c.outputStatus(err)
}

func writeReleaseStatus(out *strings.Builder, release *apiv1.Release) {
	if release == nil {
		_, _ = out.WriteString("No release has opened.\n")
		return
	}

	_, _ = fmt.Fprintf(out, "Release %s (%s)\n  Milestone #%d\n",
		printable(release.GetKey()), printable(release.GetPhase()), release.GetMilestone())
	if release.GetIssue() == 0 {
		_, _ = out.WriteString("  Release issue has not opened yet.\n")
	} else {
		_, _ = fmt.Fprintf(out, "  Issue #%d %s\n", release.GetIssue(), printable(release.GetUrl()))
	}

	plan := release.GetPlan()
	switch {
	case plan == nil:
		_, _ = out.WriteString("  Plan has not been recorded yet.\n")
	case len(plan.GetIssues()) == 0:
		_, _ = out.WriteString("  Plan is empty.\n")
	default:
		_, _ = out.WriteString("  Plan")
		for _, issue := range plan.GetIssues() {
			_, _ = fmt.Fprintf(out, " #%d", issue)
		}
		_, _ = out.WriteString("\n")
	}
}
