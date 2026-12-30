package control

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func metClosingBody(a *ledger.Attempt) string {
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

func (s *Kindling) closeMet(ctx context.Context, o observed) error {
	n := o.Issue.Number
	a := o.Ledger.Last()
	if err := s.publishClosing(ctx, n, metClosingBody(a), nil, &ledger.Completion{Decision: a.Started}); err != nil {
		return err
	}
	return s.closeCompletedIssue(ctx, n)
}
