package requirement

import (
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// brief asks the judge to settle the stop's conflict against the admitted text
// and the default branch at judgment's base. patch is the pull request's diff,
// if the judgment is of one.
func (j *Job) brief(o issue.Snapshot, comments []github.Comment, stop *ledger.Attempt, judgment ledger.RequirementJudgment, patch string) (string, map[string]string) {
	b := brief.New("")
	j.facts.WriteIssueText(b, o.Issue, comments)
	b.RequirementContext(o.Ledger)
	b.Task("Judge this requirement conflict. /work is the read-only default branch at %s.", judgment.Base)
	if judgment.Inputs.PR != 0 {
		b.File("diff.patch", patch, "holds the diff of PR #%d at %s.", judgment.Inputs.PR, judgment.Inputs.Head)
		switch o.CI {
		case issue.CISuccess:
			b.Task("CI passed on that head.")
		case issue.CIFailure:
			failed := "CI failed on that head."
			for _, job := range o.CIFailed {
				failed += fmt.Sprintf("\n- %s: %s", job.Name, job.Conclusion)
			}
			b.Task("%s", failed)
		case issue.CIPending:
			b.Task("CI is pending on that head.")
		}
	}
	b.Section("Requirement conflict")
	b.RequirementNeed(*stop.Need)
	j.facts.WriteStopEvidence(b, o)
	return b.Turn()
}
