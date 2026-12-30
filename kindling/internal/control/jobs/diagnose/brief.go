package diagnose

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// brief tells the diagnoser what the maintainer would be told, which build
// is running and which streams it has.
func (j ordered) brief(ctx context.Context, o issue.Snapshot, files map[string]string) (*brief.Brief, error) {
	st := j.Stop
	text, err := j.facts.IssueText(ctx, o)
	if err != nil {
		return nil, err
	}
	built, err := j.builds.SyncBuild(ctx)
	if err != nil {
		return nil, err
	}
	b := brief.New(text)
	if err := j.facts.WriteLinkedWork(ctx, b, o.Issue.Number); err != nil {
		return nil, err
	}
	b.Task("Kindling is about to ask the maintainer to unblock issue #%d. Find the cause and decide what follows. /work holds the default branch, read-only.", o.Issue.Number)
	b.Section("What the maintainer would be told")
	b.Text("**%s.** %s\n\n%s\n\n%s", issue.Neutralise(st.Summary), issue.Neutralise(st.Blocks), issue.Neutralise(st.Why), issue.Neutralise(st.Do))
	j.facts.WriteStop(b, o)

	b.Section("The running kindling")
	if built == "" {
		b.Text("Its build cannot be identified, so it may lack fixes that /work has.")
	} else {
		b.Text("It was built from %s. /work may hold fixes it lacks.", built)
	}
	if steps := j.cfg().Self.Rebuild; len(steps) > 0 {
		b.Text("The maintainer rebuilds it with:\n%s", issue.IndentedRebuild(strings.Join(steps, "\n")))
	}
	b.Section("Attempt streams")
	if len(files) == 0 {
		b.Text("None are kept.")
	}
	var streams []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		streams = append(streams, "/launch/"+name)
	}
	b.List(streams)
	if err := j.facts.WriteOpenIssues(ctx, b, o.Issue.Number); err != nil {
		return nil, err
	}
	return b, nil
}

func ceilingBrief(b *brief.Brief, o issue.Snapshot, d ledger.CeilingDiagnosis) {
	var crossed string
	if !d.Crossed.IsZero() {
		crossed = fmt.Sprintf("The recorded charges first reached the ceiling at attempt %s.\n", d.Crossed.Format(time.RFC3339Nano))
	}
	b.Section("Issue ceiling diagnosis")
	b.Text("The next blocked step is %s. Recorded spend $%.2f, ceiling $%.2f, outer cap $%.2f. The stopping attempt is %s.\n%sUse the ceiling-specific actions and affected_attempts field.", d.Blocked, o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap, d.Stop.Format(time.RFC3339Nano), crossed)
	b.Section("Recorded charges and attempt identities")
	if o.Generation >= issues.MaxFilingGeneration {
		b.Text("The filing chain is exhausted. A diagnosis may not file a new fix.")
	}
	var charges []string
	for _, a := range o.Ledger.SinceRelease() {
		charges = append(charges, fmt.Sprintf("%s %s %s head %s cost $%.4f: %s", a.Started.Format(time.RFC3339Nano), a.Role, a.Outcome, a.Head, a.Cost, issue.Neutralise(a.Detail)))
	}
	b.List(charges)
}
