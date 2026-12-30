package hold

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// renderStatement tells the maintainer how to release a hold.
func renderStatement(st ledger.Statement, raisedBy ledger.Attempt, pr *github.PR, holdPR int, evidence string) string {
	why := issue.Neutralise(st.Why)
	if st.Category != "" {
		why = strings.ToUpper(st.Category[:1]) + st.Category[1:] + ": " + why
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Action needed: %s\n\n", statementHeading(st))
	fmt.Fprintf(&b, "**What blocks this issue.** %s\n\n", issue.Neutralise(st.Blocks))
	fmt.Fprintf(&b, "**Why the orchestrator cannot resolve it.** %s\n\n", why)
	fmt.Fprintf(&b, "**What to do.** %s\n\n", issue.Neutralise(st.Do))
	if holdPR == 0 {
		fmt.Fprintf(&b, "**Then** remove the `%s` label. Work continues with fresh attempt and spend allowances, and any comment you add here goes into the next brief.\n\n", issue.LabelActionNeeded)
	} else {
		fmt.Fprintf(&b, "**Then** remove the `%s` label from this issue and from #%d. Work continues once neither carries it, with fresh attempt and spend allowances, and any comment you add here goes into the next brief.\n\n", issue.LabelActionNeeded, holdPR)
	}
	switch {
	case raisedBy.Profile != "":
		fmt.Fprintf(&b, "Raised by the %s attempt of %s (`%s`).", raisedBy.Role, raisedBy.Started.UTC().Format("2006-01-02 15:04"), raisedBy.Profile)
	case !raisedBy.Started.IsZero():
		fmt.Fprintf(&b, "Raised by kindling after its entry of %s.", raisedBy.Started.UTC().Format("2006-01-02 15:04"))
	default:
		b.WriteString("Raised by kindling.")
	}
	if pr != nil {
		fmt.Fprintf(&b, " Pull request: #%d %s", pr.Number, pr.HTMLURL)
	}
	if evidence != "" {
		fmt.Fprintf(&b, "\n\n<details><summary>Evidence</summary>\n\n%s\n\n</details>", issue.Neutralise(evidence))
	}
	return b.String()
}

func statementHeading(st ledger.Statement) string {
	return issue.Neutralise(strings.Join(strings.Fields(st.Summary), " "))
}

// Deliberate duplication: renderPointer in controlplane/decisions/render.go
// renders the same template for the holds the control plane raises. Joining
// them is worth it when the control plane's holds replace kindling's and this
// copy goes.
func renderHoldPointer(number int, st ledger.Statement) string {
	return fmt.Sprintf(`## Action needed on #%d: %s

Work on this pull request has stopped until the maintainer acts: it is not rebased, fixed, reviewed or merged. What blocks it, why, and what to do are in [the statement on #%d](%s). Answer there: comments on the issue go into the next brief.

`+"**Then** remove the `%s` label from this pull request and from #%d. Work continues once neither carries it.",
		number, statementHeading(st), number, st.URL, issue.LabelActionNeeded, number)
}
