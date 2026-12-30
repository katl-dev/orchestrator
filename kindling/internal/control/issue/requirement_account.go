package issue

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// RequirementInputsOf identifies the issue, comments and open pull request that
// a requirement judgment reads, including edits even when text is restored.
func RequirementInputsOf(ghIssue github.Issue, pr *github.PR, comments []github.Comment) ledger.RequirementInputs {
	revisions := make([]string, 0, len(comments))
	for _, c := range comments {
		revisions = append(revisions, fmt.Sprintf("%d %s %s %s %s", c.ID, c.User.Login, c.CreatedAt, c.UpdatedAt, tracker.BodyRevision(c.Body)))
	}
	input := ledger.RequirementInputs{
		Issue:    tracker.BodyRevision(ghIssue.User.Login + "\n" + ghIssue.Title + "\n" + ghIssue.Body),
		Comments: tracker.BodyRevision(strings.Join(revisions, "\n")),
	}
	if pr != nil && pr.State == "open" && !pr.Merged {
		input.PR, input.Head = pr.Number, pr.Head.SHA
	}
	return input
}

// RequirementAccount renders an accepted requirement judgment.
func RequirementAccount(j ledger.RequirementJudgment) string {
	a := j.Answer
	return fmt.Sprintf("## Requirement decision\n\n**Original.** %s\n\n**Replacement.** %s\n\n**Reason.** %s\n\n**Evidence.** %s\n\n**Rejected alternatives.** %s\n\nJudged against default-branch revision `%s`.",
		Neutralise(a.Original), Neutralise(a.Replacement), Neutralise(a.Reason), Neutralise(a.Evidence), Neutralise(a.Rejected), j.Base)
}
