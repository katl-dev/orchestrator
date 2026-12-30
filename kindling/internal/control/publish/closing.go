package publish

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// MetClosingBody is the closing account of an issue the default branch already
// meets. Legacy completions are recognised by this exact text.
func MetClosingBody(a *ledger.Attempt) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The %s found that the default branch already meets this issue's Done-when, so kindling closes it with no change.\n\n%s\n\nMet by:\n",
		a.Role, issue.Neutralise(a.Met.Account))
	for _, ref := range a.Met.Refs {
		if ticks := strings.Count(ref, "`"); ticks > 0 {
			fence := strings.Repeat("`", ticks+1)
			fmt.Fprintf(&b, "- %s %s %s\n", fence, ref, fence)
		} else {
			fmt.Fprintf(&b, "- `%s`\n", ref)
		}
	}
	return b.String()
}

// GroomClosingHeader opens the closing account of an investigation's report.
// Legacy completions are recognised by this exact text.
func GroomClosingHeader(inv *ledger.Attempt, pr int, repo, branch string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "**Investigation %s.** %s\n\n", inv.Answer, issue.Neutralise(inv.Detail))
	if inv.Answer == "inconclusive" {
		body.WriteString("The question stayed open.\n\n")
	}
	fmt.Fprintf(&body, "[Report](https://github.com/%s/blob/%s/%s) merged in #%d.\n", repo, branch, inv.Report, pr)
	return body.String()
}
