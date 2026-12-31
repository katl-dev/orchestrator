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

	order, err := c.api.GetWorkOrder(ctx, &apiv1.GetWorkOrderRequest{})
	if err != nil {
		return c.callError(err)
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
	writeWorkOrderStatus(&out, len(items), order)
	_, err = io.WriteString(c.stdout, out.String())
	return c.outputStatus(err)
}

func writeWorkOrderStatus(out *strings.Builder, inFlight int, response *apiv1.GetWorkOrderResponse) {
	if response.Concurrent == nil {
		_, _ = fmt.Fprintf(out, "WorkItems in flight: %d\n", inFlight)
	} else {
		_, _ = fmt.Fprintf(out, "WorkItems in flight: %d of %d (work.concurrent)\n", inFlight, response.GetConcurrent())
	}

	order := response.GetOrder()
	switch {
	case order == nil:
		_, _ = out.WriteString("Work order is not available yet.\n")
	case len(order.GetEntries()) == 0:
		_, _ = out.WriteString("No work is ready.\n")
	default:
		_, _ = out.WriteString("Work order:\n")
		for _, entry := range order.GetEntries() {
			_, _ = fmt.Fprintf(out, "%d. #%d %s", entry.GetPlace(), entry.GetIssue(), printable(entry.GetUrl()))
			if key := entry.GetDecidedBy(); key != "" {
				_, _ = fmt.Fprintf(out, " (ahead of next by %s)", printable(key))
			}
			_, _ = out.WriteString("\n")
		}
	}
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
