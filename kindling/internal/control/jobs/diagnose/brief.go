package diagnose

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// brief tells the diagnoser what the maintainer would be told, which build
// is running and which streams it has.
func (j ordered) brief(ctx context.Context, o issue.Snapshot, files map[string]string) (string, error) {
	st := j.Stop
	text, err := j.facts.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	built, err := j.facts.SyncBuild(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	if err := j.facts.WriteLinkedWork(ctx, &b, o.Issue.Number); err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "\n# Task\n\nKindling is about to ask the maintainer to unblock issue #%d. Find the cause and decide what follows. /work holds the default branch, read-only.\n\n## What the maintainer would be told\n\n**%s.** %s\n\n%s\n\n%s\n",
		o.Issue.Number, issue.Neutralise(st.Summary), issue.Neutralise(st.Blocks), issue.Neutralise(st.Why), issue.Neutralise(st.Do))
	j.facts.WriteStop(&b, o)

	b.WriteString("\n## The running kindling\n\n")
	if built == "" {
		b.WriteString("Its build cannot be identified, so it may lack fixes that /work has.\n")
	} else {
		fmt.Fprintf(&b, "It was built from %s. /work may hold fixes it lacks.\n", built)
	}
	if steps := j.cfg().Self.Rebuild; len(steps) > 0 {
		fmt.Fprintf(&b, "The maintainer rebuilds it with:\n%s\n", issue.IndentedRebuild(strings.Join(steps, "\n")))
	}
	b.WriteString("\n## Attempt streams\n\n")
	if len(files) == 0 {
		b.WriteString("None are kept.\n")
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&b, "- /launch/%s\n", name)
	}
	if err := j.facts.WriteOpenIssues(ctx, &b, o.Issue.Number); err != nil {
		return "", err
	}
	return b.String(), nil
}

func ceilingBrief(o issue.Snapshot, d ledger.CeilingDiagnosis) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n## Issue ceiling diagnosis\n\nThe next blocked step is %s. Recorded spend $%.2f, ceiling $%.2f, outer cap $%.2f. The stopping attempt is %s.\n", d.Blocked, o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap, d.Stop.Format(time.RFC3339Nano))
	if !d.Crossed.IsZero() {
		fmt.Fprintf(&b, "The recorded charges first reached the ceiling at attempt %s.\n", d.Crossed.Format(time.RFC3339Nano))
	}
	b.WriteString("Use the ceiling-specific actions and affected_attempts field.\n\n## Recorded charges and attempt identities\n\n")
	if o.Generation >= issues.MaxFilingGeneration {
		b.WriteString("The filing chain is exhausted. A diagnosis may not file a new fix.\n")
	}
	for _, a := range o.Ledger.SinceRelease() {
		fmt.Fprintf(&b, "- %s %s %s head %s cost $%.4f: %s\n", a.Started.Format(time.RFC3339Nano), a.Role, a.Outcome, a.Head, a.Cost, issue.Neutralise(a.Detail))
	}
	return b.String()
}
