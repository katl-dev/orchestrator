package requirement

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// brief asks the judge to settle the stop's conflict against the admitted text
// and the default branch at judgment's base.
func (j *Job) brief(o issue.Snapshot, comments []github.Comment, stop *ledger.Attempt, judgment ledger.RequirementJudgment) string {
	var b strings.Builder
	j.facts.WriteIssueText(&b, o.Issue, comments)
	issue.WriteRequirementContext(&b, o.Ledger)
	fmt.Fprintf(&b, "\n# Task\n\nJudge this requirement conflict. /work is the read-only default branch at %s.\n", judgment.Base)
	if judgment.Inputs.PR != 0 {
		fmt.Fprintf(&b, "The diff of PR #%d at %s is in /launch/diff.patch.\n", judgment.Inputs.PR, judgment.Inputs.Head)
		switch o.CI {
		case issue.CISuccess:
			b.WriteString("CI passed on that head.\n")
		case issue.CIFailure:
			b.WriteString("CI failed on that head.\n")
			for _, job := range o.CIFailed {
				fmt.Fprintf(&b, "- %s: %s\n", job.Name, job.Conclusion)
			}
		case issue.CIPending:
			b.WriteString("CI is pending on that head.\n")
		}
	}
	issue.WriteRequirementNeed(&b, *stop.Need)
	j.facts.WriteStopEvidence(&b, o)
	return b.String()
}
