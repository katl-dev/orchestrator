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
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// brief tells the diagnoser what the maintainer would be told, which build
// is running and which streams it has.
func (j ordered) brief(ctx context.Context, o issue.Snapshot, st ledger.Statement, files map[string]string, early bool) (*brief.Brief, error) {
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
	if early {
		b.Task("Assess the reviewed delivery of issue #%d before it proceeds. /work holds the default branch, read-only.", o.Issue.Number)
		b.Section("Interrupted route")
		b.Text("%s", issue.Neutralise(st.Blocks))
	} else {
		b.Task("Kindling is about to ask the maintainer to unblock issue #%d. Find the cause and decide what follows. /work holds the default branch, read-only.", o.Issue.Number)
		b.Section("What the maintainer would be told")
		b.Text("**%s.** %s\n\n%s\n\n%s", issue.Neutralise(st.Summary), issue.Neutralise(st.Blocks), issue.Neutralise(st.Why), issue.Neutralise(st.Do))
	}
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

func ceilingBrief(b *brief.Brief, o issue.Snapshot, d ledger.CeilingDiagnosis, atCeiling bool) {
	var crossed string
	if !d.Crossed.IsZero() {
		crossed = fmt.Sprintf("The recorded charges first reached the ceiling at attempt %s.\n", d.Crossed.Format(time.RFC3339Nano))
	}
	switch {
	case d.Early:
		b.Section("Early scope assessment")
	case atCeiling:
		b.Section("Issue ceiling diagnosis")
	default:
		b.Section("Reviewed delivery diagnosis")
	}
	b.Text("The next blocked step is %s. Recorded spend $%.2f, ceiling $%.2f, outer cap $%.2f. The stopping attempt is %s.\n%sAllowed actions: %s. Use the affected_attempts field.", d.Blocked, o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap, d.Stop.Format(time.RFC3339Nano), crossed, actions(d, atCeiling))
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

func scopeBrief(b *brief.Brief, o issue.Snapshot, e *ledger.ScopeEvidence) {
	var text strings.Builder
	fmt.Fprintf(&text, "\n## Reviewed delivery observations\n\nPR #%d at %s, source revision %s, plan %s.\n",
		e.Source.PR, e.Source.Head, e.Source.Issue, e.Source.Plan.Format(time.RFC3339Nano))
	if !e.Source.Reviewed {
		text.WriteString("No reviewed author delivery binds the current head.\n")
	}
	if e.Base != "" {
		fmt.Fprintf(&text, "The change against merge base %s is in /launch/diff.patch.\n", e.Base)
	} else {
		text.WriteString("The diff is unavailable.\n")
	}
	facts := e.Observations
	if facts.Files != nil && facts.ChangedLines != nil {
		fmt.Fprintf(&text, "Diff size: %d files, %d added and deleted lines.\n", *facts.Files, *facts.ChangedLines)
	} else {
		text.WriteString("Diff size: unknown.\n")
	}
	if facts.ReviewCharges != nil {
		fmt.Fprintf(&text, "Review charges: $%.4f. ", *facts.ReviewCharges)
	} else {
		text.WriteString("Review charges: unknown. ")
	}
	if facts.ReviewCharges != nil && facts.TotalCharges != nil && *facts.TotalCharges > 0 {
		fmt.Fprintf(&text, "Share: %.1f%% of $%.4f since release.\n", 100*(*facts.ReviewCharges / *facts.TotalCharges), *facts.TotalCharges)
	} else {
		text.WriteString("Review share: unknown.\n")
	}
	text.WriteString("\n### Counted rejections in this plan cycle\n\n")
	if len(e.Rejections) == 0 {
		text.WriteString("None recorded.\n")
	}
	for _, r := range e.Rejections {
		fmt.Fprintf(&text, "- %s at %s", r.Review.Format(time.RFC3339Nano), r.Head)
		if !r.Known {
			text.WriteString(": checked provenance unavailable.\n")
			continue
		}
		if !slices.ContainsFunc(r.Findings, func(f issues.ScopeFinding) bool { return f.Disposition == reviewpolicy.Block }) {
			text.WriteString(": no checked blockers.\n")
			continue
		}
		text.WriteByte('\n')
		for _, f := range r.Findings {
			if f.Disposition != reviewpolicy.Block {
				continue
			}
			status := "unknown provenance"
			switch f.Provenance {
			case issues.FindingNew:
				status = "new"
			case issues.FindingCarried:
				status = "carried"
			}
			if f.ID == "" {
				fmt.Fprintf(&text, "  - Blocker with %s and no checked identity\n", status)
			} else {
				fmt.Fprintf(&text, "  - %s: %s blocker\n", f.ID, status)
			}
		}
	}
	text.WriteString("\n### Admitted checked blockers\n\n")
	if len(e.Checked) == 0 {
		text.WriteString("None with a checked identity.\n")
	}
	shown := make(map[string]bool)
	for _, r := range slices.Backward(o.Reviews) {
		for _, f := range r.Findings {
			id := r.ScopeFindingID(f)
			if f.Disposition == reviewpolicy.Block && !shown[id] && slices.Contains(e.Checked, id) {
				fmt.Fprintf(&text, "- %s (%s:%d): %s\n", id, f.Path, f.Line, issue.Neutralise(f.Body))
				shown[id] = true
			}
		}
	}
	b.Text("%s", text.String())
}
