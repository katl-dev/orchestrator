package fix

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// brief asks the fixer to repair what the order's CI jobs report, and a tree
// whose shell does not load.
func (j ordered) brief(ctx context.Context, o issue.Snapshot, unloadable string) (string, error) {
	var failures strings.Builder
	if j.Fix.Group {
		failures.WriteString(issue.MergeGroupEvidence + "\n\n")
	}
	for _, job := range j.Fix.CI {
		fmt.Fprintf(&failures, "### %s: %s\n\n%s\n\n", job.Name, job.Conclusion, j.text.CIExcerpt(ctx, job.ID))
	}
	j.text.WriteInterruptedJobs(ctx, &failures, j.Fix.Interrupted, math.MaxInt)
	if unloadable != "" {
		failures.WriteString(unloadable + "\n\n")
	}
	return j.text.CheckFixBrief(ctx, o, failures.String())
}
