package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/measures"
)

func (c *Client) budget(ctx context.Context, args []string) int {
	if len(args) != 0 {
		return c.usage("seter budget")
	}
	pacing, err := c.api.GetBudgetPacing(ctx, &apiv1.GetBudgetPacingRequest{})
	if err != nil {
		return c.callError(err)
	}
	figures, err := c.api.GetBudgetFigures(ctx, &apiv1.GetBudgetFiguresRequest{})
	if err != nil {
		return c.callError(err)
	}

	var out strings.Builder
	writeBudgetPacing(&out, pacing)
	writeBudgetFigures(&out, figures.GetSamples())
	_, err = io.WriteString(c.stdout, out.String())
	return c.outputStatus(err)
}

func writeBudgetPacing(out *strings.Builder, pacing *apiv1.GetBudgetPacingResponse) {
	level := budget.Level(pacing.GetFleetLevel())
	var description string
	switch level {
	case 0:
		description = "normal pacing"
	case budget.StepLowerConcurrency:
		description = "lower concurrency"
	case budget.StepCheaperReviews:
		description = "cheaper reviews"
	case budget.StepHoldUnplanned:
		description = "hold unplanned work"
	default:
		description = "unknown pacing step"
	}
	_, _ = fmt.Fprintf(out, "Fleet level %d (%s)\n", level, description)
	for _, pool := range pacing.GetPools() {
		_, _ = fmt.Fprintf(out, "Pool %s\n", printable(pool.GetName()))
		for _, limit := range pool.GetLimits() {
			_, _ = fmt.Fprintf(out, "  %s", printable(limit.GetWindow()))
			if scope := limit.GetScope(); scope != "" {
				_, _ = fmt.Fprintf(out, " (%s)", printable(scope))
			}
			_, _ = fmt.Fprintf(out, ": %s", printable(limit.GetState()))
			if limit.UsedPercent != nil {
				_, _ = fmt.Fprintf(out, ", %.2f%% used", limit.GetUsedPercent())
			}
			if limit.LeadPoints != nil {
				_, _ = fmt.Fprintf(out, ", %+.2f pp lead", limit.GetLeadPoints())
			}
			_, _ = fmt.Fprintf(out, ", resets %s", limit.GetResetsAt().AsTime().Format(time.RFC3339))
			if limit.GetResetSource() == budget.ResetAnchor {
				_, _ = out.WriteString(" (configured anchor)")
			}
			if limit.GetUncalibrated() {
				_, _ = out.WriteString(", uncalibrated")
			}
			_, _ = out.WriteString("\n")
		}
	}
}

func writeBudgetFigures(out *strings.Builder, samples []*apiv1.BudgetSample) {
	var window string
	inexact := make(map[string][]string)
	for _, sample := range samples {
		name, labels, value := sample.GetName(), sample.GetLabels(), sample.GetValue()
		if next := labels["window"]; next != window {
			writeBudgetInexact(out, inexact)
			clear(inexact)
			window = next
			_, _ = fmt.Fprintf(out, "\nFigures (%s)\n", printable(window))
		}
		if name == measures.InexactAttemptsGauge {
			figure := labels["figure"]
			reasons := inexact[figure]
			if value != 0 {
				reasons = append(reasons, fmt.Sprintf("%s=%s", printable(labels["reason"]), strconv.FormatFloat(value, 'f', -1, 64)))
			}
			inexact[figure] = reasons
			continue
		}

		_, _ = fmt.Fprintf(out, "  %s", printable(name))
		for _, label := range slices.Sorted(maps.Keys(labels)) {
			if label != "window" {
				_, _ = fmt.Fprintf(out, " %s=%q", printable(label), labels[label])
			}
		}
		precision := -1
		if strings.HasSuffix(name, "_dollars") {
			precision = 2
		}
		_, _ = fmt.Fprintf(out, " %s\n", strconv.FormatFloat(value, 'f', precision, 64))
	}
	writeBudgetInexact(out, inexact)
}

func writeBudgetInexact(out *strings.Builder, inexact map[string][]string) {
	for _, figure := range slices.Sorted(maps.Keys(inexact)) {
		reasons := inexact[figure]
		if len(reasons) == 0 {
			reasons = []string{"none"}
		}
		_, _ = fmt.Fprintf(out, "  %s figure=%q %s\n", measures.InexactAttemptsGauge, figure, strings.Join(reasons, ", "))
	}
}
